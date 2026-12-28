package studiocatalog

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestStudioHTTP_CAPSTD010_SkillsCRUDVersioningValidationLifecycleAndConsumerRef(t *testing.T) {
	env := newTestStudioHTTPStack(t)
	now := *env.now
	designer := NewAuthContext("skill-designer-1", "tenant-a", []string{"tenant-a"},
		PermStudioLibraryRead, PermStudioSkillRead, PermStudioSkillManage).
		WithEnvironment("env-prod", "env-prod")
	tok := "tok-skill-designer-1"
	if err := env.sessions.RegisterSession(tok, designer, now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	csrf := fetchStudioCSRF(t, env.handler, tok)

	// Seed an available Tool dependency for positive Skill validation.
	seedAvailableToolForSkillTest(t, env.unified.ToolStore(), "tenant-a", "env-prod", "tool-http-lookup", "1.0.0")

	// 1. GET /studio/skills initially renders empty state HTML & JSON.
	recEmpty := doStudioReq(t, env.handler, http.MethodGet, "/studio/skills", tok, "", nil, nil)
	if recEmpty.Code != http.StatusOK || !strings.Contains(recEmpty.Body.String(), `data-ui-state="empty"`) ||
		!strings.Contains(recEmpty.Body.String(), `data-tool-invoke-inherited="false"`) {
		t.Fatalf("expected empty HTML skills list, got %d: %s", recEmpty.Code, recEmpty.Body.String())
	}

	// 2. POST /studio/skills/create via HTML form (application/x-www-form-urlencoded).
	form := url.Values{
		"_csrf":               {csrf},
		"id":                  {"sk-http-01"},
		"name":                {"HTTP Skill Contract"},
		"purpose":             {"Reusable host triage checklist"},
		"behavior_summary":    {"Deterministic triage output"},
		"owner_id":            {"owner-studio"},
		"owner_name":          {"Studio Team"},
		"intended_consumers":  {"studio-library,investigate,command"},
		"permission_limits":   {"perm.studio.skill.read,no-tool-invoke"},
		"is_ai_powered":       {"false"},
		"has_non_ai_fallback": {"true"},
		"reason":              {"author skill via form"},
	}
	recCreateForm := doStudioReq(t, env.handler, http.MethodPost, "/studio/skills/create", tok,
		"application/x-www-form-urlencoded", []byte(form.Encode()), map[string]string{"Origin": "http://studio.cmdr.local"})
	if recCreateForm.Code != http.StatusCreated {
		t.Fatalf("POST /studio/skills/create form failed: %d %s", recCreateForm.Code, recCreateForm.Body.String())
	}

	// 3. POST /studio/skills/create via JSON with a Tool dependency + replacement skill.
	bodyDep, _ := json.Marshal(map[string]any{
		"_csrf":              csrf,
		"id":                 "sk-http-dep",
		"name":               "Tool-Linked Skill",
		"purpose":            "References tool-http-lookup without inheriting invoke perms",
		"behavior_summary":   "Deterministic rubric over host lookup contract",
		"owner":              map[string]any{"owner_id": "owner-studio", "owner_name": "Studio Team", "owner_type": "team"},
		"intended_consumers": []string{"investigate", "command"},
		"tool_dependencies": []map[string]any{
			{"tool_id": "tool-http-lookup", "pinned_version": "1.0.0", "required": true, "purpose": "host lookup"},
		},
		"constraints": map[string]any{
			"permission_limits":   []string{"perm.studio.skill.read"},
			"is_ai_powered":       false,
			"has_non_ai_fallback": true,
		},
		"reason": "create skill with tool dep",
	})
	recCreateJSON := doStudioReq(t, env.handler, http.MethodPost, "/studio/skills/create", tok,
		"application/json", bodyDep, map[string]string{"Origin": "http://studio.cmdr.local"})
	if recCreateJSON.Code != http.StatusCreated || !strings.Contains(recCreateJSON.Body.String(), `"tool_invoke_permissions_inherited":false`) {
		t.Fatalf("POST /studio/skills/create JSON failed: %d %s", recCreateJSON.Code, recCreateJSON.Body.String())
	}

	// 4. GET /studio/skills?state=draft JSON + GET /studio/skills/sk-http-dep (STD-SKL-001 HTML & JSON).
	recListJSON := doStudioReq(t, env.handler, http.MethodGet, "/studio/skills?state=draft", tok, "", nil, map[string]string{"Accept": "application/json"})
	if recListJSON.Code != http.StatusOK || !strings.Contains(recListJSON.Body.String(), `"sk-http-dep"`) {
		t.Fatalf("GET /studio/skills JSON failed: %d %s", recListJSON.Code, recListJSON.Body.String())
	}
	recDetailHTML := doStudioReq(t, env.handler, http.MethodGet, "/studio/skills/sk-http-dep?return=/studio/library", tok, "", nil, nil)
	if recDetailHTML.Code != http.StatusOK || !strings.Contains(recDetailHTML.Body.String(), `STD-SKL-001`) ||
		!strings.Contains(recDetailHTML.Body.String(), `data-return-origin="true"`) ||
		!strings.Contains(recDetailHTML.Body.String(), `data-deployment-deferred="STD-4"`) {
		t.Fatalf("GET /studio/skills/sk-http-dep HTML failed: %d %s", recDetailHTML.Code, recDetailHTML.Body.String())
	}

	// 5. POST /studio/skills/update + POST /studio/skills/validate (AI off).
	updBody, _ := json.Marshal(map[string]any{
		"_csrf": csrf, "skill_id": "sk-http-dep", "expected_revision": 1,
		"purpose": "Updated purpose with deterministic verification", "reason": "clarify purpose",
	})
	recUpd := doStudioReq(t, env.handler, http.MethodPost, "/studio/skills/update", tok,
		"application/json", updBody, map[string]string{"Origin": "http://studio.cmdr.local"})
	if recUpd.Code != http.StatusOK {
		t.Fatalf("POST /studio/skills/update failed: %d %s", recUpd.Code, recUpd.Body.String())
	}
	valBody, _ := json.Marshal(map[string]any{"_csrf": csrf, "skill_id": "sk-http-dep", "ai_enabled": false})
	recVal := doStudioReq(t, env.handler, http.MethodPost, "/studio/skills/validate", tok,
		"application/json", valBody, map[string]string{"Origin": "http://studio.cmdr.local"})
	if recVal.Code != http.StatusOK || !strings.Contains(recVal.Body.String(), `"valid":true`) ||
		!strings.Contains(recVal.Body.String(), `"core_path_functional_with_ai_off":true`) {
		t.Fatalf("POST /studio/skills/validate failed: %d %s", recVal.Code, recVal.Body.String())
	}

	// 6. Lifecycle transitions draft -> review-ready -> available, then create immutable version 2.0.0, verify ?version=1.0.0.
	for _, st := range []struct {
		rev   int
		state string
	}{{2, "review-ready"}, {3, "available"}} {
		b, _ := json.Marshal(map[string]any{
			"_csrf": csrf, "skill_id": "sk-http-dep", "expected_revision": st.rev,
			"target_state": st.state, "reason": "promote to " + st.state,
		})
		rec := doStudioReq(t, env.handler, http.MethodPost, "/studio/skills/lifecycle", tok,
			"application/json", b, map[string]string{"Origin": "http://studio.cmdr.local"})
		if rec.Code != http.StatusOK {
			t.Fatalf("lifecycle %s failed: %d %s", st.state, rec.Code, rec.Body.String())
		}
	}
	verBody, _ := json.Marshal(map[string]any{
		"_csrf": csrf, "skill_id": "sk-http-dep", "expected_revision": 4,
		"new_semver": "2.0.0", "reason": "branch v2 draft",
	})
	recVer := doStudioReq(t, env.handler, http.MethodPost, "/studio/skills/version", tok,
		"application/json", verBody, map[string]string{"Origin": "http://studio.cmdr.local"})
	if recVer.Code != http.StatusCreated {
		t.Fatalf("POST /studio/skills/version failed: %d %s", recVer.Code, recVer.Body.String())
	}
	recHist := doStudioReq(t, env.handler, http.MethodGet, "/studio/skills/sk-http-dep?version=1.0.0", tok, "", nil, map[string]string{"Accept": "application/json"})
	if recHist.Code != http.StatusOK || !strings.Contains(recHist.Body.String(), `"semver":"1.0.0"`) || !strings.Contains(recHist.Body.String(), `"functional_state":"available"`) {
		t.Fatalf("historical ?version=1.0.0 failed: %d %s", recHist.Code, recHist.Body.String())
	}

	// 7. POST /studio/skills/consumer-ref for Investigate consumer with ONLY skill.read (zero Tool invoke/manage perms).
	invReader := NewAuthContext("inv-analyst-1", "tenant-a", []string{"tenant-a"},
		PermStudioLibraryRead, PermStudioSkillRead).
		WithEnvironment("env-prod", "env-prod")
	tokReader := "tok-inv-analyst-1"
	if err := env.sessions.RegisterSession(tokReader, invReader, now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	csrfReader := fetchStudioCSRF(t, env.handler, tokReader)
	refBody, _ := json.Marshal(map[string]any{
		"_csrf": csrfReader, "skill_id": "sk-http-dep", "version": "1.0.0",
		"consumer_product": "investigate", "consumer_object_ref": "case-99",
		"return_origin": "/investigate/cases", "ai_enabled": false,
	})
	recRef := doStudioReq(t, env.handler, http.MethodPost, "/studio/skills/consumer-ref", tokReader,
		"application/json", refBody, map[string]string{"Origin": "http://studio.cmdr.local"})
	if recRef.Code != http.StatusOK || !strings.Contains(recRef.Body.String(), `"tool_invoke_permissions_inherited":false`) ||
		!strings.Contains(recRef.Body.String(), `"is_executable":false`) {
		t.Fatalf("POST /studio/skills/consumer-ref failed: %d %s", recRef.Code, recRef.Body.String())
	}
}

func TestStudioHTTP_STDSKL001_SixMandatoryUIStatesDeepLinksXSSAndAuthRevocation(t *testing.T) {
	env := newTestStudioHTTPStack(t)
	now := *env.now
	designer := NewAuthContext("skill-ui-1", "tenant-a", []string{"tenant-a"},
		PermStudioLibraryRead, PermStudioSkillRead, PermStudioSkillManage).
		WithEnvironment("env-prod", "env-prod")
	tok := "tok-skill-ui-1"
	if err := env.sessions.RegisterSession(tok, designer, now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	csrf := fetchStudioCSRF(t, env.handler, tok)

	// Create a Skill with XSS payload in DisplayName and a missing Tool dependency (triggers partial UI state).
	body, _ := json.Marshal(map[string]any{
		"_csrf":              csrf,
		"id":                 "sk-xss-partial",
		"name":               "XSS Check",
		"display_name":       `<script>alert("xss")</script>`,
		"purpose":            `Check <b>escaping</b> & partial dep`,
		"behavior_summary":   "Deterministic rubric",
		"owner":              map[string]any{"owner_id": "owner-1", "owner_name": "SecOps", "owner_type": "team"},
		"intended_consumers": []string{"investigate"},
		"tool_dependencies": []map[string]any{
			{"tool_id": "tool-absent", "pinned_version": "1.0.0", "required": true},
		},
		"constraints": map[string]any{
			"permission_limits": []string{"perm.studio.skill.read"},
		},
		"reason": "test partial and xss",
	})
	if rec := doStudioReq(t, env.handler, http.MethodPost, "/studio/skills/create", tok,
		"application/json", body, map[string]string{"Origin": "http://studio.cmdr.local"}); rec.Code != http.StatusCreated {
		t.Fatalf("create failed: %d %s", rec.Code, rec.Body.String())
	}

	// Verify XSS is escaped and partial state is automatically surfaced on STD-SKL-001 detail view.
	recPart := doStudioReq(t, env.handler, http.MethodGet, "/studio/skills/sk-xss-partial", tok, "", nil, nil)
	if recPart.Code != http.StatusOK || strings.Contains(recPart.Body.String(), `<script>alert("xss")</script>`) ||
		!strings.Contains(recPart.Body.String(), `&lt;script&gt;`) ||
		!strings.Contains(recPart.Body.String(), `data-ui-state="partial"`) {
		t.Fatalf("expected escaped XSS and partial UI state, got %d: %s", recPart.Code, recPart.Body.String())
	}

	// F08: Synthetic ?ui_state= must be rejected with 400 Bad Request; real empty list state comes from server query.
	for _, st := range []string{"loading", "empty", "error", "offline", "partial"} {
		rec := doStudioReq(t, env.handler, http.MethodGet, "/studio/skills/sk-xss-partial?ui_state="+st, tok, "", nil, nil)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("F08 expected 400 for synthetic ui_state=%s, got %d", st, rec.Code)
		}
	}
	recRealEmpty := doStudioReq(t, env.handler, http.MethodGet, "/studio/skills?state=superseded", tok, "", nil, nil)
	if recRealEmpty.Code != http.StatusOK || !strings.Contains(recRealEmpty.Body.String(), `data-ui-state="empty"`) {
		t.Fatalf("expected real server-derived empty state on /studio/skills?state=superseded, got %d", recRealEmpty.Code)
	}

	// Verify offline read-only state disables HTML forms and blocks Class 2 POST with 409, while Class 1 validate still works!
	env.sessions.SetOffline("skill-ui-1", "tenant-a", true)
	recOff := doStudioReq(t, env.handler, http.MethodGet, "/studio/skills/sk-xss-partial", tok, "", nil, nil)
	if recOff.Code != http.StatusOK || !strings.Contains(recOff.Body.String(), `data-ui-state="offline"`) ||
		!strings.Contains(recOff.Body.String(), ` disabled>`) {
		t.Fatalf("expected offline read-only HTML, got %d", recOff.Code)
	}
	updBody, _ := json.Marshal(map[string]any{"_csrf": csrf, "skill_id": "sk-xss-partial", "expected_revision": 1, "purpose": "offline write", "reason": "blocked"})
	if rec := doStudioReq(t, env.handler, http.MethodPost, "/studio/skills/update", tok,
		"application/json", updBody, map[string]string{"Origin": "http://studio.cmdr.local"}); rec.Code != http.StatusConflict {
		t.Fatalf("expected 409 offline mutation block, got %d", rec.Code)
	}
	valBody, _ := json.Marshal(map[string]any{"_csrf": csrf, "skill_id": "sk-xss-partial"})
	if rec := doStudioReq(t, env.handler, http.MethodPost, "/studio/skills/validate", tok,
		"application/json", valBody, map[string]string{"Origin": "http://studio.cmdr.local"}); rec.Code != http.StatusOK {
		t.Fatalf("expected offline Class 1 validate 200, got %d %s", rec.Code, rec.Body.String())
	}
	env.sessions.SetOffline("skill-ui-1", "tenant-a", false)

	// Live permission revocation immediately produces permission-denied (HTML 403 + JSON 403).
	env.sessions.RevokePermission("skill-ui-1", "tenant-a", PermStudioSkillRead)
	recDenyHTML := doStudioReq(t, env.handler, http.MethodGet, "/studio/skills/sk-xss-partial", tok, "", nil, nil)
	if recDenyHTML.Code != http.StatusForbidden || !strings.Contains(recDenyHTML.Body.String(), `data-ui-state="permission-denied"`) {
		t.Fatalf("expected 403 HTML permission-denied after revocation, got %d", recDenyHTML.Code)
	}
	recDenyList := doStudioReq(t, env.handler, http.MethodGet, "/studio/skills", tok, "", nil, nil)
	if recDenyList.Code != http.StatusForbidden || !strings.Contains(recDenyList.Body.String(), `data-ui-state="permission-denied"`) {
		t.Fatalf("expected 403 HTML permission-denied on /studio/skills list, got %d", recDenyList.Code)
	}
	recDenyJSON := doStudioReq(t, env.handler, http.MethodGet, "/studio/skills/sk-xss-partial", tok, "", nil, map[string]string{"Accept": "application/json"})
	if recDenyJSON.Code != http.StatusForbidden {
		t.Fatalf("expected 403 JSON permission-denied, got %d", recDenyJSON.Code)
	}

	// Cross-tenant anti-oracle 404.
	tenantB := NewAuthContext("user-b", "tenant-b", []string{"tenant-b"}, PermStudioLibraryRead, PermStudioSkillRead).
		WithEnvironment("env-prod", "env-prod")
	tokB := "tok-skill-user-b"
	if err := env.sessions.RegisterSession(tokB, tenantB, now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if rec := doStudioReq(t, env.handler, http.MethodGet, "/studio/skills/sk-xss-partial", tokB, "", nil, map[string]string{"Accept": "application/json"}); rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 cross-tenant anti-oracle, got %d", rec.Code)
	}
}

func TestStudioHTTP_CAPSTD010_CSRFOriginAndREQPROD006FiveVerbBlock(t *testing.T) {
	env := newTestStudioHTTPStack(t)
	now := *env.now
	designer := NewAuthContext("skill-sec-1", "tenant-a", []string{"tenant-a"},
		PermStudioLibraryRead, PermStudioSkillRead, PermStudioSkillManage).
		WithEnvironment("env-prod", "env-prod")
	tok := "tok-skill-sec-1"
	if err := env.sessions.RegisterSession(tok, designer, now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	csrf := fetchStudioCSRF(t, env.handler, tok)

	// 1. Missing/invalid CSRF and cross-origin POST rejected 403.
	body, _ := json.Marshal(map[string]any{"skill_id": "sk-1"})
	if rec := doStudioReq(t, env.handler, http.MethodPost, "/studio/skills/validate", tok,
		"application/json", body, map[string]string{"Origin": "http://studio.cmdr.local"}); rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 missing CSRF, got %d", rec.Code)
	}
	if rec := doStudioReq(t, env.handler, http.MethodPost, "/studio/skills/validate", tok,
		"application/json", body, map[string]string{"Origin": "https://evil.invalid", "X-CSRF-Token": csrf}); rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 cross-origin, got %d", rec.Code)
	}

	// 2. Unknown/spoofed query parameter & invalid path segments rejected 400.
	if rec := doStudioReq(t, env.handler, http.MethodGet, "/studio/skills?tenant=tenant-b", tok, "", nil, nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 spoofed tenant query param, got %d", rec.Code)
	}
	if rec := doStudioReq(t, env.handler, http.MethodGet, "/studio/skills/a/b", tok, "", nil, nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 multi-segment skill path, got %d", rec.Code)
	}

	// 3. Permanent REQ-PROD-006 5-verb execution block across URL paths & JSON/form payloads.
	for _, verb := range []string{"invoke", "execute", "run", "call", "trigger"} {
		recPath := doStudioReq(t, env.handler, http.MethodPost, "/studio/skills/sk-1/"+verb, tok,
			"application/json", []byte(`{}`), map[string]string{"Origin": "http://studio.cmdr.local"})
		if recPath.Code != http.StatusBadRequest || !strings.Contains(recPath.Body.String(), `"execution-blocked"`) {
			t.Fatalf("expected 400 execution-blocked on /studio/skills/sk-1/%s, got %d %s", verb, recPath.Code, recPath.Body.String())
		}
		recHTML := doStudioReq(t, env.handler, http.MethodGet, "/studio/skills/"+verb, tok, "", nil, nil)
		if recHTML.Code != http.StatusBadRequest || !strings.Contains(recHTML.Body.String(), `data-error-code="execution-blocked"`) {
			t.Fatalf("expected 400 HTML execution-blocked on GET /studio/skills/%s, got %d", verb, recHTML.Code)
		}
		verbBody, _ := json.Marshal(map[string]any{"_csrf": csrf, "action": verb, "skill_id": "sk-1"})
		recJSON := doStudioReq(t, env.handler, http.MethodPost, "/studio/skills/validate", tok,
			"application/json", verbBody, map[string]string{"Origin": "http://studio.cmdr.local"})
		if recJSON.Code != http.StatusBadRequest || !strings.Contains(recJSON.Body.String(), `"execution-blocked"`) {
			t.Fatalf("expected 400 execution-blocked on JSON action=%s, got %d %s", verb, recJSON.Code, recJSON.Body.String())
		}
	}
}

func TestStudioHTTP_CAPSTD010_ListRenderingErrorPathsAndUnconfiguredFailClosed(t *testing.T) {
	env := newTestStudioHTTPStack(t)
	now := *env.now
	designer := NewAuthContext("skill-render-1", "tenant-a", []string{"tenant-a"},
		PermStudioLibraryRead, PermStudioSkillRead, PermStudioSkillManage).
		WithEnvironment("env-prod", "env-prod")
	tok := "tok-skill-render-1"
	if err := env.sessions.RegisterSession(tok, designer, now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	csrf := fetchStudioCSRF(t, env.handler, tok)

	// Create 3 skills covering AI-with-fallback, AI-missing-fallback, and unknown-owner partial rendering in HTML list.
	for _, payload := range []map[string]any{
		{
			"_csrf": csrf, "id": "sk-ai-fb", "name": "AI With Fallback", "purpose": "p1", "behavior_summary": "b1",
			"owner":              map[string]any{"owner_id": "o1", "owner_name": "Team A", "owner_type": "team"},
			"intended_consumers": []string{"investigate"},
			"constraints":        map[string]any{"permission_limits": []string{"perm.studio.skill.read"}, "is_ai_powered": true, "has_non_ai_fallback": true, "non_ai_fallback_description": "checklist"},
			"reason":             "seed ai fb",
		},
		{
			"_csrf": csrf, "id": "sk-ai-nofb", "name": "AI Missing Fallback", "purpose": "p2", "behavior_summary": "b2",
			"owner":              map[string]any{},
			"intended_consumers": []string{"command"},
			"constraints":        map[string]any{"permission_limits": []string{"perm.studio.skill.read"}, "is_ai_powered": true, "has_non_ai_fallback": false},
			"reason":             "seed ai nofb",
		},
	} {
		b, _ := json.Marshal(payload)
		if rec := doStudioReq(t, env.handler, http.MethodPost, "/studio/skills/create", tok,
			"application/json", b, map[string]string{"Origin": "http://studio.cmdr.local"}); rec.Code != http.StatusCreated {
			t.Fatalf("seed failed: %d %s", rec.Code, rec.Body.String())
		}
	}
	// Transition sk-ai-nofb to partial so list HTML detects partial state automatically.
	partBody, _ := json.Marshal(map[string]any{
		"_csrf": csrf, "skill_id": "sk-ai-nofb", "expected_revision": 1, "target_state": "partial", "reason": "mark partial",
	})
	if rec := doStudioReq(t, env.handler, http.MethodPost, "/studio/skills/lifecycle", tok,
		"application/json", partBody, map[string]string{"Origin": "http://studio.cmdr.local"}); rec.Code != http.StatusOK {
		t.Fatalf("partial transition failed: %d %s", rec.Code, rec.Body.String())
	}

	// Render populated /studio/skills HTML covering all AI/fallback/owner/partial branches.
	recListHTML := doStudioReq(t, env.handler, http.MethodGet, "/studio/skills", tok, "", nil, nil)
	if recListHTML.Code != http.StatusOK || !strings.Contains(recListHTML.Body.String(), "AI-capable (non-AI fallback documented)") ||
		!strings.Contains(recListHTML.Body.String(), "AI-powered (missing non-AI fallback)") ||
		!strings.Contains(recListHTML.Body.String(), "owner unknown") ||
		!strings.Contains(recListHTML.Body.String(), `data-ui-state="partial"`) {
		t.Fatalf("unexpected populated skills HTML: %d %s", recListHTML.Code, recListHTML.Body.String())
	}

	// Blocked lifecycle transition returns 400 with PartialResult validation payload.
	badPromo, _ := json.Marshal(map[string]any{
		"_csrf": csrf, "skill_id": "sk-ai-nofb", "expected_revision": 2, "target_state": "review-ready", "reason": "promote invalid",
	})
	if rec := doStudioReq(t, env.handler, http.MethodPost, "/studio/skills/lifecycle", tok,
		"application/json", badPromo, map[string]string{"Origin": "http://studio.cmdr.local"}); rec.Code != http.StatusBadRequest ||
		!strings.Contains(rec.Body.String(), `"partial_result"`) {
		t.Fatalf("expected 400 with partial_result on invalid promote, got %d %s", rec.Code, rec.Body.String())
	}

	// Error paths on GET & POST: invalid state, unauthorized env, invalid skill_id, nonexistent skill.
	if rec := doStudioReq(t, env.handler, http.MethodGet, "/studio/skills?state=bogus", tok, "", nil, map[string]string{"Accept": "application/json"}); rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 invalid state, got %d", rec.Code)
	}
	if rec := doStudioReq(t, env.handler, http.MethodGet, "/studio/skills/sk-does-not-exist", tok, "", nil, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 nonexistent skill, got %d", rec.Code)
	}
	badEnvCreate, _ := json.Marshal(map[string]any{"_csrf": csrf, "environment_id": "env-other", "id": "sk-x", "name": "x", "purpose": "p", "behavior_summary": "b", "reason": "r"})
	if rec := doStudioReq(t, env.handler, http.MethodPost, "/studio/skills/create", tok, "application/json", badEnvCreate, map[string]string{"Origin": "http://studio.cmdr.local"}); rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 unauthorized environment on create, got %d", rec.Code)
	}
	badEnvRef, _ := json.Marshal(map[string]any{"_csrf": csrf, "environment_id": "env-other", "skill_id": "sk-ai-fb", "consumer_product": "investigate"})
	if rec := doStudioReq(t, env.handler, http.MethodPost, "/studio/skills/consumer-ref", tok, "application/json", badEnvRef, map[string]string{"Origin": "http://studio.cmdr.local"}); rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 unauthorized environment on consumer-ref, got %d", rec.Code)
	}
	badUpd, _ := json.Marshal(map[string]any{"_csrf": csrf, "skill_id": "sk-ai-fb", "expected_revision": 0, "reason": "r"})
	if rec := doStudioReq(t, env.handler, http.MethodPost, "/studio/skills/update", tok, "application/json", badUpd, map[string]string{"Origin": "http://studio.cmdr.local"}); rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 update rev 0, got %d", rec.Code)
	}
	badVer, _ := json.Marshal(map[string]any{"_csrf": csrf, "skill_id": "sk-ai-fb", "expected_revision": 1, "new_semver": "bad", "reason": "r"})
	if rec := doStudioReq(t, env.handler, http.MethodPost, "/studio/skills/version", tok, "application/json", badVer, map[string]string{"Origin": "http://studio.cmdr.local"}); rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 bad new_semver, got %d", rec.Code)
	}
	badVal, _ := json.Marshal(map[string]any{"_csrf": csrf, "skill_id": "sk-missing"})
	if rec := doStudioReq(t, env.handler, http.MethodPost, "/studio/skills/validate", tok, "application/json", badVal, map[string]string{"Origin": "http://studio.cmdr.local"}); rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 validate missing skill, got %d", rec.Code)
	}
	badRef, _ := json.Marshal(map[string]any{"_csrf": csrf, "skill_id": "sk-missing", "consumer_product": "investigate"})
	if rec := doStudioReq(t, env.handler, http.MethodPost, "/studio/skills/consumer-ref", tok, "application/json", badRef, map[string]string{"Origin": "http://studio.cmdr.local"}); rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 consumer-ref missing skill, got %d", rec.Code)
	}

	// Unconfigured SkillSvc fails closed with 404 on both GET and POST.
	bareH, err := NewStudioHTTPHandler(StudioHTTPConfig{
		Sessions:       env.sessions,
		LibraryFacade:  NewLibraryCatalogFacade(env.catalogSvc, nil),
		CatalogSvc:     env.catalogSvc,
		ToolStore:      env.unified.ToolStore(),
		ToolSvc:        env.toolSvc,
		ToolInputSvc:   NewDefaultToolInputService(env.unified.ToolStore()),
		ToolOutputSvc:  NewDefaultToolOutputService(NewInMemoryToolOutputContractStore(), env.unified.ToolStore()),
		EligibilitySvc: NewEligibilityService(env.unified.ToolStore(), nil),
		DependencySvc:  NewDependencyBoundaryService(nil, env.depSvc, env.secretSvc),
		ToolCallSvc:    NewToolCallService(NewInMemoryToolCallStore(), env.unified.ToolStore(), NewDefaultToolInputService(env.unified.ToolStore()), NewEligibilityService(env.unified.ToolStore(), nil)),
		CSRFSecret:     env.csrfSecret,
	})
	if err != nil {
		t.Fatal(err)
	}
	if rec := doStudioReq(t, bareH, http.MethodGet, "/studio/skills", tok, "", nil, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 when SkillSvc nil on GET, got %d", rec.Code)
	}
	if rec := doStudioReq(t, bareH, http.MethodPost, "/studio/skills/validate", tok, "application/json", []byte(`{}`), map[string]string{"Origin": "http://studio.cmdr.local"}); rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 when SkillSvc nil on POST, got %d", rec.Code)
	}
}
