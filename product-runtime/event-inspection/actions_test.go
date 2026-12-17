package eventinspection

import (
	"context"
	"errors"
	"testing"
)

type stubInspClass2Policy struct {
	allow bool
	err   error
}

func (p stubInspClass2Policy) CheckClass2Authority(_ context.Context, _ Class2PolicyRequest) (bool, string, error) {
	return p.allow, "", p.err
}

// TestPhase3EventInspectionActionsAndOpen013Open014 validates CAP-INV-004 §14 functional state
// classification, classification-preserving field copy, and OPEN-013/OPEN-014 gated Case Link,
// Artifact Proposal, and Evidence Candidate drafts.
func TestPhase3EventInspectionActionsAndOpen013Open014(t *testing.T) {
	ctx := context.Background()
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()

	baseRes := ProjectStrict(Input{
		TenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"},
		EnvironmentRef: "env-prod", AuthorizedEnvironments: []string{"env-prod"},
		Permissions: []string{PermissionTelemetryRead}, RawAccessDecision: AccessAllow, RenderedAccessDecision: AccessAllow,
		CorrelationID: "corr-insp-1",
		Event: Event{
			Ref: "ev-1", TenantRef: "tenant-a", EnvironmentRef: "env-prod",
			OccurredAt: "2026-12-17T15:00:00Z", IngestedAt: "2026-12-17T15:00:05Z",
			State: StatePartial, Source: SourceMetadata{SourceRef: "src-edr", DataSourceRef: "ds-edr"},
			Parser:              ParserMetadata{ParserRef: "", Status: "unknown"},
			SourceFields:        map[string]string{"host": "wkst-01"},
			NormalizedFields:    map[string]string{"event.action": "login"},
			RawDerivedSensitive: map[string]string{"raw_cmd": "whoami"},
			Enrichments: []EventEnrichment{
				{Producer: "geo", Version: "v1", Freshness: "stale", Values: map[string]string{"country": "FR"}},
			},
			RawPayload: []byte(`{"raw":true}`), RenderedPayload: []byte(`login`),
		},
	})
	if !baseRes.Allowed || baseRes.Projection == nil {
		t.Fatalf("ProjectStrict failed: %#v", baseRes)
	}
	p := baseRes.Projection

	// 1. ClassifyFunctionalStates covers all §14 states deterministically.
	if ClassifyFunctionalStates(nil, AccessDeny, false, false) != nil {
		t.Fatal("nil projection must return nil states")
	}
	states := ClassifyFunctionalStates(p, AccessDeny, true, true)
	want := map[FunctionalState]bool{
		FuncStatePartial: true, FuncStateRawRestricted: true, FuncStateParserUnknown: true,
		FuncStateEnrichmentStale: true, FuncStateLinked: true, FuncStateCandidateProposed: true,
	}
	if len(states) != len(want) {
		t.Fatalf("unexpected functional states: %v", states)
	}
	for _, st := range states {
		if !want[st] {
			t.Fatalf("unexpected state %s", st)
		}
	}
	for _, st := range []EventState{StateAvailable, StateSourceUnavailable, StateRestricted} {
		cp := *p
		cp.State = st
		if len(ClassifyFunctionalStates(&cp, AccessAllow, false, false)) == 0 {
			t.Fatalf("expected non-empty states for %s", st)
		}
	}

	// 2. PrepareFieldCopy: allows source/normalized/enrichment, blocks raw-sensitive when raw denied, allows when raw allowed!
	for _, f := range []string{"host", "event.action", "country"} {
		res := PrepareFieldCopy(p, FieldCopyRequest{Field: f, ActorRef: "analyst-1", RawAccessDecision: AccessDeny})
		if !res.Allowed || res.Record == nil || res.Record.EventMutated || !res.AuditRequired {
			t.Fatalf("field copy for %s failed: %#v", f, res)
		}
	}
	if denied := PrepareFieldCopy(p, FieldCopyRequest{Field: "raw_cmd", ActorRef: "analyst-1", RawAccessDecision: AccessDeny}); denied.Allowed || denied.ErrorCode != ErrorCopyDenied {
		t.Fatalf("raw-sensitive copy must fail when raw denied: %#v", denied)
	}
	if okRaw := PrepareFieldCopy(p, FieldCopyRequest{Field: "raw_cmd", ActorRef: "analyst-1", RawAccessDecision: AccessAllow}); !okRaw.Allowed || okRaw.Record.Classification != "raw-sensitive" {
		t.Fatalf("raw-sensitive copy with AccessAllow failed: %#v", okRaw)
	}
	if bad := PrepareFieldCopy(p, FieldCopyRequest{Field: "missing", ActorRef: "analyst-1", RawAccessDecision: AccessAllow}); bad.Allowed || bad.ErrorCode != ErrorCopyDenied {
		t.Fatalf("missing field copy must fail: %#v", bad)
	}
	if bad := PrepareFieldCopy(p, FieldCopyRequest{Field: "host", ActorRef: "analyst-1", RawAccessDecision: "bogus"}); bad.Allowed || bad.ErrorCode != ErrorInvalidAccessDecision {
		t.Fatalf("invalid decision copy must fail: %#v", bad)
	}
	if bad := PrepareFieldCopy(nil, FieldCopyRequest{Field: "host", ActorRef: "analyst-1", RawAccessDecision: AccessAllow}); bad.Allowed || bad.ErrorCode != ErrorInvalidProposalRequest {
		t.Fatalf("nil projection copy must fail: %#v", bad)
	}
	unavail := *p
	unavail.State = StateSourceUnavailable
	if bad := PrepareFieldCopy(&unavail, FieldCopyRequest{Field: "host", ActorRef: "analyst-1", RawAccessDecision: AccessAllow}); bad.Allowed || bad.ErrorCode != ErrorInvalidEventState {
		t.Fatalf("unavailable event copy must fail: %#v", bad)
	}

	// 3. OPEN-013 & OPEN-014 Class-2 Proposals: CaseLink, ArtifactProposal, EvidenceCandidate!
	allPerms := []string{PermissionTelemetryRead, PermissionCaseManage, PermissionArtifactManage, PermissionEvidenceManage}
	req := ProposalContext{
		ActorRef: "analyst-1", CaseRef: "case-42", Permissions: allPerms,
		JobID: "job-1", RunID: "run-1", QueryVersion: "v1",
		Rationale: "Correlates lateral movement indicator", CorrelationID: "corr-prop-1",
	}
	// Fail closed on nil policy, typed-nil policy, denied policy, error policy, canceled ctx!
	var typedNilPolicy *stubInspClass2Policy
	if r := PrepareCaseLink(ctx, p, req, nil); r.Allowed || r.ErrorCode != ErrorOpen013PolicyRequired {
		t.Fatalf("nil policy CaseLink must fail closed: %#v", r)
	}
	if r := PrepareArtifactProposal(ctx, p, req, typedNilPolicy); r.Allowed || r.ErrorCode != ErrorOpen013PolicyRequired {
		t.Fatalf("typed-nil policy ArtifactProposal must fail closed: %#v", r)
	}
	if r := PrepareEvidenceCandidate(ctx, p, req, stubInspClass2Policy{allow: false}); r.Allowed || r.ErrorCode != ErrorOpen013PolicyRequired {
		t.Fatalf("denied policy EvidenceCandidate must fail closed: %#v", r)
	}
	if r := PrepareEvidenceCandidate(ctx, p, req, stubInspClass2Policy{allow: true, err: errors.New("pdp down")}); r.Allowed || r.ErrorCode != ErrorOpen013PolicyRequired {
		t.Fatalf("errored policy EvidenceCandidate must fail closed: %#v", r)
	}
	if r := PrepareCaseLink(canceledCtx, p, req, stubInspClass2Policy{allow: true}); r.Allowed || r.ErrorCode != ErrorOpen013PolicyRequired {
		t.Fatalf("canceled ctx must fail closed: %#v", r)
	}
	// Missing permission, raw secret rationale, bad refs, unavailable event rejected!
	noPermReq := req
	noPermReq.Permissions = []string{PermissionTelemetryRead}
	if r := PrepareCaseLink(ctx, p, noPermReq, stubInspClass2Policy{allow: true}); r.Allowed || r.ErrorCode != ErrorPermissionDenied {
		t.Fatalf("missing case.manage perm must fail: %#v", r)
	}
	secretReq := req
	secretReq.Rationale = "leaked " + "gh" + "p_syntheticSecret123456"
	if r := PrepareArtifactProposal(ctx, p, secretReq, stubInspClass2Policy{allow: true}); r.Allowed || r.ErrorCode != ErrorInvalidProposalRequest {
		t.Fatalf("raw secret rationale must fail: %#v", r)
	}
	if r := PrepareCaseLink(ctx, &unavail, req, stubInspClass2Policy{allow: true}); r.Allowed || r.ErrorCode != ErrorInvalidEventState {
		t.Fatalf("unavailable event link must fail: %#v", r)
	}
	badRefReq := req
	badRefReq.CaseRef = "*"
	if r := PrepareCaseLink(ctx, p, badRefReq, stubInspClass2Policy{allow: true}); r.Allowed || r.ErrorCode != ErrorInvalidProposalRequest {
		t.Fatalf("wildcard CaseRef must fail: %#v", r)
	}

	// Authorized drafts enforce OPEN-014 non-promotion & immutability!
	okPolicy := stubInspClass2Policy{allow: true}
	cl := PrepareCaseLink(ctx, p, req, okPolicy)
	if !cl.Allowed || cl.Draft == nil || cl.Draft.EventOwner != "Shared" || cl.Draft.EventMutated || cl.Draft.AutoPromoted || !cl.Draft.Open014RefOnly {
		t.Fatalf("PrepareCaseLink mismatch: %#v", cl)
	}
	ap := PrepareArtifactProposal(ctx, p, req, okPolicy)
	if !ap.Allowed || ap.Draft == nil || ap.Draft.ArtifactAutoCreated || ap.Draft.EventMutated || !ap.Draft.Open014ReferenceOnly {
		t.Fatalf("PrepareArtifactProposal mismatch: %#v", ap)
	}
	pWithParser := *p
	pWithParser.Parser = ParserMetadata{ParserRef: "p-edr", Version: "1.0", Status: "ok"}
	reqNoCorr := req
	reqNoCorr.CorrelationID = ""
	ec := PrepareEvidenceCandidate(ctx, &pWithParser, reqNoCorr, okPolicy)
	if !ec.Allowed || ec.Draft == nil || ec.Draft.Qualified || ec.Draft.AutoPromotedToEvidence || !ec.Draft.RequiresCAPINV107 || ec.Draft.EventMutated || ec.Draft.CorrelationID != p.CorrelationID || len(ec.Draft.ProvenanceChecklist) < 5 {
		t.Fatalf("PrepareEvidenceCandidate mismatch: %#v", ec)
	}

	// L2 Round 1 Regression P2-5: invalid or empty Projection.State must fail closed on PrepareFieldCopy and all Class-2 proposals!
	for _, badState := range []EventState{"", EventState("bogus")} {
		badProj := *p
		badProj.State = badState
		if cp := PrepareFieldCopy(&badProj, FieldCopyRequest{Field: "host", ActorRef: "a1", RawAccessDecision: AccessDeny}); cp.Allowed || cp.ErrorCode != ErrorInvalidEventState {
			t.Fatalf("P2-5 PrepareFieldCopy bad state %q must fail ErrorInvalidEventState: %#v", badState, cp)
		}
		if clBad := PrepareCaseLink(ctx, &badProj, req, okPolicy); clBad.Allowed || clBad.ErrorCode != ErrorInvalidEventState {
			t.Fatalf("P2-5 PrepareCaseLink bad state %q must fail ErrorInvalidEventState: %#v", badState, clBad)
		}
	}
}
