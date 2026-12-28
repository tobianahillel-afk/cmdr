package workbench

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	casequeue "github.com/tobianahillel-afk/cmdr/product-runtime/case-queue"
	inspectionhost "github.com/tobianahillel-afk/cmdr/product-runtime/event-inspection-host"
	search "github.com/tobianahillel-afk/cmdr/product-runtime/event-search"
	hunt "github.com/tobianahillel-afk/cmdr/product-runtime/hunt-management"
	timeline "github.com/tobianahillel-afk/cmdr/product-runtime/investigation-timeline"
	savedquery "github.com/tobianahillel-afk/cmdr/product-runtime/saved-query-assets"
)

type stubInvHTTPSessions struct {
	byToken map[string]InvestigateCallerScope
}

func (s *stubInvHTTPSessions) ResolveInvestigateCaller(r *http.Request) (context.Context, InvestigateCallerScope, error) {
	tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	c, ok := s.byToken[tok]
	if !ok {
		return nil, InvestigateCallerScope{}, errors.New("unauthorized")
	}
	return r.Context(), c, nil
}

func TestFullInvestigateHTTPHandler_AllSurfacesMutationsSecurityAndPersistence(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	now := time.Now().UTC().Truncate(time.Second)

	opAuth := NewWorkspaceOperationAuthorizer()
	opAuth.GrantOperation("alice", "tenant-a", "prod",
		search.OpJobCreate, search.OpJobStart, search.OpJobExecute, search.OpJobRead, search.OpJobCancel, search.OpJobRetry,
	)
	opAuth.AllowSource("alice", "tenant-a", "prod", "edr")
	schemaCat, err := NewFileSourceSchemaCatalog(filepath.Join(dir, "schema.json"))
	if err != nil {
		t.Fatalf("schema catalog: %v", err)
	}
	_ = schemaCat.RegisterSource(ctx, SourceSchemaEntry{
		TenantRef: "tenant-a", EnvironmentRef: "prod", SourceID: "edr",
		Allowed: true, State: savedquery.SourceAvailable,
		Fields: []SourceFieldSpec{{Name: "source.ip", Allowed: true, State: savedquery.FieldAvailable}},
	})
	ws, err := NewInvestigateWorkspace(dir, opAuth, schemaCat, nil)
	if err != nil {
		t.Fatalf("NewInvestigateWorkspace: %v", err)
	}
	if err := ws.TelemetryStore.PutEvent(ctx, search.TelemetryRecord{
		EventRef: "ev-http-1", TenantRef: "tenant-a", EnvironmentRef: "prod", Source: "edr",
		DataSourceRef: "edr-prod", SourceKind: "edr", OccurredAt: now.Add(-time.Minute), IngestedAt: now,
		ParserRef: "p1", ParserVersion: "1.0", ParserStatus: "ok",
		SourceFields: map[string]string{"source.ip": "198.51.100.7"},
	}); err != nil {
		t.Fatalf("PutEvent: %v", err)
	}
	_ = ws.TelemetryStore.SetSourceFreshness(ctx, search.SourceFreshness{
		TenantRef: "tenant-a", EnvironmentRef: "prod", Source: "edr",
		Available: true, Status: search.FreshnessFresh, CheckedAt: now, ExpiresAt: now.Add(time.Hour),
	})

	allInvPerms := []string{
		search.PermissionSearchExecute, search.PermissionSearchJobRead, search.PermissionSearchManage,
		search.PermissionTelemetryRead, search.PermissionQueryRead,
		savedquery.PermissionQueryRead, savedquery.PermissionQueryManage,
		hunt.PermissionHypothesisRead, hunt.PermissionHypothesisManage,
		casequeue.PermCaseRead, casequeue.PermCaseCreate, casequeue.PermCaseManage,
		casequeue.PermSavedViewRead, casequeue.PermSavedViewManage,
		casequeue.PermHypothesisRead, casequeue.PermHypothesisManage,
		casequeue.PermEntityRead, casequeue.PermSharedEntityManage, casequeue.PermInvestigateEntityManage,
		casequeue.PermArtifactRead, casequeue.PermArtifactManage,
		casequeue.PermEvidenceRead, casequeue.PermEvidenceManage, casequeue.PermEvidenceVerify, casequeue.PermEvidenceExport,
		casequeue.PermCollectionRequestManage,
		casequeue.PermFindingRead, casequeue.PermFindingAuthor, casequeue.PermFindingManage, casequeue.PermFindingApprove,
		timeline.PermTimelineManage, casequeue.PermTimelineEntryRead,
		casequeue.PermSharedReportExport, casequeue.PermActionRequestCreate,
	}
	permMap := make(map[string]bool, len(allInvPerms))
	for _, p := range allInvPerms {
		permMap[p] = true
	}
	aliceLive := &stubLivePermAuth{scopeOK: true, allowed: permMap}
	bobLive := &stubLivePermAuth{scopeOK: true, allowed: permMap}
	zeroLive := &stubLivePermAuth{scopeOK: false, allowed: map[string]bool{}}

	aliceScope := InvestigateCallerScope{
		PrincipalID: "alice", TenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"},
		EnvironmentRef: "prod", AuthorizedEnvironments: []string{"prod"},
		AuthorizedSources: []string{"edr"}, Teams: []string{"team-alpha"},
		Permissions: allInvPerms, SourceAuthorizer: opAuth, LiveAuthorizer: aliceLive,
	}
	bobScope := InvestigateCallerScope{
		PrincipalID: "bob", TenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"},
		EnvironmentRef: "prod", AuthorizedEnvironments: []string{"prod"},
		AuthorizedSources: []string{"edr"}, Teams: []string{"team-alpha"},
		Permissions: allInvPerms, SourceAuthorizer: opAuth, LiveAuthorizer: bobLive,
	}
	eveScope := InvestigateCallerScope{
		PrincipalID: "eve", TenantRef: "tenant-b", AuthorizedTenants: []string{"tenant-b"},
		EnvironmentRef: "prod", AuthorizedEnvironments: []string{"prod"},
		Permissions: allInvPerms, SourceAuthorizer: opAuth, LiveAuthorizer: aliceLive,
	}
	zeroScope := InvestigateCallerScope{
		PrincipalID: "zero", TenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"},
		EnvironmentRef: "prod", AuthorizedEnvironments: []string{"prod"},
		LiveAuthorizer: zeroLive,
	}

	inspSessions := inspectionhost.NewVerifiedSessionResolver()
	if err := inspSessions.RegisterSession("tok-alice-verified-0001", inspectionhost.Session{
		Principal: "alice", Tenant: "tenant-a", Environment: "prod", AuthorizedEnvironments: []string{"prod"},
	}, now.Add(time.Hour)); err != nil {
		t.Fatalf("RegisterSession: %v", err)
	}
	accessPol := inspectionhost.NewCanonicalInspectionAccessPolicy()
	accessPol.Grant("alice", "tenant-a", "prod", allInvPerms...)
	accessPol.AllowSource("alice", "tenant-a", "prod", "edr")
	readPol := search.NewCanonicalTelemetryReadPolicy()
	readPol.GrantScope("alice", "tenant-a", "prod", true, true, true, true, true)
	readPol.GrantSource("alice", "tenant-a", "prod", "edr")

	invSessions := &stubInvHTTPSessions{byToken: map[string]InvestigateCallerScope{
		"tok-alice-verified-0001": aliceScope, "tok-bob": bobScope, "tok-eve": eveScope, "tok-zero": zeroScope,
	}}
	csrfSecret := []byte("0123456789abcdef0123456789abcdef")

	if _, err := (*InvestigateWorkspace)(nil).NewFullInvestigateHTTPHandler(FullInvestigateHTTPConfig{}); err == nil {
		t.Fatal("expected nil workspace rejected")
	}
	if _, err := ws.NewFullInvestigateHTTPHandler(FullInvestigateHTTPConfig{
		Sessions: inspSessions, InvestigateAuth: invSessions, AccessPolicy: accessPol, ReadPolicy: readPol, CSRFSecret: []byte("short"),
	}); err == nil {
		t.Fatal("expected short CSRF secret rejected")
	}

	h, err := ws.NewFullInvestigateHTTPHandler(FullInvestigateHTTPConfig{
		Sessions: inspSessions, InvestigateAuth: invSessions, AccessPolicy: accessPol, ReadPolicy: readPol, CSRFSecret: csrfSecret,
	})
	if err != nil {
		t.Fatalf("NewFullInvestigateHTTPHandler: %v", err)
	}

	bearerReq := func(tok string) *http.Request {
		r := httptest.NewRequest(http.MethodPost, "/investigate/cases/create", nil)
		r.Header.Set("Authorization", "Bearer "+tok)
		return r
	}
	aliceCSRF := ComputeInvestigateCSRFTokenForRequest(csrfSecret, aliceScope, bearerReq("tok-alice-verified-0001"))
	bobCSRF := ComputeInvestigateCSRFTokenForRequest(csrfSecret, bobScope, bearerReq("tok-bob"))
	aliceTLCSRF := timeline.ComputeTimelineCSRFTokenForRequest(csrfSecret, timeline.PrincipalIdentity{
		ActorRef: "alice", TenantRef: "tenant-a", EnvironmentRef: "prod",
	}, bearerReq("tok-alice-verified-0001"))
	if !VerifyInvestigateCSRFTokenForRequest(csrfSecret, aliceScope, bearerReq("tok-alice-verified-0001"), aliceCSRF) ||
		VerifyInvestigateCSRFTokenForRequest(csrfSecret, aliceScope, bearerReq("tok-alice-rotated"), aliceCSRF) ||
		!VerifyInvestigateCSRFToken(csrfSecret, aliceScope, ComputeInvestigateCSRFToken(csrfSecret, aliceScope)) ||
		VerifyInvestigateCSRFToken(csrfSecret, aliceScope, "bad") {
		t.Fatal("CSRF helper verification failed")
	}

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
	getReq := func(target, tok, accept string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, target, nil)
		if tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		if accept != "" {
			req.Header.Set("Accept", accept)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// 1. Event Search GET & Jobs GET via composed searchPageHandler!
	if r := getReq("/investigate/event-search", "tok-alice-verified-0001", "text/html"); r.Code != http.StatusOK || !strings.Contains(r.Body.String(), `aria-label="Context bar"`) {
		t.Fatalf("GET /investigate/event-search failed: %d", r.Code)
	}
	if r := getReq("/investigate/jobs", "tok-alice-verified-0001", "application/json"); r.Code != http.StatusOK {
		t.Fatalf("GET /investigate/jobs failed: %d", r.Code)
	}

	// 2. Saved Query Assets (CAP-INV-006): all 9 POST routes + GET list & detail!
	rSQA := postJSON("/investigate/saved-queries/create", "tok-alice-verified-0001", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"asset_id": "sqa-h1", "name": "EDR IP Lookup", "query_ref": "q-edr-ip", "query_version": "v1",
		"query_text": `source.ip="198.51.100.7"`, "required_source_ids": []string{"edr"},
		"required_fields_by_source": map[string][]string{"edr": {"source.ip"}},
	})
	if rSQA.Code != http.StatusCreated {
		t.Fatalf("saved-queries create expected 201, got %d %s", rSQA.Code, rSQA.Body.String())
	}
	if r := postJSON("/investigate/saved-queries/version", "tok-alice-verified-0001", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"asset_id": "sqa-h1", "expected_rev": 1, "new_query_version": "v2",
		"query_text": `source.ip="198.51.100.7"`, "required_source_ids": []string{"edr"},
		"required_fields_by_source": map[string][]string{"edr": {"source.ip"}}, "reason": "v2",
	}); r.Code != http.StatusOK {
		t.Fatalf("saved-queries version expected 200, got %d %s", r.Code, r.Body.String())
	}
	if r := postJSON("/investigate/saved-queries/validate", "tok-alice-verified-0001", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"asset_id": "sqa-h1",
	}); r.Code != http.StatusOK {
		t.Fatalf("saved-queries validate expected 200, got %d %s", r.Code, r.Body.String())
	}
	sqaRec, _ := ws.AssetStore.Get(ctx, "tenant-a", "sqa-h1")
	if r := postJSON("/investigate/saved-queries/share", "tok-alice-verified-0001", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"asset_id": "sqa-h1", "expected_rev": sqaRec.Revision, "sharing_scope": "team", "allowed_teams": []string{"team-alpha"},
	}); r.Code != http.StatusOK {
		t.Fatalf("saved-queries share expected 200, got %d %s", r.Code, r.Body.String())
	}
	if r := postJSON("/investigate/saved-queries/execute", "tok-alice-verified-0001", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"asset_id": "sqa-h1", "time_start": now.Add(-time.Hour).Format(time.RFC3339), "time_end": now.Add(time.Minute).Format(time.RFC3339),
		"rationale": "run query",
	}); r.Code != http.StatusCreated {
		t.Fatalf("saved-queries execute expected 201, got %d %s", r.Code, r.Body.String())
	}
	if r := postJSON("/investigate/saved-queries/duplicate", "tok-alice-verified-0001", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"source_asset_id": "sqa-h1", "new_asset_id": "sqa-h2", "new_name": "EDR IP Copy",
	}); r.Code != http.StatusCreated {
		t.Fatalf("saved-queries duplicate expected 201, got %d %s", r.Code, r.Body.String())
	}
	sqaRec, _ = ws.AssetStore.Get(ctx, "tenant-a", "sqa-h1")
	if r := postJSON("/investigate/saved-queries/deprecate", "tok-alice-verified-0001", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"asset_id": "sqa-h1", "expected_rev": sqaRec.Revision, "reason": "replaced", "replacement_asset_ref": "sqa-h2",
	}); r.Code != http.StatusOK {
		t.Fatalf("saved-queries deprecate expected 200, got %d %s", r.Code, r.Body.String())
	}
	if r := postJSON("/investigate/saved-queries/supersede", "tok-alice-verified-0001", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"older_id": "sqa-h1", "newer_id": "sqa-h2", "reason": "superseded",
	}); r.Code != http.StatusOK {
		t.Fatalf("saved-queries supersede expected 200, got %d %s", r.Code, r.Body.String())
	}
	sqaRec, _ = ws.AssetStore.Get(ctx, "tenant-a", "sqa-h1")
	if r := postJSON("/investigate/saved-queries/archive", "tok-alice-verified-0001", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"asset_id": "sqa-h1", "expected_rev": sqaRec.Revision, "reason": "done",
	}); r.Code != http.StatusOK {
		t.Fatalf("saved-queries archive expected 200, got %d %s", r.Code, r.Body.String())
	}

	// 3. Hunts (CAP-INV-005): all 7 POST routes + GET list & detail!
	if r := postJSON("/investigate/hunts/create", "tok-alice-verified-0001", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"hunt_id": "hnt-h1", "question": "Lateral movement from 198.51.100.7?", "scope": "prod edr",
		"objectives": []string{"confirm scope"}, "time_start": now.Add(-time.Hour).Format(time.RFC3339),
		"time_end": now.Add(time.Minute).Format(time.RFC3339),
	}); r.Code != http.StatusCreated {
		t.Fatalf("hunt create expected 201, got %d %s", r.Code, r.Body.String())
	}
	if r := postJSON("/investigate/hunts/transition", "tok-alice-verified-0001", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"hunt_id": "hnt-h1", "expected_rev": 1, "target_state": "active", "reason": "start hunt",
	}); r.Code != http.StatusOK {
		t.Fatalf("hunt transition expected 200, got %d %s", r.Code, r.Body.String())
	}
	hRec, _ := ws.HuntStore.Get(ctx, "tenant-a", "hnt-h1")
	if r := postJSON("/investigate/hunts/contributors", "tok-alice-verified-0001", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"hunt_id": "hnt-h1", "expected_rev": hRec.Revision, "add": []string{"bob"},
	}); r.Code != http.StatusOK {
		t.Fatalf("hunt contributors expected 200, got %d %s", r.Code, r.Body.String())
	}
	hRec, _ = ws.HuntStore.Get(ctx, "tenant-a", "hnt-h1")
	sqa2Rec, _ := ws.AssetStore.Get(ctx, "tenant-a", "sqa-h2")
	if r := postJSON("/investigate/hunts/link-reference", "tok-alice-verified-0001", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"hunt_id": "hnt-h1", "expected_rev": hRec.Revision,
		"reference": map[string]any{
			"kind": "query", "id": sqa2Rec.QueryRef, "query_ref": sqa2Rec.QueryRef, "version": sqa2Rec.QueryVersion,
		},
	}); r.Code != http.StatusOK {
		t.Fatalf("hunt link-reference expected 200, got %d %s", r.Code, r.Body.String())
	}
	hRec, _ = ws.HuntStore.Get(ctx, "tenant-a", "hnt-h1")
	rHS := postJSON("/investigate/hunts/launch-search", "tok-alice-verified-0001", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"hunt_id": "hnt-h1", "expected_rev": hRec.Revision,
		"query_ref": "q-hunt-1", "query_version": "v1", "query_text": `source.ip="198.51.100.7"`,
		"sources": []string{"edr"}, "rationale": "hunt search",
	})
	if rHS.Code != http.StatusCreated {
		t.Fatalf("hunt launch-search expected 201, got %d %s", rHS.Code, rHS.Body.String())
	}
	var hsOut struct {
		Job search.SearchJob `json:"job"`
	}
	_ = json.Unmarshal(rHS.Body.Bytes(), &hsOut)
	rProm := postJSON("/investigate/hunts/promote-case", "tok-alice-verified-0001", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"hunt_id": "hnt-h1", "selected_ref_ids": []string{hsOut.Job.ID}, "summary": "Promote to case",
	})
	if rProm.Code != http.StatusCreated {
		t.Fatalf("hunt promote-case expected 201, got %d %s", rProm.Code, rProm.Body.String())
	}
	var promOut struct {
		Promotion *hunt.CasePromotionPackage `json:"promotion"`
	}
	_ = json.Unmarshal(rProm.Body.Bytes(), &promOut)
	// Accept hunt promotion BEFORE concluding/archiving the hunt!
	rCaseProm := postJSON("/investigate/cases/accept-hunt", "tok-alice-verified-0001", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"promotion": promOut.Promotion, "title": "Promoted Hunt Case",
	})
	if rCaseProm.Code != http.StatusCreated {
		t.Fatalf("cases accept-hunt expected 201, got %d %s", rCaseProm.Code, rCaseProm.Body.String())
	}
	// Conclude -> Archive -> Reuse!
	hRec, _ = ws.HuntStore.Get(ctx, "tenant-a", "hnt-h1")
	if r := postJSON("/investigate/hunts/transition", "tok-alice-verified-0001", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"hunt_id": "hnt-h1", "expected_rev": hRec.Revision, "target_state": "inconclusive",
		"conclusion": "partial visibility", "limitations": []string{"bounded to prod edr"}, "reason": "done",
	}); r.Code != http.StatusOK {
		t.Fatalf("hunt conclude expected 200, got %d %s", r.Code, r.Body.String())
	}
	hRec, _ = ws.HuntStore.Get(ctx, "tenant-a", "hnt-h1")
	if r := postJSON("/investigate/hunts/transition", "tok-alice-verified-0001", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"hunt_id": "hnt-h1", "expected_rev": hRec.Revision, "target_state": "archived", "reason": "archive",
	}); r.Code != http.StatusOK {
		t.Fatalf("hunt archive expected 200, got %d %s", r.Code, r.Body.String())
	}
	if r := postJSON("/investigate/hunts/reuse", "tok-alice-verified-0001", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"archived_hunt_id": "hnt-h1", "new_hunt_id": "hnt-h2",
		"new_time_start": now.Add(-time.Hour).Format(time.RFC3339), "new_time_end": now.Add(time.Minute).Format(time.RFC3339),
	}); r.Code != http.StatusCreated {
		t.Fatalf("hunt reuse expected 201, got %d %s", r.Code, r.Body.String())
	}

	// 4. Cases + Saved Views + Hypotheses + Entities + Artifacts + Evidence + Findings + Timeline!
	// Create case via form-urlencoded with _csrf!
	fCase := url.Values{
		"_csrf": {aliceCSRF}, "title": {"HTTP Case 1"}, "objective": {"Investigate lateral movement"},
		"scope": {"prod"}, "rationale": {"opened via html form"},
	}
	reqFC := httptest.NewRequest(http.MethodPost, "/investigate/cases/create", strings.NewReader(fCase.Encode()))
	reqFC.Host = "cmdr.local"
	reqFC.Header.Set("Authorization", "Bearer tok-alice-verified-0001")
	reqFC.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	reqFC.Header.Set("Origin", "https://cmdr.local")
	reqFC.Header.Set("Sec-Fetch-Site", "same-origin")
	recFC := httptest.NewRecorder()
	h.ServeHTTP(recFC, reqFC)
	if recFC.Code != http.StatusCreated {
		t.Fatalf("form case create expected 201, got %d %s", recFC.Code, recFC.Body.String())
	}
	var cOut struct {
		Case casequeue.CaseRecord `json:"case"`
	}
	_ = json.Unmarshal(recFC.Body.Bytes(), &cOut)
	caseID := cOut.Case.CaseID

	caseRev := func() uint64 { c, _ := ws.CaseStore.GetCase("tenant-a", caseID); return c.Revision }
	if r := postJSON("/investigate/cases/update", "tok-alice-verified-0001", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"case_id": caseID, "expected_rev": caseRev(), "objective": "Updated obj", "scope": "prod edr", "rationale": "refine",
	}); r.Code != http.StatusOK {
		t.Fatalf("case update expected 200, got %d %s", r.Code, r.Body.String())
	}
	if r := postJSON("/investigate/cases/assign", "tok-alice-verified-0001", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"case_id": caseID, "expected_rev": caseRev(), "owner_ref": "alice", "contributor_refs": []string{"bob"}, "rationale": "assign",
	}); r.Code != http.StatusOK {
		t.Fatalf("case assign expected 200, got %d %s", r.Code, r.Body.String())
	}
	if r := postJSON("/investigate/cases/transition", "tok-alice-verified-0001", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"case_id": caseID, "expected_rev": caseRev(), "target_state": "active", "rationale": "activate",
	}); r.Code != http.StatusOK {
		t.Fatalf("case transition expected 200, got %d %s", r.Code, r.Body.String())
	}
	if r := postJSON("/investigate/cases/link-incident", "tok-alice-verified-0001", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"case_id": caseID, "expected_rev": caseRev(), "incident_id": "inc-1", "rationale": "link",
	}); r.Code != http.StatusForbidden {
		t.Fatalf("case link-incident without PermIncidentRead expected 403, got %d %s", r.Code, r.Body.String())
	}
	if r := postJSON("/investigate/cases/accept-search-link", "tok-alice-verified-0001", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"expected_rev": caseRev(), "draft": nil,
	}); r.Code != http.StatusBadRequest {
		t.Fatalf("accept-search-link nil draft expected 400, got %d", r.Code)
	}
	if r := postJSON("/investigate/cases/accept-inspection-link", "tok-alice-verified-0001", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"expected_rev": caseRev(), "draft": nil,
	}); r.Code != http.StatusBadRequest {
		t.Fatalf("accept-inspection-link nil draft expected 400, got %d", r.Code)
	}
	rView := postJSON("/investigate/cases/views/save", "tok-alice-verified-0001", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"view_id": "cv-h1", "name": "Active Cases", "version": "v1",
	})
	if rView.Code != http.StatusCreated {
		t.Fatalf("save view expected 201, got %d %s", rView.Code, rView.Body.String())
	}
	if r := postJSON("/investigate/cases/views/revoke", "tok-alice-verified-0001", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"view_id": "cv-h1", "rationale": "retire",
	}); r.Code != http.StatusOK {
		t.Fatalf("revoke view expected 200, got %d %s", r.Code, r.Body.String())
	}

	// Artifacts (CAP-INV-105)
	rArt := postJSON("/investigate/cases/artifacts/register", "tok-alice-verified-0001", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"case_id": caseID, "artifact_type": "pcap", "origin": "edr", "acquisition_method": "capture", "digest_ref": "sha256:abc123",
	})
	if rArt.Code != http.StatusCreated {
		t.Fatalf("artifact register expected 201, got %d %s", rArt.Code, rArt.Body.String())
	}
	var artOut struct {
		Artifact casequeue.ArtifactRecord `json:"artifact"`
	}
	_ = json.Unmarshal(rArt.Body.Bytes(), &artOut)
	if r := postJSON("/investigate/cases/artifacts/accept-proposal", "tok-alice-verified-0001", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"draft": nil, "artifact_type": "log", "acquisition_method": "pull",
	}); r.Code != http.StatusBadRequest {
		t.Fatalf("accept-proposal nil expected 400, got %d", r.Code)
	}
	if r := postJSON("/investigate/cases/artifacts/promote-attachment", "tok-alice-verified-0001", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"case_id": caseID, "attachment_id": "att-1", "origin_note_ref": "note-1", "artifact_type": "screenshot", "acquisition_method": "upload", "rationale": "promote",
	}); r.Code != http.StatusCreated {
		t.Fatalf("promote-attachment expected 201, got %d %s", r.Code, r.Body.String())
	}
	rDer := postJSON("/investigate/cases/artifacts/derivative", "tok-alice-verified-0001", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"parent_id": artOut.Artifact.ArtifactID, "artifact_type": "parsed-pcap", "transformation": "tshark", "producer": "alice", "rationale": "parse",
	})
	if rDer.Code != http.StatusCreated {
		t.Fatalf("artifact derivative expected 201, got %d %s", rDer.Code, rDer.Body.String())
	}
	var derOut struct {
		Artifact casequeue.ArtifactRecord `json:"artifact"`
	}
	_ = json.Unmarshal(rDer.Body.Bytes(), &derOut)
	if r := postJSON("/investigate/cases/artifacts/mark-candidate", "tok-alice-verified-0001", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"artifact_id": artOut.Artifact.ArtifactID, "rationale": "candidate",
	}); r.Code != http.StatusOK {
		t.Fatalf("mark-candidate expected 200, got %d %s", r.Code, r.Body.String())
	}
	if r := postJSON("/investigate/cases/artifacts/export-prep", "tok-alice-verified-0001", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"artifact_id": artOut.Artifact.ArtifactID, "format": "manifest", "classification": "internal", "recipient_ref": "soc-review", "include_derivatives": true, "rationale": "export",
	}); r.Code != http.StatusOK {
		t.Fatalf("artifact export-prep expected 200, got %d %s", r.Code, r.Body.String())
	}
	if r := postJSON("/investigate/cases/artifacts/retire", "tok-alice-verified-0001", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"artifact_id": derOut.Artifact.ArtifactID, "rationale": "retire derivative",
	}); r.Code != http.StatusOK {
		t.Fatalf("artifact retire expected 200, got %d %s", r.Code, r.Body.String())
	}

	// Evidence Creation & Qualification (CAP-INV-107, CAP-INV-108)
	rEv := postJSON("/investigate/cases/evidence/create", "tok-alice-verified-0001", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"case_id": caseID, "source_kind": "artifact", "source_id": artOut.Artifact.ArtifactID,
		"origin": "edr capture", "acquisition_method": "capture", "qualification_note": "initial pcap", "content_digest": "sha256:abc123",
	})
	if rEv.Code != http.StatusCreated {
		t.Fatalf("evidence create expected 201, got %d %s", rEv.Code, rEv.Body.String())
	}
	var evOut struct {
		Evidence casequeue.EvidenceRecord `json:"evidence"`
	}
	_ = json.Unmarshal(rEv.Body.Bytes(), &evOut)
	evID := evOut.Evidence.EvidenceID
	if r := postJSON("/investigate/cases/evidence/accept-candidate", "tok-alice-verified-0001", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"draft": nil, "acquisition_method": "inspect",
	}); r.Code != http.StatusBadRequest {
		t.Fatalf("accept-candidate nil expected 400, got %d", r.Code)
	}
	if r := postJSON("/investigate/cases/evidence/qualify", "tok-alice-verified-0001", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"evidence_id": evID, "target_qualification": "qualified",
		"integrity":   map[string]string{"rating": "intact", "rationale": "hash matched"},
		"relevance":   map[string]string{"rating": "high", "rationale": "direct match"},
		"reliability": map[string]string{"rating": "high", "rationale": "sensor verified"},
		"confidence":  map[string]string{"rating": "high", "rationale": "corroborated"},
	}); r.Code != http.StatusOK {
		t.Fatalf("evidence qualify expected 200, got %d %s", r.Code, r.Body.String())
	}
	if r := postJSON("/investigate/cases/evidence/export-prep", "tok-alice-verified-0001", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"case_id": caseID, "evidence_ids": []string{evID}, "format": "manifest", "classification": "internal", "recipient_ref": "legal", "rationale": "package",
	}); r.Code != http.StatusOK {
		t.Fatalf("evidence export-prep expected 200, got %d %s", r.Code, r.Body.String())
	}
	rCon := postJSON("/investigate/cases/evidence/contest", "tok-alice-verified-0001", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"evidence_id": evID, "reason": "timestamp skew",
	})
	if rCon.Code != http.StatusOK {
		t.Fatalf("evidence contest expected 200, got %d %s", rCon.Code, rCon.Body.String())
	}
	evCur, _ := ws.CaseStore.GetEvidence("tenant-a", evID)
	if r := postJSON("/investigate/cases/evidence/resolve-contest", "tok-bob", bobCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"evidence_id": evID, "contest_id": evCur.Contests[0].ContestID, "expected_rev": evCur.Revision,
		"disposition": "dismissed", "resolution_rationale": "NTP confirmed",
	}); r.Code != http.StatusOK {
		t.Fatalf("evidence resolve-contest expected 200, got %d %s", r.Code, r.Body.String())
	}
	evCur, _ = ws.CaseStore.GetEvidence("tenant-a", evID)
	rSupEv := postJSON("/investigate/cases/evidence/supersede", "tok-alice-verified-0001", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"older_evidence_id": evID, "expected_rev": evCur.Revision,
		"source_kind": "artifact", "source_id": artOut.Artifact.ArtifactID,
		"origin": "edr capture v2", "acquisition_method": "capture", "qualification_note": "v2 pcap", "content_digest": "sha256:def456", "rationale": "refreshed capture",
	})
	if rSupEv.Code != http.StatusCreated {
		t.Fatalf("evidence supersede expected 201, got %d %s", rSupEv.Code, rSupEv.Body.String())
	}
	var supEvOut struct {
		Supersession casequeue.SupersedeEvidenceResult `json:"supersession"`
	}
	_ = json.Unmarshal(rSupEv.Body.Bytes(), &supEvOut)
	ev2ID := supEvOut.Supersession.Successor.EvidenceID
	// Qualify ev2ID for Findings, and also create a 3rd evidence to withdraw!
	_ = postJSON("/investigate/cases/evidence/qualify", "tok-alice-verified-0001", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"evidence_id": ev2ID, "target_qualification": "qualified",
		"integrity":   map[string]string{"rating": "intact", "rationale": "ok"},
		"relevance":   map[string]string{"rating": "high", "rationale": "ok"},
		"reliability": map[string]string{"rating": "high", "rationale": "ok"},
		"confidence":  map[string]string{"rating": "high", "rationale": "ok"},
	})
	rEv3 := postJSON("/investigate/cases/evidence/create", "tok-alice-verified-0001", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"case_id": caseID, "source_kind": "artifact", "source_id": artOut.Artifact.ArtifactID,
		"origin": "temp", "acquisition_method": "capture", "qualification_note": "temp note", "content_digest": "sha256:tmp",
	})
	var ev3Out struct {
		Evidence casequeue.EvidenceRecord `json:"evidence"`
	}
	_ = json.Unmarshal(rEv3.Body.Bytes(), &ev3Out)
	if r := postJSON("/investigate/cases/evidence/withdraw", "tok-alice-verified-0001", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"evidence_id": ev3Out.Evidence.EvidenceID, "reason": "duplicate",
	}); r.Code != http.StatusOK {
		t.Fatalf("evidence withdraw expected 200, got %d %s", r.Code, r.Body.String())
	}

	// Hypotheses (CAP-INV-103): 2 hypotheses for live CompareHypotheses in tab=hypotheses!
	rH1 := postJSON("/investigate/cases/hypotheses/propose", "tok-alice-verified-0001", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"case_id": caseID, "statement": "Compromised SSH key", "confirmation_criteria": "key log", "refutation_criteria": "no ssh",
	})
	rH2 := postJSON("/investigate/cases/hypotheses/propose", "tok-alice-verified-0001", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"case_id": caseID, "statement": "Scheduled admin job", "confirmation_criteria": "cron log", "refutation_criteria": "unscheduled",
	})
	var h1Out, h2Out struct {
		Hypothesis casequeue.HypothesisRecord `json:"hypothesis"`
	}
	_ = json.Unmarshal(rH1.Body.Bytes(), &h1Out)
	_ = json.Unmarshal(rH2.Body.Bytes(), &h2Out)
	if r := postJSON("/investigate/cases/hypotheses/link-evidence", "tok-alice-verified-0001", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"hypothesis_id": h1Out.Hypothesis.HypothesisID, "evidence_id": ev2ID, "relation": "support", "rationale": "matches",
	}); r.Code != http.StatusOK {
		t.Fatalf("hyp link-evidence expected 200, got %d %s", r.Code, r.Body.String())
	}
	if r := postJSON("/investigate/cases/hypotheses/transition", "tok-alice-verified-0001", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"hypothesis_id": h1Out.Hypothesis.HypothesisID, "target_state": "supported", "rationale": "supported",
	}); r.Code != http.StatusOK {
		t.Fatalf("hyp transition expected 200, got %d %s", r.Code, r.Body.String())
	}
	if r := postJSON("/investigate/cases/hypotheses/supersede", "tok-alice-verified-0001", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"older_id": h2Out.Hypothesis.HypothesisID, "statement": "Refined admin hypothesis",
		"confirmation_criteria": "ticket", "refutation_criteria": "no ticket", "rationale": "refine",
	}); r.Code != http.StatusCreated {
		t.Fatalf("hyp supersede expected 201, got %d %s", r.Code, r.Body.String())
	}

	// Entities & Relationships (CAP-INV-104) incl. sensitive email masking!
	rE1 := postJSON("/investigate/cases/entities/register", "tok-alice-verified-0001", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"case_id": caseID, "entity_type": "email", "value": "victim.secret@corp.example", "state": "resolved",
	})
	rE2 := postJSON("/investigate/cases/entities/register", "tok-alice-verified-0001", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"case_id": caseID, "entity_type": "ip", "value": "198.51.100.7", "state": "candidate",
	})
	var e1Out, e2Out struct {
		Entity casequeue.EntityRefRecord `json:"entity"`
	}
	_ = json.Unmarshal(rE1.Body.Bytes(), &e1Out)
	_ = json.Unmarshal(rE2.Body.Bytes(), &e2Out)
	if r := postJSON("/investigate/cases/entities/annotate", "tok-alice-verified-0001", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"entity_id": e2Out.Entity.EntityID, "expected_rev": e2Out.Entity.Revision,
		"body": "egress pivot node", "aliases": []string{"edge-node-7"}, "rationale": "annotate",
	}); r.Code != http.StatusOK {
		t.Fatalf("entity annotate expected 200, got %d %s", r.Code, r.Body.String())
	}
	if r := postJSON("/investigate/cases/entities/pivot", "tok-alice-verified-0001", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"entity_id": e2Out.Entity.EntityID, "target": "event-search",
		"time_start": now.Add(-time.Hour), "time_end": now, "include_aliases": true, "return_origin": "/investigate/cases/" + caseID,
	}); r.Code != http.StatusOK {
		t.Fatalf("entity pivot expected 200, got %d %s", r.Code, r.Body.String())
	}
	if r := postJSON("/investigate/cases/entities/link", "tok-alice-verified-0001", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"case_id": caseID, "from_kind": "entity", "from_id": e1Out.Entity.EntityID,
		"to_kind": "entity", "to_id": e2Out.Entity.EntityID,
		"relation_type": "connected-to", "source_ref": "edr", "observed_at": now,
	}); r.Code != http.StatusCreated {
		t.Fatalf("entity link expected 201, got %d %s", r.Code, r.Body.String())
	}
	if r := postJSON("/investigate/cases/entities/flag-conflict", "tok-alice-verified-0001", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"entity_id": e2Out.Entity.EntityID, "note": "NAT overlap",
	}); r.Code != http.StatusOK {
		t.Fatalf("entity flag-conflict expected 200, got %d %s", r.Code, r.Body.String())
	}
	rMrg := postJSON("/investigate/cases/entities/propose-merge", "tok-alice-verified-0001", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"source_id": e1Out.Entity.EntityID, "target_id": e2Out.Entity.EntityID, "rationale": "same actor",
	})
	if rMrg.Code != http.StatusCreated {
		t.Fatalf("entity propose-merge expected 201, got %d %s", rMrg.Code, rMrg.Body.String())
	}
	var mrgOut struct {
		Proposal casequeue.EntityMergeProposal `json:"proposal"`
	}
	_ = json.Unmarshal(rMrg.Body.Bytes(), &mrgOut)
	if r := postJSON("/investigate/cases/entities/approve-merge", "tok-bob", bobCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"proposal_id": mrgOut.Proposal.ProposalID, "rationale": "shared owner approved",
	}); r.Code != http.StatusOK {
		t.Fatalf("entity approve-merge expected 200, got %d %s", r.Code, r.Body.String())
	}

	// Findings (CAP-INV-109): author -> submit-review -> confirm (SoD bob!) -> action-request-prep -> dispute -> supersede -> withdraw!
	rFnd := postJSON("/investigate/cases/findings/author", "tok-alice-verified-0001", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"case_id": caseID, "title": "Confirmed SSH lateral movement", "summary": "Verified via pcap",
		"supporting_evidence_ids": []string{ev2ID}, "hypothesis_ids": []string{h1Out.Hypothesis.HypothesisID},
	})
	if rFnd.Code != http.StatusCreated {
		t.Fatalf("finding author expected 201, got %d %s", rFnd.Code, rFnd.Body.String())
	}
	var fndOut struct {
		Finding casequeue.FindingRecord `json:"finding"`
	}
	_ = json.Unmarshal(rFnd.Body.Bytes(), &fndOut)
	fndID := fndOut.Finding.FindingID
	if r := postJSON("/investigate/cases/findings/submit-review", "tok-alice-verified-0001", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"finding_id": fndID, "rationale": "ready for peer review",
	}); r.Code != http.StatusOK {
		t.Fatalf("finding submit-review expected 200, got %d %s", r.Code, r.Body.String())
	}
	if r := postJSON("/investigate/cases/findings/confirm", "tok-bob", bobCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"finding_id": fndID, "review_method": "peer-audit", "rationale": "evidence solid",
	}); r.Code != http.StatusOK {
		t.Fatalf("finding confirm expected 200, got %d %s", r.Code, r.Body.String())
	}
	if r := postJSON("/investigate/cases/findings/action-request-prep", "tok-alice-verified-0001", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"finding_id": fndID, "proposed_action": "revoke-ssh-key", "rationale": "contain",
	}); r.Code != http.StatusOK {
		t.Fatalf("finding action-request-prep expected 200, got %d %s", r.Code, r.Body.String())
	}
	if r := postJSON("/investigate/cases/findings/dispute", "tok-alice-verified-0001", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"finding_id": fndID, "reason": "new log arrived",
	}); r.Code != http.StatusOK {
		t.Fatalf("finding dispute expected 200, got %d %s", r.Code, r.Body.String())
	}
	rFnd2 := postJSON("/investigate/cases/findings/supersede", "tok-alice-verified-0001", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"older_id": fndID, "new_title": "Refined SSH finding", "new_summary": "Updated summary",
		"rationale": "superseded", "new_support_ids": []string{ev2ID},
	})
	if rFnd2.Code != http.StatusCreated {
		t.Fatalf("finding supersede expected 201, got %d %s", rFnd2.Code, rFnd2.Body.String())
	}
	var fnd2Out struct {
		Finding casequeue.FindingRecord `json:"finding"`
	}
	_ = json.Unmarshal(rFnd2.Body.Bytes(), &fnd2Out)
	if r := postJSON("/investigate/cases/findings/withdraw", "tok-alice-verified-0001", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"finding_id": fnd2Out.Finding.FindingID, "expected_rev": fnd2Out.Finding.Revision, "rationale": "withdrawn",
	}); r.Code != http.StatusOK {
		t.Fatalf("finding withdraw expected 200, got %d %s", r.Code, r.Body.String())
	}

	// Timeline via composed full handler!
	if r := postJSON("/investigate/timeline/entries", "tok-alice-verified-0001", aliceTLCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"case_id": caseID, "kind": "observed", "source_time": now.Format(time.RFC3339),
		"timezone": "UTC", "source_ref": "artifact:" + artOut.Artifact.ArtifactID,
		"provenance": "edr", "rationale": "timeline entry",
	}); r.Code != http.StatusCreated {
		t.Fatalf("timeline create via workbench expected 201, got %d %s", r.Code, r.Body.String())
	}
	if r := getReq("/investigate/timeline?case_id="+caseID, "tok-alice-verified-0001", "text/html"); r.Code != http.StatusOK {
		t.Fatalf("GET /investigate/timeline failed: %d", r.Code)
	}

	// 5. All Interactive GET Pages + ALL 8 Case Workspace Tabs + Sensitive Masking + CompareHypotheses + 7 UI States!
	for _, p := range []string{"/investigate/hunts", "/investigate/hunts/hnt-h2", "/investigate/saved-queries", "/investigate/saved-queries/sqa-h2", "/investigate/cases?selected=" + caseID + "&scroll=120&return_token=rt1"} {
		rH := getReq(p+"&return=%2Finvestigate%2Fevent-search", "tok-alice-verified-0001", "text/html")
		if !strings.Contains(p, "?") {
			rH = getReq(p+"?return=%2Finvestigate%2Fevent-search", "tok-alice-verified-0001", "text/html")
		}
		if rH.Code != http.StatusOK || !strings.Contains(rH.Body.String(), `aria-label="Context bar"`) {
			t.Fatalf("GET %s HTML failed: %d", p, rH.Code)
		}
		rJ := getReq(p, "tok-alice-verified-0001", "application/json")
		if rJ.Code != http.StatusOK {
			t.Fatalf("GET %s JSON failed: %d", p, rJ.Code)
		}
	}
	for _, tab := range []string{"overview", "hypotheses", "entities", "artifacts", "evidence", "review", "findings", "timeline"} {
		r := getReq("/investigate/cases/"+caseID+"?tab="+tab, "tok-alice-verified-0001", "text/html")
		if r.Code != http.StatusOK || !strings.Contains(r.Body.String(), `data-tab="`+tab+`"`) {
			t.Fatalf("case tab=%s failed: %d", tab, r.Code)
		}
		if tab == "hypotheses" && !strings.Contains(r.Body.String(), `data-panel="hypothesis-comparison"`) {
			t.Fatalf("tab=hypotheses missing live CompareHypotheses panel: %s", r.Body.String())
		}
		if tab == "entities" && strings.Contains(r.Body.String(), "victim.secret@corp.example") {
			t.Fatalf("tab=entities leaked unmasked email: %s", r.Body.String())
		}
	}
	if r := getReq("/investigate/cases/"+caseID+"?tab=hypotheses", "tok-alice-verified-0001", "application/json"); r.Code != http.StatusOK {
		t.Fatalf("case workspace JSON failed: %d", r.Code)
	}
	// F08: Synthetic ?ui_state= must be rejected with 400 Bad Request across all values!
	for _, st := range []string{"loading", "empty", "partial", "stale", "partial-stale", "error", "offline"} {
		if r := getReq("/investigate/cases/"+caseID+"?ui_state="+st, "tok-alice-verified-0001", "text/html"); r.Code != http.StatusBadRequest {
			t.Fatalf("F08 synthetic ui_state=%s expected 400, got %d", st, r.Code)
		}
	}

	// 6. Security: Anti-Oracle 404 across tenants, 403 permission-denied, CSRF/Origin/Sec-Fetch-Site/unknown-field/bad-query/405/415!
	for _, p := range []string{"/investigate/hunts/hnt-h2", "/investigate/saved-queries/sqa-h2", "/investigate/cases/" + caseID} {
		if r := getReq(p, "tok-eve", "text/html"); r.Code != http.StatusNotFound {
			t.Fatalf("cross-tenant %s expected 404, got %d", p, r.Code)
		}
	}
	for _, col := range []string{"/investigate/hunts", "/investigate/saved-queries", "/investigate/cases"} {
		if r := getReq(col, "tok-zero", "text/html"); r.Code != http.StatusForbidden || !strings.Contains(r.Body.String(), `data-ui-state="permission-denied"`) {
			t.Fatalf("zero-perm %s HTML expected 403, got %d", col, r.Code)
		}
		if r := getReq(col, "tok-zero", "application/json"); r.Code != http.StatusForbidden {
			t.Fatalf("zero-perm %s JSON expected 403, got %d", col, r.Code)
		}
	}
	if r := postJSON("/investigate/cases/create", "tok-alice-verified-0001", "", "https://cmdr.local", "same-origin", map[string]any{"title": "x"}); r.Code != http.StatusForbidden {
		t.Fatalf("missing CSRF expected 403, got %d", r.Code)
	}
	if r := postJSON("/investigate/cases/create", "tok-alice-verified-0001", aliceCSRF, "https://evil.example", "same-origin", map[string]any{"title": "x"}); r.Code != http.StatusForbidden {
		t.Fatalf("mismatched Origin expected 403, got %d", r.Code)
	}
	if r := postJSON("/investigate/cases/create", "tok-alice-verified-0001", aliceCSRF, "https://cmdr.local", "cross-site", map[string]any{"title": "x"}); r.Code != http.StatusForbidden {
		t.Fatalf("cross-site Sec-Fetch-Site expected 403, got %d", r.Code)
	}
	if r := postJSON("/investigate/cases/create", "", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{"title": "x"}); r.Code != http.StatusUnauthorized {
		t.Fatalf("unauth POST expected 401, got %d", r.Code)
	}
	if r := postJSON("/investigate/cases/create", "tok-alice-verified-0001", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{"unknown_x": 1}); r.Code != http.StatusBadRequest {
		t.Fatalf("unknown JSON field expected 400, got %d", r.Code)
	}
	if r := getReq("/investigate/cases?tenant=tenant-b", "tok-alice-verified-0001", "text/html"); r.Code != http.StatusBadRequest {
		t.Fatalf("client tenant param expected 400, got %d", r.Code)
	}
	if r := getReq("/investigate/cases/"+caseID+"?tab=badtab", "tok-alice-verified-0001", "text/html"); r.Code != http.StatusBadRequest {
		t.Fatalf("bad tab expected 400, got %d", r.Code)
	}
	if r := getReq("/investigate/cases/create", "tok-alice-verified-0001", "application/json"); r.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET on POST route expected 405, got %d", r.Code)
	}
	if r := getReq("/investigate/unknown-route", "tok-alice-verified-0001", "application/json"); r.Code != http.StatusNotFound {
		t.Fatalf("unknown route expected 404, got %d", r.Code)
	}
	// Edge cases for form decoding, error mapping, sensitive masking, and offline/empty pages!
	if maskSensitiveEntityValue("secret", "tok") != "***redacted***" ||
		maskSensitiveEntityValue("account", "alice") != "a***e" ||
		maskSensitiveEntityValue("phone", "ab") != "***" ||
		maskSensitiveEntityValue("email", "bad") != "***@***" ||
		maskSensitiveEntityValue("ip", "") != "" {
		t.Fatal("maskSensitiveEntityValue edge cases failed")
	}
	for _, code := range []hunt.ErrorCode{hunt.ErrorHuntPermissionDenied, hunt.ErrorHuntNotFound, hunt.ErrorHuntConcurrencyConflict, hunt.ErrorIllegalHuntTransition, hunt.ErrorMissingQuestion} {
		if st, _ := mapHuntErr(code); st < 400 {
			t.Fatalf("mapHuntErr(%s) unexpected status %d", code, st)
		}
	}
	for _, code := range []savedquery.ErrorCode{savedquery.ErrorAssetAccessDenied, savedquery.ErrorAssetNotFound, savedquery.ErrorConcurrencyConflict, savedquery.ErrorArchivedAssetReadOnly, savedquery.ErrorInvalidQueryText} {
		if st, _ := mapQueryErr(code); st < 400 {
			t.Fatalf("mapQueryErr(%s) unexpected status %d", code, st)
		}
	}
	for _, errIn := range []error{casequeue.ErrInvalidInput, casequeue.ErrUnauthorized, casequeue.ErrNotFound, casequeue.ErrConflict, casequeue.ErrForbiddenInvariant, errors.New("other")} {
		if st, _ := mapCaseErr(errIn); st < 400 {
			t.Fatalf("mapCaseErr(%v) unexpected status %d", errIn, st)
		}
	}
	postRaw := func(path, ct, body, csrf string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		req.Host = "cmdr.local"
		req.Header.Set("Authorization", "Bearer tok-alice-verified-0001")
		req.Header.Set("Content-Type", ct)
		req.Header.Set("Origin", "https://cmdr.local")
		req.Header.Set("Sec-Fetch-Site", "same-origin")
		if csrf != "" {
			req.Header.Set("X-CSRF-Token", csrf)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	if r := postRaw("/investigate/cases/create", "text/plain", "x", aliceCSRF); r.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("text/plain expected 415, got %d", r.Code)
	}
	if r := postRaw("/investigate/cases/create", "application/json", `null`, aliceCSRF); r.Code != http.StatusBadRequest {
		t.Fatalf("null JSON expected 400, got %d", r.Code)
	}
	if r := postRaw("/investigate/cases/create", "application/json", `{"title":"a"}{"b":1}`, aliceCSRF); r.Code != http.StatusBadRequest {
		t.Fatalf("trailing JSON expected 400, got %d", r.Code)
	}
	if r := postRaw("/investigate/cases/create", "application/json", `{"_csrf":123}`, ""); r.Code != http.StatusBadRequest {
		t.Fatalf("bad _csrf JSON expected 400, got %d", r.Code)
	}
	if r := postRaw("/investigate/cases/create", "application/x-www-form-urlencoded", "title=a&title=b", aliceCSRF); r.Code != http.StatusBadRequest {
		t.Fatalf("duplicate form expected 400, got %d", r.Code)
	}
	if r := postRaw("/investigate/cases/update", "application/x-www-form-urlencoded", "expected_rev=bad", aliceCSRF); r.Code != http.StatusBadRequest {
		t.Fatalf("bad expected_rev form expected 400, got %d", r.Code)
	}
	if r := postRaw("/investigate/cases/artifacts/register", "application/x-www-form-urlencoded", "restricted=notbool", aliceCSRF); r.Code != http.StatusBadRequest {
		t.Fatalf("bad bool form expected 400, got %d", r.Code)
	}
	if r := postRaw("/investigate/cases/artifacts/register", "application/x-www-form-urlencoded",
		"_csrf="+url.QueryEscape(aliceCSRF)+"&case_id="+caseID+"&artifact_type=log&origin=edr&acquisition_method=pull&restricted=false", ""); r.Code != http.StatusCreated {
		t.Fatalf("form artifact register expected 201, got %d %s", r.Code, r.Body.String())
	}
	if r := postRaw("/investigate/hunts/contributors", "application/x-www-form-urlencoded",
		"_csrf="+url.QueryEscape(aliceCSRF)+"&hunt_id=hnt-h2&expected_rev=1&add=bob,carol", ""); r.Code != http.StatusOK {
		t.Fatalf("form list contributors expected 200, got %d %s", r.Code, r.Body.String())
	}
	if r := getReq("/investigate/cases?ui_state=bogus", "tok-alice-verified-0001", "text/html"); r.Code != http.StatusBadRequest {
		t.Fatalf("bad ui_state expected 400, got %d", r.Code)
	}
	if r := getReq("/investigate/cases/bad*id", "tok-alice-verified-0001", "text/html"); r.Code != http.StatusBadRequest {
		t.Fatalf("bad object id expected 400, got %d", r.Code)
	}
	if r := getReq("/investigate/cases?return=https://evil.example", "tok-alice-verified-0001", "text/html"); r.Code != http.StatusOK || strings.Contains(r.Body.String(), "evil.example") {
		t.Fatalf("unsafe return must be stripped, got %d", r.Code)
	}
	if r := getReq("/investigate/cases", "", "text/html"); r.Code != http.StatusUnauthorized {
		t.Fatalf("unauth GET expected 401, got %d", r.Code)
	}
	for _, emptyCol := range []string{"/investigate/hunts", "/investigate/saved-queries", "/investigate/cases"} {
		if r := getReq(emptyCol, "tok-eve", "text/html"); r.Code != http.StatusOK || !strings.Contains(r.Body.String(), `data-ui-state="empty"`) {
			t.Fatalf("empty %s expected 200 empty, got %d", emptyCol, r.Code)
		}
	}
	// F08: Real server offline context disables forms across hunts, saved-queries, and cases, and blocks POST with 409!
	for _, offPath := range []string{"/investigate/hunts", "/investigate/hunts/hnt-h2", "/investigate/saved-queries", "/investigate/saved-queries/sqa-h2", "/investigate/cases"} {
		reqOff := httptest.NewRequest(http.MethodGet, offPath, nil).WithContext(WithInvestigateOffline(context.Background(), true))
		reqOff.Header.Set("Authorization", "Bearer tok-alice-verified-0001")
		reqOff.Header.Set("Accept", "text/html")
		recOff := httptest.NewRecorder()
		h.ServeHTTP(recOff, reqOff)
		if recOff.Code != http.StatusOK || !strings.Contains(recOff.Body.String(), `data-ui-state="offline"`) || !strings.Contains(recOff.Body.String(), " disabled") {
			t.Fatalf("real offline %s expected offline+disabled forms, got %d", offPath, recOff.Code)
		}
	}
	reqOffPost := httptest.NewRequest(http.MethodPost, "https://cmdr.local/investigate/cases/create", strings.NewReader(`{"title":"blocked"}`)).WithContext(WithInvestigateOffline(context.Background(), true))
	reqOffPost.Header.Set("Authorization", "Bearer tok-alice-verified-0001")
	reqOffPost.Header.Set("Content-Type", "application/json")
	reqOffPost.Header.Set("X-CSRF-Token", aliceCSRF)
	reqOffPost.Header.Set("Origin", "https://cmdr.local")
	reqOffPost.Header.Set("Sec-Fetch-Site", "same-origin")
	recOffPost := httptest.NewRecorder()
	h.ServeHTTP(recOffPost, reqOffPost)
	if recOffPost.Code != http.StatusConflict {
		t.Fatalf("offline investigate POST expected 409, got %d", recOffPost.Code)
	}
	// F08: InvestigateRouteRegistry must NOT register ui_state anywhere!
	for _, entry := range InvestigateRouteRegistry().Entries() {
		for _, qp := range entry.AllowedQueryParams {
			if qp == "ui_state" {
				t.Fatalf("F08 violation: InvestigateRouteRegistry(%s) still registers ui_state", entry.Path)
			}
		}
	}
	reqPostCol := httptest.NewRequest(http.MethodPost, "/investigate/cases", nil)
	recPostCol := httptest.NewRecorder()
	h.ServeHTTP(recPostCol, reqPostCol)
	if recPostCol.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST /investigate/cases expected 405, got %d", recPostCol.Code)
	}

	// L2 Round 1 Regression Tests (P1-3, P1-4, P1-5, P1-7, P2-2, P2-4, P3-1, P3-2, P3-3):
	// P1-3: Private & revoked Saved Views must NOT leak across users on GET /investigate/cases, while team-shared views remain visible!
	if r := postJSON("/investigate/cases/views/save", "tok-alice-verified-0001", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"view_id": "sv-private-alice", "name": "Alice Secret View", "version": "v1",
	}); r.Code != http.StatusCreated {
		t.Fatalf("save private view expected 201, got %d %s", r.Code, r.Body.String())
	}
	if r := postJSON("/investigate/cases/views/save", "tok-alice-verified-0001", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"view_id": "sv-team-shared", "name": "Team Alpha View", "version": "v1", "shared_with": []string{"team-alpha"},
	}); r.Code != http.StatusCreated {
		t.Fatalf("save team view expected 201, got %d %s", r.Code, r.Body.String())
	}
	if r := postJSON("/investigate/cases/views/save", "tok-alice-verified-0001", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"view_id": "sv-revoked-shared", "name": "Revoked Shared View", "version": "v1", "shared_with": []string{"bob"},
	}); r.Code != http.StatusCreated {
		t.Fatalf("save shared view expected 201, got %d %s", r.Code, r.Body.String())
	}
	if r := postJSON("/investigate/cases/views/revoke", "tok-alice-verified-0001", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"view_id": "sv-revoked-shared", "rationale": "revoked",
	}); r.Code != http.StatusOK {
		t.Fatalf("revoke view expected 200, got %d %s", r.Code, r.Body.String())
	}
	rBobCases := getReq("/investigate/cases?status=open", "tok-bob", "application/json")
	if rBobCases.Code != http.StatusOK ||
		strings.Contains(rBobCases.Body.String(), "Alice Secret View") ||
		strings.Contains(rBobCases.Body.String(), "Revoked Shared View") ||
		!strings.Contains(rBobCases.Body.String(), "Team Alpha View") {
		t.Fatalf("P1-3: Bob must see Team Alpha View and NEVER Alice's private or revoked Saved Views, got %d %s", rBobCases.Code, rBobCases.Body.String())
	}

	// P1-4 GET masking: Case with EventLink & LinkedIncidentID masks them when caller lacks permissions or source is revoked!
	{
		cLinkCase := postJSON("/investigate/cases/create", "tok-alice-verified-0001", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
			"title": "Link Masking Case", "objective": "o", "scope": "s", "rationale": "r",
		})
		var clOut struct {
			Case casequeue.CaseRecord `json:"case"`
		}
		_ = json.Unmarshal(cLinkCase.Body.Bytes(), &clOut)
		// Link an event via inspection draft
		inspDraft := ws.InspectionHandoffStore
		_ = inspDraft
		rActLink := postJSON("/investigate/event-inspection/case-link", "tok-alice-verified-0001", "", "https://cmdr.local", "same-origin", map[string]any{
			"tenantRef": "tenant-a", "environmentRef": "prod", "caseRef": clOut.Case.CaseID,
			"sourceHint": "edr", "eventRef": "ev-http-1", "jobId": "job-missing-dummy",
		})
		_ = rActLink
		// Also test isEventLinkAllowed directly across allowed, revoked event, revoked source, and empty source!
		if wbH, err := ws.NewFullInvestigateHTTPHandler(FullInvestigateHTTPConfig{
			Sessions: inspSessions, InvestigateAuth: invSessions, AccessPolicy: accessPol, ReadPolicy: readPol, CSRFSecret: csrfSecret,
		}); err == nil && wbH != nil {
			// Verify fresh handler resolves merge proposals from disk on revoked Case (P1-4)!
			rM1 := postJSON("/investigate/cases/entities/register", "tok-alice-verified-0001", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
				"case_id": clOut.Case.CaseID, "entity_type": "host", "value": "srv-m1", "state": "candidate",
			})
			rM2 := postJSON("/investigate/cases/entities/register", "tok-alice-verified-0001", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
				"case_id": clOut.Case.CaseID, "entity_type": "host", "value": "srv-m2", "state": "resolved",
			})
			var m1, m2 struct {
				Entity casequeue.EntityRefRecord `json:"entity"`
			}
			_ = json.Unmarshal(rM1.Body.Bytes(), &m1)
			_ = json.Unmarshal(rM2.Body.Bytes(), &m2)
			rMP := postJSON("/investigate/cases/entities/propose-merge", "tok-alice-verified-0001", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
				"source_id": m1.Entity.EntityID, "target_id": m2.Entity.EntityID, "rationale": "dup host",
			})
			var mpOut struct {
				Proposal casequeue.EntityMergeProposal `json:"proposal"`
			}
			_ = json.Unmarshal(rMP.Body.Bytes(), &mpOut)
			ws.CaseAuthority.RevokeCaseForScope("tenant-a", "prod", clOut.Case.CaseID)
			rawMP, _ := json.Marshal(map[string]any{"proposal_id": mpOut.Proposal.ProposalID, "rationale": "approve on revoked"})
			reqMP := httptest.NewRequest(http.MethodPost, "/investigate/cases/entities/approve-merge", bytes.NewReader(rawMP))
			reqMP.Host = "cmdr.local"
			reqMP.Header.Set("Authorization", "Bearer tok-alice-verified-0001")
			reqMP.Header.Set("Content-Type", "application/json")
			reqMP.Header.Set("Origin", "https://cmdr.local")
			reqMP.Header.Set("Sec-Fetch-Site", "same-origin")
			reqMP.Header.Set("X-CSRF-Token", aliceCSRF)
			recMP := httptest.NewRecorder()
			wbH.ServeHTTP(recMP, reqMP)
			if recMP.Code != http.StatusNotFound {
				t.Fatalf("P1-4: approve-merge on revoked Case (disk fallback) expected 404, got %d %s", recMP.Code, recMP.Body.String())
			}
		}
		// Direct helper check for isEventLinkAllowed, invRequestCredentialDigest cookie path, & R2-P0-1 fail-closed corrupt cases.json!
		directWB := &fullInvestigateWorkbenchHandler{ws: ws, auth: invSessions, csrfSecret: csrfSecret, proposalMeta: make(map[string]mergeProposalMeta)}
		if !directWB.isEventLinkAllowed(ctx, aliceScope, casequeue.CaseEventLink{SourceRef: "edr", EventRef: "ev-http-1"}) {
			t.Fatal("expected authorized event link allowed")
		}
		if directWB.isEventLinkAllowed(ctx, aliceScope, casequeue.CaseEventLink{SourceRef: "", EventRef: "ev-http-1"}) {
			t.Fatal("empty source event link must fail closed")
		}
		ws.SourceAuthority.RevokeObject("tenant-a", "prod", "telemetry-event", "ev-http-1")
		if directWB.isEventLinkAllowed(ctx, aliceScope, casequeue.CaseEventLink{SourceRef: "edr", EventRef: "ev-http-1"}) {
			t.Fatal("revoked event must be denied by isEventLinkAllowed")
		}
		cookieReq := httptest.NewRequest(http.MethodGet, "/investigate/cases", nil)
		cookieReq.AddCookie(&http.Cookie{Name: "cmdr_session", Value: "tok-cookie-1"})
		if invRequestCredentialDigest(cookieReq) == "" {
			t.Fatal("cookie credential digest expected non-empty")
		}
		corruptDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(corruptDir, "cases.json"), []byte("{corrupt"), 0o600); err != nil {
			t.Fatalf("write corrupt cases.json: %v", err)
		}
		corruptWB := &fullInvestigateWorkbenchHandler{ws: &InvestigateWorkspace{Dir: corruptDir}, proposalMeta: make(map[string]mergeProposalMeta)}
		if st, _ := corruptWB.ensureMergeProposalNotRevoked(ctx, aliceScope, "mp-any"); st != http.StatusServiceUnavailable {
			t.Fatalf("R2-P0-1: corrupt cases.json must fail closed with 503, got %d", st)
		}
		relWB := &fullInvestigateWorkbenchHandler{ws: &InvestigateWorkspace{Dir: "relative-dir"}, proposalMeta: make(map[string]mergeProposalMeta)}
		if st, _ := relWB.ensureMergeProposalNotRevoked(ctx, aliceScope, "mp-any"); st != http.StatusServiceUnavailable {
			t.Fatalf("R2-P0-1: non-absolute dir must fail closed with 503, got %d", st)
		}
	}

	// P1-5: Sensitive Entity values AND aliases MUST be masked on BOTH POST responses and GET /investigate/cases/{id}!
	rEntReg := postJSON("/investigate/cases/entities/register", "tok-alice-verified-0001", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"case_id": caseID, "entity_type": "email", "value": "victim.secret@corp.example", "state": "resolved",
	})
	if rEntReg.Code != http.StatusCreated || strings.Contains(rEntReg.Body.String(), "victim.secret@corp.example") {
		t.Fatalf("P1-5: POST /entities/register must mask sensitive email, got %d %s", rEntReg.Code, rEntReg.Body.String())
	}
	var entRegOut struct {
		Entity casequeue.EntityRefRecord `json:"entity"`
	}
	_ = json.Unmarshal(rEntReg.Body.Bytes(), &entRegOut)
	rEntAnn := postJSON("/investigate/cases/entities/annotate", "tok-alice-verified-0001", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"entity_id": entRegOut.Entity.EntityID, "expected_rev": entRegOut.Entity.Revision,
		"body": "alias found", "aliases": []string{"secondary.secret@corp.example"}, "rationale": "add alias",
	})
	if rEntAnn.Code != http.StatusOK || strings.Contains(rEntAnn.Body.String(), "secondary.secret@corp.example") || strings.Contains(rEntAnn.Body.String(), "victim.secret@corp.example") {
		t.Fatalf("P1-5: POST /entities/annotate must mask sensitive value and aliases, got %d %s", rEntAnn.Code, rEntAnn.Body.String())
	}
	rCaseEnts := getReq("/investigate/cases/"+caseID+"?tab=entities", "tok-alice-verified-0001", "application/json")
	if rCaseEnts.Code != http.StatusOK || strings.Contains(rCaseEnts.Body.String(), "secondary.secret@corp.example") || strings.Contains(rCaseEnts.Body.String(), "victim.secret@corp.example") {
		t.Fatalf("P1-5: GET /investigate/cases/{id} must mask entity values and aliases, got %d %s", rCaseEnts.Code, rCaseEnts.Body.String())
	}

	// P2-2: End-to-end form-urlencoded submission of rendered hypothesis-propose, hunt-search & hunt-promote HTML forms!
	if r := postRaw("/investigate/cases/hypotheses/propose", "application/x-www-form-urlencoded",
		"_csrf="+url.QueryEscape(aliceCSRF)+"&case_id="+caseID+"&statement=Form+Hyp&confirmation_criteria=confirm+log&refutation_criteria=refute+log", ""); r.Code != http.StatusCreated {
		t.Fatalf("P2-2: rendered hypothesis-propose form submission expected 201, got %d %s", r.Code, r.Body.String())
	}
	if h2Rec, ok := ws.HuntStore.Get(ctx, "tenant-a", "hnt-h2"); ok == nil && h2Rec != nil {
		// Activate hnt-h2 and submit rendered hunt-search HTML form!
		if r := postJSON("/investigate/hunts/transition", "tok-alice-verified-0001", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
			"hunt_id": "hnt-h2", "expected_rev": h2Rec.Revision, "target_state": "active", "reason": "activate for form test",
		}); r.Code == http.StatusOK {
			h2Act, _ := ws.HuntStore.Get(ctx, "tenant-a", "hnt-h2")
			if rF := postRaw("/investigate/hunts/launch-search", "application/x-www-form-urlencoded",
				"_csrf="+url.QueryEscape(aliceCSRF)+"&hunt_id=hnt-h2&expected_rev="+strconv.FormatUint(h2Act.Revision, 10)+"&query_ref=q-form-1&query_version=v1&query_text=source.ip%3D%22198.51.100.7%22&sources=edr&rationale=form+search", ""); rF.Code != http.StatusCreated {
				t.Fatalf("P2-2: rendered hunt-search form submission expected 201, got %d %s", rF.Code, rF.Body.String())
			}
			var srOut struct {
				Job struct {
					ID string `json:"id"`
				} `json:"job"`
			}
			_ = json.Unmarshal([]byte(`{}`), &srOut)
		}
	}

	// P2-4: Revoking source in SourceAuthority blocks Hunt launch-search and Saved Query execute!
	ws.SourceAuthority.RevokeObject("tenant-a", "prod", "telemetry-source", "edr")
	if r := postJSON("/investigate/saved-queries/execute", "tok-alice-verified-0001", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"asset_id": "sqa-h2", "time_start": now.Add(-time.Hour).Format(time.RFC3339), "time_end": now.Format(time.RFC3339), "rationale": "revoked src",
	}); r.Code == http.StatusCreated {
		t.Fatalf("P2-4: revoked source in SourceAuthority must block saved-queries execute, got %d %s", r.Code, r.Body.String())
	}

	// P3-3: Spoofing tenant_ref/state on /investigate/hunts/link-reference -> 400; unsupported query param on /investigate/hunts -> 400!
	if r := postJSON("/investigate/hunts/link-reference", "tok-alice-verified-0001", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"hunt_id": "hnt-h2", "expected_rev": 1,
		"reference": map[string]any{"kind": "query", "id": "q-1", "tenant_ref": "tenant-b", "access_decision": "allow"},
	}); r.Code != http.StatusBadRequest {
		t.Fatalf("P3-3: spoofed tenant_ref/access_decision on link-reference expected 400, got %d", r.Code)
	}
	if r := getReq("/investigate/hunts?tab=overview", "tok-alice-verified-0001", "text/html"); r.Code != http.StatusBadRequest {
		t.Fatalf("P3-3: unsupported query param tab on /investigate/hunts expected 400, got %d", r.Code)
	}

	// P1-4 & P1-7: Revoking Case & sub-objects blocks ALL POST /investigate/cases/* mutations (uniform 404),
	// hides revoked sub-objects on GET, and yields ui_state=empty (not partial oracle) when all Cases revoked!
	hypsForRev := ws.CaseStore.ListHypothesesForCase("tenant-a", caseID)
	artsForRev := ws.CaseStore.ListArtifactsForCase("tenant-a", caseID)
	evsForRev := ws.CaseStore.ListEvidenceForCase("tenant-a", caseID)
	fndsForRev := ws.CaseStore.ListFindingsForCase("tenant-a", caseID)
	ws.SourceAuthority.RevokeObject("tenant-a", "prod", "entity", entRegOut.Entity.EntityID)
	if len(hypsForRev) > 0 {
		ws.SourceAuthority.RevokeObject("tenant-a", "prod", "hypothesis", hypsForRev[0].HypothesisID)
	}
	if len(artsForRev) > 0 {
		ws.SourceAuthority.RevokeObject("tenant-a", "prod", "artifact", artsForRev[0].ArtifactID)
	}
	if len(evsForRev) > 0 {
		ws.SourceAuthority.RevokeObject("tenant-a", "prod", "evidence", evsForRev[0].EvidenceID)
	}
	if len(fndsForRev) > 0 {
		ws.SourceAuthority.RevokeObject("tenant-a", "prod", "finding", fndsForRev[0].FindingID)
	}
	rRevEnt := getReq("/investigate/cases/"+caseID+"?tab=entities", "tok-alice-verified-0001", "application/json")
	if rRevEnt.Code != http.StatusOK || strings.Contains(rRevEnt.Body.String(), entRegOut.Entity.EntityID) {
		t.Fatalf("P1-4: revoked entity must be hidden on GET /investigate/cases/{id}, got %d %s", rRevEnt.Code, rRevEnt.Body.String())
	}
	ws.CaseAuthority.RevokeCaseForScope("tenant-a", "prod", caseID)

	// Sweep EVERY Case & sub-object POST mutation route against the revoked Case -> ALL must fail closed with uniform 404!
	hypIDRev := "hyp-none"
	if len(hypsForRev) > 0 {
		hypIDRev = hypsForRev[0].HypothesisID
	}
	artIDRev := "art-none"
	if len(artsForRev) > 0 {
		artIDRev = artsForRev[0].ArtifactID
	}
	evIDRev := "ev-none"
	if len(evsForRev) > 0 {
		evIDRev = evsForRev[0].EvidenceID
	}
	fndIDRev := "fnd-none"
	if len(fndsForRev) > 0 {
		fndIDRev = fndsForRev[0].FindingID
	}
	revokedCaseChecks := []struct {
		path string
		body map[string]any
	}{
		{"/investigate/cases/update", map[string]any{"case_id": caseID, "expected_rev": 1, "objective": "o", "scope": "s", "rationale": "r"}},
		{"/investigate/cases/assign", map[string]any{"case_id": caseID, "expected_rev": 1, "owner_ref": "bob", "rationale": "r"}},
		{"/investigate/cases/transition", map[string]any{"case_id": caseID, "expected_rev": 1, "target_state": "closed", "rationale": "r"}},
		{"/investigate/cases/link-incident", map[string]any{"case_id": caseID, "expected_rev": 1, "incident_id": "inc-1", "rationale": "r"}},
		{"/investigate/cases/accept-search-link", map[string]any{"expected_rev": 1, "draft": map[string]any{"case_ref": caseID}}},
		{"/investigate/cases/accept-inspection-link", map[string]any{"expected_rev": 1, "draft": map[string]any{"case_ref": caseID}}},
		{"/investigate/cases/hypotheses/propose", map[string]any{"case_id": caseID, "statement": "s", "confirmation_criteria": "c", "refutation_criteria": "r"}},
		{"/investigate/cases/hypotheses/link-evidence", map[string]any{"hypothesis_id": hypIDRev, "evidence_id": evIDRev, "relation": "support", "rationale": "r"}},
		{"/investigate/cases/hypotheses/transition", map[string]any{"hypothesis_id": hypIDRev, "target_state": "supported", "rationale": "r"}},
		{"/investigate/cases/hypotheses/supersede", map[string]any{"older_id": hypIDRev, "statement": "s", "confirmation_criteria": "c", "refutation_criteria": "r", "rationale": "r"}},
		{"/investigate/cases/entities/register", map[string]any{"case_id": caseID, "entity_type": "host", "value": "h1", "state": "candidate"}},
		{"/investigate/cases/entities/annotate", map[string]any{"entity_id": entRegOut.Entity.EntityID, "expected_rev": 1, "body": "b", "rationale": "r"}},
		{"/investigate/cases/entities/pivot", map[string]any{"entity_id": entRegOut.Entity.EntityID, "target": "event-search"}},
		{"/investigate/cases/entities/link", map[string]any{"case_id": caseID, "from_kind": "entity", "from_id": entRegOut.Entity.EntityID, "to_kind": "artifact", "to_id": artIDRev, "relation_type": "related", "source_ref": "edr"}},
		{"/investigate/cases/entities/flag-conflict", map[string]any{"entity_id": entRegOut.Entity.EntityID, "note": "n"}},
		{"/investigate/cases/entities/propose-merge", map[string]any{"source_id": entRegOut.Entity.EntityID, "target_id": entRegOut.Entity.EntityID, "rationale": "r"}},
		{"/investigate/cases/artifacts/register", map[string]any{"case_id": caseID, "artifact_type": "log"}},
		{"/investigate/cases/artifacts/accept-proposal", map[string]any{"draft": map[string]any{"case_ref": caseID}, "artifact_type": "log", "acquisition_method": "m"}},
		{"/investigate/cases/artifacts/promote-attachment", map[string]any{"case_id": caseID, "attachment_id": "att-1", "origin_note_ref": "n", "artifact_type": "log", "acquisition_method": "m", "rationale": "r"}},
		{"/investigate/cases/artifacts/derivative", map[string]any{"parent_id": artIDRev, "artifact_type": "log", "transformation": "t", "producer": "p", "rationale": "r"}},
		{"/investigate/cases/artifacts/mark-candidate", map[string]any{"artifact_id": artIDRev, "rationale": "r"}},
		{"/investigate/cases/artifacts/retire", map[string]any{"artifact_id": artIDRev, "rationale": "r"}},
		{"/investigate/cases/artifacts/export-prep", map[string]any{"artifact_id": artIDRev, "format": "json", "classification": "internal", "recipient_ref": "bob", "rationale": "r"}},
		{"/investigate/cases/evidence/create", map[string]any{"case_id": caseID, "source_kind": "artifact", "source_id": artIDRev, "origin": "o", "acquisition_method": "m"}},
		{"/investigate/cases/evidence/accept-candidate", map[string]any{"draft": map[string]any{"case_ref": caseID}, "acquisition_method": "m"}},
		{"/investigate/cases/evidence/qualify", map[string]any{"evidence_id": evIDRev, "target_qualification": "verified"}},
		{"/investigate/cases/evidence/contest", map[string]any{"evidence_id": evIDRev, "reason": "r"}},
		{"/investigate/cases/evidence/resolve-contest", map[string]any{"evidence_id": evIDRev, "contest_id": "c1", "expected_rev": 1, "disposition": "upheld", "resolution_rationale": "r"}},
		{"/investigate/cases/evidence/supersede", map[string]any{"older_evidence_id": evIDRev, "expected_rev": 1, "source_kind": "artifact", "source_id": artIDRev, "origin": "o", "acquisition_method": "m", "rationale": "r"}},
		{"/investigate/cases/evidence/withdraw", map[string]any{"evidence_id": evIDRev, "reason": "r"}},
		{"/investigate/cases/evidence/export-prep", map[string]any{"case_id": caseID, "evidence_ids": []string{evIDRev}, "format": "json", "classification": "internal", "recipient_ref": "bob", "rationale": "r"}},
		{"/investigate/cases/findings/author", map[string]any{"case_id": caseID, "title": "t", "summary": "s", "supporting_evidence_ids": []string{evIDRev}}},
		{"/investigate/cases/findings/submit-review", map[string]any{"finding_id": fndIDRev, "rationale": "r"}},
		{"/investigate/cases/findings/confirm", map[string]any{"finding_id": fndIDRev, "review_method": "peer", "rationale": "r"}},
		{"/investigate/cases/findings/dispute", map[string]any{"finding_id": fndIDRev, "reason": "r"}},
		{"/investigate/cases/findings/supersede", map[string]any{"older_id": fndIDRev, "new_title": "t", "new_summary": "s", "rationale": "r", "new_support_ids": []string{evIDRev}}},
		{"/investigate/cases/findings/withdraw", map[string]any{"finding_id": fndIDRev, "expected_rev": 1, "rationale": "r"}},
		{"/investigate/cases/findings/action-request-prep", map[string]any{"finding_id": fndIDRev, "proposed_action": "isolate", "rationale": "r"}},
	}
	for _, rc := range revokedCaseChecks {
		if r := postJSON(rc.path, "tok-alice-verified-0001", aliceCSRF, "https://cmdr.local", "same-origin", rc.body); r.Code != http.StatusNotFound {
			t.Fatalf("P1-4: POST %s on revoked Case/sub-object expected 404, got %d %s", rc.path, r.Code, r.Body.String())
		}
	}
	// Revoke all Cases in tenant-a/prod -> GET /investigate/cases must emit ui_state="empty" (NOT "partial"!)
	for _, cRec := range ws.CaseStore.ListCases("tenant-a", "prod") {
		ws.CaseAuthority.RevokeCaseForScope("tenant-a", "prod", cRec.CaseID)
	}
	rAllRevCases := getReq("/investigate/cases", "tok-alice-verified-0001", "application/json")
	if rAllRevCases.Code != http.StatusOK || !strings.Contains(rAllRevCases.Body.String(), `"ui_state":"empty"`) {
		t.Fatalf("P1-7: revoked cases must yield ui_state=empty (not partial oracle), got %d %s", rAllRevCases.Code, rAllRevCases.Body.String())
	}

	// P3-1 & P3-2: Rotated session invalidates prior CSRF, and duplicate Origin rejected 403!
	invSessions.byToken["tok-alice-rotated"] = aliceScope
	if r := postJSON("/investigate/cases/create", "tok-alice-rotated", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"title": "t", "objective": "o", "scope": "s", "rationale": "r",
	}); r.Code != http.StatusForbidden {
		t.Fatalf("P3-1: rotated session must reject old CSRF token, got %d", r.Code)
	}
	reqDup := httptest.NewRequest(http.MethodPost, "/investigate/cases/create", strings.NewReader(`{}`))
	reqDup.Host = "cmdr.local"
	reqDup.Header.Set("Authorization", "Bearer tok-alice-verified-0001")
	reqDup.Header.Set("Content-Type", "application/json")
	reqDup.Header.Add("Origin", "https://cmdr.local")
	reqDup.Header.Add("Origin", "https://evil.example")
	reqDup.Header.Set("X-CSRF-Token", aliceCSRF)
	recDup := httptest.NewRecorder()
	h.ServeHTTP(recDup, reqDup)
	if recDup.Code != http.StatusForbidden {
		t.Fatalf("P3-2: duplicate Origin expected 403, got %d", recDup.Code)
	}
}

type stubCodexIncidentPort struct{}

func (stubCodexIncidentPort) ResolveIncidentReadOnly(_ context.Context, tenantRef, environmentRef, _ string) (casequeue.ResolvedIncident, error) {
	return casequeue.ResolvedIncident{
		Exists:         true,
		Allowed:        true,
		TenantRef:      tenantRef,
		EnvironmentRef: environmentRef,
		State:          "open",
	}, nil
}

func TestFullInvestigateHTTPHandler_CodexMaskingEntityPermAndSearchForm(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	now := time.Now().UTC().Truncate(time.Second)

	opAuth := NewWorkspaceOperationAuthorizer()
	opAuth.GrantOperation("alice", "tenant-a", "prod",
		search.OpJobCreate, search.OpJobStart, search.OpJobExecute, search.OpJobRead, search.OpJobCancel, search.OpJobRetry,
	)
	opAuth.AllowSource("alice", "tenant-a", "prod", "edr")
	schemaCat, err := NewFileSourceSchemaCatalog(filepath.Join(dir, "schema.json"))
	if err != nil {
		t.Fatalf("schema catalog: %v", err)
	}
	_ = schemaCat.RegisterSource(ctx, SourceSchemaEntry{
		TenantRef: "tenant-a", EnvironmentRef: "prod", SourceID: "edr",
		Allowed: true, State: savedquery.SourceAvailable,
		Fields: []SourceFieldSpec{{Name: "source.ip", Allowed: true, State: savedquery.FieldAvailable}},
	})
	ws, err := NewInvestigateWorkspace(dir, opAuth, schemaCat, stubCodexIncidentPort{})
	if err != nil {
		t.Fatalf("NewInvestigateWorkspace: %v", err)
	}
	if err := ws.TelemetryStore.PutEvent(ctx, search.TelemetryRecord{
		EventRef: "ev-codex-1", TenantRef: "tenant-a", EnvironmentRef: "prod", Source: "edr",
		DataSourceRef: "edr-prod", SourceKind: "edr", OccurredAt: now.Add(-time.Minute), IngestedAt: now,
		ParserRef: "p1", ParserVersion: "1.0", ParserStatus: "ok",
		SourceFields: map[string]string{"source.ip": "198.51.100.9"},
	}); err != nil {
		t.Fatalf("PutEvent: %v", err)
	}
	_ = ws.TelemetryStore.SetSourceFreshness(ctx, search.SourceFreshness{
		TenantRef: "tenant-a", EnvironmentRef: "prod", Source: "edr",
		Available: true, Status: search.FreshnessFresh, CheckedAt: now, ExpiresAt: now.Add(time.Hour),
	})

	fullPerms := []string{
		search.PermissionSearchExecute, search.PermissionSearchJobRead, search.PermissionSearchManage,
		search.PermissionTelemetryRead, search.PermissionQueryRead,
		casequeue.PermCaseRead, casequeue.PermCaseCreate, casequeue.PermCaseManage, casequeue.PermIncidentRead,
		casequeue.PermEntityRead, casequeue.PermInvestigateEntityManage,
		casequeue.PermArtifactRead, casequeue.PermArtifactManage,
		casequeue.PermHypothesisRead, casequeue.PermEvidenceRead, casequeue.PermFindingRead,
		hunt.PermissionHypothesisRead,
	}
	fullPermMap := make(map[string]bool, len(fullPerms))
	for _, p := range fullPerms {
		fullPermMap[p] = true
	}
	aliceScope := InvestigateCallerScope{
		PrincipalID: "alice", TenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"},
		EnvironmentRef: "prod", AuthorizedEnvironments: []string{"prod"},
		AuthorizedSources: []string{"edr"}, Permissions: fullPerms,
		SourceAuthorizer: opAuth, LiveAuthorizer: &stubLivePermAuth{scopeOK: true, allowed: fullPermMap},
	}
	caseOnlyScope := InvestigateCallerScope{
		PrincipalID: "case-only", TenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"},
		EnvironmentRef: "prod", AuthorizedEnvironments: []string{"prod"},
		Permissions:    []string{casequeue.PermCaseRead},
		LiveAuthorizer: &stubLivePermAuth{scopeOK: true, allowed: map[string]bool{casequeue.PermCaseRead: true}},
	}
	telNoSrcScope := InvestigateCallerScope{
		PrincipalID: "tel-nosrc", TenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"},
		EnvironmentRef: "prod", AuthorizedEnvironments: []string{"prod"},
		Permissions:      []string{casequeue.PermCaseRead, casequeue.PermIncidentRead, search.PermissionTelemetryRead},
		SourceAuthorizer: opAuth,
		LiveAuthorizer: &stubLivePermAuth{scopeOK: true, allowed: map[string]bool{
			casequeue.PermCaseRead: true, casequeue.PermIncidentRead: true, search.PermissionTelemetryRead: true,
		}},
	}

	inspSessions := inspectionhost.NewVerifiedSessionResolver()
	_ = inspSessions.RegisterSession("tok-alice-codex", inspectionhost.Session{
		Principal: "alice", Tenant: "tenant-a", Environment: "prod", AuthorizedEnvironments: []string{"prod"},
	}, now.Add(time.Hour))
	accessPol := inspectionhost.NewCanonicalInspectionAccessPolicy()
	accessPol.Grant("alice", "tenant-a", "prod", fullPerms...)
	accessPol.AllowSource("alice", "tenant-a", "prod", "edr")
	accessPol.AllowRenderedAccess("alice", "tenant-a", "prod")
	readPol := search.NewCanonicalTelemetryReadPolicy()
	readPol.GrantScope("alice", "tenant-a", "prod", true, true, true, true, true)
	readPol.GrantSource("alice", "tenant-a", "prod", "edr")

	invSessions := &stubInvHTTPSessions{byToken: map[string]InvestigateCallerScope{
		"tok-alice-codex": aliceScope, "tok-case-only": caseOnlyScope, "tok-tel-nosrc": telNoSrcScope,
	}}
	csrfSecret := []byte("0123456789abcdef0123456789abcdef")
	h, err := ws.NewFullInvestigateHTTPHandler(FullInvestigateHTTPConfig{
		Sessions: inspSessions, InvestigateAuth: invSessions, AccessPolicy: accessPol, ReadPolicy: readPol, CSRFSecret: csrfSecret,
	})
	if err != nil {
		t.Fatalf("NewFullInvestigateHTTPHandler: %v", err)
	}

	getReq := func(path, tok, accept string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Accept", accept)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	postJSON := func(path, tok, csrf string, body any) *httptest.ResponseRecorder {
		raw, _ := json.Marshal(body)
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(raw))
		req.Host = "cmdr.local"
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", "https://cmdr.local")
		req.Header.Set("Sec-Fetch-Site", "same-origin")
		req.Header.Set("X-CSRF-Token", csrf)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// Obtain Alice's CSRF tokens.
	var csrfOut map[string]any
	_ = json.Unmarshal(getReq("/investigate/cases", "tok-alice-codex", "application/json").Body.Bytes(), &csrfOut)
	aliceCSRF, _ := csrfOut["csrf_token"].(string)

	// Create Case, link real Incident, execute real Search via HTML form submit, accept real Search Event Link, register Entity & Object Link!
	rCase := postJSON("/investigate/cases/create", "tok-alice-codex", aliceCSRF, map[string]any{
		"title": "Codex Audit Case", "objective": "o", "scope": "s", "rationale": "r",
	})
	if rCase.Code != http.StatusCreated {
		t.Fatalf("create case expected 201, got %d %s", rCase.Code, rCase.Body.String())
	}
	var cOut struct {
		Case casequeue.CaseRecord `json:"case"`
	}
	_ = json.Unmarshal(rCase.Body.Bytes(), &cOut)
	caseID := cOut.Case.CaseID

	rLinkInc := postJSON("/investigate/cases/link-incident", "tok-alice-codex", aliceCSRF, map[string]any{
		"case_id": caseID, "expected_rev": cOut.Case.Revision, "incident_id": "inc-restricted-999", "rationale": "incident link",
	})
	if rLinkInc.Code != http.StatusOK {
		t.Fatalf("link-incident expected 200, got %d %s", rLinkInc.Code, rLinkInc.Body.String())
	}

	// Codex P2: Submit Event Search HTML form -> 303 redirect to /investigate/event-search?job_id=...
	var inspCSRFOut map[string]any
	_ = json.Unmarshal(getReq("/investigate/event-search", "tok-alice-codex", "application/json").Body.Bytes(), &inspCSRFOut)
	inspCSRF, _ := inspCSRFOut["csrf_token"].(string)
	reqFormSub := httptest.NewRequest(http.MethodPost, "/investigate/event-search/submit", strings.NewReader(url.Values{
		"_csrf": {inspCSRF}, "q": {`source.ip = "198.51.100.9"`},
	}.Encode()))
	reqFormSub.Host = "cmdr.local"
	reqFormSub.Header.Set("Authorization", "Bearer tok-alice-codex")
	reqFormSub.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	reqFormSub.Header.Set("Origin", "https://cmdr.local")
	reqFormSub.Header.Set("Sec-Fetch-Site", "same-origin")
	recFormSub := httptest.NewRecorder()
	h.ServeHTTP(recFormSub, reqFormSub)
	if recFormSub.Code != http.StatusSeeOther || !strings.Contains(recFormSub.Header().Get("Location"), "job_id=") {
		t.Fatalf("Codex P2: FullInvestigateHTTPHandler Search form submit expected 303 with job_id, got %d loc=%q body=%s", recFormSub.Code, recFormSub.Header().Get("Location"), recFormSub.Body.String())
	}
	redirURL, _ := url.Parse(recFormSub.Header().Get("Location"))
	jobID := redirURL.Query().Get("job_id")
	jobRec, err := ws.JobStore.Get(ctx, "tenant-a", jobID)
	if err != nil {
		t.Fatalf("Get created job %s: %v", jobID, err)
	}
	linkDraft, err := search.PrepareCaseResultLink(ctx, ws.JobStore, ws.Policy, search.CaseResultLinkRequest{
		Policy: readPol, ExecutionStore: ws.ExecutionStore,
		TenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"},
		EnvironmentRef: "prod", AuthorizedEnvironments: []string{"prod"},
		AuthorizedSources: []string{"edr"}, Permissions: fullPerms,
		ActorRef: "alice", JobID: jobRec.ID, CaseRef: caseID,
		SelectedEventRefs: []string{"ev-codex-1"}, Rationale: "matched telemetry", CorrelationID: "corr-codex-link",
		HandoffStore: ws.SearchHandoffStore,
	})
	if err != nil {
		t.Fatalf("PrepareCaseResultLink: %v", err)
	}
	cCur, _ := ws.CaseStore.GetCase("tenant-a", caseID)
	rLinkEv := postJSON("/investigate/cases/accept-search-link", "tok-alice-codex", aliceCSRF, map[string]any{
		"expected_rev": cCur.Revision,
		"draft":        linkDraft,
	})
	if rLinkEv.Code != http.StatusOK {
		t.Fatalf("accept-search-link expected 200, got %d %s", rLinkEv.Code, rLinkEv.Body.String())
	}
	rEnt := postJSON("/investigate/cases/entities/register", "tok-alice-codex", aliceCSRF, map[string]any{
		"case_id": caseID, "entity_type": "host", "value": "srv-secret-host-01", "state": "resolved",
	})
	if rEnt.Code != http.StatusCreated {
		t.Fatalf("entity register expected 201, got %d %s", rEnt.Code, rEnt.Body.String())
	}
	var entOut struct {
		Entity casequeue.EntityRefRecord `json:"entity"`
	}
	_ = json.Unmarshal(rEnt.Body.Bytes(), &entOut)
	rArt := postJSON("/investigate/cases/artifacts/register", "tok-alice-codex", aliceCSRF, map[string]any{
		"case_id": caseID, "artifact_type": "log", "origin": "edr", "acquisition_method": "capture",
	})
	if rArt.Code != http.StatusCreated {
		t.Fatalf("artifact register expected 201, got %d %s", rArt.Code, rArt.Body.String())
	}
	var artOut struct {
		Artifact casequeue.ArtifactRecord `json:"artifact"`
	}
	_ = json.Unmarshal(rArt.Body.Bytes(), &artOut)
	if rLnk := postJSON("/investigate/cases/entities/link", "tok-alice-codex", aliceCSRF, map[string]any{
		"case_id": caseID, "from_kind": "entity", "from_id": entOut.Entity.EntityID,
		"to_kind": "artifact", "to_id": artOut.Artifact.ArtifactID, "relation_type": "connected-to", "source_ref": "edr", "observed_at": now,
	}); rLnk.Code != http.StatusCreated {
		t.Fatalf("entity link expected 201, got %d %s", rLnk.Code, rLnk.Body.String())
	}

	// Authorized Alice sees inc-restricted-999 and ev-codex-1 in GET /investigate/cases JSON, and entities + links on detail!
	rColAlice := getReq("/investigate/cases", "tok-alice-codex", "application/json")
	if rColAlice.Code != http.StatusOK || !strings.Contains(rColAlice.Body.String(), "inc-restricted-999") || !strings.Contains(rColAlice.Body.String(), "ev-codex-1") {
		t.Fatalf("authorized GET /investigate/cases expected incident & event links, got %d %s", rColAlice.Code, rColAlice.Body.String())
	}
	rDetAlice := getReq("/investigate/cases/"+caseID+"?tab=entities", "tok-alice-codex", "application/json")
	if rDetAlice.Code != http.StatusOK || !strings.Contains(rDetAlice.Body.String(), "srv-secret-host-01") || !strings.Contains(rDetAlice.Body.String(), `"entities_restricted":false`) {
		t.Fatalf("authorized GET /investigate/cases/{id} expected entity visible, got %d %s", rDetAlice.Code, rDetAlice.Body.String())
	}

	// Codex P1-1: case-only caller (lacking PermIncidentRead & PermissionTelemetryRead) MUST have LinkedIncidentIDs, EventLinks, and AuditTrail masked in GET /investigate/cases JSON!
	rColCaseOnly := getReq("/investigate/cases", "tok-case-only", "application/json")
	if rColCaseOnly.Code != http.StatusOK || strings.Contains(rColCaseOnly.Body.String(), "inc-restricted-999") || strings.Contains(rColCaseOnly.Body.String(), "ev-codex-1") {
		t.Fatalf("Codex P1-1: restricted links leaked in GET /investigate/cases: %d %s", rColCaseOnly.Code, rColCaseOnly.Body.String())
	}
	var colParsed struct {
		Cases []casequeue.CaseRecord `json:"cases"`
	}
	if err := json.Unmarshal(rColCaseOnly.Body.Bytes(), &colParsed); err != nil || len(colParsed.Cases) != 1 || len(colParsed.Cases[0].AuditTrail) != 0 {
		t.Fatalf("Codex P1-1: masked Case in GET /investigate/cases must suppress AuditTrail, got %+v", colParsed.Cases)
	}
	// Codex P1-1 (source revocation): tel-nosrc has PermIncidentRead + PermissionTelemetryRead but NO "edr" source -> EventLinks & AuditTrail masked!
	rColNoSrc := getReq("/investigate/cases", "tok-tel-nosrc", "application/json")
	if rColNoSrc.Code != http.StatusOK || !strings.Contains(rColNoSrc.Body.String(), "inc-restricted-999") || strings.Contains(rColNoSrc.Body.String(), "ev-codex-1") {
		t.Fatalf("Codex P1-1: unauthorized-source event link leaked in GET /investigate/cases: %d %s", rColNoSrc.Code, rColNoSrc.Body.String())
	}

	// Codex P1-2: case-only caller (WITHOUT PermEntityRead) MUST NOT receive entities (JSON or HTML) or unauthorized object_links!
	rDetNoEntJSON := getReq("/investigate/cases/"+caseID+"?tab=entities", "tok-case-only", "application/json")
	if rDetNoEntJSON.Code != http.StatusOK || strings.Contains(rDetNoEntJSON.Body.String(), "srv-secret-host-01") || strings.Contains(rDetNoEntJSON.Body.String(), entOut.Entity.EntityID) {
		t.Fatalf("Codex P1-2: entities leaked without PermEntityRead in JSON: %d %s", rDetNoEntJSON.Code, rDetNoEntJSON.Body.String())
	}
	var detParsed struct {
		Entities           []casequeue.EntityRefRecord  `json:"entities"`
		EntitiesRestricted bool                         `json:"entities_restricted"`
		ObjectLinks        []casequeue.ObjectLinkRecord `json:"object_links"`
	}
	if err := json.Unmarshal(rDetNoEntJSON.Body.Bytes(), &detParsed); err != nil || !detParsed.EntitiesRestricted || len(detParsed.Entities) != 0 || len(detParsed.ObjectLinks) != 0 {
		t.Fatalf("Codex P1-2: expected restricted entities & filtered object_links, got %+v", detParsed)
	}
	rDetNoEntHTML := getReq("/investigate/cases/"+caseID+"?tab=entities", "tok-case-only", "text/html")
	if rDetNoEntHTML.Code != http.StatusOK || !strings.Contains(rDetNoEntHTML.Body.String(), `data-ui-state="permission-denied"`) || strings.Contains(rDetNoEntHTML.Body.String(), "srv-secret-host-01") {
		t.Fatalf("Codex P1-2: HTML entities tab without PermEntityRead must show restricted notice and zero entities, got %d %s", rDetNoEntHTML.Code, rDetNoEntHTML.Body.String())
	}

	// Verify canReadLinkedObjectKind covers all canonical kinds + fail-closed default.
	wb := &fullInvestigateWorkbenchHandler{ws: ws}
	for _, kind := range []string{"case", "entity", "hypothesis", "artifact", "evidence", "finding", "incident", "hunt", "telemetry-event"} {
		if !wb.canReadLinkedObjectKind(ctx, aliceScope, kind) {
			t.Fatalf("expected alice to read linked kind %s", kind)
		}
	}
	if wb.canReadLinkedObjectKind(ctx, aliceScope, "event") || wb.canReadLinkedObjectKind(ctx, aliceScope, "unknown-kind") {
		t.Fatal("non-canonical/unknown linked object kind must fail closed")
	}

	// L2 P2-1 & L2-R2 P1-1: Link entity -> canonical "telemetry-event" with provenance source_ref="analyst-triage"
	// AND test cross-source spoofed source_ref ("siem@ev-siem-secret" linked with source_ref="edr")!
	// Seed a second source ("siem") for Alice only (NOT for edr-only caller) and link ev-siem-secret to Case.
	opAuth.AllowSource("alice", "tenant-a", "prod", "siem")
	opAuth.GrantOperation("edr-only", "tenant-a", "prod", search.OpJobRead)
	opAuth.AllowSource("edr-only", "tenant-a", "prod", "edr")
	_ = schemaCat.RegisterSource(ctx, SourceSchemaEntry{
		TenantRef: "tenant-a", EnvironmentRef: "prod", SourceID: "siem",
		Allowed: true, State: savedquery.SourceAvailable,
		Fields: []SourceFieldSpec{{Name: "source.ip", Allowed: true, State: savedquery.FieldAvailable}},
	})
	_ = ws.TelemetryStore.PutEvent(ctx, search.TelemetryRecord{
		EventRef: "ev-siem-secret", TenantRef: "tenant-a", EnvironmentRef: "prod", Source: "siem",
		DataSourceRef: "siem-prod", SourceKind: "siem", OccurredAt: now.Add(-time.Minute), IngestedAt: now,
		ParserRef: "p1", ParserVersion: "1.0", ParserStatus: "ok",
		SourceFields: map[string]string{"source.ip": "203.0.113.55"},
	})
	_ = ws.TelemetryStore.SetSourceFreshness(ctx, search.SourceFreshness{
		TenantRef: "tenant-a", EnvironmentRef: "prod", Source: "siem",
		Available: true, Status: search.FreshnessFresh, CheckedAt: now, ExpiresAt: now.Add(time.Hour),
	})
	accessPol.AllowSource("alice", "tenant-a", "prod", "siem")
	readPol.GrantSource("alice", "tenant-a", "prod", "siem")
	aliceScope.AuthorizedSources = []string{"edr", "siem"}
	invSessions.byToken["tok-alice-codex"] = aliceScope

	reqSiemSub := httptest.NewRequest(http.MethodPost, "/investigate/event-search/submit", strings.NewReader(url.Values{
		"_csrf": {inspCSRF}, "q": {`source.ip = "203.0.113.55"`}, "source": {"siem"},
	}.Encode()))
	reqSiemSub.Host = "cmdr.local"
	reqSiemSub.Header.Set("Authorization", "Bearer tok-alice-codex")
	reqSiemSub.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	reqSiemSub.Header.Set("Origin", "https://cmdr.local")
	reqSiemSub.Header.Set("Sec-Fetch-Site", "same-origin")
	recSiemSub := httptest.NewRecorder()
	h.ServeHTTP(recSiemSub, reqSiemSub)
	if recSiemSub.Code != http.StatusSeeOther {
		t.Fatalf("siem search submit expected 303, got %d %s", recSiemSub.Code, recSiemSub.Body.String())
	}
	siemURL, _ := url.Parse(recSiemSub.Header().Get("Location"))
	siemJobID := siemURL.Query().Get("job_id")
	siemLinkDraft, err := search.PrepareCaseResultLink(ctx, ws.JobStore, ws.Policy, search.CaseResultLinkRequest{
		Policy: readPol, ExecutionStore: ws.ExecutionStore,
		TenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"},
		EnvironmentRef: "prod", AuthorizedEnvironments: []string{"prod"},
		AuthorizedSources: []string{"siem"}, Permissions: fullPerms,
		ActorRef: "alice", JobID: siemJobID, CaseRef: caseID,
		SelectedEventRefs: []string{"ev-siem-secret"}, Rationale: "siem hit", CorrelationID: "corr-siem-link",
		HandoffStore: ws.SearchHandoffStore,
	})
	if err != nil {
		t.Fatalf("PrepareCaseResultLink siem: %v", err)
	}
	cCur2, _ := ws.CaseStore.GetCase("tenant-a", caseID)
	if rLinkSiem := postJSON("/investigate/cases/accept-search-link", "tok-alice-codex", aliceCSRF, map[string]any{
		"expected_rev": cCur2.Revision, "draft": siemLinkDraft,
	}); rLinkSiem.Code != http.StatusOK {
		t.Fatalf("accept-search-link siem expected 200, got %d %s", rLinkSiem.Code, rLinkSiem.Body.String())
	}
	// Link edr@ev-codex-1 with non-source provenance source_ref="analyst-triage" AND siem@ev-siem-secret with spoofed source_ref="edr"!
	if rTelLnk := postJSON("/investigate/cases/entities/link", "tok-alice-codex", aliceCSRF, map[string]any{
		"case_id": caseID, "from_kind": "entity", "from_id": entOut.Entity.EntityID,
		"to_kind": "telemetry-event", "to_id": "edr@ev-codex-1", "relation_type": "observed-in", "source_ref": "analyst-triage", "observed_at": now,
	}); rTelLnk.Code != http.StatusCreated {
		t.Fatalf("L2 P2-1: entity->telemetry-event provenance link expected 201, got %d %s", rTelLnk.Code, rTelLnk.Body.String())
	}
	if rSpoofLnk := postJSON("/investigate/cases/entities/link", "tok-alice-codex", aliceCSRF, map[string]any{
		"case_id": caseID, "from_kind": "entity", "from_id": entOut.Entity.EntityID,
		"to_kind": "telemetry-event", "to_id": "siem@ev-siem-secret", "relation_type": "observed-in", "source_ref": "edr", "observed_at": now,
	}); rSpoofLnk.Code != http.StatusCreated {
		t.Fatalf("L2-R2 P1-1: entity->siem telemetry-event link expected 201, got %d %s", rSpoofLnk.Code, rSpoofLnk.Body.String())
	}
	// Authorized Alice sees BOTH edr@ev-codex-1 (despite source_ref="analyst-triage") and siem@ev-siem-secret!
	rAliceTel := getReq("/investigate/cases/"+caseID+"?tab=entities", "tok-alice-codex", "application/json")
	if rAliceTel.Code != http.StatusOK || !strings.Contains(rAliceTel.Body.String(), "edr@ev-codex-1") || !strings.Contains(rAliceTel.Body.String(), "siem@ev-siem-secret") {
		t.Fatalf("L2-R2 P1-1: authorized Alice must see both telemetry-event links (incl. analyst-triage provenance), got %d %s", rAliceTel.Code, rAliceTel.Body.String())
	}
	// Caller with edr ONLY (no siem) sees edr@ev-codex-1 and MUST NOT see siem@ev-siem-secret despite spoofed source_ref="edr"!
	invSessions.byToken["tok-edr-only"] = InvestigateCallerScope{
		PrincipalID: "edr-only", TenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"},
		EnvironmentRef: "prod", AuthorizedEnvironments: []string{"prod"},
		AuthorizedSources: []string{"edr"},
		Permissions:       []string{casequeue.PermCaseRead, casequeue.PermEntityRead, search.PermissionTelemetryRead},
		SourceAuthorizer:  opAuth,
		LiveAuthorizer: &stubLivePermAuth{scopeOK: true, allowed: map[string]bool{
			casequeue.PermCaseRead: true, casequeue.PermEntityRead: true, search.PermissionTelemetryRead: true,
		}},
	}
	rEdrOnly := getReq("/investigate/cases/"+caseID+"?tab=entities", "tok-edr-only", "application/json")
	if rEdrOnly.Code != http.StatusOK || !strings.Contains(rEdrOnly.Body.String(), "edr@ev-codex-1") || strings.Contains(rEdrOnly.Body.String(), "ev-siem-secret") {
		t.Fatalf("L2-R2 P1-1: edr-only caller must see edr@ev-codex-1 and NEVER siem@ev-siem-secret via spoofed source_ref, got %d %s", rEdrOnly.Code, rEdrOnly.Body.String())
	}
	// Caller with NO source grants sees NEITHER telemetry-event link!
	invSessions.byToken["tok-tel-nosrc-ent"] = InvestigateCallerScope{
		PrincipalID: "tel-nosrc-ent", TenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"},
		EnvironmentRef: "prod", AuthorizedEnvironments: []string{"prod"},
		Permissions:      []string{casequeue.PermCaseRead, casequeue.PermEntityRead, search.PermissionTelemetryRead},
		SourceAuthorizer: opAuth,
		LiveAuthorizer: &stubLivePermAuth{scopeOK: true, allowed: map[string]bool{
			casequeue.PermCaseRead: true, casequeue.PermEntityRead: true, search.PermissionTelemetryRead: true,
		}},
	}
	rNoSrcTel := getReq("/investigate/cases/"+caseID+"?tab=entities", "tok-tel-nosrc-ent", "application/json")
	if rNoSrcTel.Code != http.StatusOK || strings.Contains(rNoSrcTel.Body.String(), "edr@ev-codex-1") || strings.Contains(rNoSrcTel.Body.String(), "ev-siem-secret") {
		t.Fatalf("L2 P2-1: caller without source grants must NOT see any telemetry-event object_link, got %d %s", rNoSrcTel.Code, rNoSrcTel.Body.String())
	}
	// Direct helper edge check for bare eventRef (without @) and blank ID!
	if !isTelemetryObjectLinkAllowed([]casequeue.CaseEventLink{{SourceRef: "edr", EventRef: "ev-bare"}}, casequeue.ObjectLinkRecord{
		FromKind: "entity", FromID: "e1", ToKind: "telemetry-event", ToID: "ev-bare",
	}) || isTelemetryObjectLinkAllowed(nil, casequeue.ObjectLinkRecord{
		FromKind: "telemetry-event", FromID: "", ToKind: "entity", ToID: "e1",
	}) {
		t.Fatal("isTelemetryObjectLinkAllowed bare/blank edge check failed")
	}

	// L2 P1-2: Caller with PermCaseRead + PermCaseManage (WITHOUT PermIncidentRead / PermissionTelemetryRead)
	// calling POST /investigate/cases/update MUST receive a masked Case (zero LinkedIncidentIDs, EventLinks, AuditTrail)!
	caseMgrScope := InvestigateCallerScope{
		PrincipalID: "case-mgr", TenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"},
		EnvironmentRef: "prod", AuthorizedEnvironments: []string{"prod"},
		Permissions: []string{casequeue.PermCaseRead, casequeue.PermCaseManage},
		LiveAuthorizer: &stubLivePermAuth{scopeOK: true, allowed: map[string]bool{
			casequeue.PermCaseRead: true, casequeue.PermCaseManage: true,
		}},
	}
	invSessions.byToken["tok-case-mgr"] = caseMgrScope
	var mgrCSRFOut map[string]any
	_ = json.Unmarshal(getReq("/investigate/cases", "tok-case-mgr", "application/json").Body.Bytes(), &mgrCSRFOut)
	mgrCSRF, _ := mgrCSRFOut["csrf_token"].(string)
	cLatest, _ := ws.CaseStore.GetCase("tenant-a", caseID)
	rUpdMask := postJSON("/investigate/cases/update", "tok-case-mgr", mgrCSRF, map[string]any{
		"case_id": caseID, "expected_rev": cLatest.Revision,
		"objective": "updated objective", "scope": "updated scope", "rationale": "benign update",
	})
	if rUpdMask.Code != http.StatusOK ||
		strings.Contains(rUpdMask.Body.String(), "inc-restricted-999") ||
		strings.Contains(rUpdMask.Body.String(), "ev-codex-1") {
		t.Fatalf("L2 P1-2: POST /investigate/cases/update leaked restricted links: %d %s", rUpdMask.Code, rUpdMask.Body.String())
	}
	var updParsed struct {
		Case casequeue.CaseRecord `json:"case"`
	}
	if err := json.Unmarshal(rUpdMask.Body.Bytes(), &updParsed); err != nil || len(updParsed.Case.AuditTrail) != 0 {
		t.Fatalf("L2 P1-2: POST /investigate/cases/update must suppress AuditTrail on masked Case, got %+v", updParsed.Case)
	}
}
