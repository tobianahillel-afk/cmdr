package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	search "github.com/tobianahillel-afk/cmdr/product-runtime/event-search"
	timeline "github.com/tobianahillel-afk/cmdr/product-runtime/investigation-timeline"
)

func TestDAST_CaseSearchWorkbenchHTTPBoundary(t *testing.T) {
	handlers, err := timeline.NewMemoryCaseTimelineHTTPHandlers(func(*http.Request) (string, error) {
		return "analyst-a", nil
	}, testOwner())
	if err != nil {
		t.Fatalf("NewMemoryCaseTimelineHTTPHandlers: %v", err)
	}

	var mode string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch mode {
		case "not-found":
			http.Error(w, `{"error":"request-unavailable"}`, http.StatusNotFound)
		case "server-error":
			http.Error(w, "internal failure", http.StatusInternalServerError)
		case "oversize":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(bytes.Repeat([]byte("A"), 8<<20+16))
		case "tamper-total":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"status":"allow","entries":[],"page":{"offset":0,"limit":200,"total_visible":99,"has_more":false}}`))
		case "duplicate-entry":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"status":"allow","entries":[{"id":"e1","tenant":"tenant-a","kind":"observed","source_time":"2026-10-01T10:00:00Z","timezone":"+00:00","source_ref":"telemetry-early","provenance":"sensor-dns","version":1},{"id":"e1","tenant":"tenant-a","kind":"observed","source_time":"2026-10-01T10:00:00Z","timezone":"+00:00","source_ref":"telemetry-early","provenance":"sensor-dns","version":1}],"page":{"offset":0,"limit":200,"total_visible":2,"has_more":false}}`))
		case "xss-metadata":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"status":"allow","entries":[{"id":"e-xss","tenant":"tenant-a","kind":"observed","source_time":"2026-10-01T10:00:00Z","timezone":"+00:00","source_ref":"telemetry-early","provenance":"<script>alert(1)</script>","version":1}],"page":{"offset":0,"limit":200,"total_visible":1,"has_more":false}}`))
		default:
			handlers.Timeline.ServeHTTP(w, r)
		}
	}))
	defer upstream.Close()

	// Proxy handler talks to the real loopback httptest.Server over TCP.
	proxy := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		req, err := http.NewRequestWithContext(r.Context(), r.Method, upstream.URL+r.URL.RequestURI(), nil)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if accept := r.Header.Get("Accept"); accept != "" {
			req.Header.Set("Accept", accept)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		for k, vs := range resp.Header {
			for _, v := range vs {
				w.Header().Add(k, v)
			}
		}
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, resp.Body)
	})

	// 1. Clean loopback execution succeeds, enforces security headers, and never leaks raw preview or foreign tenant.
	mode = "clean"
	proxySrv := httptest.NewServer(proxy)
	defer proxySrv.Close()

	assertLoopbackHeaders := func(resp *http.Response, requireHTML bool) {
		t.Helper()
		if resp.Header.Get("Cache-Control") != "no-store" ||
			resp.Header.Get("X-Content-Type-Options") != "nosniff" {
			t.Fatalf("missing required loopback security headers: %+v", resp.Header)
		}
		if requireHTML && (resp.Header.Get("Content-Security-Policy") == "" ||
			resp.Header.Get("Referrer-Policy") != "no-referrer") {
			t.Fatalf("missing required HTML loopback security headers: %+v", resp.Header)
		}
	}
	getLoopback := func(path, accept string) (*http.Response, string) {
		t.Helper()
		req, reqErr := http.NewRequest(http.MethodGet, proxySrv.URL+path, nil)
		if reqErr != nil {
			t.Fatalf("NewRequest %s: %v", path, reqErr)
		}
		if accept != "" {
			req.Header.Set("Accept", accept)
		}
		resp, doErr := proxySrv.Client().Do(req)
		if doErr != nil {
			t.Fatalf("Do %s: %v", path, doErr)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		return resp, string(raw)
	}

	jsonResp, _ := getLoopback("/case-timeline?case_id=case-a", "application/json")
	if jsonResp.StatusCode != http.StatusOK {
		t.Fatalf("clean JSON loopback expected 200, got %d", jsonResp.StatusCode)
	}
	assertLoopbackHeaders(jsonResp, false)

	htmlResp, _ := getLoopback("/case-timeline?case_id=case-a", "text/html")
	if htmlResp.StatusCode != http.StatusOK {
		t.Fatalf("clean HTML loopback expected 200, got %d", htmlResp.StatusCode)
	}
	assertLoopbackHeaders(htmlResp, true)

	// Real-404 & anti-oracle cross-tenant isolation over httptest.NewServer loopback.
	foreignResp, foreignBody := getLoopback("/case-timeline?case_id=case-b", "application/json")
	absentResp, absentBody := getLoopback("/case-timeline?case_id=no-such-case", "application/json")
	if foreignResp.StatusCode != http.StatusNotFound || absentResp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected real 404 for foreign (%d) and absent (%d) case", foreignResp.StatusCode, absentResp.StatusCode)
	}
	assertLoopbackHeaders(foreignResp, false)
	assertLoopbackHeaders(absentResp, false)
	if strings.TrimSpace(foreignBody) != `{"error":"request-unavailable"}` || foreignBody != absentBody {
		t.Fatalf("anti-oracle 404 mismatch: foreign=%q absent=%q", foreignBody, absentBody)
	}
	if _, err := readOwnerPages(context.Background(), proxy, "case-b"); err == nil {
		t.Fatal("expected foreign tenant case-b readOwnerPages over loopback to fail closed")
	}

	rows, err := readOwnerPages(context.Background(), proxy, "case-a")
	if err != nil || len(rows) != 3 {
		t.Fatalf("clean loopback readOwnerPages failed: rows=%d err=%v", len(rows), err)
	}
	encodedRows, _ := json.Marshal(rows)
	if strings.Contains(string(encodedRows), "DO-NOT-REVEAL-TOP-SECRET") || strings.Contains(string(encodedRows), "tenant-b") {
		t.Fatal("clean loopback readOwnerPages leaked forbidden preview or foreign tenant")
	}

	// 2. Adversarial HTTP responses all fail closed.
	for _, badMode := range []string{"not-found", "server-error", "oversize", "tamper-total", "duplicate-entry"} {
		mode = badMode
		if _, err := readOwnerPages(context.Background(), proxy, "case-a"); err == nil {
			t.Fatalf("mode %q unexpectedly succeeded", badMode)
		}
	}

	// 3. Malicious XSS string in Provenance does not execute or corrupt search backend execution.
	mode = "xss-metadata"
	backend := &caseSearchBackend{
		owner:       proxy,
		caseID:      "case-a",
		tenant:      "tenant-a",
		environment: "lab",
		query:       "script",
		sourceKinds: map[string]string{"telemetry-early": "telemetry-event"},
	}
	tStart, err := time.Parse(time.RFC3339, "2026-10-01T09:00:00Z")
	if err != nil {
		t.Fatal(err)
	}
	tEnd, err := time.Parse(time.RFC3339, "2026-10-01T11:00:00Z")
	if err != nil {
		t.Fatal(err)
	}
	res, err := backend.Execute(context.Background(), search.BackendRequest{
		TenantRef:      "tenant-a",
		EnvironmentRef: "lab",
		Sources:        []string{"telemetry-early"},
		TimeStart:      tStart,
		TimeEnd:        tEnd,
	})
	if err != nil || len(res.ResultRefs) != 1 || res.ResultRefs[0].Ref != "e-xss" {
		t.Fatalf("xss-metadata backend execute unexpected result: %+v err=%v", res, err)
	}
}

func TestCaseSearchWorkbench_CoverageEdges(t *testing.T) {
	// Exercise uncovered validation/error branches in readSnapshot, runCLI, and runCaseSearch.
	if _, err := readSnapshot("relative.json"); err == nil {
		t.Fatal("expected relative snapshot path rejection")
	}
	dir := t.TempDir()
	missing := filepath.Join(dir, "missing.json")
	if _, err := readSnapshot(missing); err == nil {
		t.Fatal("expected missing snapshot file rejection")
	}
	trailingPath := filepath.Join(dir, "trailing.json")
	validBytes, _ := json.Marshal(testOwner())
	if err := os.WriteFile(trailingPath, append(validBytes, []byte("{}")...), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := readSnapshot(trailingPath); err == nil {
		t.Fatal("expected trailing JSON rejection")
	}
	badJSONPath := filepath.Join(dir, "bad.json")
	if err := os.WriteFile(badJSONPath, []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := readSnapshot(badJSONPath); err == nil {
		t.Fatal("expected invalid JSON rejection")
	}

	var out bytes.Buffer
	for _, args := range [][]string{
		{"--unknown-flag"},
		{"--snapshot", missing},
		{"--snapshot", missing, "--principal", "a", "--case", "c", "--query", "q", "--from", "bad", "--to", "2026-10-01T10:00:00Z"},
		{"--snapshot", missing, "--principal", "a", "--case", "c", "--query", "q", "--from", "2026-10-01T10:00:00Z", "--to", "bad"},
		{"--snapshot", missing, "--principal", "a", "--case", "c", "--query", "q", "--from", "2026-10-01T10:00:00Z", "--to", "2026-10-01T10:15:00Z"},
	} {
		if err := runCLI(context.Background(), args, &out); err == nil {
			t.Fatalf("runCLI(%v) expected error", args)
		}
	}

	cancelledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	validPath := filepath.Join(dir, "valid.json")
	if err := os.WriteFile(validPath, validBytes, 0600); err != nil {
		t.Fatal(err)
	}
	if err := runCLI(cancelledCtx, []string{
		"--snapshot", validPath, "--principal", "analyst-a", "--case", "case-a",
		"--query", "sensor", "--from", "2026-10-01T10:00:00Z", "--to", "2026-10-01T10:15:00Z",
	}, &out); err == nil {
		t.Fatal("expected cancelled context error in runCLI")
	}
	if _, err := runCaseSearch(context.Background(), testOwner(), searchOptions{
		Principal: "unknown-principal", CaseID: "case-a", Query: "sensor",
		From: "2026-10-01T10:00:00Z", To: "2026-10-01T10:15:00Z",
	}); err == nil {
		t.Fatal("expected unknown principal rejection")
	}
	if _, err := runCaseSearch(context.Background(), testOwner(), searchOptions{
		Principal: "analyst-a", CaseID: "case-a", Query: "sensor",
		From: "2026-10-01T10:15:00Z", To: "2026-10-01T10:00:00Z",
	}); err == nil {
		t.Fatal("expected reversed time range rejection")
	}

	// Backend Execute fail-closed paths (tenant mismatch, revoked source, invalid SourceTime).
	tStart, _ := time.Parse(time.RFC3339, "2026-10-01T09:00:00Z")
	tEnd, _ := time.Parse(time.RFC3339, "2026-10-01T11:00:00Z")
	handlers, err := timeline.NewMemoryCaseTimelineHTTPHandlers(func(*http.Request) (string, error) {
		return "analyst-a", nil
	}, testOwner())
	if err != nil {
		t.Fatal(err)
	}
	b := &caseSearchBackend{
		owner:       handlers.Timeline,
		caseID:      "case-a",
		tenant:      "tenant-a",
		environment: "lab",
		query:       "sensor",
		sourceKinds: map[string]string{"telemetry-early": "telemetry-event", "telemetry-late": "telemetry-event"},
	}
	if _, err := b.Execute(context.Background(), search.BackendRequest{
		TenantRef: "tenant-b", EnvironmentRef: "lab", Sources: []string{"telemetry-early"},
		TimeStart: tStart, TimeEnd: tEnd,
	}); err == nil {
		t.Fatal("expected tenant mismatch rejection in backend.Execute")
	}
	if _, err := b.Execute(context.Background(), search.BackendRequest{
		TenantRef: "tenant-a", EnvironmentRef: "lab", Sources: []string{"revoked-src"},
		TimeStart: tStart, TimeEnd: tEnd,
	}); err == nil {
		t.Fatal("expected revoked source rejection in backend.Execute")
	}
	badTimeHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"allow","entries":[{"id":"e1","tenant":"tenant-a","kind":"observed","source_time":"not-rfc3339","timezone":"+00:00","source_ref":"telemetry-early","provenance":"sensor","version":1}],"page":{"offset":0,"limit":200,"total_visible":1,"has_more":false}}`))
	})
	badBackend := &caseSearchBackend{
		owner: badTimeHandler, caseID: "case-a", tenant: "tenant-a", environment: "lab",
		query: "sensor", sourceKinds: map[string]string{"telemetry-early": "telemetry-event"},
	}
	if _, err := badBackend.Execute(context.Background(), search.BackendRequest{
		TenantRef: "tenant-a", EnvironmentRef: "lab", Sources: []string{"telemetry-early"},
		TimeStart: tStart, TimeEnd: tEnd,
	}); err == nil {
		t.Fatal("expected invalid SourceTime rejection in backend.Execute")
	}
}
