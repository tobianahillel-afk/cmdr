package studiocatalog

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

	platformsettings "github.com/tobianahillel-afk/cmdr/product-runtime/platform-settings"
)

type studioHTTPTestEnv struct {
	handler    http.Handler
	sessions   *VerifiedStudioSessionResolver
	unified    *UnifiedStudioStore
	catalogSvc *DefaultCatalogService
	toolSvc    *DefaultToolService
	skillStore *FileSkillStore
	skillSvc   *SkillService
	secretSvc  *platformsettings.SecretReferenceService
	depSvc     *platformsettings.DependencyProjectionService
	csrfSecret []byte
	now        *time.Time
}

func newTestStudioHTTPStack(t *testing.T) *studioHTTPTestEnv {
	t.Helper()
	ctx := context.Background()
	tmp := t.TempDir()
	now := time.Now().UTC().Truncate(time.Second)
	clock := func() time.Time { return now }

	// 1. Real durable Platform Settings services (CAP-SET-009 + CAP-STD-015 authority).
	secretStore, err := platformsettings.NewFileSecretReferenceStore(filepath.Join(tmp, "settings-secrets.json"))
	if err != nil {
		t.Fatal(err)
	}
	depStore, err := platformsettings.NewFileDependencyProjectionStore(filepath.Join(tmp, "settings-deps.json"))
	if err != nil {
		t.Fatal(err)
	}
	gate := platformsettings.NewDefaultClass2GovernanceGate()
	for _, act := range []string{
		platformsettings.ActionSecretRegister, platformsettings.ActionSecretActivate,
		platformsettings.ActionSecretStartRotation, platformsettings.ActionSecretCompleteRotation,
		platformsettings.ActionSecretRevoke, platformsettings.ActionSecretExpire,
		platformsettings.ActionSecretExternalRotate, platformsettings.ActionSecretExternalRevoke,
		platformsettings.ActionSecretRecordExternalOutcome,
	} {
		gate.AllowScope("tenant-a", "env-prod", act)
	}
	consumerPolicy := platformsettings.NewDefaultConsumerAccessPolicy()
	consumerPolicy.Allow("tenant-a", "env-prod", studioConsumerProduct, "", "edr:read", "validate-dependency")
	consumerPolicy.Allow("tenant-a", "env-prod", studioConsumerProduct, "", "edr:read", "validate-binding")
	secretSvc := platformsettings.NewSecretReferenceService(secretStore).
		WithClock(clock).
		WithSoDPolicy(platformsettings.CreatorDistinctSoDPolicy{}).
		WithStepUpPolicy(platformsettings.DefaultStepUpPolicy{MaxAge: 15 * time.Minute}).
		WithClass2GovernanceGate(gate).
		WithConsumerAccessPolicy(consumerPolicy)
	depSvc := platformsettings.NewDependencyProjectionService(depStore).WithClock(clock)

	setAdmin := platformsettings.NewAuthContext("set-admin", "tenant-a",
		platformsettings.PermPlatformSettingsSecretRefManage,
		platformsettings.PermPlatformSettingsSandboxManage,
		platformsettings.PermPlatformSettingsModelProviderManage,
		platformsettings.PermPlatformSettingsIntegrationManage,
	).WithEnvironment("env-prod", "env-prod").WithStepUp(now.Add(-time.Minute), "su-http")

	if _, err := secretSvc.RegisterSecretReference(ctx, setAdmin, platformsettings.RegisterSecretReferenceRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "sec-edr-api",
		Purpose: "EDR host lookup credential reference", SecretType: "api-token",
		OpaqueLocator: "opaque:edr-prod-01", AllowedConsumers: []string{"cmdr-studio"},
		AllowedScopes: []string{"edr:read"}, InitialState: platformsettings.SecretRefStateActive,
		ExpiresAt: now.Add(2 * time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := depSvc.UpsertProjection(ctx, setAdmin, platformsettings.UpsertDependencyProjectionRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "rt-det-worker",
		Kind: platformsettings.DependencyKindRuntime, DisplayName: "Deterministic Runtime Worker",
		HealthState: platformsettings.DependencyStateAvailable, CompatibleAssetKinds: []string{"tool"},
		AllowedConsumers: []string{"cmdr-studio"}, CheckedAt: now.Add(-10 * time.Second),
		ExpiresAt: now.Add(15 * time.Minute), AuthoritativeSource: "settings-health-ctrl",
		EvidenceRef: "ev-rt-http-01", Message: "healthy",
	}); err != nil {
		t.Fatal(err)
	}

	// 2. Real durable Studio stores and services.
	sessions, err := NewDurableVerifiedStudioSessionResolver(filepath.Join(tmp, "studio-sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	sessions.WithClock(clock)

	unified, err := NewFileUnifiedStudioStore(filepath.Join(tmp, "catalog.json"), filepath.Join(tmp, "tools.json"))
	if err != nil {
		t.Fatal(err)
	}
	callStore, err := NewFileToolCallStore(filepath.Join(tmp, "tool-calls.json"))
	if err != nil {
		t.Fatal(err)
	}
	outStore, err := NewFileToolOutputContractStore(filepath.Join(tmp, "outputs.json"))
	if err != nil {
		t.Fatal(err)
	}
	skillStore, err := NewFileSkillStore(filepath.Join(tmp, "skills.json"))
	if err != nil {
		t.Fatal(err)
	}
	skillSvc := NewSkillService(skillStore, unified.ToolStore()).
		WithCatalogStore(unified.CatalogStore()).
		WithToolCallStore(callStore).
		WithClock(clock)

	catalogSvc := NewCatalogService(unified.CatalogStore())
	libraryFacade := NewLibraryCatalogFacade(catalogSvc, nil).WithClock(clock)
	boundarySvc := NewDependencyBoundaryService(nil, depSvc, secretSvc).
		WithUnifiedStore(unified).
		WithClock(clock)
	healthAuthority := NewPlatformSettingsRuntimeHealthAuthority(depSvc, unified.ToolStore())
	toolSvc := NewDefaultToolService(unified.ToolStore()).WithRuntimeHealthAuthority(healthAuthority)
	secretAuthorizer := NewPlatformSettingsSecretAuthorizer(secretSvc)
	inputSvc := NewDefaultToolInputServiceWithAuthorizer(unified.ToolStore(), secretAuthorizer)
	sensPolicy := NewDefaultSensitiveInvocationPolicy()
	sensPolicy.AllowOperator("tenant-a", "studio-op-1")
	eligSvc := NewEligibilityService(unified.ToolStore(), boundarySvc).
		WithClock(clock).
		WithSensitiveInvocationPolicy(sensPolicy)
	obsAuth := NewDefaultRuntimeObserverAuthorizer()
	obsAuth.AuthorizeObserver("runtime-owner-1", "tenant-a", "env-prod", "rt-det-worker")
	callSvc := NewToolCallService(callStore, unified.ToolStore(), inputSvc, eligSvc).
		WithClock(clock).
		WithRuntimeObserverAuthorizer(obsAuth)
	provVerifier := NewCanonicalToolCallProvenanceVerifier(callStore).WithClock(clock)
	outputSvc := NewDefaultToolOutputService(outStore, unified.ToolStore()).
		WithToolCallProvenanceVerifier(provVerifier)

	csrfSecret := []byte("0123456789abcdef0123456789abcdef-studio-test")
	handler, err := NewStudioHTTPHandler(StudioHTTPConfig{
		Sessions:       sessions,
		LibraryFacade:  libraryFacade,
		CatalogSvc:     catalogSvc,
		ToolStore:      unified.ToolStore(),
		ToolSvc:        toolSvc,
		ToolInputSvc:   inputSvc,
		ToolOutputSvc:  outputSvc,
		EligibilitySvc: eligSvc,
		DependencySvc:  boundarySvc,
		ToolCallSvc:    callSvc,
		SkillSvc:       skillSvc,
		RuntimeHealthReporterResolver: func(r *http.Request, auth AuthContext) (AuthenticatedRuntimeHealthReporter, bool) {
			if r.Header.Get("X-Test-Server-Health-Reporter") == "health-ctrl" {
				return AuthenticatedRuntimeHealthReporter{
					ReporterID: "health-ctrl", TenantID: auth.TenantID, EnvironmentID: auth.EnvironmentID,
				}, true
			}
			return AuthenticatedRuntimeHealthReporter{}, false
		},
		RuntimeReconcilerResolver: func(r *http.Request, auth AuthContext) (AuthenticatedRuntimeReconciler, bool) {
			if r.Header.Get("X-Test-Server-Reconciler") == "runtime-owner-1" {
				return AuthenticatedRuntimeReconciler{
					ReconcilerID: "runtime-owner-1", TenantID: auth.TenantID,
					EnvironmentID: auth.EnvironmentID, RuntimeSource: "rt-det-worker",
				}, true
			}
			return AuthenticatedRuntimeReconciler{}, false
		},
		CSRFSecret: csrfSecret,
		Now:        clock,
	})
	if err != nil {
		t.Fatalf("NewStudioHTTPHandler: %v", err)
	}

	return &studioHTTPTestEnv{
		handler:    handler,
		sessions:   sessions,
		unified:    unified,
		catalogSvc: catalogSvc,
		toolSvc:    toolSvc,
		skillStore: skillStore,
		skillSvc:   skillSvc,
		secretSvc:  secretSvc,
		depSvc:     depSvc,
		csrfSecret: csrfSecret,
		now:        &now,
	}
}

func doStudioReq(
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
	req.Host = "studio.cmdr.local"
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

func fetchStudioCSRF(t *testing.T, h http.Handler, token string) string {
	t.Helper()
	rr := doStudioReq(t, h, http.MethodGet, "/studio/library", token, "", nil, map[string]string{
		"Accept": "application/json",
	})
	if rr.Code != http.StatusOK {
		t.Fatalf("fetchStudioCSRF expected 200, got %d: %s", rr.Code, rr.Body.String())
	}
	var payload map[string]any
	if err := json.Unmarshal(rr.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode CSRF payload: %v", err)
	}
	tok, _ := payload["csrf_token"].(string)
	if len(tok) != 64 {
		t.Fatalf("expected 64-char CSRF token, got %q", tok)
	}
	return tok
}

func TestStudioHTTPConstructorAndDurableSessionSecurity(t *testing.T) {
	if _, err := NewStudioHTTPHandler(StudioHTTPConfig{}); err == nil {
		t.Fatal("expected error for empty StudioHTTPConfig")
	}
	env := newTestStudioHTTPStack(t)
	if _, err := NewStudioHTTPHandler(StudioHTTPConfig{
		Sessions:       env.sessions,
		LibraryFacade:  NewLibraryCatalogFacade(env.catalogSvc, nil),
		CatalogSvc:     env.catalogSvc,
		ToolStore:      env.unified.ToolStore(),
		ToolSvc:        env.toolSvc,
		ToolInputSvc:   NewDefaultToolInputService(env.unified.ToolStore()),
		ToolOutputSvc:  NewDefaultToolOutputService(NewInMemoryToolOutputContractStore(), env.unified.ToolStore()),
		EligibilitySvc: NewEligibilityService(env.unified.ToolStore(), nil),
		DependencySvc:  NewDependencyBoundaryService(nil, env.depSvc, env.secretSvc),
		ToolCallSvc:    NewToolCallService(NewInMemoryToolCallStore(), env.unified.ToolStore(), nil, nil),
		CSRFSecret:     []byte("short"),
	}); err == nil {
		t.Fatal("expected error for short CSRF secret")
	}

	// Durable session lifecycle: restart, cookie auth, dual-channel rejection, revocation, expiry, corrupt store.
	dir := t.TempDir()
	path := filepath.Join(dir, "sessions.json")
	now := time.Now().UTC().Truncate(time.Second)
	clock := func() time.Time { return now }

	if _, err := NewDurableVerifiedStudioSessionResolver("  "); err == nil {
		t.Fatal("blank durable session path must fail")
	}
	mem := NewVerifiedStudioSessionResolver()
	if mem.IsDurable() {
		t.Fatal("in-memory resolver cannot report durable")
	}
	var nilSess *VerifiedStudioSessionResolver
	nilSess.GrantPermission("a", "b", "c")
	nilSess.RevokePermission("a", "b", "c")
	nilSess.SetOffline("a", "b", true)
	if nilSess.IsDurable() {
		t.Fatal("nil resolver cannot report durable")
	}

	r1, err := NewDurableVerifiedStudioSessionResolver(path)
	if err != nil {
		t.Fatal(err)
	}
	r1.WithClock(clock)
	if !r1.IsDurable() {
		t.Fatal("expected durable resolver")
	}
	op := NewAuthContext("studio-op-1", "tenant-a", []string{"tenant-a"}, PermStudioLibraryRead, PermStudioArtifactManage).
		WithEnvironment("env-prod", "env-prod")
	if err := r1.RegisterSession("tok-studio-dur-01", op, now.Add(time.Hour)); err != nil {
		t.Fatalf("RegisterSession: %v", err)
	}
	if err := r1.RegisterSession("short", op, now.Add(time.Hour)); err == nil {
		t.Fatal("short token must fail")
	}
	otherOp := NewAuthContext("studio-op-2", "tenant-a", []string{"tenant-a"}, PermStudioLibraryRead).WithEnvironment("env-prod", "env-prod")
	if err := r1.RegisterSession("tok-studio-dur-01", otherOp, now.Add(time.Hour)); err == nil {
		t.Fatal("identity rebinding must fail")
	}
	rawBytes, _ := os.ReadFile(path)
	if strings.Contains(string(rawBytes), "tok-studio-dur-01") {
		t.Fatal("raw session token leaked on disk")
	}

	r2, err := NewDurableVerifiedStudioSessionResolver(path)
	if err != nil {
		t.Fatal(err)
	}
	r2.WithClock(clock)
	reqCookie := httptest.NewRequest(http.MethodGet, "/studio/library", http.NoBody)
	reqCookie.AddCookie(&http.Cookie{Name: "cmdr_session", Value: "tok-studio-dur-01"})
	if _, got, err := r2.ResolveStudioSession(reqCookie); err != nil || got.PrincipalID != "studio-op-1" {
		t.Fatalf("cookie resolve failed: %v", err)
	}
	reqDual := httptest.NewRequest(http.MethodGet, "/studio/library", http.NoBody)
	reqDual.Header.Set("Authorization", "Bearer tok-studio-dur-01")
	reqDual.AddCookie(&http.Cookie{Name: "cmdr_session", Value: "tok-studio-dur-01"})
	if _, _, err := r2.ResolveStudioSession(reqDual); err == nil {
		t.Fatal("dual auth must fail closed")
	}
	r2.RevokePermission("studio-op-1", "tenant-a", PermStudioArtifactManage)
	r2.GrantPermission("studio-op-1", "tenant-a", PermStudioControlRoomRead)
	r2.SetOffline("studio-op-1", "tenant-a", true)
	reqBearer := httptest.NewRequest(http.MethodGet, "/studio/library", http.NoBody)
	reqBearer.Header.Set("Authorization", "Bearer tok-studio-dur-01")
	ctxGot, authGot, err := r2.ResolveStudioSession(reqBearer)
	if err != nil || authGot.HasPermission(PermStudioArtifactManage) || !authGot.HasPermission(PermStudioControlRoomRead) || !IsStudioOffline(ctxGot) {
		t.Fatalf("expected live perm+offline overrides, err=%v auth=%+v", err, authGot)
	}
	now = now.Add(2 * time.Hour)
	if _, _, err := r2.ResolveStudioSession(reqBearer); err != ErrStudioSessionExpired {
		t.Fatalf("expected expired error, got %v", err)
	}
	now = now.Add(-2 * time.Hour)
	_ = r2.RevokeSession("tok-studio-dur-01")
	r3, _ := NewDurableVerifiedStudioSessionResolver(path)
	r3.WithClock(clock)
	if _, _, err := r3.ResolveStudioSession(reqBearer); err == nil {
		t.Fatal("revoked session must remain rejected after restart")
	}
	if err := r3.RegisterSession("tok-studio-dur-01", op, now.Add(time.Hour)); err == nil {
		t.Fatal("revoked session must never resurrect")
	}

	badFile := filepath.Join(dir, "bad.json")
	_ = os.WriteFile(badFile, []byte(`{"schema_version":42,"sessions":[]}`), 0o600)
	if _, err := NewDurableVerifiedStudioSessionResolver(badFile); err == nil {
		t.Fatal("corrupt schema must fail")
	}
}

func TestStudioHTTPPermanentExecutionBlockAllFiveVerbs(t *testing.T) {
	env := newTestStudioHTTPStack(t)
	op := NewAuthContext("studio-op-1", "tenant-a", []string{"tenant-a"},
		PermStudioLibraryRead, PermStudioArtifactManage, PermStudioControlRoomRead, PermStudioDeploymentManage).
		WithEnvironment("env-prod", "env-prod")
	const tok = "tok-studio-exec-block-1"
	_ = env.sessions.RegisterSession(tok, op, env.now.Add(time.Hour))
	csrf := fetchStudioCSRF(t, env.handler, tok)

	verbs := []string{"invoke", "execute", "run", "call", "trigger"}
	surfaces := []string{"/studio/library/", "/studio/tools/", "/studio/tools/tool-1/", "/studio/tool-calls/", "/studio/control-room/"}
	for _, verb := range verbs {
		for _, surf := range surfaces {
			// POST JSON -> 400 execution-blocked
			rrPost := doStudioReq(t, env.handler, http.MethodPost, surf+verb, tok, "application/json", []byte(`{}`), map[string]string{
				"Accept": "application/json",
			})
			if rrPost.Code != http.StatusBadRequest || !strings.Contains(rrPost.Body.String(), `"execution-blocked"`) {
				t.Fatalf("POST %s%s expected 400 execution-blocked, got %d: %s", surf, verb, rrPost.Code, rrPost.Body.String())
			}
			// GET HTML -> 400 with data-error-code="execution-blocked"
			rrGet := doStudioReq(t, env.handler, http.MethodGet, surf+verb, tok, "", nil, nil)
			if rrGet.Code != http.StatusBadRequest || !strings.Contains(rrGet.Body.String(), `data-error-code="execution-blocked"`) {
				t.Fatalf("GET HTML %s%s expected 400 execution-blocked HTML, got %d: %s", surf, verb, rrGet.Code, rrGet.Body.String())
			}
		}
		// JSON action/verb payload on ordinary POST route -> 400 execution-blocked!
		body, _ := json.Marshal(map[string]any{"_csrf": csrf, "action": verb, "tool_id": "tool-1"})
		rrJSONVerb := doStudioReq(t, env.handler, http.MethodPost, "/studio/tools/validate", tok, "application/json", body, nil)
		if rrJSONVerb.Code != http.StatusBadRequest || !strings.Contains(rrJSONVerb.Body.String(), `"execution-blocked"`) {
			t.Fatalf("JSON action=%s expected 400 execution-blocked, got %d: %s", verb, rrJSONVerb.Code, rrJSONVerb.Body.String())
		}
		// Form verb payload on ordinary POST route -> 400 execution-blocked!
		form := url.Values{"_csrf": {csrf}, "verb": {verb}, "tool_id": {"tool-1"}}
		rrFormVerb := doStudioReq(t, env.handler, http.MethodPost, "/studio/tools/validate", tok, "application/x-www-form-urlencoded", []byte(form.Encode()), nil)
		if rrFormVerb.Code != http.StatusBadRequest || !strings.Contains(rrFormVerb.Body.String(), `"execution-blocked"`) {
			t.Fatalf("form verb=%s expected 400 execution-blocked, got %d: %s", verb, rrFormVerb.Code, rrFormVerb.Body.String())
		}
	}
}

func TestStudioHTTPFullEndToEndJourneyHTMLAndSecurityGuards(t *testing.T) {
	env := newTestStudioHTTPStack(t)

	fullOp := NewAuthContext("studio-op-1", "tenant-a", []string{"tenant-a"},
		PermStudioLibraryRead, PermStudioArtifactManage, PermStudioSkillRead, PermStudioSkillManage,
		PermStudioWorkflowRead, PermStudioWorkflowManage,
		PermCmdrStudioVersionRead, PermCmdrStudioVersionManage,
		PermStudioDeploymentManage, PermStudioControlRoomRead).
		WithEnvironment("env-prod", "env-prod")
	libOnly := NewAuthContext("lib-reader", "tenant-a", []string{"tenant-a"}, PermStudioLibraryRead).
		WithEnvironment("env-prod", "env-prod")
	tenantB := NewAuthContext("op-b", "tenant-b", []string{"tenant-b"}, PermStudioLibraryRead, PermStudioControlRoomRead).
		WithEnvironment("env-prod", "env-prod")
	zeroPriv := NewAuthContext("zero-1", "tenant-a", []string{"tenant-a"}).WithEnvironment("env-prod", "env-prod")

	const tokOp = "tok-studio-e2e-op-1"
	const tokLib = "tok-studio-e2e-lib-1"
	const tokB = "tok-studio-e2e-b-1"
	const tokZero = "tok-studio-e2e-zero-1"
	_ = env.sessions.RegisterSession(tokOp, fullOp, env.now.Add(2*time.Hour))
	_ = env.sessions.RegisterSession(tokLib, libOnly, env.now.Add(2*time.Hour))
	_ = env.sessions.RegisterSession(tokB, tenantB, env.now.Add(2*time.Hour))
	_ = env.sessions.RegisterSession(tokZero, zeroPriv, env.now.Add(2*time.Hour))
	csrfOp := fetchStudioCSRF(t, env.handler, tokOp)

	// 1. Seed a draft Skill asset directly via catalog store so we also test restricted stub masking + Library metadata forms.
	_, err := env.unified.CatalogStore().Create(context.Background(), &Asset{
		ID: "skill-enrich-1", TenantID: "tenant-a", EnvironmentID: "env-prod",
		Type: AssetKindSkill, Name: "host-enrichment", DisplayName: "Host <script>alert(1)</script> Enrichment",
		Description: "Secret skill details", LifecycleState: LifecycleStateDraft,
		FunctionalState: FunctionalStateReady, Version: VersionInfo{VersionID: "v1", SemVer: "1.0.0"},
		Owner:     Owner{IsUnknown: true, DisplayName: "owner unknown"},
		CreatedAt: *env.now, UpdatedAt: *env.now,
	})
	if err != nil {
		t.Fatalf("seed skill-enrich-1: %v", err)
	}
	_, err = env.unified.CatalogStore().Create(context.Background(), &Asset{
		ID: "skill-enrich-2", TenantID: "tenant-a", EnvironmentID: "env-prod",
		Type: AssetKindSkill, Name: "host-enrichment-v2", DisplayName: "Host Enrichment v2",
		Description: "Replacement", LifecycleState: LifecycleStateDraft,
		FunctionalState: FunctionalStateReady, Version: VersionInfo{VersionID: "v2", SemVer: "2.0.0"},
		Owner:     Owner{OwnerID: "team-sec", OwnerName: "SecOps", DisplayName: "SecOps"},
		CreatedAt: *env.now, UpdatedAt: *env.now,
	})
	if err != nil {
		t.Fatalf("seed skill-enrich-2: %v", err)
	}

	// 2. GET /studio/library HTML & JSON (XSS escape, owner unknown, Context Bar, real server states & F08 ?ui_state= rejection).
	rrLibHTML := doStudioReq(t, env.handler, http.MethodGet, "/studio/library?return=/studio/tools", tokOp, "", nil, nil)
	if rrLibHTML.Code != http.StatusOK {
		t.Fatalf("GET /studio/library HTML expected 200, got %d", rrLibHTML.Code)
	}
	if strings.Contains(rrLibHTML.Body.String(), "<script>alert(1)</script>") {
		t.Fatal("XSS payload was not escaped in /studio/library HTML")
	}
	for _, want := range []string{`aria-label="Context bar"`, `owner unknown`, `data-executable="false"`, `href="/studio/tools"`} {
		if !strings.Contains(rrLibHTML.Body.String(), want) {
			t.Fatalf("/studio/library HTML missing %q", want)
		}
	}
	// F06: Unwired foreign ?return=/settings/secrets fails closed (scrubbed from return-origin link).
	rrForeignScrub := doStudioReq(t, env.handler, http.MethodGet, "/studio/library?return=/settings/secrets", tokOp, "", nil, nil)
	if rrForeignScrub.Code != http.StatusOK || strings.Contains(rrForeignScrub.Body.String(), `data-return-origin="true"`) {
		t.Fatalf("F06 unwired foreign ?return= must be scrubbed fail-closed, got %d", rrForeignScrub.Code)
	}
	// F08: Synthetic ?ui_state= must be rejected with 400 Bad Request across all values.
	for _, st := range []string{"loading", "empty", "partial", "stale", "partial-stale", "error", "offline"} {
		rrSt := doStudioReq(t, env.handler, http.MethodGet, "/studio/library?ui_state="+st, tokOp, "", nil, nil)
		if rrSt.Code != http.StatusBadRequest {
			t.Fatalf("F08 /studio/library?ui_state=%s expected 400, got %d", st, rrSt.Code)
		}
	}
	// Real server-derived offline state via VerifiedStudioSessionResolver.SetOffline.
	env.sessions.SetOffline("studio-op-1", "tenant-a", true)
	rrOffLib := doStudioReq(t, env.handler, http.MethodGet, "/studio/library", tokOp, "", nil, nil)
	if rrOffLib.Code != http.StatusOK || !strings.Contains(rrOffLib.Body.String(), `data-ui-state="offline"`) {
		t.Fatalf("real offline /studio/library expected 200+offline, got %d", rrOffLib.Code)
	}
	env.sessions.SetOffline("studio-op-1", "tenant-a", false)

	// Restricted asset stub masking: lib-reader lacks PermStudioSkillRead -> gets 200 sanitized stub (zero leaked Description)!
	rrStub := doStudioReq(t, env.handler, http.MethodGet, "/studio/library/skill/skill-enrich-1", tokLib, "", nil, nil)
	if rrStub.Code != http.StatusOK || !strings.Contains(rrStub.Body.String(), `data-restricted-stub="true"`) || strings.Contains(rrStub.Body.String(), "Secret skill details") {
		t.Fatalf("restricted stub masking failed: %d %s", rrStub.Code, rrStub.Body.String())
	}
	// Cross-tenant anti-oracle -> 404.
	if rr := doStudioReq(t, env.handler, http.MethodGet, "/studio/library/skill-enrich-1", tokB, "", nil, map[string]string{"Accept": "application/json"}); rr.Code != http.StatusNotFound {
		t.Fatalf("cross-tenant asset probe expected 404, got %d", rr.Code)
	}
	// Kind mismatch on /studio/library/{kind}/{id} -> 404.
	if rr := doStudioReq(t, env.handler, http.MethodGet, "/studio/library/tool/skill-enrich-1", tokOp, "", nil, map[string]string{"Accept": "application/json"}); rr.Code != http.StatusNotFound {
		t.Fatalf("kind mismatch probe expected 404, got %d", rr.Code)
	}

	// 3. Library POST routes: validate-metadata, metadata update (form-urlencoded), assign-owner, clone-prep, supersede.
	valMeta, _ := json.Marshal(map[string]any{"asset_id": "skill-enrich-1"})
	if rr := doStudioReq(t, env.handler, http.MethodPost, "/studio/library/validate-metadata", tokOp, "application/json", valMeta, map[string]string{"X-CSRF-Token": csrfOp}); rr.Code != http.StatusOK {
		t.Fatalf("validate-metadata expected 200, got %d: %s", rr.Code, rr.Body.String())
	}
	metaForm := url.Values{
		"_csrf":             {csrfOp},
		"asset_id":          {"skill-enrich-1"},
		"expected_revision": {"1"},
		"display_name":      {"Host Enrichment Clean"},
		"description":       {"Updated draft description"},
		"tags":              {"enrichment,edr"},
		"reason":            {"cleanup"},
	}
	if rr := doStudioReq(t, env.handler, http.MethodPost, "/studio/library/metadata", tokOp, "application/x-www-form-urlencoded", []byte(metaForm.Encode()), nil); rr.Code != http.StatusOK {
		t.Fatalf("library/metadata form expected 200, got %d: %s", rr.Code, rr.Body.String())
	}
	assignBody, _ := json.Marshal(map[string]any{
		"asset_id": "skill-enrich-1", "expected_revision": 2,
		"new_owner": map[string]any{"owner_id": "team-sec", "owner_name": "SecOps", "owner_type": "team", "display_name": "SecOps"},
		"reason":    "assign-owner",
	})
	if rr := doStudioReq(t, env.handler, http.MethodPost, "/studio/library/assign-owner", tokOp, "application/json", assignBody, map[string]string{"X-CSRF-Token": csrfOp}); rr.Code != http.StatusOK {
		t.Fatalf("assign-owner expected 200, got %d: %s", rr.Code, rr.Body.String())
	}
	cloneBody, _ := json.Marshal(map[string]any{"source_asset_id": "skill-enrich-1"})
	if rr := doStudioReq(t, env.handler, http.MethodPost, "/studio/library/clone-prep", tokOp, "application/json", cloneBody, map[string]string{"X-CSRF-Token": csrfOp}); rr.Code != http.StatusOK {
		t.Fatalf("clone-prep expected 200, got %d: %s", rr.Code, rr.Body.String())
	}
	supBody, _ := json.Marshal(map[string]any{"older_asset_id": "skill-enrich-1", "newer_asset_id": "skill-enrich-2", "reason": "upgrade-to-v2"})
	if rr := doStudioReq(t, env.handler, http.MethodPost, "/studio/library/supersede", tokOp, "application/json", supBody, map[string]string{"X-CSRF-Token": csrfOp}); rr.Code != http.StatusOK {
		t.Fatalf("supersede expected 200, got %d: %s", rr.Code, rr.Body.String())
	}
	// GET /studio/library/skill/skill-enrich-1 HTML now renders supersession lineage!
	rrDetailHTML := doStudioReq(t, env.handler, http.MethodGet, "/studio/library/skill/skill-enrich-1", tokOp, "", nil, nil)
	if rrDetailHTML.Code != http.StatusOK || !strings.Contains(rrDetailHTML.Body.String(), "Supersession Lineage") {
		t.Fatalf("library detail HTML expected lineage, got %d", rrDetailHTML.Code)
	}

	// 4. Tools lifecycle: create -> update -> validate -> runtime-availability (forged 403 vs attested 200) -> GET /studio/tools[/{id}].
	createToolBody, _ := json.Marshal(map[string]any{
		"id": "tool-edr-http", "name": "edr-host-lookup", "display_name": "EDR Host Lookup",
		"purpose":              "Deterministic EDR host alert lookup",
		"owner":                map[string]any{"owner_id": "team-sec", "owner_name": "SecOps"},
		"execution_nature":     "deterministic",
		"supported_operations": []string{"lookup-host"},
		"parameters": []map[string]any{
			{"name": "hostname", "type": "string", "required": true},
			{"name": "api_secret", "type": "secret_reference", "required": true},
		},
		"provider_refs":       []map[string]any{{"provider_id": "rt-det-worker", "provider_type": "runtime-host"}},
		"dependencies":        []map[string]any{{"kind": "runtime", "ref_id": "rt-det-worker"}},
		"action_class":        0,
		"risk_classification": "low",
	})
	rrCreate := doStudioReq(t, env.handler, http.MethodPost, "/studio/tools/create", tokOp, "application/json", createToolBody, map[string]string{
		"X-CSRF-Token": csrfOp, "Origin": "http://studio.cmdr.local", "Sec-Fetch-Site": "same-origin",
	})
	if rrCreate.Code != http.StatusCreated {
		t.Fatalf("POST /studio/tools/create expected 201, got %d: %s", rrCreate.Code, rrCreate.Body.String())
	}
	updateToolBody, _ := json.Marshal(map[string]any{"tool_id": "tool-edr-http", "description": "Updated deterministic lookup"})
	if rr := doStudioReq(t, env.handler, http.MethodPost, "/studio/tools/update", tokOp, "application/json", updateToolBody, map[string]string{"X-CSRF-Token": csrfOp}); rr.Code != http.StatusOK {
		t.Fatalf("POST /studio/tools/update expected 200, got %d: %s", rr.Code, rr.Body.String())
	}
	valToolBody, _ := json.Marshal(map[string]any{"tool_id": "tool-edr-http"})
	if rr := doStudioReq(t, env.handler, http.MethodPost, "/studio/tools/validate", tokOp, "application/json", valToolBody, map[string]string{"X-CSRF-Token": csrfOp}); rr.Code != http.StatusOK {
		t.Fatalf("POST /studio/tools/validate expected 200, got %d: %s", rr.Code, rr.Body.String())
	}
	// Register immutable available-reference version 1.0.0 with pinned InputContract (CAP-STD-003/004).
	baseTool, err := env.unified.ToolStore().Get(context.Background(), "tenant-a", "tool-edr-http")
	if err != nil || baseTool == nil {
		t.Fatalf("load created tool: %v", err)
	}
	toolVer := baseTool.Clone()
	toolVer.Version = VersionInfo{VersionID: "v-1.0.0", SemVer: "1.0.0", CreatedAt: *env.now, IsImmutable: true}
	toolVer.FunctionalState = ToolStateAvailableReference
	toolVer.InputContract = &ToolInputContract{
		ToolID: "tool-edr-http", ToolVersion: "1.0.0", TenantID: "tenant-a", EnvironmentID: "env-prod",
		Parameters: []InputParameterDefinition{
			{Name: "hostname", FunctionalType: FunctionalTypeString, Required: true},
			{
				Name: "api_secret", FunctionalType: FunctionalTypeSecretRef, Required: true, IsSensitive: true,
				SecretRefPolicy: &SecretRefPolicy{AllowedSecretTypes: []string{"api-token"}, RequiredScope: "edr:read"},
			},
		},
	}
	if err := env.unified.ToolStore().RegisterVersion(context.Background(), toolVer); err != nil {
		t.Fatalf("RegisterVersion 1.0.0: %v", err)
	}

	// Runtime availability: forged without server reporter header -> 403; attested -> 200!
	rtAvailBody, _ := json.Marshal(map[string]any{
		"tool_id": "tool-edr-http", "tool_version": "1.0.0",
		"status": map[string]any{
			"is_available": true, "health_status": "available", "runtime_id": "rt-det-worker",
			"evidence_ref": "ev-rt-http-01", "checked_at": env.now.Format(time.RFC3339),
		},
	})
	if rr := doStudioReq(t, env.handler, http.MethodPost, "/studio/tools/runtime-availability", tokOp, "application/json", rtAvailBody, map[string]string{"X-CSRF-Token": csrfOp}); rr.Code != http.StatusForbidden {
		t.Fatalf("unattested runtime-availability expected 403, got %d", rr.Code)
	}
	if rr := doStudioReq(t, env.handler, http.MethodPost, "/studio/tools/runtime-availability", tokOp, "application/json", rtAvailBody, map[string]string{
		"X-CSRF-Token": csrfOp, "X-Test-Server-Health-Reporter": "health-ctrl",
	}); rr.Code != http.StatusOK {
		t.Fatalf("attested runtime-availability expected 200, got %d: %s", rr.Code, rr.Body.String())
	}

	// 5. SET-06 Input Validation & Prepare Corrected Bindings against REAL Platform Settings secret ref!
	validBindings := []map[string]any{
		{"parameter_name": "hostname", "source_type": "literal", "value": "srv-01.corp.local"},
		{"parameter_name": "api_secret", "source_type": "secret_reference", "tenant_id": "tenant-a", "environment_id": "env-prod", "secret_ref": map[string]any{"ref_id": "sec-edr-api", "owner": "Settings", "tenant_id": "tenant-a", "environment_id": "env-prod", "secret_type": "api-token", "is_masked": true, "masked_value": "***"}},
	}
	inValBody, _ := json.Marshal(map[string]any{
		"tool_id": "tool-edr-http", "tool_version": "1.0.0", "require_authoritative": true,
		"bindings": validBindings,
	})
	rrInVal := doStudioReq(t, env.handler, http.MethodPost, "/studio/tools/inputs/validate", tokOp, "application/json", inValBody, map[string]string{"X-CSRF-Token": csrfOp})
	if rrInVal.Code != http.StatusOK || !strings.Contains(rrInVal.Body.String(), `"valid"`) {
		t.Fatalf("POST /studio/tools/inputs/validate expected 200 valid, got %d: %s", rrInVal.Code, rrInVal.Body.String())
	}
	inPrepBody, _ := json.Marshal(map[string]any{
		"tool_id":       "tool-edr-http",
		"tool_version":  "1.0.0",
		"base_bindings": []map[string]any{{"parameter_name": "hostname", "source_type": "literal", "value": "srv-01"}},
		"corrections":   []map[string]any{{"parameter_name": "api_secret", "source_type": "secret_reference", "tenant_id": "tenant-a", "environment_id": "env-prod", "secret_ref": map[string]any{"ref_id": "sec-edr-api", "owner": "Settings", "tenant_id": "tenant-a", "environment_id": "env-prod", "secret_type": "api-token", "is_masked": true, "masked_value": "***"}}},
	})
	if rr := doStudioReq(t, env.handler, http.MethodPost, "/studio/tools/inputs/prepare", tokOp, "application/json", inPrepBody, map[string]string{"X-CSRF-Token": csrfOp}); rr.Code != http.StatusOK {
		t.Fatalf("POST /studio/tools/inputs/prepare expected 200, got %d: %s", rr.Code, rr.Body.String())
	}

	// 6. Dependencies validate, bind (runtime + secret ref), refresh (CAP-STD-015) + Eligibility (CAP-STD-007).
	depValBody, _ := json.Marshal(map[string]any{
		"ref_id": "rt-det-worker", "kind": "runtime", "target_asset_kind": "tool",
	})
	if rr := doStudioReq(t, env.handler, http.MethodPost, "/studio/tools/dependencies/validate", tokOp, "application/json", depValBody, map[string]string{"X-CSRF-Token": csrfOp}); rr.Code != http.StatusOK {
		t.Fatalf("dependencies/validate expected 200, got %d: %s", rr.Code, rr.Body.String())
	}
	depBindBody, _ := json.Marshal(map[string]any{
		"asset_id": "tool-edr-http", "asset_kind": "tool", "asset_version": "1.0.0",
		"ref_id": "rt-det-worker", "kind": "runtime", "purpose": "runtime host binding",
	})
	rrBind := doStudioReq(t, env.handler, http.MethodPost, "/studio/tools/dependencies/bind", tokOp, "application/json", depBindBody, map[string]string{"X-CSRF-Token": csrfOp})
	if rrBind.Code != http.StatusCreated {
		t.Fatalf("dependencies/bind expected 201, got %d: %s", rrBind.Code, rrBind.Body.String())
	}
	secBindBody, _ := json.Marshal(map[string]any{
		"asset_id": "tool-edr-http", "asset_kind": "tool", "asset_version": "1.0.0",
		"ref_id": "sec-edr-api", "kind": "secret-reference", "purpose": "opaque EDR token ref",
		"expected_secret_type": "api-token", "required_scope": "edr:read",
	})
	if rr := doStudioReq(t, env.handler, http.MethodPost, "/studio/tools/dependencies/bind", tokOp, "application/json", secBindBody, map[string]string{"X-CSRF-Token": csrfOp}); rr.Code != http.StatusCreated {
		t.Fatalf("dependencies/bind secret-ref expected 201, got %d: %s", rr.Code, rr.Body.String())
	}
	var bindResp StudioDependencyBinding
	_ = json.Unmarshal(rrBind.Body.Bytes(), &bindResp)
	depRefBody, _ := json.Marshal(map[string]any{"binding_id": bindResp.BindingID})
	if rr := doStudioReq(t, env.handler, http.MethodPost, "/studio/tools/dependencies/refresh", tokOp, "application/json", depRefBody, map[string]string{"X-CSRF-Token": csrfOp}); rr.Code != http.StatusOK {
		t.Fatalf("dependencies/refresh expected 200, got %d: %s", rr.Code, rr.Body.String())
	}
	eligBody, _ := json.Marshal(map[string]any{
		"tool_id": "tool-edr-http", "tool_version": "1.0.0", "require_available_reference": true,
		"bindings": validBindings,
	})
	if rr := doStudioReq(t, env.handler, http.MethodPost, "/studio/tools/eligibility", tokOp, "application/json", eligBody, map[string]string{"X-CSRF-Token": csrfOp}); rr.Code != http.StatusOK {
		t.Fatalf("POST /studio/tools/eligibility expected 200, got %d: %s", rr.Code, rr.Body.String())
	}

	// 7. Output Contract register + GET /studio/tools & /studio/tools/{id} HTML+JSON.
	outRegBody, _ := json.Marshal(map[string]any{
		"contract": map[string]any{
			"tool_id": "tool-edr-http", "tool_version": "1.0.0",
			"description": "EDR lookup output",
			"fields":      []map[string]any{{"name": "host_status", "functional_type": "string", "required": true}},
		},
	})
	if rr := doStudioReq(t, env.handler, http.MethodPost, "/studio/tools/outputs/register", tokOp, "application/json", outRegBody, map[string]string{"X-CSRF-Token": csrfOp}); rr.Code != http.StatusCreated {
		t.Fatalf("outputs/register expected 201, got %d: %s", rr.Code, rr.Body.String())
	}
	rrToolsHTML := doStudioReq(t, env.handler, http.MethodGet, "/studio/tools", tokOp, "", nil, nil)
	if rrToolsHTML.Code != http.StatusOK || !strings.Contains(rrToolsHTML.Body.String(), "tool-edr-http") {
		t.Fatalf("GET /studio/tools HTML failed: %d", rrToolsHTML.Code)
	}
	rrToolDetailHTML := doStudioReq(t, env.handler, http.MethodGet, "/studio/tools/tool-edr-http?version=1.0.0", tokOp, "", nil, nil)
	if rrToolDetailHTML.Code != http.StatusOK || !strings.Contains(rrToolDetailHTML.Body.String(), "AutoPromoted=false") || !strings.Contains(rrToolDetailHTML.Body.String(), "[restricted: ***]") {
		t.Fatalf("GET /studio/tools/tool-edr-http HTML failed: %d %s", rrToolDetailHTML.Code, rrToolDetailHTML.Body.String())
	}
	rrToolDetailJSON := doStudioReq(t, env.handler, http.MethodGet, "/studio/tools/tool-edr-http", tokOp, "", nil, map[string]string{"Accept": "application/json"})
	if rrToolDetailJSON.Code != http.StatusOK || !strings.Contains(rrToolDetailJSON.Body.String(), `"is_executable":false`) {
		t.Fatalf("GET /studio/tools/tool-edr-http JSON failed: %d", rrToolDetailJSON.Code)
	}

	// 8. Tool Calls prepare -> submit -> Control Room reconcile (forged 403 vs attested 200) -> handoff -> cancel -> HTML/JSON!
	prepCallBody, _ := json.Marshal(map[string]any{
		"tool_id": "tool-edr-http", "tool_version": "1.0.0",
		"caller_product": "Investigate", "caller_object_ref": "case-42",
		"reason": "triage host alert", "targets": []string{"srv-01.corp.local"},
		"bindings":       validBindings,
		"runtime_source": "rt-det-worker", "runtime_provider_refs": []string{"rt-det-worker"},
		"return_origin": "/investigate/cases/case-42", "require_available_reference": true,
	})
	rrPrepCall := doStudioReq(t, env.handler, http.MethodPost, "/studio/tool-calls/prepare", tokOp, "application/json", prepCallBody, map[string]string{"X-CSRF-Token": csrfOp})
	if rrPrepCall.Code != http.StatusCreated {
		t.Fatalf("tool-calls/prepare expected 201, got %d: %s", rrPrepCall.Code, rrPrepCall.Body.String())
	}
	var prepResp struct {
		ToolCall ToolCallRecord `json:"tool_call"`
	}
	_ = json.Unmarshal(rrPrepCall.Body.Bytes(), &prepResp)
	callID := prepResp.ToolCall.CallID

	subBody, _ := json.Marshal(map[string]any{"call_id": callID})
	if rr := doStudioReq(t, env.handler, http.MethodPost, "/studio/tool-calls/submit", tokOp, "application/json", subBody, map[string]string{"X-CSRF-Token": csrfOp}); rr.Code != http.StatusOK {
		t.Fatalf("tool-calls/submit expected 200, got %d: %s", rr.Code, rr.Body.String())
	}
	// STD-07: Forged reconcile without server reconciler header -> 403!
	recBody, _ := json.Marshal(map[string]any{
		"call_id": callID, "tool_id": "tool-edr-http", "tool_version": "1.0.0",
		"run_id": "run-http-1", "event_id": "ev-rec-1", "runtime_source": "rt-det-worker",
		"target_state": "running", "progress_percent": 50, "message": "scanning",
		"warnings": []string{"partial-telemetry"}, "event_time": env.now.Format(time.RFC3339),
	})
	if rr := doStudioReq(t, env.handler, http.MethodPost, "/studio/control-room/reconcile", tokOp, "application/json", recBody, map[string]string{"X-CSRF-Token": csrfOp}); rr.Code != http.StatusForbidden {
		t.Fatalf("forged reconcile expected 403, got %d", rr.Code)
	}
	if rr := doStudioReq(t, env.handler, http.MethodPost, "/studio/control-room/reconcile", tokOp, "application/json", recBody, map[string]string{
		"X-CSRF-Token": csrfOp, "X-Test-Server-Reconciler": "runtime-owner-1",
	}); rr.Code != http.StatusOK {
		t.Fatalf("attested reconcile expected 200, got %d: %s", rr.Code, rr.Body.String())
	}
	// GET /studio/tool-calls, /studio/tool-calls/{id}, /studio/control-room HTML & JSON.
	if rr := doStudioReq(t, env.handler, http.MethodGet, "/studio/tool-calls", tokOp, "", nil, nil); rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), callID) {
		t.Fatalf("GET /studio/tool-calls HTML failed: %d", rr.Code)
	}
	if rr := doStudioReq(t, env.handler, http.MethodGet, "/studio/tool-calls/"+callID, tokOp, "", nil, nil); rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), "AutoPromoted=false") {
		t.Fatalf("GET /studio/tool-calls/{id} HTML failed: %d", rr.Code)
	}
	if rr := doStudioReq(t, env.handler, http.MethodGet, "/studio/control-room", tokOp, "", nil, nil); rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), "run-http-1") {
		t.Fatalf("GET /studio/control-room HTML failed: %d", rr.Code)
	}
	if rr := doStudioReq(t, env.handler, http.MethodGet, "/studio/control-room", tokOp, "", nil, map[string]string{"Accept": "application/json"}); rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), `"auto_promoted":false`) {
		t.Fatalf("GET /studio/control-room JSON failed: %d", rr.Code)
	}
	// Handoff + Cancel.
	hBody, _ := json.Marshal(map[string]any{"call_id": callID, "destination_product": "Investigate"})
	if rr := doStudioReq(t, env.handler, http.MethodPost, "/studio/tool-calls/handoff", tokOp, "application/json", hBody, map[string]string{"X-CSRF-Token": csrfOp}); rr.Code != http.StatusOK {
		t.Fatalf("tool-calls/handoff expected 200, got %d: %s", rr.Code, rr.Body.String())
	}
	cBody, _ := json.Marshal(map[string]any{"call_id": callID, "reason": "analyst-stop"})
	if rr := doStudioReq(t, env.handler, http.MethodPost, "/studio/tool-calls/cancel", tokOp, "application/json", cBody, map[string]string{"X-CSRF-Token": csrfOp}); rr.Code != http.StatusOK {
		t.Fatalf("tool-calls/cancel expected 200, got %d: %s", rr.Code, rr.Body.String())
	}

	// 9. Adversarial negative checks: unauth 401, zero-priv 403 HTML/JSON, bad query 400, bad method 405, CSRF/Origin 403, offline 409, 415 media type.
	if rr := doStudioReq(t, env.handler, http.MethodGet, "/studio/library", "", "", nil, nil); rr.Code != http.StatusUnauthorized {
		t.Fatalf("unauth GET expected 401, got %d", rr.Code)
	}
	for _, route := range []string{"/studio/library", "/studio/tools", "/studio/tool-calls", "/studio/control-room"} {
		if rr := doStudioReq(t, env.handler, http.MethodGet, route, tokZero, "", nil, nil); rr.Code != http.StatusForbidden || !strings.Contains(rr.Body.String(), `data-ui-state="permission-denied"`) {
			t.Fatalf("zero-priv HTML %s expected 403, got %d", route, rr.Code)
		}
		if rr := doStudioReq(t, env.handler, http.MethodGet, route, tokZero, "", nil, map[string]string{"Accept": "application/json"}); rr.Code != http.StatusForbidden {
			t.Fatalf("zero-priv JSON %s expected 403, got %d", route, rr.Code)
		}
	}
	for _, bad := range []string{
		"/studio/library?tenant=tenant-b",
		"/studio/library?ui_state=bogus",
		"/studio/library?kind=not-a-kind",
		"/studio/tools?q=bad",
		"/studio/tools/bad..id",
		"/studio/tool-calls/bad..id",
	} {
		if rr := doStudioReq(t, env.handler, http.MethodGet, bad, tokOp, "", nil, nil); rr.Code != http.StatusBadRequest {
			t.Fatalf("bad GET %q expected 400, got %d", bad, rr.Code)
		}
	}
	if rr := doStudioReq(t, env.handler, http.MethodDelete, "/studio/tools", tokOp, "", nil, nil); rr.Code != http.StatusMethodNotAllowed {
		t.Fatalf("DELETE expected 405, got %d", rr.Code)
	}
	if rr := doStudioReq(t, env.handler, http.MethodGet, "/studio/tools/create", tokOp, "", nil, nil); rr.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET on POST route expected 405, got %d", rr.Code)
	}
	if rr := doStudioReq(t, env.handler, http.MethodGet, "/studio/unknown", tokOp, "", nil, nil); rr.Code != http.StatusNotFound {
		t.Fatalf("unknown route expected 404, got %d", rr.Code)
	}
	if rr := doStudioReq(t, env.handler, http.MethodPost, "/studio/tools/validate", tokOp, "application/json", valToolBody, map[string]string{"Origin": "https://evil.example", "X-CSRF-Token": csrfOp}); rr.Code != http.StatusForbidden {
		t.Fatalf("cross-origin expected 403, got %d", rr.Code)
	}
	if rr := doStudioReq(t, env.handler, http.MethodPost, "/studio/tools/validate", tokOp, "application/json", valToolBody, map[string]string{"Sec-Fetch-Site": "cross-site", "X-CSRF-Token": csrfOp}); rr.Code != http.StatusForbidden {
		t.Fatalf("cross-site expected 403, got %d", rr.Code)
	}
	if rr := doStudioReq(t, env.handler, http.MethodPost, "/studio/tools/validate", tokOp, "application/json", valToolBody, nil); rr.Code != http.StatusForbidden {
		t.Fatalf("missing CSRF expected 403, got %d", rr.Code)
	}
	if rr := doStudioReq(t, env.handler, http.MethodPost, "/studio/tools/validate", tokOp, "text/plain", valToolBody, map[string]string{"X-CSRF-Token": csrfOp}); rr.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("text/plain expected 415, got %d", rr.Code)
	}
	// Offline read-only mode disables HTML forms and rejects mutations with 409 Conflict.
	env.sessions.SetOffline("studio-op-1", "tenant-a", true)
	if rr := doStudioReq(t, env.handler, http.MethodGet, "/studio/tools", tokOp, "", nil, nil); rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), `data-ui-state="offline"`) {
		t.Fatalf("offline GET expected 200+offline, got %d", rr.Code)
	}
	if rr := doStudioReq(t, env.handler, http.MethodPost, "/studio/tools/update", tokOp, "application/json", updateToolBody, map[string]string{"X-CSRF-Token": csrfOp}); rr.Code != http.StatusConflict {
		t.Fatalf("offline mutation expected 409, got %d", rr.Code)
	}
}

func TestStudioHTTPOutputsEdgeCasesAndCoverage(t *testing.T) {
	env := newTestStudioHTTPStack(t)

	op := NewAuthContext("studio-op-1", "tenant-a", []string{"tenant-a"},
		PermStudioLibraryRead, PermStudioArtifactManage, PermStudioSkillRead, PermStudioSkillManage,
		PermCmdrStudioVersionRead, PermCmdrStudioVersionManage,
		PermStudioDeploymentManage, PermStudioControlRoomRead).
		WithEnvironment("env-prod", "env-prod")
	const tok = "tok-studio-cov-op-1"
	_ = env.sessions.RegisterSession(tok, op, env.now.Add(2*time.Hour))
	csrf := fetchStudioCSRF(t, env.handler, tok)

	// In-memory VerifiedStudioSessionResolver full round-trip + invalid auth checks.
	mem := NewVerifiedStudioSessionResolver()
	mem.WithClock(func() time.Time { return *env.now })
	if err := mem.RegisterSession("tok-mem-studio-1", op, env.now.Add(time.Hour)); err != nil {
		t.Fatalf("in-mem register: %v", err)
	}
	reqM := httptest.NewRequest(http.MethodGet, "/studio/library", http.NoBody)
	reqM.Header.Set("Authorization", "Bearer tok-mem-studio-1")
	if _, got, err := mem.ResolveStudioSession(reqM); err != nil || got.PrincipalID != "studio-op-1" {
		t.Fatalf("in-mem resolve: %v", err)
	}
	_ = mem.RevokeSession("tok-mem-studio-1")
	if _, _, err := mem.ResolveStudioSession(reqM); err == nil {
		t.Fatal("in-mem revoked must fail")
	}
	if _, _, err := mem.ResolveStudioSession(nil); err == nil {
		t.Fatal("nil request must fail")
	}
	badAuth := op
	badAuth.TenantID = "*"
	if err := mem.RegisterSession("tok-mem-bad", badAuth, env.now.Add(time.Hour)); err == nil {
		t.Fatal("wildcard tenant must fail")
	}
	badEnv := op
	badEnv.EnvironmentID = "*"
	if err := mem.RegisterSession("tok-mem-badenv", badEnv, env.now.Add(time.Hour)); err == nil {
		t.Fatal("wildcard env must fail")
	}

	// Empty state GETs across Library, Tools, Tool Calls, Control Room (HTML & JSON).
	for _, route := range []string{"/studio/library", "/studio/tools", "/studio/tool-calls", "/studio/control-room"} {
		rrJSON := doStudioReq(t, env.handler, http.MethodGet, route, tok, "", nil, map[string]string{"Accept": "application/json"})
		if rrJSON.Code != http.StatusOK || !strings.Contains(rrJSON.Body.String(), `"empty"`) {
			t.Fatalf("empty JSON %s expected 200+empty, got %d: %s", route, rrJSON.Code, rrJSON.Body.String())
		}
		rrHTML := doStudioReq(t, env.handler, http.MethodGet, route+"?return=/settings/context", tok, "", nil, nil)
		if rrHTML.Code != http.StatusOK || !strings.Contains(rrHTML.Body.String(), `data-ui-state="empty"`) {
			t.Fatalf("empty HTML %s expected 200+empty, got %d", route, rrHTML.Code)
		}
	}

	// Create tool + immutable v1.0.0 + bind deps + output contract + prepare/submit/reconcile completed ToolCall.
	createBody, _ := json.Marshal(map[string]any{
		"id": "tool-out-http", "name": "out-checker", "display_name": "Output Checker",
		"purpose": "Deterministic output check", "owner": map[string]any{"owner_id": "team-sec", "owner_name": "SecOps"},
		"execution_nature": "deterministic", "supported_operations": []string{"check"},
		"provider_refs": []map[string]any{{"provider_id": "rt-det-worker", "provider_type": "runtime-host"}},
		"dependencies":  []map[string]any{{"kind": "runtime", "ref_id": "rt-det-worker"}},
		"action_class":  0, "risk_classification": "low",
	})
	if rr := doStudioReq(t, env.handler, http.MethodPost, "/studio/tools/create", tok, "application/json", createBody, map[string]string{"X-CSRF-Token": csrf}); rr.Code != http.StatusCreated {
		t.Fatalf("create tool expected 201, got %d: %s", rr.Code, rr.Body.String())
	}
	baseTool, _ := env.unified.ToolStore().Get(context.Background(), "tenant-a", "tool-out-http")
	v1 := baseTool.Clone()
	v1.Version = VersionInfo{VersionID: "v-1.0.0", SemVer: "1.0.0", CreatedAt: *env.now, IsImmutable: true}
	v1.FunctionalState = ToolStateAvailableReference
	v1.InputContract = &ToolInputContract{ToolID: "tool-out-http", ToolVersion: "1.0.0", TenantID: "tenant-a", EnvironmentID: "env-prod"}
	if err := env.unified.ToolStore().RegisterVersion(context.Background(), v1); err != nil {
		t.Fatal(err)
	}
	rtBody, _ := json.Marshal(map[string]any{
		"tool_id": "tool-out-http", "tool_version": "1.0.0",
		"status": map[string]any{"is_available": true, "health_status": "available", "runtime_id": "rt-det-worker", "evidence_ref": "ev-rt-http-01", "checked_at": env.now.Format(time.RFC3339)},
	})
	if rr := doStudioReq(t, env.handler, http.MethodPost, "/studio/tools/runtime-availability", tok, "application/json", rtBody, map[string]string{
		"X-CSRF-Token": csrf, "X-Test-Server-Health-Reporter": "health-ctrl",
	}); rr.Code != http.StatusOK {
		t.Fatalf("runtime-availability expected 200, got %d: %s", rr.Code, rr.Body.String())
	}
	bindBody, _ := json.Marshal(map[string]any{
		"asset_id": "tool-out-http", "asset_kind": "tool", "asset_version": "1.0.0",
		"ref_id": "rt-det-worker", "kind": "runtime", "purpose": "runtime",
	})
	if rr := doStudioReq(t, env.handler, http.MethodPost, "/studio/tools/dependencies/bind", tok, "application/json", bindBody, map[string]string{"X-CSRF-Token": csrf}); rr.Code != http.StatusCreated {
		t.Fatalf("bind expected 201, got %d: %s", rr.Code, rr.Body.String())
	}
	outContractBody, _ := json.Marshal(map[string]any{
		"contract": map[string]any{
			"tool_id": "tool-out-http", "tool_version": "1.0.0", "description": "output check",
			"fields":        []map[string]any{{"name": "status", "functional_type": "string", "required": true}},
			"error_catalog": []map[string]any{{"code": "ERR_TIMEOUT", "category": "timeout", "description": "Timed out", "retryable": true, "default_state": "timeout"}},
		},
	})
	if rr := doStudioReq(t, env.handler, http.MethodPost, "/studio/tools/outputs/register", tok, "application/json", outContractBody, map[string]string{"X-CSRF-Token": csrf}); rr.Code != http.StatusCreated {
		t.Fatalf("outputs/register expected 201, got %d: %s", rr.Code, rr.Body.String())
	}

	// Prepare -> Submit -> Reconcile completed with output digest -> Evaluate -> ExplainError -> ConsumerLink!
	prepBody, _ := json.Marshal(map[string]any{
		"tool_id": "tool-out-http", "tool_version": "1.0.0",
		"caller_product": "Investigate", "caller_object_ref": "case-99",
		"reason": "check output", "runtime_source": "rt-det-worker",
		"runtime_provider_refs": []string{"rt-det-worker"},
		"return_origin":         "/investigate/cases/case-99", "require_available_reference": true,
	})
	rrPrep := doStudioReq(t, env.handler, http.MethodPost, "/studio/tool-calls/prepare", tok, "application/json", prepBody, map[string]string{"X-CSRF-Token": csrf})
	if rrPrep.Code != http.StatusCreated {
		t.Fatalf("prepare expected 201, got %d: %s", rrPrep.Code, rrPrep.Body.String())
	}
	var prepResp struct {
		ToolCall ToolCallRecord `json:"tool_call"`
	}
	_ = json.Unmarshal(rrPrep.Body.Bytes(), &prepResp)
	callID := prepResp.ToolCall.CallID

	subBody, _ := json.Marshal(map[string]any{"call_id": callID})
	_ = doStudioReq(t, env.handler, http.MethodPost, "/studio/tool-calls/submit", tok, "application/json", subBody, map[string]string{"X-CSRF-Token": csrf})
	recRunning, _ := json.Marshal(map[string]any{
		"call_id": callID, "tool_id": "tool-out-http", "tool_version": "1.0.0",
		"run_id": "run-out-1", "event_id": "ev-out-0", "runtime_source": "rt-det-worker",
		"target_state": "running", "progress_percent": 50, "message": "running",
		"freshness_ttl_seconds": 60, "event_time": env.now.Format(time.RFC3339),
	})
	if rr := doStudioReq(t, env.handler, http.MethodPost, "/studio/control-room/reconcile", tok, "application/json", recRunning, map[string]string{
		"X-CSRF-Token": csrf, "X-Test-Server-Reconciler": "runtime-owner-1",
	}); rr.Code != http.StatusOK {
		t.Fatalf("reconcile running expected 200, got %d: %s", rr.Code, rr.Body.String())
	}
	outStructured := map[string]any{"status": "clean"}
	outSummary := "Host clean"
	outDigest, dErr := computeCanonicalOutputDigest(ToolExecStateComplete, outStructured, outSummary, nil, nil, nil)
	if dErr != nil {
		t.Fatal(dErr)
	}
	recComplete, _ := json.Marshal(map[string]any{
		"call_id": callID, "tool_id": "tool-out-http", "tool_version": "1.0.0",
		"run_id": "run-out-1", "event_id": "ev-out-1", "runtime_source": "rt-det-worker",
		"target_state": "completed", "progress_percent": 100, "message": "done",
		"warnings": []string{"minor-warn"}, "output_digest": outDigest,
		"freshness_ttl_seconds": 60, "event_time": env.now.Format(time.RFC3339),
	})
	if rr := doStudioReq(t, env.handler, http.MethodPost, "/studio/control-room/reconcile", tok, "application/json", recComplete, map[string]string{
		"X-CSRF-Token": csrf, "X-Test-Server-Reconciler": "runtime-owner-1",
	}); rr.Code != http.StatusOK {
		t.Fatalf("reconcile completed expected 200, got %d: %s", rr.Code, rr.Body.String())
	}

	// Evaluate technical outcome + ExplainToolError + PrepareConsumerOutputLink (server-sealed).
	rawPayload := map[string]any{
		"state":           "complete",
		"structured_data": outStructured,
		"human_summary":   outSummary,
		"provenance": map[string]any{
			"call_id": callID, "run_id": "run-out-1", "tool_id": "tool-out-http",
			"tool_version": "1.0.0", "tenant_id": "tenant-a", "environment_id": "env-prod",
			"caller_principal_id": "studio-op-1", "runtime_source": "rt-det-worker",
			"correlation_id": prepResp.ToolCall.CorrelationID, "freshness_status": "fresh",
			"started_at": env.now.Format(time.RFC3339), "completed_at": env.now.Format(time.RFC3339),
		},
	}
	evalBody, _ := json.Marshal(map[string]any{
		"tool_id": "tool-out-http",
		"raw":     rawPayload,
	})
	rrEval := doStudioReq(t, env.handler, http.MethodPost, "/studio/tools/outputs/evaluate", tok, "application/json", evalBody, map[string]string{"X-CSRF-Token": csrf})
	if rrEval.Code != http.StatusOK || !strings.Contains(rrEval.Body.String(), `"auto_promoted":false`) {
		t.Fatalf("outputs/evaluate expected 200, got %d: %s", rrEval.Code, rrEval.Body.String())
	}
	var evalResp struct {
		Outcome *ToolExecutionOutcome `json:"outcome"`
	}
	_ = json.Unmarshal(rrEval.Body.Bytes(), &evalResp)
	linkBody, _ := json.Marshal(map[string]any{
		"tool_id": "tool-out-http", "target_product": "Investigate", "target_object_ref": "case-99", "raw": rawPayload,
	})
	if rr := doStudioReq(t, env.handler, http.MethodPost, "/studio/tools/outputs/consumer-link", tok, "application/json", linkBody, map[string]string{"X-CSRF-Token": csrf}); rr.Code != http.StatusForbidden {
		t.Fatalf("outputs/consumer-link without PermInvestigateArtifactRead expected 403, got %d", rr.Code)
	}
	env.sessions.GrantPermission("studio-op-1", "tenant-a", PermInvestigateArtifactRead)
	if rr := doStudioReq(t, env.handler, http.MethodPost, "/studio/tools/outputs/consumer-link", tok, "application/json", linkBody, map[string]string{"X-CSRF-Token": csrf}); rr.Code != http.StatusOK {
		t.Fatalf("outputs/consumer-link expected 200, got %d: %s", rr.Code, rr.Body.String())
	}
	errOutcome := *evalResp.Outcome
	errOutcome.State = ToolExecStateTimeout
	errOutcome.Error = &ExecutionError{Code: "ERR_TIMEOUT", Category: "timeout", Message: "timed out", Retryable: true}
	explBody, _ := json.Marshal(map[string]any{"outcome": &errOutcome})
	if rr := doStudioReq(t, env.handler, http.MethodPost, "/studio/tools/outputs/explain-error", tok, "application/json", explBody, map[string]string{"X-CSRF-Token": csrf}); rr.Code != http.StatusOK {
		t.Fatalf("outputs/explain-error expected 200, got %d: %s", rr.Code, rr.Body.String())
	}

	// Advance clock past freshness_ttl_seconds=60 on an active running call -> Control Room auto-detects partial-stale!
	rrPrep2 := doStudioReq(t, env.handler, http.MethodPost, "/studio/tool-calls/prepare", tok, "application/json", prepBody, map[string]string{"X-CSRF-Token": csrf})
	var prepResp2 struct {
		ToolCall ToolCallRecord `json:"tool_call"`
	}
	_ = json.Unmarshal(rrPrep2.Body.Bytes(), &prepResp2)
	callID2 := prepResp2.ToolCall.CallID
	subBody2, _ := json.Marshal(map[string]any{"call_id": callID2})
	_ = doStudioReq(t, env.handler, http.MethodPost, "/studio/tool-calls/submit", tok, "application/json", subBody2, map[string]string{"X-CSRF-Token": csrf})
	recRun2, _ := json.Marshal(map[string]any{
		"call_id": callID2, "tool_id": "tool-out-http", "tool_version": "1.0.0",
		"run_id": "run-out-2", "event_id": "ev-out-2", "runtime_source": "rt-det-worker",
		"target_state": "running", "progress_percent": 25, "message": "in-flight",
		"warnings": []string{"partial-feed"}, "freshness_ttl_seconds": 60,
		"event_time": env.now.Format(time.RFC3339),
	})
	_ = doStudioReq(t, env.handler, http.MethodPost, "/studio/control-room/reconcile", tok, "application/json", recRun2, map[string]string{
		"X-CSRF-Token": csrf, "X-Test-Server-Reconciler": "runtime-owner-1",
	})
	*env.now = env.now.Add(5 * time.Minute)
	rrCRStale := doStudioReq(t, env.handler, http.MethodGet, "/studio/control-room", tok, "", nil, map[string]string{"Accept": "application/json"})
	if rrCRStale.Code != http.StatusOK || !strings.Contains(rrCRStale.Body.String(), `"partial-stale"`) {
		t.Fatalf("Control Room stale+warning expected partial-stale, got %d: %s", rrCRStale.Code, rrCRStale.Body.String())
	}
	rrCallDetailJSON := doStudioReq(t, env.handler, http.MethodGet, "/studio/tool-calls/"+callID2, tok, "", nil, map[string]string{"Accept": "application/json"})
	if rrCallDetailJSON.Code != http.StatusOK || !strings.Contains(rrCallDetailJSON.Body.String(), `"stale"`) {
		t.Fatalf("ToolCall detail JSON expected stale, got %d: %s", rrCallDetailJSON.Code, rrCallDetailJSON.Body.String())
	}
	rrLibFilter := doStudioReq(t, env.handler, http.MethodGet, "/studio/library?kind=tool&q=out", tok, "", nil, map[string]string{"Accept": "application/json"})
	if rrLibFilter.Code != http.StatusOK || !strings.Contains(rrLibFilter.Body.String(), "tool-out-http") {
		t.Fatalf("Library kind+q filter JSON failed: %d", rrLibFilter.Code)
	}
	rrLibDetailJSON := doStudioReq(t, env.handler, http.MethodGet, "/studio/library/tool-out-http", tok, "", nil, map[string]string{"Accept": "application/json"})
	if rrLibDetailJSON.Code != http.StatusOK {
		t.Fatalf("Library detail JSON expected 200, got %d", rrLibDetailJSON.Code)
	}
	rrToolsJSON := doStudioReq(t, env.handler, http.MethodGet, "/studio/tools", tok, "", nil, map[string]string{"Accept": "application/json"})
	if rrToolsJSON.Code != http.StatusOK || !strings.Contains(rrToolsJSON.Body.String(), "tool-out-http") {
		t.Fatalf("GET /studio/tools JSON failed: %d", rrToolsJSON.Code)
	}
	rrCallsJSON := doStudioReq(t, env.handler, http.MethodGet, "/studio/tool-calls", tok, "", nil, map[string]string{"Accept": "application/json"})
	if rrCallsJSON.Code != http.StatusOK || !strings.Contains(rrCallsJSON.Body.String(), callID) {
		t.Fatalf("GET /studio/tool-calls JSON failed: %d", rrCallsJSON.Code)
	}

	// Edge cases: bad event_time -> 400; CSRF mismatch -> 403; duplicate Origin/Sec-Fetch-Site -> 403; trailing JSON -> 400; bad form int -> 400; helper checks.
	badTSRec, _ := json.Marshal(map[string]any{
		"call_id": callID, "event_id": "e2", "runtime_source": "rt-det-worker", "target_state": "running", "event_time": "bad-time",
	})
	if rr := doStudioReq(t, env.handler, http.MethodPost, "/studio/control-room/reconcile", tok, "application/json", badTSRec, map[string]string{
		"X-CSRF-Token": csrf, "X-Test-Server-Reconciler": "runtime-owner-1",
	}); rr.Code != http.StatusBadRequest {
		t.Fatalf("bad event_time expected 400, got %d", rr.Code)
	}
	misCSRF, _ := json.Marshal(map[string]any{"_csrf": csrf, "tool_id": "tool-out-http"})
	if rr := doStudioReq(t, env.handler, http.MethodPost, "/studio/tools/validate", tok, "application/json", misCSRF, map[string]string{
		"X-CSRF-Token": strings.Repeat("b", 64),
	}); rr.Code != http.StatusForbidden {
		t.Fatalf("CSRF mismatch expected 403, got %d", rr.Code)
	}
	if rr := doStudioReq(t, env.handler, http.MethodPost, "/studio/tools/validate", tok, "application/json", []byte(`{"tool_id":"x"}{"extra":1}`), map[string]string{
		"X-CSRF-Token": csrf,
	}); rr.Code != http.StatusBadRequest {
		t.Fatalf("trailing JSON expected 400, got %d", rr.Code)
	}
	if rr := doStudioReq(t, env.handler, http.MethodPost, "/studio/library/metadata", tok, "application/x-www-form-urlencoded",
		[]byte("_csrf="+csrf+"&asset_id=a&expected_revision=notint&reason=r"), nil); rr.Code != http.StatusBadRequest {
		t.Fatalf("bad form expected_revision expected 400, got %d", rr.Code)
	}
	// Map error helper branches + safeStudioReturnPath.
	for _, errIn := range []error{ErrExecutionBlocked, ErrConcurrencyConflict, ErrAssetNotFound, ErrAssetAlreadyExists, ErrImmutableAssetMutation, ErrRestrictedInput, ErrInvalidInput} {
		if mapStudioErrToEnvelope(errIn) == nil {
			t.Fatalf("expected non-nil envelope for %v", errIn)
		}
	}
	if isSyntacticallySafeStudioReturnPath("//evil.example") || isSyntacticallySafeStudioReturnPath("/studio/tools/invoke") {
		t.Fatal("isSyntacticallySafeStudioReturnPath failed unsafe/blocked checks")
	}
	sh := env.handler.(*studioHTTPHandler)
	if sh.authorizeReturnPath(context.Background(), op, "/studio/builder") != "" || sh.authorizeReturnPath(context.Background(), op, "/settings/secrets") != "" || sh.authorizeReturnPath(context.Background(), op, "/studio/library") != "/studio/library" {
		t.Fatal("authorizeReturnPath failed mounted/unmounted/foreign checks")
	}

	// Nil RuntimeHealthReporterResolver & RuntimeReconcilerResolver fail closed 403.
	hNoRes, err := NewStudioHTTPHandler(StudioHTTPConfig{
		Sessions:       env.sessions,
		LibraryFacade:  NewLibraryCatalogFacade(env.catalogSvc, nil),
		CatalogSvc:     env.catalogSvc,
		ToolStore:      env.unified.ToolStore(),
		ToolSvc:        env.toolSvc,
		ToolInputSvc:   NewDefaultToolInputService(env.unified.ToolStore()),
		ToolOutputSvc:  NewDefaultToolOutputService(NewInMemoryToolOutputContractStore(), env.unified.ToolStore()),
		EligibilitySvc: NewEligibilityService(env.unified.ToolStore(), nil),
		DependencySvc:  NewDependencyBoundaryService(nil, env.depSvc, env.secretSvc),
		ToolCallSvc:    NewToolCallService(NewInMemoryToolCallStore(), env.unified.ToolStore(), nil, nil),
		CSRFSecret:     env.csrfSecret,
	})
	if err != nil {
		t.Fatalf("hNoRes: %v", err)
	}
	if rr := doStudioReq(t, hNoRes, http.MethodPost, "/studio/tools/runtime-availability", tok, "application/json", rtBody, map[string]string{"X-CSRF-Token": csrf}); rr.Code != http.StatusForbidden {
		t.Fatalf("nil RuntimeHealthReporterResolver expected 403, got %d", rr.Code)
	}
	if rr := doStudioReq(t, hNoRes, http.MethodPost, "/studio/control-room/reconcile", tok, "application/json", recComplete, map[string]string{"X-CSRF-Token": csrf}); rr.Code != http.StatusForbidden {
		t.Fatalf("nil RuntimeReconcilerResolver expected 403, got %d", rr.Code)
	}

	// Render draft detail HTML form + exercise service error branches across GET & POST routes.
	_, _ = env.unified.CatalogStore().Create(context.Background(), &Asset{
		ID: "skill-draft-form", TenantID: "tenant-a", EnvironmentID: "env-prod",
		Type: AssetKindSkill, Name: "draft-form", DisplayName: "Draft Form",
		LifecycleState: LifecycleStateDraft, FunctionalState: FunctionalStateReady,
		Version: VersionInfo{VersionID: "v1", SemVer: "1.0.0"},
		Owner:   Owner{IsUnknown: true}, CreatedAt: *env.now, UpdatedAt: *env.now,
	})
	if rr := doStudioReq(t, env.handler, http.MethodGet, "/studio/library/skill/skill-draft-form", tok, "", nil, nil); rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), "/studio/library/metadata") {
		t.Fatalf("draft library detail HTML expected metadata form, got %d", rr.Code)
	}
	// GET 400/403/404 detail edge paths (including zero-priv HTML 403 on detail routes).
	zeroOp := NewAuthContext("zero-cov", "tenant-a", []string{"tenant-a"}).WithEnvironment("env-prod", "env-prod")
	_ = env.sessions.RegisterSession("tok-zero-cov-1", zeroOp, env.now.Add(time.Hour))
	for _, p := range []string{"/studio/library/skill-draft-form", "/studio/tools/tool-out-http", "/studio/tool-calls/" + callID2} {
		if rr := doStudioReq(t, env.handler, http.MethodGet, p, "tok-zero-cov-1", "", nil, nil); rr.Code != http.StatusForbidden {
			t.Fatalf("zero-priv detail %s expected 403, got %d", p, rr.Code)
		}
	}
	for _, p := range []string{"/studio/library/a/b/c", "/studio/library/badkind/id1", "/studio/library/bad..id"} {
		if rr := doStudioReq(t, env.handler, http.MethodGet, p, tok, "", nil, nil); rr.Code != http.StatusBadRequest {
			t.Fatalf("bad library path %s expected 400, got %d", p, rr.Code)
		}
	}
	for _, p := range []string{"/studio/tools/missing-tool", "/studio/tool-calls/missing-call"} {
		if rr := doStudioReq(t, env.handler, http.MethodGet, p, tok, "", nil, nil); rr.Code != http.StatusNotFound {
			t.Fatalf("missing detail %s expected 404, got %d", p, rr.Code)
		}
	}
	// POST service error branches (unknown/missing targets return deterministic 4xx envelopes).
	errPosts := []struct {
		path string
		body map[string]any
		hdrs map[string]string
	}{
		{"/studio/library/validate-metadata", map[string]any{"asset_id": "missing-id"}, nil},
		{"/studio/library/metadata", map[string]any{"asset_id": "missing-id", "expected_revision": 1, "reason": "r"}, nil},
		{"/studio/library/assign-owner", map[string]any{"asset_id": "missing-id", "expected_revision": 1, "reason": "r"}, nil},
		{"/studio/library/supersede", map[string]any{"older_asset_id": "missing-1", "newer_asset_id": "missing-2", "reason": "r"}, nil},
		{"/studio/library/clone-prep", map[string]any{"source_asset_id": "missing-1"}, nil},
		{"/studio/tools/create", map[string]any{"name": ""}, nil},
		{"/studio/tools/update", map[string]any{"tool_id": "missing-tool"}, nil},
		{"/studio/tools/validate", map[string]any{"tool_id": "missing-tool"}, nil},
		{"/studio/tools/runtime-availability", map[string]any{"tool_id": "missing-tool", "tool_version": "1.0.0"}, map[string]string{"X-Test-Server-Health-Reporter": "health-ctrl"}},
		{"/studio/tools/inputs/validate", map[string]any{"tool_id": "missing-tool", "tool_version": "1.0.0"}, nil},
		{"/studio/tools/inputs/prepare", map[string]any{"tool_id": "missing-tool", "tool_version": "1.0.0"}, nil},
		{"/studio/tools/outputs/register", map[string]any{"contract": map[string]any{"tool_id": ""}}, nil},
		{"/studio/tools/outputs/evaluate", map[string]any{"tool_id": "missing-tool"}, nil},
		{"/studio/tools/outputs/explain-error", map[string]any{}, nil},
		{"/studio/tools/outputs/consumer-link", map[string]any{"tool_id": "missing-tool"}, nil},
		{"/studio/tools/eligibility", map[string]any{"tool_id": "missing-tool", "tool_version": "1.0.0"}, nil},
		{"/studio/tools/dependencies/validate", map[string]any{"ref_id": "missing-ref", "kind": "bogus", "target_asset_kind": "tool"}, nil},
		{"/studio/tools/dependencies/bind", map[string]any{"asset_id": "missing-tool", "asset_kind": "tool", "asset_version": "1.0.0", "ref_id": "missing-ref", "kind": "runtime", "purpose": "p"}, nil},
		{"/studio/tools/dependencies/refresh", map[string]any{"binding_id": "missing-bind"}, nil},
		{"/studio/tool-calls/prepare", map[string]any{"tool_id": "missing-tool", "tool_version": "1.0.0"}, nil},
		{"/studio/tool-calls/submit", map[string]any{"call_id": "missing-call"}, nil},
		{"/studio/tool-calls/cancel", map[string]any{"call_id": "missing-call", "reason": "r"}, nil},
		{"/studio/tool-calls/handoff", map[string]any{"call_id": "missing-call", "destination_product": "Investigate"}, nil},
		{"/studio/control-room/reconcile", map[string]any{"call_id": "missing-call", "event_id": "e1", "runtime_source": "rt-det-worker", "target_state": "running", "event_time": env.now.Format(time.RFC3339)}, map[string]string{"X-Test-Server-Reconciler": "runtime-owner-1"}},
	}
	for _, ep := range errPosts {
		raw, _ := json.Marshal(ep.body)
		hdrs := map[string]string{"X-CSRF-Token": csrf}
		for k, v := range ep.hdrs {
			hdrs[k] = v
		}
		if rr := doStudioReq(t, env.handler, http.MethodPost, ep.path, tok, "application/json", raw, hdrs); rr.Code < 400 || rr.Code >= 500 {
			t.Fatalf("error POST %s expected 4xx, got %d: %s", ep.path, rr.Code, rr.Body.String())
		}
	}
}

func TestStudioHTTPL2Round2SecurityAndParityRegressions(t *testing.T) {
	env := newTestStudioHTTPStack(t)

	// P1-2: Dual-namespace alias RevokePermission revokes BOTH perm.cmdr-studio.deployment.manage AND perm.studio.deployment.manage!
	aliasOp := NewAuthContext("alias-op", "tenant-a", []string{"tenant-a"},
		PermStudioLibraryRead, "perm.cmdr-studio.deployment.manage").WithEnvironment("env-prod", "env-prod")
	const tokAlias = "tok-studio-alias-01"
	if err := env.sessions.RegisterSession(tokAlias, aliasOp, env.now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	env.sessions.RevokePermission("alias-op", "tenant-a", PermStudioDeploymentManage)
	reqA := httptest.NewRequest(http.MethodGet, "/studio/library", http.NoBody)
	reqA.Header.Set("Authorization", "Bearer "+tokAlias)
	_, resolvedA, err := env.sessions.ResolveStudioSession(reqA)
	if err != nil {
		t.Fatal(err)
	}
	if resolvedA.HasPermission(PermStudioDeploymentManage) {
		t.Fatal("P1-2: revoking canonical alias must revoke perm.cmdr-studio.deployment.manage")
	}

	// P1-3: Duplicate registration fails closed & pre-revoked token tombstone prevents future registration.
	if err := env.sessions.RegisterSession(tokAlias, aliasOp, env.now.Add(2*time.Hour)); err == nil {
		t.Fatal("P1-3: duplicate RegisterSession of existing token must fail closed")
	}
	_ = env.sessions.RevokeSession("tok-studio-tombstone-1")
	if err := env.sessions.RegisterSession("tok-studio-tombstone-1", aliasOp, env.now.Add(time.Hour)); err == nil {
		t.Fatal("P1-3: pre-revoked token tombstone must block registration")
	}

	op := NewAuthContext("studio-op-1", "tenant-a", []string{"tenant-a"},
		PermStudioLibraryRead, PermStudioArtifactManage, PermStudioSkillRead, PermStudioSkillManage,
		PermCmdrStudioVersionRead, PermCmdrStudioVersionManage, PermStudioDeploymentManage, PermStudioControlRoomRead).
		WithEnvironment("env-prod", "env-prod")
	const tok = "tok-studio-l2-op-1"
	if err := env.sessions.RegisterSession(tok, op, env.now.Add(2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	csrf := fetchStudioCSRF(t, env.handler, tok)

	// P1-4: Omitted or 0 expected_revision rejected 400 on /studio/library/metadata and /studio/library/assign-owner!
	_, _ = env.unified.CatalogStore().Create(context.Background(), &Asset{
		ID: "skill-cas-1", TenantID: "tenant-a", EnvironmentID: "env-prod",
		Type: AssetKindSkill, Name: "cas-skill", DisplayName: "CAS Skill",
		LifecycleState: LifecycleStateDraft, FunctionalState: FunctionalStateReady,
		Version:    VersionInfo{VersionID: "v1", SemVer: "1.0.0"},
		Parameters: []Parameter{{Name: "api_token", Type: "string", DefaultValue: "SENSITIVE-DEFAULT-LEAK-999"}},
		Owner:      Owner{OwnerID: "o1", OwnerName: "O1", DisplayName: "O1"},
		CreatedAt:  *env.now, UpdatedAt: *env.now,
	})
	for _, body := range []string{
		`{"asset_id":"skill-cas-1","display_name":"Overwrite","reason":"bypass"}`,
		`{"asset_id":"skill-cas-1","expected_revision":0,"display_name":"Overwrite","reason":"bypass"}`,
	} {
		if rr := doStudioReq(t, env.handler, http.MethodPost, "/studio/library/metadata", tok, "application/json", []byte(body), map[string]string{"X-CSRF-Token": csrf}); rr.Code != http.StatusBadRequest {
			t.Fatalf("P1-4: metadata without expected_revision>0 must fail 400, got %d: %s", rr.Code, rr.Body.String())
		}
	}
	for _, body := range []string{
		`{"asset_id":"skill-cas-1","new_owner":{"owner_id":"o2","owner_name":"O2"},"reason":"bypass"}`,
		`{"asset_id":"skill-cas-1","expected_revision":0,"new_owner":{"owner_id":"o2","owner_name":"O2"},"reason":"bypass"}`,
	} {
		if rr := doStudioReq(t, env.handler, http.MethodPost, "/studio/library/assign-owner", tok, "application/json", []byte(body), map[string]string{"X-CSRF-Token": csrf}); rr.Code != http.StatusBadRequest {
			t.Fatalf("P1-4: assign-owner without expected_revision>0 must fail 400, got %d: %s", rr.Code, rr.Body.String())
		}
	}

	// P1-5: Sensitive DefaultValue masked to "***" across Library detail, ClonePrep, Tools create/update/list/detail!
	rrAsset := doStudioReq(t, env.handler, http.MethodGet, "/studio/library/skill-cas-1", tok, "", nil, map[string]string{"Accept": "application/json"})
	if rrAsset.Code != http.StatusOK || strings.Contains(rrAsset.Body.String(), "SENSITIVE-DEFAULT-LEAK-999") || !strings.Contains(rrAsset.Body.String(), `"***"`) {
		t.Fatalf("P1-5: GET /studio/library/{id} leaked sensitive default: %s", rrAsset.Body.String())
	}
	cloneBody, _ := json.Marshal(map[string]any{"source_asset_id": "skill-cas-1"})
	rrClone := doStudioReq(t, env.handler, http.MethodPost, "/studio/library/clone-prep", tok, "application/json", cloneBody, map[string]string{"X-CSRF-Token": csrf})
	if rrClone.Code != http.StatusOK || strings.Contains(rrClone.Body.String(), "SENSITIVE-DEFAULT-LEAK-999") {
		t.Fatalf("P1-5: POST /studio/library/clone-prep leaked sensitive default: %s", rrClone.Body.String())
	}

	createSensitiveTool, _ := json.Marshal(map[string]any{
		"id": "tool-mask-1", "name": "mask-tool", "display_name": "Mask Tool",
		"purpose":          "Verify masking and version pinning",
		"owner":            map[string]any{"owner_id": "team-sec", "owner_name": "SecOps"},
		"execution_nature": "deterministic", "supported_operations": []string{"run-check"},
		"parameters":    []map[string]any{{"name": "client_secret", "type": "string", "default_value": "SECRET-DEF-VAL-123"}},
		"provider_refs": []map[string]any{{"provider_id": "rt-det-worker", "provider_type": "runtime-host"}},
		"dependencies":  []map[string]any{{"kind": "runtime", "ref_id": "rt-det-worker"}},
		"action_class":  0, "risk_classification": "low",
	})
	rrCr := doStudioReq(t, env.handler, http.MethodPost, "/studio/tools/create", tok, "application/json", createSensitiveTool, map[string]string{"X-CSRF-Token": csrf})
	if rrCr.Code != http.StatusCreated || strings.Contains(rrCr.Body.String(), "SECRET-DEF-VAL-123") {
		t.Fatalf("P1-5: POST /studio/tools/create leaked sensitive default: %d %s", rrCr.Code, rrCr.Body.String())
	}
	// Register v1.0.0 and v2.0.0 with distinct InputContract, OutputContract, and version-pinned DependencyBinding (P2-1).
	baseTool, _ := env.unified.ToolStore().Get(context.Background(), "tenant-a", "tool-mask-1")
	v1 := baseTool.Clone()
	v1.Version = VersionInfo{VersionID: "v-1.0.0", SemVer: "1.0.0", CreatedAt: *env.now, IsImmutable: true}
	v1.FunctionalState = ToolStateAvailableReference
	v1.InputContract = &ToolInputContract{
		ToolID: "tool-mask-1", ToolVersion: "1.0.0", TenantID: "tenant-a", EnvironmentID: "env-prod",
		Parameters: []InputParameterDefinition{{Name: "v1_token", FunctionalType: FunctionalTypeString, IsSensitive: true, DefaultValue: "SENSITIVE-V1-VAL"}},
	}
	v2 := baseTool.Clone()
	v2.Version = VersionInfo{VersionID: "v-2.0.0", SemVer: "2.0.0", CreatedAt: env.now.Add(time.Minute), IsImmutable: true}
	v2.FunctionalState = ToolStateAvailableReference
	v2.InputContract = &ToolInputContract{
		ToolID: "tool-mask-1", ToolVersion: "2.0.0", TenantID: "tenant-a", EnvironmentID: "env-prod",
		Parameters: []InputParameterDefinition{{Name: "v2_host", FunctionalType: FunctionalTypeString}},
	}
	_ = env.unified.ToolStore().RegisterVersion(context.Background(), v1)
	_ = env.unified.ToolStore().RegisterVersion(context.Background(), v2)
	// Register distinct output contracts for 1.0.0 and 2.0.0 and bind runtime to 1.0.0 only.
	for _, ver := range []string{"1.0.0", "2.0.0"} {
		ob, _ := json.Marshal(map[string]any{
			"contract": map[string]any{
				"tool_id": "tool-mask-1", "tool_version": ver, "description": "out-" + ver,
				"fields": []map[string]any{{"name": "f", "functional_type": "string", "required": true}},
			},
		})
		_ = doStudioReq(t, env.handler, http.MethodPost, "/studio/tools/outputs/register", tok, "application/json", ob, map[string]string{"X-CSRF-Token": csrf})
	}
	bb, _ := json.Marshal(map[string]any{
		"asset_id": "tool-mask-1", "asset_kind": "tool", "asset_version": "1.0.0",
		"ref_id": "rt-det-worker", "kind": "runtime", "purpose": "v1-runtime",
	})
	_ = doStudioReq(t, env.handler, http.MethodPost, "/studio/tools/dependencies/bind", tok, "application/json", bb, map[string]string{"X-CSRF-Token": csrf})
	// Set runtime availability on v2.0.0 (expires in 15m via depSvc), then inspect v1.0.0 pinned!
	rtV2, _ := json.Marshal(map[string]any{
		"tool_id": "tool-mask-1", "tool_version": "2.0.0",
		"status": map[string]any{"is_available": true, "health_status": "available", "runtime_id": "rt-det-worker", "evidence_ref": "ev-rt-http-01", "checked_at": env.now.Format(time.RFC3339)},
	})
	_ = doStudioReq(t, env.handler, http.MethodPost, "/studio/tools/runtime-availability", tok, "application/json", rtV2, map[string]string{
		"X-CSRF-Token": csrf, "X-Test-Server-Health-Reporter": "health-ctrl",
	})

	rrV1 := doStudioReq(t, env.handler, http.MethodGet, "/studio/tools/tool-mask-1?version=1.0.0", tok, "", nil, map[string]string{"Accept": "application/json"})
	if rrV1.Code != http.StatusOK {
		t.Fatalf("P2-1: GET ?version=1.0.0 expected 200, got %d: %s", rrV1.Code, rrV1.Body.String())
	}
	bodyV1 := rrV1.Body.String()
	if strings.Contains(bodyV1, "SENSITIVE-V1-VAL") || strings.Contains(bodyV1, "SECRET-DEF-VAL-123") {
		t.Fatalf("P1-5: GET /studio/tools/{id}?version=1.0.0 leaked sensitive defaults: %s", bodyV1)
	}
	if !strings.Contains(bodyV1, `"v1_token"`) || !strings.Contains(bodyV1, `"out-1.0.0"`) || !strings.Contains(bodyV1, `"v1-runtime"`) {
		t.Fatalf("P2-1: GET ?version=1.0.0 must return pinned 1.0.0 input/output contracts and bindings: %s", bodyV1)
	}
	rrV2 := doStudioReq(t, env.handler, http.MethodGet, "/studio/tools/tool-mask-1?version=2.0.0", tok, "", nil, map[string]string{"Accept": "application/json"})
	if strings.Contains(rrV2.Body.String(), `"v1-runtime"`) {
		t.Fatalf("P2-1: GET ?version=2.0.0 must not include v1.0.0-only binding: %s", rrV2.Body.String())
	}

	// P1-5: Advance clock past 15-minute runtime health expiry (keeping 2h session valid) -> GET /studio/tools projects stale!
	*env.now = env.now.Add(30 * time.Minute)
	rrToolsStale := doStudioReq(t, env.handler, http.MethodGet, "/studio/tools", tok, "", nil, map[string]string{"Accept": "application/json"})
	if rrToolsStale.Code != http.StatusOK || strings.Contains(rrToolsStale.Body.String(), "SECRET-DEF-VAL-123") || !strings.Contains(rrToolsStale.Body.String(), `"stale"`) {
		t.Fatalf("P1-5: GET /studio/tools after health expiry must project stale & mask defaults: %d %s", rrToolsStale.Code, rrToolsStale.Body.String())
	}
	*env.now = env.now.Add(-30 * time.Minute)

	// P2-2: authorizeReturnPath rejects blocked execution verbs, POST-only routes, and invalid 2-seg library kinds.
	shP2 := env.handler.(*studioHTTPHandler)
	for _, badRet := range []string{"/studio/tools/invoke", "/studio/tools/create", "/studio/library/bogus/asset-1", "/studio/library/metadata"} {
		if got := shP2.authorizeReturnPath(context.Background(), op, badRet); got != "" {
			t.Fatalf("P2-2: authorizeReturnPath must reject %s, got %q", badRet, got)
		}
	}

	// P2-3: Strict uint64 & boolean form parsing rejects trailing garbage and invalid booleans (400).
	if rr := doStudioReq(t, env.handler, http.MethodPost, "/studio/library/metadata", tok, "application/x-www-form-urlencoded",
		[]byte("_csrf="+csrf+"&asset_id=skill-cas-1&expected_revision=1abc&reason=r"), nil); rr.Code != http.StatusBadRequest {
		t.Fatalf("P2-3: expected_revision=1abc must fail 400, got %d", rr.Code)
	}
	if rr := doStudioReq(t, env.handler, http.MethodPost, "/studio/tools/inputs/validate", tok, "application/x-www-form-urlencoded",
		[]byte("_csrf="+csrf+"&tool_id=tool-mask-1&require_authoritative=yes"), nil); rr.Code != http.StatusBadRequest {
		t.Fatalf("P2-3: require_authoritative=yes must fail 400, got %d", rr.Code)
	}

	// P2-4: Cross-env client EnvironmentID fails 403 BEFORE consumer context attachment!
	crossEnvVal, _ := json.Marshal(map[string]any{"tool_id": "tool-mask-1", "tool_version": "1.0.0", "environment_id": "env-staging"})
	if rr := doStudioReq(t, env.handler, http.MethodPost, "/studio/tools/inputs/validate", tok, "application/json", crossEnvVal, map[string]string{"X-CSRF-Token": csrf}); rr.Code != http.StatusForbidden {
		t.Fatalf("P2-4: cross-env inputs/validate expected 403, got %d: %s", rr.Code, rr.Body.String())
	}

	// P3-1: JSON responses omit Access-Control-Allow-Origin and include CSP.
	if _, present := rrV1.Header()["Access-Control-Allow-Origin"]; present {
		t.Fatal("P3-1: Access-Control-Allow-Origin header must be omitted")
	}
	if !strings.Contains(rrV1.Header().Get("Content-Security-Policy"), "default-src 'none'") {
		t.Fatal("P3-1: JSON response must carry CSP header")
	}

	// P3-3: Case-insensitive Action/Verb keys trigger 400 execution-blocked!
	mixedVerb, _ := json.Marshal(map[string]any{"_csrf": csrf, "Action": "INVOKE", "tool_id": "tool-mask-1"})
	if rr := doStudioReq(t, env.handler, http.MethodPost, "/studio/tools/validate", tok, "application/json", mixedVerb, nil); rr.Code != http.StatusBadRequest || !strings.Contains(rr.Body.String(), `"execution-blocked"`) {
		t.Fatalf("P3-3: mixed-case Action=INVOKE expected 400 execution-blocked, got %d: %s", rr.Code, rr.Body.String())
	}

	// Additional defensive helper & boundary coverage (ensuring changed-file coverage comfortably exceeds 90%).
	if sanitizeToolForHTTP(nil) != nil || sanitizeAssetForHTTP(nil) != nil || maskSensitiveInputContract(nil) != nil {
		t.Fatal("nil sanitizers must return nil")
	}
	if len(studioPermissionAliases("")) != 0 {
		t.Fatal("blank permission alias must be empty")
	}
	if !IsStudioOffline(WithStudioOffline(nil, true)) || IsStudioOffline(nil) {
		t.Fatal("WithStudioOffline/IsStudioOffline nil safety failed")
	}
	if _, blocked := studioPathBlockedExecutionVerb("/other/invoke"); blocked {
		t.Fatal("non-studio path must not match studioPathBlockedExecutionVerb")
	}
	tenantScoped := NewAuthContext("tenant-op", "tenant-a", []string{"tenant-a"}, PermStudioLibraryRead).WithAuthorizedEnvironments("env-prod")
	if c := attachVerifiedStudioConsumerContext(nil, tenantScoped, "env-prod"); c == nil {
		t.Fatal("attachVerifiedStudioConsumerContext must handle nil ctx and visible effectiveEnv")
	}
	// Unauthenticated execution-verb path -> 401; duplicate Origin & Sec-Fetch-Site -> 403; form booleans true/false.
	if rr := doStudioReq(t, env.handler, http.MethodPost, "/studio/tools/invoke", "", "application/json", []byte(`{}`), nil); rr.Code != http.StatusUnauthorized {
		t.Fatalf("unauth /studio/tools/invoke expected 401, got %d", rr.Code)
	}
	reqDupO := httptest.NewRequest(http.MethodPost, "/studio/tools/validate", bytes.NewReader([]byte(`{"tool_id":"tool-mask-1"}`)))
	reqDupO.Host = "studio.cmdr.local"
	reqDupO.Header.Set("Authorization", "Bearer "+tok)
	reqDupO.Header.Set("Content-Type", "application/json")
	reqDupO.Header.Add("Origin", "http://studio.cmdr.local")
	reqDupO.Header.Add("Origin", "http://studio.cmdr.local")
	rrDupO := httptest.NewRecorder()
	env.handler.ServeHTTP(rrDupO, reqDupO)
	if rrDupO.Code != http.StatusForbidden {
		t.Fatalf("duplicate Origin expected 403, got %d", rrDupO.Code)
	}
	reqDupS := httptest.NewRequest(http.MethodPost, "/studio/tools/validate", bytes.NewReader([]byte(`{"tool_id":"tool-mask-1"}`)))
	reqDupS.Host = "studio.cmdr.local"
	reqDupS.Header.Set("Authorization", "Bearer "+tok)
	reqDupS.Header.Set("Content-Type", "application/json")
	reqDupS.Header.Add("Sec-Fetch-Site", "same-origin")
	reqDupS.Header.Add("Sec-Fetch-Site", "same-origin")
	rrDupS := httptest.NewRecorder()
	env.handler.ServeHTTP(rrDupS, reqDupS)
	if rrDupS.Code != http.StatusForbidden {
		t.Fatalf("duplicate Sec-Fetch-Site expected 403, got %d", rrDupS.Code)
	}
	// Strict form boolean false & true parsing.
	if rr := doStudioReq(t, env.handler, http.MethodPost, "/studio/tools/inputs/validate", tok, "application/x-www-form-urlencoded",
		[]byte("_csrf="+csrf+"&tool_id=tool-mask-1&tool_version=1.0.0&require_authoritative=false"), nil); rr.Code != http.StatusOK {
		t.Fatalf("form require_authoritative=false expected 200, got %d: %s", rr.Code, rr.Body.String())
	}
	// Cross-env 403 across remaining SET-06 POST endpoints.
	for _, ep := range []struct {
		path string
		body map[string]any
	}{
		{"/studio/tools/inputs/prepare", map[string]any{"tool_id": "tool-mask-1", "environment_id": "env-staging"}},
		{"/studio/tools/eligibility", map[string]any{"tool_id": "tool-mask-1", "tool_version": "1.0.0", "environment_id": "env-staging"}},
		{"/studio/tools/dependencies/validate", map[string]any{"ref_id": "rt-det-worker", "kind": "runtime", "target_asset_kind": "tool", "environment_id": "env-staging"}},
		{"/studio/tools/dependencies/bind", map[string]any{"asset_id": "tool-mask-1", "asset_kind": "tool", "asset_version": "1.0.0", "ref_id": "rt-det-worker", "kind": "runtime", "purpose": "p", "environment_id": "env-staging"}},
		{"/studio/tools/dependencies/refresh", map[string]any{"binding_id": "b1", "environment_id": "env-staging"}},
		{"/studio/tool-calls/prepare", map[string]any{"tool_id": "tool-mask-1", "tool_version": "1.0.0", "environment_id": "env-staging"}},
		{"/studio/tool-calls/submit", map[string]any{"call_id": "c1", "environment_id": "env-staging"}},
	} {
		raw, _ := json.Marshal(ep.body)
		if rr := doStudioReq(t, env.handler, http.MethodPost, ep.path, tok, "application/json", raw, map[string]string{"X-CSRF-Token": csrf}); rr.Code != http.StatusForbidden {
			t.Fatalf("P2-4 cross-env %s expected 403, got %d", ep.path, rr.Code)
		}
	}
	// Tool without explicit InputContract inspected by pinned version exercises projectToolInputContract.
	v3 := baseTool.Clone()
	v3.Version = VersionInfo{VersionID: "v-3.0.0", SemVer: "3.0.0", CreatedAt: env.now.Add(2 * time.Minute), IsImmutable: true}
	v3.InputContract = nil
	_ = env.unified.ToolStore().RegisterVersion(context.Background(), v3)
	if rr := doStudioReq(t, env.handler, http.MethodGet, "/studio/tools/tool-mask-1?version=3.0.0", tok, "", nil, map[string]string{"Accept": "application/json"}); rr.Code != http.StatusOK || strings.Contains(rr.Body.String(), "SECRET-DEF-VAL-123") {
		t.Fatalf("GET ?version=3.0.0 with derived InputContract failed: %d", rr.Code)
	}

	// R2-P1-1 Regressions:
	// (a) operations[*].output_parameters[*].default_value masked across create, update, list, and detail;
	// (b) non-canonical FunctionalType alias ("secret_reference") with non-keyword param name ("vault_binding", IsSensitive:false) masked everywhere!
	opOutToolBody, _ := json.Marshal(map[string]any{
		"id": "tool-r2p1", "name": "r2p1-tool", "display_name": "R2P1 Tool",
		"purpose":          "Verify operation output_parameters & alias masking",
		"owner":            map[string]any{"owner_id": "team-sec", "owner_name": "SecOps"},
		"execution_nature": "deterministic", "supported_operations": []string{"fetch"},
		"operations": []map[string]any{{
			"operation_id": "op-1", "name": "fetch",
			"output_parameters": []map[string]any{{"name": "vault_binding", "type": "secret_reference", "default_value": "RAW-OP-OUT-SECRET-999"}},
		}},
		"provider_refs": []map[string]any{{"provider_id": "rt-det-worker", "provider_type": "runtime-host"}},
		"dependencies":  []map[string]any{{"kind": "runtime", "ref_id": "rt-det-worker"}},
		"action_class":  0, "risk_classification": "low",
	})
	rrR2Cr := doStudioReq(t, env.handler, http.MethodPost, "/studio/tools/create", tok, "application/json", opOutToolBody, map[string]string{"X-CSRF-Token": csrf})
	if rrR2Cr.Code != http.StatusCreated || strings.Contains(rrR2Cr.Body.String(), "RAW-OP-OUT-SECRET-999") {
		t.Fatalf("R2-P1-1: POST /studio/tools/create leaked op output_parameters default: %d %s", rrR2Cr.Code, rrR2Cr.Body.String())
	}
	opOutUpdBody, _ := json.Marshal(map[string]any{
		"tool_id": "tool-r2p1",
		"operations": []map[string]any{{
			"operation_id": "op-1", "name": "fetch",
			"output_parameters": []map[string]any{{"name": "vault_binding", "type": "secret_ref", "default_value": "RAW-OP-OUT-UPD-888"}},
		}},
	})
	rrR2Upd := doStudioReq(t, env.handler, http.MethodPost, "/studio/tools/update", tok, "application/json", opOutUpdBody, map[string]string{"X-CSRF-Token": csrf})
	if rrR2Upd.Code != http.StatusOK || strings.Contains(rrR2Upd.Body.String(), "RAW-OP-OUT-UPD-888") {
		t.Fatalf("R2-P1-1: POST /studio/tools/update leaked op output_parameters default: %d %s", rrR2Upd.Code, rrR2Upd.Body.String())
	}
	// Register version 1.0.0 with non-canonical FunctionalType "secret_reference" & IsSensitive=false on non-keyword param "vault_binding".
	r2Base, _ := env.unified.ToolStore().Get(context.Background(), "tenant-a", "tool-r2p1")
	r2V1 := r2Base.Clone()
	r2V1.Version = VersionInfo{VersionID: "v-1.0.0", SemVer: "1.0.0", CreatedAt: env.now.Add(3 * time.Minute), IsImmutable: true}
	r2V1.InputContract = &ToolInputContract{
		ToolID: "tool-r2p1", ToolVersion: "1.0.0", TenantID: "tenant-a", EnvironmentID: "env-prod",
		Parameters: []InputParameterDefinition{
			{Name: "vault_binding", FunctionalType: FunctionalType("secret_reference"), IsSensitive: false, DefaultValue: "RAW-CONTRACT-SECRET-777"},
		},
	}
	if err := env.unified.ToolStore().RegisterVersion(context.Background(), r2V1); err != nil {
		t.Fatalf("register r2V1: %v", err)
	}
	for _, route := range []string{"/studio/tools", "/studio/tools/tool-r2p1", "/studio/tools/tool-r2p1?version=1.0.0"} {
		rrChk := doStudioReq(t, env.handler, http.MethodGet, route, tok, "", nil, map[string]string{"Accept": "application/json"})
		if rrChk.Code != http.StatusOK {
			t.Fatalf("R2-P1-1 GET %s expected 200, got %d", route, rrChk.Code)
		}
		body := rrChk.Body.String()
		for _, leaked := range []string{"RAW-OP-OUT-SECRET-999", "RAW-OP-OUT-UPD-888", "RAW-CONTRACT-SECRET-777"} {
			if strings.Contains(body, leaked) {
				t.Fatalf("R2-P1-1 GET %s leaked %s: %s", route, leaked, body)
			}
		}
		if !strings.Contains(body, `"***"`) {
			t.Fatalf("R2-P1-1 GET %s missing masked *** marker", route)
		}
	}
}

func TestStudioDurableSessionPermissionRevocationPersistsAcrossResolvers(t *testing.T) {
	storePath := filepath.Join(t.TempDir(), "durable-studio-sessions.json")
	now := time.Now().UTC().Truncate(time.Second)

	r1, err := NewDurableVerifiedStudioSessionResolver(storePath)
	if err != nil {
		t.Fatalf("open studio r1: %v", err)
	}
	r1.WithClock(func() time.Time { return now })

	rConcurrent, err := NewDurableVerifiedStudioSessionResolver(storePath)
	if err != nil {
		t.Fatalf("open studio rConcurrent: %v", err)
	}
	rConcurrent.WithClock(func() time.Time { return now })

	auth := NewAuthContext("studio-persist-op", "tenant-a", []string{"tenant-a"},
		PermStudioLibraryRead, PermStudioArtifactManage, PermStudioDeploymentManage, PermStudioControlRoomRead,
	).WithEnvironment("env-prod", "env-prod")
	const tok = "tok-studio-persist-rev-01"
	if err := r1.RegisterSession(tok, auth, now.Add(2*time.Hour)); err != nil {
		t.Fatalf("RegisterSession: %v", err)
	}

	// Revoke deployment-manage permission on r1; must survive process restart / second resolver.
	r1.RevokePermission("studio-persist-op", "tenant-a", PermStudioDeploymentManage)

	// Registering another session must preserve persisted permission overrides.
	other := NewAuthContext("studio-other-op", "tenant-a", []string{"tenant-a"}, PermStudioLibraryRead).
		WithEnvironment("env-prod", "env-prod")
	if err := r1.RegisterSession("tok-studio-persist-other", other, now.Add(2*time.Hour)); err != nil {
		t.Fatalf("RegisterSession other: %v", err)
	}

	rReopened, err := NewDurableVerifiedStudioSessionResolver(storePath)
	if err != nil {
		t.Fatalf("reopen studio rReopened: %v", err)
	}
	rReopened.WithClock(func() time.Time { return now })

	for name, res := range map[string]*VerifiedStudioSessionResolver{
		"reopened":   rReopened,
		"concurrent": rConcurrent,
	} {
		req := httptest.NewRequest(http.MethodGet, "/studio/tools", http.NoBody)
		req.Header.Set("Authorization", "Bearer "+tok)
		_, gotAuth, rErr := res.ResolveStudioSession(req)
		if rErr != nil {
			t.Fatalf("%s ResolveStudioSession failed: %v", name, rErr)
		}
		if gotAuth.HasPermission(PermStudioDeploymentManage) {
			t.Fatalf("%s resolver resurrected revoked PermStudioDeploymentManage: %+v", name, gotAuth.Permissions)
		}
		if !gotAuth.HasPermission(PermStudioLibraryRead) {
			t.Fatalf("%s resolver unexpectedly dropped PermStudioLibraryRead", name)
		}
	}

	// Re-granting on rReopened must persist and become visible to rConcurrent.
	rReopened.GrantPermission("studio-persist-op", "tenant-a", PermStudioDeploymentManage)
	reqAfterGrant := httptest.NewRequest(http.MethodGet, "/studio/tools", http.NoBody)
	reqAfterGrant.Header.Set("Authorization", "Bearer "+tok)
	_, gotAfterGrant, rErr := rConcurrent.ResolveStudioSession(reqAfterGrant)
	if rErr != nil {
		t.Fatalf("concurrent resolve after grant failed: %v", rErr)
	}
	if !gotAfterGrant.HasPermission(PermStudioDeploymentManage) {
		t.Fatalf("concurrent resolver did not observe persisted GrantPermission: %+v", gotAfterGrant.Permissions)
	}

	// Non-durable in-memory and corrupt permission_overrides fail closed.
	mem := NewVerifiedStudioSessionResolver()
	mem.RevokePermission("u1", "tenant-a", PermStudioDeploymentManage)
	mem.GrantPermission("u1", "tenant-a", PermStudioDeploymentManage)
	r1.RevokePermission("*", "tenant-a", PermStudioDeploymentManage)
	r1.GrantPermission("*", "tenant-a", PermStudioDeploymentManage)
	depAlias := resolvePermissionAlias(PermStudioDeploymentManage)
	if depAlias == "" {
		depAlias = PermStudioDeploymentManage
	}
	for name, badJSON := range map[string]string{
		"bad_scope":  fmt.Sprintf(`{"schema_version":1,"sessions":[],"permission_overrides":[{"principal_id":"*","tenant_id":"tenant-a","revoked":[%q]}]}`, PermStudioDeploymentManage),
		"dup_scope":  fmt.Sprintf(`{"schema_version":1,"sessions":[],"permission_overrides":[{"principal_id":"u1","tenant_id":"tenant-a","revoked":[%q]},{"principal_id":"u1","tenant_id":"tenant-a","granted":[%q]}]}`, PermStudioDeploymentManage, PermStudioLibraryRead),
		"empty_rev":  `{"schema_version":1,"sessions":[],"permission_overrides":[{"principal_id":"u1","tenant_id":"tenant-a","revoked":[""]}]}`,
		"empty_grnt": `{"schema_version":1,"sessions":[],"permission_overrides":[{"principal_id":"u1","tenant_id":"tenant-a","granted":[""]}]}`,
		"conflict":   fmt.Sprintf(`{"schema_version":1,"sessions":[],"permission_overrides":[{"principal_id":"u1","tenant_id":"tenant-a","revoked":[%q],"granted":[%q]}]}`, PermStudioDeploymentManage, depAlias),
	} {
		corruptPath := filepath.Join(t.TempDir(), name+".json")
		if err := os.WriteFile(corruptPath, []byte(badJSON), 0o600); err != nil {
			t.Fatalf("write corrupt %s: %v", name, err)
		}
		if _, err := NewDurableVerifiedStudioSessionResolver(corruptPath); err == nil {
			t.Fatalf("expected corrupt studio permission_overrides %s to fail closed", name)
		}
	}
}

func TestStudioBrowserHTMLToolCallFormBindingsAndCorrectionFlow(t *testing.T) {
	env := newTestStudioHTTPStack(t)
	admin := NewAuthContext("studio-op-1", "tenant-a", []string{"tenant-a"},
		PermStudioLibraryRead, PermStudioArtifactManage, PermStudioSkillRead, PermStudioSkillManage,
		PermStudioWorkflowRead, PermStudioWorkflowManage,
		PermCmdrStudioVersionRead, PermCmdrStudioVersionManage,
		PermStudioDeploymentManage, PermStudioControlRoomRead,
	).WithEnvironment("env-prod", "env-prod")
	const tok = "tok-studio-html-bindings"
	if err := env.sessions.RegisterSession(tok, admin, env.now.Add(2*time.Hour)); err != nil {
		t.Fatalf("RegisterSession: %v", err)
	}
	csrf := fetchStudioCSRF(t, env.handler, tok)

	// Create and register an available-reference Tool v1.0.0 with required inputs without defaults.
	createReqBody, _ := json.Marshal(map[string]any{
		"id": "tool-req-inputs", "name": "tool-req-inputs", "display_name": "Required Inputs Tool",
		"purpose":              "Verify browser HTML manual input bindings",
		"owner":                map[string]any{"owner_id": "team-sec", "owner_name": "SecOps"},
		"execution_nature":     "deterministic",
		"supported_operations": []string{"enrich"},
		"parameters": []map[string]any{
			{"name": "target_host", "type": "string", "required": true},
			{"name": "max_hops", "type": "integer", "required": true},
			{"name": "include_raw", "type": "boolean", "required": true},
			{"name": "case_ref", "type": "entity_reference", "required": true},
			{"name": "saved_query", "type": "query_asset_reference", "required": true},
			{"name": "api_key_ref", "type": "secret_reference", "required": true},
			{"name": "optional_note", "type": "string", "required": false},
		},
		"provider_refs":       []map[string]any{{"provider_id": "rt-det-worker", "provider_type": "runtime-host"}},
		"dependencies":        []map[string]any{{"kind": "runtime", "ref_id": "rt-det-worker"}},
		"action_class":        0,
		"risk_classification": "low",
	})
	if rr := doStudioReq(t, env.handler, http.MethodPost, "/studio/tools/create", tok, "application/json", createReqBody, map[string]string{"X-CSRF-Token": csrf}); rr.Code != http.StatusCreated {
		t.Fatalf("create tool-req-inputs expected 201, got %d: %s", rr.Code, rr.Body.String())
	}
	baseReqTool, err := env.unified.ToolStore().Get(context.Background(), "tenant-a", "tool-req-inputs")
	if err != nil || baseReqTool == nil {
		t.Fatalf("load tool-req-inputs: %v", err)
	}
	reqToolVer := baseReqTool.Clone()
	reqToolVer.Version = VersionInfo{VersionID: "v-1.0.0", SemVer: "1.0.0", CreatedAt: *env.now, IsImmutable: true}
	reqToolVer.FunctionalState = ToolStateAvailableReference
	reqToolVer.InputContract = &ToolInputContract{
		ToolID: "tool-req-inputs", ToolVersion: "1.0.0", TenantID: "tenant-a", EnvironmentID: "env-prod",
		Parameters: []InputParameterDefinition{
			{Name: "target_host", FunctionalType: FunctionalTypeString, Required: true},
			{Name: "max_hops", FunctionalType: FunctionalTypeInteger, Required: true},
			{Name: "include_raw", FunctionalType: FunctionalTypeBoolean, Required: true},
			{Name: "case_ref", FunctionalType: FunctionalTypeEntityRef, Required: true, EntityScope: &EntityScope{ExpectedTenant: "tenant-a", TargetKind: "case"}},
			{Name: "saved_query", FunctionalType: FunctionalTypeQueryAssetRef, Required: true},
			{Name: "api_key_ref", FunctionalType: FunctionalTypeSecretRef, Required: true, IsSensitive: true, SecretRefPolicy: &SecretRefPolicy{AllowedSecretTypes: []string{"api-token"}, RequiredScope: "edr:read", AllowPlaintext: false}},
			{Name: "severity_filter", FunctionalType: FunctionalTypeEnum, Required: false, AllowedValues: []any{"low", "high"}},
			{Name: "optional_note", FunctionalType: FunctionalTypeString, Required: false},
		},
	}
	if err := env.unified.ToolStore().RegisterVersion(context.Background(), reqToolVer); err != nil {
		t.Fatalf("register version reqToolVer: %v", err)
	}
	rtAvailBody, _ := json.Marshal(map[string]any{
		"tool_id": "tool-req-inputs", "tool_version": "1.0.0",
		"status": map[string]any{
			"is_available": true, "health_status": "available", "runtime_id": "rt-det-worker",
			"evidence_ref": "ev-rt-http-01", "checked_at": env.now.Format(time.RFC3339),
		},
	})
	if rr := doStudioReq(t, env.handler, http.MethodPost, "/studio/tools/runtime-availability", tok, "application/json", rtAvailBody, map[string]string{
		"X-CSRF-Token": csrf, "X-Test-Server-Health-Reporter": "health-ctrl",
	}); rr.Code != http.StatusOK {
		t.Fatalf("runtime-availability expected 200, got %d: %s", rr.Code, rr.Body.String())
	}

	// 1. GET /studio/tools/tool-req-inputs?version=1.0.0 HTML must render typed manual binding inputs for all parameters.
	rrToolHTML := doStudioReq(t, env.handler, http.MethodGet, "/studio/tools/tool-req-inputs?version=1.0.0", tok, "", nil, nil)
	if rrToolHTML.Code != http.StatusOK {
		t.Fatalf("GET tool detail HTML expected 200, got %d", rrToolHTML.Code)
	}
	toolHTML := rrToolHTML.Body.String()
	for _, want := range []string{
		`action="/studio/tool-calls/prepare"`,
		`data-binding-controls="true"`,
		`name="binding_0_name" value="target_host"`,
		`name="binding_1_name" value="max_hops"`,
		`name="binding_2_name" value="include_raw"`,
		`name="binding_3_entity_ref_id"`,
		`name="binding_4_query_asset_id"`,
		`name="binding_5_secret_ref_id"`,
		`<select name="binding_6_value">`,
	} {
		if !strings.Contains(toolHTML, want) {
			t.Fatalf("tool detail HTML missing %q", want)
		}
	}

	// 2. GET /studio/tool-calls HTML must expose manual typed binding controls too.
	rrListHTML := doStudioReq(t, env.handler, http.MethodGet, "/studio/tool-calls", tok, "", nil, nil)
	if rrListHTML.Code != http.StatusOK || !strings.Contains(rrListHTML.Body.String(), `name="binding_0_secret_ref_id"`) {
		t.Fatalf("GET /studio/tool-calls HTML missing manual binding controls: %d", rrListHTML.Code)
	}

	// 3. Submitting without required bindings creates a validation-pending call, and its HTML detail page renders the correction form!
	emptyForm := url.Values{
		"_csrf":             {csrf},
		"tool_id":           {"tool-req-inputs"},
		"tool_version":      {"1.0.0"},
		"caller_product":    {"Investigate"},
		"caller_object_ref": {"case:case-html-1"},
		"runtime_source":    {"rt-det-worker"},
		"return_origin":     {"/studio/tools/tool-req-inputs"},
		"reason":            {"initial empty browser submit"},
	}
	rrPend := doStudioReq(t, env.handler, http.MethodPost, "/studio/tool-calls/prepare", tok, "application/x-www-form-urlencoded", []byte(emptyForm.Encode()), nil)
	if rrPend.Code != http.StatusCreated {
		t.Fatalf("empty browser prepare expected 201 validation-pending record, got %d: %s", rrPend.Code, rrPend.Body.String())
	}
	var pendResp struct {
		ToolCall ToolCallRecord `json:"tool_call"`
	}
	if err := json.Unmarshal(rrPend.Body.Bytes(), &pendResp); err != nil {
		t.Fatalf("decode pending call: %v", err)
	}
	if pendResp.ToolCall.RequestState != CallReqStateValidationPending {
		t.Fatalf("expected validation-pending without bindings, got %q", pendResp.ToolCall.RequestState)
	}
	rrDetailHTML := doStudioReq(t, env.handler, http.MethodGet, "/studio/tool-calls/"+pendResp.ToolCall.CallID, tok, "", nil, nil)
	if rrDetailHTML.Code != http.StatusOK || !strings.Contains(rrDetailHTML.Body.String(), "Correct Input Bindings and Re-Prepare Call") || !strings.Contains(rrDetailHTML.Body.String(), `name="binding_5_secret_ref_id"`) {
		t.Fatalf("validation-pending detail HTML missing correction form: %d %s", rrDetailHTML.Code, rrDetailHTML.Body.String())
	}

	// 4. Submitting the browser HTML form WITH all required typed bindings produces a valid CallReqStatePrepared call!
	validForm := url.Values{
		"_csrf":                    {csrf},
		"tool_id":                  {"tool-req-inputs"},
		"tool_version":             {"1.0.0"},
		"caller_product":           {"Investigate"},
		"caller_object_ref":        {"case:case-html-1"},
		"runtime_source":           {"rt-det-worker"},
		"return_origin":            {"/studio/tools/tool-req-inputs"},
		"reason":                   {"browser manual typed bindings"},
		"binding_0_name":           {"target_host"},
		"binding_0_source_type":    {"literal"},
		"binding_0_type":           {"string"},
		"binding_0_value":          {"host-01.corp.local"},
		"binding_1_name":           {"max_hops"},
		"binding_1_source_type":    {"literal"},
		"binding_1_type":           {"integer"},
		"binding_1_value":          {"4"},
		"binding_2_name":           {"include_raw"},
		"binding_2_source_type":    {"literal"},
		"binding_2_type":           {"boolean"},
		"binding_2_value":          {"true"},
		"binding_3_name":           {"case_ref"},
		"binding_3_source_type":    {"entity-ref"},
		"binding_3_entity_ref_id":  {"case-html-1"},
		"binding_3_entity_kind":    {"case"},
		"binding_4_name":           {"saved_query"},
		"binding_4_source_type":    {"asset-ref"},
		"binding_4_query_asset_id": {"sq-html-1"},
		"binding_5_name":           {"api_key_ref"},
		"binding_5_source_type":    {"secret-ref"},
		"binding_5_secret_ref_id":  {"sec-edr-api"},
		"binding_5_secret_type":    {"api-token"},
		"binding_6_name":           {"optional_note"},
		"binding_6_source_type":    {"literal"},
		"binding_6_type":           {"string"},
		"binding_6_value":          {""},
	}
	rrPrep := doStudioReq(t, env.handler, http.MethodPost, "/studio/tool-calls/prepare", tok, "application/x-www-form-urlencoded", []byte(validForm.Encode()), nil)
	if rrPrep.Code != http.StatusCreated {
		t.Fatalf("browser form prepare with bindings expected 201, got %d: %s", rrPrep.Code, rrPrep.Body.String())
	}
	var okResp struct {
		ToolCall ToolCallRecord `json:"tool_call"`
	}
	if err := json.Unmarshal(rrPrep.Body.Bytes(), &okResp); err != nil {
		t.Fatalf("decode prepared call: %v", err)
	}
	if okResp.ToolCall.RequestState != CallReqStateReady {
		t.Fatalf("expected CallReqStateReady from browser HTML form bindings, got %q (errors=%v)", okResp.ToolCall.RequestState, okResp.ToolCall.Errors)
	}
	// Mark the browser-prepared call as submitted via form POST!
	submitForm := url.Values{"_csrf": {csrf}, "call_id": {okResp.ToolCall.CallID}}
	if rrSub := doStudioReq(t, env.handler, http.MethodPost, "/studio/tool-calls/submit", tok, "application/x-www-form-urlencoded", []byte(submitForm.Encode()), nil); rrSub.Code != http.StatusOK {
		t.Fatalf("browser submit after HTML form prepare expected 200, got %d: %s", rrSub.Code, rrSub.Body.String())
	}
	if len(okResp.ToolCall.SecretRefIDs) != 1 || okResp.ToolCall.SecretRefIDs[0] != "sec-edr-api" {
		t.Fatalf("expected opaque secret ref sec-edr-api captured, got %v", okResp.ToolCall.SecretRefIDs)
	}

	// 5. Adversarial form decoding checks: raw plaintext value on secret-ref, bad integer coercion, bad index, mixed payload -> 400!
	for name, badVals := range map[string]url.Values{
		"plaintext_on_secret_ref": {
			"_csrf": {csrf}, "tool_id": {"tool-req-inputs"}, "tool_version": {"1.0.0"},
			"caller_product": {"Investigate"}, "caller_object_ref": {"case:1"}, "runtime_source": {"rt-det-worker"},
			"return_origin": {"/studio/tool-calls"}, "reason": {"bad"},
			"binding_0_name": {"api_key_ref"}, "binding_0_source_type": {"secret-ref"},
			"binding_0_secret_ref_id": {"sec-studio-1"}, "binding_0_value": {"plaintext-secret-forbidden"},
		},
		"invalid_integer_coercion": {
			"_csrf": {csrf}, "tool_id": {"tool-req-inputs"}, "tool_version": {"1.0.0"},
			"caller_product": {"Investigate"}, "caller_object_ref": {"case:1"}, "runtime_source": {"rt-det-worker"},
			"return_origin": {"/studio/tool-calls"}, "reason": {"bad"},
			"binding_0_name": {"max_hops"}, "binding_0_source_type": {"literal"},
			"binding_0_type": {"integer"}, "binding_0_value": {"not-a-number"},
		},
		"out_of_range_binding_index": {
			"_csrf": {csrf}, "tool_id": {"tool-req-inputs"}, "tool_version": {"1.0.0"},
			"caller_product": {"Investigate"}, "caller_object_ref": {"case:1"}, "runtime_source": {"rt-det-worker"},
			"return_origin": {"/studio/tool-calls"}, "reason": {"bad"},
			"binding_99_name": {"target_host"}, "binding_99_value": {"x"},
		},
		"mixed_literal_and_secret_ref": {
			"_csrf": {csrf}, "tool_id": {"tool-req-inputs"}, "tool_version": {"1.0.0"},
			"caller_product": {"Investigate"}, "caller_object_ref": {"case:1"}, "runtime_source": {"rt-det-worker"},
			"return_origin": {"/studio/tool-calls"}, "reason": {"bad"},
			"binding_0_name": {"target_host"}, "binding_0_source_type": {"literal"},
			"binding_0_value": {"host-1"}, "binding_0_secret_ref_id": {"sec-edr-api"},
		},
		"unknown_binding_field": {
			"_csrf": {csrf}, "tool_id": {"tool-req-inputs"}, "tool_version": {"1.0.0"},
			"caller_product": {"Investigate"}, "caller_object_ref": {"case:1"}, "runtime_source": {"rt-det-worker"},
			"return_origin": {"/studio/tool-calls"}, "reason": {"bad"},
			"binding_0_bogus": {"x"},
		},
		"malformed_binding_key": {
			"_csrf": {csrf}, "tool_id": {"tool-req-inputs"}, "tool_version": {"1.0.0"},
			"caller_product": {"Investigate"}, "caller_object_ref": {"case:1"}, "runtime_source": {"rt-det-worker"},
			"return_origin": {"/studio/tool-calls"}, "reason": {"bad"},
			"binding_no_sep": {"x"},
		},
		"payload_without_name": {
			"_csrf": {csrf}, "tool_id": {"tool-req-inputs"}, "tool_version": {"1.0.0"},
			"caller_product": {"Investigate"}, "caller_object_ref": {"case:1"}, "runtime_source": {"rt-det-worker"},
			"return_origin": {"/studio/tool-calls"}, "reason": {"bad"},
			"binding_0_value": {"orphan"},
		},
		"unknown_source_type": {
			"_csrf": {csrf}, "tool_id": {"tool-req-inputs"}, "tool_version": {"1.0.0"},
			"caller_product": {"Investigate"}, "caller_object_ref": {"case:1"}, "runtime_source": {"rt-det-worker"},
			"return_origin": {"/studio/tool-calls"}, "reason": {"bad"},
			"binding_0_name": {"target_host"}, "binding_0_source_type": {"bogus-src"}, "binding_0_value": {"x"},
		},
		"entity_ref_with_literal_value": {
			"_csrf": {csrf}, "tool_id": {"tool-req-inputs"}, "tool_version": {"1.0.0"},
			"caller_product": {"Investigate"}, "caller_object_ref": {"case:1"}, "runtime_source": {"rt-det-worker"},
			"return_origin": {"/studio/tool-calls"}, "reason": {"bad"},
			"binding_0_name": {"case_ref"}, "binding_0_source_type": {"entity-ref"}, "binding_0_value": {"x"},
		},
		"asset_ref_with_literal_value": {
			"_csrf": {csrf}, "tool_id": {"tool-req-inputs"}, "tool_version": {"1.0.0"},
			"caller_product": {"Investigate"}, "caller_object_ref": {"case:1"}, "runtime_source": {"rt-det-worker"},
			"return_origin": {"/studio/tool-calls"}, "reason": {"bad"},
			"binding_0_name": {"saved_query"}, "binding_0_source_type": {"asset-ref"}, "binding_0_value": {"x"},
		},
		"invalid_number_coercion": {
			"_csrf": {csrf}, "tool_id": {"tool-req-inputs"}, "tool_version": {"1.0.0"},
			"caller_product": {"Investigate"}, "caller_object_ref": {"case:1"}, "runtime_source": {"rt-det-worker"},
			"return_origin": {"/studio/tool-calls"}, "reason": {"bad"},
			"binding_0_name": {"score"}, "binding_0_type": {"number"}, "binding_0_value": {"nan-val"},
		},
		"invalid_boolean_coercion": {
			"_csrf": {csrf}, "tool_id": {"tool-req-inputs"}, "tool_version": {"1.0.0"},
			"caller_product": {"Investigate"}, "caller_object_ref": {"case:1"}, "runtime_source": {"rt-det-worker"},
			"return_origin": {"/studio/tool-calls"}, "reason": {"bad"},
			"binding_0_name": {"include_raw"}, "binding_0_type": {"boolean"}, "binding_0_value": {"yes"},
		},
		"invalid_json_array_coercion": {
			"_csrf": {csrf}, "tool_id": {"tool-req-inputs"}, "tool_version": {"1.0.0"},
			"caller_product": {"Investigate"}, "caller_object_ref": {"case:1"}, "runtime_source": {"rt-det-worker"},
			"return_origin": {"/studio/tool-calls"}, "reason": {"bad"},
			"binding_0_name": {"items"}, "binding_0_type": {"array"}, "binding_0_value": {"[broken"},
		},
	} {
		rrBad := doStudioReq(t, env.handler, http.MethodPost, "/studio/tool-calls/prepare", tok, "application/x-www-form-urlencoded", []byte(badVals.Encode()), nil)
		if rrBad.Code != http.StatusBadRequest {
			t.Fatalf("adversarial form %s expected 400, got %d: %s", name, rrBad.Code, rrBad.Body.String())
		}
	}

	// Direct unit verification of coerceFormLiteralBindingValue for number, false boolean, and JSON array/object.
	if v, ok := coerceFormLiteralBindingValue("number", "3.14"); !ok || v.(float64) != 3.14 {
		t.Fatalf("number coercion failed: %v %v", v, ok)
	}
	if v, ok := coerceFormLiteralBindingValue("boolean", "false"); !ok || v.(bool) != false {
		t.Fatalf("false boolean coercion failed: %v %v", v, ok)
	}
	if v, ok := coerceFormLiteralBindingValue("array", `["a","b"]`); !ok || len(v.([]any)) != 2 {
		t.Fatalf("array coercion failed: %v %v", v, ok)
	}
	if v, ok := coerceFormLiteralBindingValue("object", `{"k":"v"}`); !ok || v.(map[string]any)["k"] != "v" {
		t.Fatalf("object coercion failed: %v %v", v, ok)
	}
}
