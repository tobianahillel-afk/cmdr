package workbench

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	casequeue "github.com/tobianahillel-afk/cmdr/product-runtime/case-queue"
	contextenvelope "github.com/tobianahillel-afk/cmdr/product-runtime/context-envelope"
	inspectionhost "github.com/tobianahillel-afk/cmdr/product-runtime/event-inspection-host"
	search "github.com/tobianahillel-afk/cmdr/product-runtime/event-search"
	hunt "github.com/tobianahillel-afk/cmdr/product-runtime/hunt-management"
	savedquery "github.com/tobianahillel-afk/cmdr/product-runtime/saved-query-assets"
)

type stubInvForeignRetAuth struct{}

func (stubInvForeignRetAuth) AuthorizeReturnRoute(_ context.Context, _ contextenvelope.ReturnRouteAuthRequest) (contextenvelope.ReturnRouteAuthDecision, error) {
	return contextenvelope.ReturnRouteAuthDecision{Allowed: true}, nil
}

func TestF04_InvestigateHTMLPRGWorkflowErrorsDoubleSubmitAndJSONCompat(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	now := time.Date(2026, 12, 28, 13, 0, 0, 0, time.UTC)

	opAuth := NewWorkspaceOperationAuthorizer()
	opAuth.GrantOperation("alice", "tenant-a", "prod",
		search.OpJobCreate, search.OpJobStart, search.OpJobExecute, search.OpJobRead, search.OpJobCancel, search.OpJobRetry,
	)
	opAuth.AllowSource("alice", "tenant-a", "prod", "edr")
	schemaCat, err := NewFileSourceSchemaCatalog(filepath.Join(dir, "schema.json"))
	if err != nil {
		t.Fatalf("schema catalog: %v", err)
	}
	_ = schemaCat.RegisterSource(ctx, SourceSchemaEntry{
		TenantRef: "tenant-a", EnvironmentRef: "prod", SourceID: "edr",
		Allowed: true, State: savedquery.SourceAvailable,
		Fields: []SourceFieldSpec{{Name: "source.ip", Allowed: true, State: savedquery.FieldAvailable}},
	})
	ws, err := NewInvestigateWorkspace(dir, opAuth, schemaCat, nil)
	if err != nil {
		t.Fatalf("NewInvestigateWorkspace: %v", err)
	}
	_ = ws.TelemetryStore.PutEvent(ctx, search.TelemetryRecord{
		EventRef: "ev-prg-1", TenantRef: "tenant-a", EnvironmentRef: "prod", Source: "edr",
		DataSourceRef: "edr-prod", SourceKind: "edr", OccurredAt: now.Add(-time.Minute), IngestedAt: now,
		ParserRef: "p1", ParserVersion: "1.0", ParserStatus: "ok",
		SourceFields: map[string]string{"source.ip": "198.51.100.7"},
	})
	_ = ws.TelemetryStore.SetSourceFreshness(ctx, search.SourceFreshness{
		TenantRef: "tenant-a", EnvironmentRef: "prod", Source: "edr",
		Available: true, Status: search.FreshnessFresh, CheckedAt: now, ExpiresAt: now.Add(time.Hour),
	})

	allInvPerms := []string{
		search.PermissionSearchExecute, search.PermissionSearchJobRead, search.PermissionSearchManage,
		search.PermissionTelemetryRead, search.PermissionQueryRead,
		savedquery.PermissionQueryRead, savedquery.PermissionQueryManage,
		hunt.PermissionHypothesisRead, hunt.PermissionHypothesisManage,
		casequeue.PermCaseRead, casequeue.PermCaseCreate, casequeue.PermCaseManage,
		casequeue.PermSavedViewRead, casequeue.PermSavedViewManage,
		casequeue.PermHypothesisRead, casequeue.PermHypothesisManage,
		casequeue.PermEntityRead, casequeue.PermSharedEntityManage, casequeue.PermInvestigateEntityManage,
		casequeue.PermArtifactRead, casequeue.PermArtifactManage,
		casequeue.PermEvidenceRead, casequeue.PermEvidenceManage, casequeue.PermEvidenceVerify, casequeue.PermEvidenceExport,
		casequeue.PermFindingRead, casequeue.PermFindingAuthor, casequeue.PermFindingManage, casequeue.PermFindingApprove,
		casequeue.PermTimelineEntryRead,
	}
	pol := inspectionhost.NewCanonicalInspectionAccessPolicy()
	pol.Grant("alice", "tenant-a", "prod", allInvPerms...)
	pol.AllowSource("alice", "tenant-a", "prod", "edr")
	pol.Grant("viewer", "tenant-a", "prod", casequeue.PermCaseRead, hunt.PermissionHypothesisRead, savedquery.PermissionQueryRead)

	alicePermsMap := make(map[string]bool, len(allInvPerms))
	for _, p := range allInvPerms {
		alicePermsMap[p] = true
	}
	aliceLive := &stubLivePermAuth{scopeOK: true, allowed: alicePermsMap}
	viewerLive := &stubLivePermAuth{scopeOK: true, allowed: map[string]bool{
		casequeue.PermCaseRead:         true,
		hunt.PermissionHypothesisRead:  true,
		savedquery.PermissionQueryRead: true,
	}}

	alice := InvestigateCallerScope{
		PrincipalID: "alice", TenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"},
		EnvironmentRef: "prod", AuthorizedEnvironments: []string{"prod"},
		Permissions: allInvPerms, AuthorizedSources: []string{"edr"},
		SourceAuthorizer: opAuth, LiveAuthorizer: aliceLive,
	}
	viewer := InvestigateCallerScope{
		PrincipalID: "viewer", TenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"},
		EnvironmentRef: "prod", AuthorizedEnvironments: []string{"prod"},
		Permissions:    []string{casequeue.PermCaseRead, hunt.PermissionHypothesisRead, savedquery.PermissionQueryRead},
		LiveAuthorizer: viewerLive,
	}

	sessRes := inspectionhost.NewVerifiedSessionResolver().WithClock(func() time.Time { return now })
	_ = sessRes.RegisterSession("tok-alice-prg", inspectionhost.Session{
		Principal: "alice", Tenant: "tenant-a", Environment: "prod", AuthorizedEnvironments: []string{"prod"},
	}, now.Add(time.Hour))
	invSessions := &stubInvHTTPSessions{byToken: map[string]InvestigateCallerScope{
		"tok-alice-prg": alice, "tok-viewer-prg": viewer,
	}}
	csrfSecret := []byte("0123456789abcdef0123456789abcdef-inv-prg-test")
	cmdReg, _ := contextenvelope.NewRouteRegistry(append(InvestigateRouteRegistry().Entries(),
		contextenvelope.RouteEntry{Path: "/command/work-queue", OwnerModule: "work-queue", Product: "command", SurfaceKind: contextenvelope.SurfaceMountedHTTP, Methods: []string{"GET"}},
	)...)
	h, err := ws.NewFullInvestigateHTTPHandler(FullInvestigateHTTPConfig{
		Sessions: sessRes, InvestigateAuth: invSessions, AccessPolicy: pol, ReadPolicy: pol,
		ReturnRouteAuthorizerResolver: func(_ context.Context, _ InvestigateCallerScope) (contextenvelope.ReturnRouteAuthorizer, *contextenvelope.RouteRegistry) {
			return stubInvForeignRetAuth{}, cmdReg
		},
		CSRFSecret: csrfSecret, Now: func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewFullInvestigateHTTPHandler: %v", err)
	}

	csrfFor := func(tok string, c InvestigateCallerScope) string {
		r := httptest.NewRequest(http.MethodGet, "https://cmdr.local/investigate/cases", nil)
		r.Header.Set("Authorization", "Bearer "+tok)
		return ComputeInvestigateCSRFTokenForRequest(csrfSecret, c, r)
	}
	csrfAlice := csrfFor("tok-alice-prg", alice)
	csrfViewer := csrfFor("tok-viewer-prg", viewer)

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

	// 1. Rendered cases page embeds _ui_flow=prg & _return.
	rList := getPage("/investigate/cases?return=/command/work-queue", "tok-alice-prg")
	if rList.Code != http.StatusOK || !strings.Contains(rList.Body.String(), `name="_ui_flow" value="prg"`) ||
		!strings.Contains(rList.Body.String(), `name="_return" value="/command/work-queue"`) {
		t.Fatalf("expected _ui_flow=prg and _return on case-create form: %d", rList.Code)
	}

	// 2. Case create -> 303 See Other to /investigate/cases/<id>?notice=case-created&return=...&tab=overview.
	rCase := postForm("/investigate/cases/create", "tok-alice-prg", "text/html", url.Values{
		"_csrf": {csrfAlice}, "_ui_flow": {"prg"}, "_return": {"/command/work-queue"},
		"human_id": {"CASE-PRG-1"}, "title": {"PRG Case"}, "objective": {"Investigate"}, "scope": {"prod"}, "rationale": {"opened"},
	})
	caseLoc := rCase.Header().Get("Location")
	if rCase.Code != http.StatusSeeOther || !strings.HasPrefix(caseLoc, "/investigate/cases/") ||
		!strings.Contains(caseLoc, "notice=case-created") ||
		!strings.Contains(caseLoc, "return=%2Fcommand%2Fwork-queue") {
		t.Fatalf("case create PRG failed: %d loc=%q body=%s", rCase.Code, caseLoc, rCase.Body.String())
	}
	parsedLoc, err := url.Parse(caseLoc)
	if err != nil {
		t.Fatalf("parse case loc: %v", err)
	}
	caseID := strings.TrimPrefix(parsedLoc.Path, "/investigate/cases/")
	if caseID == "" || strings.Contains(caseID, "/") {
		t.Fatalf("unexpected generated caseID from location %q", caseLoc)
	}
	if fCase := getPage(caseLoc, "tok-alice-prg"); fCase.Code != http.StatusOK ||
		!strings.Contains(fCase.Body.String(), `data-ui-notice="case-created"`) ||
		!strings.Contains(fCase.Body.String(), `data-context="return-link"`) {
		t.Fatalf("followed case detail missing notice/return: %d", fCase.Code)
	}

	// 3. Case transition -> 303, double-submit stale rev -> 409 HTML conflict banner!
	transVals := url.Values{
		"_csrf": {csrfAlice}, "_ui_flow": {"prg"}, "_return": {"/command/work-queue"}, "_tab": {"overview"},
		"case_id": {caseID}, "expected_rev": {"1"}, "target_state": {"active"}, "rationale": {"begin"},
	}
	rTrans := postForm("/investigate/cases/transition", "tok-alice-prg", "text/html", transVals)
	if rTrans.Code != http.StatusSeeOther || !strings.Contains(rTrans.Header().Get("Location"), "notice=case-transitioned") {
		t.Fatalf("case transition PRG failed: %d loc=%q body=%s", rTrans.Code, rTrans.Header().Get("Location"), rTrans.Body.String())
	}
	rDouble := postForm("/investigate/cases/transition", "tok-alice-prg", "text/html", transVals)
	if rDouble.Code != http.StatusConflict || !strings.Contains(rDouble.Header().Get("Content-Type"), "text/html") ||
		!strings.Contains(rDouble.Body.String(), `data-ui-state="error"`) || !strings.Contains(rDouble.Body.String(), `data-action="back-to-surface"`) {
		t.Fatalf("double-submit expected 409 HTML conflict, got %d ct=%s", rDouble.Code, rDouble.Header().Get("Content-Type"))
	}

	// 4. Propose hypothesis -> 303 to ?tab=hypotheses&notice=hypothesis-proposed!
	rHyp := postForm("/investigate/cases/hypotheses/propose", "tok-alice-prg", "text/html", url.Values{
		"_csrf": {csrfAlice}, "_ui_flow": {"prg"}, "_tab": {"hypotheses"}, "_case_id": {caseID},
		"case_id": {caseID}, "statement": {"Lateral movement"},
		"confirmation_criteria": {"smb log"}, "refutation_criteria": {"no auth"},
	})
	if rHyp.Code != http.StatusSeeOther || !strings.Contains(rHyp.Header().Get("Location"), "tab=hypotheses") ||
		!strings.Contains(rHyp.Header().Get("Location"), "notice=hypothesis-proposed") {
		t.Fatalf("hypothesis propose PRG failed: %d loc=%q body=%s", rHyp.Code, rHyp.Header().Get("Location"), rHyp.Body.String())
	}

	// 5. Hunt create + transition PRG -> 303!
	rHunt := postForm("/investigate/hunts/create", "tok-alice-prg", "text/html", url.Values{
		"_csrf": {csrfAlice}, "_ui_flow": {"prg"},
		"hunt_id": {"hnt-prg-1"}, "question": {"DNS beacon"}, "scope": {"edr"},
		"time_start": {now.Add(-time.Hour).Format(time.RFC3339)}, "time_end": {now.Format(time.RFC3339)},
	})
	if rHunt.Code != http.StatusSeeOther || !strings.Contains(rHunt.Header().Get("Location"), "/investigate/hunts/hnt-prg-1") ||
		!strings.Contains(rHunt.Header().Get("Location"), "notice=hunt-created") {
		t.Fatalf("hunt create PRG failed: %d loc=%q body=%s", rHunt.Code, rHunt.Header().Get("Location"), rHunt.Body.String())
	}

	// 6. Saved Query create + validate PRG -> 303!
	rSQ := postForm("/investigate/saved-queries/create", "tok-alice-prg", "text/html", url.Values{
		"_csrf": {csrfAlice}, "_ui_flow": {"prg"},
		"asset_id": {"sq-prg-1"}, "name": {"Beacon Query"}, "query_text": {"source.ip=198.51.100.7"},
		"required_source_ids": {"edr"},
	})
	if rSQ.Code != http.StatusSeeOther || !strings.Contains(rSQ.Header().Get("Location"), "/investigate/saved-queries/sq-prg-1") ||
		!strings.Contains(rSQ.Header().Get("Location"), "notice=query-created") {
		t.Fatalf("saved query create PRG failed: %d loc=%q body=%s", rSQ.Code, rSQ.Header().Get("Location"), rSQ.Body.String())
	}
	rSQVal := postForm("/investigate/saved-queries/validate", "tok-alice-prg", "text/html", url.Values{
		"_csrf": {csrfAlice}, "_ui_flow": {"prg"}, "asset_id": {"sq-prg-1"},
	})
	if rSQVal.Code != http.StatusSeeOther || !strings.Contains(rSQVal.Header().Get("Location"), "notice=query-validated") {
		t.Fatalf("saved query validate PRG failed: %d loc=%q", rSQVal.Code, rSQVal.Header().Get("Location"))
	}

	// 7. Permission denied (403 HTML), bad _ui_flow (400 HTML), bad CSRF (403 HTML), invalid notice (400).
	if rForb := postForm("/investigate/cases/create", "tok-viewer-prg", "text/html", url.Values{
		"_csrf": {csrfViewer}, "_ui_flow": {"prg"}, "title": {"Denied"}, "objective": {"x"}, "scope": {"prod"}, "rationale": {"r"},
	}); rForb.Code != http.StatusForbidden || !strings.Contains(rForb.Header().Get("Content-Type"), "text/html") {
		t.Fatalf("viewer denied expected 403 HTML, got %d %s", rForb.Code, rForb.Header().Get("Content-Type"))
	}
	if rBad := postForm("/investigate/cases/create", "tok-alice-prg", "text/html", url.Values{
		"_csrf": {csrfAlice}, "_ui_flow": {"bad"}, "title": {"x"},
	}); rBad.Code != http.StatusBadRequest || !strings.Contains(rBad.Header().Get("Content-Type"), "text/html") {
		t.Fatalf("bad _ui_flow expected 400 HTML, got %d", rBad.Code)
	}
	if rCSRF := postForm("/investigate/cases/create", "tok-alice-prg", "text/html", url.Values{
		"_csrf": {"wrong"}, "_ui_flow": {"prg"}, "_case_id": {"case-csrf-hidden-77"}, "title": {"x"},
	}); rCSRF.Code != http.StatusForbidden || !strings.Contains(rCSRF.Header().Get("Content-Type"), "text/html") ||
		strings.Contains(rCSRF.Body.String(), "case-csrf-hidden-77") {
		t.Fatalf("bad CSRF expected 403 HTML without leaking case_id, got %d body=%s", rCSRF.Code, rCSRF.Body.String())
	}
	if rNotFound := postForm("/investigate/cases/transition", "tok-alice-prg", "text/html", url.Values{
		"_csrf": {csrfAlice}, "_ui_flow": {"prg"}, "_case_id": {"case-denied-99"},
		"case_id": {"case-denied-99"}, "expected_rev": {"1"}, "target_state": {"active"}, "rationale": {"probe"},
	}); (rNotFound.Code != http.StatusNotFound && rNotFound.Code != http.StatusForbidden) ||
		!strings.Contains(rNotFound.Header().Get("Content-Type"), "text/html") ||
		strings.Contains(rNotFound.Body.String(), "case-denied-99") {
		t.Fatalf("denied/missing case HTML error must scrub case_id: %d body=%s", rNotFound.Code, rNotFound.Body.String())
	}
	if rBadN := getPage("/investigate/cases?notice=evil", "tok-alice-prg"); rBadN.Code != http.StatusBadRequest {
		t.Fatalf("invalid notice expected 400, got %d", rBadN.Code)
	}

	// 8. Explicit Accept: application/json keeps 100% JSON API contract!
	rJSON := postForm("/investigate/cases/create", "tok-alice-prg", "application/json", url.Values{
		"_csrf": {csrfAlice}, "human_id": {"CASE-JSON-1"}, "title": {"JSON Case"}, "objective": {"obj"}, "scope": {"prod"}, "rationale": {"api"},
	})
	if rJSON.Code != http.StatusCreated || !strings.Contains(rJSON.Header().Get("Content-Type"), "application/json") {
		t.Fatalf("JSON API case create expected 201 JSON, got %d ct=%s", rJSON.Code, rJSON.Header().Get("Content-Type"))
	}
	var parsed map[string]any
	if err := json.Unmarshal(rJSON.Body.Bytes(), &parsed); err != nil || parsed["case"] == nil {
		t.Fatalf("expected JSON case payload, got %v %s", err, rJSON.Body.String())
	}

	// 9. Cover all PRG redirect and notice helper branches deterministically.
	meta := invFormMeta{uiFlow: "prg", retPath: "/command/work-queue", tab: "evidence", caseID: "case-helper-1"}
	redirectCases := []struct {
		route string
		res   any
	}{
		{"/investigate/hunts/create", map[string]any{"hunt": hunt.HuntRecord{HuntID: "hnt-1"}}},
		{"/investigate/hunts/transition", map[string]any{"hunt": &hunt.HuntRecord{HuntID: "hnt-2"}}},
		{"/investigate/hunts/launch-search", map[string]any{"hunt": hunt.HuntRecord{HuntID: "hnt-3"}}},
		{"/investigate/hunts/promote-case", map[string]any{"case": casequeue.CaseRecord{CaseID: "case-p1"}}},
		{"/investigate/hunts/reuse", map[string]any{"hunt": hunt.HuntRecord{HuntID: "hnt-4"}}},
		{"/investigate/saved-queries/create", map[string]any{"asset": savedquery.SavedQueryAssetRecord{AssetID: "sq-1"}}},
		{"/investigate/saved-queries/version", map[string]any{"asset": &savedquery.SavedQueryAssetRecord{AssetID: "sq-2"}}},
		{"/investigate/saved-queries/validate", map[string]any{}},
		{"/investigate/saved-queries/share", map[string]any{}},
		{"/investigate/saved-queries/duplicate", map[string]any{}},
		{"/investigate/saved-queries/deprecate", map[string]any{}},
		{"/investigate/saved-queries/supersede", map[string]any{}},
		{"/investigate/saved-queries/archive", map[string]any{}},
		{"/investigate/saved-queries/execute", map[string]any{}},
		{"/investigate/cases/create", map[string]any{"case": &casequeue.CaseRecord{CaseID: "case-c1"}}},
		{"/investigate/cases/update", map[string]any{}},
		{"/investigate/cases/assign", map[string]any{}},
		{"/investigate/cases/transition", map[string]any{}},
		{"/investigate/cases/link-incident", map[string]any{}},
		{"/investigate/cases/accept-hunt", map[string]any{}},
		{"/investigate/cases/accept-search-link", map[string]any{}},
		{"/investigate/cases/accept-inspection-link", map[string]any{}},
		{"/investigate/cases/views/save", map[string]any{}},
		{"/investigate/cases/views/revoke", map[string]any{}},
		{"/investigate/cases/hypotheses/propose", map[string]any{}},
		{"/investigate/cases/hypotheses/link-evidence", map[string]any{}},
		{"/investigate/cases/hypotheses/transition", map[string]any{}},
		{"/investigate/cases/hypotheses/supersede", map[string]any{}},
		{"/investigate/cases/entities/register", map[string]any{}},
		{"/investigate/cases/entities/annotate", map[string]any{}},
		{"/investigate/cases/entities/pivot", map[string]any{}},
		{"/investigate/cases/entities/link", map[string]any{}},
		{"/investigate/cases/entities/flag-conflict", map[string]any{}},
		{"/investigate/cases/entities/propose-merge", map[string]any{}},
		{"/investigate/cases/entities/approve-merge", map[string]any{}},
		{"/investigate/cases/artifacts/register", map[string]any{}},
		{"/investigate/cases/artifacts/accept-proposal", map[string]any{}},
		{"/investigate/cases/artifacts/promote-attachment", map[string]any{}},
		{"/investigate/cases/artifacts/derivative", map[string]any{}},
		{"/investigate/cases/artifacts/mark-candidate", map[string]any{}},
		{"/investigate/cases/artifacts/retire", map[string]any{}},
		{"/investigate/cases/artifacts/export-prep", map[string]any{}},
		{"/investigate/cases/evidence/create", map[string]any{}},
		{"/investigate/cases/evidence/accept-candidate", map[string]any{}},
		{"/investigate/cases/evidence/qualify", map[string]any{}},
		{"/investigate/cases/evidence/contest", map[string]any{}},
		{"/investigate/cases/evidence/resolve-contest", map[string]any{}},
		{"/investigate/cases/evidence/supersede", map[string]any{}},
		{"/investigate/cases/evidence/withdraw", map[string]any{}},
		{"/investigate/cases/evidence/export-prep", map[string]any{}},
		{"/investigate/cases/findings/author", map[string]any{}},
		{"/investigate/cases/findings/submit-review", map[string]any{}},
		{"/investigate/cases/findings/confirm", map[string]any{}},
		{"/investigate/cases/findings/dispute", map[string]any{}},
		{"/investigate/cases/findings/supersede", map[string]any{}},
		{"/investigate/cases/findings/withdraw", map[string]any{}},
		{"/investigate/cases/findings/action-request-prep", map[string]any{}},
		{"/investigate/unknown", map[string]any{}},
	}
	for _, rc := range redirectCases {
		loc, _, notice := resolveInvPostRedirect(rc.route, meta, rc.res)
		if loc == "" || notice == "" {
			t.Fatalf("empty redirect for %s: loc=%q notice=%q", rc.route, loc, notice)
		}
	}
	if renderInvestigateNoticeBanner("nonexistent") != "" {
		t.Fatal("unknown notice must render empty string")
	}

	// 10. F06 & F08: verify server-authorized return paths across event-search, timeline, cases, /cmdr,
	// unwired/denied foreign routes, and WithInvestigateOffline HTML 409 block!
	if IsInvestigateOffline(nil) || !IsInvestigateOffline(WithInvestigateOffline(nil, true)) {
		t.Fatal("WithInvestigateOffline/IsInvestigateOffline nil handling failed")
	}
	if rESRet := getPage("/investigate/event-search?return=/investigate/cases", "tok-alice-prg"); rESRet.Code != http.StatusOK || !strings.Contains(rESRet.Body.String(), `href="/investigate/cases"`) {
		t.Fatalf("event-search authorized ?return=/investigate/cases failed: %d", rESRet.Code)
	}
	if rESBadRet := getPage("/investigate/event-search?return=/studio/unknown", "tok-alice-prg"); rESBadRet.Code != http.StatusOK || strings.Contains(rESBadRet.Body.String(), `data-context="return-link"`) {
		t.Fatalf("event-search unauthorized ?return=/studio/unknown must be scrubbed: %d", rESBadRet.Code)
	}
	if rTLRet := getPage("/investigate/timeline?case_id="+caseID+"&return=/investigate/cases", "tok-alice-prg"); rTLRet.Code != http.StatusOK || !strings.Contains(rTLRet.Body.String(), `href="/investigate/cases"`) {
		t.Fatalf("timeline authorized ?return=/investigate/cases failed: %d", rTLRet.Code)
	}
	if rTLBadRet := getPage("/investigate/timeline?case_id="+caseID+"&return=/studio/unknown", "tok-alice-prg"); rTLBadRet.Code != http.StatusOK || strings.Contains(rTLBadRet.Body.String(), `data-context="return-link"`) {
		t.Fatalf("timeline unauthorized ?return=/studio/unknown must be scrubbed: %d", rTLBadRet.Code)
	}
	if rCmdrRet := getPage("/investigate/cases?return=/cmdr", "tok-alice-prg"); rCmdrRet.Code != http.StatusOK || !strings.Contains(rCmdrRet.Body.String(), `href="/cmdr"`) {
		t.Fatalf("cases authorized ?return=/cmdr failed: %d", rCmdrRet.Code)
	}
	if rLocalRet := getPage("/investigate/cases?return=/investigate/cases/"+caseID, "tok-alice-prg"); rLocalRet.Code != http.StatusOK || !strings.Contains(rLocalRet.Body.String(), `href="/investigate/cases/`+caseID+`"`) {
		t.Fatalf("cases authorized local object return failed: %d", rLocalRet.Code)
	}
	if rDeniedLocal := getPage("/investigate/cases?return=/investigate/cases/missing-99", "tok-alice-prg"); rDeniedLocal.Code != http.StatusOK || strings.Contains(rDeniedLocal.Body.String(), `data-context="return-link"`) {
		t.Fatalf("missing local case return must be scrubbed: %d", rDeniedLocal.Code)
	}
	if rUnauthForeign := getPage("/investigate/cases?return=/settings/secrets", "tok-alice-prg"); rUnauthForeign.Code != http.StatusOK || strings.Contains(rUnauthForeign.Body.String(), `data-context="return-link"`) {
		t.Fatalf("unregistered foreign return must be scrubbed: %d", rUnauthForeign.Code)
	}
	// HTML offline POST returns 409 HTML cleanly!
	reqOffHTML := httptest.NewRequest(http.MethodPost, "https://cmdr.local/investigate/cases/create",
		strings.NewReader(url.Values{"_csrf": {csrfAlice}, "_ui_flow": {"prg"}, "title": {"Off"}, "objective": {"o"}, "scope": {"prod"}, "rationale": {"r"}}.Encode())).
		WithContext(WithInvestigateOffline(ctx, true))
	reqOffHTML.Header.Set("Authorization", "Bearer tok-alice-prg")
	reqOffHTML.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	reqOffHTML.Header.Set("Accept", "text/html")
	reqOffHTML.Header.Set("Origin", "https://cmdr.local")
	reqOffHTML.Header.Set("Sec-Fetch-Site", "same-origin")
	recOffHTML := httptest.NewRecorder()
	h.ServeHTTP(recOffHTML, reqOffHTML)
	if recOffHTML.Code != http.StatusConflict || !strings.Contains(recOffHTML.Header().Get("Content-Type"), "text/html") {
		t.Fatalf("offline investigate HTML POST expected 409 HTML, got %d", recOffHTML.Code)
	}
	// Cover unwired/nil resolver and denied foreign branches directly on workbench handler.
	wbNoRes := &fullInvestigateWorkbenchHandler{ws: ws}
	if wbNoRes.authorizeReturnPath(ctx, alice, "/command/work-queue") != "" || wbNoRes.authorizeReturnPath(ctx, alice, "//evil") != "" {
		t.Fatal("unwired/unsafe authorizeReturnPath must fail closed")
	}
	wbNilReg := &fullInvestigateWorkbenchHandler{
		ws: ws,
		returnAuthResolver: func(_ context.Context, _ InvestigateCallerScope) (contextenvelope.ReturnRouteAuthorizer, *contextenvelope.RouteRegistry) {
			return stubInvForeignRetAuth{}, nil
		},
	}
	if wbNilReg.authorizeReturnPath(ctx, alice, "/command/work-queue") != "" || wbNilReg.authorizeReturnPath(ctx, InvestigateCallerScope{}, "/cmdr") != "" {
		t.Fatal("nil registry or empty caller /cmdr must fail closed")
	}

	// L2 P1-1: Pre-CSRF form-decode 400 HTML error MUST authorize _return and scrub unverified object IDs!
	rBadDecode := postForm("/investigate/cases/create", "tok-alice-prg", "text/html", url.Values{
		"_ui_flow": {"prg"},
		"_return":  {"/settings/secrets/sec-1"},
		"_case_id": {"case-precsrf-leak-77"},
		"bogus":    {"1"},
	})
	if rBadDecode.Code != http.StatusBadRequest || !strings.Contains(rBadDecode.Header().Get("Content-Type"), "text/html") ||
		strings.Contains(rBadDecode.Body.String(), "/settings/secrets/sec-1") ||
		strings.Contains(rBadDecode.Body.String(), "case-precsrf-leak-77") {
		t.Fatalf("L2 P1-1: decode 400 HTML leaked unverified _return or case_id: %d body=%s", rBadDecode.Code, rBadDecode.Body.String())
	}

	// L2 P1-3: InvestigateReturnRouteAuthorizer MUST reject revoked hunts and revoked saved queries (by AssetID or QueryRef)!
	invRetAuth := NewInvestigateReturnRouteAuthorizer(alice, ws)
	if dec, _ := invRetAuth.AuthorizeReturnRoute(ctx, contextenvelope.ReturnRouteAuthRequest{
		ReturnOrigin: "/investigate/hunts/hnt-prg-1", ProductRoot: "investigate", Collection: "hunts",
		EmbeddedObjectRefs: []string{"hnt-prg-1"}, TenantRef: "tenant-a", EnvironmentRef: "prod",
	}); !dec.Allowed {
		t.Fatalf("active hunt return should be allowed before revocation: %+v", dec)
	}
	if dec, _ := invRetAuth.AuthorizeReturnRoute(ctx, contextenvelope.ReturnRouteAuthRequest{
		ReturnOrigin: "/investigate/saved-queries/sq-prg-1", ProductRoot: "investigate", Collection: "saved-queries",
		EmbeddedObjectRefs: []string{"sq-prg-1"}, TenantRef: "tenant-a", EnvironmentRef: "prod",
	}); !dec.Allowed {
		t.Fatalf("active saved query return should be allowed before revocation: %+v", dec)
	}
	ws.SourceAuthority.RevokeObject("tenant-a", "prod", "hunt", "hnt-prg-1")
	ws.SourceAuthority.RevokeObject("tenant-a", "prod", "saved-query", "sq-prg-1")
	if dec, _ := invRetAuth.AuthorizeReturnRoute(ctx, contextenvelope.ReturnRouteAuthRequest{
		ReturnOrigin: "/investigate/hunts/hnt-prg-1", ProductRoot: "investigate", Collection: "hunts",
		EmbeddedObjectRefs: []string{"hnt-prg-1"}, TenantRef: "tenant-a", EnvironmentRef: "prod",
	}); dec.Allowed {
		t.Fatalf("L2 P1-3: revoked hunt return MUST be denied: %+v", dec)
	}
	if dec, _ := invRetAuth.AuthorizeReturnRoute(ctx, contextenvelope.ReturnRouteAuthRequest{
		ReturnOrigin: "/investigate/saved-queries/sq-prg-1", ProductRoot: "investigate", Collection: "saved-queries",
		EmbeddedObjectRefs: []string{"sq-prg-1"}, TenantRef: "tenant-a", EnvironmentRef: "prod",
	}); dec.Allowed {
		t.Fatalf("L2 P1-3: revoked saved query return MUST be denied: %+v", dec)
	}
}
