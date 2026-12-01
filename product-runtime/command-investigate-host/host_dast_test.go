package commandinvestigatehost

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	timeline "github.com/tobianahillel-afk/cmdr/product-runtime/investigation-timeline"
	queue "github.com/tobianahillel-afk/cmdr/product-runtime/work-queue"
)

type dastCommandSession struct{}

func (dastCommandSession) ResolveSession(_ context.Context, r *http.Request) (queue.SessionScope, error) {
	switch r.Header.Get("Authorization") {
	case "Bearer analyst":
		return queue.SessionScope{Principal: "analyst-a", Tenant: "t1", Environment: "prod"}, nil
	case "Bearer commander":
		return queue.SessionScope{Principal: "command-only", Tenant: "t1", Environment: "prod"}, nil
	case "Bearer tenant2":
		return queue.SessionScope{Principal: "analyst-t2", Tenant: "t2", Environment: "prod"}, nil
	default:
		return queue.SessionScope{}, errors.New("unauthenticated")
	}
}

type dastIncidentOwner struct{}

func (*dastIncidentOwner) List(_ context.Context, tenant, environment string) ([]queue.Item, error) {
	if environment != "prod" {
		return nil, errors.New("out of scope")
	}
	switch tenant {
	case "t1":
		return []queue.Item{{Kind: queue.Incident, ID: "incident-a",
			Tenant: "t1", Environment: "prod", Owner: "incident-commander",
			Status: "active", UpdatedAt: "2026-10-21T02:00:00Z"}}, nil
	case "t2":
		return []queue.Item{{Kind: queue.Incident, ID: "incident-b",
			Tenant: "t2", Environment: "prod", Owner: "incident-commander-t2",
			Status: "active", UpdatedAt: "2026-10-21T02:00:00Z"}}, nil
	default:
		return nil, errors.New("out of scope")
	}
}

func (*dastIncidentOwner) CanRead(_ context.Context, principal, tenant, environment string, kind queue.Kind, id string) (bool, error) {
	if environment != "prod" || kind != queue.Incident {
		return false, nil
	}
	if tenant == "t1" && (principal == "analyst-a" || principal == "command-only") && id == "incident-a" {
		return true, nil
	}
	if tenant == "t2" && principal == "analyst-t2" && id == "incident-b" {
		return true, nil
	}
	return false, nil
}

func (*dastIncidentOwner) ReadAuthorizedLinkedCases(_ context.Context, principal, tenant, environment, incidentID string) (*queue.AuthorizedLinkedCases, error) {
	if environment != "prod" {
		return nil, errors.New("link denied")
	}
	if tenant == "t1" && (principal == "analyst-a" || principal == "command-only") && incidentID == "incident-a" {
		return &queue.AuthorizedLinkedCases{Cases: []queue.LinkedCaseSummary{{
			CaseID: "case-a", Status: "investigating", LinkSource: "Shared",
		}}}, nil
	}
	if tenant == "t2" && principal == "analyst-t2" && incidentID == "incident-b" {
		return &queue.AuthorizedLinkedCases{Cases: []queue.LinkedCaseSummary{{
			CaseID: "case-b", Status: "investigating", LinkSource: "Shared",
		}}}, nil
	}
	return nil, errors.New("link denied")
}

func TestDAST_CommandInvestigateHost(t *testing.T) {
	owner := &dastIncidentOwner{}
	command := queue.NewHTTPHandler(dastCommandSession{}, owner)
	detail := queue.NewIncidentDetailHTTPHandler(dastCommandSession{}, owner)

	timelineHandler, err := timeline.NewMemoryCaseTimelineHTTPHandler(func(r *http.Request) (string, error) {
		switch r.Header.Get("Authorization") {
		case "Bearer analyst":
			return "analyst-a", nil
		case "Bearer commander":
			return "command-only", nil
		case "Bearer tenant2":
			return "analyst-t2", nil
		default:
			return "", errors.New("no Investigate session")
		}
	}, timeline.MemoryTimelineData{
		Principals: []timeline.MemoryTimelinePrincipal{
			{ID: "analyst-a", Tenant: "t1", Environment: "prod"},
			{ID: "command-only", Tenant: "t1", Environment: "prod"},
			{ID: "analyst-t2", Tenant: "t2", Environment: "prod"},
		},
		Cases: []timeline.MemoryTimelineCase{
			{ID: "case-a", Tenant: "t1", Environment: "prod", Readers: []string{"analyst-a"}, EntryIDs: []string{"event-a"}},
			{ID: "case-b", Tenant: "t2", Environment: "prod", Readers: []string{"analyst-t2"}, EntryIDs: []string{"event-b"}},
		},
		Entries: []timeline.MemoryTimelineEntry{
			{
				CaseID:  "case-a",
				Readers: []string{"analyst-a"},
				Value: timeline.Entry{ID: "event-a", Tenant: "t1", Kind: "observed",
					SourceTime: "2026-10-21T02:05:00Z", Timezone: "+00:00",
					SourceRef: "source-a", Provenance: "telemetry", Version: 1,
					SourcePermission: "allow"},
			},
			{
				CaseID:  "case-b",
				Readers: []string{"analyst-t2"},
				Value: timeline.Entry{ID: "event-b", Tenant: "t2", Kind: "observed",
					SourceTime: "2026-10-21T02:06:00Z", Timezone: "+00:00",
					SourceRef: "source-b", Provenance: "telemetry-t2", Version: 1,
					SourcePermission: "allow"},
			},
		},
		Sources: []timeline.MemoryTimelineSource{
			{
				Identity: timeline.SourceOwnerIdentity{Reference: "source-a",
					ObjectID: "event-owner-a", Kind: "telemetry-event",
					Tenant: "t1", Environment: "prod", CaseID: "case-a"},
				Readers: []string{"analyst-a"},
			},
			{
				Identity: timeline.SourceOwnerIdentity{Reference: "source-b",
					ObjectID: "event-owner-b", Kind: "telemetry-event",
					Tenant: "t2", Environment: "prod", CaseID: "case-b"},
				Readers: []string{"analyst-t2"},
			},
		},
	})
	if err != nil {
		t.Fatalf("NewMemoryCaseTimelineHTTPHandler: %v", err)
	}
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

	// 4. Cross-tenant (t2) isolation over httptest.NewServer loopback:
	//    t2 can read its own tenant-scoped resources (incident-b / case-b) and gets
	//    anti-oracle 404 + security headers for t1 resources (incident-a / case-a).
	t2WqResp, t2WqBody := doGET("/command/work-queue", "Bearer tenant2", "application/json")
	if t2WqResp.StatusCode != http.StatusOK || !strings.Contains(t2WqBody, "incident-b") || strings.Contains(t2WqBody, "incident-a") {
		t.Fatalf("t2 work-queue tenant scope mismatch: %d %s", t2WqResp.StatusCode, t2WqBody)
	}
	assertSafeHeaders(t2WqResp)

	t2TlOwnResp, t2TlOwnBody := doGET("/case-timeline?case_id=case-b", "Bearer tenant2", "application/json")
	if t2TlOwnResp.StatusCode != http.StatusOK || !strings.Contains(t2TlOwnBody, "event-b") || strings.Contains(t2TlOwnBody, "event-a") {
		t.Fatalf("t2 case-timeline tenant scope mismatch: %d %s", t2TlOwnResp.StatusCode, t2TlOwnBody)
	}
	assertSafeHeaders(t2TlOwnResp)

	for _, tc := range []struct {
		foreignPath string
		absentPath  string
		accept      string
	}{
		{"/command/work-queue?selected=Incident:incident-a", "/command/work-queue?selected=Incident:no-such-incident", "application/json"},
		{"/command/incident-detail?incident=incident-a", "/command/incident-detail?incident=no-such-incident", "text/html"},
		{"/case-timeline?case_id=case-a", "/case-timeline?case_id=no-such-case", "application/json"},
	} {
		fResp, fBody := doGET(tc.foreignPath, "Bearer tenant2", tc.accept)
		aResp, aBody := doGET(tc.absentPath, "Bearer tenant2", tc.accept)
		if fResp.StatusCode != http.StatusNotFound || aResp.StatusCode != http.StatusNotFound {
			t.Fatalf("cross-tenant t2 %s expected 404 (foreign=%d absent=%d)", tc.foreignPath, fResp.StatusCode, aResp.StatusCode)
		}
		assertSafeHeaders(fResp)
		assertSafeHeaders(aResp)
		if fBody != aBody || strings.Contains(fBody, "incident-a") || strings.Contains(fBody, "case-a") || strings.Contains(fBody, "event-a") || strings.Contains(fBody, "source-a") {
			t.Fatalf("cross-tenant t2 oracle or leak on %s: foreign=%q absent=%q", tc.foreignPath, fBody, aBody)
		}
	}
}
