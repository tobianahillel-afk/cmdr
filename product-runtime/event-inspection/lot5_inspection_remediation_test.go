package eventinspection

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestLot5_EventInspectionRedactionShadowingAndDurableHandoffStore validates:
//  1. Defense-in-depth RedactedFields scrubbing in ProjectStrict (SourceFields, NormalizedFields,
//     MissingFields, Enrichments, RawDerivedSensitive, RawPayload, RenderedPayload, StateRestricted).
//  2. lookupProjectedField checks RawDerivedSensitive FIRST so SourceFields cannot shadow sensitive fields.
//  3. PivotReturnContext.SourceRef & FieldCopyRecord.SourceRef composite identity (INV-S05).
//  4. Durable FileInspectionHandoffStore for CaseEventLinkDraft, ArtifactProposalDraft, and
//     EvidenceCandidateDraft with digest verification, restart reload, duplicate/tamper/corrupt/oversized handling.
func TestLot5_EventInspectionRedactionShadowingAndDurableHandoffStore(t *testing.T) {
	ctx := context.Background()
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	now := time.Date(2026, 12, 21, 11, 0, 0, 0, time.UTC)

	// 1. Defense-in-depth RedactedFields scrubbing in ProjectStrict.
	redactedRes := ProjectStrict(Input{
		TenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"},
		EnvironmentRef: "env-prod", AuthorizedEnvironments: []string{"env-prod"},
		Permissions:       []string{PermissionTelemetryRead},
		RawAccessDecision: AccessAllow, RenderedAccessDecision: AccessAllow,
		RedactedFields: map[string]bool{"secret_col": true},
		CorrelationID:  "corr-red-1",
		Event: Event{
			Ref: "ev-red-1", TenantRef: "tenant-a", EnvironmentRef: "env-prod",
			OccurredAt: "2026-12-21T10:55:00Z", IngestedAt: "2026-12-21T10:55:02Z",
			State:               StateAvailable,
			Source:              SourceMetadata{SourceRef: "src-edr", DataSourceRef: "ds-edr"},
			Parser:              ParserMetadata{ParserRef: "p-edr", Version: "1.0", Status: "ok"},
			SourceFields:        map[string]string{"host": "wkst-01", "SECRET_COL": "top-secret"},
			NormalizedFields:    map[string]string{"event.action": "login", "secret_col": "top-secret"},
			MissingFields:       []string{"secret_col", "visible_missing"},
			RawPayload:          []byte(`{"secret_col":"top-secret"}`),
			RenderedPayload:     []byte(`rendered top-secret`),
			RawDerivedSensitive: map[string]string{"secret_col": "raw-top-secret", "raw_cmd": "whoami"},
			Enrichments: []EventEnrichment{
				{Producer: "geo", Version: "v1", Freshness: "fresh", Values: map[string]string{"country": "FR", "secret_col": "leaked"}},
			},
		},
	})
	if !redactedRes.Allowed || redactedRes.Projection == nil {
		t.Fatalf("ProjectStrict with RedactedFields failed: %#v", redactedRes)
	}
	rp := redactedRes.Projection
	if rp.State != StateRestricted || len(rp.RawPayload) != 0 || len(rp.RenderedPayload) != 0 {
		t.Fatalf("active redactions must transition to StateRestricted and withhold payloads: %#v", rp)
	}
	if _, ok := rp.SourceFields["SECRET_COL"]; ok {
		t.Fatal("case-insensitive redacted field leaked in SourceFields")
	}
	if _, ok := rp.NormalizedFields["secret_col"]; ok {
		t.Fatal("redacted field leaked in NormalizedFields")
	}
	if _, ok := rp.RawDerivedSensitive["secret_col"]; ok {
		t.Fatal("redacted field leaked in RawDerivedSensitive")
	}
	if len(rp.MissingFields) != 1 || rp.MissingFields[0] != "visible_missing" {
		t.Fatalf("redacted field leaked in MissingFields: %#v", rp.MissingFields)
	}
	if _, ok := rp.Enrichments[0].Values["secret_col"]; ok {
		t.Fatal("redacted field leaked in Enrichments")
	}

	// 2. Shadowing prevention: field present in BOTH SourceFields and RawDerivedSensitive MUST
	// be classified as "raw-sensitive" and DENIED when RawAccessDecision == AccessDeny!
	shadowProj := ProjectStrict(Input{
		TenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"},
		EnvironmentRef: "env-prod", AuthorizedEnvironments: []string{"env-prod"},
		Permissions:       []string{PermissionTelemetryRead},
		RawAccessDecision: AccessAllow, RenderedAccessDecision: AccessAllow,
		CorrelationID: "corr-shadow",
		Event: Event{
			Ref: "ev-shadow", TenantRef: "tenant-a", EnvironmentRef: "env-prod",
			OccurredAt: "2026-12-21T10:55:00Z", IngestedAt: "2026-12-21T10:55:02Z",
			State:               StateAvailable,
			Source:              SourceMetadata{SourceRef: "src-edr", DataSourceRef: "ds-edr"},
			SourceFields:        map[string]string{"shared_cmd": "harmless-copy", "host": "wkst-01"},
			RawDerivedSensitive: map[string]string{"shared_cmd": "raw-sensitive-value"},
		},
	}).Projection
	if denied := PrepareFieldCopy(shadowProj, FieldCopyRequest{Field: "shared_cmd", ActorRef: "analyst-1", RawAccessDecision: AccessDeny}); denied.Allowed || denied.ErrorCode != ErrorCopyDenied {
		t.Fatalf("RawDerivedSensitive field shadowed by SourceFields MUST still fail when RawAccessDecision=deny: %#v", denied)
	}
	okCopy := PrepareFieldCopy(shadowProj, FieldCopyRequest{Field: "host", ActorRef: "analyst-1", RawAccessDecision: AccessDeny})
	if !okCopy.Allowed || okCopy.Record == nil || okCopy.Record.SourceRef != "src-edr" {
		t.Fatalf("FieldCopyRecord must carry composite SourceRef: %#v", okCopy)
	}

	// 3. PivotReturnContext carries SourceRef (INV-S05).
	piv := PreparePivot(shadowProj, PivotSelection{
		Field: "host", Value: "wkst-01", ValuePresent: true, ValueAuthorized: true,
		TimeStart: "2026-12-21T10:00:00Z", TimeEnd: "2026-12-21T11:00:00Z", ReturnOrigin: "event-search",
	})
	if !piv.Allowed || piv.Draft == nil || piv.Draft.ReturnContext.SourceRef != "src-edr" {
		t.Fatalf("PivotReturnContext must carry SourceRef: %#v", piv)
	}

	// 4. Durable FileInspectionHandoffStore across all 3 draft types + restart reopen!
	tmp := t.TempDir()
	storePath := filepath.Join(tmp, "insp-handoffs.json")
	store, err := NewFileInspectionHandoffStore(storePath)
	if err != nil {
		t.Fatal(err)
	}
	perms := []string{PermissionTelemetryRead, PermissionCaseManage, PermissionArtifactManage, PermissionEvidenceManage}
	pCtx := ProposalContext{
		ActorRef: "analyst-1", CaseRef: "case-101", Permissions: perms,
		JobID: "job-1", RunID: "run-1", QueryRef: "q-saved-1", QueryVersion: "v2",
		Rationale: "Durable inspection handoff test", CorrelationID: "corr-shadow",
		Now: func() time.Time { return now }, TTL: 20 * time.Minute, HandoffStore: store,
	}
	okPol := stubInspClass2Policy{allow: true}

	clRes := PrepareCaseLink(ctx, shadowProj, pCtx, okPol)
	if !clRes.Allowed || clRes.Draft == nil || clRes.Draft.QueryRef != "q-saved-1" || clRes.Draft.PayloadDigest != ComputeCaseEventLinkDigest(*clRes.Draft) {
		t.Fatalf("PrepareCaseLink durable mismatch: %#v", clRes)
	}
	apRes := PrepareArtifactProposal(ctx, shadowProj, pCtx, okPol)
	if !apRes.Allowed || apRes.Draft == nil || apRes.Draft.JobID != "job-1" || apRes.Draft.PayloadDigest != ComputeArtifactProposalDigest(*apRes.Draft) {
		t.Fatalf("PrepareArtifactProposal durable mismatch: %#v", apRes)
	}
	ecRes := PrepareEvidenceCandidate(ctx, shadowProj, pCtx, okPol)
	if !ecRes.Allowed || ecRes.Draft == nil || ecRes.Draft.QueryRef != "q-saved-1" || ecRes.Draft.PayloadDigest != ComputeEvidenceCandidateDigest(*ecRes.Draft) {
		t.Fatalf("PrepareEvidenceCandidate durable mismatch: %#v", ecRes)
	}

	// Reopen from disk and verify all 3 drafts survive restart cleanly!
	reopened, err := NewFileInspectionHandoffStore(storePath)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := reopened.GetCaseLinkDraft(ctx, "tenant-a", clRes.Draft.DraftID); err != nil || got.PayloadDigest != clRes.Draft.PayloadDigest {
		t.Fatalf("reopened GetCaseLinkDraft mismatch: %#v err=%v", got, err)
	}
	if got, err := reopened.GetArtifactProposalDraft(ctx, "tenant-a", apRes.Draft.DraftID); err != nil || got.PayloadDigest != apRes.Draft.PayloadDigest {
		t.Fatalf("reopened GetArtifactProposalDraft mismatch: %#v err=%v", got, err)
	}
	if got, err := reopened.GetEvidenceCandidateDraft(ctx, "tenant-a", ecRes.Draft.DraftID); err != nil || got.PayloadDigest != ecRes.Draft.PayloadDigest {
		t.Fatalf("reopened GetEvidenceCandidateDraft mismatch: %#v err=%v", got, err)
	}

	// Duplicate, cross-tenant, tampered digest, canceled ctx, nil store, relative path, oversized, and corrupt file checks!
	if err := reopened.SaveCaseLinkDraft(ctx, *clRes.Draft); !errors.Is(err, ErrHandoffExists) {
		t.Fatalf("duplicate CaseLinkDraft expected ErrHandoffExists, got %v", err)
	}
	if err := reopened.SaveArtifactProposalDraft(ctx, *apRes.Draft); !errors.Is(err, ErrHandoffExists) {
		t.Fatalf("duplicate ArtifactProposalDraft expected ErrHandoffExists, got %v", err)
	}
	if err := reopened.SaveEvidenceCandidateDraft(ctx, *ecRes.Draft); !errors.Is(err, ErrHandoffExists) {
		t.Fatalf("duplicate EvidenceCandidateDraft expected ErrHandoffExists, got %v", err)
	}
	if _, err := reopened.GetCaseLinkDraft(ctx, "tenant-other", clRes.Draft.DraftID); !errors.Is(err, ErrHandoffNotFound) {
		t.Fatalf("cross-tenant GetCaseLinkDraft expected ErrHandoffNotFound, got %v", err)
	}
	if _, err := reopened.GetArtifactProposalDraft(ctx, "*", apRes.Draft.DraftID); !errors.Is(err, ErrHandoffNotFound) {
		t.Fatalf("wildcard GetArtifactProposalDraft expected ErrHandoffNotFound, got %v", err)
	}
	if _, err := reopened.GetEvidenceCandidateDraft(ctx, "tenant-a", "missing"); !errors.Is(err, ErrHandoffNotFound) {
		t.Fatalf("missing GetEvidenceCandidateDraft expected ErrHandoffNotFound, got %v", err)
	}
	badCL := *clRes.Draft
	badCL.DraftID = "evlink-tampered"
	badCL.PayloadDigest = "sha256:tampered"
	if err := reopened.SaveCaseLinkDraft(ctx, badCL); !errors.Is(err, ErrHandoffInvalid) {
		t.Fatalf("tampered CaseLinkDraft expected ErrHandoffInvalid, got %v", err)
	}
	badAP := *apRes.Draft
	badAP.DraftID = "artprop-tampered"
	badAP.ArtifactAutoCreated = true
	if err := reopened.SaveArtifactProposalDraft(ctx, badAP); !errors.Is(err, ErrHandoffInvalid) {
		t.Fatalf("auto-created ArtifactProposalDraft expected ErrHandoffInvalid, got %v", err)
	}
	badEC := *ecRes.Draft
	badEC.DraftID = "evcand-tampered"
	badEC.Qualified = true
	if err := reopened.SaveEvidenceCandidateDraft(ctx, badEC); !errors.Is(err, ErrHandoffInvalid) {
		t.Fatalf("qualified EvidenceCandidateDraft expected ErrHandoffInvalid, got %v", err)
	}
	if err := reopened.SaveCaseLinkDraft(canceledCtx, *clRes.Draft); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled SaveCaseLinkDraft: %v", err)
	}
	if _, err := reopened.GetCaseLinkDraft(nil, "tenant-a", clRes.Draft.DraftID); !errors.Is(err, context.Canceled) {
		t.Fatalf("nil ctx GetCaseLinkDraft: %v", err)
	}
	var nilMem *InMemoryInspectionHandoffStore
	if err := nilMem.SaveCaseLinkDraft(ctx, *clRes.Draft); !errors.Is(err, ErrInvalidHandoffStore) {
		t.Fatalf("nil SaveCaseLinkDraft: %v", err)
	}
	if _, err := nilMem.GetCaseLinkDraft(ctx, "tenant-a", "x"); !errors.Is(err, ErrInvalidHandoffStore) {
		t.Fatalf("nil GetCaseLinkDraft: %v", err)
	}
	if err := nilMem.SaveArtifactProposalDraft(ctx, *apRes.Draft); !errors.Is(err, ErrInvalidHandoffStore) {
		t.Fatalf("nil SaveArtifactProposalDraft: %v", err)
	}
	if _, err := nilMem.GetArtifactProposalDraft(ctx, "tenant-a", "x"); !errors.Is(err, ErrInvalidHandoffStore) {
		t.Fatalf("nil GetArtifactProposalDraft: %v", err)
	}
	if err := nilMem.SaveEvidenceCandidateDraft(ctx, *ecRes.Draft); !errors.Is(err, ErrInvalidHandoffStore) {
		t.Fatalf("nil SaveEvidenceCandidateDraft: %v", err)
	}
	if _, err := nilMem.GetEvidenceCandidateDraft(ctx, "tenant-a", "x"); !errors.Is(err, ErrInvalidHandoffStore) {
		t.Fatalf("nil GetEvidenceCandidateDraft: %v", err)
	}
	if _, err := NewFileInspectionHandoffStore("relative.json"); !errors.Is(err, ErrInvalidHandoffStore) {
		t.Fatalf("relative path expected ErrInvalidHandoffStore, got %v", err)
	}
	// Oversized rollback + failing handoff store causes Prepare* to fail closed!
	reopened.maxBytes = 16
	pCtxFail := pCtx
	pCtxFail.HandoffStore = reopened
	if r := PrepareCaseLink(ctx, shadowProj, pCtxFail, okPol); r.Allowed {
		t.Fatal("PrepareCaseLink must fail closed when HandoffStore persist fails")
	}
	if r := PrepareArtifactProposal(ctx, shadowProj, pCtxFail, okPol); r.Allowed {
		t.Fatal("PrepareArtifactProposal must fail closed when HandoffStore persist fails")
	}
	if r := PrepareEvidenceCandidate(ctx, shadowProj, pCtxFail, okPol); r.Allowed {
		t.Fatal("PrepareEvidenceCandidate must fail closed when HandoffStore persist fails")
	}
	reopened.maxBytes = maxHandoffSnapshotBytes
	// Bad QueryRef rejected.
	badQRef := pCtx
	badQRef.QueryRef = "*"
	if r := PrepareCaseLink(ctx, shadowProj, badQRef, okPol); r.Allowed || r.ErrorCode != ErrorInvalidProposalRequest {
		t.Fatalf("wildcard QueryRef must fail: %#v", r)
	}
	// Corrupt snapshot files rejected.
	for name, body := range map[string]string{
		"empty":   "",
		"badjson": "{bad",
		"badver":  `{"schema_version":99}`,
		"trail":   `{"schema_version":1,"case_links":[],"artifact_proposals":[],"evidence_candidates":[]}{}`,
		"badcl":   `{"schema_version":1,"case_links":[{"draft_id":""}],"artifact_proposals":[],"evidence_candidates":[]}`,
		"badap":   `{"schema_version":1,"case_links":[],"artifact_proposals":[{"draft_id":""}],"evidence_candidates":[]}`,
		"badec":   `{"schema_version":1,"case_links":[],"artifact_proposals":[],"evidence_candidates":[{"draft_id":""}]}`,
	} {
		p := filepath.Join(tmp, "corrupt-"+name+".json")
		_ = os.WriteFile(p, []byte(body), 0o600)
		if _, err := NewFileInspectionHandoffStore(p); err == nil {
			t.Fatalf("corrupt handoff snapshot %s must fail", name)
		}
	}
	// Multi-tenant sort tie-break coverage + stale lock recovery!
	projB := *shadowProj
	projB.TenantRef = "tenant-b"
	_ = PrepareCaseLink(ctx, &projB, pCtx, okPol)
	_ = PrepareArtifactProposal(ctx, &projB, pCtx, okPol)
	_ = PrepareEvidenceCandidate(ctx, &projB, pCtx, okPol)
	stalePath := filepath.Join(tmp, "stale-handoffs.json")
	_ = os.WriteFile(stalePath+".lock", []byte("99999\n"), 0o600)
	old := time.Now().Add(-5 * time.Minute)
	_ = os.Chtimes(stalePath+".lock", old, old)
	if _, err := NewFileInspectionHandoffStore(stalePath); err != nil {
		t.Fatalf("stale handoff lock recovery failed: %v", err)
	}
	if formatDigestTime(time.Time{}) != "" {
		t.Fatal("zero time formatDigestTime should be empty")
	}
	if filterRedactedSlice(nil, map[string]bool{"a": true}) != nil {
		t.Fatal("nil slice filterRedactedSlice should return nil")
	}
	if filterRedactedMap(nil, map[string]bool{"a": true}) != nil {
		t.Fatal("nil map filterRedactedMap should return nil")
	}
	// Coverage top-up: nil/cancelled/missing/duplicate branches across all 3 InspectionHandoffStore draft kinds.
	var nilIS *InMemoryInspectionHandoffStore
	if err := nilIS.SaveCaseLinkDraft(ctx, CaseEventLinkDraft{}); err == nil {
		t.Fatal("nil SaveCaseLinkDraft must fail")
	}
	if _, err := nilIS.GetCaseLinkDraft(ctx, "tenant-a", "x"); err == nil {
		t.Fatal("nil GetCaseLinkDraft must fail")
	}
	if err := nilIS.SaveArtifactProposalDraft(ctx, ArtifactProposalDraft{}); err == nil {
		t.Fatal("nil SaveArtifactProposalDraft must fail")
	}
	if _, err := nilIS.GetArtifactProposalDraft(ctx, "tenant-a", "x"); err == nil {
		t.Fatal("nil GetArtifactProposalDraft must fail")
	}
	if err := nilIS.SaveEvidenceCandidateDraft(ctx, EvidenceCandidateDraft{}); err == nil {
		t.Fatal("nil SaveEvidenceCandidateDraft must fail")
	}
	if _, err := nilIS.GetEvidenceCandidateDraft(ctx, "tenant-a", "x"); err == nil {
		t.Fatal("nil GetEvidenceCandidateDraft must fail")
	}
	memIS := NewInMemoryInspectionHandoffStore()
	cctx, ccancel := context.WithCancel(ctx)
	ccancel()
	if err := memIS.SaveCaseLinkDraft(cctx, CaseEventLinkDraft{}); err == nil {
		t.Fatal("cancelled SaveCaseLinkDraft must fail")
	}
	if _, err := memIS.GetCaseLinkDraft(cctx, "tenant-a", "x"); err == nil {
		t.Fatal("cancelled GetCaseLinkDraft must fail")
	}
	if _, err := memIS.GetCaseLinkDraft(ctx, "tenant-a", "missing"); err == nil {
		t.Fatal("missing GetCaseLinkDraft must fail")
	}
	if err := memIS.SaveArtifactProposalDraft(cctx, ArtifactProposalDraft{}); err == nil {
		t.Fatal("cancelled SaveArtifactProposalDraft must fail")
	}
	if _, err := memIS.GetArtifactProposalDraft(cctx, "tenant-a", "x"); err == nil {
		t.Fatal("cancelled GetArtifactProposalDraft must fail")
	}
	if _, err := memIS.GetArtifactProposalDraft(ctx, "tenant-a", "missing"); err == nil {
		t.Fatal("missing GetArtifactProposalDraft must fail")
	}
	if err := memIS.SaveEvidenceCandidateDraft(cctx, EvidenceCandidateDraft{}); err == nil {
		t.Fatal("cancelled SaveEvidenceCandidateDraft must fail")
	}
	if _, err := memIS.GetEvidenceCandidateDraft(cctx, "tenant-a", "x"); err == nil {
		t.Fatal("cancelled GetEvidenceCandidateDraft must fail")
	}
	if _, err := memIS.GetEvidenceCandidateDraft(ctx, "tenant-a", "missing"); err == nil {
		t.Fatal("missing GetEvidenceCandidateDraft must fail")
	}
	if err := memIS.SaveCaseLinkDraft(ctx, CaseEventLinkDraft{}); err == nil {
		t.Fatal("invalid SaveCaseLinkDraft must fail")
	}
	if err := memIS.SaveArtifactProposalDraft(ctx, ArtifactProposalDraft{}); err == nil {
		t.Fatal("invalid SaveArtifactProposalDraft must fail")
	}
	if err := memIS.SaveEvidenceCandidateDraft(ctx, EvidenceCandidateDraft{}); err == nil {
		t.Fatal("invalid SaveEvidenceCandidateDraft must fail")
	}

	// P2-05: Delete*Draft rollback semantics on both InMemoryInspectionHandoffStore and FileInspectionHandoffStore.
	if err := nilIS.DeleteCaseLinkDraft(ctx, "tenant-a", "d1"); !errors.Is(err, ErrInvalidHandoffStore) {
		t.Fatalf("nil DeleteCaseLinkDraft expected ErrInvalidHandoffStore, got %v", err)
	}
	if err := nilIS.DeleteArtifactProposalDraft(ctx, "tenant-a", "d1"); !errors.Is(err, ErrInvalidHandoffStore) {
		t.Fatalf("nil DeleteArtifactProposalDraft expected ErrInvalidHandoffStore, got %v", err)
	}
	if err := nilIS.DeleteEvidenceCandidateDraft(ctx, "tenant-a", "d1"); !errors.Is(err, ErrInvalidHandoffStore) {
		t.Fatalf("nil DeleteEvidenceCandidateDraft expected ErrInvalidHandoffStore, got %v", err)
	}
	if err := memIS.DeleteCaseLinkDraft(cctx, "tenant-a", "d1"); !errors.Is(err, ErrInvalidHandoffStore) {
		t.Fatalf("cancelled DeleteCaseLinkDraft expected ErrInvalidHandoffStore, got %v", err)
	}
	if err := memIS.DeleteArtifactProposalDraft(cctx, "tenant-a", "d1"); !errors.Is(err, ErrInvalidHandoffStore) {
		t.Fatalf("cancelled DeleteArtifactProposalDraft expected ErrInvalidHandoffStore, got %v", err)
	}
	if err := memIS.DeleteEvidenceCandidateDraft(cctx, "tenant-a", "d1"); !errors.Is(err, ErrInvalidHandoffStore) {
		t.Fatalf("cancelled DeleteEvidenceCandidateDraft expected ErrInvalidHandoffStore, got %v", err)
	}
	// Deleting missing keys is a safe no-op.
	if err := memIS.DeleteCaseLinkDraft(ctx, "tenant-a", "absent"); err != nil {
		t.Fatalf("missing DeleteCaseLinkDraft: %v", err)
	}
	if err := memIS.DeleteArtifactProposalDraft(ctx, "tenant-a", "absent"); err != nil {
		t.Fatalf("missing DeleteArtifactProposalDraft: %v", err)
	}
	if err := memIS.DeleteEvidenceCandidateDraft(ctx, "tenant-a", "absent"); err != nil {
		t.Fatalf("missing DeleteEvidenceCandidateDraft: %v", err)
	}

	nowDel := time.Date(2026, 12, 21, 16, 0, 0, 0, time.UTC)
	delPath := filepath.Join(t.TempDir(), "del-handoffs.json")
	fDel, err := NewFileInspectionHandoffStore(delPath)
	if err != nil {
		t.Fatalf("NewFileInspectionHandoffStore: %v", err)
	}
	clD := CaseEventLinkDraft{
		DraftID: "cl-del-1", TenantRef: "tenant-a", EnvironmentRef: "prod", CaseRef: "case-1",
		EventRef: "ev-1", SourceRef: "edr", JobID: "j1", RunID: "r1", CorrelationID: "c1",
		ActorRef: "alice", Rationale: "del test", PreparedAt: nowDel, ExpiresAt: nowDel.Add(time.Hour),
		Open014RefOnly: true,
	}
	clD.PayloadDigest = ComputeCaseEventLinkDigest(clD)
	apD := ArtifactProposalDraft{
		DraftID: "ap-del-1", TenantRef: "tenant-a", EnvironmentRef: "prod", CaseRef: "case-1",
		EventRef: "ev-1", SourceRef: "edr", JobID: "j1", RunID: "r1", CorrelationID: "c1",
		ActorRef: "alice", Rationale: "del test", PreparedAt: nowDel, ExpiresAt: nowDel.Add(time.Hour),
		Open014ReferenceOnly: true,
	}
	apD.PayloadDigest = ComputeArtifactProposalDigest(apD)
	ecD := EvidenceCandidateDraft{
		DraftID: "ec-del-1", TenantRef: "tenant-a", EnvironmentRef: "prod", CaseRef: "case-1",
		EventRef: "ev-1", SourceRef: "edr", JobID: "j1", RunID: "r1", CorrelationID: "c1",
		ActorRef: "alice", Rationale: "del test", PreparedAt: nowDel, ExpiresAt: nowDel.Add(time.Hour),
		RequiresCAPINV107: true, ProvenanceChecklist: []string{"source-verified"},
	}
	ecD.PayloadDigest = ComputeEvidenceCandidateDigest(ecD)
	if err := fDel.SaveCaseLinkDraft(ctx, clD); err != nil {
		t.Fatalf("SaveCaseLinkDraft: %v", err)
	}
	if err := fDel.SaveArtifactProposalDraft(ctx, apD); err != nil {
		t.Fatalf("SaveArtifactProposalDraft: %v", err)
	}
	if err := fDel.SaveEvidenceCandidateDraft(ctx, ecD); err != nil {
		t.Fatalf("SaveEvidenceCandidateDraft: %v", err)
	}
	if err := fDel.DeleteCaseLinkDraft(ctx, "tenant-a", clD.DraftID); err != nil {
		t.Fatalf("File DeleteCaseLinkDraft: %v", err)
	}
	if err := fDel.DeleteArtifactProposalDraft(ctx, "tenant-a", apD.DraftID); err != nil {
		t.Fatalf("File DeleteArtifactProposalDraft: %v", err)
	}
	if err := fDel.DeleteEvidenceCandidateDraft(ctx, "tenant-a", ecD.DraftID); err != nil {
		t.Fatalf("File DeleteEvidenceCandidateDraft: %v", err)
	}
	// Reload from disk to verify deletions persisted atomically.
	fDel2, err := NewFileInspectionHandoffStore(delPath)
	if err != nil {
		t.Fatalf("reload FileInspectionHandoffStore after deletes: %v", err)
	}
	if _, err := fDel2.GetCaseLinkDraft(ctx, "tenant-a", clD.DraftID); !errors.Is(err, ErrHandoffNotFound) {
		t.Fatalf("deleted CaseLinkDraft must stay absent across reload, got %v", err)
	}
	if _, err := fDel2.GetArtifactProposalDraft(ctx, "tenant-a", apD.DraftID); !errors.Is(err, ErrHandoffNotFound) {
		t.Fatalf("deleted ArtifactProposalDraft must stay absent across reload, got %v", err)
	}
	if _, err := fDel2.GetEvidenceCandidateDraft(ctx, "tenant-a", ecD.DraftID); !errors.Is(err, ErrHandoffNotFound) {
		t.Fatalf("deleted EvidenceCandidateDraft must stay absent across reload, got %v", err)
	}
	// Verify onCommit failure rolls back in-memory deletion on all three draft maps!
	failCommitMem := NewInMemoryInspectionHandoffStore()
	_ = failCommitMem.SaveCaseLinkDraft(ctx, clD)
	_ = failCommitMem.SaveArtifactProposalDraft(ctx, apD)
	_ = failCommitMem.SaveEvidenceCandidateDraft(ctx, ecD)
	failCommitMem.onCommit = func(_ inspectionHandoffSnapshot) error { return errors.New("disk-full") }
	if err := failCommitMem.DeleteCaseLinkDraft(ctx, "tenant-a", clD.DraftID); err == nil {
		t.Fatal("onCommit failure must fail DeleteCaseLinkDraft")
	}
	if _, err := failCommitMem.GetCaseLinkDraft(ctx, "tenant-a", clD.DraftID); err != nil {
		t.Fatalf("DeleteCaseLinkDraft rollback must restore draft, got %v", err)
	}
	if err := failCommitMem.DeleteArtifactProposalDraft(ctx, "tenant-a", apD.DraftID); err == nil {
		t.Fatal("onCommit failure must fail DeleteArtifactProposalDraft")
	}
	if _, err := failCommitMem.GetArtifactProposalDraft(ctx, "tenant-a", apD.DraftID); err != nil {
		t.Fatalf("DeleteArtifactProposalDraft rollback must restore draft, got %v", err)
	}
	if err := failCommitMem.DeleteEvidenceCandidateDraft(ctx, "tenant-a", ecD.DraftID); err == nil {
		t.Fatal("onCommit failure must fail DeleteEvidenceCandidateDraft")
	}
	if _, err := failCommitMem.GetEvidenceCandidateDraft(ctx, "tenant-a", ecD.DraftID); err != nil {
		t.Fatalf("DeleteEvidenceCandidateDraft rollback must restore draft, got %v", err)
	}
}
