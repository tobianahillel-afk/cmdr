package studiocatalog

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestF04_StudioHTMLPRGWorkflowErrorsDoubleSubmitAndJSONCompat(t *testing.T) {
	env := newTestStudioHTTPStack(t)

	allStudioPerms := []string{
		PermStudioLibraryRead,
		PermStudioArtifactManage,
		PermStudioControlRoomRead,
		PermStudioBuilderRead,
		PermStudioSkillRead,
		PermStudioSkillManage,
	}
	op := NewAuthContext("studio-prg-op", "tenant-a", []string{"tenant-a"}, allStudioPerms...).
		WithEnvironment("env-prod", "env-prod")
	viewer := NewAuthContext("studio-prg-view", "tenant-a", []string{"tenant-a"},
		PermStudioLibraryRead, PermStudioSkillRead).
		WithEnvironment("env-prod", "env-prod")

	tokOp := "tok-studio-prg-operator-01"
	tokView := "tok-studio-prg-viewer-01"
	if err := env.sessions.RegisterSession(tokOp, op, env.now.Add(time.Hour)); err != nil {
		t.Fatalf("RegisterSession op: %v", err)
	}
	if err := env.sessions.RegisterSession(tokView, viewer, env.now.Add(time.Hour)); err != nil {
		t.Fatalf("RegisterSession viewer: %v", err)
	}
	csrfOp := fetchStudioCSRF(t, env.handler, tokOp)
	csrfView := fetchStudioCSRF(t, env.handler, tokView)

	postForm := func(path, tok, accept string, vals url.Values) *http.Response {
		hdrs := map[string]string{
			"Origin":         "https://studio.cmdr.local",
			"Sec-Fetch-Site": "same-origin",
		}
		if accept != "" {
			hdrs["Accept"] = accept
		}
		rr := doStudioReq(t, env.handler, http.MethodPost, path, tok, "application/x-www-form-urlencoded", []byte(vals.Encode()), hdrs)
		return rr.Result()
	}
	postFormRec := func(path, tok, accept string, vals url.Values) (int, string, string, string) {
		hdrs := map[string]string{
			"Origin":         "https://studio.cmdr.local",
			"Sec-Fetch-Site": "same-origin",
		}
		if accept != "" {
			hdrs["Accept"] = accept
		}
		rr := doStudioReq(t, env.handler, http.MethodPost, path, tok, "application/x-www-form-urlencoded", []byte(vals.Encode()), hdrs)
		return rr.Code, rr.Header().Get("Content-Type"), rr.Header().Get("Location"), rr.Body.String()
	}
	getHTML := func(path, tok string) (int, string) {
		rr := doStudioReq(t, env.handler, http.MethodGet, path, tok, "", nil, map[string]string{"Accept": "text/html"})
		return rr.Code, rr.Body.String()
	}
	_ = postForm

	// 1. Rendered Tools & Skills pages embed _ui_flow=prg and _return on forms.
	if code, body := getHTML("/studio/tools?return=/studio/library", tokOp); code != http.StatusOK ||
		!strings.Contains(body, `name="_ui_flow" value="prg"`) ||
		!strings.Contains(body, `name="_return" value="/studio/library"`) {
		t.Fatalf("tools page missing _ui_flow=prg or _return: %d", code)
	}
	if code, body := getHTML("/studio/skills?return=/studio/library", tokOp); code != http.StatusOK ||
		!strings.Contains(body, `name="_ui_flow" value="prg"`) ||
		!strings.Contains(body, `name="_return" value="/studio/library"`) {
		t.Fatalf("skills page missing _ui_flow=prg or _return: %d", code)
	}

	// 2. Tool create -> 303 See Other to /studio/tools/tool-prg-1?notice=tool-created&return=...
	code, ct, loc, body := postFormRec("/studio/tools/create", tokOp, "text/html", url.Values{
		"_csrf": {csrfOp}, "_ui_flow": {"prg"}, "_return": {"/studio/library"},
		"id": {"tool-prg-1"}, "name": {"PRG Lookup Tool"}, "purpose": {"Host telemetry lookup"},
		"execution_nature": {"deterministic"}, "reason": {"create browser tool"},
	})
	if code != http.StatusSeeOther || !strings.HasPrefix(loc, "/studio/tools/tool-prg-1?") ||
		!strings.Contains(loc, "notice=tool-created") || !strings.Contains(loc, "return=%2Fstudio%2Flibrary") {
		t.Fatalf("tool create PRG failed: %d loc=%q body=%s", code, loc, body)
	}
	if gCode, gBody := getHTML(loc, tokOp); gCode != http.StatusOK ||
		!strings.Contains(gBody, `data-ui-notice="tool-created"`) ||
		!strings.Contains(gBody, "PRG Lookup Tool") {
		t.Fatalf("followed tool detail missing notice/name: %d", gCode)
	}

	// 3. Tool validate -> 303, Tool update -> 303, double-submit duplicate tool create -> 409 HTML conflict!
	code, _, loc, body = postFormRec("/studio/tools/validate", tokOp, "text/html", url.Values{
		"_csrf": {csrfOp}, "_ui_flow": {"prg"}, "_return": {"/studio/library"},
		"tool_id": {"tool-prg-1"},
	})
	if code != http.StatusSeeOther || !strings.Contains(loc, "notice=tool-validated") {
		t.Fatalf("tool validate PRG failed: %d loc=%q body=%s", code, loc, body)
	}
	updToolVals := url.Values{
		"_csrf": {csrfOp}, "_ui_flow": {"prg"}, "_return": {"/studio/library"},
		"tool_id": {"tool-prg-1"},
		"name":    {"PRG Lookup Tool v2"}, "purpose": {"Updated purpose"}, "reason": {"browser edit"},
	}
	code, _, loc, body = postFormRec("/studio/tools/update", tokOp, "text/html", updToolVals)
	if code != http.StatusSeeOther || !strings.Contains(loc, "notice=tool-updated") {
		t.Fatalf("tool update PRG failed: %d loc=%q body=%s", code, loc, body)
	}
	code, ct, _, body = postFormRec("/studio/tools/create", tokOp, "text/html", url.Values{
		"_csrf": {csrfOp}, "_ui_flow": {"prg"}, "_return": {"/studio/library"},
		"id": {"tool-prg-1"}, "name": {"PRG Lookup Tool"}, "purpose": {"Host telemetry lookup"},
		"execution_nature": {"deterministic"}, "reason": {"duplicate browser submit"},
	})
	if code != http.StatusConflict || !strings.Contains(ct, "text/html") ||
		!strings.Contains(body, `data-ui-state="error"`) || !strings.Contains(body, `data-action="back-to-surface"`) {
		t.Fatalf("tool double-submit expected 409 HTML error, got %d ct=%s", code, ct)
	}

	// 4. Library validate-metadata & metadata update PRG -> 303 + double-submit 409 HTML!
	if _, err := env.unified.CatalogStore().Create(context.Background(), &Asset{
		ID: "asset-lib-prg-1", TenantID: "tenant-a", EnvironmentID: "env-prod",
		Type: AssetKindSkill, Name: "prg-lib-skill", DisplayName: "PRG Lib Skill",
		LifecycleState: LifecycleStateDraft, FunctionalState: FunctionalStateReady,
		Version:   VersionInfo{VersionID: "v1", SemVer: "1.0.0"},
		Owner:     Owner{OwnerID: "team-sec", OwnerName: "SecOps", DisplayName: "SecOps"},
		CreatedAt: *env.now, UpdatedAt: *env.now,
	}); err != nil {
		t.Fatalf("seed catalog asset: %v", err)
	}
	code, _, loc, body = postFormRec("/studio/library/validate-metadata", tokOp, "text/html", url.Values{
		"_csrf": {csrfOp}, "_ui_flow": {"prg"}, "_kind": {"skill"}, "asset_id": {"asset-lib-prg-1"},
	})
	if code != http.StatusSeeOther || !strings.Contains(loc, "notice=metadata-validated") {
		t.Fatalf("library validate-metadata PRG failed: %d loc=%q body=%s", code, loc, body)
	}
	libMetaVals := url.Values{
		"_csrf": {csrfOp}, "_ui_flow": {"prg"}, "_kind": {"skill"},
		"asset_id": {"asset-lib-prg-1"}, "expected_revision": {"1"},
		"display_name": {"PRG Library Skill Updated"}, "description": {"Updated library desc"}, "reason": {"catalog polish"},
	}
	code, _, loc, body = postFormRec("/studio/library/metadata", tokOp, "text/html", libMetaVals)
	if code != http.StatusSeeOther || !strings.Contains(loc, "/studio/library/skill/asset-lib-prg-1") || !strings.Contains(loc, "notice=metadata-updated") {
		t.Fatalf("library metadata PRG failed: %d loc=%q body=%s", code, loc, body)
	}
	code, ct, _, body = postFormRec("/studio/library/metadata", tokOp, "text/html", libMetaVals)
	if code != http.StatusConflict || !strings.Contains(ct, "text/html") || !strings.Contains(body, `data-ui-state="error"`) {
		t.Fatalf("library metadata double-submit expected 409 HTML, got %d ct=%s", code, ct)
	}

	// 5. Skill create -> 303, validate -> 303, update -> 303, double-submit -> 409 HTML, lifecycle -> 303, version -> 303!
	code, _, loc, body = postFormRec("/studio/skills/create", tokOp, "text/html", url.Values{
		"_csrf": {csrfOp}, "_ui_flow": {"prg"}, "_return": {"/studio/library"}, "_state": {"draft"},
		"id": {"skl-prg-1"}, "name": {"PRG Triage Skill"}, "purpose": {"Triage host telemetry"},
		"behavior_summary": {"Correlates authorized tool findings"}, "owner_id": {"team-sec"}, "owner_name": {"Security Team"},
		"intended_consumers": {"studio-library,investigate"}, "permission_limits": {"perm.studio.skill.read"},
		"reason": {"create skill via browser"},
	})
	if code != http.StatusSeeOther || !strings.HasPrefix(loc, "/studio/skills/skl-prg-1?") ||
		!strings.Contains(loc, "notice=skill-created") || !strings.Contains(loc, "return=%2Fstudio%2Flibrary") {
		t.Fatalf("skill create PRG failed: %d loc=%q body=%s", code, loc, body)
	}
	if gCode, gBody := getHTML(loc, tokOp); gCode != http.StatusOK ||
		!strings.Contains(gBody, `data-ui-notice="skill-created"`) ||
		!strings.Contains(gBody, "PRG Triage Skill") {
		t.Fatalf("followed skill detail missing notice/name: %d", gCode)
	}
	code, _, loc, body = postFormRec("/studio/skills/validate", tokOp, "text/html", url.Values{
		"_csrf": {csrfOp}, "_ui_flow": {"prg"}, "_version": {"1.0.0"}, "skill_id": {"skl-prg-1"}, "version": {"1.0.0"},
	})
	if code != http.StatusSeeOther || !strings.Contains(loc, "notice=skill-validated") || !strings.Contains(loc, "version=1.0.0") {
		t.Fatalf("skill validate PRG failed: %d loc=%q body=%s", code, loc, body)
	}
	updSkillVals := url.Values{
		"_csrf": {csrfOp}, "_ui_flow": {"prg"}, "skill_id": {"skl-prg-1"}, "expected_revision": {"1"},
		"purpose": {"Updated triage purpose"}, "behavior_summary": {"Updated deterministic behavior"}, "reason": {"edit draft"},
	}
	code, _, loc, body = postFormRec("/studio/skills/update", tokOp, "text/html", updSkillVals)
	if code != http.StatusSeeOther || !strings.Contains(loc, "notice=skill-updated") {
		t.Fatalf("skill update PRG failed: %d loc=%q body=%s", code, loc, body)
	}
	code, ct, _, body = postFormRec("/studio/skills/update", tokOp, "text/html", updSkillVals)
	if code != http.StatusConflict || !strings.Contains(ct, "text/html") || !strings.Contains(body, `data-ui-state="error"`) {
		t.Fatalf("skill double-submit expected 409 HTML, got %d ct=%s", code, ct)
	}
	code, _, loc, body = postFormRec("/studio/skills/lifecycle", tokOp, "text/html", url.Values{
		"_csrf": {csrfOp}, "_ui_flow": {"prg"}, "skill_id": {"skl-prg-1"},
		"expected_revision": {"2"}, "target_state": {"review-ready"}, "reason": {"ready for review"},
	})
	if code != http.StatusSeeOther || !strings.Contains(loc, "notice=skill-transitioned") {
		t.Fatalf("skill lifecycle PRG failed: %d loc=%q body=%s", code, loc, body)
	}
	code, _, loc, body = postFormRec("/studio/skills/version", tokOp, "text/html", url.Values{
		"_csrf": {csrfOp}, "_ui_flow": {"prg"}, "skill_id": {"skl-prg-1"},
		"expected_revision": {"3"}, "new_semver": {"1.1.0"}, "reason": {"next draft"},
	})
	if code != http.StatusSeeOther || !strings.Contains(loc, "notice=skill-version-created") || !strings.Contains(loc, "version=1.1.0") {
		t.Fatalf("skill version PRG failed: %d loc=%q body=%s", code, loc, body)
	}

	// 6. Permission denied (403 HTML), bad _ui_flow (400 HTML), bad CSRF (403 HTML), invalid notice (400), blocked execution verb (HTML vs JSON).
	if c, ctype, _, _ := postFormRec("/studio/tools/create", tokView, "text/html", url.Values{
		"_csrf": {csrfView}, "_ui_flow": {"prg"}, "id": {"tool-denied"}, "name": {"No"}, "purpose": {"No"}, "execution_nature": {"deterministic"},
	}); c != http.StatusForbidden || !strings.Contains(ctype, "text/html") {
		t.Fatalf("viewer denied expected 403 HTML, got %d %s", c, ctype)
	}
	if c, ctype, _, _ := postFormRec("/studio/tools/create", tokOp, "text/html", url.Values{
		"_csrf": {csrfOp}, "_ui_flow": {"invalid"}, "id": {"tool-bad"},
	}); c != http.StatusBadRequest || !strings.Contains(ctype, "text/html") {
		t.Fatalf("bad _ui_flow expected 400 HTML, got %d %s", c, ctype)
	}
	if c, ctype, _, bodyErr := postFormRec("/studio/tools/create", tokOp, "text/html", url.Values{
		"_csrf": {"wrong"}, "_ui_flow": {"prg"}, "id": {"tool-csrf-hidden-77"},
	}); c != http.StatusForbidden || !strings.Contains(ctype, "text/html") || strings.Contains(bodyErr, "tool-csrf-hidden-77") {
		t.Fatalf("bad CSRF expected 403 HTML without leaking tool ID, got %d %s body=%s", c, ctype, bodyErr)
	}
	// L2 P2-4: 404/403 HTML error must scrub denied object ID from back-to-surface link.
	if c, ctype, _, bodyErr := postFormRec("/studio/skills/validate", tokOp, "text/html", url.Values{
		"_csrf": {csrfOp}, "_ui_flow": {"prg"}, "skill_id": {"skl-denied-99"},
	}); (c != http.StatusNotFound && c != http.StatusForbidden) || !strings.Contains(ctype, "text/html") || strings.Contains(bodyErr, "skl-denied-99") {
		t.Fatalf("404/403 studio HTML error leaked skill_id: %d %s body=%s", c, ctype, bodyErr)
	}
	// L2 P2-6: Deterministic pre-extraction of _ui_flow=prg & strict validation of _state/_version on malformed inputs.
	for i := 0; i < 10; i++ {
		c, ctype, _, _ := postFormRec("/studio/library/metadata", tokOp, "", url.Values{
			"_csrf": {csrfOp}, "_ui_flow": {"prg"}, "_return": {"/studio/library"},
			"asset_id": {"asset-lib-prg-1"}, "expected_revision": {"not-a-uint"},
		})
		if c != http.StatusBadRequest || !strings.Contains(ctype, "text/html") {
			t.Fatalf("iter %d: deterministic Studio PRG parse error expected 400 HTML, got %d %s", i, c, ctype)
		}
	}
	if c, ctype, _, _ := postFormRec("/studio/skills/validate", tokOp, "text/html", url.Values{
		"_csrf": {csrfOp}, "_ui_flow": {"prg"}, "_state": {"bogus-state"}, "skill_id": {"skl-prg-1"},
	}); c != http.StatusBadRequest || !strings.Contains(ctype, "text/html") {
		t.Fatalf("invalid _state expected 400 HTML, got %d %s", c, ctype)
	}
	if c, ctype, _, _ := postFormRec("/studio/skills/validate", tokOp, "text/html", url.Values{
		"_csrf": {csrfOp}, "_ui_flow": {"prg"}, "_version": {"not-semver"}, "skill_id": {"skl-prg-1"},
	}); c != http.StatusBadRequest || !strings.Contains(ctype, "text/html") {
		t.Fatalf("invalid _version expected 400 HTML, got %d %s", c, ctype)
	}
	if c, _ := getHTML("/studio/tools?notice=evil", tokOp); c != http.StatusBadRequest {
		t.Fatalf("invalid notice expected 400, got %d", c)
	}
	if c, ctype, _, b := postFormRec("/studio/tools/invoke", tokOp, "text/html", url.Values{"_csrf": {csrfOp}}); c != http.StatusBadRequest ||
		!strings.Contains(ctype, "text/html") || !strings.Contains(b, `data-error-code="execution-blocked"`) {
		t.Fatalf("HTML POST to blocked verb expected 400 HTML execution-blocked, got %d ct=%s", c, ctype)
	}
	if c, ctype, _, _ := postFormRec("/studio/tools/invoke", tokOp, "application/json", url.Values{"_csrf": {csrfOp}}); c != http.StatusBadRequest ||
		!strings.Contains(ctype, "application/json") {
		t.Fatalf("JSON POST to blocked verb expected 400 JSON, got %d ct=%s", c, ctype)
	}

	// 7. Explicit Accept: application/json preserves 100% JSON API contract!
	code, ct, _, body = postFormRec("/studio/tools/create", tokOp, "application/json", url.Values{
		"_csrf": {csrfOp}, "id": {"tool-json-1"}, "name": {"JSON Tool"}, "purpose": {"API tool"},
		"execution_nature": {"deterministic"}, "reason": {"api"},
	})
	if code != http.StatusCreated || !strings.Contains(ct, "application/json") {
		t.Fatalf("JSON tool create expected 201 JSON, got %d ct=%s body=%s", code, ct, body)
	}
	var parsed map[string]any
	if err := json.Unmarshal([]byte(body), &parsed); err != nil || parsed["tool"] == nil {
		t.Fatalf("expected JSON tool envelope, got err=%v body=%s", err, body)
	}

	// 8. Exercise helper branches for full branch coverage.
	for _, p := range []string{"/studio/tools/create", "/studio/tool-calls/prepare", "/studio/skills/create", "/studio/control-room/reconcile", "/studio/library/metadata"} {
		if fb := studioFallbackPathForRoute(p, studioFormMeta{refID: "id-1"}); fb == "" {
			t.Fatalf("empty fallback for %s", p)
		}
	}
	if renderStudioNoticeBannerHTML("unknown-notice") != "" {
		t.Fatal("unknown notice must render empty banner")
	}
}
