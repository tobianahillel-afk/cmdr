package commandinvestigatehost

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	queue "github.com/tobianahillel-afk/cmdr/product-runtime/work-queue"
)

func TestDAST_CommandInvestigateHost(t *testing.T) {
	owner := &testIncidentOwner{}
	command := queue.NewHTTPHandler(testCommandSession{}, owner)
	detail := queue.NewIncidentDetailHTTPHandler(testCommandSession{}, owner)
	baseHost, _ := combinedTestHost(t)
	_ = baseHost

	// Build full handler with work-queue, incident-detail, and case-timeline.
	timelineHandler := func() http.Handler {
		h, _ := combinedTestHost(t)
		return h
	}()
	h, err := NewHandler(command, timelineHandler, detail)
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}
	srv := httptest.NewServer(h)
	defer srv.Close()

	client := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	doGET := func(path, auth, accept string) (*http.Response, string) {
		t.Helper()
		req, err := http.NewRequest(http.MethodGet, srv.URL+path, nil)
		if err != nil {
			t.Fatalf("NewRequest %s: %v", path, err)
		}
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		if accept != "" {
			req.Header.Set("Accept", accept)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("Do %s: %v", path, err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		return resp, string(raw)
	}

	assertSafeHeaders := func(resp *http.Response) {
		t.Helper()
		if resp.Header.Get("Cache-Control") != "no-store" ||
			resp.Header.Get("X-Content-Type-Options") != "nosniff" ||
			resp.Header.Get("Referrer-Policy") != "no-referrer" {
			t.Fatalf("missing required security headers: %+v", resp.Header)
		}
	}

	// 1. Unknown and traversal paths fail closed with 404.
	for _, path := range []string{"/admin", "/..%2fcase-timeline", "/command/unknown"} {
		resp, _ := doGET(path, "Bearer analyst", "application/json")
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("path %s expected 404, got %d", path, resp.StatusCode)
		}
		assertSafeHeaders(resp)
	}

	// 2. Anonymous requests fail closed with 401.
	for _, tc := range []struct {
		path   string
		accept string
	}{
		{"/command/work-queue", "application/json"},
		{"/command/incident-detail?incident=incident-a", "text/html"},
		{"/case-timeline?case_id=case-a", "application/json"},
	} {
		resp, _ := doGET(tc.path, "", tc.accept)
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("anonymous %s expected 401, got %d", tc.path, resp.StatusCode)
		}
		assertSafeHeaders(resp)
	}

	// 3. Cross-boundary privilege isolation: commander can read Command routes (200),
	//    but gets 404 with zero redirect or Case secret leak on /case-timeline.
	wqResp, wqBody := doGET("/command/work-queue", "Bearer commander", "application/json")
	if wqResp.StatusCode != http.StatusOK || !strings.Contains(wqBody, "incident-a") {
		t.Fatalf("commander work-queue failed: %d %s", wqResp.StatusCode, wqBody)
	}
	detResp, detBody := doGET("/command/incident-detail?incident=incident-a", "Bearer commander", "text/html")
	if detResp.StatusCode != http.StatusOK || !strings.Contains(detBody, "incident-a") {
		t.Fatalf("commander incident-detail failed: %d %s", detResp.StatusCode, detBody)
	}
	tlResp, tlBody := doGET("/case-timeline?case_id=case-a", "Bearer commander", "application/json")
	if tlResp.StatusCode != http.StatusNotFound {
		t.Fatalf("commander unexpectedly accessed case-timeline: %d %s", tlResp.StatusCode, tlBody)
	}
	assertSafeHeaders(tlResp)
	if tlResp.Header.Get("Location") != "" || strings.Contains(tlBody, "event-a") || strings.Contains(tlBody, "source-a") {
		t.Fatalf("case-timeline leaked redirect or protected Case content: %q", tlBody)
	}
}
