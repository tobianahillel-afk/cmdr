package workbench

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	casequeue "github.com/tobianahillel-afk/cmdr/product-runtime/case-queue"
	inspectionhost "github.com/tobianahillel-afk/cmdr/product-runtime/event-inspection-host"
	search "github.com/tobianahillel-afk/cmdr/product-runtime/event-search"
	hunt "github.com/tobianahillel-afk/cmdr/product-runtime/hunt-management"
	timeline "github.com/tobianahillel-afk/cmdr/product-runtime/investigation-timeline"
	savedquery "github.com/tobianahillel-afk/cmdr/product-runtime/saved-query-assets"
)

type f01f02TestHarness struct {
	dir     string
	ws      *InvestigateWorkspace
	handler http.Handler
	opAuth  *WorkspaceOperationAuthorizer
	alice   casequeue.CallerContext
	bob     casequeue.CallerContext
	csrfTok string
	now     time.Time
}

func newF01F02TestHarness(t *testing.T) *f01f02TestHarness {
	t.Helper()
	return newF01F02TestHarnessAtDir(t, t.TempDir())
}

func newF01F02TestHarnessAtDir(t *testing.T, dir string) *f01f02TestHarness {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)

	opAuth := NewWorkspaceOperationAuthorizer()
	opAuth.GrantOperation("alice", "tenant-a", "prod",
		search.OpJobCreate, search.OpJobStart, search.OpJobExecute, search.OpJobRead, search.OpJobCancel, search.OpJobRetry,
	)
	opAuth.AllowSource("alice", "tenant-a", "prod", "edr")
	opAuth.AllowSource("bob", "tenant-a", "prod", "edr")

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
	if _, gErr := ws.TelemetryStore.GetEvent(ctx, "tenant-a", "prod", "edr", "ev-f02-1"); gErr != nil {
		if err := ws.TelemetryStore.PutEvent(ctx, search.TelemetryRecord{
			EventRef: "ev-f02-1", TenantRef: "tenant-a", EnvironmentRef: "prod", Source: "edr",
			DataSourceRef: "edr-prod", SourceKind: "edr", OccurredAt: now.Add(-time.Minute), IngestedAt: now,
			ParserRef: "p1", ParserVersion: "1.0", ParserStatus: "ok",
			SourceFields: map[string]string{"source.ip": "198.51.100.42"},
		}); err != nil {
			t.Fatalf("PutEvent: %v", err)
		}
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
		casequeue.PermIncidentRead, "perm.govern.result.read",
	}
	permMap := make(map[string]bool, len(allInvPerms))
	for _, p := range allInvPerms {
		permMap[p] = true
	}
	liveAuth := &stubLivePermAuth{scopeOK: true, allowed: permMap}

	aliceScope := InvestigateCallerScope{
		PrincipalID: "alice", TenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"},
		EnvironmentRef: "prod", AuthorizedEnvironments: []string{"prod"},
		AuthorizedSources: []string{"edr"}, Teams: []string{"team-alpha"},
		Permissions: allInvPerms, SourceAuthorizer: opAuth, LiveAuthorizer: liveAuth,
	}
	bobScope := InvestigateCallerScope{
		PrincipalID: "bob", TenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"},
		EnvironmentRef: "prod", AuthorizedEnvironments: []string{"prod"},
		AuthorizedSources: []string{"edr"}, Teams: []string{"team-alpha"},
		Permissions: allInvPerms, SourceAuthorizer: opAuth, LiveAuthorizer: liveAuth,
	}
	sessions := &stubInvHTTPSessions{byToken: map[string]InvestigateCallerScope{
		"tok-alice": aliceScope,
		"tok-bob":   bobScope,
	}}

	inspSessions := inspectionhost.NewVerifiedSessionResolver()
	_ = inspSessions.RegisterSession("tok-alice", inspectionhost.Session{
		Principal: "alice", Tenant: "tenant-a", Environment: "prod", AuthorizedEnvironments: []string{"prod"},
	}, now.Add(time.Hour))
	accessPol := inspectionhost.NewCanonicalInspectionAccessPolicy()
	accessPol.Grant("alice", "tenant-a", "prod", allInvPerms...)
	accessPol.AllowSource("alice", "tenant-a", "prod", "edr")
	readPol := search.NewCanonicalTelemetryReadPolicy()
	readPol.GrantScope("alice", "tenant-a", "prod", true, true, true, true, true)
	readPol.GrantSource("alice", "tenant-a", "prod", "edr")
	csrfSecret := []byte("f01-f02-repro-csrf-secret-32bytes!")
	handler, err := ws.NewFullInvestigateHTTPHandler(FullInvestigateHTTPConfig{
		Sessions:        inspSessions,
		InvestigateAuth: sessions,
		AccessPolicy:    accessPol,
		ReadPolicy:      readPol,
		CSRFSecret:      csrfSecret,
	})
	if err != nil {
		t.Fatalf("NewFullInvestigateHTTPHandler: %v", err)
	}
	bearerReq := httptest.NewRequest(http.MethodPost, "/investigate/cases/create", nil)
	bearerReq.Header.Set("Authorization", "Bearer tok-alice")
	csrfTok := ComputeInvestigateCSRFTokenForRequest(csrfSecret, aliceScope, bearerReq)

	aliceCaller := casequeue.CallerContext{
		ActorRef: "alice", TenantRef: "tenant-a", EnvironmentRef: "prod",
		AuthorizedTenants: []string{"tenant-a"}, AuthorizedEnvironments: []string{"prod"},
		Permissions: allInvPerms, CorrelationID: "corr-alice-f01",
	}
	bobCaller := casequeue.CallerContext{
		ActorRef: "bob", TenantRef: "tenant-a", EnvironmentRef: "prod",
		AuthorizedTenants: []string{"tenant-a"}, AuthorizedEnvironments: []string{"prod"},
		Permissions: allInvPerms, CorrelationID: "corr-bob-f01",
	}

	return &f01f02TestHarness{
		dir: dir, ws: ws, handler: handler, opAuth: opAuth,
		alice: aliceCaller, bob: bobCaller, csrfTok: csrfTok, now: now,
	}
}

func (h *f01f02TestHarness) doReq(t *testing.T, method, path, accept string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var bodyReader io.Reader
	if body != nil {
		var buf bytes.Buffer
		if err := json.NewEncoder(&buf).Encode(body); err != nil {
			t.Fatalf("encode body: %v", err)
		}
		bodyReader = &buf
	}
	req := httptest.NewRequest(method, "http://investigate.cmdr.local"+path, bodyReader)
	req.Header.Set("Authorization", "Bearer tok-alice")
	if accept != "" {
		req.Header.Set("Accept", accept)
	}
	if method == http.MethodPost {
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", "http://investigate.cmdr.local")
		req.Header.Set("X-CSRF-Token", h.csrfTok)
	}
	rec := httptest.NewRecorder()
	h.handler.ServeHTTP(rec, req)
	return rec
}

func (h *f01f02TestHarness) doJSON(t *testing.T, method, path string, body any) *httptest.ResponseRecorder {
	return h.doReq(t, method, path, "application/json", body)
}

// TestF01_IndirectEvidenceRevocation_HypothesisComparisonAndProjections verifies F01 end-to-end:
// revoking an Evidence item or its backing Artifact purges it from Hypothesis comparison (direct & HTTP JSON/HTML),
// recalculates scores/deltas/tensions solely from authorized Evidence without mutating canonical store records,
// scrubs Findings/Hypotheses/Entities/Relations/Hunts/SavedQueries/Timeline, blocks ConfirmFinding/TransitionState/ActionRequestPrep,
// and holds across restarts and concurrent reads.
func TestF01_IndirectEvidenceRevocation_HypothesisComparisonAndProjections(t *testing.T) {
	ctx := context.Background()
	h := newF01F02TestHarness(t)

	c, err := h.ws.Cases.CreateCase(ctx, h.alice, casequeue.CreateCaseRequest{
		HumanID: "CASE-F01-1", Title: "F01 Indirect Revocation Case", Objective: "Verify indirect revocation", Scope: "prod", OwnerRef: "alice",
	})
	if err != nil {
		t.Fatalf("CreateCase: %v", err)
	}
	art1, err := h.ws.Artifacts.RegisterArtifact(ctx, h.alice, casequeue.RegisterArtifactRequest{
		CaseID: c.CaseID, ArtifactType: "pcap", Origin: "sensor-edr-1", AcquisitionMethod: "live-capture",
		SourceRef: "edr-01", DigestRef: "sha256:1111111111111111111111111111111111111111111111111111111111111111",
	})
	if err != nil {
		t.Fatalf("RegisterArtifact art1: %v", err)
	}
	art2, err := h.ws.Artifacts.RegisterArtifact(ctx, h.alice, casequeue.RegisterArtifactRequest{
		CaseID: c.CaseID, ArtifactType: "log", Origin: "sensor-edr-2", AcquisitionMethod: "live-capture",
		SourceRef: "edr-02", DigestRef: "sha256:2222222222222222222222222222222222222222222222222222222222222222",
	})
	if err != nil {
		t.Fatalf("RegisterArtifact art2: %v", err)
	}
	evRevoked, err := h.ws.Evidence.CreateEvidence(ctx, h.alice, casequeue.CreateEvidenceRequest{
		CaseID: c.CaseID, SourceKind: "artifact", SourceID: art1.ArtifactID,
		Origin: "sensor-edr-1", AcquisitionMethod: "live-capture", QualificationNote: "sensitive secret capture",
	})
	if err != nil {
		t.Fatalf("CreateEvidence evRevoked: %v", err)
	}
	if _, err := h.ws.Evidence.ReviewAndQualify(ctx, h.bob, casequeue.QualifyEvidenceRequest{
		EvidenceID: evRevoked.EvidenceID, TargetQualification: casequeue.QualQualified,
		Integrity:   casequeue.DimensionAssessment{Rating: "high", Rationale: "verified"},
		Relevance:   casequeue.DimensionAssessment{Rating: "high", Rationale: "verified"},
		Reliability: casequeue.DimensionAssessment{Rating: "high", Rationale: "verified"},
		Confidence:  casequeue.DimensionAssessment{Rating: "high", Rationale: "verified"},
	}); err != nil {
		t.Fatalf("ReviewAndQualify evRevoked: %v", err)
	}
	evAllowed, err := h.ws.Evidence.CreateEvidence(ctx, h.alice, casequeue.CreateEvidenceRequest{
		CaseID: c.CaseID, SourceKind: "artifact", SourceID: art2.ArtifactID,
		Origin: "sensor-edr-2", AcquisitionMethod: "live-capture", QualificationNote: "allowed capture",
	})
	if err != nil {
		t.Fatalf("CreateEvidence evAllowed: %v", err)
	}
	if _, err := h.ws.Evidence.ReviewAndQualify(ctx, h.bob, casequeue.QualifyEvidenceRequest{
		EvidenceID: evAllowed.EvidenceID, TargetQualification: casequeue.QualQualified,
		Integrity:   casequeue.DimensionAssessment{Rating: "medium", Rationale: "ok"},
		Relevance:   casequeue.DimensionAssessment{Rating: "medium", Rationale: "ok"},
		Reliability: casequeue.DimensionAssessment{Rating: "medium", Rationale: "ok"},
		Confidence:  casequeue.DimensionAssessment{Rating: "medium", Rationale: "ok"},
	}); err != nil {
		t.Fatalf("ReviewAndQualify evAllowed: %v", err)
	}

	hyp1, err := h.ws.Hypotheses.ProposeHypothesis(ctx, h.alice, casequeue.ProposeHypothesisRequest{
		CaseID: c.CaseID, Statement: "Hypothesis One", ConfirmationCriteria: "confirm-1", RefutationCriteria: "refute-1",
	})
	if err != nil {
		t.Fatalf("ProposeHypothesis hyp1: %v", err)
	}
	hyp2, err := h.ws.Hypotheses.ProposeHypothesis(ctx, h.alice, casequeue.ProposeHypothesisRequest{
		CaseID: c.CaseID, Statement: "Hypothesis Two", ConfirmationCriteria: "confirm-2", RefutationCriteria: "refute-2",
	})
	if err != nil {
		t.Fatalf("ProposeHypothesis hyp2: %v", err)
	}
	if _, err := h.ws.Hypotheses.LinkEvidence(ctx, h.alice, hyp1.HypothesisID, evRevoked.EvidenceID, "support", "backed by evRevoked"); err != nil {
		t.Fatalf("LinkEvidence hyp1->evRevoked: %v", err)
	}
	if _, err := h.ws.Hypotheses.LinkEvidence(ctx, h.alice, hyp1.HypothesisID, evAllowed.EvidenceID, "support", "backed by evAllowed"); err != nil {
		t.Fatalf("LinkEvidence hyp1->evAllowed: %v", err)
	}
	if _, err := h.ws.Hypotheses.LinkEvidence(ctx, h.alice, hyp2.HypothesisID, evRevoked.EvidenceID, "contradiction", "contradicted by evRevoked"); err != nil {
		t.Fatalf("LinkEvidence hyp2->evRevoked: %v", err)
	}

	// Author a Finding backed by evRevoked + evAllowed.
	fnd, err := h.ws.Findings.AuthorFinding(ctx, h.alice, casequeue.AuthorFindingRequest{
		CaseID: c.CaseID, Title: "Finding linked to both", Summary: "Initial finding summary",
		SupportingEvidenceIDs: []string{evRevoked.EvidenceID, evAllowed.EvidenceID},
		HypothesisIDs:         []string{hyp1.HypothesisID},
	})
	if err != nil {
		t.Fatalf("AuthorFinding: %v", err)
	}

	// Positive baseline BEFORE revocation: both evidences appear in comparison with score 55 vs -35.
	baseComp, err := h.ws.Hypotheses.CompareHypotheses(ctx, h.alice, c.CaseID, []string{hyp1.HypothesisID, hyp2.HypothesisID})
	if err != nil {
		t.Fatalf("CompareHypotheses baseline: %v", err)
	}
	if baseComp.Hypotheses[0].ConfidenceScore != 55 || len(baseComp.SharedEvidenceIDs) != 1 || len(baseComp.UnresolvedTensions) == 0 {
		t.Fatalf("unexpected baseline comparison before revocation: %+v", baseComp)
	}

	// Revoke evRevoked dynamically via SourceAuthority!
	h.ws.SourceAuthority.RevokeObject("tenant-a", "prod", "evidence", evRevoked.EvidenceID)

	// 1. Direct domain service call MUST NOT leak evRevoked into comparison or scores/tensions,
	//    and MUST recalculate hyp1 score purely from evAllowed (25) and hyp2 score as 0 (delta +25).
	comp, err := h.ws.Hypotheses.CompareHypotheses(ctx, h.alice, c.CaseID, []string{hyp1.HypothesisID, hyp2.HypothesisID})
	if err != nil {
		t.Fatalf("CompareHypotheses direct: %v", err)
	}
	rawComp, _ := json.Marshal(comp)
	if strings.Contains(string(rawComp), evRevoked.EvidenceID) {
		t.Fatalf("F01 regression (direct CompareHypotheses): revoked evidence %s leaked: %s", evRevoked.EvidenceID, string(rawComp))
	}
	if comp.Hypotheses[0].ConfidenceScore != 25 || comp.Hypotheses[1].ConfidenceScore != 0 {
		t.Fatalf("expected recalculated scores (25, 0) from authorized evidence only, got (%d, %d)",
			comp.Hypotheses[0].ConfidenceScore, comp.Hypotheses[1].ConfidenceScore)
	}
	if len(comp.SharedEvidenceIDs) != 0 || len(comp.UnresolvedTensions) != 0 {
		t.Fatalf("expected 0 shared evidence and 0 tensions after revoking %s, got shared=%v tensions=%+v",
			evRevoked.EvidenceID, comp.SharedEvidenceIDs, comp.UnresolvedTensions)
	}

	// 2. Canonical data on disk MUST NOT have been mutated/deleted by display restriction!
	storedHyp1, ok := h.ws.CaseStore.GetHypothesis("tenant-a", hyp1.HypothesisID)
	if !ok || len(storedHyp1.EvidenceLinks) != 2 {
		t.Fatalf("canonical HypothesisRecord must remain unmutated in store (expected 2 links, got %+v)", storedHyp1.EvidenceLinks)
	}

	// 3. HTTP GET /investigate/cases/{id}?tab=hypotheses (JSON AND HTML) MUST NOT leak evRevoked anywhere!
	recJSON := h.doJSON(t, http.MethodGet, "/investigate/cases/"+c.CaseID+"?tab=hypotheses", nil)
	if recJSON.Code != http.StatusOK {
		t.Fatalf("GET case hypotheses JSON status=%d body=%s", recJSON.Code, recJSON.Body.String())
	}
	if strings.Contains(recJSON.Body.String(), evRevoked.EvidenceID) {
		t.Fatalf("F01 regression (HTTP JSON): revoked evidence %s leaked in case detail payload: %s", evRevoked.EvidenceID, recJSON.Body.String())
	}
	recHTML := h.doReq(t, http.MethodGet, "/investigate/cases/"+c.CaseID+"?tab=hypotheses", "text/html", nil)
	if recHTML.Code != http.StatusOK {
		t.Fatalf("GET case hypotheses HTML status=%d", recHTML.Code)
	}
	if strings.Contains(recHTML.Body.String(), evRevoked.EvidenceID) || !strings.Contains(recHTML.Body.String(), "Tensions: 0") {
		t.Fatalf("F01 regression (HTTP HTML): revoked evidence leaked or tension count not recalculated: %s", recHTML.Body.String())
	}

	// 4. Transitive revocation: revoke backing artifact art2 (NOT evAllowed directly) ->
	//    evAllowed MUST disappear from comparison, HTTP JSON/HTML, Hypothesis TransitionState(supported),
	//    and ConfirmFinding!
	h.ws.SourceAuthority.RevokeObject("tenant-a", "prod", "artifact", art2.ArtifactID)
	compAfterArt2, err := h.ws.Hypotheses.CompareHypotheses(ctx, h.alice, c.CaseID, []string{hyp1.HypothesisID, hyp2.HypothesisID})
	if err != nil {
		t.Fatalf("CompareHypotheses after art2 revoke: %v", err)
	}
	rawComp2, _ := json.Marshal(compAfterArt2)
	if strings.Contains(string(rawComp2), evAllowed.EvidenceID) || compAfterArt2.Hypotheses[0].ConfidenceScore != 0 {
		t.Fatalf("F01 regression (backing artifact revoke): evAllowed leaked or score nonzero: %s", string(rawComp2))
	}
	if _, err := h.ws.Hypotheses.TransitionState(ctx, h.alice, hyp1.HypothesisID, casequeue.HypothesisSupported, "promote"); err == nil {
		t.Fatal("F01 regression: Hypothesis TransitionState(supported) succeeded using only revoked backing evidence")
	}

	// Confirming a Finding whose backing evidence/artifact is revoked MUST fail closed on direct service call.
	if _, err := h.ws.Findings.SubmitForReview(ctx, h.alice, fnd.FindingID, "ready"); err != nil {
		t.Fatalf("SubmitForReview: %v", err)
	}
	if _, err := h.ws.Findings.ConfirmFinding(ctx, h.bob, casequeue.ConfirmFindingRequest{
		FindingID: fnd.FindingID, ReviewMethod: "peer-review", Rationale: "approve",
	}); err == nil {
		t.Fatalf("F01 regression: ConfirmFinding succeeded despite revoked backing evidence/artifact (finding=%s)", fnd.FindingID)
	}

	// 5. Concurrent reads & comparisons under dynamic revocation MUST be race-free.
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			if idx%2 == 0 {
				if cOut, cErr := h.ws.Hypotheses.CompareHypotheses(ctx, h.alice, c.CaseID, []string{hyp1.HypothesisID, hyp2.HypothesisID}); cErr == nil {
					b, _ := json.Marshal(cOut)
					if strings.Contains(string(b), evRevoked.EvidenceID) || strings.Contains(string(b), evAllowed.EvidenceID) {
						t.Errorf("concurrent CompareHypotheses leaked revoked evidence")
					}
				}
			} else {
				r := h.doJSON(t, http.MethodGet, "/investigate/cases/"+c.CaseID+"?tab=hypotheses", nil)
				if r.Code == http.StatusOK && (strings.Contains(r.Body.String(), evRevoked.EvidenceID) || strings.Contains(r.Body.String(), evAllowed.EvidenceID)) {
					t.Errorf("concurrent HTTP GET leaked revoked evidence")
				}
			}
		}(i)
	}
	wg.Wait()

	// 6. Restart persistence: reload workspace from same durable directory & re-apply revocation ->
	//    canonical data persists intact, and fresh session still enforces indirect revocation!
	hRestart := newF01F02TestHarnessAtDir(t, h.dir)
	hRestart.ws.SourceAuthority.RevokeObject("tenant-a", "prod", "evidence", evRevoked.EvidenceID)
	compRestart, err := hRestart.ws.Hypotheses.CompareHypotheses(ctx, hRestart.bob, c.CaseID, []string{hyp1.HypothesisID, hyp2.HypothesisID})
	if err != nil {
		t.Fatalf("CompareHypotheses after restart: %v", err)
	}
	rawRestart, _ := json.Marshal(compRestart)
	if strings.Contains(string(rawRestart), evRevoked.EvidenceID) || !strings.Contains(string(rawRestart), evAllowed.EvidenceID) {
		t.Fatalf("after restart, expected evAllowed present and evRevoked scrubbed, got: %s", string(rawRestart))
	}
}

// TestF01_TimelineHuntSavedQueryAndEntityIndirectRevocation verifies F01 across Timeline
// (backing Artifact/ancestor revocation + DisputeEntry SupersededByID scrubbing), Entity Pivot/Relations,
// Hunt GET & ReuseFromArchive, and Saved Query GET indirect references.
func TestF01_TimelineHuntSavedQueryAndEntityIndirectRevocation(t *testing.T) {
	ctx := context.Background()
	h := newF01F02TestHarness(t)

	c, err := h.ws.Cases.CreateCase(ctx, h.alice, casequeue.CreateCaseRequest{
		HumanID: "CASE-F01-X", Title: "Cross-Surface Indirect Case", Objective: "Verify indirect refs", Scope: "prod", OwnerRef: "alice",
	})
	if err != nil {
		t.Fatalf("CreateCase: %v", err)
	}
	artParent, err := h.ws.Artifacts.RegisterArtifact(ctx, h.alice, casequeue.RegisterArtifactRequest{
		CaseID: c.CaseID, ArtifactType: "pcap", Origin: "sensor-edr-1", AcquisitionMethod: "live-capture",
	})
	if err != nil {
		t.Fatalf("RegisterArtifact artParent: %v", err)
	}
	artChild, err := h.ws.Artifacts.CreateDerivative(ctx, h.alice, artParent.ArtifactID, "decoded", "decode", "p1", "child")
	if err != nil {
		t.Fatalf("CreateDerivative: %v", err)
	}
	evChild, err := h.ws.Evidence.CreateEvidence(ctx, h.alice, casequeue.CreateEvidenceRequest{
		CaseID: c.CaseID, SourceKind: "artifact", SourceID: artChild.ArtifactID,
		Origin: "sensor-edr-1", AcquisitionMethod: "live-capture", QualificationNote: "backed by artChild",
	})
	if err != nil {
		t.Fatalf("CreateEvidence: %v", err)
	}

	// Timeline: authorize reading evidence entry backed by artChild -> revoke ancestor artParent -> MUST deny!
	tlPrincipal := timeline.PrincipalIdentity{
		ActorRef: "alice", TenantRef: "tenant-a", EnvironmentRef: "prod",
		Permissions: h.alice.Permissions,
	}
	ident, err := h.ws.SourceAuthority.ResolveSourceIdentity(ctx, "tenant-a", "prod", c.CaseID, "evidence:"+evChild.EvidenceID)
	if err != nil {
		t.Fatalf("ResolveSourceIdentity: %v", err)
	}
	if dec, err := h.ws.SourceAuthority.AuthorizeSourceRead(ctx, tlPrincipal, ident, casequeue.PermEvidenceRead); err != nil || dec != "allow" {
		t.Fatalf("expected allow before ancestor revoke, got dec=%q err=%v", dec, err)
	}
	h.ws.SourceAuthority.RevokeObject("tenant-a", "prod", "artifact", artParent.ArtifactID)
	if dec, err := h.ws.SourceAuthority.AuthorizeSourceRead(ctx, tlPrincipal, ident, casequeue.PermEvidenceRead); err != nil || dec != "deny" {
		t.Fatalf("F01 regression (Timeline transitive artifact ancestor): expected deny after revoking %s, got dec=%q err=%v", artParent.ArtifactID, dec, err)
	}

	// Entity merge + pivot: merged_into_id and revoked object_links MUST NOT leak in PrepareEntityPivot or Case GET.
	ent1, err := h.ws.ObjectLinks.RegisterEntity(ctx, h.alice, c.CaseID, "ip", "198.51.100.10", casequeue.EntityResolved)
	if err != nil {
		t.Fatalf("RegisterEntity ent1: %v", err)
	}
	ent2, err := h.ws.ObjectLinks.RegisterEntity(ctx, h.alice, c.CaseID, "ip", "198.51.100.11", casequeue.EntityResolved)
	if err != nil {
		t.Fatalf("RegisterEntity ent2: %v", err)
	}
	if _, err := h.ws.ObjectLinks.LinkObjects(ctx, h.alice, casequeue.LinkObjectsRequest{
		CaseID: c.CaseID, FromKind: "entity", FromID: ent1.EntityID, ToKind: "entity", ToID: ent2.EntityID,
		RelationType: "communicates-with", SourceRef: "edr", ObservedAt: h.now.Add(-2 * time.Hour),
	}); err != nil {
		t.Fatalf("LinkObjects: %v", err)
	}
	prop, err := h.ws.ObjectLinks.ProposeMerge(ctx, h.alice, ent1.EntityID, ent2.EntityID, "same host")
	if err != nil {
		t.Fatalf("ProposeMerge: %v", err)
	}
	if _, err := h.ws.ObjectLinks.ApproveMergeBySharedOwner(ctx, h.alice, prop.ProposalID, "approved"); err != nil {
		t.Fatalf("ApproveMergeBySharedOwner: %v", err)
	}
	// Revoke ent2 -> PrepareEntityPivot on ent1 MUST scrub merged_into_id AND exclude ent2's link timestamp!
	h.ws.SourceAuthority.RevokeObject("tenant-a", "prod", "entity", ent2.EntityID)
	piv, err := h.ws.ObjectLinks.PrepareEntityPivot(ctx, h.alice, casequeue.PrepareEntityPivotRequest{
		EntityID: ent1.EntityID, Target: casequeue.PivotTargetEventSearch,
	})
	if err != nil {
		t.Fatalf("PrepareEntityPivot: %v", err)
	}
	if piv.ReturnContext["merged_into_id"] != "" || piv.TimeStart != "" {
		t.Fatalf("F01 regression (Entity pivot): leaked revoked merged_into_id=%q or link time_start=%q",
			piv.ReturnContext["merged_into_id"], piv.TimeStart)
	}
	recCase := h.doJSON(t, http.MethodGet, "/investigate/cases/"+c.CaseID+"?tab=entities", nil)
	if recCase.Code != http.StatusOK || strings.Contains(recCase.Body.String(), ent2.EntityID) {
		t.Fatalf("F01 regression (Case GET entities): revoked ent2 (%s) leaked in %s", ent2.EntityID, recCase.Body.String())
	}

	// SavedQuery + Hunt: revoking SavedQuery MUST scrub it from Hunt GET and Hunt ReuseFromArchive!
	qCaller := savedquery.CallerContext{
		PrincipalID: "alice", ActiveTenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"},
		ActiveEnvironmentRef: "prod", AuthorizedEnvironments: []string{"prod"},
		Permissions: h.alice.Permissions,
	}
	qAsset, qCode := h.ws.QueryAssets.CreateDraft(ctx, qCaller, savedquery.CreateAssetRequest{
		AssetID: "sq-f01-rev", TenantRef: "tenant-a", EnvironmentRef: "prod", AssetKind: savedquery.AssetSavedSearch,
		Name: "F01 Query", Description: "test", QueryText: `source.ip = "198.51.100.42"`,
		RequiredSourceIDs: []string{"edr"}, SharingScope: savedquery.SharePersonal, CorrelationID: "corr-q1",
	})
	if qCode != savedquery.ErrorNone || qAsset == nil {
		t.Fatalf("QueryAssets.CreateDraft failed: %v", qCode)
	}
	hCaller := hunt.CallerContext{
		PrincipalID: "alice", ActiveTenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"},
		ActiveEnvironmentRef: "prod", AuthorizedEnvironments: []string{"prod"},
		Permissions: h.alice.Permissions,
	}
	hRec, hCode := h.ws.Hunts.CreateDraft(ctx, hCaller, hunt.CreateHuntRequest{
		HuntID: "hunt-f01-1", TenantRef: "tenant-a", EnvironmentRef: "prod", Question: "Q", Scope: "prod",
		OwnerRef: "alice", TimeStart: h.now.Add(-time.Hour).Format(time.RFC3339), TimeEnd: h.now.Format(time.RFC3339),
		CorrelationID: "corr-h0",
	})
	if hCode != hunt.ErrorNone || hRec == nil {
		t.Fatalf("Hunts.CreateDraft: %v", hCode)
	}
	hRec, hCode = h.ws.Hunts.LinkReference(ctx, hCaller, "tenant-a", "prod", "hunt-f01-1", hRec.Revision, hunt.Reference{
		Kind: hunt.ReferenceQuery, ID: qAsset.QueryRef, TenantRef: "tenant-a", EnvironmentRef: "prod",
		AccessDecision: hunt.AccessAllow, State: hunt.ReferenceAvailable, QueryRef: qAsset.QueryRef, Version: qAsset.QueryVersion,
	}, "corr-1")
	if hCode != hunt.ErrorNone {
		t.Fatalf("LinkReference: %v", hCode)
	}
	hRec, hCode = h.ws.Hunts.TransitionState(ctx, hCaller, hunt.TransitionHuntRequest{
		TenantRef: "tenant-a", EnvironmentRef: "prod", HuntID: "hunt-f01-1", ExpectedRevision: hRec.Revision,
		TargetState: hunt.HuntStateActive, Reason: "start", CorrelationID: "corr-2",
	})
	if hCode != hunt.ErrorNone {
		t.Fatalf("Transition active: %v", hCode)
	}
	hRec, hCode = h.ws.Hunts.TransitionState(ctx, hCaller, hunt.TransitionHuntRequest{
		TenantRef: "tenant-a", EnvironmentRef: "prod", HuntID: "hunt-f01-1", ExpectedRevision: hRec.Revision,
		TargetState: hunt.HuntStateInconclusive, Conclusion: "done", Limitations: []string{"bounded"}, Reason: "done", CorrelationID: "corr-3",
	})
	if hCode != hunt.ErrorNone {
		t.Fatalf("Transition completed: %v", hCode)
	}
	hRec, hCode = h.ws.Hunts.TransitionState(ctx, hCaller, hunt.TransitionHuntRequest{
		TenantRef: "tenant-a", EnvironmentRef: "prod", HuntID: "hunt-f01-1", ExpectedRevision: hRec.Revision,
		TargetState: hunt.HuntStateArchived, Reason: "archive", CorrelationID: "corr-4",
	})
	if hCode != hunt.ErrorNone {
		t.Fatalf("Transition archived: %v", hCode)
	}

	// Revoke the SavedQuery in SourceAuthority!
	h.ws.SourceAuthority.RevokeObject("tenant-a", "prod", "query", qAsset.QueryRef)
	recHunt := h.doJSON(t, http.MethodGet, "/investigate/hunts/hunt-f01-1", nil)
	if recHunt.Code != http.StatusOK || strings.Contains(recHunt.Body.String(), qAsset.QueryRef) {
		t.Fatalf("F01 regression (Hunt GET): revoked query %s leaked in %s", qAsset.QueryRef, recHunt.Body.String())
	}
	reused, rCode := h.ws.Hunts.ReuseFromArchive(ctx, hCaller, "tenant-a", "prod", "hunt-f01-1", "hunt-f01-reused",
		h.now.Add(-30*time.Minute).Format(time.RFC3339), h.now.Format(time.RFC3339), "corr-5")
	if rCode != hunt.ErrorNone || len(reused.References) != 0 {
		t.Fatalf("F01 regression (Hunt ReuseFromArchive): expected 0 refs after revoking %s, got code=%v refs=%+v", qAsset.QueryRef, rCode, reused.References)
	}

	// Revoke the Hunt itself -> GET /investigate/hunts/hunt-f01-1 MUST return 404!
	h.ws.SourceAuthority.RevokeObject("tenant-a", "prod", "hunt", "hunt-f01-1")
	if recRevHunt := h.doJSON(t, http.MethodGet, "/investigate/hunts/hunt-f01-1", nil); recRevHunt.Code != http.StatusNotFound {
		t.Fatalf("F01 regression: expected 404 for revoked hunt, got %d", recRevHunt.Code)
	}
}

// TestF02_TransitiveExportAuthorization_ArtifactAndEvidence verifies F02 end-to-end across
// multi-level Artifact derivation chains (A -> B -> C), ancestor revocation, direct domain calls,
// non-artifact backing source revocation, and multi-level Evidence supersession chains (ev1 -> ev2 -> ev3)
// proving zero leak in IDs, digests, transformations, custody chains, rationales, redaction markers, and ManifestDigest.
func TestF02_TransitiveExportAuthorization_ArtifactAndEvidence(t *testing.T) {
	ctx := context.Background()
	h := newF01F02TestHarness(t)

	c, err := h.ws.Cases.CreateCase(ctx, h.alice, casequeue.CreateCaseRequest{
		HumanID: "CASE-F02-1", Title: "F02 Transitive Export Case", Objective: "Verify export authz", Scope: "prod", OwnerRef: "alice",
	})
	if err != nil {
		t.Fatalf("CreateCase: %v", err)
	}
	artA, err := h.ws.Artifacts.RegisterArtifact(ctx, h.alice, casequeue.RegisterArtifactRequest{
		CaseID: c.CaseID, ArtifactType: "pcap", Origin: "sensor-edr-1", AcquisitionMethod: "live-capture",
		SourceRef: "edr-01", DigestRef: "sha256:aaaa1111aaaa1111aaaa1111aaaa1111aaaa1111aaaa1111aaaa1111aaaa1111",
	})
	if err != nil {
		t.Fatalf("RegisterArtifact artA: %v", err)
	}
	artB, err := h.ws.Artifacts.CreateDerivative(ctx, h.alice, artA.ArtifactID, "decoded-http", "secret-decode-B", "parser-v1", "derive B")
	if err != nil {
		t.Fatalf("CreateDerivative artB: %v", err)
	}
	artC, err := h.ws.Artifacts.CreateDerivative(ctx, h.alice, artB.ArtifactID, "extracted-ioc", "secret-extract-C", "parser-v2", "derive C")
	if err != nil {
		t.Fatalf("CreateDerivative artC: %v", err)
	}
	artD, err := h.ws.Artifacts.CreateDerivative(ctx, h.alice, artA.ArtifactID, "visible-sibling", "keep-D", "parser-v3", "derive D")
	if err != nil {
		t.Fatalf("CreateDerivative artD: %v", err)
	}

	// Revoke middle derivative artB!
	h.ws.SourceAuthority.RevokeObject("tenant-a", "prod", "artifact", artB.ArtifactID)

	// 1. Exporting artA with IncludeDerivatives=true MUST keep visible sibling artD,
	//    silently prune artB AND descendant artC without leaking IDs, transformations, or oracle markers!
	recArt := h.doJSON(t, http.MethodPost, "/investigate/cases/artifacts/export-prep", map[string]any{
		"artifact_id": artA.ArtifactID, "format": "manifest", "classification": "internal",
		"recipient_ref": "soc-team", "include_derivatives": true, "rationale": "export A",
	})
	if recArt.Code != http.StatusOK {
		t.Fatalf("POST artifacts/export-prep status=%d body=%s", recArt.Code, recArt.Body.String())
	}
	bodyArt := recArt.Body.String()
	for _, forbidden := range []string{artB.ArtifactID, artC.ArtifactID, "secret-decode-B", "secret-extract-C", "revoked"} {
		if strings.Contains(strings.ToLower(bodyArt), strings.ToLower(forbidden)) {
			t.Fatalf("F02 regression (Artifact derivatives): forbidden token %q leaked in export manifest: %s", forbidden, bodyArt)
		}
	}
	if !strings.Contains(bodyArt, artD.ArtifactID) {
		t.Fatalf("expected authorized sibling derivative %s preserved in export manifest: %s", artD.ArtifactID, bodyArt)
	}

	// 2. Exporting artC (whose parent artB is revoked) MUST fail closed (and NOT increment artC's revision)!
	revBeforeC := artC.Revision
	if _, err := h.ws.Artifacts.PrepareArtifactExport(ctx, h.alice, casequeue.PrepareArtifactExportRequest{
		ArtifactID: artC.ArtifactID, Format: "manifest", Classification: "internal",
		RecipientRef: "soc-team", Rationale: "export C with revoked parent",
	}); err == nil {
		t.Fatalf("F02 regression (Artifact ancestor): PrepareArtifactExport succeeded for %s despite revoked parent %s", artC.ArtifactID, artB.ArtifactID)
	}
	if afterC, ok := h.ws.CaseStore.GetArtifact("tenant-a", artC.ArtifactID); !ok || afterC.Revision != revBeforeC {
		t.Fatalf("denied PrepareArtifactExport must not mutate artC revision (before=%d after=%d)", revBeforeC, afterC.Revision)
	}

	// 3. Multi-level Evidence supersession chain: ev1(artA) -> ev2(art2) -> ev3(art3).
	art2, err := h.ws.Artifacts.RegisterArtifact(ctx, h.alice, casequeue.RegisterArtifactRequest{
		CaseID: c.CaseID, ArtifactType: "pcap", Origin: "sensor-edr-2", AcquisitionMethod: "live-capture",
		SourceRef: "edr-02", DigestRef: "sha256:bbbb2222bbbb2222bbbb2222bbbb2222bbbb2222bbbb2222bbbb2222bbbb2222",
	})
	if err != nil {
		t.Fatalf("RegisterArtifact art2: %v", err)
	}
	art3, err := h.ws.Artifacts.RegisterArtifact(ctx, h.alice, casequeue.RegisterArtifactRequest{
		CaseID: c.CaseID, ArtifactType: "pcap", Origin: "sensor-edr-3", AcquisitionMethod: "live-capture",
		SourceRef: "edr-03", DigestRef: "sha256:cccc3333cccc3333cccc3333cccc3333cccc3333cccc3333cccc3333cccc3333",
	})
	if err != nil {
		t.Fatalf("RegisterArtifact art3: %v", err)
	}
	ev1, err := h.ws.Evidence.CreateEvidence(ctx, h.alice, casequeue.CreateEvidenceRequest{
		CaseID: c.CaseID, SourceKind: "artifact", SourceID: artA.ArtifactID,
		Origin: "sensor-edr-1", AcquisitionMethod: "live-capture", QualificationNote: "secret-note-ev1",
		Transformations: []string{"secret-transform-ev1"},
	})
	if err != nil {
		t.Fatalf("CreateEvidence ev1: %v", err)
	}
	sup12, err := h.ws.Evidence.SupersedeEvidence(ctx, h.alice, casequeue.SupersedeEvidenceRequest{
		OlderEvidenceID: ev1.EvidenceID, ExpectedRevision: ev1.Revision, SourceKind: "artifact", SourceID: art2.ArtifactID,
		Origin: "sensor-edr-2", AcquisitionMethod: "live-capture", QualificationNote: "note-ev2",
		Transformations: []string{"transform-ev2"}, Rationale: "replace with art2",
	})
	if err != nil {
		t.Fatalf("SupersedeEvidence ev1->ev2: %v", err)
	}
	ev2 := sup12.Successor
	sup23, err := h.ws.Evidence.SupersedeEvidence(ctx, h.alice, casequeue.SupersedeEvidenceRequest{
		OlderEvidenceID: ev2.EvidenceID, ExpectedRevision: ev2.Revision, SourceKind: "artifact", SourceID: art3.ArtifactID,
		Origin: "sensor-edr-3", AcquisitionMethod: "live-capture", QualificationNote: "note-ev3",
		Transformations: []string{"transform-ev3"}, Rationale: "replace with art3",
	})
	if err != nil {
		t.Fatalf("SupersedeEvidence ev2->ev3: %v", err)
	}
	ev3 := sup23.Successor

	// Revoke BOTH predecessor ev1 AND successor ev3 -> exporting middle ev2 MUST NOT leak
	// ev1, artA, secret-transform-ev1, secret-note-ev1, OR ev3 (SupersededByID / "superseded by ev3")!
	h.ws.SourceAuthority.RevokeObject("tenant-a", "prod", "evidence", ev1.EvidenceID)
	h.ws.SourceAuthority.RevokeObject("tenant-a", "prod", "evidence", ev3.EvidenceID)
	recEv2 := h.doJSON(t, http.MethodPost, "/investigate/cases/evidence/export-prep", map[string]any{
		"case_id": c.CaseID, "evidence_ids": []string{ev2.EvidenceID}, "format": "manifest",
		"classification": "internal", "recipient_ref": "soc-team", "rationale": "export ev2",
	})
	if recEv2.Code != http.StatusOK {
		t.Fatalf("POST evidence/export-prep ev2 status=%d body=%s", recEv2.Code, recEv2.Body.String())
	}
	bodyEv2 := recEv2.Body.String()
	for _, forbidden := range []string{
		ev1.EvidenceID, ev3.EvidenceID, artA.ArtifactID, artA.DigestRef,
		"secret-transform-ev1", "secret-note-ev1",
	} {
		if strings.Contains(bodyEv2, forbidden) {
			t.Fatalf("F02 regression (Evidence transitive supersession): forbidden %q leaked in ev2 export manifest: %s", forbidden, bodyEv2)
		}
	}
	if !strings.Contains(bodyEv2, "transform-ev2") || !strings.Contains(bodyEv2, `"export_engine_owned":false`) {
		t.Fatalf("expected authorized ev2 own transform and Shared Export boundary preserved: %s", bodyEv2)
	}

	// 4. Revoke art2 (ev2's OWN backing artifact) -> exporting ev2 MUST fail closed on direct call & HTTP!
	h.ws.SourceAuthority.RevokeObject("tenant-a", "prod", "artifact", art2.ArtifactID)
	if _, err := h.ws.Evidence.PrepareEvidenceExportPackage(ctx, h.alice, casequeue.PrepareEvidenceExportRequest{
		CaseID: c.CaseID, EvidenceIDs: []string{ev2.EvidenceID}, Format: "manifest",
		Classification: "internal", RecipientRef: "soc-team", Rationale: "export ev2 with revoked art2",
	}); err == nil {
		t.Fatalf("F02 regression (Evidence backing artifact): export succeeded despite revoked backing artifact %s", art2.ArtifactID)
	}

	// 5. Non-artifact Evidence ("document" & "result"): revoking external source MUST fail closed on export!
	h.ws.EvidenceSources.RegisterExternalSource(RegisteredExternalSource{
		TenantRef: "tenant-a", EnvironmentRef: "prod", CaseID: c.CaseID, Kind: "document", ID: "doc-f02-1", Available: true,
	})
	evDoc, err := h.ws.Evidence.CreateEvidence(ctx, h.alice, casequeue.CreateEvidenceRequest{
		CaseID: c.CaseID, SourceKind: "document", SourceID: "doc-f02-1",
		Origin: "sharepoint-secops", AcquisitionMethod: "api-pull", QualificationNote: "external doc",
	})
	if err != nil {
		t.Fatalf("CreateEvidence doc: %v", err)
	}
	h.ws.SourceAuthority.RevokeObject("tenant-a", "prod", "document", "doc-f02-1")
	if _, err := h.ws.Evidence.PrepareEvidenceExportPackage(ctx, h.alice, casequeue.PrepareEvidenceExportRequest{
		CaseID: c.CaseID, EvidenceIDs: []string{evDoc.EvidenceID}, Format: "manifest",
		Classification: "internal", RecipientRef: "soc-team", Rationale: "export revoked doc",
	}); err == nil {
		t.Fatal("F02 regression (Evidence non-artifact source): export succeeded despite revoked document source")
	}

	// 6. Direct domain bypass check: revoking the Case MUST reject PrepareArtifactExport & PrepareEvidenceExportPackage directly!
	h.ws.CaseAuthority.RevokeCaseForScope("tenant-a", "prod", c.CaseID)
	if _, err := h.ws.Artifacts.PrepareArtifactExport(ctx, h.alice, casequeue.PrepareArtifactExportRequest{
		ArtifactID: artD.ArtifactID, Format: "manifest", Classification: "internal",
		RecipientRef: "soc-team", Rationale: "revoked case",
	}); err == nil {
		t.Fatal("F02 regression: PrepareArtifactExport succeeded after Case revocation")
	}
}

// TestF01_SavedQueryHuntTimelineAndObjectAuthzBranchCoverage exercises all F01 HTTP & wiring
// indirect-sanitization branches: SavedQuery Lineage/Replacement/Supersedes/LinkedHunt/LinkedCase scrubbing,
// Hunt DerivedFromHunt/PromotedCaseRefs/5-kind ref scrubbing, StoreSourceAuthority telemetry/result/document/event-artifact
// lineage checks, and WorkspaceObjectAuthorizer incident/composite-event/ref-resolver revocation.
func TestF01_SavedQueryHuntTimelineAndObjectAuthzBranchCoverage(t *testing.T) {
	ctx := context.Background()
	h := newF01F02TestHarness(t)

	c, err := h.ws.Cases.CreateCase(ctx, h.alice, casequeue.CreateCaseRequest{
		HumanID: "CASE-F01-COV", Title: "Branch Coverage Case", Objective: "Cover F01 sanitizers", Scope: "prod", OwnerRef: "alice",
	})
	if err != nil {
		t.Fatalf("CreateCase: %v", err)
	}

	// 1. SavedQuery GET sanitization: create real reciprocal supersession chain q1 -> q2 -> q3 via service API,
	// attach linked hunt/case refs via store CAS, then revoke q1, q3, linked hunt, and linked case.
	qCaller := savedquery.CallerContext{
		PrincipalID: "alice", ActiveTenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"},
		ActiveEnvironmentRef: "prod", AuthorizedEnvironments: []string{"prod"},
		Permissions: h.alice.Permissions,
	}
	q1, code := h.ws.QueryAssets.CreateDraft(ctx, qCaller, savedquery.CreateAssetRequest{
		AssetID: "sq-cov-1", TenantRef: "tenant-a", EnvironmentRef: "prod", AssetKind: savedquery.AssetSavedSearch,
		Name: "Cov Query 1", QueryText: `source.ip = "198.51.100.42"`, RequiredSourceIDs: []string{"edr"},
		SharingScope: savedquery.SharePersonal, CorrelationID: "corr-sq1",
	})
	if code != savedquery.ErrorNone || q1 == nil {
		t.Fatalf("CreateDraft sq-cov-1: %v", code)
	}
	q2, code := h.ws.QueryAssets.Duplicate(ctx, qCaller, "tenant-a", q1.AssetID, "sq-cov-2", "Cov Query 2", "corr-sq2")
	if code != savedquery.ErrorNone || q2 == nil {
		t.Fatalf("Duplicate sq-cov-2: %v", code)
	}
	q3, code := h.ws.QueryAssets.CreateDraft(ctx, qCaller, savedquery.CreateAssetRequest{
		AssetID: "sq-cov-3", TenantRef: "tenant-a", EnvironmentRef: "prod", AssetKind: savedquery.AssetSavedSearch,
		Name: "Cov Query 3", QueryText: `source.ip = "198.51.100.42"`, RequiredSourceIDs: []string{"edr"},
		SharingScope: savedquery.SharePersonal, CorrelationID: "corr-sq3",
	})
	if code != savedquery.ErrorNone || q3 == nil {
		t.Fatalf("CreateDraft sq-cov-3: %v", code)
	}
	if _, _, sCode := h.ws.QueryAssets.Supersede(ctx, qCaller, "tenant-a", q1.AssetID, q2.AssetID, "upgrade v2", "corr-sup-12"); sCode != savedquery.ErrorNone {
		t.Fatalf("Supersede q1->q2: %v", sCode)
	}
	if _, _, sCode := h.ws.QueryAssets.Supersede(ctx, qCaller, "tenant-a", q2.AssetID, q3.AssetID, "upgrade v3", "corr-sup-23"); sCode != savedquery.ErrorNone {
		t.Fatalf("Supersede q2->q3: %v", sCode)
	}
	// Attach linked hunt/case refs via store CAS (keeping reciprocal supersession intact).
	storedQ2, gErr := h.ws.AssetStore.Get(ctx, "tenant-a", q2.AssetID)
	if gErr != nil {
		t.Fatalf("AssetStore.Get sq-cov-2: %v", gErr)
	}
	expRevQ2 := storedQ2.Revision
	storedQ2.LinkedHuntRefs = []string{"hunt-revoked-1"}
	storedQ2.LinkedCaseRefs = []string{c.CaseID}
	storedQ2.Revision++
	if err := h.ws.AssetStore.CompareAndSwap(ctx, expRevQ2, storedQ2); err != nil {
		t.Fatalf("AssetStore.CompareAndSwap: %v", err)
	}

	h.ws.SourceAuthority.RevokeObject("tenant-a", "prod", "saved-query", q1.AssetID)
	h.ws.SourceAuthority.RevokeObject("tenant-a", "prod", "saved-query", q3.AssetID)
	h.ws.SourceAuthority.RevokeObject("tenant-a", "prod", "hunt", "hunt-revoked-1")
	h.ws.CaseAuthority.RevokeCaseForScope("tenant-a", "prod", c.CaseID)

	recSQ2 := h.doJSON(t, http.MethodGet, "/investigate/saved-queries/"+q2.AssetID, nil)
	if recSQ2.Code != http.StatusOK {
		t.Fatalf("GET saved-queries/%s status=%d body=%s", q2.AssetID, recSQ2.Code, recSQ2.Body.String())
	}
	for _, forbidden := range []string{q1.AssetID, q3.AssetID, "hunt-revoked-1", c.CaseID} {
		if strings.Contains(recSQ2.Body.String(), forbidden) {
			t.Fatalf("F01 regression (SavedQuery GET): revoked indirect ref %q leaked: %s", forbidden, recSQ2.Body.String())
		}
	}
	// SavedQuery list also sanitizes q2 and hides revoked q1/q3!
	recSQList := h.doJSON(t, http.MethodGet, "/investigate/saved-queries", nil)
	if recSQList.Code != http.StatusOK {
		t.Fatalf("GET saved-queries status=%d body=%s", recSQList.Code, recSQList.Body.String())
	}
	for _, forbidden := range []string{q1.AssetID, q3.AssetID, "hunt-revoked-1", c.CaseID} {
		if strings.Contains(recSQList.Body.String(), forbidden) {
			t.Fatalf("F01 regression (SavedQuery LIST): revoked indirect ref %q leaked: %s", forbidden, recSQList.Body.String())
		}
	}
	// Revoked SavedQuery itself returns 404 on detail!
	if recSQ1 := h.doJSON(t, http.MethodGet, "/investigate/saved-queries/"+q1.AssetID, nil); recSQ1.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for revoked saved query %s, got %d", q1.AssetID, recSQ1.Code)
	}

	// 1b. Hunt GET sanitization: create real parent hunt-revoked-1, derive/link refs, then revoke them.
	hCaller := hunt.CallerContext{
		PrincipalID: "alice", ActiveTenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"},
		ActiveEnvironmentRef: "prod", AuthorizedEnvironments: []string{"prod"},
		Permissions: h.alice.Permissions,
	}
	if parentH, pCode := h.ws.Hunts.CreateDraft(ctx, hCaller, hunt.CreateHuntRequest{
		HuntID: "hunt-revoked-1", TenantRef: "tenant-a", EnvironmentRef: "prod",
		Question: "Parent hunt to revoke", Scope: "prod", Objectives: []string{"obj0"},
		TimeStart: h.now.Add(-time.Hour).Format(time.RFC3339), TimeEnd: h.now.Format(time.RFC3339),
		OwnerRef: "alice", CorrelationID: "corr-hcov0",
	}); pCode != hunt.ErrorNone || parentH == nil {
		t.Fatalf("CreateDraft hunt-revoked-1: %v", pCode)
	}
	hRec, hCode := h.ws.Hunts.CreateDraft(ctx, hCaller, hunt.CreateHuntRequest{
		HuntID: "hunt-cov-1", TenantRef: "tenant-a", EnvironmentRef: "prod",
		Question: "Cover hunt sanitizer question", Scope: "prod", Objectives: []string{"obj1"},
		TimeStart: h.now.Add(-time.Hour).Format(time.RFC3339), TimeEnd: h.now.Format(time.RFC3339),
		OwnerRef: "alice", CorrelationID: "corr-hcov1",
	})
	if hCode != hunt.ErrorNone || hRec == nil {
		t.Fatalf("CreateDraft hunt-cov-1: %v", hCode)
	}
	storedH, _ := h.ws.HuntStore.Get(ctx, "tenant-a", hRec.HuntID)
	expHRev := storedH.Revision
	storedH.DerivedFromHuntID = "hunt-revoked-1"
	storedH.PromotedCaseRefs = []string{c.CaseID}
	storedH.References = []hunt.Reference{
		{Kind: hunt.ReferenceQuery, ID: q1.AssetID, State: hunt.ReferenceAvailable},
		{Kind: hunt.ReferenceCase, ID: c.CaseID, State: hunt.ReferenceAvailable},
		{Kind: hunt.ReferenceSearchJob, ID: "job-rev-1", State: hunt.ReferenceAvailable},
		{Kind: hunt.ReferenceHypothesis, ID: "hyp-rev-h1", State: hunt.ReferenceAvailable},
		{Kind: hunt.ReferenceIncident, ID: "inc-rev-h1", State: hunt.ReferenceAvailable},
	}
	storedH.Revision++
	if err := h.ws.HuntStore.CompareAndSwap(ctx, expHRev, storedH); err != nil {
		t.Fatalf("HuntStore.CompareAndSwap: %v", err)
	}
	h.ws.SourceAuthority.RevokeObject("tenant-a", "prod", "search-job", "job-rev-1")
	h.ws.SourceAuthority.RevokeObject("tenant-a", "prod", "hypothesis", "hyp-rev-h1")
	h.ws.SourceAuthority.RevokeObject("tenant-a", "prod", "incident", "inc-rev-h1")
	recHunt := h.doJSON(t, http.MethodGet, "/investigate/hunts/"+hRec.HuntID, nil)
	if recHunt.Code != http.StatusOK {
		t.Fatalf("GET hunts/%s status=%d body=%s", hRec.HuntID, recHunt.Code, recHunt.Body.String())
	}
	for _, forbidden := range []string{"hunt-revoked-1", c.CaseID, q1.AssetID, "job-rev-1", "hyp-rev-h1", "inc-rev-h1"} {
		if strings.Contains(recHunt.Body.String(), forbidden) {
			t.Fatalf("F01 regression (Hunt GET): revoked indirect ref %q leaked: %s", forbidden, recHunt.Body.String())
		}
	}

	// 2. StoreSourceAuthority timeline transitive checks for telemetry-event, result, document, and event-backed artifact!
	c2, err := h.ws.Cases.CreateCase(ctx, h.alice, casequeue.CreateCaseRequest{
		HumanID: "CASE-F01-TL", Title: "Timeline Transitive Case", Objective: "Cover timeline", Scope: "prod", OwnerRef: "alice",
	})
	if err != nil {
		t.Fatalf("CreateCase c2: %v", err)
	}
	h.ws.EvidenceSources.RegisterExternalSource(RegisteredExternalSource{
		TenantRef: "tenant-a", EnvironmentRef: "prod", CaseID: c2.CaseID, Kind: "document", ID: "doc-tl-1", Available: true,
	})
	h.ws.EvidenceSources.RegisterExternalSource(RegisteredExternalSource{
		TenantRef: "tenant-a", EnvironmentRef: "prod", CaseID: c2.CaseID, Kind: "result", ID: "res-tl-1", Available: true,
	})
	evDoc, err := h.ws.Evidence.CreateEvidence(ctx, h.alice, casequeue.CreateEvidenceRequest{
		CaseID: c2.CaseID, SourceKind: "document", SourceID: "doc-tl-1",
		Origin: "doc:doc-tl-1", AcquisitionMethod: "api", QualificationNote: "doc note",
	})
	if err != nil {
		t.Fatalf("CreateEvidence doc: %v", err)
	}
	evRes, err := h.ws.Evidence.CreateEvidence(ctx, h.alice, casequeue.CreateEvidenceRequest{
		CaseID: c2.CaseID, SourceKind: "result", SourceID: "res-tl-1",
		Origin: "result:res-tl-1", AcquisitionMethod: "api", QualificationNote: "res note",
	})
	if err != nil {
		t.Fatalf("CreateEvidence res: %v", err)
	}
	artAtt, err := h.ws.Artifacts.PromoteAttachmentToArtifact(ctx, h.alice, c2.CaseID, "att-tl-1", "note-tl-1", "blob", "manual", "promote")
	if err != nil {
		t.Fatalf("PromoteAttachmentToArtifact: %v", err)
	}
	tlPrin := timeline.PrincipalIdentity{ActorRef: "alice", TenantRef: "tenant-a", EnvironmentRef: "prod", Permissions: h.alice.Permissions}

	// Verify allow -> revoke -> deny on document evidence, result evidence, and attachment artifact.
	for _, tc := range []struct {
		ref, perm, revKind, revID string
	}{
		{"evidence:" + evDoc.EvidenceID, casequeue.PermEvidenceRead, "document", "doc-tl-1"},
		{"evidence:" + evRes.EvidenceID, casequeue.PermEvidenceRead, "result", "res-tl-1"},
		{"artifact:" + artAtt.ArtifactID, casequeue.PermArtifactRead, "attachment", "att-tl-1"},
	} {
		ident, iErr := h.ws.SourceAuthority.ResolveSourceIdentity(ctx, "tenant-a", "prod", c2.CaseID, tc.ref)
		if iErr != nil {
			t.Fatalf("ResolveSourceIdentity(%s): %v", tc.ref, iErr)
		}
		if dec, _ := h.ws.SourceAuthority.AuthorizeSourceRead(ctx, tlPrin, ident, tc.perm); dec != "allow" {
			t.Fatalf("expected allow before revoke for %s, got %q", tc.ref, dec)
		}
		h.ws.SourceAuthority.RevokeObject("tenant-a", "prod", tc.revKind, tc.revID)
		if dec, _ := h.ws.SourceAuthority.AuthorizeSourceRead(ctx, tlPrin, ident, tc.perm); dec != "deny" {
			t.Fatalf("expected deny after revoking %s:%s for %s, got %q", tc.revKind, tc.revID, tc.ref, dec)
		}
	}

	// 3. WorkspaceObjectAuthorizer direct checks for composite telemetry-event & RefResolver revocations.
	if ok, _ := h.ws.ObjectAuthorizer.AuthorizeObjectRead(ctx, h.alice, "telemetry-event", "edr@ev-f02-1"); !ok {
		t.Fatal("expected edr@ev-f02-1 authorized before revoke")
	}
	h.ws.SourceAuthority.RevokeObject("tenant-a", "prod", "telemetry-source", "edr")
	if ok, _ := h.ws.ObjectAuthorizer.AuthorizeObjectRead(ctx, h.alice, "telemetry-event", "edr@ev-f02-1"); ok {
		t.Fatal("expected edr@ev-f02-1 denied after telemetry-source edr revocation")
	}
	h.ws.RefResolver.RevokeReference("tenant-a", "prod", hunt.ReferenceSearchJob, "job-rev-1")
	if ok, _ := h.ws.ObjectAuthorizer.AuthorizeObjectRead(ctx, h.alice, "search-job", "job-rev-1"); ok {
		t.Fatal("expected search-job job-rev-1 denied via RefResolver revocation")
	}
}

// TestF01_L2Round1_AssetIDvsQueryRef_PostRoutes_ObjectLinks_And_Limitations covers all L2 Round 1
// P1-2, P1-3, P1-4, P2-1, and P2-3 adversarial regressions end-to-end on real Investigate HTTP & wiring.
func TestF01_L2Round1_AssetIDvsQueryRef_PostRoutes_ObjectLinks_And_Limitations(t *testing.T) {
	ctx := context.Background()
	h := newF01F02TestHarness(t)

	// Helper to send authenticated requests as Bob (peer in tenant-a/prod).
	doBobJSON := func(method, path string, body any) *httptest.ResponseRecorder {
		var rdr io.Reader
		if body != nil {
			var buf bytes.Buffer
			_ = json.NewEncoder(&buf).Encode(body)
			rdr = &buf
		}
		req := httptest.NewRequest(method, "http://investigate.cmdr.local"+path, rdr)
		req.Header.Set("Authorization", "Bearer tok-bob")
		req.Header.Set("Accept", "application/json")
		if method == http.MethodPost {
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Origin", "http://investigate.cmdr.local")
		}
		rec := httptest.NewRecorder()
		h.handler.ServeHTTP(rec, req)
		return rec
	}

	// 1. P1-2: Saved Query AssetID vs QueryRef revocation + Private ACL isolation + SearchJob executions & Limitations!
	qAlice := savedquery.CallerContext{
		PrincipalID: "alice", ActiveTenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"},
		ActiveEnvironmentRef: "prod", AuthorizedEnvironments: []string{"prod"}, Permissions: h.alice.Permissions,
	}
	qPriv, code := h.ws.QueryAssets.CreateDraft(ctx, qAlice, savedquery.CreateAssetRequest{
		AssetID: "sq-l2-priv", TenantRef: "tenant-a", EnvironmentRef: "prod", AssetKind: savedquery.AssetSavedSearch,
		Name: "Alice Private Query", QueryText: `source.ip = "198.51.100.42"`, RequiredSourceIDs: []string{"edr"},
		SharingScope: savedquery.SharePersonal, CorrelationID: "corr-l2-priv",
	})
	if code != savedquery.ErrorNone {
		t.Fatalf("CreateDraft sq-l2-priv: %v", code)
	}
	qShared, code := h.ws.QueryAssets.Duplicate(ctx, qAlice, "tenant-a", qPriv.AssetID, "sq-l2-shared", "Shared From Private", "corr-l2-sh")
	if code != savedquery.ErrorNone {
		t.Fatalf("Duplicate sq-l2-shared: %v", code)
	}
	qShared, code = h.ws.QueryAssets.Share(ctx, qAlice, savedquery.ShareAssetRequest{
		TenantRef: "tenant-a", AssetID: qShared.AssetID, ExpectedRevision: qShared.Revision,
		SharingScope: savedquery.ShareTenant, CorrelationID: "corr-l2-share",
	})
	if code != savedquery.ErrorNone {
		t.Fatalf("Share sq-l2-shared: %v", code)
	}
	// Peer Bob can read qShared, but MUST NOT see Alice's private LineageRef sq-l2-priv!
	recBobSQ := doBobJSON(http.MethodGet, "/investigate/saved-queries/"+qShared.AssetID, nil)
	if recBobSQ.Code != http.StatusOK {
		t.Fatalf("Bob GET shared query status=%d body=%s", recBobSQ.Code, recBobSQ.Body.String())
	}
	if strings.Contains(recBobSQ.Body.String(), qPriv.AssetID) {
		t.Fatalf("P1-2 regression: private LineageRef %s leaked to peer Bob: %s", qPriv.AssetID, recBobSQ.Body.String())
	}

	// Execute qShared via Event Search so it records a real execution run, then revoke edr for Bob -> Bob MUST NOT see execution!
	qShared, _ = h.ws.QueryAssets.ValidateCompatibility(ctx, qAlice, "tenant-a", qShared.AssetID, "corr-l2-val")
	execRes, eCode := h.ws.QueryAssets.ExecuteViaEventSearch(ctx, qAlice, savedquery.ExecuteAssetRequest{
		TenantRef: "tenant-a", EnvironmentRef: "prod", AssetID: qShared.AssetID,
		TimeStart: h.now.Add(-time.Hour).Format(time.RFC3339), TimeEnd: h.now.Format(time.RFC3339),
		AuthorizedSources: []string{"edr"}, Rationale: "exec l2", CorrelationID: "corr-l2-exec",
	})
	if eCode != savedquery.ErrorNone {
		t.Fatalf("ExecuteViaEventSearch: %v", eCode)
	}
	h.opAuth.RevokeSource("bob", "tenant-a", "prod", "edr")
	recBobExec := doBobJSON(http.MethodGet, "/investigate/saved-queries/"+qShared.AssetID, nil)
	if recBobExec.Code != http.StatusOK {
		t.Fatalf("Bob GET shared query after source revoke status=%d", recBobExec.Code)
	}
	if strings.Contains(recBobExec.Body.String(), execRes.Job.ID) {
		t.Fatalf("P1-2 regression: execution run for unauthorized telemetry source leaked job %s to Bob: %s", execRes.Job.ID, recBobExec.Body.String())
	}

	// Revoke qShared by QueryRef -> GET /investigate/saved-queries/{AssetID} MUST return 404!
	h.ws.SourceAuthority.RevokeObject("tenant-a", "prod", "query", qShared.QueryRef)
	if recRevByQRef := h.doJSON(t, http.MethodGet, "/investigate/saved-queries/"+qShared.AssetID, nil); recRevByQRef.Code != http.StatusNotFound {
		t.Fatalf("P1-2 regression: revoking by QueryRef %s did not block GET by AssetID %s (status=%d)", qShared.QueryRef, qShared.AssetID, recRevByQRef.Code)
	}

	// Create qByAsset, link to Hunt by real QueryRef, revoke by AssetID -> WorkspaceReferenceResolver MUST deny!
	qByAsset, _ := h.ws.QueryAssets.CreateDraft(ctx, qAlice, savedquery.CreateAssetRequest{
		AssetID: "sq-l2-byasset", TenantRef: "tenant-a", EnvironmentRef: "prod", AssetKind: savedquery.AssetSavedSearch,
		Name: "Revoke By AssetID", QueryText: `source.ip = "198.51.100.42"`, RequiredSourceIDs: []string{"edr"},
		SharingScope: savedquery.SharePersonal, CorrelationID: "corr-l2-ba",
	})
	hCaller := hunt.CallerContext{
		PrincipalID: "alice", ActiveTenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"},
		ActiveEnvironmentRef: "prod", AuthorizedEnvironments: []string{"prod"}, Permissions: h.alice.Permissions,
	}
	hL2, hCode := h.ws.Hunts.CreateDraft(ctx, hCaller, hunt.CreateHuntRequest{
		HuntID: "hunt-l2-1", TenantRef: "tenant-a", EnvironmentRef: "prod",
		Question: "L2 Hunt", Scope: "prod", Objectives: []string{"o1"},
		TimeStart: h.now.Add(-time.Hour).Format(time.RFC3339), TimeEnd: h.now.Format(time.RFC3339),
		OwnerRef: "alice", CorrelationID: "corr-hl2",
	})
	if hCode != hunt.ErrorNone {
		t.Fatalf("CreateDraft hunt-l2-1: %v", hCode)
	}
	hL2, hCode = h.ws.Hunts.LinkReference(ctx, hCaller, "tenant-a", "prod", hL2.HuntID, hL2.Revision, hunt.Reference{
		Kind: hunt.ReferenceQuery, ID: qByAsset.QueryRef, Version: qByAsset.QueryVersion, ProvenanceRef: qByAsset.AssetID,
	}, "corr-hl2-link")
	if hCode != hunt.ErrorNone {
		t.Fatalf("LinkReference qByAsset: %v", hCode)
	}
	// Attach Limitations referencing revoked search-job execRes.Job.ID and revoke qByAsset by AssetID + execRes.Job.ID!
	stH, _ := h.ws.HuntStore.Get(ctx, "tenant-a", hL2.HuntID)
	stRev := stH.Revision
	stH.Limitations = append(stH.Limitations, "search-job:"+execRes.Job.ID+":partial")
	stH.Revision++
	if err := h.ws.HuntStore.CompareAndSwap(ctx, stRev, stH); err != nil {
		t.Fatalf("HuntStore CAS: %v", err)
	}
	h.ws.SourceAuthority.RevokeObject("tenant-a", "prod", "saved-query", qByAsset.AssetID)
	h.ws.SourceAuthority.RevokeObject("tenant-a", "prod", "search-job", execRes.Job.ID)

	// WorkspaceReferenceResolver MUST deny ReferenceQuery by QueryRef when revoked by AssetID!
	resQ, _ := h.ws.RefResolver.ResolveReference(ctx, hunt.ReferenceResolutionRequest{
		Kind: hunt.ReferenceQuery, ID: qByAsset.QueryRef, Version: qByAsset.QueryVersion,
		TenantRef: "tenant-a", EnvironmentRef: "prod", Caller: &hCaller,
	})
	if resQ.Allowed {
		t.Fatalf("P1-2 regression: WorkspaceReferenceResolver allowed QueryRef %s after AssetID %s revocation", qByAsset.QueryRef, qByAsset.AssetID)
	}
	// GET /investigate/hunts/{id} MUST scrub BOTH qByAsset (AssetID & QueryRef) AND Limitations search-job:<revoked>!
	recHL2 := h.doJSON(t, http.MethodGet, "/investigate/hunts/"+hL2.HuntID, nil)
	if recHL2.Code != http.StatusOK {
		t.Fatalf("GET hunt-l2-1 status=%d body=%s", recHL2.Code, recHL2.Body.String())
	}
	for _, forb := range []string{qByAsset.AssetID, qByAsset.QueryRef, execRes.Job.ID} {
		if strings.Contains(recHL2.Body.String(), forb) {
			t.Fatalf("P1-2 regression: Hunt GET leaked %q: %s", forb, recHL2.Body.String())
		}
	}

	// 2. P1-3: Revoked Hunt & Saved Query POST routes MUST return 404 fail-closed (no mutation/leak)!
	for _, tc := range []struct {
		path string
		body map[string]any
	}{
		{"/investigate/saved-queries/version", map[string]any{"asset_id": qByAsset.AssetID, "expected_rev": 1, "new_query_version": "v2", "query_text": `source.ip = "198.51.100.42"`, "required_source_ids": []string{"edr"}}},
		{"/investigate/saved-queries/validate", map[string]any{"asset_id": qByAsset.AssetID}},
		{"/investigate/saved-queries/share", map[string]any{"asset_id": qByAsset.AssetID, "expected_rev": 1, "sharing_scope": "tenant"}},
		{"/investigate/saved-queries/duplicate", map[string]any{"source_asset_id": qByAsset.AssetID, "new_name": "dup"}},
		{"/investigate/saved-queries/deprecate", map[string]any{"asset_id": qByAsset.AssetID, "expected_rev": 1, "reason": "old"}},
		{"/investigate/saved-queries/supersede", map[string]any{"older_id": qByAsset.AssetID, "newer_id": qPriv.AssetID, "reason": "sup"}},
		{"/investigate/saved-queries/archive", map[string]any{"asset_id": qByAsset.AssetID, "expected_rev": 1, "reason": "arch"}},
		{"/investigate/saved-queries/execute", map[string]any{"asset_id": qByAsset.AssetID, "time_start": h.now.Add(-time.Hour).Format(time.RFC3339), "time_end": h.now.Format(time.RFC3339)}},
	} {
		if rec := h.doJSON(t, http.MethodPost, tc.path, tc.body); rec.Code != http.StatusNotFound {
			t.Fatalf("P1-3 regression: POST %s on revoked Saved Query expected 404, got %d body=%s", tc.path, rec.Code, rec.Body.String())
		}
	}
	// Non-revoked Hunt POST contributors sanitizes revoked refs from returned hunt!
	recContrib := h.doJSON(t, http.MethodPost, "/investigate/hunts/contributors", map[string]any{
		"hunt_id": hL2.HuntID, "expected_rev": stH.Revision, "add": []string{"bob"},
	})
	if recContrib.Code != http.StatusOK {
		t.Fatalf("POST contributors status=%d body=%s", recContrib.Code, recContrib.Body.String())
	}
	for _, forb := range []string{qByAsset.AssetID, qByAsset.QueryRef, execRes.Job.ID} {
		if strings.Contains(recContrib.Body.String(), forb) {
			t.Fatalf("P1-3 regression: POST contributors leaked %q: %s", forb, recContrib.Body.String())
		}
	}
	// Revoke hL2 -> ALL 4 Hunt POST routes return 404!
	h.ws.SourceAuthority.RevokeObject("tenant-a", "prod", "hunt", hL2.HuntID)
	for _, tc := range []struct {
		path string
		body map[string]any
	}{
		{"/investigate/hunts/contributors", map[string]any{"hunt_id": hL2.HuntID, "expected_rev": 1, "add": []string{"carol"}}},
		{"/investigate/hunts/link-reference", map[string]any{"hunt_id": hL2.HuntID, "expected_rev": 1, "reference": map[string]any{"kind": "case", "id": "c1"}}},
		{"/investigate/hunts/launch-search", map[string]any{"hunt_id": hL2.HuntID, "expected_rev": 1, "query_text": `source.ip = "198.51.100.42"`, "sources": []string{"edr"}}},
		{"/investigate/hunts/promote-case", map[string]any{"hunt_id": hL2.HuntID, "summary": "promote"}},
	} {
		if rec := h.doJSON(t, http.MethodPost, tc.path, tc.body); rec.Code != http.StatusNotFound {
			t.Fatalf("P1-3 regression: POST %s on revoked Hunt expected 404, got %d body=%s", tc.path, rec.Code, rec.Body.String())
		}
	}

	// 3. P1-4 & P2-1 & P2-3: Transitive ObjectLinks, resolver-denied non-artifact Evidence across Case GET,
	// StoreSourceAuthority artifact-source & FreshnessUnauthorized, and routeEntityFlagConflict sanitization!
	cL2, err := h.ws.Cases.CreateCase(ctx, h.alice, casequeue.CreateCaseRequest{
		HumanID: "CASE-L2-P14", Title: "L2 P1-4 Case", Objective: "Verify transitive links", Scope: "prod", OwnerRef: "alice",
	})
	if err != nil {
		t.Fatalf("CreateCase cL2: %v", err)
	}
	artRoot, _ := h.ws.Artifacts.RegisterArtifact(ctx, h.alice, casequeue.RegisterArtifactRequest{
		CaseID: cL2.CaseID, ArtifactType: "log", Origin: "host-l2", AcquisitionMethod: "manual",
		SourceRef: "art-src-l2", DigestRef: "sha256:6666666666666666666666666666666666666666666666666666666666666666",
	})
	artDer, _ := h.ws.Artifacts.CreateDerivative(ctx, h.alice, artRoot.ArtifactID, "parsed", "host-l2-der", "sha256:7777777777777777777777777777777777777777777777777777777777777777", "parse")
	evDer, _ := h.ws.Evidence.CreateEvidence(ctx, h.alice, casequeue.CreateEvidenceRequest{
		CaseID: cL2.CaseID, SourceKind: "artifact", SourceID: artDer.ArtifactID,
		Origin: "artifact:" + artDer.ArtifactID, AcquisitionMethod: "manual", QualificationNote: "der ev",
	})
	// Link real telemetry event edr@ev-f02-1 via Search handoff -> create telemetry-event Evidence ->
	// then mark edr FreshnessUnauthorized (WITHOUT SourceAuthority revocation!) to prove P2-1
	// resolver-denied non-artifact Evidence is scrubbed from Hypotheses, Findings, ObjectLinks, Evidence & Timeline!
	linkPol := search.NewCanonicalTelemetryReadPolicy()
	linkPol.GrantScope("alice", "tenant-a", "prod", true, true, false, true, true)
	linkPol.GrantSource("alice", "tenant-a", "prod", "edr")
	linkDraft, lErr := search.PrepareCaseResultLink(ctx, h.ws.JobStore, h.ws.Policy, search.CaseResultLinkRequest{
		Policy: linkPol, ExecutionStore: h.ws.ExecutionStore,
		TenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"}, EnvironmentRef: "prod", AuthorizedEnvironments: []string{"prod"},
		AuthorizedSources: []string{"edr"}, Permissions: h.alice.Permissions,
		ActorRef: "alice", JobID: execRes.Job.ID, CaseRef: cL2.CaseID,
		SelectedEventRefs: []string{"ev-f02-1"}, Rationale: "link edr event for l2 p2-1", CorrelationID: "corr-l2-link",
		HandoffStore: h.ws.SearchHandoffStore,
	})
	if lErr != nil {
		t.Fatalf("PrepareCaseResultLink: %v", lErr)
	}
	if _, aErr := h.ws.Cases.AcceptEventSearchLink(ctx, h.alice, cL2.Revision, &linkDraft); aErr != nil {
		t.Fatalf("AcceptEventSearchLink: %v", aErr)
	}
	evTelL2, err := h.ws.Evidence.CreateEvidence(ctx, h.alice, casequeue.CreateEvidenceRequest{
		CaseID: cL2.CaseID, SourceKind: "telemetry-event", SourceID: "ev-f02-1",
		Origin: "event:edr@ev-f02-1", AcquisitionMethod: "api", QualificationNote: "tel ev",
	})
	if err != nil {
		t.Fatalf("CreateEvidence evTelL2: %v", err)
	}
	hypL2, _ := h.ws.Hypotheses.ProposeHypothesis(ctx, h.alice, casequeue.ProposeHypothesisRequest{
		CaseID: cL2.CaseID, Statement: "L2 Hyp", ConfirmationCriteria: "c", RefutationCriteria: "r",
	})
	_, _ = h.ws.Hypotheses.LinkEvidence(ctx, h.alice, hypL2.HypothesisID, evTelL2.EvidenceID, "support", "tel support")
	entL2, _ := h.ws.ObjectLinks.RegisterEntity(ctx, h.alice, cL2.CaseID, "ip", "198.51.100.99", casequeue.EntityResolved)
	_, _ = h.ws.ObjectLinks.LinkObjects(ctx, h.alice, casequeue.LinkObjectsRequest{
		CaseID: cL2.CaseID, FromKind: "entity", FromID: entL2.EntityID, ToKind: "evidence", ToID: evDer.EvidenceID,
		RelationType: "evidenced-by", SourceRef: "analyst-triage", ObservedAt: h.now,
	})
	_, _ = h.ws.ObjectLinks.LinkObjects(ctx, h.alice, casequeue.LinkObjectsRequest{
		CaseID: cL2.CaseID, FromKind: "entity", FromID: entL2.EntityID, ToKind: "artifact", ToID: artDer.ArtifactID,
		RelationType: "backed-by", SourceRef: "analyst-triage", ObservedAt: h.now,
	})
	// Revoke ONLY artifact-source art-src-l2 AND mark edr FreshnessUnauthorized (no explicit SourceAuthority revocation on evTelL2)!
	h.ws.SourceAuthority.RevokeObject("tenant-a", "prod", "artifact-source", "art-src-l2")
	if fErr := h.ws.TelemetryStore.SetSourceFreshness(ctx, search.SourceFreshness{
		TenantRef: "tenant-a", EnvironmentRef: "prod", Source: "edr",
		Available: false, Status: search.FreshnessUnauthorized, FailureCode: "source-unauthorized", CheckedAt: h.now, ExpiresAt: h.now.Add(time.Hour),
	}); fErr != nil {
		t.Fatalf("SetSourceFreshness unauthorized: %v", fErr)
	}
	recCaseL2 := h.doJSON(t, http.MethodGet, "/investigate/cases/"+cL2.CaseID, nil)
	if recCaseL2.Code != http.StatusOK {
		t.Fatalf("GET case cL2 status=%d body=%s", recCaseL2.Code, recCaseL2.Body.String())
	}
	for _, forb := range []string{artRoot.ArtifactID, artDer.ArtifactID, evDer.EvidenceID, evTelL2.EvidenceID} {
		if strings.Contains(recCaseL2.Body.String(), forb) {
			t.Fatalf("P1-4/P2-1 regression: GET case leaked transitively revoked/denied %q: %s", forb, recCaseL2.Body.String())
		}
	}
	// P2-1: StoreSourceAuthority denies artDer on artifact-source revocation AND denies evTelL2 on FreshnessUnauthorized!
	tlPrin := timeline.PrincipalIdentity{ActorRef: "alice", TenantRef: "tenant-a", EnvironmentRef: "prod", Permissions: h.alice.Permissions}
	if ident, iErr := h.ws.SourceAuthority.ResolveSourceIdentity(ctx, "tenant-a", "prod", cL2.CaseID, "artifact:"+artDer.ArtifactID); iErr == nil {
		if dec, _ := h.ws.SourceAuthority.AuthorizeSourceRead(ctx, tlPrin, ident, casequeue.PermArtifactRead); dec != "deny" {
			t.Fatalf("P2-1 regression: expected StoreSourceAuthority deny on revoked artifact-source, got %q", dec)
		}
	}
	if ident, iErr := h.ws.SourceAuthority.ResolveSourceIdentity(ctx, "tenant-a", "prod", cL2.CaseID, "evidence:"+evTelL2.EvidenceID); iErr == nil {
		if dec, _ := h.ws.SourceAuthority.AuthorizeSourceRead(ctx, tlPrin, ident, casequeue.PermEvidenceRead); dec != "deny" {
			t.Fatalf("P2-1 regression: expected StoreSourceAuthority deny on FreshnessUnauthorized telemetry evidence, got %q", dec)
		}
	}
	// P2-3: POST /investigate/cases/entities/flag-conflict succeeds cleanly with sanitized entity!
	recFC := h.doJSON(t, http.MethodPost, "/investigate/cases/entities/flag-conflict", map[string]any{
		"entity_id": entL2.EntityID, "note": "ambiguous nat ip",
	})
	if recFC.Code != http.StatusOK {
		t.Fatalf("POST flag-conflict status=%d body=%s", recFC.Code, recFC.Body.String())
	}

	// 4. R2-P2-1 & R2-P3-1: Authorized POST /investigate/hunts/launch-search (Saved Query + ad-hoc) and GET /investigate/hunts/{id}
	// MUST retain legitimate ReferenceQuery entries (despite correlation-ID ProvenanceRef) and non-empty AuditTrail,
	// while revoking the Saved Query or ad-hoc SearchJob still scrubs them and CasePromotion excludes revoked-job Limitations!
	_ = h.ws.TelemetryStore.SetSourceFreshness(ctx, search.SourceFreshness{
		TenantRef: "tenant-a", EnvironmentRef: "prod", Source: "edr",
		Available: true, Status: search.FreshnessFresh, CheckedAt: h.now, ExpiresAt: h.now.Add(time.Hour),
	})
	qLaunch, qLCode := h.ws.QueryAssets.CreateDraft(ctx, qAlice, savedquery.CreateAssetRequest{
		AssetID: "sq-r2-launch", TenantRef: "tenant-a", EnvironmentRef: "prod", AssetKind: savedquery.AssetSavedSearch,
		Name: "R2 Launch Query", QueryText: `source.ip = "198.51.100.42"`, RequiredSourceIDs: []string{"edr"},
		SharingScope: savedquery.SharePersonal, CorrelationID: "corr-r2-sq",
	})
	if qLCode != savedquery.ErrorNone {
		t.Fatalf("CreateDraft sq-r2-launch: %v", qLCode)
	}
	qLaunch, _ = h.ws.QueryAssets.ValidateCompatibility(ctx, qAlice, "tenant-a", qLaunch.AssetID, "corr-r2-val")
	hR2, hR2Code := h.ws.Hunts.CreateDraft(ctx, hCaller, hunt.CreateHuntRequest{
		HuntID: "hunt-r2-launch", TenantRef: "tenant-a", EnvironmentRef: "prod",
		Question: "R2 Launch Retention", Scope: "prod", Objectives: []string{"o1"},
		TimeStart: h.now.Add(-time.Hour).Format(time.RFC3339), TimeEnd: h.now.Format(time.RFC3339),
		OwnerRef: "alice", CorrelationID: "corr-hr2",
	})
	if hR2Code != hunt.ErrorNone {
		t.Fatalf("CreateDraft hunt-r2-launch: %v", hR2Code)
	}
	hR2, _ = h.ws.Hunts.TransitionState(ctx, hCaller, hunt.TransitionHuntRequest{
		TenantRef: "tenant-a", EnvironmentRef: "prod", HuntID: hR2.HuntID, ExpectedRevision: hR2.Revision,
		TargetState: hunt.HuntStateActive, Reason: "activate", CorrelationID: "corr-hr2-act",
	})
	// Launch Saved Query search via HTTP POST!
	recLaunchSQ := h.doJSON(t, http.MethodPost, "/investigate/hunts/launch-search", map[string]any{
		"hunt_id": hR2.HuntID, "expected_rev": hR2.Revision, "saved_asset_id": qLaunch.AssetID,
		"sources": []string{"edr"}, "rationale": "run saved query",
	})
	if recLaunchSQ.Code != http.StatusCreated {
		t.Fatalf("POST launch-search (saved query) status=%d body=%s", recLaunchSQ.Code, recLaunchSQ.Body.String())
	}
	var launchSQResp struct {
		Hunt hunt.HuntRecord `json:"hunt"`
	}
	if err := json.Unmarshal(recLaunchSQ.Body.Bytes(), &launchSQResp); err != nil {
		t.Fatalf("decode launchSQResp: %v", err)
	}
	hasQRef := false
	for _, ref := range launchSQResp.Hunt.References {
		if ref.Kind == hunt.ReferenceQuery && ref.ID == qLaunch.QueryRef {
			hasQRef = true
		}
	}
	if !hasQRef || len(launchSQResp.Hunt.AuditTrail) == 0 {
		t.Fatalf("R2-P2-1 regression: authorized Saved Query LaunchSearch lost ReferenceQuery (%v) or wiped AuditTrail (%d): %s",
			hasQRef, len(launchSQResp.Hunt.AuditTrail), recLaunchSQ.Body.String())
	}
	// Launch ad-hoc search via HTTP POST!
	recLaunchAdHoc := h.doJSON(t, http.MethodPost, "/investigate/hunts/launch-search", map[string]any{
		"hunt_id": hR2.HuntID, "expected_rev": launchSQResp.Hunt.Revision, "query_ref": "qry-adhoc-r2", "query_version": "v1",
		"query_text": `source.ip = "198.51.100.42"`, "sources": []string{"edr"}, "rationale": "run ad-hoc query",
	})
	if recLaunchAdHoc.Code != http.StatusCreated {
		t.Fatalf("POST launch-search (ad-hoc) status=%d body=%s", recLaunchAdHoc.Code, recLaunchAdHoc.Body.String())
	}
	// Subsequent GET /investigate/hunts/{id} MUST retain BOTH authorized ReferenceQuery entries and non-empty AuditTrail!
	recGetR2 := h.doJSON(t, http.MethodGet, "/investigate/hunts/"+hR2.HuntID, nil)
	if recGetR2.Code != http.StatusOK {
		t.Fatalf("GET hunt-r2-launch status=%d body=%s", recGetR2.Code, recGetR2.Body.String())
	}
	var getR2Resp struct {
		Hunt hunt.HuntRecord `json:"hunt"`
	}
	if err := json.Unmarshal(recGetR2.Body.Bytes(), &getR2Resp); err != nil {
		t.Fatalf("decode getR2Resp: %v", err)
	}
	foundSQ, foundAdHoc := false, false
	for _, ref := range getR2Resp.Hunt.References {
		if ref.Kind == hunt.ReferenceQuery && ref.ID == qLaunch.QueryRef {
			foundSQ = true
		}
		if ref.Kind == hunt.ReferenceQuery && ref.ID == "qry-adhoc-r2" {
			foundAdHoc = true
		}
	}
	if !foundSQ || !foundAdHoc || len(getR2Resp.Hunt.AuditTrail) == 0 {
		t.Fatalf("R2-P2-1 regression: GET hunt lost authorized refs (sq=%v adhoc=%v) or wiped AuditTrail (%d)",
			foundSQ, foundAdHoc, len(getR2Resp.Hunt.AuditTrail))
	}
	// R2-P3-1: Attach revoked-job Limitation -> PrepareCasePromotion MUST NOT leak revoked job ID in pkg.Limitations!
	stHR2, _ := h.ws.HuntStore.Get(ctx, "tenant-a", hR2.HuntID)
	expR2 := stHR2.Revision
	stHR2.Limitations = append(stHR2.Limitations, "search-job:"+execRes.Job.ID+":partial", "normal-limitation")
	stHR2.Revision++
	if err := h.ws.HuntStore.CompareAndSwap(ctx, expR2, stHR2); err != nil {
		t.Fatalf("HuntStore CAS stHR2: %v", err)
	}
	recPromo := h.doJSON(t, http.MethodPost, "/investigate/hunts/promote-case", map[string]any{
		"hunt_id": hR2.HuntID, "selected_ref_ids": []string{qLaunch.QueryRef}, "summary": "r2 promo",
	})
	if recPromo.Code != http.StatusCreated {
		t.Fatalf("POST promote-case status=%d body=%s", recPromo.Code, recPromo.Body.String())
	}
	if strings.Contains(recPromo.Body.String(), execRes.Job.ID) {
		t.Fatalf("R2-P3-1 regression: CasePromotionPackage leaked revoked search-job Limitation %s: %s", execRes.Job.ID, recPromo.Body.String())
	}
	// Revoking qLaunch by AssetID still scrubs it from GET hunt!
	h.ws.SourceAuthority.RevokeObject("tenant-a", "prod", "saved-query", qLaunch.AssetID)
	recGetAfterRev := h.doJSON(t, http.MethodGet, "/investigate/hunts/"+hR2.HuntID, nil)
	if strings.Contains(recGetAfterRev.Body.String(), qLaunch.QueryRef) {
		t.Fatalf("R2-P2-1 regression: revoked Saved Query %s leaked after AssetID revocation: %s", qLaunch.QueryRef, recGetAfterRev.Body.String())
	}
}
