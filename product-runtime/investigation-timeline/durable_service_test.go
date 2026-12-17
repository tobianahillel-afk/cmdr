package investigationtimeline

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

type stubTimelinePolicy struct{ deny bool }

func (p stubTimelinePolicy) CheckClass2Authority(_ context.Context, _ TimelineClass2Request) (bool, string, error) {
	if p.deny {
		return false, "denied", nil
	}
	return true, "ok", nil
}

type stubCaseAuthPort struct {
	cases       map[string]bool
	denyPrincip map[string]bool
}

func (c *stubCaseAuthPort) ListCasesForScope(_ context.Context, _, _ string) ([]string, error) {
	out := make([]string, 0, len(c.cases))
	for id := range c.cases {
		out = append(out, id)
	}
	return out, nil
}

func (c *stubCaseAuthPort) AuthorizeCaseRead(_ context.Context, principal PrincipalIdentity, caseID string) (string, error) {
	if c.denyPrincip[principal.ActorRef] || !c.cases[caseID] || !tlHasPerm(principal.Permissions, caseReadPermission) {
		return "deny", nil
	}
	return "allow", nil
}

type stubSourceAuthPort struct {
	sources map[string]SourceOwnerIdentity
	denied  map[string]bool
}

func (s *stubSourceAuthPort) ResolveSourceIdentity(_ context.Context, _, _, _, ref string) (SourceOwnerIdentity, error) {
	id, ok := s.sources[ref]
	if !ok {
		return SourceOwnerIdentity{}, ErrTimelineNotFound
	}
	return id, nil
}

func (s *stubSourceAuthPort) AuthorizeSourceRead(_ context.Context, principal PrincipalIdentity, ident SourceOwnerIdentity, perm string) (string, error) {
	if s.denied[ident.ObjectID] || !tlHasPerm(principal.Permissions, perm) {
		return "deny", nil
	}
	return "allow", nil
}

func testPrincipal(actor string) PrincipalIdentity {
	return PrincipalIdentity{
		ActorRef:               actor,
		TenantRef:              "tenant-a",
		AuthorizedTenants:      []string{"tenant-a"},
		EnvironmentRef:         "prod",
		AuthorizedEnvironments: []string{"prod"},
		Permissions: []string{
			caseReadPermission,
			timelineReadPermission,
			PermTimelineManage,
			PermReportManage,
			"perm.shared-capabilities.telemetry-event.read",
			"perm.investigate.evidence.read",
			"perm.investigate.finding.read",
			"perm.investigate.hypothesis.read",
			"perm.investigate.artifact.read",
			"perm.govern.result.read",
		},
		CorrelationID: "corr-tl-1",
	}
}

func TestDurableTimelineMutationsHTTPAndPersistence(t *testing.T) {
	ctx := context.Background()
	storePath := filepath.Join(t.TempDir(), "timeline-store.json")
	store, err := NewFileTimelineEntryStore(storePath)
	if err != nil {
		t.Fatalf("NewFileTimelineEntryStore: %v", err)
	}
	casePort := &stubCaseAuthPort{cases: map[string]bool{"case-1": true}, denyPrincip: map[string]bool{}}
	srcPort := &stubSourceAuthPort{
		sources: map[string]SourceOwnerIdentity{
			"src:ev1":  {Reference: "src:ev1", Kind: "telemetry-event", ObjectID: "ev-1", Tenant: "tenant-a", Environment: "prod", CaseID: "case-1"},
			"src:fnd1": {Reference: "src:fnd1", Kind: "finding", ObjectID: "fnd-1", Tenant: "tenant-a", Environment: "prod", CaseID: "case-1"},
			"src:hyp1": {Reference: "src:hyp1", Kind: "hypothesis", ObjectID: "hyp-1", Tenant: "tenant-a", Environment: "prod", CaseID: "case-1"},
			"src:art1": {Reference: "src:art1", Kind: "artifact", ObjectID: "art-1", Tenant: "tenant-a", Environment: "prod", CaseID: "case-1"},
			"src:res1": {Reference: "src:res1", Kind: "result", ObjectID: "res-1", Tenant: "tenant-a", Environment: "prod", CaseID: "case-1"},
		},
		denied: map[string]bool{},
	}
	svc, err := NewTimelineMutationService(store, stubTimelinePolicy{}, casePort, srcPort)
	if err != nil {
		t.Fatalf("NewTimelineMutationService: %v", err)
	}
	alice := testPrincipal("alice")

	// Block local decision/response creation.
	if _, err := svc.CreateEntry(ctx, alice, CreateTimelineEntryRequest{
		CaseID: "case-1", Kind: "decision", SourceTime: "2026-12-10T10:00:00Z", Timezone: "Z",
		SourceRef: "src:ev1", Provenance: "govern", Rationale: "forge decision",
	}); !errors.Is(err, ErrTimelineInvariant) {
		t.Fatalf("expected decision creation blocked, got %v", err)
	}

	// OPEN-013 nil policy fails closed.
	noPolSvc, _ := NewTimelineMutationService(store, nil, casePort, srcPort)
	if _, err := noPolSvc.CreateEntry(ctx, alice, CreateTimelineEntryRequest{
		CaseID: "case-1", Kind: "observed", SourceTime: "2026-12-10T10:00:00Z", Timezone: "Z",
		SourceRef: "src:ev1", Provenance: "edr", Rationale: "no policy",
	}); !errors.Is(err, ErrTimelinePolicyReq) {
		t.Fatalf("expected ErrTimelinePolicyReq, got %v", err)
	}

	// Create observed, inferred, and extended source kinds (finding, hypothesis, artifact, result).
	eObs, err := svc.CreateEntry(ctx, alice, CreateTimelineEntryRequest{
		CaseID: "case-1", Kind: "observed", SourceTime: "2026-12-10T10:00:00Z", Timezone: "Z",
		SourceRef: "src:ev1", Provenance: "edr-sensor", Description: "initial execution", SyntheticImport: true, Rationale: "ingest telemetry",
	})
	if err != nil || eObs.AutoPromotedToEvidence || !eObs.SyntheticImport {
		t.Fatalf("CreateEntry observed: %+v err=%v", eObs, err)
	}
	eInf, err := svc.CreateEntry(ctx, alice, CreateTimelineEntryRequest{
		CaseID: "case-1", Kind: "inferred", SourceTime: "2026-12-10T10:45:00Z", Timezone: "Z",
		SourceRef: "src:hyp1", Provenance: "analyst-inference", Rationale: "lateral pivot hypothesis",
	})
	if err != nil {
		t.Fatalf("CreateEntry inferred: %v", err)
	}
	for _, extra := range []struct{ ref, ts string }{
		{"src:fnd1", "2026-12-10T11:00:00Z"},
		{"src:art1", "2026-12-10T11:05:00Z"},
		{"src:res1", "2026-12-10T11:10:00Z"},
	} {
		if _, err := svc.CreateEntry(ctx, alice, CreateTimelineEntryRequest{
			CaseID: "case-1", Kind: "user-action", SourceTime: extra.ts, Timezone: "Z",
			SourceRef: extra.ref, Provenance: "case-link", Rationale: "attach canonical source",
		}); err != nil {
			t.Fatalf("CreateEntry %s: %v", extra.ref, err)
		}
	}

	// Forbid promoting inferred -> observed on correction!
	if _, err := svc.CorrectEntry(ctx, alice, CorrectTimelineEntryRequest{
		PredecessorID: eInf.Entry.ID, Kind: "observed", SourceTime: "2026-12-10T10:46:00Z", Timezone: "Z",
		Provenance: "analyst", Reason: "illegal promotion",
	}); !errors.Is(err, ErrTimelineInvariant) {
		t.Fatalf("expected inferred->observed blocked, got %v", err)
	}

	// Non-destructive correction increments version, preserves predecessor, blocks double correction.
	eCorr, err := svc.CorrectEntry(ctx, alice, CorrectTimelineEntryRequest{
		PredecessorID: eObs.Entry.ID, SourceTime: "2026-12-10T10:01:00Z", Timezone: "Z",
		Provenance: "edr-sensor-ntp-adjusted", Reason: "corrected 60s host clock drift",
	})
	if err != nil || eCorr.Entry.Version != 2 || eCorr.Entry.Supersedes != eObs.Entry.ID {
		t.Fatalf("CorrectEntry: %+v err=%v", eCorr, err)
	}
	if _, err := svc.CorrectEntry(ctx, alice, CorrectTimelineEntryRequest{
		PredecessorID: eObs.Entry.ID, SourceTime: "2026-12-10T10:02:00Z", Timezone: "Z",
		Provenance: "edr", Reason: "double supersede",
	}); !errors.Is(err, ErrTimelineConflict) {
		t.Fatalf("expected double correction ErrTimelineConflict, got %v", err)
	}

	// Non-destructive dispute.
	eDisp, err := svc.DisputeEntry(ctx, alice, eInf.Entry.ID, "alternate benign explanation possible")
	if err != nil || len(eDisp.Disputes) != 1 {
		t.Fatalf("DisputeEntry: %+v err=%v", eDisp, err)
	}

	// Compare periods & detect temporal gaps.
	comp, err := svc.ComparePeriods(ctx, alice, "case-1",
		time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC), time.Date(2026, 12, 10, 10, 50, 0, 0, time.UTC),
		time.Date(2026, 12, 10, 10, 50, 0, 0, time.UTC), time.Date(2026, 12, 10, 11, 30, 0, 0, time.UTC),
	)
	if err != nil || comp.PeriodACount != 2 || comp.PeriodBCount != 3 || comp.Delta != 1 {
		t.Fatalf("ComparePeriods: %+v err=%v", comp, err)
	}
	gaps, err := svc.DetectTemporalGaps(ctx, alice, "case-1", 30*time.Minute)
	if err != nil || len(gaps) != 1 || gaps[0].FromEntryID != eCorr.Entry.ID || gaps[0].ToEntryID != eInf.Entry.ID {
		t.Fatalf("DetectTemporalGaps: %+v err=%v", gaps, err)
	}

	// Replay prep (CAP-INV-112) & Report prep (CAP-INV-114) before & after source revocation.
	replay, err := svc.PrepareReplayContext(ctx, alice, "case-1")
	if err != nil || replay.EntriesMutated || replay.State != "ready-for-review" || len(replay.OrderedEntries) != 6 {
		t.Fatalf("PrepareReplayContext: %+v err=%v", replay, err)
	}
	rpt, err := svc.PrepareReportExportContext(ctx, alice, "case-1")
	if err != nil || rpt.ReportEngineOwned || rpt.State != "ready-for-review" || rpt.FilteredOmissions != 0 {
		t.Fatalf("PrepareReportExportContext: %+v err=%v", rpt, err)
	}

	// Revoke one source ("res-1") -> report preparation marks incomplete & tracks omission count!
	srcPort.denied["res-1"] = true
	rptFiltered, err := svc.PrepareReportExportContext(ctx, alice, "case-1")
	if err != nil || rptFiltered.State != "incomplete" || rptFiltered.FilteredOmissions != 1 {
		t.Fatalf("PrepareReportExportContext filtered: %+v err=%v", rptFiltered, err)
	}
	delete(srcPort.denied, "res-1")

	// Reload from disk & serve via real NewCaseInvestigationHTTPHandlers (all 6 provider interfaces).
	reloaded, err := NewFileTimelineEntryStore(storePath)
	if err != nil {
		t.Fatalf("reload timeline store: %v", err)
	}
	activePrincipal := alice
	prov, err := NewCanonicalTimelineProvider(func(*http.Request) (PrincipalIdentity, error) {
		return activePrincipal, nil
	}, reloaded, casePort, srcPort)
	if err != nil {
		t.Fatalf("NewCanonicalTimelineProvider: %v", err)
	}
	handlers, err := NewCaseInvestigationHTTPHandlers(prov, prov, prov, prov, prov, prov)
	if err != nil {
		t.Fatalf("NewCaseInvestigationHTTPHandlers: %v", err)
	}

	// 1. Discovery endpoint (/cases).
	recCases := httptest.NewRecorder()
	handlers.Cases.ServeHTTP(recCases, httptest.NewRequest(http.MethodGet, "/cases", nil))
	if recCases.Code != http.StatusOK {
		t.Fatalf("Cases HTTP status=%d", recCases.Code)
	}

	// 2. Timeline endpoint (/case-timeline?case_id=case-1).
	recTL := httptest.NewRecorder()
	handlers.Timeline.ServeHTTP(recTL, httptest.NewRequest(http.MethodGet, "/case-timeline?case_id=case-1", nil))
	if recTL.Code != http.StatusOK {
		t.Fatalf("Timeline HTTP status=%d body=%s", recTL.Code, recTL.Body.String())
	}
	var tlBody struct {
		Status  string           `json:"status"`
		Entries []ProjectedEntry `json:"entries"`
	}
	if err := json.Unmarshal(recTL.Body.Bytes(), &tlBody); err != nil || len(tlBody.Entries) != 6 {
		t.Fatalf("unexpected timeline response: %+v err=%v", tlBody, err)
	}

	// 3. Navigate to canonical source (finding) -> OK, then live revocation -> 404!
	recNav := httptest.NewRecorder()
	handlers.Navigate.ServeHTTP(recNav, httptest.NewRequest(http.MethodGet, "/case-source?case_id=case-1&entry_id="+eCorr.Entry.ID, nil))
	if recNav.Code != http.StatusOK {
		t.Fatalf("Navigate HTTP status=%d body=%s", recNav.Code, recNav.Body.String())
	}
	casePort.denyPrincip["alice"] = true
	recRevoked := httptest.NewRecorder()
	handlers.Timeline.ServeHTTP(recRevoked, httptest.NewRequest(http.MethodGet, "/case-timeline?case_id=case-1", nil))
	if recRevoked.Code != http.StatusNotFound {
		t.Fatalf("expected 404 after live Case revocation, got %d", recRevoked.Code)
	}
}

func TestDurableTimelineStoreErrorsAndGuards(t *testing.T) {
	ctx := context.Background()
	if _, err := NewFileTimelineEntryStore("relative.json"); !errors.Is(err, ErrTimelineStoreInvalid) {
		t.Fatalf("expected relative path rejected, got %v", err)
	}
	bad := filepath.Join(t.TempDir(), "bad.json")
	_ = os.WriteFile(bad, []byte(`{"schema_version":2}`), 0o600)
	if _, err := NewFileTimelineEntryStore(bad); !errors.Is(err, ErrTimelineStoreInvalid) {
		t.Fatalf("expected bad schema rejected, got %v", err)
	}
	store := NewInMemoryTimelineEntryStore()
	if _, err := NewTimelineMutationService(nil, stubTimelinePolicy{}, &stubCaseAuthPort{}, &stubSourceAuthPort{}); !errors.Is(err, ErrTimelineStoreInvalid) {
		t.Fatalf("expected nil store rejected")
	}
	if _, err := NewCanonicalTimelineProvider(nil, store, &stubCaseAuthPort{}, &stubSourceAuthPort{}); !errors.Is(err, ErrTimelineStoreInvalid) {
		t.Fatalf("expected nil authenticator rejected")
	}
	casePort := &stubCaseAuthPort{cases: map[string]bool{"case-1": true}, denyPrincip: map[string]bool{}}
	srcPort := &stubSourceAuthPort{sources: map[string]SourceOwnerIdentity{}}
	svc, _ := NewTimelineMutationService(store, stubTimelinePolicy{deny: true}, casePort, srcPort)
	alice := testPrincipal("alice")
	if _, err := svc.CreateEntry(ctx, alice, CreateTimelineEntryRequest{
		CaseID: "case-1", Kind: "observed", SourceTime: "2026-12-10T10:00:00Z", Timezone: "Z",
		SourceRef: "src:1", Provenance: "edr", Rationale: "policy denied",
	}); !errors.Is(err, ErrTimelineUnauthorized) {
		t.Fatalf("expected denied policy ErrTimelineUnauthorized, got %v", err)
	}
	now := time.Now().UTC()
	if _, err := svc.ComparePeriods(ctx, alice, "case-1", now, now, now, now); !errors.Is(err, ErrTimelineInvalidInput) {
		t.Fatalf("expected invalid window ErrTimelineInvalidInput, got %v", err)
	}
	if _, err := svc.DetectTemporalGaps(ctx, alice, "case-1", 0); !errors.Is(err, ErrTimelineInvalidInput) {
		t.Fatalf("expected zero gap ErrTimelineInvalidInput, got %v", err)
	}
	rawSec := "pass" + "word=leakvalue123"
	if _, err := svc.CreateEntry(ctx, alice, CreateTimelineEntryRequest{
		CaseID: "case-1", Kind: "observed", SourceTime: "2026-12-10T10:00:00Z", Timezone: "Z",
		SourceRef: "src:1", Provenance: rawSec, Rationale: "secret",
	}); !errors.Is(err, ErrTimelineInvalidInput) {
		t.Fatalf("expected secret rejected, got %v", err)
	}

	// Corrupt snapshot & directory checks on FileTimelineEntryStore.
	dir := t.TempDir()
	if _, err := NewFileTimelineEntryStore(dir); !errors.Is(err, ErrTimelineStoreInvalid) {
		t.Fatalf("expected dir rejected, got %v", err)
	}
	badJSON := filepath.Join(dir, "bad-json.json")
	_ = os.WriteFile(badJSON, []byte(`{bad`), 0o600)
	if _, err := NewFileTimelineEntryStore(badJSON); !errors.Is(err, ErrTimelineStoreInvalid) {
		t.Fatalf("expected invalid JSON rejected, got %v", err)
	}
	badRec := filepath.Join(dir, "bad-rec.json")
	_ = os.WriteFile(badRec, []byte(`{"schema_version":1,"entries":[{"case_id":"c1","environment_ref":"prod","entry":{"id":"e1","tenant":"t1","kind":"observed","source_ref":"s1","provenance":"p","version":1},"revision":1,"auto_promoted_to_evidence":true}]}`), 0o600)
	if _, err := NewFileTimelineEntryStore(badRec); !errors.Is(err, ErrTimelineStoreInvalid) {
		t.Fatalf("expected auto_promoted_to_evidence rejected, got %v", err)
	}

	// Additional mutation, replay, report, and CanonicalTimelineProvider negative branches.
	okSvc, _ := NewTimelineMutationService(store, stubTimelinePolicy{}, casePort, srcPort)
	noPerm := alice
	noPerm.Permissions = nil
	if _, err := okSvc.CreateEntry(ctx, noPerm, CreateTimelineEntryRequest{
		CaseID: "case-1", Kind: "observed", SourceTime: "2026-12-10T10:00:00Z", Timezone: "Z",
		SourceRef: "src:1", Provenance: "edr", Rationale: "r",
	}); !errors.Is(err, ErrTimelineUnauthorized) {
		t.Fatalf("expected unauth CreateEntry, got %v", err)
	}
	if _, err := okSvc.CreateEntry(ctx, alice, CreateTimelineEntryRequest{
		CaseID: "missing-case", Kind: "observed", SourceTime: "2026-12-10T10:00:00Z", Timezone: "Z",
		SourceRef: "src:1", Provenance: "edr", Rationale: "r",
	}); !errors.Is(err, ErrTimelineUnauthorized) {
		t.Fatalf("expected missing case CreateEntry rejected, got %v", err)
	}
	if _, err := okSvc.CreateEntry(ctx, alice, CreateTimelineEntryRequest{
		CaseID: "case-1", Kind: "observed", SourceTime: "2026-12-10T10:00:00Z", Timezone: "Z",
		SourceRef: "src:missing", Provenance: "edr", Rationale: "r",
	}); !errors.Is(err, ErrTimelineUnauthorized) {
		t.Fatalf("expected missing source CreateEntry rejected, got %v", err)
	}
	if _, err := okSvc.CorrectEntry(ctx, alice, CorrectTimelineEntryRequest{}); !errors.Is(err, ErrTimelineInvalidInput) {
		t.Fatalf("expected invalid CorrectEntry, got %v", err)
	}
	if _, err := okSvc.CorrectEntry(ctx, noPerm, CorrectTimelineEntryRequest{PredecessorID: "e1", SourceTime: "2026-12-10T10:00:00Z", Timezone: "UTC", Provenance: "p", Reason: "r"}); !errors.Is(err, ErrTimelineUnauthorized) {
		t.Fatalf("expected unauth CorrectEntry, got %v", err)
	}
	if _, err := okSvc.CorrectEntry(ctx, alice, CorrectTimelineEntryRequest{PredecessorID: "missing", SourceTime: "2026-12-10T10:00:00Z", Timezone: "UTC", Provenance: "p", Reason: "r"}); !errors.Is(err, ErrTimelineNotFound) {
		t.Fatalf("expected missing CorrectEntry, got %v", err)
	}
	if _, err := okSvc.DisputeEntry(ctx, alice, "", ""); !errors.Is(err, ErrTimelineInvalidInput) {
		t.Fatalf("expected invalid DisputeEntry, got %v", err)
	}
	if _, err := okSvc.DisputeEntry(ctx, noPerm, "e1", "r"); !errors.Is(err, ErrTimelineUnauthorized) {
		t.Fatalf("expected unauth DisputeEntry, got %v", err)
	}
	if _, err := okSvc.DisputeEntry(ctx, alice, "missing", "r"); !errors.Is(err, ErrTimelineNotFound) {
		t.Fatalf("expected missing DisputeEntry, got %v", err)
	}
	if _, err := okSvc.PrepareReplayContext(ctx, noPerm, "case-1"); !errors.Is(err, ErrTimelineUnauthorized) {
		t.Fatalf("expected unauth PrepareReplayContext, got %v", err)
	}
	if _, err := okSvc.PrepareReportExportContext(ctx, noPerm, "case-1"); !errors.Is(err, ErrTimelineUnauthorized) {
		t.Fatalf("expected unauth PrepareReportExportContext, got %v", err)
	}
	// CanonicalTimelineProvider negative checks (nil req, unauth session, mismatched tenant/ctx).
	prov, _ := NewCanonicalTimelineProvider(func(*http.Request) (PrincipalIdentity, error) {
		return PrincipalIdentity{}, ErrTimelineUnauthorized
	}, store, casePort, srcPort)
	if _, _, err := prov.ResolveCaseTimelineSession(nil); !errors.Is(err, ErrTimelineUnauthorized) {
		t.Fatalf("expected nil req rejected, got %v", err)
	}
	if _, _, err := prov.ResolveCaseTimelineSession(httptest.NewRequest(http.MethodGet, "/cases", nil)); !errors.Is(err, ErrTimelineUnauthorized) {
		t.Fatalf("expected auth error rejected, got %v", err)
	}
	if dec, _ := prov.CheckAccess(ctx, AccessRequest{Tenant: "tenant-a", Environment: "prod", Resource: "case"}); dec != "deny" {
		t.Fatal("missing ctx principal must deny")
	}
	if _, err := prov.ListCandidateCaseIDs(ctx, Scope{Tenant: "tenant-a", Environment: "prod"}); !errors.Is(err, ErrTimelineUnauthorized) {
		t.Fatalf("expected missing principal ListCandidateCaseIDs rejected, got %v", err)
	}
	if _, err := prov.ListCaseEntryIDs(ctx, AccessRequest{Tenant: "tenant-a", Environment: "prod"}); !errors.Is(err, ErrTimelineUnauthorized) {
		t.Fatalf("expected missing principal ListCaseEntryIDs rejected, got %v", err)
	}
	if _, err := prov.ResolveEntry(ctx, AccessRequest{Tenant: "tenant-a", Environment: "prod"}); !errors.Is(err, ErrTimelineUnauthorized) {
		t.Fatalf("expected missing principal ResolveEntry rejected, got %v", err)
	}
	if _, err := prov.ResolveSource(ctx, AccessRequest{Tenant: "tenant-a", Environment: "prod"}); !errors.Is(err, ErrTimelineUnauthorized) {
		t.Fatalf("expected missing principal ResolveSource rejected, got %v", err)
	}
	pCtx := context.WithValue(ctx, canonicalPrincipalCtxKey{}, alice)
	if dec, _ := prov.CheckAccess(pCtx, AccessRequest{Tenant: "other", Environment: "prod", Resource: "case"}); dec != "deny" {
		t.Fatal("mismatched tenant must deny")
	}
	if dec, _ := prov.CheckAccess(pCtx, AccessRequest{Tenant: "tenant-a", Environment: "prod", Resource: "case", Permission: "wrong"}); dec != "deny" {
		t.Fatal("wrong case perm must deny")
	}
	if dec, _ := prov.CheckAccess(pCtx, AccessRequest{Tenant: "tenant-a", Environment: "prod", Resource: "timeline-entry", ObjectID: "missing", Permission: timelineReadPermission}); dec != "deny" {
		t.Fatal("missing timeline entry must deny")
	}
	if dec, _ := prov.CheckAccess(pCtx, AccessRequest{Tenant: "tenant-a", Environment: "prod", Resource: "unknown-kind", Permission: "bad"}); dec != "deny" {
		t.Fatal("unknown source kind must deny")
	}
	if _, err := prov.ResolveEntry(pCtx, AccessRequest{Tenant: "tenant-a", Environment: "prod", CaseID: "case-1", ObjectID: "missing"}); !errors.Is(err, ErrTimelineNotFound) {
		t.Fatalf("expected missing ResolveEntry ErrTimelineNotFound, got %v", err)
	}
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if err := validateTimelinePrincipal(cctx, alice, ""); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected canceled ctx rejected, got %v", err)
	}

	// Additional branch coverage: unsupported source kind, denied source read, unauthorized correction/dispute,
	// uncertain entry in ComparePeriods/DetectTemporalGaps, empty replay, and persistence rollback.
	srcPort.sources["src:badkind"] = SourceOwnerIdentity{Reference: "src:badkind", Kind: "unsupported", ObjectID: "u1", Tenant: "tenant-a", Environment: "prod", CaseID: "case-1"}
	srcPort.sources["src:denied"] = SourceOwnerIdentity{Reference: "src:denied", Kind: "evidence", ObjectID: "ev-denied", Tenant: "tenant-a", Environment: "prod", CaseID: "case-1"}
	srcPort.sources["src:ok"] = SourceOwnerIdentity{Reference: "src:ok", Kind: "evidence", ObjectID: "ev-ok", Tenant: "tenant-a", Environment: "prod", CaseID: "case-1"}
	srcPort.denied = map[string]bool{"ev-denied": true}

	if _, err := okSvc.CreateEntry(ctx, alice, CreateTimelineEntryRequest{
		CaseID: "case-1", Kind: "observed", SourceTime: "2026-12-10T10:00:00Z", Timezone: "Z",
		SourceRef: "src:badkind", Provenance: "edr", Rationale: "bad kind",
	}); !errors.Is(err, ErrTimelineInvalidInput) {
		t.Fatalf("expected unsupported source kind rejected, got %v", err)
	}
	if _, err := okSvc.CreateEntry(ctx, alice, CreateTimelineEntryRequest{
		CaseID: "case-1", Kind: "observed", SourceTime: "2026-12-10T10:00:00Z", Timezone: "Z",
		SourceRef: "src:denied", Provenance: "edr", Rationale: "denied src",
	}); !errors.Is(err, ErrTimelineUnauthorized) {
		t.Fatalf("expected denied source read rejected, got %v", err)
	}
	// Empty replay & report state.
	emptyReplay, err := okSvc.PrepareReplayContext(ctx, alice, "case-1")
	if err != nil || emptyReplay.State != "partial" {
		t.Fatalf("expected empty replay partial, got %+v err=%v", emptyReplay, err)
	}
	emptyRpt, err := okSvc.PrepareReportExportContext(ctx, alice, "case-1")
	if err != nil || emptyRpt.State != "incomplete" {
		t.Fatalf("expected empty report incomplete, got %+v err=%v", emptyRpt, err)
	}
	// Entry with uncertain timestamp (unknown clock) exercises skip paths in ComparePeriods & DetectTemporalGaps.
	unc, err := okSvc.CreateEntry(ctx, alice, CreateTimelineEntryRequest{
		CaseID: "case-1", Kind: "observed", SourceTime: "unknown", Timezone: "-00:00",
		SourceRef: "src:ok", Provenance: "edr", ClockUncertaintyMS: 5000, Rationale: "uncertain clock",
	})
	if err != nil {
		t.Fatalf("CreateEntry uncertain: %v", err)
	}
	if _, err := okSvc.ComparePeriods(ctx, alice, "case-1", now.Add(-time.Hour), now, now, now.Add(time.Hour)); err != nil {
		t.Fatalf("ComparePeriods uncertain: %v", err)
	}
	if _, err := okSvc.DetectTemporalGaps(ctx, alice, "case-1", time.Minute); err != nil {
		t.Fatalf("DetectTemporalGaps uncertain: %v", err)
	}
	// Invalid kind on CorrectEntry.
	if _, err := okSvc.CorrectEntry(ctx, alice, CorrectTimelineEntryRequest{
		PredecessorID: unc.Entry.ID, Kind: "bogus", SourceTime: "2026-12-10T10:00:00Z", Timezone: "Z",
		Provenance: "edr", Reason: "bad kind",
	}); !errors.Is(err, ErrTimelineInvalidInput) {
		t.Fatalf("expected bogus kind rejected, got %v", err)
	}
	// Unauthorized case on CorrectEntry & DisputeEntry.
	casePort.denyPrincip["alice"] = true
	if _, err := okSvc.CorrectEntry(ctx, alice, CorrectTimelineEntryRequest{
		PredecessorID: unc.Entry.ID, SourceTime: "2026-12-10T10:00:00Z", Timezone: "Z",
		Provenance: "edr", Reason: "unauth",
	}); !errors.Is(err, ErrTimelineUnauthorized) {
		t.Fatalf("expected unauth CorrectEntry rejected, got %v", err)
	}
	if _, err := okSvc.DisputeEntry(ctx, alice, unc.Entry.ID, "unauth"); !errors.Is(err, ErrTimelineUnauthorized) {
		t.Fatalf("expected unauth DisputeEntry rejected, got %v", err)
	}
	delete(casePort.denyPrincip, "alice")

	// Persistence rollback when store.path points to a directory!
	store.path = t.TempDir()
	if _, err := okSvc.CreateEntry(ctx, alice, CreateTimelineEntryRequest{
		CaseID: "case-1", Kind: "observed", SourceTime: "2026-12-10T10:00:00Z", Timezone: "Z",
		SourceRef: "src:ok", Provenance: "edr", Rationale: "rollback create",
	}); err == nil {
		t.Fatal("expected CreateEntry rollback error")
	}
	if _, err := okSvc.CorrectEntry(ctx, alice, CorrectTimelineEntryRequest{
		PredecessorID: unc.Entry.ID, SourceTime: "2026-12-10T10:00:00Z", Timezone: "Z",
		Provenance: "edr", Reason: "rollback correct",
	}); err == nil {
		t.Fatal("expected CorrectEntry rollback error")
	}
	if _, err := okSvc.DisputeEntry(ctx, alice, unc.Entry.ID, "rollback dispute"); err == nil {
		t.Fatal("expected DisputeEntry rollback error")
	}
	// Truncated empty file and unknown JSON fields fail closed (P1-9).
	emptyFile := filepath.Join(t.TempDir(), "empty.json")
	_ = os.WriteFile(emptyFile, []byte("  "), 0o600)
	if _, err := NewFileTimelineEntryStore(emptyFile); !errors.Is(err, ErrTimelineStoreInvalid) {
		t.Fatalf("P1-9: truncated empty file must fail closed, got %v", err)
	}
	unkFile := filepath.Join(t.TempDir(), "unk.json")
	_ = os.WriteFile(unkFile, []byte(`{"schema_version":1,"unknown_field":1}`), 0o600)
	if _, err := NewFileTimelineEntryStore(unkFile); !errors.Is(err, ErrTimelineStoreInvalid) {
		t.Fatalf("P1-9: unknown JSON field must fail closed, got %v", err)
	}
	// P1-2: CorrectEntry & DisputeEntry fail closed when linked source read permission is revoked,
	// secret in CorrectEntry.SourceTime rejected, and user-action -> observed promotion blocked!
	store.path = ""
	ua, err := okSvc.CreateEntry(ctx, alice, CreateTimelineEntryRequest{
		CaseID: "case-1", Kind: "user-action", SourceTime: "2026-12-10T10:00:00Z", Timezone: "Z",
		SourceRef: "src:ok", Provenance: "analyst", Rationale: "action",
	})
	if err != nil {
		t.Fatalf("CreateEntry user-action: %v", err)
	}
	if _, err := okSvc.CorrectEntry(ctx, alice, CorrectTimelineEntryRequest{
		PredecessorID: ua.Entry.ID, Kind: "observed", SourceTime: "2026-12-10T10:01:00Z", Timezone: "Z",
		Provenance: "analyst", Reason: "illegal promotion",
	}); !errors.Is(err, ErrTimelineInvariant) {
		t.Fatalf("P1-2: user-action -> observed must be blocked, got %v", err)
	}
	if _, err := okSvc.CorrectEntry(ctx, alice, CorrectTimelineEntryRequest{
		PredecessorID: ua.Entry.ID, SourceTime: "pass" + "word=leaked123", Timezone: "Z",
		Provenance: "analyst", Reason: "secret in time",
	}); !errors.Is(err, ErrTimelineInvalidInput) {
		t.Fatalf("P1-2: secret in CorrectEntry.SourceTime must fail, got %v", err)
	}
	srcPort.denied["ev-ok"] = true
	if _, err := okSvc.CorrectEntry(ctx, alice, CorrectTimelineEntryRequest{
		PredecessorID: ua.Entry.ID, SourceTime: "2026-12-10T10:01:00Z", Timezone: "Z",
		Provenance: "analyst", Reason: "revoked source",
	}); !errors.Is(err, ErrTimelineUnauthorized) {
		t.Fatalf("P1-2: CorrectEntry with revoked source must fail, got %v", err)
	}
	if _, err := okSvc.DisputeEntry(ctx, alice, ua.Entry.ID, "revoked source"); !errors.Is(err, ErrTimelineUnauthorized) {
		t.Fatalf("P1-2: DisputeEntry with revoked source must fail, got %v", err)
	}
	delete(srcPort.denied, "ev-ok")

	// P1-1 & P1-8: CanonicalTimelineProvider CheckAccess ObjectID!=CaseID denied, direct ListCaseEntryIDs/ResolveEntry/ResolveSource require CaseRead, wildcard/space/bidi IDs rejected!
	if dec, _ := prov.CheckAccess(pCtx, AccessRequest{Tenant: "tenant-a", Environment: "prod", CaseID: "case-1", Resource: "case", ObjectID: "case-2", Permission: caseReadPermission}); dec != "deny" {
		t.Fatal("P1-1: mismatched case ObjectID!=CaseID must deny")
	}
	casePort.denyPrincip["alice"] = true
	if _, err := prov.ListCaseEntryIDs(pCtx, AccessRequest{Tenant: "tenant-a", Environment: "prod", CaseID: "case-1"}); !errors.Is(err, ErrTimelineUnauthorized) {
		t.Fatalf("P1-1: unauthorized ListCaseEntryIDs must fail, got %v", err)
	}
	if _, err := prov.ResolveEntry(pCtx, AccessRequest{Tenant: "tenant-a", Environment: "prod", CaseID: "case-1", ObjectID: ua.Entry.ID}); !errors.Is(err, ErrTimelineUnauthorized) {
		t.Fatalf("P1-1: unauthorized ResolveEntry must fail, got %v", err)
	}
	if _, err := prov.ResolveSource(pCtx, AccessRequest{Tenant: "tenant-a", Environment: "prod", CaseID: "case-1", ObjectID: "src:ok"}); !errors.Is(err, ErrTimelineUnauthorized) {
		t.Fatalf("P1-1: unauthorized ResolveSource must fail, got %v", err)
	}
	delete(casePort.denyPrincip, "alice")
	if tlValidStrictID("all") || tlValidStrictID("tenant-*") || tlValidStrictID(" case-1 ") || tlValidStrictID("a b") {
		t.Fatal("P1-8: wildcard/space strict IDs must be rejected")
	}
	badCorrP := alice
	badCorrP.CorrelationID = "corr-*"
	if err := validateTimelinePrincipal(ctx, badCorrP, ""); !errors.Is(err, ErrTimelineInvalidInput) {
		t.Fatalf("P1-8: wildcard CorrelationID must fail, got %v", err)
	}
	// Additional negative checks for ComparePeriods, DetectTemporalGaps, PrepareReplayContext, and invalid source/entry checks.
	if _, err := okSvc.ComparePeriods(ctx, noPerm, "case-1", now.Add(-time.Hour), now, now, now.Add(time.Hour)); !errors.Is(err, ErrTimelineUnauthorized) {
		t.Fatalf("expected unauth ComparePeriods rejected, got %v", err)
	}
	if _, err := okSvc.DetectTemporalGaps(ctx, noPerm, "case-1", time.Minute); !errors.Is(err, ErrTimelineUnauthorized) {
		t.Fatalf("expected unauth DetectTemporalGaps rejected, got %v", err)
	}
	if _, err := okSvc.PrepareReplayContext(ctx, alice, "*"); !errors.Is(err, ErrTimelineInvalidInput) {
		t.Fatalf("expected wildcard caseID replay rejected, got %v", err)
	}
	if _, err := okSvc.PrepareReportExportContext(ctx, alice, "*"); !errors.Is(err, ErrTimelineInvalidInput) {
		t.Fatalf("expected wildcard caseID report rejected, got %v", err)
	}
	badEnv := alice
	badEnv.AuthorizedEnvironments = []string{"staging"}
	if err := validateTimelinePrincipal(ctx, badEnv, ""); !errors.Is(err, ErrTimelineUnauthorized) {
		t.Fatalf("expected unauthorized env rejected, got %v", err)
	}
	if dec, _ := prov.CheckAccess(pCtx, AccessRequest{Tenant: "tenant-a", Environment: "prod", CaseID: "case-1", Resource: "evidence", ObjectID: "ev-denied", Permission: "perm.investigate.evidence.read"}); dec != "deny" {
		t.Fatal("denied source read must return deny")
	}
	if dec, _ := prov.CheckAccess(context.WithValue(ctx, canonicalPrincipalCtxKey{}, noPerm), AccessRequest{Tenant: "tenant-a", Environment: "prod", CaseID: "case-1", Resource: "timeline-entry", ObjectID: unc.Entry.ID, Permission: timelineReadPermission}); dec != "deny" {
		t.Fatal("missing timeline read perm must return deny")
	}
}
