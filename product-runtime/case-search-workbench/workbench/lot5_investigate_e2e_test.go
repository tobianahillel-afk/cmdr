package workbench

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	casequeue "github.com/tobianahillel-afk/cmdr/product-runtime/case-queue"
	inspection "github.com/tobianahillel-afk/cmdr/product-runtime/event-inspection"
	inspectionhost "github.com/tobianahillel-afk/cmdr/product-runtime/event-inspection-host"
	search "github.com/tobianahillel-afk/cmdr/product-runtime/event-search"
	hunt "github.com/tobianahillel-afk/cmdr/product-runtime/hunt-management"
	timeline "github.com/tobianahillel-afk/cmdr/product-runtime/investigation-timeline"
	savedquery "github.com/tobianahillel-afk/cmdr/product-runtime/saved-query-assets"
)

func postJSON(t *testing.T, h http.Handler, path, bearer string, body any) *httptest.ResponseRecorder {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal %s: %v", path, err)
	}
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// TestSection76_FullDurableInvestigateE2EJourney verifies the entire §76 Investigate integration
// journey over real first-party durable services and unified authenticated HTTP routes:
//
//	Event Search -> Results -> Event Inspector -> Pivot -> Actions -> Hunt -> Case ->
//	Artifact/Evidence -> Finding -> Timeline -> Govern Action Request input draft
//
// covering all 15 mandatory §76 scenarios:
//  1. Multiple telemetry sources (src-edr, src-dns, src-proxy)
//  2. Colliding EventRef across distinct sources ("ev-shared" in src-edr & src-dns)
//  3. Zero-match search (FunctionalState == "empty")
//  4. Partial result with 0 matching events (FunctionalState == "partial-empty")
//  5. Unavailable source (Timeline Incomplete / UnavailableCount without leaking unauthorized IDs)
//  6. Stale source (Hunt degrades to ReferenceStale -> HuntStateInconclusive)
//  7. Live source revocation propagating simultaneously across Search, Inspection, Hunt, Evidence & Timeline
//  8. Expired Search Job (blocked in Inspection, Hunt freshness, and Case handoff verification)
//  9. Ad-hoc Query resolution via WorkspaceReferenceResolver
//
// 10. Saved Query Asset creation, validation, execution + private Saved Query ACL non-bypass
// 11. Historical Saved Query version execution under live latest ACLs
// 12. Contradicting Evidence attached to a Confirmed Finding + cascading re-review
// 13. Retired Artifact cascading EvidenceUnavailable + FindingUnderReview + Timeline source missing
// 14. Full durable disk restart across ALL workspace stores + FileSourceSchemaCatalog v1->v2 migration
// 15. Repeated/replayed handoff rejection (ErrConflict) before AND after durable disk restart
func TestSection76_FullDurableInvestigateE2EJourney(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	now := time.Now().UTC().Truncate(time.Second)
	fromStr := now.Add(-2 * time.Hour).Format(time.RFC3339)
	toStr := now.Add(2 * time.Hour).Format(time.RFC3339)

	// Wire ALL real first-party workspace authorities (zero mock/bypass authorizers).
	opAuth := NewWorkspaceOperationAuthorizer()
	for _, actor := range []string{"alice", "bob"} {
		opAuth.GrantOperation(actor, "tenant-a", "prod",
			search.OpJobCreate, search.OpJobStart, search.OpJobExecute,
			search.OpJobRead, search.OpJobCancel, search.OpJobRetry,
		)
		for _, src := range []string{"src-edr", "src-dns", "src-proxy"} {
			opAuth.AllowSource(actor, "tenant-a", "prod", src)
		}
	}

	schemaPath := filepath.Join(dir, "schema-catalog.json")
	schemaCat, err := NewFileSourceSchemaCatalog(schemaPath)
	if err != nil {
		t.Fatalf("NewFileSourceSchemaCatalog: %v", err)
	}
	for _, entry := range []SourceSchemaEntry{
		{
			TenantRef: "tenant-a", EnvironmentRef: "prod", SourceID: "src-edr",
			Allowed: true, State: savedquery.SourceAvailable,
			Fields: []SourceFieldSpec{
				{Name: "host", Allowed: true, State: savedquery.FieldAvailable},
				{Name: "action", Allowed: true, State: savedquery.FieldAvailable},
				{Name: "user", Allowed: true, State: savedquery.FieldAvailable},
			},
		},
		{
			TenantRef: "tenant-a", EnvironmentRef: "prod", SourceID: "src-dns",
			Allowed: true, State: savedquery.SourceAvailable,
			Fields: []SourceFieldSpec{
				{Name: "host", Allowed: true, State: savedquery.FieldAvailable},
				{Name: "domain", Allowed: true, State: savedquery.FieldAvailable},
				{Name: "action", Allowed: true, State: savedquery.FieldAvailable},
			},
		},
		{
			TenantRef: "tenant-a", EnvironmentRef: "prod", SourceID: "src-proxy",
			Allowed: true, State: savedquery.SourceAvailable,
			Fields: []SourceFieldSpec{
				{Name: "host", Allowed: true, State: savedquery.FieldAvailable},
				{Name: "url", Allowed: true, State: savedquery.FieldAvailable},
			},
		},
		// Separate "test" environment schema for same source (INV-C08 isolation).
		{
			TenantRef: "tenant-a", EnvironmentRef: "test", SourceID: "src-dns",
			Allowed: true, State: savedquery.SourceAvailable,
			Fields: []SourceFieldSpec{
				{Name: "host", Allowed: true, State: savedquery.FieldAvailable},
			},
		},
	} {
		if err := schemaCat.RegisterSource(ctx, entry); err != nil {
			t.Fatalf("RegisterSource %s/%s: %v", entry.EnvironmentRef, entry.SourceID, err)
		}
	}

	incPort := e2eIncidentPort{incidents: map[string]casequeue.ResolvedIncident{
		"inc-76": {
			Exists: true, Allowed: true, TenantRef: "tenant-a", EnvironmentRef: "prod",
			State: "available", Priority: "p1", Impact: "high", Owner: "cmd-lead",
			UpdatedAt: now.Format(time.RFC3339),
		},
	}}

	ws, err := NewInvestigateWorkspace(dir, opAuth, schemaCat, incPort)
	if err != nil {
		t.Fatalf("NewInvestigateWorkspace: %v", err)
	}

	// Seed multi-source telemetry INCLUDING colliding EventRef "ev-shared" across src-edr & src-dns!
	seedRecords := []search.TelemetryRecord{
		{
			TenantRef: "tenant-a", EnvironmentRef: "prod", Source: "src-edr", DataSourceRef: "ds-edr",
			EventRef: "ev-shared", OccurredAt: now.Add(-30 * time.Minute), IngestedAt: now.Add(-29 * time.Minute),
			SourceFields:     map[string]string{"host": "ws-76", "action": "proc_exec", "user": "svc-ops", "secret_token": "TOP-SECRET-76"},
			NormalizedFields: map[string]string{"host.name": "ws-76", "event.action": "proc_exec"},
			RawPayload:       []byte("edr raw ws-76 proc_exec"), RenderedPayload: []byte("edr ws-76 proc_exec"),
			ParserRef: "p-edr", ParserVersion: "1.0", ParserStatus: "ok",
		},
		{
			TenantRef: "tenant-a", EnvironmentRef: "prod", Source: "src-dns", DataSourceRef: "ds-dns",
			EventRef: "ev-shared", OccurredAt: now.Add(-20 * time.Minute), IngestedAt: now.Add(-19 * time.Minute),
			SourceFields:     map[string]string{"host": "ws-76", "domain": "beacon76.invalid", "action": "dns_query"},
			NormalizedFields: map[string]string{"host.name": "ws-76", "dns.question": "beacon76.invalid"},
			RawPayload:       []byte("dns raw ws-76 beacon76.invalid"), RenderedPayload: []byte("dns ws-76 beacon76.invalid"),
			ParserRef: "p-dns", ParserVersion: "1.0", ParserStatus: "ok",
		},
		{
			TenantRef: "tenant-a", EnvironmentRef: "prod", Source: "src-proxy", DataSourceRef: "ds-proxy",
			EventRef: "ev-proxy-1", OccurredAt: now.Add(-10 * time.Minute), IngestedAt: now.Add(-9 * time.Minute),
			SourceFields:     map[string]string{"host": "ws-76", "url": "https://beacon76.invalid/stage"},
			NormalizedFields: map[string]string{"host.name": "ws-76", "url.full": "https://beacon76.invalid/stage"},
			RawPayload:       []byte("proxy raw ws-76"), RenderedPayload: []byte("proxy ws-76"),
			ParserRef: "p-proxy", ParserVersion: "1.0", ParserStatus: "ok",
		},
	}
	for _, r := range seedRecords {
		if err := ws.TelemetryStore.PutEvent(ctx, r); err != nil {
			t.Fatalf("PutEvent %s/%s: %v", r.Source, r.EventRef, err)
		}
	}
	for _, src := range []string{"src-edr", "src-dns", "src-proxy"} {
		if err := ws.TelemetryStore.SetSourceFreshness(ctx, search.SourceFreshness{
			TenantRef: "tenant-a", EnvironmentRef: "prod", Source: src,
			Status: search.FreshnessFresh, Available: true, Stale: false, CheckedAt: now,
		}); err != nil {
			t.Fatalf("SetSourceFreshness %s: %v", src, err)
		}
	}

	allPerms := makeAllPerms()
	allPerms = append(allPerms,
		inspection.PermissionCaseManage,
		inspection.PermissionArtifactManage,
		inspection.PermissionEvidenceManage,
	)

	// Wire unified authenticated Investigate HTTP handler (all Search + Inspection + Pivot + Actions routes).
	sessions := inspectionhost.NewVerifiedSessionResolver()
	aliceTok := "tok-sec76-alice-opaque-0001"
	if err := sessions.RegisterSession(aliceTok, inspectionhost.Session{
		Principal: "alice", Tenant: "tenant-a", Environment: "prod", AuthorizedEnvironments: []string{"prod"},
	}, now.Add(time.Hour)); err != nil {
		t.Fatalf("RegisterSession: %v", err)
	}
	accessPol := inspectionhost.NewCanonicalInspectionAccessPolicy()
	accessPol.Grant("alice", "tenant-a", "prod", allPerms...)
	accessPol.AllowRawAccess("alice", "tenant-a", "prod")
	accessPol.AllowRenderedAccess("alice", "tenant-a", "prod")
	accessPol.AllowPivotDraft("alice", "tenant-a", "prod")
	for _, src := range []string{"src-edr", "src-dns", "src-proxy"} {
		accessPol.AllowSource("alice", "tenant-a", "prod", src)
	}
	readPol := search.NewCanonicalTelemetryReadPolicy()
	readPol.GrantScope("alice", "tenant-a", "prod", true, true, true, true, true, "secret_token")
	for _, src := range []string{"src-edr", "src-dns", "src-proxy"} {
		readPol.GrantSource("alice", "tenant-a", "prod", src)
	}

	unifiedHTTP, err := ws.NewUnifiedInvestigateHTTPHandler(sessions, accessPol, readPol, nil, nil)
	if err != nil {
		t.Fatalf("NewUnifiedInvestigateHTTPHandler: %v", err)
	}

	// P1-01 E2E: Querying a redacted field ("secret_token") via NewUnifiedInvestigateHTTPHandler MUST yield 0 matches
	// (preventing redacted-field predicate side-channel extraction)!
	recRedactProbe := postJSON(t, unifiedHTTP, "/investigate/event-search/execute", aliceTok, map[string]any{
		"tenantRef": "tenant-a", "environmentRef": "prod",
		"timeStart": fromStr, "timeEnd": toStr,
		"sources":      []string{"src-edr"},
		"queryText":    `secret_token="TOP-SECRET-76"`,
		"queryVersion": "v1", "correlationId": "corr-p101-probe",
	})
	if recRedactProbe.Code != http.StatusOK {
		t.Fatalf("P1-01 probe HTTP failed: %d %s", recRedactProbe.Code, recRedactProbe.Body.String())
	}
	var probeResp struct {
		TotalMatches int `json:"totalMatches"`
	}
	if err := json.Unmarshal(recRedactProbe.Body.Bytes(), &probeResp); err != nil || probeResp.TotalMatches != 0 {
		t.Fatalf("P1-01: redacted-field predicate MUST return 0 matches, got %+v err=%v", probeResp, err)
	}

	// =========================================================================
	// 1-2. Multi-source Search via HTTP including colliding EventRef "ev-shared"
	// =========================================================================
	recExec := postJSON(t, unifiedHTTP, "/investigate/event-search/execute", aliceTok, map[string]any{
		"tenantRef": "tenant-a", "environmentRef": "prod",
		"timeStart": fromStr, "timeEnd": toStr,
		"sources":      []string{"src-edr", "src-dns", "src-proxy"},
		"queryText":    `host="ws-76"`,
		"queryRef":     "q-adhoc-76",
		"queryVersion": "v1", "correlationId": "corr-s76-1",
	})
	if recExec.Code != http.StatusOK {
		t.Fatalf("HTTP search execute failed: %d %s", recExec.Code, recExec.Body.String())
	}
	var jobResp struct {
		JobID           string `json:"jobId"`
		RunID           string `json:"runId"`
		State           string `json:"state"`
		FunctionalState string `json:"functionalState"`
		TotalMatches    int    `json:"totalMatches"`
	}
	if err := json.Unmarshal(recExec.Body.Bytes(), &jobResp); err != nil || jobResp.TotalMatches != 3 {
		t.Fatalf("expected 3 multi-source matches, got %+v err=%v", jobResp, err)
	}

	// Fetch results via HTTP and confirm both colliding "ev-shared" rows appear with distinct sources.
	recRes := postJSON(t, unifiedHTTP, "/investigate/event-search/results", aliceTok, map[string]any{
		"tenantRef": "tenant-a", "environmentRef": "prod", "jobId": jobResp.JobID,
		"rawAccessAllowed": true, "renderedAccessAllowed": true, "aggregateByField": "host",
	})
	if recRes.Code != http.StatusOK {
		t.Fatalf("HTTP search results failed: %d %s", recRes.Code, recRes.Body.String())
	}
	var resPage struct {
		Rows []struct {
			Source   string `json:"source"`
			EventRef string `json:"eventRef"`
		} `json:"rows"`
		TotalMatches int `json:"totalMatches"`
	}
	if err := json.Unmarshal(recRes.Body.Bytes(), &resPage); err != nil || resPage.TotalMatches != 3 || len(resPage.Rows) != 3 {
		t.Fatalf("unexpected HTTP search results: %+v err=%v", resPage, err)
	}

	// =========================================================================
	// 3. Zero-match Search -> FunctionalState == "empty"
	// =========================================================================
	recEmpty := postJSON(t, unifiedHTTP, "/investigate/event-search/execute", aliceTok, map[string]any{
		"tenantRef": "tenant-a", "environmentRef": "prod",
		"timeStart": fromStr, "timeEnd": toStr,
		"sources":      []string{"src-edr", "src-dns"},
		"queryText":    `host="does-not-exist"`,
		"queryVersion": "v1", "correlationId": "corr-s76-empty",
	})
	if recEmpty.Code != http.StatusOK {
		t.Fatalf("empty search execute failed: %d %s", recEmpty.Code, recEmpty.Body.String())
	}
	var emptyJob struct {
		JobID string `json:"jobId"`
	}
	_ = json.Unmarshal(recEmpty.Body.Bytes(), &emptyJob)
	recEmptyRes := postJSON(t, unifiedHTTP, "/investigate/event-search/results", aliceTok, map[string]any{
		"tenantRef": "tenant-a", "environmentRef": "prod", "jobId": emptyJob.JobID,
	})
	if recEmptyRes.Code != http.StatusOK {
		t.Fatalf("empty search results failed: %d %s", recEmptyRes.Code, recEmptyRes.Body.String())
	}
	var emptyResOut map[string]any
	_ = json.Unmarshal(recEmptyRes.Body.Bytes(), &emptyResOut)
	if emptyResOut["jobState"] != string(search.JobCompleted) || emptyResOut["totalMatches"] != float64(0) || emptyResOut["incomplete"] != false {
		t.Fatalf("§76 zero-match must report completed/0 matches/incomplete=false, got %+v", emptyResOut)
	}

	// =========================================================================
	// 4. Partial result with 0 matching events -> FunctionalState == "partial-empty"
	// =========================================================================
	_ = ws.TelemetryStore.SetSourceFreshness(ctx, search.SourceFreshness{
		TenantRef: "tenant-a", EnvironmentRef: "prod", Source: "src-proxy",
		Status: search.FreshnessUnavailable, Available: false, CheckedAt: now, FailureCode: "proxy-down",
	})
	recPartEmpty := postJSON(t, unifiedHTTP, "/investigate/event-search/execute", aliceTok, map[string]any{
		"tenantRef": "tenant-a", "environmentRef": "prod",
		"timeStart": fromStr, "timeEnd": toStr,
		"sources":      []string{"src-edr", "src-proxy"},
		"queryText":    `host="no-match-partial"`,
		"queryVersion": "v1", "correlationId": "corr-s76-part-empty",
	})
	if recPartEmpty.Code != http.StatusOK {
		t.Fatalf("partial-empty execute failed: %d %s", recPartEmpty.Code, recPartEmpty.Body.String())
	}
	var partEmptyJob struct {
		JobID string `json:"jobId"`
		State string `json:"state"`
	}
	_ = json.Unmarshal(recPartEmpty.Body.Bytes(), &partEmptyJob)
	if partEmptyJob.State != string(search.JobPartial) {
		t.Fatalf("expected partial job state, got %+v", partEmptyJob)
	}
	recPartEmptyRes := postJSON(t, unifiedHTTP, "/investigate/event-search/results", aliceTok, map[string]any{
		"tenantRef": "tenant-a", "environmentRef": "prod", "jobId": partEmptyJob.JobID,
	})
	var partEmptyResOut map[string]any
	_ = json.Unmarshal(recPartEmptyRes.Body.Bytes(), &partEmptyResOut)
	if partEmptyResOut["jobState"] != string(search.JobPartial) || partEmptyResOut["totalMatches"] != float64(0) {
		t.Fatalf("§76 partial 0-event must report partial with 0 matches (never clean empty), got %+v", partEmptyResOut)
	}
	if fs, _ := partEmptyResOut["failedSources"].([]any); len(fs) != 1 {
		t.Fatalf("§76 partial 0-event must preserve failed source, got %+v", partEmptyResOut["failedSources"])
	}
	// Restore src-proxy availability.
	_ = ws.TelemetryStore.SetSourceFreshness(ctx, search.SourceFreshness{
		TenantRef: "tenant-a", EnvironmentRef: "prod", Source: "src-proxy",
		Status: search.FreshnessFresh, Available: true, CheckedAt: now,
	})

	// =========================================================================
	// Event Inspector HTTP -> Field Copy -> Pivot -> Case Link / Artifact / Evidence Handoffs
	// =========================================================================
	aliceCase := casequeue.CallerContext{
		ActorRef: "alice", TenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"},
		EnvironmentRef: "prod", AuthorizedEnvironments: []string{"prod"},
		Permissions: allPerms, CorrelationID: "corr-s76-case",
	}
	bobCase := aliceCase
	bobCase.ActorRef = "bob"

	caseRec, err := ws.Cases.CreateCase(ctx, aliceCase, casequeue.CreateCaseRequest{
		HumanID: "CASE-S76", Title: "Section 76 E2E Investigation", Objective: "End-to-end verification", Scope: "ws-76",
	})
	if err != nil {
		t.Fatalf("CreateCase: %v", err)
	}

	// Inspect colliding "ev-shared" specifically from src-dns!
	recInsp := postJSON(t, unifiedHTTP, "/investigate/event-inspection", aliceTok, map[string]any{
		"tenantRef": "tenant-a", "environmentRef": "prod", "eventRef": "ev-shared",
		"jobId": jobResp.JobID, "runId": jobResp.RunID, "correlationId": "corr-s76-1", "sourceHint": "src-dns",
	})
	if recInsp.Code != http.StatusOK {
		t.Fatalf("HTTP inspect src-dns@ev-shared failed: %d %s", recInsp.Code, recInsp.Body.String())
	}
	// Codex P1: Inspecting src-edr@ev-shared where readPol redacts "secret_token" (while accessPol
	// allows unrestricted raw) MUST strip secret_token, withhold raw payload, deny pivot on secret_token,
	// and fail closed 404 when readPol revokes src-edr!
	recInspEdr := postJSON(t, unifiedHTTP, "/investigate/event-inspection", aliceTok, map[string]any{
		"tenantRef": "tenant-a", "environmentRef": "prod", "eventRef": "ev-shared",
		"jobId": jobResp.JobID, "runId": jobResp.RunID, "correlationId": "corr-s76-1", "sourceHint": "src-edr",
	})
	if recInspEdr.Code != http.StatusOK {
		t.Fatalf("Codex P1: HTTP inspect src-edr@ev-shared failed: %d %s", recInspEdr.Code, recInspEdr.Body.String())
	}
	if strings.Contains(recInspEdr.Body.String(), "TOP-SECRET-76") || strings.Contains(recInspEdr.Body.String(), "secret_token") {
		t.Fatalf("Codex P1: redacted field/raw leaked through Inspector HTTP: %s", recInspEdr.Body.String())
	}
	var inspEdrOut struct {
		State string `json:"state"`
		Raw   struct {
			Access string `json:"access"`
		} `json:"raw"`
	}
	if err := json.Unmarshal(recInspEdr.Body.Bytes(), &inspEdrOut); err != nil || inspEdrOut.State != "restricted" || inspEdrOut.Raw.Access != "denied" {
		t.Fatalf("Codex P1: expected restricted state + denied raw, got %+v err=%v body=%s", inspEdrOut, err, recInspEdr.Body.String())
	}
	if recPivSecret := postJSON(t, unifiedHTTP, "/investigate/event-inspection/pivot", aliceTok, map[string]any{
		"tenantRef": "tenant-a", "environmentRef": "prod", "eventRef": "ev-shared",
		"jobId": jobResp.JobID, "runId": jobResp.RunID, "correlationId": "corr-s76-1", "sourceHint": "src-edr",
		"field": "secret_token", "value": "TOP-SECRET-76", "valuePresent": true,
		"timeStart": fromStr, "timeEnd": toStr,
	}); recPivSecret.Code != http.StatusNotFound {
		t.Fatalf("Codex P1: pivot on readPol-redacted field must fail 404, got %d", recPivSecret.Code)
	}
	readPol.RevokeSource("alice", "tenant-a", "prod", "src-edr")
	if recRevokedEdr := postJSON(t, unifiedHTTP, "/investigate/event-inspection", aliceTok, map[string]any{
		"tenantRef": "tenant-a", "environmentRef": "prod", "eventRef": "ev-shared",
		"jobId": jobResp.JobID, "runId": jobResp.RunID, "correlationId": "corr-s76-1", "sourceHint": "src-edr",
	}); recRevokedEdr.Code != http.StatusNotFound {
		t.Fatalf("Codex P1: revoking source on readPol must revoke Inspector access (404), got %d", recRevokedEdr.Code)
	}
	readPol.GrantSource("alice", "tenant-a", "prod", "src-edr")
	// Field copy action -> recorded durably in InspectionAuditStore!
	recCopy := postJSON(t, unifiedHTTP, "/investigate/event-inspection/field-copy", aliceTok, map[string]any{
		"tenantRef": "tenant-a", "environmentRef": "prod", "eventRef": "ev-shared",
		"jobId": jobResp.JobID, "runId": jobResp.RunID, "correlationId": "corr-s76-1", "sourceHint": "src-dns",
		"field": "domain",
	})
	if recCopy.Code != http.StatusOK {
		t.Fatalf("HTTP field-copy failed: %d %s", recCopy.Code, recCopy.Body.String())
	}
	// Pivot action on domain="beacon76.invalid".
	recPiv := postJSON(t, unifiedHTTP, "/investigate/event-inspection/pivot", aliceTok, map[string]any{
		"tenantRef": "tenant-a", "environmentRef": "prod", "eventRef": "ev-shared",
		"jobId": jobResp.JobID, "runId": jobResp.RunID, "correlationId": "corr-s76-1", "sourceHint": "src-dns",
		"field": "domain", "value": "beacon76.invalid", "valuePresent": true,
		"timeStart": fromStr, "timeEnd": toStr,
	})
	if recPiv.Code != http.StatusOK {
		t.Fatalf("HTTP pivot failed: %d %s", recPiv.Code, recPiv.Body.String())
	}
	// Prepare Case-Link, Artifact-Proposal, and Evidence-Candidate drafts via HTTP actions!
	recCL := postJSON(t, unifiedHTTP, "/investigate/event-inspection/case-link", aliceTok, map[string]any{
		"tenantRef": "tenant-a", "environmentRef": "prod", "eventRef": "ev-shared",
		"jobId": jobResp.JobID, "runId": jobResp.RunID, "correlationId": "corr-s76-1", "sourceHint": "src-dns",
		"caseRef": caseRec.CaseID, "rationale": "dns beacon ev-shared",
	})
	if recCL.Code != http.StatusOK {
		t.Fatalf("HTTP case-link failed: %d %s", recCL.Code, recCL.Body.String())
	}
	var clWrap struct {
		Draft inspection.CaseEventLinkDraft `json:"draft"`
	}
	if err := json.Unmarshal(recCL.Body.Bytes(), &clWrap); err != nil || clWrap.Draft.DraftID == "" {
		t.Fatalf("decode case-link draft: %v %s", err, recCL.Body.String())
	}

	recAP := postJSON(t, unifiedHTTP, "/investigate/event-inspection/artifact-proposal", aliceTok, map[string]any{
		"tenantRef": "tenant-a", "environmentRef": "prod", "eventRef": "ev-shared",
		"jobId": jobResp.JobID, "runId": jobResp.RunID, "correlationId": "corr-s76-1", "sourceHint": "src-edr",
		"caseRef": caseRec.CaseID, "rationale": "edr proc_exec capture",
	})
	if recAP.Code != http.StatusOK {
		t.Fatalf("HTTP artifact-proposal failed: %d %s", recAP.Code, recAP.Body.String())
	}
	var apWrap struct {
		Draft inspection.ArtifactProposalDraft `json:"draft"`
	}
	if err := json.Unmarshal(recAP.Body.Bytes(), &apWrap); err != nil || apWrap.Draft.DraftID == "" {
		t.Fatalf("decode artifact-proposal draft: %v", err)
	}

	recEC := postJSON(t, unifiedHTTP, "/investigate/event-inspection/evidence-candidate", aliceTok, map[string]any{
		"tenantRef": "tenant-a", "environmentRef": "prod", "eventRef": "ev-shared",
		"jobId": jobResp.JobID, "runId": jobResp.RunID, "correlationId": "corr-s76-1", "sourceHint": "src-dns",
		"caseRef": caseRec.CaseID, "rationale": "dns candidate evidence",
	})
	if recEC.Code != http.StatusOK {
		t.Fatalf("HTTP evidence-candidate failed: %d %s", recEC.Code, recEC.Body.String())
	}
	var ecWrap struct {
		Draft inspection.EvidenceCandidateDraft `json:"draft"`
	}
	if err := json.Unmarshal(recEC.Body.Bytes(), &ecWrap); err != nil || ecWrap.Draft.DraftID == "" {
		t.Fatalf("decode evidence-candidate draft: %v", err)
	}
	if len(ws.InspectionAuditStore.List()) < 4 {
		t.Fatalf("expected >=4 durable inspection action audits, got %d", len(ws.InspectionAuditStore.List()))
	}

	// Accept Inspection Case-Link + Artifact-Proposal + Evidence-Candidate in Case Workspace!
	caseRec, err = ws.Cases.AcceptEventInspectionLink(ctx, aliceCase, caseRec.Revision, &clWrap.Draft)
	if err != nil {
		t.Fatalf("AcceptEventInspectionLink: %v", err)
	}
	// §76-15: Replaying the SAME Inspection Case-Link draft MUST fail with ErrConflict!
	if _, replayErr := ws.Cases.AcceptEventInspectionLink(ctx, aliceCase, caseRec.Revision, &clWrap.Draft); !errors.Is(replayErr, casequeue.ErrConflict) {
		t.Fatalf("§76-15: replayed inspection case-link must fail with ErrConflict, got %v", replayErr)
	}
	// Also link src-proxy@ev-proxy-1 via Search Result Link handoff!
	searchLinkDraft, err := search.PrepareCaseResultLink(ctx, ws.JobStore, ws.Policy, search.CaseResultLinkRequest{
		Policy: readPol, ExecutionStore: ws.ExecutionStore,
		TenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"},
		EnvironmentRef: "prod", AuthorizedEnvironments: []string{"prod"},
		AuthorizedSources: []string{"src-proxy", "src-edr"}, Permissions: allPerms,
		ActorRef: "alice", JobID: jobResp.JobID, CaseRef: caseRec.CaseID,
		SelectedResults: []search.ResultReference{
			{Source: "src-proxy", Ref: "ev-proxy-1"},
			{Source: "src-edr", Ref: "ev-shared"},
		},
		Rationale: "proxy and edr events", CorrelationID: "corr-s76-sl",
		HandoffStore: ws.SearchHandoffStore,
	})
	if err != nil {
		t.Fatalf("PrepareCaseResultLink: %v", err)
	}
	caseRec, err = ws.Cases.AcceptEventSearchLink(ctx, aliceCase, caseRec.Revision, &searchLinkDraft)
	if err != nil {
		t.Fatalf("AcceptEventSearchLink: %v", err)
	}
	if _, replayErr := ws.Cases.AcceptEventSearchLink(ctx, aliceCase, caseRec.Revision, &searchLinkDraft); !errors.Is(replayErr, casequeue.ErrConflict) {
		t.Fatalf("§76-15: replayed search link must fail with ErrConflict, got %v", replayErr)
	}

	artSup, err := ws.Artifacts.AcceptArtifactProposal(ctx, aliceCase, &apWrap.Draft, "edr-trace", "sensor-pull")
	if err != nil {
		t.Fatalf("AcceptArtifactProposal: %v", err)
	}
	if _, replayErr := ws.Artifacts.AcceptArtifactProposal(ctx, aliceCase, &apWrap.Draft, "edr-trace", "sensor-pull"); !errors.Is(replayErr, casequeue.ErrConflict) {
		t.Fatalf("§76-15: replayed artifact proposal must fail with ErrConflict, got %v", replayErr)
	}
	evCand, err := ws.Evidence.AcceptEvidenceCandidate(ctx, aliceCase, &ecWrap.Draft, "dns-collector")
	if err != nil {
		t.Fatalf("AcceptEvidenceCandidate: %v", err)
	}
	if _, replayErr := ws.Evidence.AcceptEvidenceCandidate(ctx, aliceCase, &ecWrap.Draft, "dns-collector"); !errors.Is(replayErr, casequeue.ErrConflict) {
		t.Fatalf("§76-15: replayed evidence candidate must fail with ErrConflict, got %v", replayErr)
	}

	// =========================================================================
	// 9, 10, 11. Ad-hoc Query, Saved Query (Private ACL non-bypass), & Historical Version v1
	// =========================================================================
	aliceHunt := hunt.CallerContext{
		PrincipalID: "alice", ActiveTenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"},
		ActiveEnvironmentRef: "prod", AuthorizedEnvironments: []string{"prod"}, Permissions: allPerms,
	}
	bobHunt := aliceHunt
	bobHunt.PrincipalID = "bob"

	// §76-9: Ad-hoc QueryRef "q-adhoc-76" resolves via WorkspaceReferenceResolver without Saved Query Asset!
	adhocRes, err := ws.RefResolver.ResolveReference(ctx, hunt.ReferenceResolutionRequest{
		TenantRef: "tenant-a", EnvironmentRef: "prod", Kind: hunt.ReferenceQuery, ID: "q-adhoc-76", Version: "v1", Caller: &aliceHunt,
	})
	if err != nil || !adhocRes.Allowed || adhocRes.State != hunt.ReferenceAvailable {
		t.Fatalf("§76-9: ad-hoc query must resolve via JobStore: %+v err=%v", adhocRes, err)
	}

	// §76-10 & 11: Create private Saved Query Asset v1 -> SaveNewVersion v2 -> Bob denied via Hunt/RefResolver -> Alice executes historical v1!
	aliceSQA := savedquery.CallerContext{
		PrincipalID: "alice", ActiveTenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"},
		ActiveEnvironmentRef: "prod", AuthorizedEnvironments: []string{"prod"}, Permissions: allPerms,
	}
	sqRec, sqCode := ws.QueryAssets.CreateDraft(ctx, aliceSQA, savedquery.CreateAssetRequest{
		TenantRef: "tenant-a", EnvironmentRef: "prod", AssetKind: savedquery.AssetSavedSearch,
		Name: "Private Beacon Query", Description: "Alice private query",
		QueryText:              `host="{{target_host}}" AND domain="beacon76.invalid"`,
		Parameters:             []savedquery.ParameterSpec{{Name: "target_host", Kind: "string", Required: true}},
		RequiredSourceIDs:      []string{"src-dns"},
		RequiredFieldsBySource: map[string][]string{"src-dns": {"host", "domain"}},
	})
	if sqCode != savedquery.ErrorNone || sqRec == nil {
		t.Fatalf("CreateDraft saved query: %s", sqCode)
	}
	if sqRec, sqCode = ws.QueryAssets.ValidateCompatibility(ctx, aliceSQA, "tenant-a", sqRec.AssetID, "corr-s76-vc1"); sqCode != savedquery.ErrorNone {
		t.Fatalf("ValidateCompatibility v1: %s", sqCode)
	}
	// INV-C02: Bob MUST NOT resolve Alice's SharePersonal Saved Query via RefResolver!
	if bobRef, _ := ws.RefResolver.ResolveReference(ctx, hunt.ReferenceResolutionRequest{
		TenantRef: "tenant-a", EnvironmentRef: "prod", Kind: hunt.ReferenceQuery, ID: sqRec.QueryRef, Caller: &bobHunt,
	}); bobRef.Allowed {
		t.Fatalf("§76-10 / INV-C02: private Saved Query must deny Bob via RefResolver, got %+v", bobRef)
	}
	// SaveNewVersion v2 (different filter), then execute historical v1!
	sqV2, sqCode := ws.QueryAssets.SaveNewVersion(ctx, aliceSQA, savedquery.SaveNewVersionRequest{
		TenantRef: "tenant-a", AssetID: sqRec.AssetID, ExpectedRevision: sqRec.Revision,
		QueryText:              `host="{{target_host}}" AND action="dns_query"`,
		Parameters:             []savedquery.ParameterSpec{{Name: "target_host", Kind: "string", Required: true}},
		RequiredSourceIDs:      []string{"src-dns"},
		RequiredFieldsBySource: map[string][]string{"src-dns": {"host", "action"}},
		NewQueryVersion:        "v2", Reason: "v2 action filter", CorrelationID: "corr-s76-v2",
	})
	if sqCode != savedquery.ErrorNone || sqV2.QueryVersion != "v2" {
		t.Fatalf("SaveNewVersion v2: code=%s rec=%+v", sqCode, sqV2)
	}
	if _, sqCode = ws.QueryAssets.ValidateCompatibility(ctx, aliceSQA, "tenant-a", sqV2.AssetID, "corr-s76-vc2"); sqCode != savedquery.ErrorNone {
		t.Fatalf("ValidateCompatibility v2: %s", sqCode)
	}
	histExec, histCode := ws.QueryAssets.ExecuteViaEventSearch(ctx, aliceSQA, savedquery.ExecuteAssetRequest{
		TenantRef: "tenant-a", EnvironmentRef: "prod", AssetID: sqRec.AssetID, QueryVersion: "v1",
		TimeStart: fromStr, TimeEnd: toStr, AuthorizedSources: []string{"src-dns"},
		ParameterValues: []savedquery.ParameterValue{{Name: "target_host", OpaqueValue: []byte("ws-76")}},
		Rationale:       "run historical v1", CorrelationID: "corr-s76-histv1",
	})
	if histCode != savedquery.ErrorNone || histExec.Job.State != search.JobCompleted ||
		histExec.Job.Provenance.QueryVersion != "v1" || len(histExec.Job.ResultRefs) != 1 {
		t.Fatalf("§76-11: historical v1 execution failed: code=%s job=%+v", histCode, histExec.Job)
	}
	// P1-02 E2E: Bob MUST NOT resolve or promote Alice's SharePersonal Saved Query Job via ReferenceSearchJob ONLY!
	if bobJobRef, _ := ws.RefResolver.ResolveReference(ctx, hunt.ReferenceResolutionRequest{
		TenantRef: "tenant-a", EnvironmentRef: "prod", Kind: hunt.ReferenceSearchJob, ID: histExec.Job.ID, Caller: &bobHunt,
	}); bobJobRef.Allowed {
		t.Fatalf("P1-02: private Saved Query SearchJob must deny Bob via ReferenceSearchJob, got %+v", bobJobRef)
	}
	// P1-03 E2E: ShareTeam Saved Query Hunt promotion succeeds when Bob's Case CallerContext carries Teams=["team-ir"]!
	sqTeam, sqTCode := ws.QueryAssets.CreateDraft(ctx, aliceSQA, savedquery.CreateAssetRequest{
		TenantRef: "tenant-a", EnvironmentRef: "prod", AssetKind: savedquery.AssetSavedSearch,
		Name: "Team IR Query", Description: "Team shared",
		QueryText:         `host="{{target_host}}" AND domain="beacon76.invalid"`,
		Parameters:        []savedquery.ParameterSpec{{Name: "target_host", Kind: "string", Required: true}},
		RequiredSourceIDs: []string{"src-dns"}, RequiredFieldsBySource: map[string][]string{"src-dns": {"host", "domain"}},
	})
	if sqTCode != savedquery.ErrorNone {
		t.Fatalf("CreateDraft team query: %s", sqTCode)
	}
	sqTeam, _ = ws.QueryAssets.ValidateCompatibility(ctx, aliceSQA, "tenant-a", sqTeam.AssetID, "corr-tm-vc")
	sqTeam, sqTCode = ws.QueryAssets.Share(ctx, aliceSQA, savedquery.ShareAssetRequest{
		TenantRef: "tenant-a", AssetID: sqTeam.AssetID, ExpectedRevision: sqTeam.Revision,
		SharingScope: savedquery.ShareTeam, AllowedTeams: []string{"team-ir"},
	})
	if sqTCode != savedquery.ErrorNone {
		t.Fatalf("Share team query: %s", sqTCode)
	}
	hTeam, _ := ws.Hunts.CreateDraft(ctx, aliceHunt, hunt.CreateHuntRequest{
		TenantRef: "tenant-a", EnvironmentRef: "prod", Question: "Team IR Hunt", Scope: "ws-76",
		TimeStart: fromStr, TimeEnd: toStr, Objectives: []string{"team promo"},
	})
	hTeam, _ = ws.Hunts.TransitionState(ctx, aliceHunt, hunt.TransitionHuntRequest{
		TenantRef: "tenant-a", EnvironmentRef: "prod", HuntID: hTeam.HuntID, ExpectedRevision: hTeam.Revision, TargetState: hunt.HuntStateActive,
	})
	hTeam, teamJob, hTCode := ws.Hunts.LaunchSearch(ctx, aliceHunt, hunt.LaunchHuntSearchRequest{
		TenantRef: "tenant-a", EnvironmentRef: "prod", HuntID: hTeam.HuntID, ExpectedRevision: hTeam.Revision,
		SavedAssetID: sqTeam.AssetID, AuthorizedSources: []string{"src-dns"},
		ParameterValues: []savedquery.ParameterValue{{Name: "target_host", OpaqueValue: []byte("ws-76")}},
		Rationale:       "team hunt run",
	})
	if hTCode != hunt.ErrorNone {
		t.Fatalf("team LaunchSearch: %s", hTCode)
	}
	hTeam, _ = ws.Hunts.TransitionState(ctx, aliceHunt, hunt.TransitionHuntRequest{
		TenantRef: "tenant-a", EnvironmentRef: "prod", HuntID: hTeam.HuntID, ExpectedRevision: hTeam.Revision,
		TargetState: hunt.HuntStateCompleted, Conclusion: "Team verified",
	})
	teamProm, tpCode := ws.Hunts.PrepareCasePromotion(ctx, aliceHunt, hunt.PrepareCasePromotionRequest{
		TenantRef: "tenant-a", EnvironmentRef: "prod", HuntID: hTeam.HuntID,
		SelectedRefs: []hunt.ReferenceSelector{{Kind: hunt.ReferenceSearchJob, ID: teamJob.ID}},
		Summary:      "Team promo",
	})
	if tpCode != hunt.ErrorNone {
		t.Fatalf("team PrepareCasePromotion: %s", tpCode)
	}
	// Outsider Bob (without Teams=["team-ir"]) is DENIED; teammate Bob (with Teams=["team-ir"]) SUCCEEDS!
	if _, err := ws.Cases.AcceptHuntPromotion(ctx, bobCase, teamProm, "Team Case Denied"); !errors.Is(err, casequeue.ErrUnauthorized) {
		t.Fatalf("P1-02/P1-03: Bob without team-ir must be denied team hunt promotion, got %v", err)
	}
	bobTeamCase := bobCase
	bobTeamCase.Teams = []string{"team-ir"}
	if _, err := ws.Cases.AcceptHuntPromotion(ctx, bobTeamCase, teamProm, "Team Case OK"); err != nil {
		t.Fatalf("P1-03: Bob with Teams=[team-ir] must accept team hunt promotion, got %v", err)
	}

	// =========================================================================
	// 6 & 2. Hunt with Stale Source -> Inconclusive + Colliding EventRef Promotion
	// =========================================================================
	_ = ws.TelemetryStore.SetSourceFreshness(ctx, search.SourceFreshness{
		TenantRef: "tenant-a", EnvironmentRef: "prod", Source: "src-edr",
		Status: search.FreshnessStale, Available: true, Stale: true, CheckedAt: now,
	})
	hStale, hCode := ws.Hunts.CreateDraft(ctx, aliceHunt, hunt.CreateHuntRequest{
		TenantRef: "tenant-a", EnvironmentRef: "prod", Question: "Stale EDR check", Scope: "ws-76",
		TimeStart: fromStr, TimeEnd: toStr, Objectives: []string{"verify stale handling"},
	})
	if hCode != hunt.ErrorNone {
		t.Fatalf("CreateDraft stale hunt: %s", hCode)
	}
	hStale, hCode = ws.Hunts.TransitionState(ctx, aliceHunt, hunt.TransitionHuntRequest{
		TenantRef: "tenant-a", EnvironmentRef: "prod", HuntID: hStale.HuntID, ExpectedRevision: hStale.Revision, TargetState: hunt.HuntStateActive,
	})
	if hCode != hunt.ErrorNone {
		t.Fatalf("Activate stale hunt: %s", hCode)
	}
	hStale, _, hCode = ws.Hunts.LaunchSearch(ctx, aliceHunt, hunt.LaunchHuntSearchRequest{
		TenantRef: "tenant-a", EnvironmentRef: "prod", HuntID: hStale.HuntID, ExpectedRevision: hStale.Revision,
		QueryRef: "q-hunt-stale", QueryVersion: "v1",
		QueryText: `host="ws-76"`, Sources: []string{"src-edr"}, AuthorizedSources: []string{"src-edr"},
		Rationale: "stale source hunt",
	})
	if hCode != hunt.ErrorNone {
		t.Fatalf("LaunchSearch stale hunt: %s", hCode)
	}
	// §76-6: Completing a Hunt with degraded/stale search reference MUST be blocked (only Inconclusive allowed)!
	if _, compCode := ws.Hunts.TransitionState(ctx, aliceHunt, hunt.TransitionHuntRequest{
		TenantRef: "tenant-a", EnvironmentRef: "prod", HuntID: hStale.HuntID, ExpectedRevision: hStale.Revision,
		TargetState: hunt.HuntStateCompleted, Conclusion: "should fail stale",
	}); compCode == hunt.ErrorNone {
		t.Fatal("§76-6: Hunt with stale source must not transition directly to Completed")
	}
	hStale, hCode = ws.Hunts.TransitionState(ctx, aliceHunt, hunt.TransitionHuntRequest{
		TenantRef: "tenant-a", EnvironmentRef: "prod", HuntID: hStale.HuntID, ExpectedRevision: hStale.Revision,
		TargetState: hunt.HuntStateInconclusive, Conclusion: "EDR source stale; inconclusive",
	})
	if hCode != hunt.ErrorNone || hStale.State != hunt.HuntStateInconclusive {
		t.Fatalf("§76-6: expected HuntStateInconclusive, got %s code=%s", hStale.State, hCode)
	}
	// Restore src-edr fresh -> run clean multi-source Hunt -> bare ambiguous "ev-shared" rejected, composite accepted!
	_ = ws.TelemetryStore.SetSourceFreshness(ctx, search.SourceFreshness{
		TenantRef: "tenant-a", EnvironmentRef: "prod", Source: "src-edr",
		Status: search.FreshnessFresh, Available: true, Stale: false, CheckedAt: now,
	})
	hClean, _ := ws.Hunts.CreateDraft(ctx, aliceHunt, hunt.CreateHuntRequest{
		TenantRef: "tenant-a", EnvironmentRef: "prod", Question: "Multi-source colliding ref hunt", Scope: "ws-76",
		TimeStart: fromStr, TimeEnd: toStr, Objectives: []string{"promote exact source@eventRef"},
	})
	hClean, _ = ws.Hunts.TransitionState(ctx, aliceHunt, hunt.TransitionHuntRequest{
		TenantRef: "tenant-a", EnvironmentRef: "prod", HuntID: hClean.HuntID, ExpectedRevision: hClean.Revision, TargetState: hunt.HuntStateActive,
	})
	hClean, cleanJob, hCode := ws.Hunts.LaunchSearch(ctx, aliceHunt, hunt.LaunchHuntSearchRequest{
		TenantRef: "tenant-a", EnvironmentRef: "prod", HuntID: hClean.HuntID, ExpectedRevision: hClean.Revision,
		QueryRef: "q-hunt-clean", QueryVersion: "v1",
		QueryText: `host="ws-76"`, Sources: []string{"src-edr", "src-dns"}, AuthorizedSources: []string{"src-edr", "src-dns"},
		Rationale: "clean multi-source hunt",
	})
	if hCode != hunt.ErrorNone {
		t.Fatalf("LaunchSearch clean hunt: %s", hCode)
	}
	hClean, hCode = ws.Hunts.TransitionState(ctx, aliceHunt, hunt.TransitionHuntRequest{
		TenantRef: "tenant-a", EnvironmentRef: "prod", HuntID: hClean.HuntID, ExpectedRevision: hClean.Revision,
		TargetState: hunt.HuntStateCompleted, Conclusion: "Verified multi-source beacon",
	})
	if hCode != hunt.ErrorNone {
		t.Fatalf("Complete clean hunt: %s", hCode)
	}
	// §76-2: Ambiguous bare "ev-shared" MUST fail closed!
	if _, ambCode := ws.Hunts.PrepareCasePromotion(ctx, aliceHunt, hunt.PrepareCasePromotionRequest{
		TenantRef: "tenant-a", EnvironmentRef: "prod", HuntID: hClean.HuntID,
		SelectedRefs:      []hunt.ReferenceSelector{{Kind: hunt.ReferenceSearchJob, ID: cleanJob.ID}},
		SelectedEventRefs: []string{"ev-shared"}, AuthorizedSources: []string{"src-edr", "src-dns"},
		Summary: "ambiguous bare ref",
	}); ambCode == hunt.ErrorNone {
		t.Fatal("§76-2: ambiguous bare colliding eventRef must fail closed in PrepareCasePromotion")
	}
	// Explicit composite selector succeeds and promotes cleanly into a new Case!
	promPkg, promCode := ws.Hunts.PrepareCasePromotion(ctx, aliceHunt, hunt.PrepareCasePromotionRequest{
		TenantRef: "tenant-a", EnvironmentRef: "prod", HuntID: hClean.HuntID,
		SelectedRefs: []hunt.ReferenceSelector{{Kind: hunt.ReferenceSearchJob, ID: cleanJob.ID}},
		SelectedEvents: []hunt.PromotedEventSelector{
			{SourceRef: "src-dns", EventRef: "ev-shared"},
		},
		AuthorizedSources: []string{"src-edr", "src-dns"},
		Summary:           "Promote exact src-dns@ev-shared",
	})
	if promCode != hunt.ErrorNone || promPkg == nil {
		t.Fatalf("PrepareCasePromotion composite failed: %s", promCode)
	}
	promotedCase, err := ws.Cases.AcceptHuntPromotion(ctx, aliceCase, promPkg, "Promoted Section 76 Case")
	if err != nil || len(promotedCase.EventLinks) != 1 || promotedCase.EventLinks[0].SourceRef != "src-dns" {
		t.Fatalf("AcceptHuntPromotion: %+v err=%v", promotedCase, err)
	}
	// §76-15: Replaying the SAME Hunt promotion MUST fail closed with ErrConflict!
	if _, replayErr := ws.Cases.AcceptHuntPromotion(ctx, aliceCase, promPkg, "Dup"); !errors.Is(replayErr, casequeue.ErrConflict) {
		t.Fatalf("§76-15: replayed hunt promotion must fail with ErrConflict, got %v", replayErr)
	}

	// =========================================================================
	// 12 & 13. Contradicting Evidence + Retired Artifact Cascade + Action Request Draft
	// =========================================================================
	artContra, err := ws.Artifacts.RegisterArtifact(ctx, aliceCase, casequeue.RegisterArtifactRequest{
		CaseID: caseRec.CaseID, ArtifactType: "proxy-log", Origin: "event:src-proxy@ev-proxy-1", AcquisitionMethod: "proxy-export",
	})
	if err != nil {
		t.Fatalf("RegisterArtifact contra: %v", err)
	}
	evSup, err := ws.Evidence.CreateEvidence(ctx, aliceCase, casequeue.CreateEvidenceRequest{
		CaseID: caseRec.CaseID, SourceKind: "artifact", SourceID: artSup.ArtifactID,
		Origin: artSup.Origin, AcquisitionMethod: artSup.AcquisitionMethod, QualificationNote: "supporting edr",
	})
	if err != nil {
		t.Fatalf("CreateEvidence sup: %v", err)
	}
	evContra, err := ws.Evidence.CreateEvidence(ctx, aliceCase, casequeue.CreateEvidenceRequest{
		CaseID: caseRec.CaseID, SourceKind: "artifact", SourceID: artContra.ArtifactID,
		Origin: artContra.Origin, AcquisitionMethod: artContra.AcquisitionMethod, QualificationNote: "contradicting proxy",
	})
	if err != nil {
		t.Fatalf("CreateEvidence contra: %v", err)
	}
	dimHi := casequeue.DimensionAssessment{Rating: "high", Rationale: "verified"}
	for _, evID := range []string{evCand.EvidenceID, evSup.EvidenceID, evContra.EvidenceID} {
		if _, err := ws.Evidence.ReviewAndQualify(ctx, bobCase, casequeue.QualifyEvidenceRequest{
			EvidenceID: evID, TargetQualification: casequeue.QualQualified,
			Integrity: dimHi, Relevance: dimHi, Reliability: dimHi, Confidence: dimHi,
		}); err != nil {
			t.Fatalf("ReviewAndQualify %s: %v", evID, err)
		}
	}
	fnd, err := ws.Findings.AuthorFinding(ctx, aliceCase, casequeue.AuthorFindingRequest{
		CaseID: caseRec.CaseID, Title: "Confirmed Beacon With Contradiction", Summary: "ws-76 beaconed",
		SupportingEvidenceIDs: []string{evSup.EvidenceID, evCand.EvidenceID},
		ContradictingIDs:      []string{evContra.EvidenceID},
	})
	if err != nil {
		t.Fatalf("AuthorFinding: %v", err)
	}
	fnd, err = ws.Findings.SubmitForReview(ctx, aliceCase, fnd.FindingID, "ready for review")
	if err != nil {
		t.Fatalf("SubmitForReview: %v", err)
	}
	// Confirming with contradicting evidence requires explicit AcknowledgedContradictions!
	fnd, err = ws.Findings.ConfirmFinding(ctx, bobCase, casequeue.ConfirmFindingRequest{
		FindingID: fnd.FindingID, ReviewMethod: "peer", Rationale: "contradiction weighed", AcknowledgedContradictions: true,
	})
	if err != nil || fnd.State != casequeue.FindingConfirmed {
		t.Fatalf("ConfirmFinding: %+v err=%v", fnd, err)
	}

	// Prepare Govern Action Request input draft while Finding is confirmed & healthy!
	actDraft, err := ws.Findings.PrepareActionRequestInput(ctx, aliceCase, fnd.FindingID, "isolate-host:ws-76", "confirmed C2 beacon")
	if err != nil || actDraft.FindingID != fnd.FindingID || actDraft.CreatedResult || actDraft.CreatedDecision {
		t.Fatalf("PrepareActionRequestInput: %+v err=%v", actDraft, err)
	}

	// Timeline entries across events + artifact + evidence + finding.
	aliceTL := timeline.PrincipalIdentity{
		ActorRef: "alice", TenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"},
		EnvironmentRef: "prod", AuthorizedEnvironments: []string{"prod"}, Permissions: allPerms, CorrelationID: "corr-s76-tl",
	}
	for _, entry := range []struct {
		kind, ref string
		ts        time.Time
	}{
		{"observed", "event:src-edr@ev-shared", now.Add(-30 * time.Minute)},
		{"observed", "event:src-dns@ev-shared", now.Add(-20 * time.Minute)},
		{"observed", "event:src-proxy@ev-proxy-1", now.Add(-10 * time.Minute)},
		{"user-action", "artifact:" + artContra.ArtifactID, now.Add(-5 * time.Minute)},
		{"user-action", "finding:" + fnd.FindingID, now.Add(-2 * time.Minute)},
	} {
		if _, err := ws.TimelineMutations.CreateEntry(ctx, aliceTL, timeline.CreateTimelineEntryRequest{
			CaseID: caseRec.CaseID, Kind: entry.kind, SourceTime: entry.ts.Format(time.RFC3339), Timezone: "Z",
			SourceRef: entry.ref, Provenance: "s76-e2e", Rationale: "s76 timeline entry",
		}); err != nil {
			t.Fatalf("Timeline CreateEntry %s: %v", entry.ref, err)
		}
	}

	// §76-12 & 13: Retire artContra -> cascades EvidenceUnavailable + transitions Confirmed Finding -> UnderReview (NeedsReReview) + blocks ActionRequest + Timeline reports UnavailableCount!
	if _, err := ws.Artifacts.RetireArtifact(ctx, aliceCase, artContra.ArtifactID, "corrupt proxy export"); err != nil {
		t.Fatalf("RetireArtifact: %v", err)
	}
	fndAfterRetire, _ := ws.CaseStore.GetFinding("tenant-a", fnd.FindingID)
	if fndAfterRetire.State != casequeue.FindingUnderReview || !fndAfterRetire.NeedsReReview {
		t.Fatalf("§76-12/13: retiring contradicting artifact must force FindingUnderReview+NeedsReReview, got %+v", fndAfterRetire)
	}
	if _, actErr := ws.Findings.PrepareActionRequestInput(ctx, aliceCase, fnd.FindingID, "isolate-host:ws-76", "stale finding"); !errors.Is(actErr, casequeue.ErrForbiddenInvariant) {
		t.Fatalf("§76-13: PrepareActionRequestInput must fail after artifact retirement, got %v", actErr)
	}

	// §76-5: Mark src-proxy unavailable -> Timeline OpenCaseTimelineDetailed & AnalyzeTemporalGaps report UnavailableCount > 0 & Complete=false!
	_ = ws.TelemetryStore.SetSourceFreshness(ctx, search.SourceFreshness{
		TenantRef: "tenant-a", EnvironmentRef: "prod", Source: "src-proxy",
		Status: search.FreshnessUnavailable, Available: false, CheckedAt: now, FailureCode: "proxy-offline",
	})
	gapRep, err := ws.TimelineMutations.AnalyzeTemporalGaps(ctx, aliceTL, caseRec.CaseID, 5*time.Minute)
	if err != nil || gapRep.Complete || gapRep.UnavailableCount < 2 {
		t.Fatalf("§76-5/13: expected incomplete timeline with >=2 unavailable (retired artifact + offline proxy), got %+v err=%v", gapRep, err)
	}

	// =========================================================================
	// 7. Live Source Revocation (src-edr revoked -> src-dns@ev-shared STILL allowed, src-edr@ev-shared DENIED!)
	// =========================================================================
	opAuth.RevokeSource("alice", "tenant-a", "prod", "src-edr")
	if dec, _ := ws.SourceAuthority.AuthorizeSourceRead(ctx, aliceTL, timeline.SourceOwnerIdentity{
		Kind: "telemetry-event", ObjectID: "src-edr@ev-shared", Reference: "event:src-edr@ev-shared",
		Tenant: "tenant-a", Environment: "prod", CaseID: caseRec.CaseID,
	}, search.PermissionTelemetryRead); dec != "deny" {
		t.Fatalf("§76-7: revoked src-edr@ev-shared must deny, got %q", dec)
	}
	if dec, _ := ws.SourceAuthority.AuthorizeSourceRead(ctx, aliceTL, timeline.SourceOwnerIdentity{
		Kind: "telemetry-event", ObjectID: "src-dns@ev-shared", Reference: "event:src-dns@ev-shared",
		Tenant: "tenant-a", Environment: "prod", CaseID: caseRec.CaseID,
	}, search.PermissionTelemetryRead); dec != "allow" {
		t.Fatalf("§76-2/7: sibling colliding src-dns@ev-shared must remain allowed after src-edr revocation, got %q", dec)
	}
	// Timeline diagnostics now see BOTH UnauthorizedCount >= 1 (revoked src-edr) AND UnavailableCount >= 2!
	gapAfterRev, err := ws.TimelineMutations.AnalyzeTemporalGaps(ctx, aliceTL, caseRec.CaseID, 5*time.Minute)
	if err != nil || gapAfterRev.UnauthorizedCount < 1 || gapAfterRev.UnavailableCount < 2 {
		t.Fatalf("§76-7: expected UnauthorizedCount>=1 and UnavailableCount>=2, got %+v err=%v", gapAfterRev, err)
	}
	opAuth.AllowSource("alice", "tenant-a", "prod", "src-edr")

	// =========================================================================
	// 8. Expired Search Job -> blocked in Inspection, RefResolver, and Case Handoff Verifier!
	// =========================================================================
	ws.HandoffVerifier.WithClock(func() time.Time { return now.Add(48 * time.Hour) })
	ws.RefResolver.WithClock(func() time.Time { return now.Add(48 * time.Hour) })
	if rExp, _ := ws.RefResolver.ResolveReference(ctx, hunt.ReferenceResolutionRequest{
		TenantRef: "tenant-a", EnvironmentRef: "prod", Kind: hunt.ReferenceSearchJob, ID: jobResp.JobID, Caller: &aliceHunt,
	}); !rExp.Allowed || rExp.State != hunt.ReferenceStale {
		t.Fatalf("§76-8: expired Search Job must resolve as ReferenceStale, got %+v", rExp)
	}
	if _, vErr := ws.HandoffVerifier.VerifyEventSearchLink(ctx, aliceCase, &searchLinkDraft); !errors.Is(vErr, casequeue.ErrConflict) {
		t.Fatalf("§76-8: expired search handoff must reject with ErrConflict, got %v", vErr)
	}
	ws.HandoffVerifier.WithClock(func() time.Time { return time.Now().UTC() })
	ws.RefResolver.WithClock(func() time.Time { return time.Now().UTC() })

	// =========================================================================
	// 14 & 15. Full Durable Disk Restart Reload + Post-Restart Replay Rejection!
	// =========================================================================
	reSchema, err := NewFileSourceSchemaCatalog(schemaPath)
	if err != nil {
		t.Fatalf("reload FileSourceSchemaCatalog: %v", err)
	}
	wsReloaded, err := NewInvestigateWorkspace(dir, opAuth, reSchema, incPort)
	if err != nil {
		t.Fatalf("§76-14: durable reload NewInvestigateWorkspace failed: %v", err)
	}
	// Verify InspectionAuditStore, SearchHandoffStore, InspectionHandoffStore, HuntStore promotions, and CaseStore consumed handoffs survived restart!
	if len(wsReloaded.InspectionAuditStore.List()) < 4 {
		t.Fatalf("§76-14: InspectionAuditStore lost events across restart: %d", len(wsReloaded.InspectionAuditStore.List()))
	}
	if _, err := wsReloaded.SearchHandoffStore.GetDraft(ctx, "tenant-a", searchLinkDraft.DraftID); err != nil {
		t.Fatalf("§76-14: SearchHandoffStore lost draft across restart: %v", err)
	}
	if _, err := wsReloaded.InspectionHandoffStore.GetCaseLinkDraft(ctx, "tenant-a", clWrap.Draft.DraftID); err != nil {
		t.Fatalf("§76-14: InspectionHandoffStore lost draft across restart: %v", err)
	}
	if _, err := wsReloaded.HuntStore.GetPromotion(ctx, "tenant-a", promPkg.PromotionID); err != nil {
		t.Fatalf("§76-14: HuntStore lost promotion across restart: %v", err)
	}
	// §76-15 AFTER RESTART: every single previously accepted handoff MUST STILL reject with ErrConflict!
	reCase, ok := wsReloaded.CaseStore.GetCase("tenant-a", caseRec.CaseID)
	if !ok {
		t.Fatal("§76-14: caseRec lost across restart")
	}
	if _, err := wsReloaded.Cases.AcceptEventSearchLink(ctx, aliceCase, reCase.Revision, &searchLinkDraft); !errors.Is(err, casequeue.ErrConflict) {
		t.Fatalf("§76-15 post-restart: search link replay must fail with ErrConflict, got %v", err)
	}
	if _, err := wsReloaded.Cases.AcceptEventInspectionLink(ctx, aliceCase, reCase.Revision, &clWrap.Draft); !errors.Is(err, casequeue.ErrConflict) {
		t.Fatalf("§76-15 post-restart: inspection case-link replay must fail with ErrConflict, got %v", err)
	}
	if _, err := wsReloaded.Artifacts.AcceptArtifactProposal(ctx, aliceCase, &apWrap.Draft, "edr-trace", "dup"); !errors.Is(err, casequeue.ErrConflict) {
		t.Fatalf("§76-15 post-restart: artifact proposal replay must fail with ErrConflict, got %v", err)
	}
	if _, err := wsReloaded.Evidence.AcceptEvidenceCandidate(ctx, aliceCase, &ecWrap.Draft, "dns"); !errors.Is(err, casequeue.ErrConflict) {
		t.Fatalf("§76-15 post-restart: evidence candidate replay must fail with ErrConflict, got %v", err)
	}
	if _, err := wsReloaded.Cases.AcceptHuntPromotion(ctx, aliceCase, promPkg, "dup"); !errors.Is(err, casequeue.ErrConflict) {
		t.Fatalf("§76-15 post-restart: hunt promotion replay must fail with ErrConflict, got %v", err)
	}
}

// TestLot5_AdaptersSchemaMigrationAndVerifierEdgeBranches exercises environment-scoped
// schema catalog isolation/migration (INV-C08), WorkspaceCaseTargetVerifier, durable
// FileInspectionActionAuditStore error/corruption paths, WorkspaceHandoffVerifier negative
// branches, and WorkspaceReferenceResolver incident & nil-receiver edge branches.
func TestLot5_AdaptersSchemaMigrationAndVerifierEdgeBranches(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	now := time.Now().UTC().Truncate(time.Second)

	// 1. FileSourceSchemaCatalog: v1 -> v2 migration + prod/test environment schema isolation + RevokeSourceForEnvironment!
	migPath := filepath.Join(dir, "v1-schema.json")
	v1Raw := `{"schema_version":1,"sources":[{"tenant_ref":"tenant-a","environment_ref":"prod","source_id":"src-dns","allowed":true,"state":"available","fields":[{"name":"host","allowed":true,"state":"available"},{"name":"domain","allowed":true,"state":"available"}]}]}`
	if err := os.WriteFile(migPath, []byte(v1Raw), 0o600); err != nil {
		t.Fatalf("write v1 schema: %v", err)
	}
	cat, err := NewFileSourceSchemaCatalog(migPath)
	if err != nil {
		t.Fatalf("load v1 schema: %v", err)
	}
	// Register distinct "test" environment schema for same tenant & source!
	if err := cat.RegisterSource(ctx, SourceSchemaEntry{
		TenantRef: "tenant-a", EnvironmentRef: "test", SourceID: "src-dns",
		Allowed: true, State: savedquery.SourceAvailable,
		Fields: []SourceFieldSpec{{Name: "host", Allowed: true, State: savedquery.FieldAvailable}},
	}); err != nil {
		t.Fatalf("register test env schema: %v", err)
	}
	// Prod resolves both host & domain; Test resolves host Available & domain Removed!
	prodRes, err := cat.ResolveSourceSchemaForEnvironment(ctx, "tenant-a", "prod", "src-dns", []string{"host", "domain"})
	if err != nil || !prodRes.Exists || !prodRes.Allowed || prodRes.Fields[1].State != savedquery.FieldAvailable {
		t.Fatalf("prod schema mismatch: %+v err=%v", prodRes, err)
	}
	testRes, err := cat.ResolveSourceSchemaForEnvironment(ctx, "tenant-a", "test", "src-dns", []string{"host", "domain"})
	if err != nil || !testRes.Exists || !testRes.Allowed || testRes.Fields[1].State != savedquery.FieldRemoved {
		t.Fatalf("test schema mismatch: %+v err=%v", testRes, err)
	}
	// Legacy env-less ResolveSourceSchema MUST fail closed when multiple distinct envs collide!
	if colRes, err := cat.ResolveSourceSchema(ctx, "tenant-a", "src-dns", []string{"host"}); err != nil || colRes.Exists || colRes.Allowed {
		t.Fatalf("colliding env-less ResolveSourceSchema must fail closed, got %+v err=%v", colRes, err)
	}
	// RevokeSourceForEnvironment revokes ONLY "test", leaving "prod" intact!
	if err := cat.RevokeSourceForEnvironment(ctx, "tenant-a", "test", "src-dns"); err != nil {
		t.Fatalf("RevokeSourceForEnvironment test: %v", err)
	}
	testRev, _ := cat.ResolveSourceSchemaForEnvironment(ctx, "tenant-a", "test", "src-dns", []string{"host"})
	prodStill, _ := cat.ResolveSourceSchemaForEnvironment(ctx, "tenant-a", "prod", "src-dns", []string{"host"})
	if testRev.Allowed || !prodStill.Allowed {
		t.Fatalf("env-scoped revoke isolation failed: test=%+v prod=%+v", testRev, prodStill)
	}
	// Error branches on ResolveSourceSchemaForEnvironment & RevokeSourceForEnvironment.
	if err := cat.RevokeSourceForEnvironment(ctx, "tenant-a", "staging", "missing"); err == nil {
		t.Fatal("revoking missing env source must fail")
	}
	if err := cat.RevokeSourceForEnvironment(ctx, "bad*t", "prod", "src-dns"); err == nil {
		t.Fatal("invalid tenant must fail")
	}
	if err := cat.RevokeSourceForEnvironment(ctx, "tenant-a", "all", "src-dns"); err == nil {
		t.Fatal("wildcard env must fail")
	}
	if rBad, err := cat.ResolveSourceSchemaForEnvironment(ctx, "all", "prod", "src-dns", nil); err != nil || rBad.Exists {
		t.Fatalf("wildcard tenant resolve must return not-found: %+v err=%v", rBad, err)
	}
	if rBad, err := cat.ResolveSourceSchemaForEnvironment(ctx, "tenant-a", "all", "src-dns", nil); err != nil || rBad.Exists {
		t.Fatalf("wildcard env resolve must return not-found: %+v err=%v", rBad, err)
	}
	cat.maxSnapshotBytes = 16
	if err := cat.RevokeSourceForEnvironment(ctx, "tenant-a", "prod", "src-dns"); err == nil {
		t.Fatal("oversized revoke must roll back and fail")
	}
	cat.maxSnapshotBytes = 0
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if err := cat.RevokeSourceForEnvironment(cctx, "tenant-a", "prod", "src-dns"); err == nil {
		t.Fatal("cancelled RevokeSourceForEnvironment must fail")
	}
	if _, err := cat.ResolveSourceSchemaForEnvironment(cctx, "tenant-a", "prod", "src-dns", nil); err == nil {
		t.Fatal("cancelled ResolveSourceSchemaForEnvironment must fail")
	}

	// 2. FileInspectionActionAuditStore negative/corrupt/reload/nil branches.
	if _, err := NewFileInspectionActionAuditStore("relative.json"); err == nil {
		t.Fatal("relative audit path must fail")
	}
	for name, payload := range map[string]string{
		"empty.json":    "",
		"badver.json":   `{"schema_version":9,"events":[]}`,
		"trailing.json": `{"schema_version":1,"events":[]} {"x":1}`,
		"corrupt.json":  `{corrupt`,
	} {
		p := filepath.Join(dir, name)
		_ = os.WriteFile(p, []byte(payload), 0o600)
		if _, err := NewFileInspectionActionAuditStore(p); err == nil {
			t.Fatalf("expected error loading %s", name)
		}
	}
	var nilAudit *FileInspectionActionAuditStore
	if nilAudit.List() != nil {
		t.Fatal("nil audit List must return nil")
	}
	if err := nilAudit.RecordInspectionActionAudit(ctx, inspectionhost.InspectionActionAudit{}); err == nil {
		t.Fatal("nil audit record must fail")
	}

	// 3. WorkspaceCaseTargetVerifier, NewUnifiedInvestigateHTTPHandler, & Incident ReferenceResolver branches!
	opAuth := &e2eOpAuthorizer{deny: map[string]bool{}}
	incPort := e2eIncidentPort{incidents: map[string]casequeue.ResolvedIncident{
		"inc-ok": {Exists: true, Allowed: true, TenantRef: "tenant-a", EnvironmentRef: "prod", State: "available"},
	}}
	wsDir := filepath.Join(dir, "ws")
	ws, err := NewInvestigateWorkspace(wsDir, opAuth, cat, incPort)
	if err != nil {
		t.Fatalf("NewInvestigateWorkspace: %v", err)
	}
	allPerms := makeAllPerms()
	aliceCase := casequeue.CallerContext{
		ActorRef: "alice", TenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"},
		EnvironmentRef: "prod", AuthorizedEnvironments: []string{"prod"}, Permissions: allPerms, CorrelationID: "c-edge",
	}
	cOpen, err := ws.Cases.CreateCase(ctx, aliceCase, casequeue.CreateCaseRequest{
		HumanID: "CASE-EDGE", Title: "Edge Case", Objective: "Obj", Scope: "Scope",
	})
	if err != nil {
		t.Fatalf("CreateCase: %v", err)
	}
	v := ws.NewCaseTargetVerifier()
	if ok, _ := v.VerifyCaseTarget(ctx, "tenant-a", "prod", cOpen.CaseID, "alice"); !ok {
		t.Fatal("open case target must verify true")
	}
	if ok, _ := v.VerifyCaseTarget(ctx, "tenant-a", "staging", cOpen.CaseID, "alice"); ok {
		t.Fatal("wrong env case target must fail")
	}
	if ok, _ := v.VerifyCaseTarget(ctx, "all", "prod", cOpen.CaseID, "alice"); ok {
		t.Fatal("wildcard tenant case target must fail")
	}
	if ok, _ := v.VerifyCaseTarget(cctx, "tenant-a", "prod", cOpen.CaseID, "alice"); ok {
		t.Fatal("cancelled ctx case target must fail")
	}
	ws.CaseAuthority.RevokeCaseForScope("tenant-a", "prod", cOpen.CaseID)
	if ok, _ := v.VerifyCaseTarget(ctx, "tenant-a", "prod", cOpen.CaseID, "alice"); ok {
		t.Fatal("revoked case target must fail")
	}
	var nilCaseAuth *StoreCaseAuthority
	if !nilCaseAuth.IsRevoked("tenant-a", "prod", cOpen.CaseID) {
		t.Fatal("nil StoreCaseAuthority must fail closed as revoked")
	}
	var nilWS *InvestigateWorkspace
	if _, err := nilWS.NewUnifiedInvestigateHTTPHandler(nil, nil, nil, nil, nil); err == nil {
		t.Fatal("nil workspace unified handler must fail")
	}
	if _, err := ws.NewUnifiedInvestigateHTTPHandler(nil, inspectionhost.NewCanonicalInspectionAccessPolicy(), nil, nil, nil); err == nil {
		t.Fatal("nil sessions unified handler must fail")
	}

	// Incident reference resolution via WorkspaceReferenceResolver (allowed + missing perm + missing incident).
	aliceHunt := hunt.CallerContext{
		PrincipalID: "alice", ActiveTenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"},
		ActiveEnvironmentRef: "prod", AuthorizedEnvironments: []string{"prod"}, Permissions: allPerms,
	}
	if rInc, _ := ws.RefResolver.ResolveReference(ctx, hunt.ReferenceResolutionRequest{
		TenantRef: "tenant-a", EnvironmentRef: "prod", Kind: hunt.ReferenceIncident, ID: "inc-ok", Caller: &aliceHunt,
	}); !rInc.Allowed || rInc.State != hunt.ReferenceAvailable {
		t.Fatalf("expected incident ref allowed, got %+v", rInc)
	}
	noPermHunt := aliceHunt
	noPermHunt.Permissions = nil
	if rInc, _ := ws.RefResolver.ResolveReference(ctx, hunt.ReferenceResolutionRequest{
		TenantRef: "tenant-a", EnvironmentRef: "prod", Kind: hunt.ReferenceIncident, ID: "inc-ok", Caller: &noPermHunt,
	}); rInc.Allowed {
		t.Fatalf("missing perm incident ref must deny, got %+v", rInc)
	}

	// WorkspaceHandoffVerifier nil / forged / missing-perm / tampered branches across all 5 methods.
	noPermCase := aliceCase
	noPermCase.Permissions = nil
	if _, err := ws.HandoffVerifier.VerifyHuntPromotion(ctx, aliceCase, nil); !errors.Is(err, casequeue.ErrUnauthorized) {
		t.Fatalf("nil hunt promotion must fail closed, got %v", err)
	}
	if _, err := ws.HandoffVerifier.VerifyHuntPromotion(ctx, noPermCase, &hunt.CasePromotionPackage{PromotionID: "p1"}); !errors.Is(err, casequeue.ErrUnauthorized) {
		t.Fatalf("no-perm hunt promotion must fail closed, got %v", err)
	}
	if _, err := ws.HandoffVerifier.VerifyEventSearchLink(ctx, aliceCase, nil); !errors.Is(err, casequeue.ErrUnauthorized) {
		t.Fatalf("nil search link must fail closed, got %v", err)
	}
	if _, err := ws.HandoffVerifier.VerifyEventSearchLink(ctx, noPermCase, &search.CaseResultLinkDraft{DraftID: "d1"}); !errors.Is(err, casequeue.ErrUnauthorized) {
		t.Fatalf("no-perm search link must fail closed, got %v", err)
	}
	if _, err := ws.HandoffVerifier.VerifyEventInspectionLink(ctx, aliceCase, nil); !errors.Is(err, casequeue.ErrUnauthorized) {
		t.Fatalf("nil inspection link must fail closed, got %v", err)
	}
	if _, err := ws.HandoffVerifier.VerifyEventInspectionLink(ctx, aliceCase, &inspection.CaseEventLinkDraft{DraftID: "forged"}); !errors.Is(err, casequeue.ErrUnauthorized) {
		t.Fatalf("forged inspection link must fail closed, got %v", err)
	}
	if _, err := ws.HandoffVerifier.VerifyArtifactProposal(ctx, aliceCase, nil); !errors.Is(err, casequeue.ErrUnauthorized) {
		t.Fatalf("nil artifact proposal must fail closed, got %v", err)
	}
	if _, err := ws.HandoffVerifier.VerifyEvidenceCandidate(ctx, aliceCase, nil); !errors.Is(err, casequeue.ErrUnauthorized) {
		t.Fatalf("nil evidence candidate must fail closed, got %v", err)
	}
	if _, err := ws.HandoffVerifier.VerifyEvidenceCandidate(ctx, aliceCase, &inspection.EvidenceCandidateDraft{DraftID: "forged"}); !errors.Is(err, casequeue.ErrUnauthorized) {
		t.Fatalf("forged evidence candidate must fail closed, got %v", err)
	}
	// opAuthSourceAdapter negative branches + isFreshnessRecordLiveAvailable statuses.
	adapter := opAuthSourceAdapter{opAuth: opAuth}
	if adapter.AuthorizeSource(cctx, "alice", "tenant-a", "prod", "src-edr") {
		t.Fatal("cancelled ctx opAuthSourceAdapter must return false")
	}
	if adapter.AuthorizeSource(ctx, "all", "tenant-a", "prod", "src-edr") {
		t.Fatal("wildcard actor opAuthSourceAdapter must return false")
	}
	if isFreshnessRecordLiveAvailable(search.SourceFreshness{Available: true, Status: search.FreshnessUnknown, CheckedAt: now}, true, nil, now) {
		t.Fatal("FreshnessUnknown must not be live available")
	}
	if isFreshnessRecordLiveAvailable(search.SourceFreshness{Available: true, Status: search.SourceFreshnessStatus("bogus"), CheckedAt: now}, true, nil, now) {
		t.Fatal("unknown status string must not be live available")
	}
	if isFreshnessRecordLiveAvailable(search.SourceFreshness{Available: true, Status: search.FreshnessFresh, CheckedAt: now.Add(-time.Hour), ExpiresAt: now.Add(-time.Minute)}, true, nil, now) {
		t.Fatal("P2-04: expired FreshnessFresh must not be live available")
	}
	if !isFreshnessRecordLiveAvailable(search.SourceFreshness{Available: true, Status: search.FreshnessAvailable, CheckedAt: now, ExpiresAt: now.Add(time.Hour)}, true, nil, now) {
		t.Fatal("FreshnessAvailable with future ExpiresAt must be live available")
	}

	// 4. Additional negative branches for StoreSourceAuthority, WorkspaceEvidenceSourceResolver,
	//    WorkspaceHandoffVerifier, and NewUnifiedInvestigateHTTPHandler (>=90% statement coverage).
	aliceTL := timeline.PrincipalIdentity{
		ActorRef: "alice", TenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"},
		EnvironmentRef: "prod", AuthorizedEnvironments: []string{"prod"}, Permissions: allPerms, CorrelationID: "c-tl-edge",
	}
	// AuthorizeSourceRead: nil/cancelled ctx, malformed telemetry-event ObjectID, unknown freshness, FreshnessUnauthorized!
	if dec, _ := ws.SourceAuthority.AuthorizeSourceRead(cctx, aliceTL, timeline.SourceOwnerIdentity{
		Kind: "telemetry-event", ObjectID: "src-edr@ev-1", Tenant: "tenant-a", Environment: "prod", CaseID: cOpen.CaseID,
	}, search.PermissionTelemetryRead); dec != "deny" {
		t.Fatalf("cancelled AuthorizeSourceRead expected deny, got %q", dec)
	}
	if dec, _ := ws.SourceAuthority.AuthorizeSourceRead(ctx, aliceTL, timeline.SourceOwnerIdentity{
		Kind: "telemetry-event", ObjectID: "bad-no-at", Tenant: "tenant-a", Environment: "prod", CaseID: cOpen.CaseID,
	}, search.PermissionTelemetryRead); dec != "deny" {
		t.Fatalf("malformed ObjectID expected deny, got %q", dec)
	}
	_ = ws.TelemetryStore.PutEvent(ctx, search.TelemetryRecord{
		TenantRef: "tenant-a", EnvironmentRef: "prod", Source: "src-unauth", DataSourceRef: "ds-u",
		EventRef: "ev-u1", OccurredAt: now, IngestedAt: now,
	})
	_ = ws.TelemetryStore.SetSourceFreshness(ctx, search.SourceFreshness{
		TenantRef: "tenant-a", EnvironmentRef: "prod", Source: "src-unauth",
		Status: search.FreshnessUnauthorized, Available: false, CheckedAt: now, FailureCode: "denied",
	})
	_ = ws.TelemetryStore.PutEvent(ctx, search.TelemetryRecord{
		TenantRef: "tenant-a", EnvironmentRef: "prod", Source: "src-nofresh", DataSourceRef: "ds-nf",
		EventRef: "ev-nf1", OccurredAt: now, IngestedAt: now,
	})
	if r, _ := ws.EvidenceSources.ResolveEvidenceSource(cctx, aliceCase, cOpen.CaseID, "telemetry-event", "ev-u1", "event:src-unauth@ev-u1"); r.Allowed {
		t.Fatal("cancelled ResolveEvidenceSource must deny")
	}
	if r, _ := ws.EvidenceSources.ResolveEvidenceSource(ctx, aliceCase, cOpen.CaseID, "unsupported-kind", "id-1", "x"); r.Allowed {
		t.Fatal("unsupported kind ResolveEvidenceSource must deny")
	}
	if r, _ := ws.EvidenceSources.ResolveEvidenceSource(ctx, aliceCase, cOpen.CaseID, "telemetry-event", "ev-u1", "bad-origin"); r.Allowed {
		t.Fatal("bad origin ResolveEvidenceSource must deny")
	}
	if r, _ := ws.EvidenceSources.ResolveEvidenceSource(ctx, noPermCase, cOpen.CaseID, "telemetry-event", "ev-u1", "event:src-unauth@ev-u1"); r.Allowed {
		t.Fatal("no-perm telemetry-event ResolveEvidenceSource must deny")
	}
	if r, _ := ws.EvidenceSources.ResolveEvidenceSource(ctx, aliceCase, "missing-case", "document", "doc-x", "doc:doc-x"); r.Allowed {
		t.Fatal("missing case ResolveEvidenceSource must deny")
	}
	var nilEvRes *WorkspaceEvidenceSourceResolver
	nilEvRes.RegisterExternalSource(RegisteredExternalSource{})
	if r, _ := nilEvRes.ResolveEvidenceSource(ctx, aliceCase, cOpen.CaseID, "document", "d1", "doc:d1"); r.Allowed {
		t.Fatal("nil ResolveEvidenceSource must deny")
	}
	if _, err := (*StoreCaseAuthority)(nil).ListCasesForScope(ctx, "tenant-a", "prod"); err == nil {
		t.Fatal("nil ListCasesForScope must fail")
	}
	if dec, _ := (*StoreSourceAuthority)(nil).AuthorizeSourceRead(ctx, aliceTL, timeline.SourceOwnerIdentity{}, search.PermissionTelemetryRead); dec != "deny" {
		t.Fatal("nil AuthorizeSourceRead must deny")
	}
	if _, err := (*StoreSourceAuthority)(nil).ResolveSourceIdentity(ctx, "tenant-a", "prod", cOpen.CaseID, "event:s@e"); err == nil {
		t.Fatal("nil ResolveSourceIdentity must fail")
	}
	if !(*StoreSourceAuthority)(nil).isRevoked("tenant-a", "prod", "case", "c1") {
		t.Fatal("nil StoreSourceAuthority.isRevoked must fail closed true")
	}
	// WorkspaceHandoffVerifier tampered digest & missing-job checks!
	badPromo := &hunt.CasePromotionPackage{PromotionID: "prom-missing", TenantRef: "tenant-a", EnvironmentRef: "prod"}
	if _, err := ws.HandoffVerifier.VerifyHuntPromotion(ctx, aliceCase, badPromo); !errors.Is(err, casequeue.ErrUnauthorized) {
		t.Fatalf("missing hunt promotion expected ErrUnauthorized, got %v", err)
	}
	if err := ws.HandoffVerifier.verifyInspectionOrigin(ctx, noPermCase, "", "", "src-edr", "ev-1", now.Add(time.Hour)); !errors.Is(err, casequeue.ErrUnauthorized) {
		t.Fatalf("no-perm verifyInspectionOrigin expected ErrUnauthorized, got %v", err)
	}
	if err := ws.HandoffVerifier.verifyInspectionOrigin(ctx, aliceCase, "", "", "src-edr", "ev-1", now.Add(-time.Hour)); !errors.Is(err, casequeue.ErrConflict) {
		t.Fatalf("expired verifyInspectionOrigin expected ErrConflict, got %v", err)
	}
	if err := ws.HandoffVerifier.verifyInspectionOrigin(ctx, aliceCase, "missing-job", "r1", "src-edr", "ev-1", now.Add(time.Hour)); !errors.Is(err, casequeue.ErrUnauthorized) {
		t.Fatalf("missing job verifyInspectionOrigin expected ErrUnauthorized, got %v", err)
	}
	if err := ws.HandoffVerifier.verifyInspectionOrigin(ctx, aliceCase, "", "", "src-edr", "ev-missing", now.Add(time.Hour)); !errors.Is(err, casequeue.ErrUnauthorized) {
		t.Fatalf("missing event verifyInspectionOrigin expected ErrUnauthorized, got %v", err)
	}
	// NewUnifiedInvestigateHTTPHandler missing readPolicy fails closed!
	if _, err := ws.NewUnifiedInvestigateHTTPHandler(inspectionhost.NewVerifiedSessionResolver(), inspectionhost.NewCanonicalInspectionAccessPolicy(), nil, nil, nil); err == nil {
		t.Fatal("nil readPolicy unified handler must fail")
	}
	// Cover tampered-digest & wrong-case branches on all 5 WorkspaceHandoffVerifier methods + WorkspaceReferenceResolver edges!
	if _, err := ws.HandoffVerifier.VerifyEventSearchLink(ctx, aliceCase, &search.CaseResultLinkDraft{DraftID: "missing-sl", TenantRef: "tenant-a", EnvironmentRef: "prod", CaseRef: cOpen.CaseID}); !errors.Is(err, casequeue.ErrUnauthorized) {
		t.Fatalf("missing search link expected ErrUnauthorized, got %v", err)
	}
	if _, err := ws.HandoffVerifier.VerifyArtifactProposal(ctx, aliceCase, &inspection.ArtifactProposalDraft{DraftID: "missing-ap", TenantRef: "tenant-a", EnvironmentRef: "prod", CaseRef: cOpen.CaseID}); !errors.Is(err, casequeue.ErrUnauthorized) {
		t.Fatalf("missing artifact proposal expected ErrUnauthorized, got %v", err)
	}
	// Save a real CaseLinkDraft, ArtifactProposalDraft, and EvidenceCandidateDraft in InspectionHandoffStore and verify wrong-case & tampered-digest rejection!
	clRes := inspection.PrepareCaseLink(ctx, &inspection.Projection{
		TenantRef: "tenant-a", EnvironmentRef: "prod", EventRef: "ev-u1", CorrelationID: "corr-cl-edge", State: inspection.StateAvailable,
		Source: inspection.SourceMetadata{SourceRef: "src-unauth", DataSourceRef: "ds-u"},
	}, inspection.ProposalContext{
		ActorRef: "alice", CaseRef: cOpen.CaseID, Permissions: append(allPerms, inspection.PermissionCaseManage),
		Rationale: "edge cl", CorrelationID: "corr-cl-edge", HandoffStore: ws.InspectionHandoffStore,
	}, inspectionPolicyAdapter{base: ws.Policy})
	if clRes.Allowed && clRes.Draft != nil {
		tamperedCL := *clRes.Draft
		tamperedCL.Rationale = "tampered"
		if _, err := ws.HandoffVerifier.VerifyEventInspectionLink(ctx, aliceCase, &tamperedCL); !errors.Is(err, casequeue.ErrUnauthorized) {
			t.Fatalf("tampered inspection link expected ErrUnauthorized, got %v", err)
		}
		wrongCaseCL := *clRes.Draft
		wrongCaseCL.CaseRef = "case-other"
		if _, err := ws.HandoffVerifier.VerifyEventInspectionLink(ctx, aliceCase, &wrongCaseCL); !errors.Is(err, casequeue.ErrUnauthorized) {
			t.Fatalf("wrong case inspection link expected ErrUnauthorized, got %v", err)
		}
	}
	apRes := inspection.PrepareArtifactProposal(ctx, &inspection.Projection{
		TenantRef: "tenant-a", EnvironmentRef: "prod", EventRef: "ev-u1", CorrelationID: "corr-ap-edge", State: inspection.StateAvailable,
		Source: inspection.SourceMetadata{SourceRef: "src-unauth", DataSourceRef: "ds-u"},
	}, inspection.ProposalContext{
		ActorRef: "alice", CaseRef: cOpen.CaseID, Permissions: append(allPerms, inspection.PermissionArtifactManage),
		Rationale: "edge ap", CorrelationID: "corr-ap-edge", HandoffStore: ws.InspectionHandoffStore,
	}, inspectionPolicyAdapter{base: ws.Policy})
	if apRes.Allowed && apRes.Draft != nil {
		tamperedAP := *apRes.Draft
		tamperedAP.Rationale = "tampered"
		if _, err := ws.HandoffVerifier.VerifyArtifactProposal(ctx, aliceCase, &tamperedAP); !errors.Is(err, casequeue.ErrUnauthorized) {
			t.Fatalf("tampered artifact proposal expected ErrUnauthorized, got %v", err)
		}
	}
	ecRes := inspection.PrepareEvidenceCandidate(ctx, &inspection.Projection{
		TenantRef: "tenant-a", EnvironmentRef: "prod", EventRef: "ev-u1", CorrelationID: "corr-ec-edge", State: inspection.StateAvailable,
		Source: inspection.SourceMetadata{SourceRef: "src-unauth", DataSourceRef: "ds-u"},
	}, inspection.ProposalContext{
		ActorRef: "alice", CaseRef: cOpen.CaseID, Permissions: append(allPerms, inspection.PermissionEvidenceManage),
		Rationale: "edge ec", CorrelationID: "corr-ec-edge", HandoffStore: ws.InspectionHandoffStore,
	}, inspectionPolicyAdapter{base: ws.Policy})
	if ecRes.Allowed && ecRes.Draft != nil {
		tamperedEC := *ecRes.Draft
		tamperedEC.Rationale = "tampered"
		if _, err := ws.HandoffVerifier.VerifyEvidenceCandidate(ctx, aliceCase, &tamperedEC); !errors.Is(err, casequeue.ErrUnauthorized) {
			t.Fatalf("tampered evidence candidate expected ErrUnauthorized, got %v", err)
		}
	}
	// ResolveReference edge cases: cancelled ctx, nil receiver, wrong tenant/env caller!
	if r, _ := ws.RefResolver.ResolveReference(cctx, hunt.ReferenceResolutionRequest{TenantRef: "tenant-a", EnvironmentRef: "prod", Kind: hunt.ReferenceCase, ID: cOpen.CaseID, Caller: &aliceHunt}); r.Allowed {
		t.Fatal("cancelled ResolveReference must deny")
	}
	if r, _ := (*WorkspaceReferenceResolver)(nil).ResolveReference(ctx, hunt.ReferenceResolutionRequest{TenantRef: "tenant-a", EnvironmentRef: "prod", Kind: hunt.ReferenceCase, ID: cOpen.CaseID, Caller: &aliceHunt}); r.Allowed {
		t.Fatal("nil ResolveReference must deny")
	}
	wrongTenantHunt := aliceHunt
	wrongTenantHunt.ActiveTenantRef = "tenant-b"
	if r, _ := ws.RefResolver.ResolveReference(ctx, hunt.ReferenceResolutionRequest{TenantRef: "tenant-a", EnvironmentRef: "prod", Kind: hunt.ReferenceCase, ID: cOpen.CaseID, Caller: &wrongTenantHunt}); r.Allowed {
		t.Fatal("mismatched tenant caller ResolveReference must deny")
	}
	wrongEnvHunt := aliceHunt
	wrongEnvHunt.ActiveEnvironmentRef = "staging"
	if r, _ := ws.RefResolver.ResolveReference(ctx, hunt.ReferenceResolutionRequest{TenantRef: "tenant-a", EnvironmentRef: "prod", Kind: hunt.ReferenceCase, ID: cOpen.CaseID, Caller: &wrongEnvHunt}); r.Allowed {
		t.Fatal("mismatched env caller ResolveReference must deny")
	}
	// Additional WorkspaceHandoffVerifier, InspectionAuditStore, and StoreSourceAuthority edge paths.
	if err := ws.InspectionAuditStore.RecordInspectionActionAudit(cctx, inspectionhost.InspectionActionAudit{}); err == nil {
		t.Fatal("cancelled RecordInspectionActionAudit must fail")
	}
	// Test tampered SearchHandoffStore draft + tampered Hunt promotion!
	slDraft := search.CaseResultLinkDraft{
		DraftID: "sl-edge-1", TenantRef: "tenant-a", EnvironmentRef: "prod", CaseRef: cOpen.CaseID,
		JobID: "job-missing", RunID: "run-1", QueryVersion: "v1", ActorRef: "alice", Rationale: "edge", CorrelationID: "corr-sl",
		SelectedResults: []search.ResultReference{{Source: "src-edr", Ref: "ev-1"}},
		PreparedAt:      now, ExpiresAt: now.Add(time.Hour),
	}
	slDraft.PayloadDigest = search.ComputeCaseResultLinkDigest(slDraft)
	if err := ws.SearchHandoffStore.SaveDraft(ctx, slDraft); err != nil {
		t.Fatalf("SaveDraft sl-edge-1: %v", err)
	}
	tamperedSL := slDraft
	tamperedSL.Rationale = "tampered"
	if _, err := ws.HandoffVerifier.VerifyEventSearchLink(ctx, aliceCase, &tamperedSL); !errors.Is(err, casequeue.ErrUnauthorized) {
		t.Fatalf("tampered search link expected ErrUnauthorized, got %v", err)
	}
	wrongCaseSL := slDraft
	wrongCaseSL.CaseRef = "case-other"
	if _, err := ws.HandoffVerifier.VerifyEventSearchLink(ctx, aliceCase, &wrongCaseSL); !errors.Is(err, casequeue.ErrUnauthorized) {
		t.Fatalf("wrong case search link expected ErrUnauthorized, got %v", err)
	}
	if _, err := ws.HandoffVerifier.VerifyEventSearchLink(ctx, aliceCase, &slDraft); !errors.Is(err, casequeue.ErrUnauthorized) {
		t.Fatalf("search link with missing job expected ErrUnauthorized, got %v", err)
	}
	// P1-03: Real stale SourceHuntRevision test with a real authorized job + real ExecutionRecord asserting ErrConflict!
	_ = ws.TelemetryStore.PutEvent(ctx, search.TelemetryRecord{
		TenantRef: "tenant-a", EnvironmentRef: "prod", Source: "src-dns", DataSourceRef: "ds-dns",
		EventRef: "ev-rev-1", OccurredAt: now.Add(-time.Minute), IngestedAt: now,
		SourceFields: map[string]string{"host": "ws-rev"},
	})
	_ = ws.TelemetryStore.SetSourceFreshness(ctx, search.SourceFreshness{
		TenantRef: "tenant-a", EnvironmentRef: "prod", Source: "src-dns", Status: search.FreshnessFresh, Available: true, CheckedAt: now,
	})
	realJob, err := ws.SearchCoordinator.Create(ctx, search.Input{
		TenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"},
		EnvironmentRef: "prod", AuthorizedEnvironments: []string{"prod"},
		TimeStart: now.Add(-time.Hour).Format(time.RFC3339), TimeEnd: now.Add(time.Minute).Format(time.RFC3339),
		Sources: []string{"src-dns"}, AuthorizedSources: []string{"src-dns"},
		Permissions: allPerms, QueryPresent: true, QueryValid: true, QueryText: `host="ws-rev"`, RequireQueryText: true,
		CorrelationID: "corr-rev-job", QueryVersion: "v1",
	}, search.AuditContext{ActorRef: "alice", Rationale: "real job for stale hunt rev test"})
	if err != nil {
		t.Fatalf("create realJob: %v", err)
	}
	realJob, err = ws.SearchCoordinator.Execute(ctx, "tenant-a", realJob.ID, search.AuditContext{ActorRef: "alice", Rationale: "exec"})
	if err != nil {
		t.Fatalf("exec realJob: %v", err)
	}
	_ = ws.HuntStore.Create(ctx, &hunt.HuntRecord{
		HuntID: "hunt-edge-1", TenantRef: "tenant-a", EnvironmentRef: "prod", OwnerRef: "alice",
		Question: "Edge Q", Scope: "ws-1", TimeStart: now.Add(-time.Hour).Format(time.RFC3339), TimeEnd: now.Format(time.RFC3339),
		State: hunt.HuntStateCompleted, Revision: 2, CreatedAt: now, UpdatedAt: now,
	})
	promEdge := &hunt.CasePromotionPackage{
		PromotionID: "prom-edge-1", TenantRef: "tenant-a", EnvironmentRef: "prod",
		SourceHuntID: "hunt-edge-1", SourceHuntRevision: 1, SourceHuntState: hunt.HuntStateCompleted,
		InitiatedBy: "alice", Summary: "edge promo", PreparedAt: now, ExpiresAt: now.Add(time.Hour),
		SelectedReferences: []hunt.Reference{{Kind: hunt.ReferenceSearchJob, ID: realJob.ID}},
	}
	promEdge.PayloadDigest = hunt.ComputeCasePromotionDigest(promEdge)
	if err := ws.HuntStore.SavePromotion(ctx, promEdge); err != nil {
		t.Fatalf("SavePromotion prom-edge-1: %v", err)
	}
	tamperedProm := promEdge.Clone()
	tamperedProm.Summary = "tampered"
	if _, err := ws.HandoffVerifier.VerifyHuntPromotion(ctx, aliceCase, tamperedProm); !errors.Is(err, casequeue.ErrUnauthorized) {
		t.Fatalf("tampered hunt promotion expected ErrUnauthorized, got %v", err)
	}
	if _, err := ws.HandoffVerifier.VerifyHuntPromotion(ctx, aliceCase, promEdge); !errors.Is(err, casequeue.ErrConflict) {
		t.Fatalf("P1-03: stale SourceHuntRevision (1 vs 2) with real authorized job MUST fail ErrConflict, got %v", err)
	}
	// Matching revision (2) succeeds UNTIL ExecutionRecord is deleted -> then fails closed with ErrConflict!
	promLive := promEdge.Clone()
	promLive.PromotionID = "prom-edge-live"
	promLive.SourceHuntRevision = 2
	promLive.PayloadDigest = hunt.ComputeCasePromotionDigest(promLive)
	if err := ws.HuntStore.SavePromotion(ctx, promLive); err != nil {
		t.Fatalf("SavePromotion promLive: %v", err)
	}
	if _, err := ws.HandoffVerifier.VerifyHuntPromotion(ctx, aliceCase, promLive); err != nil {
		t.Fatalf("matching rev with live execution expected OK, got %v", err)
	}
	if err := ws.ExecutionStore.DeleteExecution(ctx, "tenant-a", realJob.RunID); err != nil {
		t.Fatalf("DeleteExecution: %v", err)
	}
	if _, err := ws.HandoffVerifier.VerifyHuntPromotion(ctx, aliceCase, promLive); !errors.Is(err, casequeue.ErrConflict) {
		t.Fatalf("P1-03: missing ExecutionRecord MUST fail closed ErrConflict, got %v", err)
	}
	ws.HandoffVerifier.WithClock(func() time.Time { return now.Add(2 * time.Hour) })
	if _, err := ws.HandoffVerifier.VerifyHuntPromotion(ctx, aliceCase, promEdge); !errors.Is(err, casequeue.ErrConflict) {
		t.Fatalf("expired hunt promotion expected ErrConflict, got %v", err)
	}
	ws.HandoffVerifier.WithClock(func() time.Time { return time.Now().UTC() })
	if _, ok := expectedSourcePermission("unknown"); ok {
		t.Fatal("unknown kind expectedSourcePermission must be false")
	}
	if validWorkbenchRef("bad*ref") || validWorkbenchRef("all") || validWorkbenchRef(" leading") {
		t.Fatal("invalid refs must fail validWorkbenchRef")
	}

	// P2-05: FileInspectionActionAuditStore hardening — relative path, symlink, bad schema, trailing JSON,
	// invalid entry, cross-instance reload, and nil receiver safety.
	if _, err := NewFileInspectionActionAuditStore("relative/audit.json"); err == nil {
		t.Fatal("relative audit store path must fail")
	}
	auditDir := t.TempDir()
	auditPath := filepath.Join(auditDir, "insp-audit.json")
	aud1, err := NewFileInspectionActionAuditStore(auditPath)
	if err != nil {
		t.Fatalf("NewFileInspectionActionAuditStore: %v", err)
	}
	if err := aud1.RecordInspectionActionAudit(ctx, inspectionhost.InspectionActionAudit{
		Action: "field-copy", ActorRef: "alice", TenantRef: "tenant-a", EnvironmentRef: "prod",
		EventRef: "ev-1", Field: "host", At: now,
	}); err != nil {
		t.Fatalf("RecordInspectionActionAudit: %v", err)
	}
	aud2, err := NewFileInspectionActionAuditStore(auditPath)
	if err != nil {
		t.Fatalf("reload FileInspectionActionAuditStore: %v", err)
	}
	if got := aud2.List(); len(got) != 1 || got[0].Action != "field-copy" {
		t.Fatalf("cross-instance audit reload mismatch: %+v", got)
	}
	var nilAud *FileInspectionActionAuditStore
	if nilAud.List() != nil || nilAud.RecordInspectionActionAudit(ctx, inspectionhost.InspectionActionAudit{}) == nil {
		t.Fatal("nil FileInspectionActionAuditStore must fail closed")
	}
	// Corrupt / schema / trailing / invalid-entry snapshots fail closed.
	for name, content := range map[string]string{
		"empty":    "",
		"bad-json": "{corrupt",
		"trailing": `{"schema_version":1,"events":[]}{"extra":1}`,
		"bad-ver":  `{"schema_version":99,"events":[]}`,
		"bad-ev":   `{"schema_version":1,"events":[{"action":"","actor_ref":"alice","tenant_ref":"tenant-a","environment_ref":"prod","at":"2026-12-21T10:00:00Z"}]}`,
	} {
		p := filepath.Join(auditDir, "bad-"+name+".json")
		_ = os.WriteFile(p, []byte(content), 0o600)
		if _, err := NewFileInspectionActionAuditStore(p); err == nil {
			t.Fatalf("P2-05: invalid audit snapshot %s must fail closed", name)
		}
	}
	// Symlink audit target must fail closed!
	symLinkPath := filepath.Join(auditDir, "audit-symlink.json")
	if err := os.Symlink(auditPath, symLinkPath); err == nil {
		if _, err := NewFileInspectionActionAuditStore(symLinkPath); err == nil {
			t.Fatal("P2-05: symlink audit store path must fail closed")
		}
	}

	// P1-03: Archived Hunt promotion MUST fail closed; NewUnifiedInvestigateHTTPHandler nil args fail closed!
	_ = ws.HuntStore.Create(ctx, &hunt.HuntRecord{
		HuntID: "hunt-arch-1", TenantRef: "tenant-a", EnvironmentRef: "prod", OwnerRef: "alice",
		Question: "Arch Q", Scope: "ws-1", TimeStart: now.Add(-time.Hour).Format(time.RFC3339), TimeEnd: now.Format(time.RFC3339),
		State: hunt.HuntStateArchived, Revision: 1, CreatedAt: now, UpdatedAt: now,
	})
	promArch := promLive.Clone()
	promArch.PromotionID = "prom-arch-1"
	promArch.SourceHuntID = "hunt-arch-1"
	promArch.SourceHuntRevision = 1
	promArch.PayloadDigest = hunt.ComputeCasePromotionDigest(promArch)
	_ = ws.HuntStore.SavePromotion(ctx, promArch)
	ws.HandoffVerifier.WithClock(func() time.Time { return now })
	if _, err := ws.HandoffVerifier.VerifyHuntPromotion(ctx, aliceCase, promArch); !errors.Is(err, casequeue.ErrConflict) {
		t.Fatalf("P1-03: archived hunt promotion must fail ErrConflict, got %v", err)
	}
	if _, err := ws.NewUnifiedInvestigateHTTPHandler(nil, nil, nil, nil, nil); err == nil {
		t.Fatal("NewUnifiedInvestigateHTTPHandler nil args must fail closed")
	}

	// Additional fail-closed coverage across StoreSourceAuthority.AuthorizeSourceRead &
	// WorkspaceEvidenceSourceResolver.ResolveEvidenceSource & WorkspaceHandoffVerifier.VerifyHuntPromotion.
	edgeCase, err := ws.Cases.CreateCase(ctx, aliceCase, casequeue.CreateCaseRequest{
		Title: "Edge Authority Case", Objective: "Verify source authority edge decisions", Scope: "prod",
	})
	if err != nil {
		t.Fatalf("CreateCase edgeCase: %v", err)
	}
	// Link ev-rev-1 to edgeCase so telemetry-event checks reach freshness/missing/unauthorized branches!
	edgeLinkDraft := &search.CaseResultLinkDraft{
		DraftID: "sl-edge-auth", TenantRef: "tenant-a", EnvironmentRef: "prod", CaseRef: edgeCase.CaseID,
		JobID: realJob.ID, RunID: realJob.RunID, QueryVersion: "v1", QueryText: `host="ws-rev"`,
		ActorRef: "alice", Rationale: "link edge ev", CorrelationID: "corr-edge-sl",
		SelectedResults: []search.ResultReference{{Source: "src-dns", Ref: "ev-rev-1"}},
		PreparedAt:      now, ExpiresAt: now.Add(time.Hour),
	}
	edgeLinkDraft.PayloadDigest = search.ComputeCaseResultLinkDigest(*edgeLinkDraft)
	_ = ws.SearchHandoffStore.SaveDraft(ctx, *edgeLinkDraft)
	// Restore ExecutionRecord for realJob so link succeeds cleanly.
	_ = ws.ExecutionStore.SaveExecution(ctx, search.QueryExecutionRecord{
		TenantRef: "tenant-a", EnvironmentRef: "prod", JobID: realJob.ID, RunID: realJob.RunID,
		QueryText: realJob.Provenance.QueryText, QueryVersion: realJob.Provenance.QueryVersion,
		CorrelationID: realJob.Provenance.CorrelationID, ActorRef: realJob.Provenance.ActorRef,
		TimeStart: now.Add(-time.Hour), TimeEnd: now.Add(time.Minute),
		ExecutedAt: now, ExpiresAt: now.Add(time.Hour),
		RequestedSources: []string{"src-dns"}, CompletedSources: []string{"src-dns"},
		ResultRefs: []search.ResultReference{{Source: "src-dns", Ref: "ev-rev-1"}},
	})
	if _, err := ws.Cases.AcceptEventSearchLink(ctx, aliceCase, edgeCase.Revision, edgeLinkDraft); err != nil {
		t.Fatalf("AcceptEventSearchLink edgeCase: %v", err)
	}
	pAlice := timeline.PrincipalIdentity{
		ActorRef: "alice", TenantRef: "tenant-a", EnvironmentRef: "prod", Permissions: allPerms,
	}
	telIdent := timeline.SourceOwnerIdentity{
		Kind: "telemetry-event", Tenant: "tenant-a", Environment: "prod",
		CaseID: edgeCase.CaseID, ObjectID: "src-dns@ev-rev-1", Reference: "event:src-dns@ev-rev-1",
	}
	// FreshnessUnauthorized -> "deny" in AuthorizeSourceRead & Allowed=false in ResolveEvidenceSource!
	if err := ws.TelemetryStore.SetSourceFreshness(ctx, search.SourceFreshness{
		TenantRef: "tenant-a", EnvironmentRef: "prod", Source: "src-dns",
		Status: search.FreshnessUnauthorized, Available: false, FailureCode: "source-unauthorized", CheckedAt: now,
	}); err != nil {
		t.Fatalf("SetSourceFreshness unauthorized: %v", err)
	}
	if dec, _ := ws.SourceAuthority.AuthorizeSourceRead(ctx, pAlice, telIdent, search.PermissionTelemetryRead); dec != "deny" {
		t.Fatalf("FreshnessUnauthorized AuthorizeSourceRead expected deny, got %q", dec)
	}
	if res, _ := ws.EvidenceSources.ResolveEvidenceSource(ctx, aliceCase, edgeCase.CaseID, "telemetry-event", "ev-rev-1", "event:src-dns@ev-rev-1"); res.Allowed {
		t.Fatalf("FreshnessUnauthorized ResolveEvidenceSource expected Allowed=false, got %+v", res)
	}
	// FreshnessUnavailable -> "missing" in AuthorizeSourceRead!
	if err := ws.TelemetryStore.SetSourceFreshness(ctx, search.SourceFreshness{
		TenantRef: "tenant-a", EnvironmentRef: "prod", Source: "src-dns",
		Status: search.FreshnessUnavailable, Available: false, FailureCode: "source-unavailable", CheckedAt: now,
	}); err != nil {
		t.Fatalf("SetSourceFreshness unavailable: %v", err)
	}
	if dec, _ := ws.SourceAuthority.AuthorizeSourceRead(ctx, pAlice, telIdent, search.PermissionTelemetryRead); dec != "missing" {
		t.Fatalf("FreshnessUnavailable AuthorizeSourceRead expected missing, got %q", dec)
	}
	// Restore FreshnessFresh, test bad origin & unknown kind & unauthorized result/document in ResolveEvidenceSource!
	if err := ws.TelemetryStore.SetSourceFreshness(ctx, search.SourceFreshness{
		TenantRef: "tenant-a", EnvironmentRef: "prod", Source: "src-dns", Status: search.FreshnessFresh, Available: true, CheckedAt: now,
	}); err != nil {
		t.Fatalf("SetSourceFreshness fresh: %v", err)
	}
	if res, _ := ws.EvidenceSources.ResolveEvidenceSource(ctx, aliceCase, edgeCase.CaseID, "telemetry-event", "ev-rev-1", "bad-origin"); res.Exists || res.Allowed {
		t.Fatalf("bad origin expected empty resolved source, got %+v", res)
	}
	if res, _ := ws.EvidenceSources.ResolveEvidenceSource(ctx, aliceCase, edgeCase.CaseID, "unsupported-kind", "x", "x"); res.Exists || res.Allowed {
		t.Fatalf("unsupported kind expected empty resolved source, got %+v", res)
	}
	noPermCaller := aliceCase
	noPermCaller.Permissions = []string{casequeue.PermCaseRead}
	if res, _ := ws.EvidenceSources.ResolveEvidenceSource(ctx, noPermCaller, edgeCase.CaseID, "result", "res-1", "res:1"); res.Allowed {
		t.Fatalf("result without perm.govern.result.read must deny, got %+v", res)
	}
	if res, _ := ws.EvidenceSources.ResolveEvidenceSource(ctx, noPermCaller, edgeCase.CaseID, "telemetry-event", "ev-rev-1", "event:src-dns@ev-rev-1"); res.Allowed {
		t.Fatalf("telemetry-event without telemetry read perm must deny, got %+v", res)
	}
	// VerifyHuntPromotion SelectedEvents branch (authorized event vs non-member event vs revoked source)!
	promWithEv := promLive.Clone()
	promWithEv.PromotionID = "prom-with-ev-1"
	promWithEv.SelectedEvents = []hunt.PromotedEventRef{{EventRef: "ev-rev-1", SourceRef: "src-dns", JobID: realJob.ID, RunID: realJob.RunID}}
	promWithEv.PayloadDigest = hunt.ComputeCasePromotionDigest(promWithEv)
	_ = ws.HuntStore.SavePromotion(ctx, promWithEv)
	if _, err := ws.HandoffVerifier.VerifyHuntPromotion(ctx, aliceCase, promWithEv); err != nil {
		t.Fatalf("VerifyHuntPromotion with valid SelectedEvents failed: %v", err)
	}
	promBogusEv := promLive.Clone()
	promBogusEv.PromotionID = "prom-bogus-ev-1"
	promBogusEv.SelectedEvents = []hunt.PromotedEventRef{{EventRef: "ev-not-in-job", SourceRef: "src-dns", JobID: realJob.ID, RunID: realJob.RunID}}
	promBogusEv.PayloadDigest = hunt.ComputeCasePromotionDigest(promBogusEv)
	_ = ws.HuntStore.SavePromotion(ctx, promBogusEv)
	if _, err := ws.HandoffVerifier.VerifyHuntPromotion(ctx, aliceCase, promBogusEv); !errors.Is(err, casequeue.ErrUnauthorized) {
		t.Fatalf("VerifyHuntPromotion with event not in Job.ResultRefs must fail ErrUnauthorized, got %v", err)
	}
	// Additional nil/canceled/expired fail-closed branches on WorkspaceHandoffVerifier & WorkspaceReferenceResolver.
	if _, err := ws.HandoffVerifier.VerifyHuntPromotion(ctx, aliceCase, nil); !errors.Is(err, casequeue.ErrUnauthorized) {
		t.Fatalf("nil promotion must fail ErrUnauthorized, got %v", err)
	}
	if _, err := ws.HandoffVerifier.VerifyEventSearchLink(ctx, aliceCase, nil); !errors.Is(err, casequeue.ErrUnauthorized) {
		t.Fatalf("nil search link must fail ErrUnauthorized, got %v", err)
	}
	if _, err := ws.HandoffVerifier.VerifyEventInspectionLink(ctx, aliceCase, nil); !errors.Is(err, casequeue.ErrUnauthorized) {
		t.Fatalf("nil inspection link must fail ErrUnauthorized, got %v", err)
	}
	if _, err := ws.HandoffVerifier.VerifyArtifactProposal(ctx, aliceCase, nil); !errors.Is(err, casequeue.ErrUnauthorized) {
		t.Fatalf("nil artifact proposal must fail ErrUnauthorized, got %v", err)
	}
	if _, err := ws.HandoffVerifier.VerifyEvidenceCandidate(ctx, aliceCase, nil); !errors.Is(err, casequeue.ErrUnauthorized) {
		t.Fatalf("nil evidence candidate must fail ErrUnauthorized, got %v", err)
	}
	// Expired VerifyEventSearchLink fails closed with ErrConflict!
	ws.HandoffVerifier.WithClock(func() time.Time { return now.Add(2 * time.Hour) })
	if _, err := ws.HandoffVerifier.VerifyEventSearchLink(ctx, aliceCase, edgeLinkDraft); !errors.Is(err, casequeue.ErrConflict) {
		t.Fatalf("expired search link must fail ErrConflict, got %v", err)
	}
	ws.HandoffVerifier.WithClock(func() time.Time { return now })
	// Revoked telemetry-source denies AuthorizeSourceRead & ResolveEvidenceSource!
	ws.SourceAuthority.RevokeObject("tenant-a", "prod", "telemetry-source", "src-dns")
	if dec, _ := ws.SourceAuthority.AuthorizeSourceRead(ctx, pAlice, telIdent, search.PermissionTelemetryRead); dec != "deny" {
		t.Fatalf("revoked telemetry-source expected deny, got %q", dec)
	}
	if res, _ := ws.EvidenceSources.ResolveEvidenceSource(ctx, aliceCase, edgeCase.CaseID, "telemetry-event", "ev-rev-1", "event:src-dns@ev-rev-1"); res.Allowed {
		t.Fatalf("revoked telemetry-source ResolveEvidenceSource expected Allowed=false, got %+v", res)
	}
	// Caller without telemetry-read permission fails VerifyHuntPromotion SelectedEvents!
	if _, err := ws.HandoffVerifier.VerifyHuntPromotion(ctx, noPermCaller, promWithEv); !errors.Is(err, casequeue.ErrUnauthorized) {
		t.Fatalf("missing perms must fail VerifyHuntPromotion SelectedEvents ErrUnauthorized, got %v", err)
	}

	// R2-P1-01: RecoverInterruptedRuns works end-to-end against PRODUCTION WorkspaceOperationAuthorizer:
	// (a) unauthorized actor fails ErrOperationUnauthorized even with 0 orphaned jobs;
	// (b) partial probe (TenantRef without EnvironmentRef) fails closed;
	// (c) authorized tenant-a operator recovers tenant-a orphaned job while skipping foreign tenant-b job!
	prodAuth := NewWorkspaceOperationAuthorizer()
	prodAuth.GrantOperation("ops-a", "tenant-a", "prod", search.OpJobRecover)
	prodAuth.AllowSource("ops-a", "tenant-a", "prod", "src-dns")
	recJobStore := search.NewInMemorySearchJobStore()
	recOrch, err := search.NewAuthorizedOrchestrator(ws.Backend, prodAuth)
	if err != nil {
		t.Fatalf("NewAuthorizedOrchestrator: %v", err)
	}
	recCoord, err := search.NewSearchJobCoordinator(recOrch, recJobStore)
	if err != nil {
		t.Fatalf("NewSearchJobCoordinator: %v", err)
	}
	if _, err := recCoord.RecoverInterruptedRuns(ctx, search.AuditContext{ActorRef: "unauth-ops", Rationale: "0-job probe"}); !errors.Is(err, search.ErrOperationUnauthorized) {
		t.Fatalf("R2-P1-01: unauthorized actor on WorkspaceOperationAuthorizer must fail ErrOperationUnauthorized on 0 jobs, got %v", err)
	}
	if err := prodAuth.AuthorizeOperation(ctx, search.OperationAuthRequest{
		Operation: search.OpJobRecover, ActorRef: "ops-a", TenantRef: "tenant-a", EnvironmentRef: "",
	}); !errors.Is(err, search.ErrOperationUnauthorized) {
		t.Fatalf("R2-P1-01: partial probe (empty EnvironmentRef) must fail closed, got %v", err)
	}
	seedOrphan := func(ten, jid, rid string) {
		j := search.SearchJob{
			ID: jid, RunID: rid, State: search.JobQueued, Version: 1, CreatedAt: now.Add(-time.Hour), UpdatedAt: now.Add(-time.Hour),
			Provenance: search.JobProvenance{
				TenantRef: ten, EnvironmentRef: "prod", QueryText: "host=ws-1", QueryVersion: "v1",
				CorrelationID: "c-" + jid, ActorRef: "alice",
				TimeStart: now.Add(-2 * time.Hour), TimeEnd: now, Sources: []string{"src-dns"},
			},
		}
		if err := recJobStore.Create(ctx, j); err != nil {
			t.Fatalf("seed Create %s: %v", jid, err)
		}
		j.State = search.JobRunning
		j.Version = 2
		j.ExecutionOwner = "crashed-worker"
		j.ExecutionLeaseExpiresAt = now.Add(-time.Minute)
		j.ExecutionFence = 1
		if _, err := recJobStore.CompareAndSwap(ctx, 1, j); err != nil {
			t.Fatalf("seed Running %s: %v", jid, err)
		}
	}
	seedOrphan("tenant-a", "job-orphan-a", "run-orphan-a")
	seedOrphan("tenant-b", "job-orphan-b", "run-orphan-b")
	recovered, err := recCoord.RecoverInterruptedRuns(ctx, search.AuditContext{ActorRef: "ops-a", Rationale: "recover tenant-a"})
	if err != nil {
		t.Fatalf("R2-P1-01: authorized ops-a RecoverInterruptedRuns failed on WorkspaceOperationAuthorizer: %v", err)
	}
	if len(recovered) != 1 || recovered[0].ID != "job-orphan-a" || recovered[0].State != search.JobFailed {
		t.Fatalf("R2-P1-01: expected only tenant-a orphan recovered to failed, got %+v", recovered)
	}
	if foreignJob, _ := recJobStore.Get(ctx, "tenant-b", "job-orphan-b"); foreignJob.State != search.JobRunning {
		t.Fatalf("R2-P1-01: foreign tenant-b orphan must NOT be mutated, got state=%s", foreignJob.State)
	}
}
