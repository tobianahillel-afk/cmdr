package commandinvestigatehost

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	contextenvelope "github.com/tobianahillel-afk/cmdr/product-runtime/context-envelope"
	timeline "github.com/tobianahillel-afk/cmdr/product-runtime/investigation-timeline"
	queue "github.com/tobianahillel-afk/cmdr/product-runtime/work-queue"
)

func TestSameOriginInteractiveHTTPHandler_CommandAndTimelineE2EAndLegacyPreserved(t *testing.T) {
	dir := t.TempDir()
	ws, err := NewCommandInvestigateWorkspace(dir)
	if err != nil {
		t.Fatalf("NewCommandInvestigateWorkspace: %v", err)
	}
	now := time.Now().UTC()
	fresh := &queue.SourceFreshness{
		Source: "siem", SourceVersion: "v1",
		ObservedAt: now.Add(-time.Minute).Format(time.RFC3339),
		ExpiresAt:  now.Add(time.Hour).Format(time.RFC3339),
		Health:     "available", PolicyVersion: "v1",
		AgingAfterSeconds: 600, StaleAfterSeconds: 1800,
	}

	ws.Auth.Grant("alice", "tenant-a", "prod",
		queue.PermCommandRead, queue.PermCommandCoordinate, queue.PermIncidentRead, queue.PermIncidentManage,
		queue.PermTaskManage, queue.PermAlertRead, queue.PermAlertManage, queue.PermInvestigateCaseRead,
		queue.PermInvestigateCaseCreate, timeline.PermTimelineManage,
		"perm.shared-capabilities.timeline-entry.read", "perm.investigate.artifact.read",
	)
	ws.Auth.GrantOwnerService("alice", "tenant-a", "prod",
		queue.OwnerDomainAlertProducer, queue.OwnerDomainFreshnessPublisher,
	)
	ws.Auth.Grant("cmdonly", "tenant-a", "prod", queue.PermCommandRead, queue.PermIncidentRead)

	_ = ws.IdentityDir.RegisterPrincipal(queue.ResolvedCommandPrincipal{
		PrincipalRef: "alice", TenantRef: "tenant-a", EnvironmentRef: "prod", Exists: true, Availability: "available",
	})
	_ = ws.CaseBridge.SeedCase("tenant-a", "prod", "case-tl-1", "open")

	sessions := NewWorkspaceSessionResolver()
	_ = sessions.RegisterSession("tok-alice-int", queue.SessionScope{Principal: "alice", Tenant: "tenant-a", Environment: "prod"}, now.Add(time.Hour))
	_ = sessions.RegisterSession("tok-cmdonly-int", queue.SessionScope{Principal: "cmdonly", Tenant: "tenant-a", Environment: "prod"}, now.Add(time.Hour))
	csrfSecret := []byte("0123456789abcdef0123456789abcdef")

	if _, err := (*CommandInvestigateWorkspace)(nil).NewSameOriginInteractiveHTTPHandler(sessions, sessions.ResolveTimelinePrincipal, csrfSecret); err == nil {
		t.Fatal("expected nil workspace rejected")
	}
	if _, err := ws.NewSameOriginInteractiveHTTPHandler(sessions, sessions.ResolveTimelinePrincipal, []byte("short")); err == nil {
		t.Fatal("expected short CSRF secret rejected")
	}
	if _, err := NewWorkspaceCommandCallerResolver(nil, ws.Auth); err == nil {
		t.Fatal("expected nil session resolver rejected")
	}

	h, err := ws.NewSameOriginInteractiveHTTPHandler(sessions, sessions.ResolveTimelinePrincipal, csrfSecret)
	if err != nil {
		t.Fatalf("NewSameOriginInteractiveHTTPHandler: %v", err)
	}

	aliceCmdCaller := queue.CommandCallerContext{ActorRef: "alice", TenantRef: "tenant-a", EnvironmentRef: "prod"}
	aliceReq := httptest.NewRequest(http.MethodPost, "/command/incidents/create", nil)
	aliceReq.Header.Set("Authorization", "Bearer tok-alice-int")
	aliceCmdCSRF := queue.ComputeCommandCSRFTokenForRequest(csrfSecret, aliceCmdCaller, aliceReq)
	aliceTLCSRF := timeline.ComputeTimelineCSRFTokenForRequest(csrfSecret, timeline.PrincipalIdentity{
		ActorRef: "alice", TenantRef: "tenant-a", EnvironmentRef: "prod",
	}, aliceReq)

	postJSON := func(path, tok, csrf string, body any) *httptest.ResponseRecorder {
		raw, _ := json.Marshal(body)
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(raw))
		req.Host = "cmdr.local"
		if tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", "https://cmdr.local")
		req.Header.Set("Sec-Fetch-Site", "same-origin")
		if csrf != "" {
			req.Header.Set("X-CSRF-Token", csrf)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// 1. Legacy read-only endpoints remain strictly read-only (405 on POST, form-action 'none' on incident-detail)!
	if r := postJSON("/command/work-queue", "tok-alice-int", aliceCmdCSRF, map[string]any{}); r.Code != http.StatusMethodNotAllowed {
		t.Fatalf("legacy POST /command/work-queue expected 405, got %d", r.Code)
	}
	if r := postJSON("/case-timeline", "tok-alice-int", aliceTLCSRF, map[string]any{}); r.Code != http.StatusMethodNotAllowed {
		t.Fatalf("legacy POST /case-timeline expected 405, got %d", r.Code)
	}
	reqWQ := httptest.NewRequest(http.MethodGet, "/command/work-queue", nil)
	reqWQ.Header.Set("Authorization", "Bearer tok-alice-int")
	recWQ := httptest.NewRecorder()
	h.ServeHTTP(recWQ, reqWQ)
	if recWQ.Code != http.StatusOK {
		t.Fatalf("legacy GET /command/work-queue expected 200, got %d", recWQ.Code)
	}

	// 2. Interactive Command Incident create -> real CaseBridge link-case -> interactive HTML detail -> disk persistence!
	if r := postJSON("/command/incidents/create", "tok-alice-int", aliceCmdCSRF, map[string]any{
		"incident_id": "inc-int-1", "title": "Interactive Host Incident", "priority": "p1",
		"source_ref": "siem", "source_version": "v1", "source_freshness": fresh, "rationale": "create",
	}); r.Code != http.StatusCreated {
		t.Fatalf("create incident expected 201, got %d %s", r.Code, r.Body.String())
	}
	if r := postJSON("/command/incidents/link-case", "tok-alice-int", aliceCmdCSRF, map[string]any{
		"incident_id": "inc-int-1", "title": "Linked Case", "objective": "Investigate", "rationale": "handoff",
	}); r.Code != http.StatusOK {
		t.Fatalf("link-case via real CaseBridge expected 200, got %d %s", r.Code, r.Body.String())
	}
	reqInc := httptest.NewRequest(http.MethodGet, "/command/incidents/inc-int-1?return=%2Fcommand%2Fwork-queue", nil)
	reqInc.Header.Set("Authorization", "Bearer tok-alice-int")
	recInc := httptest.NewRecorder()
	h.ServeHTTP(recInc, reqInc)
	if recInc.Code != http.StatusOK || !strings.Contains(recInc.Body.String(), "Interactive Host Incident") ||
		!strings.Contains(recInc.Header().Get("Content-Security-Policy"), "form-action 'self'") {
		t.Fatalf("GET /command/incidents/inc-int-1 failed: %d", recInc.Code)
	}

	// 3. Interactive Timeline create -> HTML view, AND verify cmdonly cannot cross into Timeline!
	rTLCreate := postJSON("/investigate/timeline/entries", "tok-alice-int", aliceTLCSRF, map[string]any{
		"entry_id": "tl-int-1", "case_id": "case-tl-1", "kind": "observed",
		"source_time": now.Format(time.RFC3339), "timezone": "UTC",
		"source_ref": "artifact:art-host-1", "provenance": "analyst-note",
		"description": "Initial host note", "rationale": "log",
	})
	if rTLCreate.Code != http.StatusCreated {
		t.Fatalf("timeline create expected 201, got %d %s", rTLCreate.Code, rTLCreate.Body.String())
	}
	reqTL := httptest.NewRequest(http.MethodGet, "/investigate/timeline?case_id=case-tl-1", nil)
	reqTL.Header.Set("Authorization", "Bearer tok-alice-int")
	recTL := httptest.NewRecorder()
	h.ServeHTTP(recTL, reqTL)
	if recTL.Code != http.StatusOK || !strings.Contains(recTL.Body.String(), "tl-int-1") ||
		!strings.Contains(recTL.Body.String(), `action="/investigate/timeline/entries/correct"`) {
		t.Fatalf("GET /investigate/timeline failed: %d %s", recTL.Code, recTL.Body.String())
	}
	// Command-only user MUST NOT inherit Investigate Case/Timeline permissions!
	reqCmdOnlyTL := httptest.NewRequest(http.MethodGet, "/investigate/timeline?case_id=case-tl-1", nil)
	reqCmdOnlyTL.Header.Set("Authorization", "Bearer tok-cmdonly-int")
	recCmdOnlyTL := httptest.NewRecorder()
	h.ServeHTTP(recCmdOnlyTL, reqCmdOnlyTL)
	if recCmdOnlyTL.Code != http.StatusNotFound && recCmdOnlyTL.Code != http.StatusForbidden {
		t.Fatalf("cmdonly GET /investigate/timeline must fail closed, got %d", recCmdOnlyTL.Code)
	}
	// Context return routes for /command/bulk, /command/escalations, /investigate/timeline authorize cleanly,
	// AND P2-3: PermIncidentRead-only user MUST NOT be authorized for /command/bulk or /command/escalations (aligned with handler)!
	ctx := context.Background()
	for _, ret := range []string{"/command/bulk", "/command/escalations", "/investigate/timeline"} {
		authz := NewCommandInvestigateReturnAuthorizer("alice", "tenant-a", "prod", ws.Auth, ws.CommandStore, ws.CommandOwner, ws.CaseBridge)
		parts := strings.Split(strings.TrimPrefix(ret, "/"), "/")
		dec, _ := authz.AuthorizeReturnRoute(ctx, contextenvelope.ReturnRouteAuthRequest{
			TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: parts[0], Collection: parts[1],
		})
		if !dec.Allowed {
			t.Fatalf("expected authorized return route %s", ret)
		}
	}
	ws.Auth.Grant("inconly", "tenant-a", "prod", queue.PermIncidentRead)
	incOnlyAuthz := NewCommandInvestigateReturnAuthorizer("inconly", "tenant-a", "prod", ws.Auth, ws.CommandStore, ws.CommandOwner, ws.CaseBridge)
	for _, col := range []string{"bulk", "escalations"} {
		dec, _ := incOnlyAuthz.AuthorizeReturnRoute(ctx, contextenvelope.ReturnRouteAuthRequest{
			TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "command", Collection: col,
		})
		if dec.Allowed {
			t.Fatalf("P2-3: PermIncidentRead-only user must not be authorized for /command/%s return route", col)
		}
	}
	// Unknown route -> 404
	req404 := httptest.NewRequest(http.MethodGet, "/unknown/path", nil)
	rec404 := httptest.NewRecorder()
	h.ServeHTTP(rec404, req404)
	if rec404.Code != http.StatusNotFound {
		t.Fatalf("unknown route expected 404, got %d", rec404.Code)
	}
	// Disk reload proves interactive HTTP writes persisted!
	ws2, err := NewCommandInvestigateWorkspace(dir)
	if err != nil {
		t.Fatalf("reload workspace: %v", err)
	}
	if _, ok := ws2.CommandStore.GetIncident("tenant-a", "prod", "inc-int-1"); !ok {
		t.Fatal("interactive HTTP incident not persisted across workspace reload")
	}
}
