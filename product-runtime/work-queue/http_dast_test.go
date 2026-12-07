package workqueue

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestDAST_CommandWorkQueue(t *testing.T) {
	owner := fixture()
	owner.items = append(owner.items, Item{
		Kind:        Incident,
		ID:          "inc-xss",
		Tenant:      "t1",
		Environment: "e1",
		Owner:       "<script>alert(1)</script>",
		Status:      "active",
		UpdatedAt:   "2026-10-19T11:00:00Z",
		SLAAtRisk:   enabled(false),
	})
	owner.allowed["Incident:inc-xss"] = true

	sessions := trustedHost()
	mux := http.NewServeMux()
	mux.Handle("/command/work-queue", NewHTTPHandler(sessions, owner))
	mux.Handle("/command/incident-detail", NewIncidentDetailHTTPHandler(sessions, owner))

	srv := httptest.NewServer(mux)
	defer srv.Close()

	doReq := func(method, path, accept string) (*http.Response, string) {
		t.Helper()
		req, err := http.NewRequest(method, srv.URL+path, nil)
		if err != nil {
			t.Fatalf("NewRequest %s %s: %v", method, path, err)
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

	// 1. POST -> 405.
	for _, routePath := range []string{"/command/work-queue", "/command/incident-detail?incident=inc-a"} {
		resp, _ := doReq(http.MethodPost, routePath, "text/html")
		if resp.StatusCode != http.StatusMethodNotAllowed {
			t.Fatalf("POST %s expected 405, got %d", routePath, resp.StatusCode)
		}
	}

	// 2. Spoofing / tampered cursor / malformed selection -> 400.
	for _, bad := range []string{
		"/command/work-queue?tenant=t2",
		"/command/work-queue?principal=admin",
		"/command/work-queue?environment=e2",
		"/command/work-queue?cursor=tampered-cursor",
		"/command/work-queue?selected=BadKind:inc-a",
	} {
		resp, _ := doReq(http.MethodGet, bad, "application/json")
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("bad query %q expected 400, got %d", bad, resp.StatusCode)
		}
	}

	// 3. /command/incident-detail without Accept: text/html -> 406.
	notAcc, _ := doReq(http.MethodGet, "/command/incident-detail?incident=inc-a", "application/json")
	if notAcc.StatusCode != http.StatusNotAcceptable {
		t.Fatalf("incident-detail without text/html expected 406, got %d", notAcc.StatusCode)
	}

	// 4. Uniform 404 on nonexistent vs denied selected/incident.
	for _, target := range []string{
		"/command/work-queue?selected=Incident:inc-hidden",
		"/command/work-queue?selected=Incident:does-not-exist",
		"/command/work-queue?selected=Incident:foreign",
		"/command/incident-detail?incident=inc-hidden",
		"/command/incident-detail?incident=does-not-exist",
	} {
		resp, body := doReq(http.MethodGet, target, "text/html")
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("target %q expected 404, got %d (%s)", target, resp.StatusCode, body)
		}
	}

	// 5. XSS escaping and security headers on HTML responses.
	for _, htmlRoute := range []string{
		"/command/work-queue?view=all",
		"/command/incident-detail?incident=inc-xss",
	} {
		resp, body := doReq(http.MethodGet, htmlRoute, "text/html")
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("HTML route %s expected 200, got %d (%s)", htmlRoute, resp.StatusCode, body)
		}
		if strings.Contains(body, "<script>alert(1)</script>") || !strings.Contains(body, "&lt;script&gt;alert(1)&lt;/script&gt;") {
			t.Fatalf("HTML route %s failed XSS escaping: %s", htmlRoute, body)
		}
		if resp.Header.Get("Content-Security-Policy") == "" ||
			resp.Header.Get("X-Frame-Options") != "DENY" ||
			resp.Header.Get("X-Content-Type-Options") != "nosniff" ||
			resp.Header.Get("Cache-Control") != "no-store" {
			t.Fatalf("HTML route %s missing security headers: %+v", htmlRoute, resp.Header)
		}
	}
}
