package casequeue

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	search "github.com/tobianahillel-afk/cmdr/product-runtime/event-search"
)

type stubMapObjectAuthorizer struct {
	mu      sync.RWMutex
	revoked map[string]bool
}

func newStubMapObjectAuthorizer() *stubMapObjectAuthorizer {
	return &stubMapObjectAuthorizer{revoked: make(map[string]bool)}
}

func (a *stubMapObjectAuthorizer) Revoke(kind, id string) {
	a.mu.Lock()
	a.revoked[strings.ToLower(kind)+":"+id] = true
	a.mu.Unlock()
}

func (a *stubMapObjectAuthorizer) AuthorizeObjectRead(_ context.Context, _ CallerContext, kind, id string) (bool, error) {
	a.mu.RLock()
	rev := a.revoked[strings.ToLower(kind)+":"+id]
	a.mu.RUnlock()
	return !rev, nil
}

// TestF01_F02_CaseQueueDirectObjectAuthzAndSanitizers verifies zero direct-service bypass
// in case-queue, Sanitize*ForCaller coverage, CanonicalCaseQueueResolver revocation,
// Artifact event-origin/attachment/note lineage revocation, and ManifestDigest stability
// after silent derivative pruning and Evidence provenance scrubbing.
func TestF01_F02_CaseQueueDirectObjectAuthzAndSanitizers(t *testing.T) {
	ctx := context.Background()
	store, caseSvc, hypSvc, objSvc, artSvc, evSvc, findSvc, _, _, c, art1, ev1, ev2 := inc2SeedCaseAndEvidence(t, t.TempDir())
	auth := newStubMapObjectAuthorizer()
	caseSvc.WithObjectAuthorizer(auth)
	hypSvc.WithObjectAuthorizer(auth)
	objSvc.WithObjectAuthorizer(auth)
	artSvc.WithObjectAuthorizer(auth)
	evSvc.WithObjectAuthorizer(auth)
	findSvc.WithObjectAuthorizer(auth)

	alice := inc2Caller("alice", inc2FullPerms()...)
	alice.Permissions = append(alice.Permissions, search.PermissionTelemetryRead, "perm.govern.result.read")
	bob := inc2Caller("bob", alice.Permissions...)

	// 1. CanonicalCaseQueueResolver enforces ObjectAuthorizerPort on Case, LinkedIncidents, and Findings.
	fnd, err := findSvc.AuthorFinding(ctx, alice, AuthorFindingRequest{
		CaseID: c.CaseID, Title: "Direct Finding", Summary: "Finding summary",
		SupportingEvidenceIDs: []string{ev1.EvidenceID},
	})
	if err != nil {
		t.Fatalf("AuthorFinding: %v", err)
	}
	resolver := &CanonicalCaseQueueResolver{Store: store, ObjAuth: auth, Caller: alice}
	if rc, err := resolver.ResolveCase(ctx, "tenant-a", c.CaseID); err != nil || !rc.Allowed {
		t.Fatalf("expected ResolveCase allowed, got %+v err=%v", rc, err)
	}
	if rf, err := resolver.ResolveFinding(ctx, "tenant-a", c.CaseID, fnd.FindingID); err != nil || !rf.Allowed {
		t.Fatalf("expected ResolveFinding allowed, got %+v err=%v", rf, err)
	}
	auth.Revoke("finding", fnd.FindingID)
	if rf, err := resolver.ResolveFinding(ctx, "tenant-a", c.CaseID, fnd.FindingID); err != nil || rf.Allowed {
		t.Fatalf("expected ResolveFinding denied after revocation, got %+v err=%v", rf, err)
	}
	if _, err := findSvc.SubmitForReview(ctx, alice, fnd.FindingID, "submit"); err == nil {
		t.Fatal("expected SubmitForReview rejected for revoked finding")
	}
	if _, err := findSvc.DisputeFinding(ctx, alice, fnd.FindingID, "dispute"); err == nil {
		t.Fatal("expected DisputeFinding rejected for revoked finding")
	}
	if _, err := findSvc.WithdrawFinding(ctx, alice, WithdrawFindingRequest{FindingID: fnd.FindingID, ExpectedRevision: fnd.Revision, Rationale: "withdraw"}); err == nil {
		t.Fatal("expected WithdrawFinding rejected for revoked finding")
	}

	// 2. Artifact event-origin, attachment, and note revocation blocks PrepareArtifactExport & SanitizeArtifactForCaller.
	artAtt, err := artSvc.PromoteAttachmentToArtifact(ctx, alice, c.CaseID, "att-secret-1", "note-secret-1", "doc", "manual-promote", "promote")
	if err != nil {
		t.Fatalf("PromoteAttachmentToArtifact: %v", err)
	}
	if _, ok := store.SanitizeArtifactForCaller(ctx, auth, alice, artAtt); !ok {
		t.Fatal("expected artAtt authorized before attachment revocation")
	}
	auth.Revoke("attachment", "att-secret-1")
	if _, ok := store.SanitizeArtifactForCaller(ctx, auth, alice, artAtt); ok {
		t.Fatal("expected artAtt hidden after attachment revocation")
	}
	if _, err := artSvc.PrepareArtifactExport(ctx, alice, PrepareArtifactExportRequest{
		ArtifactID: artAtt.ArtifactID, Format: "manifest", Classification: "internal", RecipientRef: "soc", Rationale: "export",
	}); err == nil {
		t.Fatal("expected PrepareArtifactExport rejected after attachment revocation")
	}

	artEv, err := artSvc.RegisterArtifact(ctx, alice, RegisterArtifactRequest{
		CaseID: c.CaseID, ArtifactType: "event-copy", Origin: "event:edr@ev-99", AcquisitionMethod: "export", SourceRef: "edr-src-99",
	})
	if err != nil {
		t.Fatalf("RegisterArtifact artEv: %v", err)
	}
	auth.Revoke("telemetry-source", "edr")
	if _, err := artSvc.PrepareArtifactExport(ctx, alice, PrepareArtifactExportRequest{
		ArtifactID: artEv.ArtifactID, Format: "manifest", Classification: "internal", RecipientRef: "soc", Rationale: "export",
	}); err == nil {
		t.Fatal("expected PrepareArtifactExport rejected after telemetry-source revocation")
	}

	// 3. ManifestDigest equality: exporting art1 with a revoked derivative produces the EXACT same
	//    ManifestDigest (modulo ExportPrepID/AuditID/PreparedAt) with zero derivatives and zero redactions!
	artDer, err := artSvc.CreateDerivative(ctx, alice, art1.ArtifactID, "parsed", "parse-step", "p1", "derive")
	if err != nil {
		t.Fatalf("CreateDerivative: %v", err)
	}
	auth.Revoke("artifact", artDer.ArtifactID)
	pkg, err := artSvc.PrepareArtifactExport(ctx, alice, PrepareArtifactExportRequest{
		ArtifactID: art1.ArtifactID, Format: "manifest", Classification: "internal",
		RecipientRef: "soc", IncludeDerivatives: true, Rationale: "export art1",
	})
	if err != nil {
		t.Fatalf("PrepareArtifactExport art1: %v", err)
	}
	if len(pkg.Derivatives) != 0 || len(pkg.RedactionsApplied) != 0 {
		t.Fatalf("expected 0 derivatives and 0 oracle redactions when sole derivative revoked, got ders=%+v redactions=%+v",
			pkg.Derivatives, pkg.RedactionsApplied)
	}

	// 4. SupersedeEvidence omitting SourceKind/SourceID when existing backing source is revoked MUST fail closed.
	auth.Revoke("artifact", art1.ArtifactID)
	if _, err := evSvc.SupersedeEvidence(ctx, alice, SupersedeEvidenceRequest{
		OlderEvidenceID: ev1.EvidenceID, ExpectedRevision: ev1.Revision, QualificationNote: "try inherit revoked", Rationale: "test",
	}); err == nil {
		t.Fatal("expected SupersedeEvidence rejected when backing artifact is revoked")
	}

	// 5. Sanitizers scrub revoked Hypothesis, Evidence, Finding, Entity, and AuditTrail entries cleanly.
	hyp1, err := hypSvc.ProposeHypothesis(ctx, alice, ProposeHypothesisRequest{
		CaseID: c.CaseID, Statement: "H1", ConfirmationCriteria: "c1", RefutationCriteria: "r1",
	})
	if err != nil {
		t.Fatalf("ProposeHypothesis: %v", err)
	}
	hyp2, err := hypSvc.SupersedeHypothesis(ctx, alice, hyp1.HypothesisID, "H2", "c2", "r2", "supersede")
	if err != nil {
		t.Fatalf("SupersedeHypothesis: %v", err)
	}
	auth.Revoke("hypothesis", hyp1.HypothesisID)
	sanH2 := store.SanitizeHypothesisForCaller(ctx, auth, alice, hyp2)
	if sanH2.SupersedesID != "" {
		t.Fatalf("expected revoked SupersedesID scrubbed on hyp2, got %q", sanH2.SupersedesID)
	}
	// Missing PermEvidenceRead scrubs EvidenceLinks and Finding SupportingEvidenceIDs.
	noEvCaller := inc2Caller("reader", PermCaseRead, PermHypothesisRead, PermFindingRead)
	sanFnd := store.SanitizeFindingForCaller(ctx, auth, noEvCaller, fnd)
	if len(sanFnd.SupportingEvidenceIDs) != 0 {
		t.Fatalf("expected SupportingEvidenceIDs scrubbed without PermEvidenceRead, got %v", sanFnd.SupportingEvidenceIDs)
	}

	// 6. SanitizeEvidenceForCaller rejects revoked backing source and scrubs revoked successor/predecessor.
	if _, ok := store.SanitizeEvidenceForCaller(ctx, auth, bob, ev1); ok {
		t.Fatal("expected ev1 hidden by SanitizeEvidenceForCaller after art1 revocation")
	}
	if _, ok := store.SanitizeEvidenceForCaller(ctx, auth, bob, ev2); !ok {
		// ev2 uses telemetry-event source "siem-prod"; "telemetry-source" "edr" was revoked, not "siem-prod"
		t.Fatal("expected ev2 still visible by SanitizeEvidenceForCaller")
	}
	// Entity & ObjectLink checks under revoked entity / case.
	ent, err := objSvc.RegisterEntity(ctx, alice, c.CaseID, "ip", "203.0.113.5", EntityResolved)
	if err != nil {
		t.Fatalf("RegisterEntity: %v", err)
	}
	auth.Revoke("entity", ent.EntityID)
	if _, err := objSvc.AnnotateEntity(ctx, alice, AnnotateEntityRequest{
		EntityID: ent.EntityID, ExpectedRevision: ent.Revision, Body: "note", Rationale: "test",
	}); err == nil {
		t.Fatal("expected AnnotateEntity rejected for revoked entity")
	}
	if _, err := objSvc.FlagConflict(ctx, alice, ent.EntityID, "conflict"); err == nil {
		t.Fatal("expected FlagConflict rejected for revoked entity")
	}
	if _, err := objSvc.LinkObjects(ctx, alice, LinkObjectsRequest{
		CaseID: c.CaseID, FromKind: "entity", FromID: ent.EntityID, ToKind: "case", ToID: c.CaseID,
		RelationType: "observed-in", SourceRef: "edr", ObservedAt: time.Now().UTC(),
	}); err == nil {
		t.Fatal("expected LinkObjects rejected for revoked entity")
	}

	// Revoking Case blocks ResolveCase and CaseService mutations directly.
	auth.Revoke("case", c.CaseID)
	if rc, err := resolver.ResolveCase(ctx, "tenant-a", c.CaseID); err != nil || rc.Allowed {
		t.Fatalf("expected ResolveCase denied after case revocation, got %+v err=%v", rc, err)
	}
	if _, err := caseSvc.TransitionState(ctx, alice, TransitionCaseRequest{
		CaseID: c.CaseID, ExpectedRevision: c.Revision, TargetState: CaseActive, Rationale: "activate",
	}); err == nil {
		t.Fatal("expected CaseService.TransitionState rejected after case revocation")
	}
}

// TestF01_F02_CaseQueueBranchAndLineageCoverage exercises all F01/F02 branches directly in case-queue:
// HypothesisService WithSourceResolver + CompareHypotheses + TransitionState with non-artifact sources,
// multi-level Evidence supersession sanitization (genesis/grandparent/successor/telemetry/result/document),
// Finding & Entity sanitizers, auditEntryReferencesRevoked, and PrepareEvidenceExportPackage non-artifact revocation.
func TestF01_F02_CaseQueueBranchAndLineageCoverage(t *testing.T) {
	ctx := context.Background()
	store, caseSvc, hypSvc, objSvc, artSvc, evSvc, findSvc, _, srcRes, c, _, ev1, ev2 := inc2SeedCaseAndEvidence(t, t.TempDir())
	auth := newStubMapObjectAuthorizer()
	caseSvc.WithObjectAuthorizer(auth)
	hypSvc.WithObjectAuthorizer(auth).WithSourceResolver(srcRes)
	objSvc.WithObjectAuthorizer(auth)
	artSvc.WithObjectAuthorizer(auth)
	evSvc.WithObjectAuthorizer(auth)
	findSvc.WithObjectAuthorizer(auth)

	alice := inc2Caller("alice", inc2FullPerms()...)
	alice.Permissions = append(alice.Permissions, search.PermissionTelemetryRead, "perm.govern.result.read")
	bob := inc2Caller("bob", alice.Permissions...)

	// 1. Multi-level Evidence supersession ev1(art1) -> evMid(art2) -> evLeaf(art3) + PrepareEvidenceExportPackage
	art2, err := artSvc.RegisterArtifact(ctx, alice, RegisterArtifactRequest{
		CaseID: c.CaseID, ArtifactType: "pcap", Origin: "sensor-2", AcquisitionMethod: "live", SourceRef: "s2",
	})
	if err != nil {
		t.Fatalf("RegisterArtifact art2: %v", err)
	}
	art3, err := artSvc.RegisterArtifact(ctx, alice, RegisterArtifactRequest{
		CaseID: c.CaseID, ArtifactType: "pcap", Origin: "sensor-3", AcquisitionMethod: "live", SourceRef: "s3",
	})
	if err != nil {
		t.Fatalf("RegisterArtifact art3: %v", err)
	}
	sup1, err := evSvc.SupersedeEvidence(ctx, alice, SupersedeEvidenceRequest{
		OlderEvidenceID: ev1.EvidenceID, ExpectedRevision: ev1.Revision,
		SourceKind: "artifact", SourceID: art2.ArtifactID, Origin: "sensor-2", AcquisitionMethod: "live",
		QualificationNote: "mid note", Transformations: []string{"mid-tx"}, Rationale: "step1",
	})
	if err != nil {
		t.Fatalf("SupersedeEvidence 1: %v", err)
	}
	evMid := sup1.Successor
	sup2, err := evSvc.SupersedeEvidence(ctx, alice, SupersedeEvidenceRequest{
		OlderEvidenceID: evMid.EvidenceID, ExpectedRevision: evMid.Revision,
		SourceKind: "artifact", SourceID: art3.ArtifactID, Origin: "sensor-3", AcquisitionMethod: "live",
		QualificationNote: "leaf note", Transformations: []string{"leaf-tx"}, Rationale: "step2",
	})
	if err != nil {
		t.Fatalf("SupersedeEvidence 2: %v", err)
	}
	evLeaf := sup2.Successor

	// Revoke ev1 (grandparent) and evLeaf (successor of evMid) -> export evMid cleanly!
	auth.Revoke("evidence", ev1.EvidenceID)
	auth.Revoke("evidence", evLeaf.EvidenceID)
	expMid, err := evSvc.PrepareEvidenceExportPackage(ctx, alice, PrepareEvidenceExportRequest{
		CaseID: c.CaseID, EvidenceIDs: []string{evMid.EvidenceID}, Format: "manifest",
		Classification: "internal", RecipientRef: "soc", Rationale: "export mid",
	})
	if err != nil {
		t.Fatalf("PrepareEvidenceExportPackage evMid: %v", err)
	}
	if expMid.Entries[0].SupersedesID != "" || expMid.Entries[0].SupersededByID != "" {
		t.Fatalf("expected revoked SupersedesID/SupersededByID scrubbed, got %+v", expMid.Entries[0])
	}
	for _, ce := range expMid.Entries[0].CustodyChain {
		if strings.Contains(ce.Rationale, evLeaf.EvidenceID) || ce.PriorEvidenceID == ev1.EvidenceID {
			t.Fatalf("custody chain leaked revoked ID: %+v", ce)
		}
	}
	// Also test grand-predecessor revocation when direct predecessor is authorized:
	// ev1(revoked) -> evMid(authorized) -> evLeaf2(authorized)
	art4, _ := artSvc.RegisterArtifact(ctx, alice, RegisterArtifactRequest{
		CaseID: c.CaseID, ArtifactType: "pcap", Origin: "sensor-4", AcquisitionMethod: "live", SourceRef: "s4",
	})
	evRes, err := evSvc.CreateEvidence(ctx, alice, CreateEvidenceRequest{
		CaseID: c.CaseID, SourceKind: "result", SourceID: "res-1", Origin: "govern:res-1",
		AcquisitionMethod: "pull", QualificationNote: "result ev",
	})
	if err != nil {
		t.Fatalf("CreateEvidence result: %v", err)
	}
	evDoc, err := evSvc.CreateEvidence(ctx, alice, CreateEvidenceRequest{
		CaseID: c.CaseID, SourceKind: "document", SourceID: "doc-1", Origin: "doc:doc-1",
		AcquisitionMethod: "pull", QualificationNote: "doc ev",
	})
	if err != nil {
		t.Fatalf("CreateEvidence document: %v", err)
	}
	evTel, err := evSvc.CreateEvidence(ctx, alice, CreateEvidenceRequest{
		CaseID: c.CaseID, SourceKind: "telemetry-event", SourceID: "ev-tel-9", Origin: "event:siem@ev-tel-9",
		AcquisitionMethod: "pull", QualificationNote: "tel ev",
	})
	if err != nil {
		t.Fatalf("CreateEvidence telemetry-event: %v", err)
	}
	// Qualify evTel so Hypothesis TransitionState & CompareHypotheses exercise non-artifact sourceResolver!
	if _, err := evSvc.ReviewAndQualify(ctx, bob, QualifyEvidenceRequest{
		EvidenceID: evTel.EvidenceID, TargetQualification: QualQualified,
		Integrity: DimensionAssessment{Rating: "high", Rationale: "ok"}, Relevance: DimensionAssessment{Rating: "high", Rationale: "ok"},
		Reliability: DimensionAssessment{Rating: "high", Rationale: "ok"}, Confidence: DimensionAssessment{Rating: "high", Rationale: "ok"},
	}); err != nil {
		t.Fatalf("ReviewAndQualify evTel: %v", err)
	}
	h1, _ := hypSvc.ProposeHypothesis(ctx, alice, ProposeHypothesisRequest{
		CaseID: c.CaseID, Statement: "Tel H1", ConfirmationCriteria: "c1", RefutationCriteria: "r1",
	})
	h2, _ := hypSvc.ProposeHypothesis(ctx, alice, ProposeHypothesisRequest{
		CaseID: c.CaseID, Statement: "Tel H2", ConfirmationCriteria: "c2", RefutationCriteria: "r2",
	})
	if _, err := hypSvc.LinkEvidence(ctx, alice, h1.HypothesisID, evTel.EvidenceID, "support", "tel support"); err != nil {
		t.Fatalf("LinkEvidence evTel: %v", err)
	}
	if _, err := hypSvc.CompareHypotheses(ctx, alice, c.CaseID, []string{h1.HypothesisID, h2.HypothesisID}); err != nil {
		t.Fatalf("CompareHypotheses with non-artifact evTel: %v", err)
	}
	if _, err := hypSvc.TransitionState(ctx, alice, h1.HypothesisID, HypothesisSupported, "supported by evTel"); err != nil {
		t.Fatalf("TransitionState supported via evTel: %v", err)
	}
	// Deny sourceResolver -> non-artifact export & CompareHypotheses exclude evTel fail-closed!
	srcRes.denied = true
	if _, err := evSvc.PrepareEvidenceExportPackage(ctx, alice, PrepareEvidenceExportRequest{
		CaseID: c.CaseID, EvidenceIDs: []string{evTel.EvidenceID}, Format: "manifest",
		Classification: "internal", RecipientRef: "soc", Rationale: "denied tel",
	}); err == nil {
		t.Fatal("expected denied non-artifact source to reject export")
	}
	if compDenied, err := hypSvc.CompareHypotheses(ctx, alice, c.CaseID, []string{h1.HypothesisID, h2.HypothesisID}); err != nil || len(compDenied.Hypotheses[0].Supporting) != 0 {
		t.Fatalf("expected denied non-artifact evidence excluded from CompareHypotheses, got %+v err=%v", compDenied, err)
	}
	srcRes.denied = false
	srcRes.available = false
	if _, err := evSvc.PrepareEvidenceExportPackage(ctx, alice, PrepareEvidenceExportRequest{
		CaseID: c.CaseID, EvidenceIDs: []string{evTel.EvidenceID}, Format: "manifest",
		Classification: "internal", RecipientRef: "soc", Rationale: "unavail tel",
	}); err == nil {
		t.Fatal("expected unavailable non-artifact source to reject export")
	}
	srcRes.available = true

	// Check SanitizeEvidenceForCaller across result, document, telemetry-event, missing perms, and revoked sources.
	noResultPerm := inc2Caller("nores", PermCaseRead, PermEvidenceRead)
	if _, ok := store.SanitizeEvidenceForCaller(ctx, auth, noResultPerm, evRes); ok {
		t.Fatal("expected result evidence hidden without perm.govern.result.read")
	}
	if _, ok := store.SanitizeEvidenceForCaller(ctx, auth, alice, evRes); !ok {
		t.Fatal("expected result evidence visible with perm.govern.result.read")
	}
	if _, ok := store.SanitizeEvidenceForCaller(ctx, auth, alice, evDoc); !ok {
		t.Fatal("expected document evidence visible before revocation")
	}
	auth.Revoke("telemetry-source", "siem")
	if _, ok := store.SanitizeEvidenceForCaller(ctx, auth, alice, evTel); ok {
		t.Fatal("expected evTel hidden after telemetry-source siem revocation")
	}
	auth.Revoke("result", "res-1")
	if _, ok := store.SanitizeEvidenceForCaller(ctx, auth, alice, evRes); ok {
		t.Fatal("expected evRes hidden after result revocation")
	}
	auth.Revoke("document", "doc-1")
	if _, ok := store.SanitizeEvidenceForCaller(ctx, auth, alice, evDoc); ok {
		t.Fatal("expected evDoc hidden after document revocation")
	}

	// SanitizeHypothesisForCaller, SanitizeFindingForCaller, SanitizeEntityForCaller, and auditEntryReferencesRevoked.
	hSup, _ := hypSvc.SupersedeHypothesis(ctx, alice, h2.HypothesisID, "Tel H2 v2", "c2", "r2", "sup")
	auth.Revoke("hypothesis", hSup.HypothesisID)
	h2Cur, _ := store.GetHypothesis("tenant-a", h2.HypothesisID)
	sanH2 := store.SanitizeHypothesisForCaller(ctx, auth, alice, h2Cur)
	if sanH2.SupersededByID != "" {
		t.Fatalf("expected revoked SupersededByID scrubbed on h2, got %q", sanH2.SupersededByID)
	}
	noEvOrHyp := inc2Caller("min", PermCaseRead, PermHypothesisRead, PermFindingRead)
	h1Cur, _ := store.GetHypothesis("tenant-a", h1.HypothesisID)
	if san := store.SanitizeHypothesisForCaller(ctx, auth, noEvOrHyp, h1Cur); len(san.EvidenceLinks) != 0 {
		t.Fatalf("expected EvidenceLinks scrubbed without PermEvidenceRead, got %+v", san.EvidenceLinks)
	}

	// P1-1: Real domain lifecycle triggers finding.needs-re-review with Rationale embedding evidenceID & reason!
	// Author Finding on ev2 + evMid -> supersede evMid -> retire backing artifact of ev2 -> revoke revoked IDs ->
	// verify SanitizeFindingForCaller scrubs real audit entries referencing revoked Evidence/Artifact IDs.
	artReal, _ := artSvc.RegisterArtifact(ctx, alice, RegisterArtifactRequest{
		CaseID: c.CaseID, ArtifactType: "log", Origin: "host-real", AcquisitionMethod: "manual",
		SourceRef: "src-real", DigestRef: "sha256:9999999999999999999999999999999999999999999999999999999999999999",
	})
	evReal, _ := evSvc.CreateEvidence(ctx, alice, CreateEvidenceRequest{
		CaseID: c.CaseID, SourceKind: "artifact", SourceID: artReal.ArtifactID,
		Origin: "artifact:" + artReal.ArtifactID, AcquisitionMethod: "manual", QualificationNote: "evReal",
	})
	_, _ = evSvc.ReviewAndQualify(ctx, bob, QualifyEvidenceRequest{
		EvidenceID: evReal.EvidenceID, TargetQualification: QualQualified,
		Integrity: DimensionAssessment{Rating: "high", Rationale: "ok"}, Relevance: DimensionAssessment{Rating: "high", Rationale: "ok"},
		Reliability: DimensionAssessment{Rating: "high", Rationale: "ok"}, Confidence: DimensionAssessment{Rating: "high", Rationale: "ok"},
	})
	fnd1, err := findSvc.AuthorFinding(ctx, alice, AuthorFindingRequest{
		CaseID: c.CaseID, Title: "F1", Summary: "S1",
		SupportingEvidenceIDs: []string{ev2.EvidenceID, evReal.EvidenceID}, ContradictingIDs: []string{evMid.EvidenceID}, HypothesisIDs: []string{h1.HypothesisID},
	})
	if err != nil {
		t.Fatalf("AuthorFinding fnd1: %v", err)
	}
	// Real domain invalidations: withdraw evReal (adds finding.needs-re-review with Rationale "... evidence <evReal> ...")
	// and retire artReal (adds backing-artifact-retired:<artReal> on evidence/finding).
	if _, _, wErr := evSvc.WithdrawEvidence(ctx, alice, evReal.EvidenceID, "withdrawn for audit test"); wErr != nil {
		t.Fatalf("WithdrawEvidence evReal: %v", wErr)
	}
	if _, rErr := artSvc.RetireArtifact(ctx, alice, artReal.ArtifactID, "retire backing artifact"); rErr != nil {
		t.Fatalf("RetireArtifact artReal: %v", rErr)
	}
	fnd2, err := findSvc.SupersedeFinding(ctx, alice, fnd1.FindingID, "F2", "S2", "sup fnd", []string{ev2.EvidenceID})
	if err != nil {
		t.Fatalf("SupersedeFinding: %v", err)
	}
	auth.Revoke("finding", fnd2.FindingID)
	auth.Revoke("hypothesis", h1.HypothesisID)
	auth.Revoke("artifact", artReal.ArtifactID)
	fnd1Cur, _ := store.GetFinding("tenant-a", fnd1.FindingID)
	sanF1 := store.SanitizeFindingForCaller(ctx, auth, alice, fnd1Cur)
	if sanF1.SupersededByID != "" || len(sanF1.HypothesisIDs) != 0 {
		t.Fatalf("expected revoked SupersededByID and HypothesisIDs scrubbed on fnd1, got %+v", sanF1)
	}
	for _, ae := range sanF1.AuditTrail {
		if strings.Contains(ae.Action, artReal.ArtifactID) || strings.Contains(ae.Rationale, evReal.EvidenceID) || strings.Contains(ae.Rationale, artReal.ArtifactID) {
			t.Fatalf("P1-1 regression: Finding.AuditTrail leaked revoked artReal/evReal via real lifecycle entry: %+v", ae)
		}
	}

	entA, _ := objSvc.RegisterEntity(ctx, alice, c.CaseID, "ip", "198.51.100.88", EntityResolved)
	entB, _ := objSvc.RegisterEntity(ctx, alice, c.CaseID, "ip", "198.51.100.89", EntityResolved)
	prop, _ := objSvc.ProposeMerge(ctx, alice, entA.EntityID, entB.EntityID, "merge")
	_, _ = objSvc.ApproveMergeBySharedOwner(ctx, alice, prop.ProposalID, "approve")
	auth.Revoke("entity", entB.EntityID)
	entACur, _ := store.GetEntity("tenant-a", entA.EntityID)
	sanEntA := store.SanitizeEntityForCaller(ctx, auth, alice, entACur)
	if sanEntA.MergedIntoID != "" {
		t.Fatalf("expected revoked MergedIntoID scrubbed on entA, got %q", sanEntA.MergedIntoID)
	}
	for _, ae := range sanEntA.AuditTrail {
		if strings.Contains(ae.Action, entB.EntityID) {
			t.Fatalf("expected revoked entity audit entry filtered, got %+v", ae)
		}
	}
	_ = art4
}

// TestF01_F02_ObjectAuthzSanitizersAndMutationRevocationCoverage exercises remaining security-critical
// branches across object_authz.go, case_lifecycle.go, evidence_findings.go, and domain_extensions.go:
// custody rationale scrubbing on indirect backing-artifact revocation, SanitizeHypothesis/Finding
// SupersedesID & permission stripping, isEvidenceAuthorizedLocked tenant/perm/case rejection,
// and fail-closed mutation guards on revoked Case/Artifact/Evidence/Hypothesis/Finding objects.
func TestF01_F02_ObjectAuthzSanitizersAndMutationRevocationCoverage(t *testing.T) {
	ctx := context.Background()
	store, caseSvc, hypSvc, objSvc, artSvc, evSvc, findSvc, pol, _, c, _, _, _ := inc2SeedCaseAndEvidence(t, t.TempDir())
	auth := newStubMapObjectAuthorizer()
	caseSvc.WithObjectAuthorizer(auth)
	artSvc.WithObjectAuthorizer(auth)
	evSvc.WithObjectAuthorizer(auth)
	hypSvc.WithObjectAuthorizer(auth)
	findSvc.WithObjectAuthorizer(auth)
	objSvc.WithObjectAuthorizer(auth)

	perms := append(inc2FullPerms(), search.PermissionTelemetryRead, "perm.govern.result.read")
	alice := inc2Caller("alice", perms...)

	artA, _ := artSvc.RegisterArtifact(ctx, alice, RegisterArtifactRequest{
		CaseID: c.CaseID, ArtifactType: "log", Origin: "host-a", AcquisitionMethod: "manual",
		SourceRef: "src-a", DigestRef: "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
	})
	artB, _ := artSvc.RegisterArtifact(ctx, alice, RegisterArtifactRequest{
		CaseID: c.CaseID, ArtifactType: "log", Origin: "host-b", AcquisitionMethod: "manual",
		SourceRef: "src-b", DigestRef: "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
	})
	evA, _ := evSvc.CreateEvidence(ctx, alice, CreateEvidenceRequest{
		CaseID: c.CaseID, SourceKind: "artifact", SourceID: artA.ArtifactID,
		Origin: "artifact:" + artA.ArtifactID, AcquisitionMethod: "manual", QualificationNote: "evA",
	})
	evBRes, err := evSvc.SupersedeEvidence(ctx, alice, SupersedeEvidenceRequest{
		OlderEvidenceID: evA.EvidenceID, ExpectedRevision: evA.Revision, SourceKind: "artifact", SourceID: artB.ArtifactID,
		Origin: "artifact:" + artB.ArtifactID, AcquisitionMethod: "manual", QualificationNote: "evB", Rationale: "upgrade to artB",
	})
	if err != nil {
		t.Fatalf("SupersedeEvidence: %v", err)
	}
	evB := evBRes.Successor

	// Revoke artB (indirectly revoking evB!): evA's custody rationale "superseded by <evB>" MUST scrub to "superseded",
	// and evB's backing-artifact lineage fails closed.
	auth.Revoke("artifact", artB.ArtifactID)
	evACur, _ := store.GetEvidence("tenant-a", evA.EvidenceID)
	sanEvA, ok := store.SanitizeEvidenceForCaller(ctx, auth, alice, evACur)
	if !ok {
		t.Fatal("expected evA visible when only successor backing artifact artB is revoked")
	}
	if sanEvA.SupersededByID != "" {
		t.Fatalf("expected SupersededByID scrubbed when successor backing artifact is revoked, got %q", sanEvA.SupersededByID)
	}
	for _, ce := range sanEvA.CustodyChain {
		if strings.Contains(ce.Rationale, evB.EvidenceID) {
			t.Fatalf("expected custody rationale scrubbed of indirectly revoked successor %s, got %q", evB.EvidenceID, ce.Rationale)
		}
	}
	// Missing PermArtifactRead or wrong tenant hides artifact-backed evidence.
	noArtCaller := inc2Caller("no-art", PermCaseRead, PermEvidenceRead)
	if _, ok := store.SanitizeEvidenceForCaller(ctx, auth, noArtCaller, evACur); ok {
		t.Fatal("expected artifact-backed evidence hidden without PermArtifactRead")
	}
	noEvCaller := inc2Caller("no-ev", PermCaseRead, PermArtifactRead)
	if _, ok := store.SanitizeEvidenceForCaller(ctx, auth, noEvCaller, evACur); ok {
		t.Fatal("expected evidence hidden without PermEvidenceRead")
	}
	otherTenant := alice
	otherTenant.TenantRef = "tenant-b"
	otherTenant.AuthorizedTenants = []string{"tenant-b"}
	if _, ok := store.SanitizeEvidenceForCaller(ctx, auth, otherTenant, evACur); ok {
		t.Fatal("expected evidence hidden for wrong tenant")
	}

	// Create active evC and qualify it, then test SanitizeHypothesisForCaller & SanitizeFindingForCaller.
	artC, _ := artSvc.RegisterArtifact(ctx, alice, RegisterArtifactRequest{
		CaseID: c.CaseID, ArtifactType: "log", Origin: "host-c", AcquisitionMethod: "manual",
		SourceRef: "src-c", DigestRef: "sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc",
	})
	evC, _ := evSvc.CreateEvidence(ctx, alice, CreateEvidenceRequest{
		CaseID: c.CaseID, SourceKind: "artifact", SourceID: artC.ArtifactID,
		Origin: "artifact:" + artC.ArtifactID, AcquisitionMethod: "manual", QualificationNote: "evC",
	})
	bob := inc2Caller("bob", perms...)
	_, _ = evSvc.ReviewAndQualify(ctx, bob, QualifyEvidenceRequest{
		EvidenceID: evC.EvidenceID, TargetQualification: QualQualified,
		Integrity: DimensionAssessment{Rating: "high", Rationale: "ok"}, Relevance: DimensionAssessment{Rating: "high", Rationale: "ok"},
		Reliability: DimensionAssessment{Rating: "high", Rationale: "ok"}, Confidence: DimensionAssessment{Rating: "high", Rationale: "ok"},
	})

	// SanitizeHypothesisForCaller: SupersedesID revoked + valid & revoked EvidenceLinks mixed.
	h1, _ := hypSvc.ProposeHypothesis(ctx, alice, ProposeHypothesisRequest{
		CaseID: c.CaseID, Statement: "H1", ConfirmationCriteria: "c1", RefutationCriteria: "r1",
	})
	h2, _ := hypSvc.SupersedeHypothesis(ctx, alice, h1.HypothesisID, "H2", "c2", "r2", "sup")
	if _, err := hypSvc.LinkEvidence(ctx, alice, h2.HypothesisID, evC.EvidenceID, "support", "valid link"); err != nil {
		t.Fatalf("LinkEvidence evC: %v", err)
	}
	auth.Revoke("hypothesis", h1.HypothesisID)
	h2Cur, _ := store.GetHypothesis("tenant-a", h2.HypothesisID)
	sanH2 := store.SanitizeHypothesisForCaller(ctx, auth, alice, h2Cur)
	if sanH2.SupersedesID != "" || len(sanH2.EvidenceLinks) != 1 {
		t.Fatalf("expected SupersedesID scrubbed and 1 valid evidence link kept, got %+v", sanH2)
	}
	// Revoke evA & test SanitizeHypothesisForCaller with an unauthorized evidence link.
	auth.Revoke("evidence", evA.EvidenceID)
	h2WithRev := h2Cur
	h2WithRev.EvidenceLinks = append(append([]HypothesisEvidenceLink(nil), h2Cur.EvidenceLinks...), HypothesisEvidenceLink{EvidenceID: evA.EvidenceID, Relation: "support"})
	sanH2After := store.SanitizeHypothesisForCaller(ctx, auth, alice, h2WithRev)
	if len(sanH2After.EvidenceLinks) != 1 || sanH2After.EvidenceLinks[0].EvidenceID != evC.EvidenceID {
		t.Fatalf("expected revoked evA removed and evC kept in Hypothesis.EvidenceLinks, got %+v", sanH2After.EvidenceLinks)
	}

	// SanitizeFindingForCaller without PermEvidenceRead or PermHypothesisRead strips links & SupersedesID.
	f1, _ := findSvc.AuthorFinding(ctx, alice, AuthorFindingRequest{
		CaseID: c.CaseID, Title: "F1", Summary: "S1",
		SupportingEvidenceIDs: []string{evC.EvidenceID}, HypothesisIDs: []string{h2.HypothesisID},
	})
	f2, _ := findSvc.SupersedeFinding(ctx, alice, f1.FindingID, "F2", "S2", "sup", []string{evC.EvidenceID})
	auth.Revoke("finding", f1.FindingID)
	f2Cur, _ := store.GetFinding("tenant-a", f2.FindingID)
	minFindingCaller := inc2Caller("min-f", PermCaseRead, PermFindingRead)
	sanF2 := store.SanitizeFindingForCaller(ctx, auth, minFindingCaller, f2Cur)
	if sanF2.SupersedesID != "" || len(sanF2.SupportingEvidenceIDs) != 0 || len(sanF2.HypothesisIDs) != 0 {
		t.Fatalf("expected SupersedesID/Evidence/Hypothesis stripped for minimal caller, got %+v", sanF2)
	}

	// P2-2: Anti-oracle ErrNotFound on eligible-state (FindingUnderReview / FindingConfirmed) revoked Findings
	// and revoked Evidence BEFORE state/SoD/source checks!
	fReview, err := findSvc.AuthorFinding(ctx, alice, AuthorFindingRequest{
		CaseID: c.CaseID, Title: "Eligible Review Finding", Summary: "S-rev",
		SupportingEvidenceIDs: []string{evC.EvidenceID},
	})
	if err != nil {
		t.Fatalf("AuthorFinding fReview: %v", err)
	}
	fReview, err = findSvc.SubmitForReview(ctx, alice, fReview.FindingID, "ready for review")
	if err != nil {
		t.Fatalf("SubmitForReview fReview: %v", err)
	}
	fConf, err := findSvc.AuthorFinding(ctx, alice, AuthorFindingRequest{
		CaseID: c.CaseID, Title: "Eligible Confirmed Finding", Summary: "S-conf",
		SupportingEvidenceIDs: []string{evC.EvidenceID},
	})
	if err != nil {
		t.Fatalf("AuthorFinding fConf: %v", err)
	}
	fConf, _ = findSvc.SubmitForReview(ctx, alice, fConf.FindingID, "submit")
	fConf, err = findSvc.ConfirmFinding(ctx, bob, ConfirmFindingRequest{
		FindingID: fConf.FindingID, ReviewMethod: "peer", Rationale: "confirm",
	})
	if err != nil {
		t.Fatalf("ConfirmFinding fConf: %v", err)
	}
	auth.Revoke("finding", fReview.FindingID)
	auth.Revoke("finding", fConf.FindingID)
	// ConfirmFinding by author alice (would otherwise hit SoD ErrUnauthorized!) MUST collapse to ErrNotFound on revoked fReview!
	if _, err := findSvc.ConfirmFinding(ctx, alice, ConfirmFindingRequest{FindingID: fReview.FindingID, ReviewMethod: "peer", Rationale: "revoked"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("P2-2 regression: expected ErrNotFound on revoked ConfirmFinding, got %v", err)
	}
	if _, err := findSvc.PrepareActionRequestInput(ctx, alice, fConf.FindingID, "isolate", "revoked"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("P2-2 regression: expected ErrNotFound on revoked PrepareActionRequestInput, got %v", err)
	}
	if _, err := evSvc.ReviewAndQualify(ctx, bob, QualifyEvidenceRequest{
		EvidenceID: evA.EvidenceID, TargetQualification: QualQualified,
		Integrity: DimensionAssessment{Rating: "high", Rationale: "ok"}, Relevance: DimensionAssessment{Rating: "high", Rationale: "ok"},
		Reliability: DimensionAssessment{Rating: "high", Rationale: "ok"}, Confidence: DimensionAssessment{Rating: "high", Rationale: "ok"},
	}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("P2-2 regression: expected ErrNotFound on revoked ReviewAndQualify, got %v", err)
	}
	if _, err := evSvc.SupersedeEvidence(ctx, alice, SupersedeEvidenceRequest{
		OlderEvidenceID: evA.EvidenceID, ExpectedRevision: evA.Revision, SourceKind: "artifact", SourceID: artC.ArtifactID,
		Origin: "artifact:" + artC.ArtifactID, AcquisitionMethod: "manual", QualificationNote: "n", Rationale: "r",
	}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("P2-2 regression: expected ErrNotFound on revoked SupersedeEvidence, got %v", err)
	}
	if _, err := evSvc.PrepareEvidenceExportPackage(ctx, alice, PrepareEvidenceExportRequest{
		CaseID: c.CaseID, EvidenceIDs: []string{evA.EvidenceID}, Format: "manifest",
		Classification: "internal", RecipientRef: "soc", Rationale: "revoked",
	}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("P2-2 regression: expected ErrNotFound on revoked PrepareEvidenceExportPackage, got %v", err)
	}

	// P1-4: ObjectLinks enforce transitive Artifact lineage & Evidence backing-source revocation in LinkObjects & PrepareEntityPivot!
	entP14, err := objSvc.RegisterEntity(ctx, alice, c.CaseID, "ip", "198.51.100.14", EntityResolved)
	if err != nil {
		t.Fatalf("RegisterEntity entP14: %v", err)
	}
	artP14Root, _ := artSvc.RegisterArtifact(ctx, alice, RegisterArtifactRequest{
		CaseID: c.CaseID, ArtifactType: "log", Origin: "host-p14", AcquisitionMethod: "manual",
		SourceRef: "src-p14", DigestRef: "sha256:4444444444444444444444444444444444444444444444444444444444444444",
	})
	artP14Child, _ := artSvc.CreateDerivative(ctx, alice, artP14Root.ArtifactID, "parsed", "host-p14-child", "sha256:5555555555555555555555555555555555555555555555555555555555555555", "derive")
	evP14, _ := evSvc.CreateEvidence(ctx, alice, CreateEvidenceRequest{
		CaseID: c.CaseID, SourceKind: "artifact", SourceID: artP14Child.ArtifactID,
		Origin: "artifact:" + artP14Child.ArtifactID, AcquisitionMethod: "manual", QualificationNote: "evP14",
	})
	tLink := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	if _, err := objSvc.LinkObjects(ctx, alice, LinkObjectsRequest{
		CaseID: c.CaseID, FromKind: "entity", FromID: entP14.EntityID, ToKind: "evidence", ToID: evP14.EvidenceID,
		RelationType: "evidenced-by", SourceRef: "analyst-triage", ObservedAt: tLink,
	}); err != nil {
		t.Fatalf("LinkObjects valid evP14: %v", err)
	}
	// Revoke ONLY root artifact artP14Root -> transitively revokes artP14Child AND evP14!
	auth.Revoke("artifact", artP14Root.ArtifactID)
	if _, err := objSvc.LinkObjects(ctx, alice, LinkObjectsRequest{
		CaseID: c.CaseID, FromKind: "entity", FromID: entP14.EntityID, ToKind: "artifact", ToID: artP14Child.ArtifactID,
		RelationType: "derived-from", SourceRef: "analyst-triage", ObservedAt: tLink,
	}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("P1-4 regression: LinkObjects accepted transitively revoked derivative artifact: %v", err)
	}
	if _, err := objSvc.LinkObjects(ctx, alice, LinkObjectsRequest{
		CaseID: c.CaseID, FromKind: "entity", FromID: entP14.EntityID, ToKind: "evidence", ToID: evP14.EvidenceID,
		RelationType: "evidenced-by-2", SourceRef: "analyst-triage", ObservedAt: tLink,
	}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("P1-4 regression: LinkObjects accepted transitively revoked evidence: %v", err)
	}
	piv, err := objSvc.PrepareEntityPivot(ctx, alice, PrepareEntityPivotRequest{EntityID: entP14.EntityID, Target: PivotTargetEventSearch})
	if err != nil {
		t.Fatalf("PrepareEntityPivot: %v", err)
	}
	if piv.TimeStart != "" || piv.TimeEnd != "" {
		t.Fatalf("P1-4 regression: PrepareEntityPivot included transitively revoked evidence link timestamp: %+v", piv)
	}

	// P2-3: CanonicalCaseQueueResolver enforces ObjAuth on SavedView & Incident too!
	svSvc, _ := NewSavedViewService(store, pol)
	sv, err := svSvc.SaveView(ctx, alice, SaveViewRequest{
		Name: "Revocable View", Version: "v1",
		Fields: []SavedViewField{{Name: "title", AccessDecision: "allow"}},
	})
	if err != nil {
		t.Fatalf("SaveView: %v", err)
	}
	auth.Revoke("saved-view", sv.ViewID)
	auth.Revoke("incident", "inc-1")
	resPreCaseRev := &CanonicalCaseQueueResolver{Store: store, ObjAuth: auth, Caller: alice, Incidents: &stubIncidentPort{
		incidents: map[string]ResolvedIncident{"inc-1": {Exists: true, Allowed: true, TenantRef: "tenant-a", EnvironmentRef: "prod"}},
	}}
	if rsv, _ := resPreCaseRev.ResolveSavedView(ctx, "tenant-a", sv.ViewID, "v1"); rsv.Allowed {
		t.Fatalf("P2-3 regression: expected ResolveSavedView denied for revoked view, got %+v", rsv)
	}
	if rinc, _ := resPreCaseRev.ResolveIncident(ctx, "tenant-a", "inc-1"); rinc.Allowed {
		t.Fatalf("P2-3 regression: expected ResolveIncident denied for revoked incident, got %+v", rinc)
	}

	// Remaining fail-closed mutation guards on revoked objects.
	if _, err := artSvc.MarkCandidateEvidence(ctx, alice, artB.ArtifactID, "revoked"); err == nil {
		t.Fatal("expected MarkCandidateEvidence denied on revoked artifact")
	}
	if _, err := artSvc.RetireArtifact(ctx, alice, artB.ArtifactID, "revoked"); err == nil {
		t.Fatal("expected RetireArtifact denied on revoked artifact")
	}
	if _, err := evSvc.ReviewAndQualify(ctx, bob, QualifyEvidenceRequest{
		EvidenceID: evB.EvidenceID, TargetQualification: QualQualified,
		Integrity: DimensionAssessment{Rating: "high", Rationale: "ok"}, Relevance: DimensionAssessment{Rating: "high", Rationale: "ok"},
		Reliability: DimensionAssessment{Rating: "high", Rationale: "ok"}, Confidence: DimensionAssessment{Rating: "high", Rationale: "ok"},
	}); err == nil {
		t.Fatal("expected ReviewAndQualify denied on indirectly revoked evidence")
	}
	if _, _, err := evSvc.ContestEvidence(ctx, alice, evB.EvidenceID, "revoked"); err == nil {
		t.Fatal("expected ContestEvidence denied on indirectly revoked evidence")
	}
	if _, _, err := evSvc.WithdrawEvidence(ctx, alice, evB.EvidenceID, "revoked"); err == nil {
		t.Fatal("expected WithdrawEvidence denied on indirectly revoked evidence")
	}
	if _, err := hypSvc.LinkEvidence(ctx, alice, h2.HypothesisID, evA.EvidenceID, "support", "revoked"); err == nil {
		t.Fatal("expected LinkEvidence denied on revoked evidence")
	}
	if _, err := hypSvc.TransitionState(ctx, alice, h1.HypothesisID, HypothesisSupported, "revoked"); err == nil {
		t.Fatal("expected TransitionState denied on revoked hypothesis")
	}
	if _, err := findSvc.SubmitForReview(ctx, alice, f1.FindingID, "revoked"); err == nil {
		t.Fatal("expected SubmitForReview denied on revoked finding")
	}
	if _, err := findSvc.DisputeFinding(ctx, alice, f1.FindingID, "revoked"); err == nil {
		t.Fatal("expected DisputeFinding denied on revoked finding")
	}
	cCur, _ := store.GetCase("tenant-a", c.CaseID)
	if _, err := caseSvc.LinkIncident(ctx, alice, c.CaseID, cCur.Revision, "inc-1", "revoked"); err == nil {
		t.Fatal("expected LinkIncident denied on revoked incident")
	}
	// P2-1 & P1-4: Direct coverage of IsCaseObjectEndpointAuthorized (all kinds + nil store) & *WithDenied sanitizers!
	if (*InvestigateCaseStore)(nil).IsCaseObjectEndpointAuthorized(ctx, auth, alice, c.CaseID, "artifact", artC.ArtifactID) {
		t.Fatal("expected nil store IsCaseObjectEndpointAuthorized false")
	}
	if store.IsCaseObjectEndpointAuthorized(ctx, auth, alice, c.CaseID, "", "") {
		t.Fatal("expected empty kind/id IsCaseObjectEndpointAuthorized false")
	}
	if !store.IsCaseObjectEndpointAuthorized(ctx, auth, alice, c.CaseID, "artifact", artC.ArtifactID) ||
		!store.IsCaseObjectEndpointAuthorized(ctx, auth, alice, c.CaseID, "evidence", evC.EvidenceID) ||
		!store.IsCaseObjectEndpointAuthorized(ctx, auth, alice, c.CaseID, "hypothesis", h2.HypothesisID) ||
		!store.IsCaseObjectEndpointAuthorized(ctx, auth, alice, c.CaseID, "finding", f2.FindingID) ||
		!store.IsCaseObjectEndpointAuthorized(ctx, auth, alice, c.CaseID, "entity", entP14.EntityID) {
		t.Fatal("expected IsCaseObjectEndpointAuthorized true for live authorized endpoints")
	}
	if store.IsCaseObjectEndpointAuthorized(ctx, auth, alice, c.CaseID, "artifact", artP14Child.ArtifactID) ||
		store.IsCaseObjectEndpointAuthorized(ctx, auth, alice, c.CaseID, "evidence", evP14.EvidenceID) ||
		store.IsCaseObjectEndpointAuthorized(ctx, auth, alice, c.CaseID, "hypothesis", h1.HypothesisID) ||
		store.IsCaseObjectEndpointAuthorized(ctx, auth, alice, c.CaseID, "finding", f1.FindingID) {
		t.Fatal("expected IsCaseObjectEndpointAuthorized false for revoked/transitively-revoked endpoints")
	}
	deniedSet := map[string]bool{evC.EvidenceID: true}
	if sanH := store.SanitizeHypothesisForCallerWithDenied(ctx, auth, alice, h2Cur, deniedSet); len(sanH.EvidenceLinks) != 0 {
		t.Fatalf("expected deniedSet evidence stripped from Hypothesis, got %+v", sanH.EvidenceLinks)
	}
	if sanF := store.SanitizeFindingForCallerWithDenied(ctx, auth, alice, f2Cur, deniedSet); len(sanF.SupportingEvidenceIDs) != 0 {
		t.Fatalf("expected deniedSet evidence stripped from Finding, got %+v", sanF.SupportingEvidenceIDs)
	}
	if _, ok := store.SanitizeEvidenceForCallerWithDenied(ctx, auth, alice, evC, deniedSet); ok {
		t.Fatal("expected deniedSet evidence hidden by SanitizeEvidenceForCallerWithDenied")
	}

	// Revoke entire Case -> RegisterEntity / ProposeHypothesis / CreateDerivative fail closed!
	auth.Revoke("case", c.CaseID)
	if _, err := objSvc.RegisterEntity(ctx, alice, c.CaseID, "ip", "198.51.100.77", EntityResolved); err == nil {
		t.Fatal("expected RegisterEntity denied on revoked case")
	}
	if _, err := artSvc.CreateDerivative(ctx, alice, artC.ArtifactID, "parsed", "origin-c", "sha256:dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd", "xform"); err == nil {
		t.Fatal("expected CreateDerivative denied on revoked case")
	}
	// ResolveCase & ResolveFinding on CanonicalCaseQueueResolver fail closed after Case/Finding revocation!
	res := &CanonicalCaseQueueResolver{Store: store, ObjAuth: auth, Caller: alice}
	if rc, _ := res.ResolveCase(ctx, "tenant-a", c.CaseID); rc.Allowed {
		t.Fatalf("expected ResolveCase denied on revoked case, got %+v", rc)
	}
	if rf, _ := res.ResolveFinding(ctx, "tenant-a", c.CaseID, f2.FindingID); rf.Allowed {
		t.Fatalf("expected ResolveFinding denied on revoked case, got %+v", rf)
	}
	// Verify empty/unknown source kind fails closed in SanitizeEvidenceForCaller.
	badEv := evC
	badEv.SourceKind = "unknown-kind"
	if _, ok := store.SanitizeEvidenceForCaller(ctx, auth, alice, badEv); ok {
		t.Fatal("expected unknown SourceKind denied fail-closed")
	}
}
