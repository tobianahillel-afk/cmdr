package investigationtimeline

import (
	"context"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

type lot5TimelinePolicy struct{}

func (lot5TimelinePolicy) CheckClass2Authority(_ context.Context, _ TimelineClass2Request) (bool, string, error) {
	return true, "ok", nil
}

type lot5CaseAuth struct{}

func (lot5CaseAuth) ListCasesForScope(_ context.Context, _, _ string) ([]string, error) {
	return []string{"case-lot5"}, nil
}

func (lot5CaseAuth) AuthorizeCaseRead(_ context.Context, _ PrincipalIdentity, caseID string) (string, error) {
	if caseID == "case-lot5" {
		return "allow", nil
	}
	return "deny", nil
}

type lot5SourceAuth struct {
	missing map[string]bool
	denied  map[string]bool
}

func (a *lot5SourceAuth) ResolveSourceIdentity(_ context.Context, tenantRef, envRef, caseID, sourceRef string) (SourceOwnerIdentity, error) {
	return SourceOwnerIdentity{
		Reference: sourceRef, Kind: "telemetry-event", ObjectID: sourceRef,
		Tenant: tenantRef, Environment: envRef, CaseID: caseID,
	}, nil
}

func (a *lot5SourceAuth) AuthorizeSourceRead(_ context.Context, _ PrincipalIdentity, identity SourceOwnerIdentity, _ string) (string, error) {
	if a.missing[identity.ObjectID] || a.missing[identity.Reference] {
		return "missing", nil
	}
	if a.denied[identity.ObjectID] || a.denied[identity.Reference] {
		return "deny", nil
	}
	return "allow", nil
}

// TestLot5TimelineRemediationINVC09 verifies:
//   - Observed vs inferred entries are distinguished in ComparePeriods & AnalyzeTemporalGaps.
//   - True temporal gaps are marked "true-temporal-gap" ONLY when the timeline is complete and both
//     bounds are observed.
//   - Unauthorized, unavailable, uncertain-temporality, and omitted entries are explicitly counted
//     and surfaced via LimitationMarkers (WITHOUT leaking unauthorized entry IDs!), causing
//     ComparePeriods, AnalyzeTemporalGaps, PrepareReplayContext, and PrepareReportExportContext to
//     mark the analysis partial/incomplete rather than complete / ready-for-review.
func TestLot5TimelineRemediationINVC09(t *testing.T) {
	ctx := context.Background()
	store, err := NewFileTimelineEntryStore(filepath.Join(t.TempDir(), "tl-lot5.json"))
	if err != nil {
		t.Fatal(err)
	}
	srcAuth := &lot5SourceAuth{
		missing: make(map[string]bool),
		denied:  make(map[string]bool),
	}
	svc, err := NewTimelineMutationService(store, lot5TimelinePolicy{}, lot5CaseAuth{}, srcAuth)
	if err != nil {
		t.Fatal(err)
	}
	principal := PrincipalIdentity{
		ActorRef: "analyst-1", TenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"},
		EnvironmentRef: "prod", AuthorizedEnvironments: []string{"prod"},
		Permissions: []string{
			caseReadPermission, timelineReadPermission, PermTimelineManage, PermReportManage,
			"perm.shared-capabilities.telemetry-event.read",
		},
		CorrelationID: "corr-tl-lot5",
	}

	base := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	eObs1, err := svc.CreateEntry(ctx, principal, CreateTimelineEntryRequest{
		CaseID: "case-lot5", Kind: "observed", SourceTime: base.Format(time.RFC3339), Timezone: "Z",
		SourceRef: "event:edr@e1", Provenance: "edr", Rationale: "first observed",
	})
	if err != nil {
		t.Fatal(err)
	}
	eObs2, err := svc.CreateEntry(ctx, principal, CreateTimelineEntryRequest{
		CaseID: "case-lot5", Kind: "observed", SourceTime: base.Add(2 * time.Hour).Format(time.RFC3339), Timezone: "Z",
		SourceRef: "event:edr@e2", Provenance: "edr", Rationale: "second observed",
	})
	if err != nil {
		t.Fatal(err)
	}

	// Clean complete observed-only timeline -> TrueTemporalGap == true, Complete == true!
	cleanRep, err := svc.AnalyzeTemporalGaps(ctx, principal, "case-lot5", 30*time.Minute)
	if err != nil || !cleanRep.Complete || cleanRep.AnalysisStatus != "complete" || len(cleanRep.Gaps) != 1 ||
		!cleanRep.Gaps[0].TrueTemporalGap || cleanRep.Gaps[0].Classification != "true-temporal-gap" ||
		cleanRep.Gaps[0].FromKind != "observed" || cleanRep.Gaps[0].ToKind != "observed" ||
		cleanRep.ObservedCount != 2 || cleanRep.InferredCount != 0 {
		t.Fatalf("clean observed gap analysis failed: %+v err=%v", cleanRep, err)
	}
	cleanReplay, err := svc.PrepareReplayContext(ctx, principal, "case-lot5")
	if err != nil || cleanReplay.State != "ready-for-review" {
		t.Fatalf("clean replay should be ready-for-review: %+v err=%v", cleanReplay, err)
	}

	// Add an inferred entry, an uncertain-temporality entry, an unauthorized-source entry, and an unavailable-source entry!
	_, err = svc.CreateEntry(ctx, principal, CreateTimelineEntryRequest{
		CaseID: "case-lot5", Kind: "inferred", SourceTime: base.Add(3 * time.Hour).Format(time.RFC3339), Timezone: "Z",
		SourceRef: "event:edr@e3", Provenance: "analyst-inference", Rationale: "inferred pivot",
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = svc.CreateEntry(ctx, principal, CreateTimelineEntryRequest{
		CaseID: "case-lot5", Kind: "observed", SourceTime: "2026-12-21T11:00:00", Timezone: "unknown",
		SourceRef: "event:edr@e-unc", Provenance: "uncalibrated-host", Rationale: "uncertain timezone",
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = svc.CreateEntry(ctx, principal, CreateTimelineEntryRequest{
		CaseID: "case-lot5", Kind: "observed", SourceTime: base.Add(45 * time.Minute).Format(time.RFC3339), Timezone: "Z",
		SourceRef: "event:edr@e-unauth", Provenance: "restricted-edr", Rationale: "later revoked",
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = svc.CreateEntry(ctx, principal, CreateTimelineEntryRequest{
		CaseID: "case-lot5", Kind: "observed", SourceTime: base.Add(90 * time.Minute).Format(time.RFC3339), Timezone: "Z",
		SourceRef: "event:edr@e-unavail", Provenance: "offline-edr", Rationale: "later unavailable",
	})
	if err != nil {
		t.Fatal(err)
	}
	// Supersede eObs1 so we also have an omitted superseded entry!
	if _, err := svc.CorrectEntry(ctx, principal, CorrectTimelineEntryRequest{
		PredecessorID: eObs1.Entry.ID, Kind: "observed",
		SourceTime: base.Add(1 * time.Minute).Format(time.RFC3339), Timezone: "Z",
		Provenance: "edr-corrected", Reason: "ntp drift fix",
	}); err != nil {
		t.Fatal(err)
	}
	_ = eObs2

	// Now revoke e-unauth and make e-unavail unavailable!
	srcAuth.denied["event:edr@e-unauth"] = true
	srcAuth.missing["event:edr@e-unavail"] = true

	rep, err := svc.AnalyzeTemporalGaps(ctx, principal, "case-lot5", 30*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Complete || rep.AnalysisStatus != "incomplete" ||
		rep.ObservedCount != 2 || rep.InferredCount != 1 ||
		rep.UnauthorizedCount != 1 || rep.UnavailableCount != 1 ||
		rep.UncertainCount != 1 || rep.OmittedCount != 1 {
		t.Fatalf("INV-C09 gap analysis diagnostics mismatch: %+v", rep)
	}
	for _, wantMarker := range []string{"unauthorized", "unavailable", "uncertain-temporality", "omitted", "partial"} {
		if !slices.Contains(rep.LimitationMarkers, wantMarker) {
			t.Fatalf("INV-C09 missing marker %q in %v", wantMarker, rep.LimitationMarkers)
		}
	}
	for _, g := range rep.Gaps {
		if g.TrueTemporalGap || g.Classification != "incomplete-window-gap" {
			t.Fatalf("INV-C09: gap with hidden/uncertain entries MUST NOT be marked true-temporal-gap: %+v", g)
		}
	}

	comp, err := svc.ComparePeriods(ctx, principal, "case-lot5", base, base.Add(90*time.Minute), base.Add(90*time.Minute), base.Add(4*time.Hour))
	if err != nil || comp.Complete || comp.AnalysisStatus != "incomplete" ||
		comp.PeriodAObservedCount != 1 || comp.PeriodBObservedCount != 1 || comp.PeriodBInferredCount != 1 ||
		comp.UnauthorizedCount != 1 || comp.UnavailableCount != 1 || comp.UncertainCount != 1 || comp.OmittedCount != 1 {
		t.Fatalf("INV-C09 ComparePeriods diagnostics mismatch: %+v err=%v", comp, err)
	}

	replay, err := svc.PrepareReplayContext(ctx, principal, "case-lot5")
	if err != nil || replay.State != "partial" || replay.UnauthorizedCount != 1 || replay.UnavailableCount != 1 {
		t.Fatalf("INV-C09 PrepareReplayContext must report partial with counts: %+v err=%v", replay, err)
	}
	report, err := svc.PrepareReportExportContext(ctx, principal, "case-lot5")
	if err != nil || report.State != "incomplete" || report.FilteredOmissions != 2 || report.UnauthorizedCount != 1 || report.UnavailableCount != 1 {
		t.Fatalf("INV-C09 PrepareReportExportContext must report incomplete with counts: %+v err=%v", report, err)
	}
}
