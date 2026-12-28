package platformsettings

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	contextenvelope "github.com/tobianahillel-afk/cmdr/product-runtime/context-envelope"
)

type stubSettingsForeignReturnAuth struct {
	allow bool
}

func (s *stubSettingsForeignReturnAuth) AuthorizeReturnRoute(_ context.Context, _ contextenvelope.ReturnRouteAuthRequest) (contextenvelope.ReturnRouteAuthDecision, error) {
	return contextenvelope.ReturnRouteAuthDecision{Allowed: s.allow}, nil
}

func TestF04_SettingsHTMLPRGWorkflowErrorsDoubleSubmitAndJSONCompat(t *testing.T) {
	h, sessions, _, _, _, csrfSecret, nowPtr := newTestSettingsHTTPStack(t)
	now := *nowPtr

	adminAuth := testAdminAuth("admin-prg", "tenant-a", "env-prod")
	adminAuth.StepUpVerified = true
	adminAuth.StepUpVerifiedAt = now.Add(-2 * time.Minute)
	approverAuth := testAdminAuth("approver-prg", "tenant-a", "env-prod")
	approverAuth.StepUpVerified = true
	approverAuth.StepUpVerifiedAt = now.Add(-2 * time.Minute)
	offlineAuth := testAdminAuth("offline-prg", "tenant-a", "env-prod")
	offlineAuth.Offline = true

	if err := sessions.RegisterSession("tok-admin-prg", adminAuth, now.Add(time.Hour)); err != nil {
		t.Fatalf("RegisterSession admin: %v", err)
	}
	if err := sessions.RegisterSession("tok-approver-prg", approverAuth, now.Add(time.Hour)); err != nil {
		t.Fatalf("RegisterSession approver: %v", err)
	}
	if err := sessions.RegisterSession("tok-offline-prg", offlineAuth, now.Add(time.Hour)); err != nil {
		t.Fatalf("RegisterSession offline: %v", err)
	}
	sessions.SetStepUp("admin-prg", "tenant-a", true, now, "mfa-admin-prg")
	sessions.SetStepUp("approver-prg", "tenant-a", true, now, "mfa-approver-prg")

	csrfFor := func(tok string, a AuthContext) string {
		r := httptest.NewRequest(http.MethodGet, "https://cmdr.local/settings/secrets", nil)
		r.Header.Set("Authorization", "Bearer "+tok)
		return ComputeSettingsCSRFTokenForRequest(csrfSecret, a, r)
	}
	csrfAdmin := csrfFor("tok-admin-prg", adminAuth)
	csrfApprover := csrfFor("tok-approver-prg", approverAuth)
	csrfOffline := csrfFor("tok-offline-prg", offlineAuth)

	postForm := func(path, tok, accept string, vals url.Values) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "https://cmdr.local"+path, strings.NewReader(vals.Encode()))
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if accept != "" {
			req.Header.Set("Accept", accept)
		}
		req.Header.Set("Origin", "https://cmdr.local")
		req.Header.Set("Sec-Fetch-Site", "same-origin")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	getPage := func(path, tok string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "https://cmdr.local"+path, nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Accept", "text/html")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// Wire a server-side foreign return authorizer to verify F06 cross-product return authorization in PRG flows.
	foreignReg, _ := contextenvelope.NewRouteRegistry(append(SettingsMountedRoutes(),
		contextenvelope.RouteEntry{Path: "/studio/tools", OwnerModule: "studio-catalog", Product: "studio", SurfaceKind: contextenvelope.SurfaceMountedHTTP, Methods: []string{"GET"}},
		contextenvelope.RouteEntry{Path: "/studio/skills", OwnerModule: "studio-catalog", Product: "studio", SurfaceKind: contextenvelope.SurfaceMountedHTTP, Methods: []string{"GET"}},
	)...)
	h.(*settingsHTTPHandler).cfg.ReturnRouteAuthorizerResolver = func(_ context.Context, _ AuthContext, _ string) (contextenvelope.ReturnRouteAuthorizer, *contextenvelope.RouteRegistry) {
		return &stubSettingsForeignReturnAuth{allow: true}, foreignReg
	}

	// 1. Rendered secrets page embeds _ui_flow=prg and _return on forms.
	listRec := getPage("/settings/secrets?return=/studio/tools", "tok-admin-prg")
	if listRec.Code != http.StatusOK || !strings.Contains(listRec.Body.String(), `name="_ui_flow" value="prg"`) ||
		!strings.Contains(listRec.Body.String(), `name="_return" value="/studio/tools"`) {
		t.Fatalf("expected rendered form with _ui_flow=prg and _return, got %d %s", listRec.Code, listRec.Body.String())
	}

	// 2. Context project HTML form -> 303 See Other to /settings/context?notice=context-projected&return=/studio/tools.
	rCtx := postForm("/settings/context/project", "tok-admin-prg", "text/html", url.Values{
		"_csrf": {csrfAdmin}, "_ui_flow": {"prg"}, "_return": {"/studio/tools"},
		"source_product": {"Platform Settings"}, "destination_product": {"Platform Settings"}, "return_origin": {"/settings/context"},
	})
	if rCtx.Code != http.StatusSeeOther || !strings.Contains(rCtx.Header().Get("Location"), "notice=context-projected") ||
		!strings.Contains(rCtx.Header().Get("Location"), "return=%2Fstudio%2Ftools") {
		t.Fatalf("context project PRG failed: %d loc=%q body=%s", rCtx.Code, rCtx.Header().Get("Location"), rCtx.Body.String())
	}
	if fCtx := getPage(rCtx.Header().Get("Location"), "tok-admin-prg"); fCtx.Code != http.StatusOK || !strings.Contains(fCtx.Body.String(), `data-ui-notice="context-projected"`) {
		t.Fatalf("followed context PRG missing confirmation banner: %d", fCtx.Code)
	}

	// 3. Secret register -> 303 to detail, validate -> 303, transition (by approver SoD) -> 303, double-submit transition -> 409 HTML!
	rReg := postForm("/settings/secrets/register", "tok-admin-prg", "text/html", url.Values{
		"_csrf": {csrfAdmin}, "_ui_flow": {"prg"}, "_return": {"/studio/tools"},
		"ref_id": {"sec-prg-1"}, "secret_type": {"api-token"}, "opaque_locator": {"vault://prod/sec-prg-1"},
		"purpose": {"edr-connector"}, "reason": {"register via browser"},
	})
	if rReg.Code != http.StatusSeeOther || !strings.HasPrefix(rReg.Header().Get("Location"), "/settings/secrets/sec-prg-1?") ||
		!strings.Contains(rReg.Header().Get("Location"), "notice=secret-registered") {
		t.Fatalf("secret register PRG failed: %d loc=%q body=%s", rReg.Code, rReg.Header().Get("Location"), rReg.Body.String())
	}
	if fSec := getPage(rReg.Header().Get("Location"), "tok-admin-prg"); fSec.Code != http.StatusOK ||
		!strings.Contains(fSec.Body.String(), `data-ui-notice="secret-registered"`) ||
		!strings.Contains(fSec.Body.String(), `data-context="return-link"`) {
		t.Fatalf("followed secret detail missing notice/return: %d", fSec.Code)
	}

	rVal := postForm("/settings/secrets/validate", "tok-admin-prg", "text/html", url.Values{
		"_csrf": {csrfAdmin}, "_ui_flow": {"prg"}, "ref_id": {"sec-prg-1"},
	})
	if rVal.Code != http.StatusSeeOther || !strings.Contains(rVal.Header().Get("Location"), "notice=secret-validated") {
		t.Fatalf("secret validate PRG failed: %d loc=%q", rVal.Code, rVal.Header().Get("Location"))
	}

	transVals := url.Values{
		"_csrf": {csrfApprover}, "_ui_flow": {"prg"}, "_return": {"/studio/tools"},
		"ref_id": {"sec-prg-1"}, "expected_version": {"1"}, "target_state": {"active"}, "reason": {"activate ref"},
	}
	rTrans := postForm("/settings/secrets/transition", "tok-approver-prg", "text/html", transVals)
	if rTrans.Code != http.StatusSeeOther || !strings.Contains(rTrans.Header().Get("Location"), "notice=secret-transitioned") {
		t.Fatalf("secret transition PRG failed: %d loc=%q body=%s", rTrans.Code, rTrans.Header().Get("Location"), rTrans.Body.String())
	}
	// Double-submit stale version -> 409 HTML conflict banner (NEVER raw JSON)!
	rDouble := postForm("/settings/secrets/transition", "tok-approver-prg", "text/html", transVals)
	if rDouble.Code != http.StatusConflict || !strings.Contains(rDouble.Header().Get("Content-Type"), "text/html") ||
		!strings.Contains(rDouble.Body.String(), `data-ui-state="error"`) || !strings.Contains(rDouble.Body.String(), `data-action="back-to-surface"`) {
		t.Fatalf("double-submit expected 409 HTML, got %d ct=%s body=%s", rDouble.Code, rDouble.Header().Get("Content-Type"), rDouble.Body.String())
	}

	// Secret handoff PRG -> 303.
	rHandoff := postForm("/settings/secrets/handoff", "tok-approver-prg", "text/html", url.Values{
		"_csrf": {csrfApprover}, "_ui_flow": {"prg"},
		"ref_id": {"sec-prg-1"}, "operation": {"rotate-underlying-secret"},
		"target_technical_owner": {"vault-owner-1"}, "reason": {"scheduled rotation"},
	})
	if rHandoff.Code != http.StatusSeeOther || !strings.Contains(rHandoff.Header().Get("Location"), "notice=secret-handoff-prepared") {
		t.Fatalf("secret handoff PRG failed: %d loc=%q body=%s", rHandoff.Code, rHandoff.Header().Get("Location"), rHandoff.Body.String())
	}

	// 4. Dependency upsert + revoke PRG preserving _kind and _return!
	rDep := postForm("/settings/dependencies/upsert", "tok-admin-prg", "text/html", url.Values{
		"_csrf": {csrfAdmin}, "_ui_flow": {"prg"}, "_return": {"/studio/tools"}, "_kind": {"provider"},
		"ref_id": {"dep-prg-1"}, "kind": {"provider"}, "display_name": {"SIEM Provider"},
		"health_state": {"available"}, "authoritative_source": {"health-svc"}, "evidence_ref": {"ev-h1"},
	})
	if rDep.Code != http.StatusSeeOther || !strings.Contains(rDep.Header().Get("Location"), "/settings/dependencies/dep-prg-1") ||
		!strings.Contains(rDep.Header().Get("Location"), "notice=dependency-upserted") {
		t.Fatalf("dep upsert PRG failed: %d loc=%q body=%s", rDep.Code, rDep.Header().Get("Location"), rDep.Body.String())
	}
	rRev := postForm("/settings/dependencies/revoke", "tok-admin-prg", "text/html", url.Values{
		"_csrf": {csrfAdmin}, "_ui_flow": {"prg"}, "ref_id": {"dep-prg-1"},
		"expected_version": {"1"}, "revoked": {"true"}, "reason": {"decommissioned"},
	})
	if rRev.Code != http.StatusSeeOther || !strings.Contains(rRev.Header().Get("Location"), "notice=dependency-revocation-updated") {
		t.Fatalf("dep revoke PRG failed: %d loc=%q body=%s", rRev.Code, rRev.Header().Get("Location"), rRev.Body.String())
	}

	// 5. Raw secret rejection (400 HTML), offline mutation (409 HTML), invalid CSRF (403 HTML), invalid notice (400).
	rawSyntheticTok := "ghp_" + strings.Repeat("1234abcd", 4) + "9999"
	rRaw := postForm("/settings/secrets/register", "tok-admin-prg", "text/html", url.Values{
		"_csrf": {csrfAdmin}, "_ui_flow": {"prg"},
		"ref_id": {"sec-raw-bad"}, "secret_type": {"api-token"},
		"opaque_locator": {rawSyntheticTok},
		"purpose":        {"bad"}, "reason": {"bad"},
	})
	if rRaw.Code != http.StatusBadRequest || !strings.Contains(rRaw.Header().Get("Content-Type"), "text/html") ||
		strings.Contains(rRaw.Body.String(), rawSyntheticTok) {
		t.Fatalf("raw secret HTML error failed: %d ct=%s", rRaw.Code, rRaw.Header().Get("Content-Type"))
	}
	rOff := postForm("/settings/dependencies/upsert", "tok-offline-prg", "text/html", url.Values{
		"_csrf": {csrfOffline}, "_ui_flow": {"prg"}, "ref_id": {"dep-off"}, "kind": {"provider"},
		"display_name": {"Off"}, "health_state": {"available"}, "authoritative_source": {"s"}, "evidence_ref": {"e"},
	})
	if rOff.Code != http.StatusConflict || !strings.Contains(rOff.Header().Get("Content-Type"), "text/html") {
		t.Fatalf("offline HTML error expected 409 HTML, got %d", rOff.Code)
	}
	if rBadNotice := getPage("/settings/secrets?notice=evil", "tok-admin-prg"); rBadNotice.Code != http.StatusBadRequest {
		t.Fatalf("invalid notice expected 400, got %d", rBadNotice.Code)
	}
	// L2 P2-4: 404/403 HTML errors must scrub denied ref_id from back-to-surface href.
	rMissingSec := postForm("/settings/secrets/transition", "tok-admin-prg", "text/html", url.Values{
		"_csrf": {csrfAdmin}, "_ui_flow": {"prg"}, "ref_id": {"sec-denied-99"},
		"expected_version": {"1"}, "target_state": {"revoked"}, "reason": {"probe"},
	})
	if (rMissingSec.Code != http.StatusNotFound && rMissingSec.Code != http.StatusForbidden) ||
		strings.Contains(rMissingSec.Body.String(), "sec-denied-99") {
		t.Fatalf("404/403 settings HTML error leaked ref_id: %d body=%s", rMissingSec.Code, rMissingSec.Body.String())
	}
	// L2 P2-6: Deterministic pre-extraction of _ui_flow=prg & _return on malformed parse errors (even without Accept: text/html).
	for i := 0; i < 10; i++ {
		rDet := postForm("/settings/secrets/transition", "tok-admin-prg", "", url.Values{
			"_csrf": {csrfAdmin}, "_ui_flow": {"prg"}, "_return": {"/studio/skills"},
			"ref_id": {"sec-prg-1"}, "expected_version": {"not-a-number"},
		})
		if rDet.Code != http.StatusBadRequest || !strings.Contains(rDet.Header().Get("Content-Type"), "text/html") ||
			!strings.Contains(rDet.Body.String(), "/studio/skills") {
			t.Fatalf("iter %d: deterministic PRG parse error failed: %d ct=%s", i, rDet.Code, rDet.Header().Get("Content-Type"))
		}
	}

	// 6. Explicit Accept: application/json keeps 100% JSON API contract!
	rJSON := postForm("/settings/dependencies/upsert", "tok-admin-prg", "application/json", url.Values{
		"_csrf": {csrfAdmin}, "ref_id": {"dep-json-1"}, "kind": {"provider"}, "display_name": {"JSON Dep"},
		"health_state": {"available"}, "authoritative_source": {"health-svc"}, "evidence_ref": {"ev-h2"},
	})
	if rJSON.Code != http.StatusOK || !strings.Contains(rJSON.Header().Get("Content-Type"), "application/json") {
		t.Fatalf("JSON API upsert expected 200 JSON, got %d ct=%s", rJSON.Code, rJSON.Header().Get("Content-Type"))
	}
	var out map[string]any
	if err := json.Unmarshal(rJSON.Body.Bytes(), &out); err != nil || out["dependency"] == nil {
		t.Fatalf("expected valid JSON dependency, got %v %s", err, rJSON.Body.String())
	}

	// 7. F06: authorizeReturnPath covers /cmdr, denied foreign, nil reg, POST-only foreign, and unauthorized Settings return!
	sh := h.(*settingsHTTPHandler)
	ctx := context.Background()
	if sh.authorizeReturnPath(ctx, adminAuth, "/cmdr") != "/cmdr" {
		t.Fatal("expected /cmdr authorized with wired resolver")
	}
	if sh.authorizeReturnPath(ctx, AuthContext{}, "/cmdr") != "" {
		t.Fatal("empty auth /cmdr must fail closed")
	}
	if sh.authorizeReturnPath(ctx, adminAuth, "/studio/unknown") != "" {
		t.Fatal("unregistered foreign route must fail closed")
	}
	if sh.authorizeReturnPath(ctx, AuthContext{PrincipalID: "noperm", TenantID: "tenant-a", EnvironmentID: "env-prod"}, "/settings/secrets") != "" {
		t.Fatal("unauthorized /settings/secrets return must fail closed")
	}
	sh.cfg.ReturnRouteAuthorizerResolver = func(_ context.Context, _ AuthContext, _ string) (contextenvelope.ReturnRouteAuthorizer, *contextenvelope.RouteRegistry) {
		return &stubSettingsForeignReturnAuth{allow: false}, foreignReg
	}
	if sh.authorizeReturnPath(ctx, adminAuth, "/studio/tools") != "" {
		t.Fatal("denied foreign route must fail closed")
	}
	sh.cfg.ReturnRouteAuthorizerResolver = func(_ context.Context, _ AuthContext, _ string) (contextenvelope.ReturnRouteAuthorizer, *contextenvelope.RouteRegistry) {
		return &stubSettingsForeignReturnAuth{allow: true}, nil
	}
	if sh.authorizeReturnPath(ctx, adminAuth, "/studio/tools") != "" {
		t.Fatal("nil foreign registry must fail closed")
	}
	sh.cfg.ReturnRouteAuthorizerResolver = func(_ context.Context, _ AuthContext, _ string) (contextenvelope.ReturnRouteAuthorizer, *contextenvelope.RouteRegistry) {
		return nil, foreignReg
	}
	if sh.authorizeReturnPath(ctx, adminAuth, "/studio/tools") != "" {
		t.Fatal("nil foreign authorizer must fail closed")
	}
}

func TestF04_SettingsPRGHelperAndErrorContracts(t *testing.T) {
	if settingsWantsHTMLPost(nil, "prg") {
		t.Fatal("nil request must not want HTML POST")
	}
	plainReq := httptest.NewRequest(http.MethodPost, "https://cmdr.local/settings/secrets/register", nil)
	if !settingsWantsHTMLPost(plainReq, "prg") || settingsWantsHTMLPost(plainReq, "") {
		t.Fatal("settingsWantsHTMLPost _ui_flow fallback failed")
	}
	if loc := buildSettingsRedirectURL("/settings/dependencies", settingsFormMeta{retPath: "/cmdr", kind: "provider"}, "dependency-upserted"); !strings.Contains(loc, "kind=provider") || !strings.Contains(loc, "return=%2Fcmdr") || !strings.Contains(loc, "notice=dependency-upserted") {
		t.Fatalf("unexpected buildSettingsRedirectURL: %q", loc)
	}
	if bare := buildSettingsRedirectURL("/settings/context", settingsFormMeta{}, "unknown"); bare != "/settings/context" {
		t.Fatalf("expected bare settings redirect, got %q", bare)
	}
	for _, tc := range []struct {
		err  error
		want int
	}{
		{nil, http.StatusOK},
		{ErrRawSecretRejected, http.StatusBadRequest},
		{ErrInvalidIdentifier, http.StatusBadRequest},
		{ErrPermissionDenied, http.StatusForbidden},
		{ErrNotFound, http.StatusNotFound},
		{ErrVersionConflict, http.StatusConflict},
		{ErrOfflineMutationForbidden, http.StatusConflict},
		{ErrExternalOwnerUnassigned, http.StatusConflict},
		{settingsGenericErrSentinel{}, http.StatusServiceUnavailable},
	} {
		st, code := mapSettingsErrStatus(tc.err)
		if st != tc.want {
			t.Fatalf("mapSettingsErrStatus(%v)=%d, want %d", tc.err, st, tc.want)
		}
		if st != http.StatusOK {
			if msg := settingsErrorMessageForCode(st, code); msg == "" {
				t.Fatalf("empty settings error message for (%d,%q)", st, code)
			}
		}
	}
	for _, code := range []string{"csrf-invalid", "permission-denied"} {
		if msg := settingsErrorMessageForCode(http.StatusForbidden, code); msg == "" {
			t.Fatalf("empty 403 message for %q", code)
		}
	}
	if NewVerifiedSettingsSessionResolver() == nil {
		t.Fatal("NewVerifiedSettingsSessionResolver returned nil")
	}
	// F08: SettingsMountedRoutes must NOT register ui_state anywhere!
	for _, entry := range SettingsMountedRoutes() {
		for _, qp := range entry.AllowedQueryParams {
			if qp == "ui_state" {
				t.Fatalf("F08 violation: SettingsMountedRoutes(%s) still registers ui_state", entry.Path)
			}
		}
	}
}

type settingsGenericErrSentinel struct{}

func (settingsGenericErrSentinel) Error() string { return "generic-settings-error" }
