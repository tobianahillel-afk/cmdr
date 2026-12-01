package inspectionhost

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	inspection "github.com/tobianahillel-afk/cmdr/product-runtime/event-inspection"
)

func TestDAST_EventInspectionHost(t *testing.T) {
	sessions, searchOwner, eventOwner := standardOwners()
	h := newTestHandler(t, sessions, searchOwner, eventOwner)
	srv := httptest.NewServer(h)
	defer srv.Close()

	client := srv.Client()

	doLoopback := func(method, path, contentType string, body []byte) (*http.Response, string) {
		t.Helper()
		req, err := http.NewRequest(method, srv.URL+path, bytes.NewReader(body))
		if err != nil {
			t.Fatalf("NewRequest %s %s: %v", method, path, err)
		}
		if contentType != "" {
			req.Header.Set("Content-Type", contentType)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("Do %s %s: %v", method, path, err)
		}
		defer resp.Body.Close()
		raw, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("read response body: %v", err)
		}
		return resp, string(raw)
	}

	assertSecurityHeaders := func(resp *http.Response) {
		t.Helper()
		if resp.Header.Get("Cache-Control") != "no-store" {
			t.Fatalf("missing Cache-Control: no-store, got %q", resp.Header.Get("Cache-Control"))
		}
		if resp.Header.Get("X-Content-Type-Options") != "nosniff" {
			t.Fatalf("missing X-Content-Type-Options: nosniff, got %q", resp.Header.Get("X-Content-Type-Options"))
		}
		if resp.Header.Get("Referrer-Policy") != "no-referrer" {
			t.Fatalf("missing Referrer-Policy: no-referrer, got %q", resp.Header.Get("Referrer-Policy"))
		}
		if resp.Header.Get("Access-Control-Allow-Origin") != "" {
			t.Fatalf("unexpected CORS header: %q", resp.Header.Get("Access-Control-Allow-Origin"))
		}
	}

	// 1. Valid request succeeds and strips raw secrets.
	validBody, _ := json.Marshal(standardRequest())
	resp, body := doLoopback(http.MethodPost, route, "application/json", validBody)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for authorized request, got %d: %s", resp.StatusCode, body)
	}
	assertSecurityHeaders(resp)
	if strings.Contains(body, "RAW-PRIVATE-STRING") {
		t.Fatal("authorized projection leaked raw denied payload")
	}

	// 2. Method enforcement -> 405 + Allow: POST.
	for _, method := range []string{http.MethodGet, http.MethodPut} {
		r, b := doLoopback(method, route, "application/json", nil)
		if r.StatusCode != http.StatusMethodNotAllowed || r.Header.Get("Allow") != http.MethodPost {
			t.Fatalf("%s %s expected 405 Allow: POST, got %d Allow=%q (%s)", method, route, r.StatusCode, r.Header.Get("Allow"), b)
		}
		assertSecurityHeaders(r)
	}

	// 3. Content-Type enforcement -> 415.
	r, _ := doLoopback(http.MethodPost, route, "text/plain", validBody)
	if r.StatusCode != http.StatusUnsupportedMediaType {
		t.Fatalf("expected 415 for text/plain, got %d", r.StatusCode)
	}

	// 4. Malformed / smuggling / oversized inputs -> 400.
	badInputs := []struct {
		name string
		path string
		body []byte
	}{
		{"query-smuggling", route + "?tenantRef=tenant-a", validBody},
		{"oversize-body", route, append([]byte(`{"tenantRef":"`), append(bytes.Repeat([]byte("a"), maxRequestBytes), []byte(`"}`)...)...)},
		{"unknown-json-field", route, []byte(`{"tenantRef":"tenant-a","environmentRef":"prod","eventRef":"event-1","jobId":"job-1","runId":"run-1","correlationId":"corr-1","sourceHint":"edr","isAdmin":true}`)},
		{"trailing-json", route, append(append([]byte(nil), validBody...), []byte(`{}`)...)},
		{"wildcard-tenant", route, []byte(`{"tenantRef":"*","environmentRef":"prod","eventRef":"event-1","jobId":"job-1","runId":"run-1","correlationId":"corr-1","sourceHint":"edr"}`)},
		{"proto-pivot-field", pivotRoute, []byte(`{"tenantRef":"tenant-a","environmentRef":"prod","eventRef":"event-1","jobId":"job-1","runId":"run-1","correlationId":"corr-1","sourceHint":"edr","field":"__proto__","value":"192.0.2.4","valuePresent":true}`)},
		{"constructor-pivot-field", pivotRoute, []byte(`{"tenantRef":"tenant-a","environmentRef":"prod","eventRef":"event-1","jobId":"job-1","runId":"run-1","correlationId":"corr-1","sourceHint":"edr","field":"constructor","value":"192.0.2.4","valuePresent":true}`)},
	}
	for _, tc := range badInputs {
		resp, body := doLoopback(http.MethodPost, tc.path, "application/json", tc.body)
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("%s: expected 400, got %d (%s)", tc.name, resp.StatusCode, body)
		}
		if strings.TrimSpace(body) != `{"error":"request-unavailable"}` {
			t.Fatalf("%s: unexpected error body %q", tc.name, body)
		}
	}

	// 5. Uniform anti-oracle 404 across unauthenticated, cross-tenant, search-denied, and telemetry-denied.
	oracleCases := []struct {
		name  string
		setup func() http.Handler
		req   Request
	}{
		{
			name: "unauthenticated",
			setup: func() http.Handler {
				s, sr, ev := standardOwners()
				s.scope.Principal = ""
				return newTestHandler(t, s, sr, ev)
			},
			req: standardRequest(),
		},
		{
			name: "cross-tenant",
			setup: func() http.Handler {
				s, sr, ev := standardOwners()
				return newTestHandler(t, s, sr, ev)
			},
			req: func() Request { q := standardRequest(); q.TenantRef = "tenant-b"; return q }(),
		},
		{
			name: "search-denied",
			setup: func() http.Handler {
				s, sr, ev := standardOwners()
				sr.allowed = false
				return newTestHandler(t, s, sr, ev)
			},
			req: standardRequest(),
		},
		{
			name: "telemetry-denied",
			setup: func() http.Handler {
				s, sr, ev := standardOwners()
				ev.owned.Allowed = false
				ev.owned.RawDecision = inspection.AccessDeny
				ev.owned.RenderDecision = inspection.AccessDeny
				return newTestHandler(t, s, sr, ev)
			},
			req: standardRequest(),
		},
	}
	for _, tc := range oracleCases {
		oracleSrv := httptest.NewServer(tc.setup())
		payload, _ := json.Marshal(tc.req)
		req, _ := http.NewRequest(http.MethodPost, oracleSrv.URL+route, bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		res, err := oracleSrv.Client().Do(req)
		if err != nil {
			oracleSrv.Close()
			t.Fatalf("%s: Do failed: %v", tc.name, err)
		}
		raw, _ := io.ReadAll(res.Body)
		res.Body.Close()
		oracleSrv.Close()
		if res.StatusCode != http.StatusNotFound || strings.TrimSpace(string(raw)) != `{"error":"request-unavailable"}` {
			t.Fatalf("%s: expected anti-oracle 404, got %d %q", tc.name, res.StatusCode, string(raw))
		}
	}
}
