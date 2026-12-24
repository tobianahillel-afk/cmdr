package investigationtimeline

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestLot7WorkQueueReturnFiltersPropagationAndValidation(t *testing.T) {
	// Valid propagation through Incident Detail return AND Work Queue return!
	q := url.Values{
		"case_id":         {"case-one"},
		"origin_incident": {"inc-42"},
		"origin_view":     {"detail"},
		"return_view":     {"all"},
		"return_status":   {"active"},
		"return_owner":    {"alice"},
		"return_group":    {"status"},
		"return_sort":     {"oldest"},
	}
	origin, detail, ok := extractIncidentReturn(q)
	if !ok || origin != "inc-42" || !detail {
		t.Fatalf("extractIncidentReturn failed: origin=%q detail=%v ok=%v", origin, detail, ok)
	}
	rf, rfOK := extractWorkQueueReturnFilters(q, true)
	if !rfOK || rf.empty() || rf.View != "all" || rf.Status != "active" || rf.Owner != "alice" || rf.Group != "status" || rf.Sort != "oldest" {
		t.Fatalf("extractWorkQueueReturnFilters failed: %+v ok=%v", rf, rfOK)
	}
	detURL := commandIncidentReturnURLWithFilters("inc-42", true, rf)
	for _, want := range []string{"/command/incident-detail?", "incident=inc-42", "return_view=all", "return_status=active", "return_owner=alice", "return_group=status", "return_sort=oldest"} {
		if !strings.Contains(detURL, want) {
			t.Fatalf("detail return URL missing %q: %s", want, detURL)
		}
	}
	wqURL := commandIncidentReturnURLWithFilters("inc-42", false, rf)
	for _, want := range []string{"/command/work-queue?", "restore=1", "selected=Incident%3Ainc-42", "view=all", "status=active", "owner=alice", "group=status", "sort=oldest", "#selected-context"} {
		if !strings.Contains(wqURL, want) {
			t.Fatalf("work-queue return URL missing %q: %s", want, wqURL)
		}
	}

	// Reject malformed / orphan return filters fail-closed!
	badCases := []url.Values{
		{"return_view": {"all"}},                     // missing origin_incident
		{"return_view": {"tasks"}},                   // cross-type incompatible with Incident
		{"return_view": {"all", "incidents"}},        // duplicate
		{"return_status": {""}},                      // empty
		{"return_status": {strings.Repeat("a", 65)}}, // too long
		{"return_owner": {strings.Repeat("b", 129)}}, // too long
		{"return_group": {"evil"}},                   // unsupported group
		{"return_sort": {"random"}},                  // unsupported sort
		{"return_status": {"bad\x00ctrl"}},           // control char
		{"return_owner": {"bad\nctrl"}},              // control char
	}
	for i, bad := range badCases {
		hasOrigin := i != 0
		if _, valid := extractWorkQueueReturnFilters(bad, hasOrigin); valid {
			t.Fatalf("case %d: expected invalid return filters for %v", i, bad)
		}
	}

	// Round-trip over real Case Timeline HTTP handler preserving return_* filters and rendering §73 banners!
	h, _ := httpWorkspaceFixture(t)
	okResp := httpWorkspaceGet(h, "/case-timeline?case_id=case-one&origin_incident=inc-42&origin_view=detail&return_view=all&return_status=active&return_owner=alice&return_group=status&return_sort=oldest&limit=10", "Bearer analyst-a", map[string]string{"Accept": "text/html"})
	if okResp.Code != http.StatusOK || !strings.Contains(okResp.Body.String(), `name="return_status" value="active"`) ||
		!strings.Contains(okResp.Body.String(), "return_group=status") {
		t.Fatalf("Case Timeline HTML dropped return filters: %d %s", okResp.Code, okResp.Body.String())
	}
	// Empty filter result renders live §73 empty banner!
	emptyResp := httpWorkspaceGet(h, "/case-timeline?case_id=case-one&q=no-matching-entry-xyz&limit=10", "Bearer analyst-a", map[string]string{"Accept": "text/html"})
	if emptyResp.Code != http.StatusOK || !strings.Contains(emptyResp.Body.String(), `data-ui-state="empty"`) {
		t.Fatalf("expected live §73 empty banner on zero-entry timeline HTML: %d %s", emptyResp.Code, emptyResp.Body.String())
	}
	// Invalid return_* on HTTP fails with 400 before session lookup!
	if badResp := httpWorkspaceGet(h, "/case-timeline?case_id=case-one&origin_incident=inc-42&return_group=evil", "Bearer analyst-a", map[string]string{"Accept": "text/html"}); badResp.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on invalid return_group, got %d", badResp.Code)
	}
	// JSON request with return_* fails closed with 400!
	if jsonBad := httpWorkspaceGet(h, "/case-timeline?case_id=case-one&origin_incident=inc-42&return_status=active", "Bearer analyst-a", map[string]string{"Accept": "application/json"}); jsonBad.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for JSON with return_*, got %d", jsonBad.Code)
	}
	// validatedSourceReturnURL preserves valid return_* filters and rejects bad ones!
	rawRet := "/case-timeline?case_id=case-one&origin_incident=inc-42&origin_view=detail&return_status=active&limit=10&offset=0"
	if got, ok := validatedSourceReturnURL(rawRet, "case-one"); !ok || !strings.Contains(got, "return_status=active") {
		t.Fatalf("validatedSourceReturnURL dropped valid return_status: got=%q ok=%v", got, ok)
	}
	if _, ok := validatedSourceReturnURL("/case-timeline?case_id=case-one&origin_incident=inc-42&return_group=evil&limit=10&offset=0", "case-one"); ok {
		t.Fatal("validatedSourceReturnURL accepted invalid return_group")
	}
}

type lot7StubCaseAuth struct{ allowed map[string]bool }

func (s *lot7StubCaseAuth) ListCasesForScope(_ context.Context, _, _ string) ([]string, error) {
	out := make([]string, 0, len(s.allowed))
	for k, ok := range s.allowed {
		if ok {
			out = append(out, k)
		}
	}
	return out, nil
}
func (s *lot7StubCaseAuth) AuthorizeCaseRead(_ context.Context, _ PrincipalIdentity, caseID string) (string, error) {
	if s.allowed[caseID] {
		return "allow", nil
	}
	return "deny", nil
}

type lot7StubSourceAuth struct{ allowed map[string]bool }

func (s *lot7StubSourceAuth) ResolveSourceIdentity(_ context.Context, tenantRef, envRef, caseID, sourceRef string) (SourceOwnerIdentity, error) {
	if !s.allowed[sourceRef] {
		return SourceOwnerIdentity{}, ErrTimelineNotFound
	}
	return SourceOwnerIdentity{Reference: sourceRef, Kind: "artifact", ObjectID: sourceRef, Tenant: tenantRef, Environment: envRef, CaseID: caseID}, nil
}
func (s *lot7StubSourceAuth) AuthorizeSourceRead(_ context.Context, _ PrincipalIdentity, ident SourceOwnerIdentity, _ string) (string, error) {
	if s.allowed[ident.ObjectID] || s.allowed[ident.Reference] {
		return "allow", nil
	}
	return "deny", nil
}

type lot7StubClass2Policy struct{ allow bool }

func (p lot7StubClass2Policy) CheckClass2Authority(_ context.Context, _ TimelineClass2Request) (bool, string, error) {
	return p.allow, "ok", nil
}

func TestLot7CanonicalSourcePreviewHTTPHandlerAndCustomEntryIDs(t *testing.T) {
	ctx := context.Background()
	store, err := NewFileTimelineEntryStore(t.TempDir() + "/timeline.json")
	if err != nil {
		t.Fatalf("NewFileTimelineEntryStore: %v", err)
	}
	cases := &lot7StubCaseAuth{allowed: map[string]bool{"case-1": true}}
	sources := &lot7StubSourceAuth{allowed: map[string]bool{"src-1": true, "src-2": true}}
	svc, err := NewTimelineMutationService(store, lot7StubClass2Policy{allow: true}, cases, sources)
	if err != nil {
		t.Fatalf("NewTimelineMutationService: %v", err)
	}
	principal := PrincipalIdentity{
		ActorRef: "alice", TenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"},
		EnvironmentRef: "prod", AuthorizedEnvironments: []string{"prod"},
		Permissions:   []string{PermTimelineManage, "perm.investigate.case.read", "perm.shared-capabilities.timeline-entry.read", "perm.investigate.artifact.read"},
		CorrelationID: "corr-tl-1",
	}
	// Custom EntryID creation + duplicate conflict + invalid ID rejection!
	if _, err := svc.CreateEntry(ctx, principal, CreateTimelineEntryRequest{
		EntryID: "bad id", CaseID: "case-1", Kind: "observed",
		SourceTime: "2026-10-21T02:00:00Z", Timezone: "+00:00",
		SourceRef: "src-1", Provenance: "edr", Rationale: "invalid id",
	}); err != ErrTimelineInvalidInput {
		t.Fatalf("expected ErrTimelineInvalidInput on bad EntryID, got %v", err)
	}
	e1, err := svc.CreateEntry(ctx, principal, CreateTimelineEntryRequest{
		EntryID: "ev-custom-1", CaseID: "case-1", Kind: "observed",
		SourceTime: "2026-10-21T02:00:00Z", Timezone: "+00:00",
		SourceRef: "src-1", Provenance: "edr", Rationale: "first entry",
	})
	if err != nil || e1.Entry.ID != "ev-custom-1" {
		t.Fatalf("CreateEntry custom ID failed: %+v err=%v", e1, err)
	}
	if _, err := svc.CreateEntry(ctx, principal, CreateTimelineEntryRequest{
		EntryID: "ev-custom-1", CaseID: "case-1", Kind: "observed",
		SourceTime: "2026-10-21T02:01:00Z", Timezone: "+00:00",
		SourceRef: "src-1", Provenance: "edr", Rationale: "duplicate",
	}); err != ErrTimelineConflict {
		t.Fatalf("expected ErrTimelineConflict on duplicate EntryID, got %v", err)
	}
	// Custom EntryID + replacement SourceRef on CorrectEntry (plus invalid/duplicate rejections)!
	if _, err := svc.CorrectEntry(ctx, principal, CorrectTimelineEntryRequest{
		EntryID: "bad id", PredecessorID: "ev-custom-1", Kind: "observed",
		SourceTime: "2026-10-21T02:02:00Z", Timezone: "+00:00",
		Provenance: "edr", Reason: "bad id",
	}); err != ErrTimelineInvalidInput {
		t.Fatalf("expected ErrTimelineInvalidInput on bad correct EntryID, got %v", err)
	}
	if _, err := svc.CorrectEntry(ctx, principal, CorrectTimelineEntryRequest{
		EntryID: "ev-custom-1", PredecessorID: "ev-custom-1", Kind: "observed",
		SourceTime: "2026-10-21T02:02:00Z", Timezone: "+00:00",
		Provenance: "edr", Reason: "dup id",
	}); err != ErrTimelineConflict {
		t.Fatalf("expected ErrTimelineConflict on duplicate correct EntryID, got %v", err)
	}
	if _, err := svc.CorrectEntry(ctx, principal, CorrectTimelineEntryRequest{
		EntryID: "ev-custom-2", PredecessorID: "ev-custom-1", Kind: "observed",
		SourceTime: "2026-10-21T02:02:00Z", Timezone: "+00:00",
		SourceRef: "bad ref", Provenance: "edr", Reason: "bad src",
	}); err != ErrTimelineInvalidInput {
		t.Fatalf("expected ErrTimelineInvalidInput on bad replacement SourceRef, got %v", err)
	}
	e2, err := svc.CorrectEntry(ctx, principal, CorrectTimelineEntryRequest{
		EntryID: "ev-custom-2", PredecessorID: "ev-custom-1", Kind: "observed",
		SourceTime: "2026-10-21T02:02:00Z", Timezone: "+00:00",
		SourceRef: "src-2", Provenance: "edr", Reason: "updated source",
	})
	if err != nil || e2.Entry.ID != "ev-custom-2" || e2.Entry.SourceRef != "src-2" {
		t.Fatalf("CorrectEntry with custom ID & SourceRef failed: %+v err=%v", e2, err)
	}

	// Test NewCanonicalSourcePreviewHTTPHandler across nil provider, methods, bad queries, auth, 404, JSON, and HTML!
	nilH := NewCanonicalSourcePreviewHTTPHandler(nil, nil)
	rec := httptest.NewRecorder()
	nilH.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/demo-source-open?case_id=case-1&entry_id=ev-custom-1", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("nil provider must return 503, got %d", rec.Code)
	}

	authFn := func(r *http.Request) (PrincipalIdentity, error) {
		if r.Header.Get("Authorization") != "Bearer ok" {
			return PrincipalIdentity{}, ErrTimelineUnauthorized
		}
		return principal, nil
	}
	prov, err := NewCanonicalTimelineProvider(authFn, store, cases, sources)
	if err != nil {
		t.Fatalf("NewCanonicalTimelineProvider: %v", err)
	}
	prevH := NewCanonicalSourcePreviewHTTPHandler(prov, map[string]string{
		"src-1": "Authorized preview of src-1",
	})
	doReq := func(method, target, auth, accept string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, target, nil)
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		if accept != "" {
			req.Header.Set("Accept", accept)
		}
		rr := httptest.NewRecorder()
		prevH.ServeHTTP(rr, req)
		return rr
	}
	if r := doReq(http.MethodPost, "/demo-source-open?case_id=case-1&entry_id=ev-custom-1", "Bearer ok", "application/json"); r.Code != http.StatusMethodNotAllowed {
		t.Fatalf("expected 405, got %d", r.Code)
	}
	for _, bad := range []string{
		"/demo-source-open?case_id=case-1",
		"/demo-source-open?case_id=case-1&entry_id=ev-custom-1&extra=1",
		"/demo-source-open?case_id=&entry_id=ev-custom-1",
		"/demo-source-open?case_id=case-1&entry_id=ev-custom-1&return_to=https://evil.example",
	} {
		if r := doReq(http.MethodGet, bad, "Bearer ok", "text/html"); r.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 for %q, got %d", bad, r.Code)
		}
	}
	if r := doReq(http.MethodGet, "/demo-source-open?case_id=case-1&entry_id=ev-custom-1", "", "application/json"); r.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without auth, got %d", r.Code)
	}
	// Missing preview text for src-2 returns 404 fail-closed!
	if r := doReq(http.MethodGet, "/demo-source-open?case_id=case-1&entry_id=ev-custom-2", "Bearer ok", "application/json"); r.Code != http.StatusNotFound {
		t.Fatalf("expected 404 when preview absent, got %d", r.Code)
	}
	// Valid JSON + HTML preview with valid return_to!
	retParam := url.QueryEscape("/case-timeline?case_id=case-1&limit=10&offset=0")
	rJSON := doReq(http.MethodGet, "/demo-source-open?case_id=case-1&entry_id=ev-custom-1&return_to="+retParam, "Bearer ok", "application/json")
	if rJSON.Code != http.StatusOK {
		t.Fatalf("expected 200 JSON preview, got %d %s", rJSON.Code, rJSON.Body.String())
	}
	var decoded map[string]any
	if err := json.Unmarshal(rJSON.Body.Bytes(), &decoded); err != nil || decoded["object_id"] != "src-1" || decoded["synthetic"] != true {
		t.Fatalf("unexpected JSON preview payload: %s err=%v", rJSON.Body.String(), err)
	}
	rHTML := doReq(http.MethodGet, "/demo-source-open?case_id=case-1&entry_id=ev-custom-1&return_to="+retParam, "Bearer ok", "text/html")
	if rHTML.Code != http.StatusOK || !strings.Contains(rHTML.Body.String(), "Authorized preview of src-1") {
		t.Fatalf("expected 200 HTML preview, got %d %s", rHTML.Code, rHTML.Body.String())
	}
}
