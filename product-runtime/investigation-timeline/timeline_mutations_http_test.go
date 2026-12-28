package investigationtimeline

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type stubTimelinePrincipalResolver struct {
	byToken map[string]PrincipalIdentity
}

func (s *stubTimelinePrincipalResolver) Authenticate(r *http.Request) (PrincipalIdentity, error) {
	tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	p, ok := s.byToken[tok]
	if !ok {
		return PrincipalIdentity{}, errors.New("unauthorized")
	}
	return p, nil
}

type stubTimelineHTTPPolicy struct {
	deny        bool
	blockedActs map[string]bool
}

func (p *stubTimelineHTTPPolicy) CheckClass2Authority(ctx context.Context, req TimelineClass2Request) (bool, string, error) {
	if p.deny || (p.blockedActs != nil && p.blockedActs[req.Action]) {
		return false, "denied", nil
	}
	return true, "allowed", nil
}

type stubTimelineHTTPCaseAuth struct {
	cases map[string]string
}

func (a *stubTimelineHTTPCaseAuth) ListCasesForScope(_ context.Context, _, _ string) ([]string, error) {
	out := make([]string, 0, len(a.cases))
	for id := range a.cases {
		out = append(out, id)
	}
	return out, nil
}

func (a *stubTimelineHTTPCaseAuth) AuthorizeCaseRead(_ context.Context, p PrincipalIdentity, caseID string) (string, error) {
	if tenant, ok := a.cases[caseID]; ok && tenant == p.TenantRef && tlHasPerm(p.Permissions, caseReadPermission) {
		return "allow", nil
	}
	return "deny", nil
}

type stubTimelineHTTPSourceAuth struct{}

func (a *stubTimelineHTTPSourceAuth) ResolveSourceIdentity(_ context.Context, tenant, env, caseID, ref string) (SourceOwnerIdentity, error) {
	return SourceOwnerIdentity{Reference: ref, Kind: "evidence", ObjectID: ref, Tenant: tenant, Environment: env, CaseID: caseID}, nil
}

func (a *stubTimelineHTTPSourceAuth) AuthorizeSourceRead(_ context.Context, p PrincipalIdentity, _ SourceOwnerIdentity, _ string) (string, error) {
	if tlHasPerm(p.Permissions, "perm.investigate.evidence.read") {
		return "allow", nil
	}
	return "deny", nil
}

func TestTimelineMutationsHTTP_InteractiveHTMLCSRFConcurrencyAndSecurity(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 25, 19, 30, 0, 0, time.UTC)
	store, err := NewFileTimelineEntryStore(filepath.Join(dir, "tl-http.json"))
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
		CorrelationID: "corr-tl-1",
	}
	reader := PrincipalIdentity{
		ActorRef: "bob", TenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"},
		EnvironmentRef: "prod", AuthorizedEnvironments: []string{"prod"},
		Permissions: []string{caseReadPermission, timelineReadPermission, "perm.investigate.evidence.read"},
	}
	noPerm := PrincipalIdentity{
		ActorRef: "zero", TenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"},
		EnvironmentRef: "prod", AuthorizedEnvironments: []string{"prod"},
	}
	sessions := &stubTimelinePrincipalResolver{byToken: map[string]PrincipalIdentity{
		"tok-alice": alice, "tok-bob": reader, "tok-zero": noPerm,
	}}
	prov, err := NewCanonicalTimelineProvider(sessions.Authenticate, store, caseAuth, srcAuth)
	if err != nil {
		t.Fatalf("NewCanonicalTimelineProvider: %v", err)
	}
	csrfSecret := []byte("0123456789abcdef0123456789abcdef")

	if _, err := NewTimelineMutationsHTTPHandler(TimelineMutationsHTTPConfig{}); err == nil {
		t.Fatal("expected nil config rejected")
	}
	if _, err := NewTimelineMutationsHTTPHandler(TimelineMutationsHTTPConfig{
		Sessions: prov, Checker: prov, Catalog: prov, Entries: prov, Sources: prov, Mutations: mutSvc, CSRFSecret: []byte("short"),
	}); err == nil {
		t.Fatal("expected short CSRF secret rejected")
	}

	h, err := NewTimelineMutationsHTTPHandler(TimelineMutationsHTTPConfig{
		Sessions: prov, Checker: prov, Catalog: prov, Entries: prov, Sources: prov, Mutations: mutSvc, CSRFSecret: csrfSecret,
	})
	if err != nil {
		t.Fatalf("NewTimelineMutationsHTTPHandler: %v", err)
	}
	bearerReq := func(tok string) *http.Request {
		r := httptest.NewRequest(http.MethodPost, "/investigate/timeline/entries", nil)
		r.Header.Set("Authorization", "Bearer "+tok)
		return r
	}
	aliceCSRF := ComputeTimelineCSRFTokenForRequest(csrfSecret, alice, bearerReq("tok-alice"))

	// 1. POST /investigate/timeline/entries via form-urlencoded (CreateEntry) + CSRF + Origin checks!
	form := url.Values{
		"_csrf": {aliceCSRF}, "case_id": {"case-1"}, "kind": {"observed"},
		"source_ref": {"ev-1"}, "source_time": {"2026-12-25T19:00:00Z"}, "timezone": {"UTC"},
		"provenance": {"edr-sensor"}, "rationale": {"initial event"},
	}
	reqCreate := httptest.NewRequest(http.MethodPost, "/investigate/timeline/entries", strings.NewReader(form.Encode()))
	reqCreate.Host = "cmdr.local"
	reqCreate.Header.Set("Authorization", "Bearer tok-alice")
	reqCreate.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	reqCreate.Header.Set("Origin", "https://cmdr.local")
	reqCreate.Header.Set("Sec-Fetch-Site", "same-origin")
	recCreate := httptest.NewRecorder()
	h.ServeHTTP(recCreate, reqCreate)
	if recCreate.Code != http.StatusCreated {
		t.Fatalf("CreateEntry HTTP expected 201, got %d body=%s", recCreate.Code, recCreate.Body.String())
	}
	var createOut struct {
		Entry StoredTimelineEntry `json:"entry"`
	}
	_ = json.Unmarshal(recCreate.Body.Bytes(), &createOut)
	entryID := createOut.Entry.Entry.ID
	if entryID == "" || createOut.Entry.Revision != 1 {
		t.Fatalf("unexpected created entry: %+v", createOut)
	}

	// 2. GET /investigate/timeline HTML & JSON: real server states + F08 ?ui_state= 400 rejection + forms only for manager!
	for _, st := range []string{"loading", "empty", "partial", "stale", "partial-stale", "error", "offline"} {
		req := httptest.NewRequest(http.MethodGet, "/investigate/timeline?case_id=case-1&ui_state="+st, nil)
		req.Header.Set("Authorization", "Bearer tok-alice")
		req.Header.Set("Accept", "text/html")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("F08 synthetic ui_state=%q expected 400, got %d", st, rec.Code)
		}
	}
	reqNorm := httptest.NewRequest(http.MethodGet, "/investigate/timeline?case_id=case-1&return=%2Finvestigate%2Ftimeline", nil)
	reqNorm.Header.Set("Authorization", "Bearer tok-alice")
	reqNorm.Header.Set("Accept", "text/html")
	recNorm := httptest.NewRecorder()
	h.ServeHTTP(recNorm, reqNorm)
	if recNorm.Code != http.StatusOK || !strings.Contains(recNorm.Body.String(), `aria-label="Context bar"`) ||
		!strings.Contains(recNorm.Body.String(), entryID) || !strings.Contains(recNorm.Body.String(), `action="/investigate/timeline/entries/correct"`) ||
		!strings.Contains(recNorm.Body.String(), `data-context="return-link" href="/investigate/timeline"`) {
		t.Fatalf("GET interactive timeline failed: %d body=%s", recNorm.Code, recNorm.Body.String())
	}
	// F06: Unwired foreign ?return=/investigate/cases is scrubbed fail-closed!
	reqForbRet := httptest.NewRequest(http.MethodGet, "/investigate/timeline?case_id=case-1&return=%2Finvestigate%2Fcases", nil)
	reqForbRet.Header.Set("Authorization", "Bearer tok-alice")
	reqForbRet.Header.Set("Accept", "text/html")
	recForbRet := httptest.NewRecorder()
	h.ServeHTTP(recForbRet, reqForbRet)
	if recForbRet.Code != http.StatusOK || strings.Contains(recForbRet.Body.String(), `data-context="return-link"`) {
		t.Fatalf("F06 unwired foreign return must be scrubbed: %d", recForbRet.Code)
	}
	// F08: Real server offline context renders data-ui-state="offline" + disables forms and blocks POST with 409!
	reqOff := httptest.NewRequest(http.MethodGet, "/investigate/timeline?case_id=case-1", nil).WithContext(WithTimelineOffline(context.Background(), true))
	reqOff.Header.Set("Authorization", "Bearer tok-alice")
	reqOff.Header.Set("Accept", "text/html")
	recOff := httptest.NewRecorder()
	h.ServeHTTP(recOff, reqOff)
	if recOff.Code != http.StatusOK || !strings.Contains(recOff.Body.String(), `data-ui-state="offline"`) {
		t.Fatalf("real offline timeline expected 200+offline, got %d", recOff.Code)
	}
	reqOffPost := httptest.NewRequest(http.MethodPost, "https://cmdr.local/investigate/timeline/entries/dispute",
		strings.NewReader(`{"entry_id":"`+entryID+`","expected_rev":1,"reason":"offline write"}`)).WithContext(WithTimelineOffline(context.Background(), true))
	reqOffPost.Header.Set("Authorization", "Bearer tok-alice")
	reqOffPost.Header.Set("Content-Type", "application/json")
	reqOffPost.Header.Set("X-CSRF-Token", aliceCSRF)
	reqOffPost.Header.Set("Origin", "https://cmdr.local")
	reqOffPost.Header.Set("Sec-Fetch-Site", "same-origin")
	recOffPost := httptest.NewRecorder()
	h.ServeHTTP(recOffPost, reqOffPost)
	if recOffPost.Code != http.StatusConflict {
		t.Fatalf("offline timeline POST expected 409, got %d body=%s", recOffPost.Code, recOffPost.Body.String())
	}
	// Read-only bob sees entry but ZERO mutation forms!
	reqBob := httptest.NewRequest(http.MethodGet, "/investigate/timeline?case_id=case-1", nil)
	reqBob.Header.Set("Authorization", "Bearer tok-bob")
	reqBob.Header.Set("Accept", "text/html")
	recBob := httptest.NewRecorder()
	h.ServeHTTP(recBob, reqBob)
	if recBob.Code != http.StatusOK || strings.Contains(recBob.Body.String(), `action="/investigate/timeline/entries"`) {
		t.Fatalf("read-only user must not receive mutation forms: %d %s", recBob.Code, recBob.Body.String())
	}
	// Zero-permission user gets 403 permission-denied on empty case_id and uniform 404 on case-1!
	reqZero := httptest.NewRequest(http.MethodGet, "/investigate/timeline", nil)
	reqZero.Header.Set("Authorization", "Bearer tok-zero")
	recZero := httptest.NewRecorder()
	h.ServeHTTP(recZero, reqZero)
	if recZero.Code != http.StatusForbidden || !strings.Contains(recZero.Body.String(), `data-ui-state="permission-denied"`) {
		t.Fatalf("zero-perm GET /investigate/timeline expected 403, got %d", recZero.Code)
	}
	reqZeroCase := httptest.NewRequest(http.MethodGet, "/investigate/timeline?case_id=case-1", nil)
	reqZeroCase.Header.Set("Authorization", "Bearer tok-zero")
	recZeroCase := httptest.NewRecorder()
	h.ServeHTTP(recZeroCase, reqZeroCase)
	if recZeroCase.Code != http.StatusNotFound {
		t.Fatalf("unauthorized case timeline expected uniform 404, got %d", recZeroCase.Code)
	}
	// JSON GET
	reqJSON := httptest.NewRequest(http.MethodGet, "/investigate/timeline?case_id=case-1", nil)
	reqJSON.Header.Set("Authorization", "Bearer tok-alice")
	reqJSON.Header.Set("Accept", "application/json")
	recJSON := httptest.NewRecorder()
	h.ServeHTTP(recJSON, reqJSON)
	if recJSON.Code != http.StatusOK || !strings.Contains(recJSON.Body.String(), entryID) {
		t.Fatalf("JSON GET expected 200, got %d", recJSON.Code)
	}

	// 3. Adversarial POST checks: missing CSRF, cross-origin, decision kind blocked (422), missing/stale expected_rev (400/409), read-only bob forbidden (403)!
	postJSON := func(path, tok, csrf, origin, sfs string, body any) *httptest.ResponseRecorder {
		raw, _ := json.Marshal(body)
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(raw))
		req.Host = "cmdr.local"
		if tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		req.Header.Set("Content-Type", "application/json")
		if csrf != "" {
			req.Header.Set("X-CSRF-Token", csrf)
		}
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		if sfs != "" {
			req.Header.Set("Sec-Fetch-Site", sfs)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	if r := postJSON("/investigate/timeline/entries", "tok-alice", "", "https://cmdr.local", "same-origin", map[string]any{"case_id": "case-1"}); r.Code != http.StatusForbidden {
		t.Fatalf("missing CSRF expected 403, got %d", r.Code)
	}
	if r := postJSON("/investigate/timeline/entries", "tok-alice", aliceCSRF, "https://evil.example", "same-origin", map[string]any{"case_id": "case-1"}); r.Code != http.StatusForbidden {
		t.Fatalf("mismatched Origin expected 403, got %d", r.Code)
	}
	if r := postJSON("/investigate/timeline/entries", "tok-alice", aliceCSRF, "https://cmdr.local", "cross-site", map[string]any{"case_id": "case-1"}); r.Code != http.StatusForbidden {
		t.Fatalf("cross-site Sec-Fetch-Site expected 403, got %d", r.Code)
	}
	if r := postJSON("/investigate/timeline/entries", "tok-alice", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"case_id": "case-1", "kind": "decision", "source_ref": "ev-1", "source_time": "2026-12-25T19:00:00Z", "timezone": "UTC", "provenance": "p", "rationale": "r",
	}); r.Code != http.StatusUnprocessableEntity {
		t.Fatalf("decision kind expected 422, got %d", r.Code)
	}
	if r := postJSON("/investigate/timeline/entries/dispute", "tok-alice", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"entry_id": entryID, "expected_rev": 0, "reason": "r",
	}); r.Code != http.StatusBadRequest {
		t.Fatalf("dispute expected_rev=0 expected 400, got %d", r.Code)
	}
	if r := postJSON("/investigate/timeline/entries/dispute", "tok-alice", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"entry_id": entryID, "expected_rev": 99, "reason": "stale rev",
	}); r.Code != http.StatusConflict {
		t.Fatalf("dispute stale expected_rev expected 409, got %d", r.Code)
	}

	// 4. Valid Dispute (rev 1 -> rev 2) followed by Correct (rev 2 -> new v2 entry)!
	if r := postJSON("/investigate/timeline/entries/dispute", "tok-alice", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"entry_id": entryID, "expected_rev": 1, "reason": "timestamp skew",
	}); r.Code != http.StatusOK {
		t.Fatalf("valid dispute expected 200, got %d body=%s", r.Code, r.Body.String())
	}
	if r := postJSON("/investigate/timeline/entries/correct", "tok-alice", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"predecessor_id": entryID, "expected_rev": 1, "source_time": "2026-12-25T19:01:00Z", "timezone": "UTC", "provenance": "edr", "reason": "stale rev",
	}); r.Code != http.StatusConflict {
		t.Fatalf("correct with stale rev 1 after dispute expected 409, got %d", r.Code)
	}
	if r := postJSON("/investigate/timeline/entries/correct", "tok-alice", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"predecessor_id": entryID, "expected_rev": 2, "source_time": "2026-12-25T19:01:00Z", "timezone": "UTC", "provenance": "edr", "reason": "corrected clock skew",
	}); r.Code != http.StatusOK {
		t.Fatalf("valid correct expected 200, got %d body=%s", r.Code, r.Body.String())
	}
	// Read-only bob attempting dispute -> 403!
	bobCSRF := ComputeTimelineCSRFTokenForRequest(csrfSecret, reader, bearerReq("tok-bob"))
	if r := postJSON("/investigate/timeline/entries/dispute", "tok-bob", bobCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"entry_id": entryID, "expected_rev": 3, "reason": "unauth",
	}); r.Code != http.StatusForbidden {
		t.Fatalf("read-only bob dispute expected 403, got %d", r.Code)
	}

	// 5. Additional edge coverage: form-urlencoded correct/dispute, unknown path, method not allowed, bad JSON/form, media type, zero-perm JSON!
	reqNotFound := httptest.NewRequest(http.MethodGet, "/investigate/timeline/unknown", nil)
	recNF := httptest.NewRecorder()
	h.ServeHTTP(recNF, reqNotFound)
	if recNF.Code != http.StatusNotFound {
		t.Fatalf("unknown route expected 404, got %d", recNF.Code)
	}
	reqBadMethod := httptest.NewRequest(http.MethodPost, "/investigate/timeline", nil)
	recBM := httptest.NewRecorder()
	h.ServeHTTP(recBM, reqBadMethod)
	if recBM.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST /investigate/timeline expected 405, got %d", recBM.Code)
	}
	reqGetPost := httptest.NewRequest(http.MethodGet, "/investigate/timeline/entries", nil)
	recGP := httptest.NewRecorder()
	h.ServeHTTP(recGP, reqGetPost)
	if recGP.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET /investigate/timeline/entries expected 405, got %d", recGP.Code)
	}
	for _, badURL := range []string{"/investigate/timeline?tenant=tenant-b", "/investigate/timeline?ui_state=invalid", "/investigate/timeline?case_id=bad*case"} {
		r := httptest.NewRequest(http.MethodGet, badURL, nil)
		r.Header.Set("Authorization", "Bearer tok-alice")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("%s expected 400, got %d", badURL, rec.Code)
		}
	}
	reqUnauth := httptest.NewRequest(http.MethodGet, "/investigate/timeline", nil)
	recUnauth := httptest.NewRecorder()
	h.ServeHTTP(recUnauth, reqUnauth)
	if recUnauth.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated GET expected 401, got %d", recUnauth.Code)
	}
	reqZeroJSON := httptest.NewRequest(http.MethodGet, "/investigate/timeline", nil)
	reqZeroJSON.Header.Set("Authorization", "Bearer tok-zero")
	reqZeroJSON.Header.Set("Accept", "application/json")
	recZJ := httptest.NewRecorder()
	h.ServeHTTP(recZJ, reqZeroJSON)
	if recZJ.Code != http.StatusForbidden {
		t.Fatalf("zero-perm JSON expected 403, got %d", recZJ.Code)
	}
	reqBadCT := httptest.NewRequest(http.MethodPost, "/investigate/timeline/entries", strings.NewReader("x"))
	reqBadCT.Header.Set("Authorization", "Bearer tok-alice")
	reqBadCT.Header.Set("Content-Type", "text/plain")
	recCT := httptest.NewRecorder()
	h.ServeHTTP(recCT, reqBadCT)
	if recCT.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("bad Content-Type expected 415, got %d", recCT.Code)
	}
	reqBadJSON := httptest.NewRequest(http.MethodPost, "/investigate/timeline/entries", strings.NewReader(`{"unknown":1}`))
	reqBadJSON.Header.Set("Authorization", "Bearer tok-alice")
	reqBadJSON.Header.Set("Content-Type", "application/json")
	recBJ := httptest.NewRecorder()
	h.ServeHTTP(recBJ, reqBadJSON)
	if recBJ.Code != http.StatusBadRequest {
		t.Fatalf("unknown JSON field expected 400, got %d", recBJ.Code)
	}
	// Form-urlencoded dispute & correct on newly created entry #2.
	fC2 := url.Values{"_csrf": {aliceCSRF}, "case_id": {"case-1"}, "kind": {"inferred"}, "source_ref": {"ev-1"}, "source_time": {"2026-12-25T19:05:00Z"}, "timezone": {"UTC"}, "provenance": {"analyst"}, "clock_uncertainty_ms": {"500"}, "rationale": {"r2"}}
	reqC2 := httptest.NewRequest(http.MethodPost, "/investigate/timeline/entries", strings.NewReader(fC2.Encode()))
	reqC2.Header.Set("Authorization", "Bearer tok-alice")
	reqC2.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	recC2 := httptest.NewRecorder()
	h.ServeHTTP(recC2, reqC2)
	if recC2.Code != http.StatusCreated {
		t.Fatalf("form create #2 expected 201, got %d %s", recC2.Code, recC2.Body.String())
	}
	var c2Out struct {
		Entry StoredTimelineEntry `json:"entry"`
	}
	_ = json.Unmarshal(recC2.Body.Bytes(), &c2Out)
	fD2 := url.Values{"_csrf": {aliceCSRF}, "entry_id": {c2Out.Entry.Entry.ID}, "expected_rev": {"1"}, "reason": {"form dispute"}}
	reqD2 := httptest.NewRequest(http.MethodPost, "/investigate/timeline/entries/dispute", strings.NewReader(fD2.Encode()))
	reqD2.Header.Set("Authorization", "Bearer tok-alice")
	reqD2.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	recD2 := httptest.NewRecorder()
	h.ServeHTTP(recD2, reqD2)
	if recD2.Code != http.StatusOK {
		t.Fatalf("form dispute expected 200, got %d %s", recD2.Code, recD2.Body.String())
	}
	fCor2 := url.Values{"_csrf": {aliceCSRF}, "predecessor_id": {c2Out.Entry.Entry.ID}, "expected_rev": {"2"}, "source_time": {"2026-12-25T19:06:00Z"}, "timezone": {"UTC"}, "provenance": {"analyst"}, "clock_uncertainty_ms": {"100"}, "reason": {"form correct"}}
	reqCor2 := httptest.NewRequest(http.MethodPost, "/investigate/timeline/entries/correct", strings.NewReader(fCor2.Encode()))
	reqCor2.Header.Set("Authorization", "Bearer tok-alice")
	reqCor2.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	recCor2 := httptest.NewRecorder()
	h.ServeHTTP(recCor2, reqCor2)
	if recCor2.Code != http.StatusOK {
		t.Fatalf("form correct expected 200, got %d %s", recCor2.Code, recCor2.Body.String())
	}
	// Policy deny -> 403 & missing entry -> 404!
	pol.deny = true
	if r := postJSON("/investigate/timeline/entries", "tok-alice", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"case_id": "case-1", "kind": "observed", "source_ref": "ev-1", "source_time": "2026-12-25T19:00:00Z", "timezone": "UTC", "provenance": "p", "rationale": "r",
	}); r.Code != http.StatusForbidden {
		t.Fatalf("policy deny expected 403, got %d", r.Code)
	}
	pol.deny = false
	if r := postJSON("/investigate/timeline/entries/dispute", "tok-alice", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"entry_id": "tle-missing", "expected_rev": 1, "reason": "r",
	}); r.Code != http.StatusNotFound {
		t.Fatalf("missing entry dispute expected 404, got %d", r.Code)
	}
	// Additional branch coverage for parseStrictTimelineForm, handleCorrectEntry, handleDisputeEntry,
	// writeTimelineServiceError, ServeHTTP, safeTimelineReturnPath, and DisputeEntryWithRevision(0)!
	if _, err := mutSvc.DisputeEntryWithRevision(context.Background(), alice, c2Out.Entry.Entry.ID, 0, "bad rev"); err == nil {
		t.Fatal("expected expectedRev=0 rejected")
	}
	postFormRaw := func(path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		req.Host = "cmdr.local"
		req.Header.Set("Authorization", "Bearer tok-alice")
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Origin", "https://cmdr.local")
		req.Header.Set("Sec-Fetch-Site", "same-origin")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	if r := postFormRaw("/investigate/timeline/entries", "case_id=a&case_id=b"); r.Code != http.StatusBadRequest {
		t.Fatalf("duplicate form key expected 400, got %d", r.Code)
	}
	if r := postFormRaw("/investigate/timeline/entries", "unknown_field=1"); r.Code != http.StatusBadRequest {
		t.Fatalf("unknown form key expected 400, got %d", r.Code)
	}
	if r := postFormRaw("/investigate/timeline/entries", "_csrf="+url.QueryEscape(aliceCSRF)+"&clock_uncertainty_ms=bad"); r.Code != http.StatusBadRequest {
		t.Fatalf("bad clock_uncertainty_ms create expected 400, got %d", r.Code)
	}
	if r := postFormRaw("/investigate/timeline/entries/correct", "_csrf="+url.QueryEscape(aliceCSRF)+"&expected_rev=bad"); r.Code != http.StatusBadRequest {
		t.Fatalf("bad expected_rev correct expected 400, got %d", r.Code)
	}
	if r := postFormRaw("/investigate/timeline/entries/correct", "_csrf="+url.QueryEscape(aliceCSRF)+"&expected_rev=1&clock_uncertainty_ms=bad"); r.Code != http.StatusBadRequest {
		t.Fatalf("bad clock_uncertainty_ms correct expected 400, got %d", r.Code)
	}
	if r := postFormRaw("/investigate/timeline/entries/dispute", "_csrf="+url.QueryEscape(aliceCSRF)+"&expected_rev=bad"); r.Code != http.StatusBadRequest {
		t.Fatalf("bad expected_rev dispute expected 400, got %d", r.Code)
	}
	if r := postJSON("/investigate/timeline/entries", "tok-alice", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"case_id": "case-1", "kind": "decision", "source_ref": "ev-1", "source_time": "2026-12-25T19:00:00Z", "timezone": "UTC", "provenance": "p", "rationale": "r",
	}); r.Code != http.StatusUnprocessableEntity {
		t.Fatalf("forbidden decision kind expected 422, got %d %s", r.Code, r.Body.String())
	}
	if r := postJSON("/investigate/timeline/entries/correct", "tok-alice", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"predecessor_id": "tle-missing", "expected_rev": 1, "source_time": "2026-12-25T19:00:00Z", "timezone": "UTC", "provenance": "p", "reason": "r",
	}); r.Code != http.StatusNotFound {
		t.Fatalf("missing predecessor correct expected 404, got %d", r.Code)
	}
	// Trailing JSON token rejected 400
	reqTrail := httptest.NewRequest(http.MethodPost, "/investigate/timeline/entries", strings.NewReader(`{"case_id":"case-1"}{"x":1}`))
	reqTrail.Header.Set("Authorization", "Bearer tok-alice")
	reqTrail.Header.Set("Content-Type", "application/json")
	recTrail := httptest.NewRecorder()
	h.ServeHTTP(recTrail, reqTrail)
	if recTrail.Code != http.StatusBadRequest {
		t.Fatalf("trailing JSON expected 400, got %d", recTrail.Code)
	}
	// Unknown route 404 + GET on POST route 405 + unknown return path scrubbed
	rec404 := httptest.NewRecorder()
	h.ServeHTTP(rec404, httptest.NewRequest(http.MethodGet, "/investigate/timeline/unknown", nil))
	if rec404.Code != http.StatusNotFound {
		t.Fatalf("unknown route expected 404, got %d", rec404.Code)
	}
	rec405 := httptest.NewRecorder()
	h.ServeHTTP(rec405, httptest.NewRequest(http.MethodGet, "/investigate/timeline/entries", nil))
	if rec405.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET on POST route expected 405, got %d", rec405.Code)
	}
	th := h.(*timelineMutationsHTTPHandler)
	if th.authorizeReturnPath(context.Background(), alice, "/unlisted/path") != "" || th.authorizeReturnPath(context.Background(), PrincipalIdentity{ActorRef: "zero", TenantRef: "tenant-a", EnvironmentRef: "prod"}, "/investigate/timeline") != "" {
		t.Fatal("unlisted or unauthorized return path must return empty string")
	}

	// 6. L2 Round 1 Regression Tests (P1-7 anti-oracle 404, P2-3 query filtering & limit/offset, P3-1 rotated session CSRF, P3-2 duplicate Origin):
	// P1-7: Caller holding PermTimelineManage but lacking source read permission probing existing entry returns uniform 404 (not 403)!
	manageNoSrc := PrincipalIdentity{
		ActorRef: "mgr-nosrc", TenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"},
		EnvironmentRef: "prod", AuthorizedEnvironments: []string{"prod"},
		Permissions: []string{caseReadPermission, timelineReadPermission, PermTimelineManage},
	}
	sessions.byToken["tok-mgr-nosrc"] = manageNoSrc
	mgrNoSrcCSRF := ComputeTimelineCSRFTokenForRequest(csrfSecret, manageNoSrc, bearerReq("tok-mgr-nosrc"))
	if r := postJSON("/investigate/timeline/entries/dispute", "tok-mgr-nosrc", mgrNoSrcCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"entry_id": entryID, "expected_rev": 1, "reason": "probe existing",
	}); r.Code != http.StatusNotFound {
		t.Fatalf("P1-7: unauthorized source dispute with PermTimelineManage must return uniform 404 (not 403), got %d", r.Code)
	}
	if r := postJSON("/investigate/timeline/entries/correct", "tok-mgr-nosrc", mgrNoSrcCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"predecessor_id": entryID, "expected_rev": 1, "source_time": "2026-12-25T19:01:00Z", "timezone": "UTC", "provenance": "p", "reason": "probe existing",
	}); r.Code != http.StatusNotFound {
		t.Fatalf("P1-7: unauthorized source correct with PermTimelineManage must return uniform 404 (not 403), got %d", r.Code)
	}

	// P2-3: GET /investigate/timeline applies kind, q, from, to, limit, offset filtering & pagination!
	reqFilt := httptest.NewRequest(http.MethodGet, "/investigate/timeline?case_id=case-1&kind=inferred&limit=1&offset=0", nil)
	reqFilt.Header.Set("Authorization", "Bearer tok-alice")
	reqFilt.Header.Set("Accept", "application/json")
	recFilt := httptest.NewRecorder()
	h.ServeHTTP(recFilt, reqFilt)
	if recFilt.Code != http.StatusOK {
		t.Fatalf("P2-3: filtered & paginated GET /investigate/timeline expected 200, got %d %s", recFilt.Code, recFilt.Body.String())
	}
	var filtOut struct {
		Entries []ProjectedEntry  `json:"entries"`
		Page    *timelineHTTPPage `json:"page"`
	}
	if err := json.Unmarshal(recFilt.Body.Bytes(), &filtOut); err != nil || len(filtOut.Entries) != 1 || filtOut.Entries[0].Kind != "inferred" || filtOut.Page == nil || filtOut.Page.Limit != 1 {
		t.Fatalf("P2-3: unexpected filtered/paginated timeline response: %s", recFilt.Body.String())
	}
	// Invalid offset without limit -> 400
	reqBadOff := httptest.NewRequest(http.MethodGet, "/investigate/timeline?case_id=case-1&offset=1", nil)
	reqBadOff.Header.Set("Authorization", "Bearer tok-alice")
	recBadOff := httptest.NewRecorder()
	h.ServeHTTP(recBadOff, reqBadOff)
	if recBadOff.Code != http.StatusBadRequest {
		t.Fatalf("P2-3: offset without limit expected 400, got %d", recBadOff.Code)
	}

	// P3-1: Rotated session token invalidates prior CSRF token!
	sessions.byToken["tok-alice-rotated"] = alice
	if r := postJSON("/investigate/timeline/entries", "tok-alice-rotated", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"case_id": "case-1", "kind": "observed", "source_ref": "ev-1", "source_time": "2026-12-25T19:00:00Z", "timezone": "UTC", "provenance": "p", "rationale": "r",
	}); r.Code != http.StatusForbidden {
		t.Fatalf("P3-1: old CSRF token must fail 403 after session rotation, got %d", r.Code)
	}

	// P3-2: Duplicate Origin header & Origin with path rejected 403!
	reqDupOrig := httptest.NewRequest(http.MethodPost, "/investigate/timeline/entries", strings.NewReader(`{}`))
	reqDupOrig.Host = "cmdr.local"
	reqDupOrig.Header.Set("Authorization", "Bearer tok-alice")
	reqDupOrig.Header.Set("Content-Type", "application/json")
	reqDupOrig.Header.Add("Origin", "https://cmdr.local")
	reqDupOrig.Header.Add("Origin", "https://evil.example")
	reqDupOrig.Header.Set("X-CSRF-Token", aliceCSRF)
	recDupOrig := httptest.NewRecorder()
	h.ServeHTTP(recDupOrig, reqDupOrig)
	if recDupOrig.Code != http.StatusForbidden {
		t.Fatalf("P3-2: duplicate Origin expected 403, got %d", recDupOrig.Code)
	}

	// R2-P2-1: Action-specific Class-2 policy block on canonical "timeline-entry.dispute" returns 403 (NOT 404),
	// and empty case_id on POST /entries returns 400 (validated before Class-2 policy)!
	pol.blockedActs = map[string]bool{"timeline-entry.dispute": true}
	if r := postJSON("/investigate/timeline/entries/dispute", "tok-alice", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"entry_id": entryID, "expected_rev": 1, "reason": "blocked action",
	}); r.Code != http.StatusForbidden {
		t.Fatalf("R2-P2-1: canonical action block timeline-entry.dispute expected 403, got %d", r.Code)
	}
	pol.blockedActs = nil
	if r := postJSON("/investigate/timeline/entries", "tok-alice", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"case_id": "", "kind": "observed", "source_ref": "ev-1", "source_time": "2026-12-25T19:00:00Z", "timezone": "UTC", "provenance": "p", "rationale": "r",
	}); r.Code != http.StatusBadRequest {
		t.Fatalf("R2-P2-1: empty case_id expected 400 before Class-2 check, got %d", r.Code)
	}
}
