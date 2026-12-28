package investigationtimeline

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
)

func TestF04_TimelineHTMLPRGWorkflowErrorsDoubleSubmitAndJSONCompat(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 28, 13, 0, 0, 0, time.UTC)
	store, err := NewFileTimelineEntryStore(filepath.Join(dir, "tl-prg.json"))
	if err != nil {
		t.Fatalf("NewFileTimelineEntryStore: %v", err)
	}
	caseAuth := &stubTimelineHTTPCaseAuth{cases: map[string]string{"case-1": "tenant-a"}}
	srcAuth := &stubTimelineHTTPSourceAuth{}
	pol := &stubTimelineHTTPPolicy{}
	mutSvc, err := NewTimelineMutationService(store, pol, caseAuth, srcAuth)
	if err != nil {
		t.Fatalf("NewTimelineMutationService: %v", err)
	}
	mutSvc.now = func() time.Time { return now }

	alice := PrincipalIdentity{
		ActorRef: "alice", TenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"},
		EnvironmentRef: "prod", AuthorizedEnvironments: []string{"prod"},
		Permissions:   []string{caseReadPermission, timelineReadPermission, PermTimelineManage, "perm.investigate.evidence.read"},
		CorrelationID: "corr-tl-prg",
	}
	viewer := PrincipalIdentity{
		ActorRef: "viewer", TenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"},
		EnvironmentRef: "prod", AuthorizedEnvironments: []string{"prod"},
		Permissions:   []string{caseReadPermission, timelineReadPermission, "perm.investigate.evidence.read"},
		CorrelationID: "corr-tl-viewer",
	}
	sessions := &stubTimelinePrincipalResolver{byToken: map[string]PrincipalIdentity{"tok-alice": alice, "tok-viewer": viewer}}
	prov, err := NewCanonicalTimelineProvider(sessions.Authenticate, store, caseAuth, srcAuth)
	if err != nil {
		t.Fatalf("NewCanonicalTimelineProvider: %v", err)
	}
	csrfSecret := []byte("0123456789abcdef0123456789abcdef-timeline-prg")
	h, err := NewTimelineMutationsHTTPHandler(TimelineMutationsHTTPConfig{
		Sessions: prov, Checker: prov, Catalog: prov, Entries: prov, Sources: prov, Mutations: mutSvc, CSRFSecret: csrfSecret,
		ReturnRouteAuthorizer: func(_ context.Context, _ PrincipalIdentity, raw string) (string, bool) {
			if raw == "/investigate/cases" {
				return raw, true
			}
			return "", false
		},
	})
	if err != nil {
		t.Fatalf("NewTimelineMutationsHTTPHandler: %v", err)
	}

	reqForCSRF := httptest.NewRequest(http.MethodGet, "https://cmdr.local/investigate/timeline?case_id=case-1&return=/investigate/cases", nil)
	reqForCSRF.Header.Set("Authorization", "Bearer tok-alice")
	csrfAlice := ComputeTimelineCSRFTokenForRequest(csrfSecret, alice, reqForCSRF)
	reqViewerCSRF := httptest.NewRequest(http.MethodGet, "https://cmdr.local/investigate/timeline?case_id=case-1", nil)
	reqViewerCSRF.Header.Set("Authorization", "Bearer tok-viewer")
	csrfViewer := ComputeTimelineCSRFTokenForRequest(csrfSecret, viewer, reqViewerCSRF)

	// 1. Rendered HTML page embeds _ui_flow=prg and _return hidden fields on forms.
	getRec := httptest.NewRecorder()
	reqForCSRF.Header.Set("Accept", "text/html")
	h.ServeHTTP(getRec, reqForCSRF)
	if getRec.Code != http.StatusOK || !strings.Contains(getRec.Body.String(), `name="_ui_flow" value="prg"`) ||
		!strings.Contains(getRec.Body.String(), `name="_return" value="/investigate/cases"`) {
		t.Fatalf("expected HTML form with _ui_flow=prg and _return, got %d %s", getRec.Code, getRec.Body.String())
	}

	// 2. Browser HTML POST create -> 303 See Other restoring case_id + return + notice=entry-created.
	postForm := func(path, token, accept string, vals url.Values) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "https://cmdr.local"+path, strings.NewReader(vals.Encode()))
		req.Header.Set("Authorization", "Bearer "+token)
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

	createVals := url.Values{
		"_csrf":       {csrfAlice},
		"_ui_flow":    {"prg"},
		"_return":     {"/investigate/cases"},
		"entry_id":    {"ent-prg-1"},
		"case_id":     {"case-1"},
		"kind":        {"observed"},
		"source_time": {"2026-12-28T12:00:00Z"},
		"timezone":    {"UTC"},
		"source_ref":  {"ev-src-1"},
		"provenance":  {"siem-a"},
		"rationale":   {"browser PRG create"},
	}
	rCreate := postForm(timelineCreateEntryRoute, "tok-alice", "text/html,application/xhtml+xml", createVals)
	if rCreate.Code != http.StatusSeeOther {
		t.Fatalf("HTML create expected 303 See Other, got %d body=%s", rCreate.Code, rCreate.Body.String())
	}
	loc := rCreate.Header().Get("Location")
	if !strings.HasPrefix(loc, "/investigate/timeline?") || !strings.Contains(loc, "case_id=case-1") ||
		!strings.Contains(loc, "notice=entry-created") || !strings.Contains(loc, "return=%2Finvestigate%2Fcases") {
		t.Fatalf("unexpected PRG redirect location: %q", loc)
	}

	// Follow 303 Location -> renders confirmation banner + created entry + correct/dispute forms with _ui_flow=prg.
	followReq := httptest.NewRequest(http.MethodGet, "https://cmdr.local"+loc, nil)
	followReq.Header.Set("Authorization", "Bearer tok-alice")
	followReq.Header.Set("Accept", "text/html")
	followRec := httptest.NewRecorder()
	h.ServeHTTP(followRec, followReq)
	if followRec.Code != http.StatusOK || !strings.Contains(followRec.Body.String(), `data-ui-notice="entry-created"`) ||
		!strings.Contains(followRec.Body.String(), "ent-prg-1") ||
		!strings.Contains(followRec.Body.String(), `data-form="timeline-correct"`) ||
		!strings.Contains(followRec.Body.String(), `data-form="timeline-dispute"`) {
		t.Fatalf("followed PRG page missing notice or entry: %d %s", followRec.Code, followRec.Body.String())
	}

	// Invalid notice query param MUST fail closed 400 (no reflected XSS).
	badNoticeReq := httptest.NewRequest(http.MethodGet, "https://cmdr.local/investigate/timeline?case_id=case-1&notice=<script>", nil)
	badNoticeReq.Header.Set("Authorization", "Bearer tok-alice")
	badNoticeRec := httptest.NewRecorder()
	h.ServeHTTP(badNoticeRec, badNoticeReq)
	if badNoticeRec.Code != http.StatusBadRequest {
		t.Fatalf("invalid notice expected 400, got %d", badNoticeRec.Code)
	}

	// 3. Browser HTML POST dispute -> 303 See Other, then double-submit with stale rev -> 409 HTML conflict banner!
	dispVals := url.Values{
		"_csrf":        {csrfAlice},
		"_ui_flow":     {"prg"},
		"_case_id":     {"case-1"},
		"_return":      {"/investigate/cases"},
		"entry_id":     {"ent-prg-1"},
		"expected_rev": {"1"},
		"reason":       {"contesting timestamp"},
	}
	rDisp := postForm(timelineDisputeEntryRoute, "tok-alice", "text/html", dispVals)
	if rDisp.Code != http.StatusSeeOther || !strings.Contains(rDisp.Header().Get("Location"), "notice=entry-disputed") {
		t.Fatalf("HTML dispute expected 303 with notice=entry-disputed, got %d loc=%q body=%s", rDisp.Code, rDisp.Header().Get("Location"), rDisp.Body.String())
	}
	rDouble := postForm(timelineDisputeEntryRoute, "tok-alice", "text/html", dispVals)
	if rDouble.Code != http.StatusConflict || !strings.Contains(rDouble.Header().Get("Content-Type"), "text/html") ||
		!strings.Contains(rDouble.Body.String(), `data-ui-state="error"`) ||
		!strings.Contains(rDouble.Body.String(), `data-action="back-to-surface"`) ||
		!strings.Contains(rDouble.Body.String(), `data-context="return-link"`) {
		t.Fatalf("double-submit dispute expected 409 HTML error with context, got %d ct=%s body=%s", rDouble.Code, rDouble.Header().Get("Content-Type"), rDouble.Body.String())
	}

	// 4. Browser HTML POST correct -> 303 See Other with notice=entry-corrected.
	corVals := url.Values{
		"_csrf":          {csrfAlice},
		"_ui_flow":       {"prg"},
		"_case_id":       {"case-1"},
		"_return":        {"/investigate/cases"},
		"entry_id":       {"ent-prg-2"},
		"predecessor_id": {"ent-prg-1"},
		"expected_rev":   {"2"},
		"source_time":    {"2026-12-28T12:05:00Z"},
		"timezone":       {"UTC"},
		"provenance":     {"siem-a"},
		"reason":         {"corrected timestamp"},
	}
	rCor := postForm(timelineCorrectEntryRoute, "tok-alice", "text/html", corVals)
	if rCor.Code != http.StatusSeeOther || !strings.Contains(rCor.Header().Get("Location"), "notice=entry-corrected") {
		t.Fatalf("HTML correct expected 303, got %d loc=%q body=%s", rCor.Code, rCor.Header().Get("Location"), rCor.Body.String())
	}

	// 5. Validation error (400), permission denied (403), invalid CSRF (403), and cross-origin (403) return HTML (never raw JSON) for HTML requests.
	badVals := url.Values{"_csrf": {csrfAlice}, "_ui_flow": {"prg"}, "case_id": {"case-1"}, "kind": {"invalid"}}
	if rBad := postForm(timelineCreateEntryRoute, "tok-alice", "text/html", badVals); rBad.Code != http.StatusBadRequest || !strings.Contains(rBad.Header().Get("Content-Type"), "text/html") {
		t.Fatalf("HTML validation error expected 400 HTML, got %d %s", rBad.Code, rBad.Header().Get("Content-Type"))
	}
	badUIFlow := url.Values{"_csrf": {csrfAlice}, "_ui_flow": {"evil"}, "case_id": {"case-1"}}
	if rBadFlow := postForm(timelineCreateEntryRoute, "tok-alice", "text/html", badUIFlow); rBadFlow.Code != http.StatusBadRequest || !strings.Contains(rBadFlow.Header().Get("Content-Type"), "text/html") {
		t.Fatalf("invalid _ui_flow expected 400 HTML, got %d", rBadFlow.Code)
	}
	viewerVals := url.Values{
		"_csrf": {csrfViewer}, "_ui_flow": {"prg"}, "case_id": {"case-1"}, "kind": {"observed"},
		"source_time": {"2026-12-28T12:00:00Z"}, "timezone": {"UTC"}, "source_ref": {"ev-1"}, "provenance": {"p"}, "rationale": {"r"},
	}
	if rForb := postForm(timelineCreateEntryRoute, "tok-viewer", "text/html", viewerVals); rForb.Code != http.StatusForbidden || !strings.Contains(rForb.Header().Get("Content-Type"), "text/html") || !strings.Contains(rForb.Body.String(), `data-ui-state="error"`) {
		t.Fatalf("HTML permission denied expected 403 HTML, got %d %s", rForb.Code, rForb.Body.String())
	}
	badCSRFVals := url.Values{"_csrf": {"wrong"}, "_ui_flow": {"prg"}, "_case_id": {"case-csrf-hidden-77"}, "case_id": {"case-csrf-hidden-77"}}
	if rCSRF := postForm(timelineCreateEntryRoute, "tok-alice", "text/html", badCSRFVals); rCSRF.Code != http.StatusForbidden ||
		!strings.Contains(rCSRF.Header().Get("Content-Type"), "text/html") || strings.Contains(rCSRF.Body.String(), "case-csrf-hidden-77") {
		t.Fatalf("HTML CSRF failure expected 403 HTML without leaking case_id, got %d body=%s", rCSRF.Code, rCSRF.Body.String())
	}
	deniedCaseVals := url.Values{
		"_csrf": {csrfAlice}, "_ui_flow": {"prg"}, "_case_id": {"case-denied-99"}, "case_id": {"case-denied-99"},
		"kind": {"observed"}, "source_time": {"2026-12-28T12:00:00Z"}, "timezone": {"UTC"},
		"source_ref": {"ev-src-1"}, "provenance": {"p"}, "rationale": {"r"},
	}
	if rDen := postForm(timelineCreateEntryRoute, "tok-alice", "text/html", deniedCaseVals); (rDen.Code != http.StatusForbidden && rDen.Code != http.StatusNotFound) ||
		!strings.Contains(rDen.Header().Get("Content-Type"), "text/html") || strings.Contains(rDen.Body.String(), "case-denied-99") {
		t.Fatalf("denied/missing timeline case HTML error leaked case_id: %d body=%s", rDen.Code, rDen.Body.String())
	}
	xOrigReq := httptest.NewRequest(http.MethodPost, "https://cmdr.local"+timelineCreateEntryRoute, strings.NewReader("case_id=case-1"))
	xOrigReq.Header.Set("Authorization", "Bearer tok-alice")
	xOrigReq.Header.Set("Accept", "text/html")
	xOrigReq.Header.Set("Origin", "https://evil.example")
	xOrigRec := httptest.NewRecorder()
	h.ServeHTTP(xOrigRec, xOrigReq)
	if xOrigRec.Code != http.StatusForbidden || !strings.Contains(xOrigRec.Header().Get("Content-Type"), "text/html") {
		t.Fatalf("HTML cross-origin expected 403 HTML, got %d", xOrigRec.Code)
	}

	// 6. Explicit Accept: application/json preserves 100% JSON API contract even if _ui_flow=prg is absent or present!
	jsonVals := url.Values{
		"_csrf": {csrfAlice}, "entry_id": {"ent-json-1"}, "case_id": {"case-1"}, "kind": {"observed"},
		"source_time": {"2026-12-28T12:10:00Z"}, "timezone": {"UTC"}, "source_ref": {"ev-src-1"},
		"provenance": {"siem-a"}, "rationale": {"api create"},
	}
	rJSON := postForm(timelineCreateEntryRoute, "tok-alice", "application/json", jsonVals)
	if rJSON.Code != http.StatusCreated || !strings.Contains(rJSON.Header().Get("Content-Type"), "application/json") {
		t.Fatalf("JSON API create expected 201 JSON, got %d ct=%s body=%s", rJSON.Code, rJSON.Header().Get("Content-Type"), rJSON.Body.String())
	}
	var parsed map[string]any
	if err := json.Unmarshal(rJSON.Body.Bytes(), &parsed); err != nil || parsed["entry"] == nil {
		t.Fatalf("expected valid JSON entry payload, got %v %s", err, rJSON.Body.String())
	}

	// 7. Malformed / unsupported form fields return clean HTML or JSON 400 errors.
	badFieldVals := url.Values{"_csrf": {csrfAlice}, "_ui_flow": {"prg"}, "unknown_field": {"1"}}
	if rUnk := postForm(timelineCreateEntryRoute, "tok-alice", "text/html", badFieldVals); rUnk.Code != http.StatusBadRequest ||
		!strings.Contains(rUnk.Header().Get("Content-Type"), "text/html") {
		t.Fatalf("unsupported form field HTML expected 400 HTML, got %d", rUnk.Code)
	}
	if rUnkJSON := postForm(timelineCreateEntryRoute, "tok-alice", "application/json", url.Values{"unknown_field": {"1"}}); rUnkJSON.Code != http.StatusBadRequest ||
		!strings.Contains(rUnkJSON.Header().Get("Content-Type"), "application/json") {
		t.Fatalf("unsupported form field JSON expected 400 JSON, got %d", rUnkJSON.Code)
	}
	if rBadMeta := postForm(timelineCreateEntryRoute, "tok-alice", "text/html", url.Values{"_ui_flow": {"prg"}, "_return": {"/cmdr\r\n"}}); rBadMeta.Code != http.StatusBadRequest {
		t.Fatalf("CRLF in _return expected 400, got %d", rBadMeta.Code)
	}
	if rBadMetaJSON := postForm(timelineCreateEntryRoute, "tok-alice", "application/json", url.Values{"_return": {"/cmdr\r\n"}}); rBadMetaJSON.Code != http.StatusBadRequest {
		t.Fatalf("CRLF in _return JSON expected 400, got %d", rBadMetaJSON.Code)
	}
	if rBadFlowJSON := postForm(timelineCreateEntryRoute, "tok-alice", "application/json", url.Values{"_ui_flow": {"bad"}}); rBadFlowJSON.Code != http.StatusBadRequest {
		t.Fatalf("invalid _ui_flow JSON expected 400, got %d", rBadFlowJSON.Code)
	}
	badPctReq := httptest.NewRequest(http.MethodPost, "https://cmdr.local"+timelineCreateEntryRoute, strings.NewReader("case_id=%ZZ"))
	badPctReq.Header.Set("Authorization", "Bearer tok-alice")
	badPctReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	badPctReq.Header.Set("Accept", "text/html")
	badPctReq.Header.Set("Origin", "https://cmdr.local")
	badPctReq.Header.Set("Sec-Fetch-Site", "same-origin")
	badPctRec := httptest.NewRecorder()
	h.ServeHTTP(badPctRec, badPctReq)
	if badPctRec.Code != http.StatusBadRequest || !strings.Contains(badPctRec.Header().Get("Content-Type"), "text/html") {
		t.Fatalf("malformed percent-encoding expected 400 HTML, got %d", badPctRec.Code)
	}
	// L2 P1-1: Pre-CSRF form-decode 400 HTML errors MUST authorize _return and scrub unverified case_id!
	rBadDecode := postForm(timelineCreateEntryRoute, "tok-alice", "text/html", url.Values{
		"_ui_flow": {"prg"},
		"_return":  {"/settings/secrets/sec-1"},
		"_case_id": {"case-precsrf-leak-77"},
		"bogus":    {"1"},
	})
	if rBadDecode.Code != http.StatusBadRequest || !strings.Contains(rBadDecode.Header().Get("Content-Type"), "text/html") ||
		strings.Contains(rBadDecode.Body.String(), "/settings/secrets/sec-1") ||
		strings.Contains(rBadDecode.Body.String(), "case-precsrf-leak-77") {
		t.Fatalf("L2 P1-1: timeline decode 400 HTML leaked unverified _return or case_id: %d body=%s", rBadDecode.Code, rBadDecode.Body.String())
	}
	rBadUnc := postForm(timelineCreateEntryRoute, "tok-alice", "text/html", url.Values{
		"_ui_flow":             {"prg"},
		"_return":              {"/settings/secrets/sec-1"},
		"_case_id":             {"case-precsrf-leak-88"},
		"clock_uncertainty_ms": {"not-an-int"},
	})
	if rBadUnc.Code != http.StatusBadRequest || strings.Contains(rBadUnc.Body.String(), "/settings/secrets/sec-1") ||
		strings.Contains(rBadUnc.Body.String(), "case-precsrf-leak-88") {
		t.Fatalf("L2 P1-1: pre-CSRF invalid-clock-uncertainty leaked _return or case_id: %d body=%s", rBadUnc.Code, rBadUnc.Body.String())
	}
}

func TestF04_TimelinePRGHelperAndErrorContracts(t *testing.T) {
	secret := []byte("0123456789abcdef0123456789abcdef-timeline-helper")
	p := PrincipalIdentity{ActorRef: "alice", TenantRef: "tenant-a", EnvironmentRef: "prod"}
	tok := ComputeTimelineCSRFToken(secret, p)
	if !VerifyTimelineCSRFToken(secret, p, tok) {
		t.Fatal("VerifyTimelineCSRFToken failed for valid token")
	}
	if VerifyTimelineCSRFToken([]byte("short"), p, tok) || VerifyTimelineCSRFToken(secret, p, "bad") {
		t.Fatal("VerifyTimelineCSRFToken must reject short secret or short token")
	}

	if wantsTimelineHTMLPost(nil, "prg") {
		t.Fatal("nil request must not want HTML POST")
	}
	plainReq := httptest.NewRequest(http.MethodPost, "https://cmdr.local"+timelineCreateEntryRoute, nil)
	if !wantsTimelineHTMLPost(plainReq, "prg") || wantsTimelineHTMLPost(plainReq, "") {
		t.Fatal("_ui_flow=prg fallback failed")
	}
	if got := buildTimelineRedirectURL("", "", ""); got != timelineInteractiveRoute {
		t.Fatalf("expected bare route, got %q", got)
	}

	for _, tc := range []struct {
		err     error
		manage  bool
		wantSt  int
		wantCod string
	}{
		{ErrTimelineInvalidInput, false, http.StatusBadRequest, "invalid-input"},
		{ErrTimelineUnauthorized, false, http.StatusForbidden, "forbidden"},
		{ErrTimelineUnauthorized, true, http.StatusNotFound, "not-found"},
		{ErrTimelineNotFound, false, http.StatusNotFound, "not-found"},
		{ErrTimelineConflict, false, http.StatusConflict, "conflict"},
		{ErrTimelineInvariant, false, http.StatusUnprocessableEntity, "invariant-violation"},
		{timelineGenericErrSentinel{}, false, http.StatusServiceUnavailable, "unavailable"},
	} {
		st, code := mapTimelineMutationErr(tc.err, tc.manage)
		if st != tc.wantSt || code != tc.wantCod {
			t.Fatalf("mapTimelineMutationErr(%v,%v)=(%d,%q), want (%d,%q)", tc.err, tc.manage, st, code, tc.wantSt, tc.wantCod)
		}
		if msg := timelineErrorMessageForCode(st, code); msg == "" {
			t.Fatalf("empty timeline error message for (%d,%q)", st, code)
		}
	}
	if msg := timelineErrorMessageForCode(http.StatusForbidden, "csrf-invalid"); !strings.Contains(msg, "CSRF") {
		t.Fatalf("unexpected csrf message: %q", msg)
	}
}

type timelineGenericErrSentinel struct{}

func (timelineGenericErrSentinel) Error() string { return "generic-error" }
