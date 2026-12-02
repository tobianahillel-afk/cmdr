package investigationtimeline

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestDAST_InvestigationTimeline(t *testing.T) {
	handlers, err := NewMemoryCaseTimelineHTTPHandlers(func(r *http.Request) (string, error) {
		switch r.Header.Get("Authorization") {
		case "Bearer analyst-a":
			return "analyst-a", nil
		case "Bearer analyst-b":
			return "analyst-b", nil
		default:
			return "", http.ErrNoCookie
		}
	}, MemoryTimelineData{
		Principals: []MemoryTimelinePrincipal{
			{ID: "analyst-a", Tenant: "tenant-a", Environment: "prod"},
			{ID: "analyst-b", Tenant: "tenant-b", Environment: "prod"},
		},
		Cases: []MemoryTimelineCase{
			{ID: "case-a", Tenant: "tenant-a", Environment: "prod", Readers: []string{"analyst-a"}, EntryIDs: []string{"entry-a"}},
			{ID: "case-b", Tenant: "tenant-b", Environment: "prod", Readers: []string{"analyst-b"}, EntryIDs: []string{"entry-b"}},
		},
		Entries: []MemoryTimelineEntry{
			{
				CaseID:  "case-a",
				Readers: []string{"analyst-a"},
				Value: Entry{
					ID: "entry-a", Tenant: "tenant-a", Kind: "observed",
					SourceTime: "2026-10-01T10:00:00Z", Timezone: "+00:00",
					SourceRef: "src-a", Provenance: "<script>alert(1)</script>", Version: 1, SourcePermission: "allow",
				},
			},
			{
				CaseID:  "case-b",
				Readers: []string{"analyst-b"},
				Value: Entry{
					ID: "entry-b", Tenant: "tenant-b", Kind: "observed",
					SourceTime: "2026-10-01T10:00:00Z", Timezone: "+00:00",
					SourceRef: "src-b", Provenance: "tenant-b-secret", Version: 1, SourcePermission: "allow",
				},
			},
		},
		Sources: []MemoryTimelineSource{
			{
				Identity: SourceOwnerIdentity{
					Reference: "src-a", ObjectID: "obj-a", Kind: "telemetry-event",
					Tenant: "tenant-a", Environment: "prod", CaseID: "case-a",
				},
				Readers: []string{"analyst-a"},
				Preview: "CONFIDENTIAL-SOURCE-A",
			},
			{
				Identity: SourceOwnerIdentity{
					Reference: "src-b", ObjectID: "obj-b", Kind: "telemetry-event",
					Tenant: "tenant-b", Environment: "prod", CaseID: "case-b",
				},
				Readers: []string{"analyst-b"},
				Preview: "CONFIDENTIAL-SOURCE-B",
			},
		},
	})
	if err != nil {
		t.Fatalf("NewMemoryCaseTimelineHTTPHandlers: %v", err)
	}

	mux := http.NewServeMux()
	mux.Handle("/case-timeline", handlers.Timeline)
	mux.Handle("/case-source-navigation", handlers.Navigate)
	mux.Handle("/demo-source-open", handlers.OpenSource)
	mux.Handle("/demo-cases", handlers.Cases)

	srv := httptest.NewServer(mux)
	defer srv.Close()

	doReq := func(method, path, auth, accept string) (*http.Response, string) {
		t.Helper()
		req, err := http.NewRequest(method, srv.URL+path, nil)
		if err != nil {
			t.Fatalf("NewRequest %s %s: %v", method, path, err)
		}
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		if accept != "" {
			req.Header.Set("Accept", accept)
		}
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatalf("Do %s %s: %v", method, path, err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		return resp, string(raw)
	}

	// 1. Missing/invalid bearer -> 401.
	for _, auth := range []string{"", "Bearer invalid"} {
		resp, _ := doReq(http.MethodGet, "/case-timeline?case_id=case-a", auth, "application/json")
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("auth=%q expected 401, got %d", auth, resp.StatusCode)
		}
	}

	// 2. Uniform anti-oracle 404 for foreign tenant vs nonexistent case.
	foreignResp, foreignBody := doReq(http.MethodGet, "/case-timeline?case_id=case-b", "Bearer analyst-a", "application/json")
	absentResp, absentBody := doReq(http.MethodGet, "/case-timeline?case_id=no-such-case", "Bearer analyst-a", "application/json")
	if foreignResp.StatusCode != http.StatusNotFound || absentResp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 for foreign (%d) and absent (%d)", foreignResp.StatusCode, absentResp.StatusCode)
	}
	if strings.TrimSpace(foreignBody) != `{"error":"request-unavailable"}` || foreignBody != absentBody {
		t.Fatalf("oracle mismatch: foreign=%q absent=%q", foreignBody, absentBody)
	}

	// 3. Bad parameters -> 400.
	for _, bad := range []string{
		"/case-timeline?case_id=case-a&tenant=tenant-b",
		"/case-timeline?case_id=case-a&permission=allow",
		"/case-timeline?case_id=case-a&case_id=case-b",
		"/case-timeline?case_id=case%00a",
		"/case-timeline?case_id=case%0d%0aa",
	} {
		resp, _ := doReq(http.MethodGet, bad, "Bearer analyst-a", "application/json")
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("bad query %q expected 400, got %d", bad, resp.StatusCode)
		}
	}

	// 4. POST -> 405 on all read-only endpoints.
	for _, routePath := range []string{"/case-timeline?case_id=case-a", "/case-source-navigation?case_id=case-a&entry_id=entry-a", "/demo-source-open?case_id=case-a&entry_id=entry-a", "/demo-cases"} {
		resp, _ := doReq(http.MethodPost, routePath, "Bearer analyst-a", "application/json")
		if resp.StatusCode != http.StatusMethodNotAllowed {
			t.Fatalf("POST %s expected 405, got %d", routePath, resp.StatusCode)
		}
	}

	// 5. HTML XSS escaping and security headers.
	htmlResp, htmlBody := doReq(http.MethodGet, "/case-timeline?case_id=case-a", "Bearer analyst-a", "text/html")
	if htmlResp.StatusCode != http.StatusOK {
		t.Fatalf("HTML timeline expected 200, got %d: %s", htmlResp.StatusCode, htmlBody)
	}
	if strings.Contains(htmlBody, "<script>alert(1)</script>") || !strings.Contains(htmlBody, "&lt;script&gt;alert(1)&lt;/script&gt;") {
		t.Fatalf("HTML output failed XSS escaping: %s", htmlBody)
	}
	if htmlResp.Header.Get("Content-Security-Policy") == "" ||
		htmlResp.Header.Get("X-Content-Type-Options") != "nosniff" ||
		htmlResp.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("missing HTML security headers: %+v", htmlResp.Header)
	}
}
