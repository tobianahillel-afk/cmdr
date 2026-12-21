package studiocatalog

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

type stubRuntimeHealthAuthority struct {
	authorized bool
	source     string
	evidence   string
	ttl        time.Duration
	reason     string
	err        error
}

func (s stubRuntimeHealthAuthority) VerifyRuntimeHealthReport(_ context.Context, _ RuntimeHealthVerificationRequest) (RuntimeHealthVerificationResult, error) {
	if s.err != nil {
		return RuntimeHealthVerificationResult{}, s.err
	}
	return RuntimeHealthVerificationResult{
		Authorized:          s.authorized,
		AuthoritativeSource: s.source,
		EvidenceRef:         s.evidence,
		FreshnessTTL:        s.ttl,
		Reason:              s.reason,
	}, nil
}

func TestREM03_AuditD_ExactMetadataAndToolAuditDiffs(t *testing.T) {
	ctx := context.Background()

	t.Run("1_UpdateDraftMetadata_CapturesExactPreMutationDiffAndCorrelationID", func(t *testing.T) {
		store := NewInMemoryStore()
		svc := NewCatalogService(store)
		auth := adminAuth("tenant-alpha")

		draft := createTestAsset("tenant-alpha", "audit-draft-1", "orig-name", AssetKindSkill, LifecycleStateDraft)
		draft.DisplayName = "Original Display"
		draft.Description = "Original description"
		draft.Tags = []string{"alpha", "beta"}
		draft.RiskClassification = RiskClassificationLow
		draft.DeliveryMode = DeliveryModePlanned
		draft.ExecutionClass = "read-only"
		draft.IsAIPowered = false
		draft.HasNonAIFallback = false
		_, _ = store.Create(ctx, draft)

		ai := true
		fb := true
		resp, err := svc.UpdateDraftMetadata(ctx, auth, UpdateDraftMetadataRequest{
			TenantRef:          "tenant-alpha",
			AssetID:            "audit-draft-1",
			DisplayName:        "Updated Display",
			Description:        "Updated desc with token=topsecret999 and Bearer eyJhbGciOiJIUzI1NiJ9.payload.sig",
			Tags:               []string{"alpha", "gamma"},
			RiskClassification: RiskClassificationHigh,
			DeliveryMode:       DeliveryModePreview,
			ExecutionClass:     "assisted",
			IsAIPowered:        &ai,
			HasNonAIFallback:   &fb,
			Reason:             "Rotate api_key=sk-1234567890abcdef and password=supersecret\ninjected",
			CorrelationID:      "corr-audit-d-001",
		})
		if err != nil {
			t.Fatalf("UpdateDraftMetadata failed: %v", err)
		}
		if len(resp.Asset.AuditTrail) != 1 {
			t.Fatalf("expected 1 audit record, got %d", len(resp.Asset.AuditTrail))
		}
		rec := resp.Asset.AuditTrail[0]
		if rec.OldMetadata == "draft-prior" || strings.Contains(rec.OldMetadata, "draft-prior") {
			t.Fatalf("AUDIT-D regression: placeholder 'draft-prior' must never appear in OldMetadata: %q", rec.OldMetadata)
		}
		for _, wantOld := range []string{
			`"display_name":"Original Display"`,
			`"risk_classification":"low"`,
			`"delivery_mode":"planned"`,
			`"tags":["alpha","beta"]`,
			`"is_ai_powered":false`,
			`"has_non_ai_fallback":false`,
		} {
			if !strings.Contains(rec.OldMetadata, wantOld) {
				t.Fatalf("OldMetadata missing pre-mutation value %q: got %q", wantOld, rec.OldMetadata)
			}
		}
		for _, wantNew := range []string{
			`"display_name":"Updated Display"`,
			`"risk_classification":"high"`,
			`"delivery_mode":"preview"`,
			`"tags":["alpha","gamma"]`,
			`"is_ai_powered":true`,
			`"has_non_ai_fallback":true`,
		} {
			if !strings.Contains(rec.NewMetadata, wantNew) {
				t.Fatalf("NewMetadata missing post-mutation value %q: got %q", wantNew, rec.NewMetadata)
			}
		}
		if rec.CorrelationID != "corr-audit-d-001" {
			t.Fatalf("expected CorrelationID 'corr-audit-d-001', got %q", rec.CorrelationID)
		}
		if resp.Asset.Provenance.UpdatedBy != "usr-admin" || resp.Asset.Provenance.UpdatedAt.IsZero() {
			t.Fatalf("Provenance.UpdatedBy/UpdatedAt not updated: %+v", resp.Asset.Provenance)
		}
		// Verify zero raw secrets leaked into audit fields
		for _, forbidden := range []string{"topsecret999", "eyJhbGciOiJIUzI1NiJ9", "sk-1234567890abcdef", "supersecret", "\n"} {
			if strings.Contains(rec.NewMetadata, forbidden) || strings.Contains(rec.Reason, forbidden) {
				t.Fatalf("SECRET/CONTROL LEAK in audit record (%q): reason=%q new=%q", forbidden, rec.Reason, rec.NewMetadata)
			}
		}
		if !strings.Contains(rec.NewMetadata, "[REDACTED]") || !strings.Contains(rec.Reason, "[REDACTED]") {
			t.Fatalf("expected [REDACTED] marker in scrubbed audit fields: reason=%q new=%q", rec.Reason, rec.NewMetadata)
		}

		// No-op draft update records explicit no_field_change instead of draft-prior
		respNoop, err := svc.UpdateDraftMetadata(ctx, auth, UpdateDraftMetadataRequest{
			TenantRef: "tenant-alpha", AssetID: "audit-draft-1", CorrelationID: "corr-noop",
		})
		if err != nil {
			t.Fatalf("no-op UpdateDraftMetadata failed: %v", err)
		}
		lastNoop := respNoop.Asset.AuditTrail[len(respNoop.Asset.AuditTrail)-1]
		if lastNoop.OldMetadata != `{"changed":false}` || lastNoop.NewMetadata != `{"changed":false}` {
			t.Fatalf("expected structured no-op JSON diff on no-op update, got old=%q new=%q", lastNoop.OldMetadata, lastNoop.NewMetadata)
		}
	})

	t.Run("2_RecordSupersession_CapturesTruePreMutationStateAndCorrelationID", func(t *testing.T) {
		store := NewInMemoryStore()
		svc := NewCatalogService(store)
		auth := adminAuth("tenant-alpha")

		v1 := createTestAsset("tenant-alpha", "sup-audit-v1", "v1", AssetKindSkill, LifecycleStatePublished)
		v1.Version.SemVer = "1.0.0"
		v2 := createTestAsset("tenant-alpha", "sup-audit-v2", "v2", AssetKindSkill, LifecycleStatePublished)
		v2.Version.SemVer = "2.0.0"
		_, _ = store.Create(ctx, v1)
		_, _ = store.Create(ctx, v2)

		_, err := svc.RecordSupersession(ctx, auth, RecordSupersessionRequest{
			TenantRef:     "tenant-alpha",
			OlderAssetID:  "sup-audit-v1",
			NewerAssetID:  "sup-audit-v2",
			Reason:        "Upgrade with Bearer secret_jwt_token_value",
			CorrelationID: "corr-sup-audit-01",
		})
		if err != nil {
			t.Fatalf("RecordSupersession failed: %v", err)
		}

		gotV1, _ := store.Get(ctx, "tenant-alpha", "sup-audit-v1")
		gotV2, _ := store.Get(ctx, "tenant-alpha", "sup-audit-v2")
		rec1 := gotV1.AuditTrail[len(gotV1.AuditTrail)-1]
		rec2 := gotV2.AuditTrail[len(gotV2.AuditTrail)-1]

		// Pre-mutation OldMetadata MUST NOT contain post-mutation "superseded_by=sup-audit-v2" or "supersedes=sup-audit-v1"!
		if strings.Contains(rec1.OldMetadata, "sup-audit-v2") {
			t.Fatalf("AUDIT-D regression: older asset OldMetadata captured post-mutation state: %q", rec1.OldMetadata)
		}
		if !strings.Contains(rec1.OldMetadata, `"is_superseded":false`) || !strings.Contains(rec1.OldMetadata, `"lifecycle":"published"`) {
			t.Fatalf("older asset OldMetadata missing pre-mutation state: %q", rec1.OldMetadata)
		}
		if !strings.Contains(rec1.NewMetadata, `"superseded_by":"sup-audit-v2"`) || rec1.CorrelationID != "corr-sup-audit-01" {
			t.Fatalf("older asset NewMetadata/CorrelationID invalid: %+v", rec1)
		}
		if strings.Contains(rec2.OldMetadata, "sup-audit-v1") || rec2.OldMetadata != `{"supersedes":""}` {
			t.Fatalf("AUDIT-D regression: newer asset OldMetadata captured post-mutation state: %q", rec2.OldMetadata)
		}
		if rec2.NewMetadata != `{"supersedes":"sup-audit-v1"}` || rec2.CorrelationID != "corr-sup-audit-01" {
			t.Fatalf("newer asset NewMetadata/CorrelationID invalid: %+v", rec2)
		}
		if strings.Contains(rec1.Reason, "secret_jwt_token_value") || !strings.Contains(rec1.Reason, "[REDACTED]") {
			t.Fatalf("secret leaked in supersession audit reason: %q", rec1.Reason)
		}
		if gotV1.Provenance.UpdatedBy != "usr-admin" || gotV2.Provenance.UpdatedBy != "usr-admin" {
			t.Fatalf("Provenance.UpdatedBy not updated on supersession")
		}
	})

	t.Run("3_NoFabricatedActorAndFailedMutationsProduceZeroSuccessAudit", func(t *testing.T) {
		toolStore := NewInMemoryToolStore()
		toolSvc := NewDefaultToolService(toolStore)

		blankPrincipalAuth := AuthContext{
			PrincipalID:            "",
			TenantID:               "tenant-alpha",
			EnvironmentID:          "env-dev",
			AuthorizedEnvironments: []string{"env-dev"},
			Permissions:            map[string]bool{PermStudioArtifactManage: true, PermStudioLibraryRead: true},
		}
		created, err := toolSvc.CreateDraftTool(ctx, &blankPrincipalAuth, &CreateDraftToolRequest{
			TenantRef:           "tenant-alpha",
			ID:                  "tool-blank-actor",
			Name:                "No Fake Actor",
			Purpose:             "Verify blank principal does not fabricate automation-designer",
			SupportedOperations: []string{"lookup"},
			Reason:              "seed with ghp_1234567890abcdef",
		})
		if err != nil {
			t.Fatalf("CreateDraftTool failed: %v", err)
		}
		if created.AuditTrail[0].Actor != "unknown" || created.AuditTrail[0].Actor == "automation-designer" {
			t.Fatalf("AUDIT-D regression: fabricated actor %q instead of 'unknown'", created.AuditTrail[0].Actor)
		}
		if created.AuditTrail[0].CorrelationID == "" {
			t.Fatal("CreateDraftTool audit entry missing CorrelationID")
		}
		if strings.Contains(created.AuditTrail[0].Reason, "ghp_1234567890abcdef") {
			t.Fatalf("secret leaked in CreateDraftTool audit reason: %q", created.AuditTrail[0].Reason)
		}

		// Failed UpdateDraftTool (forbidden state 'published') MUST produce zero new audit entries
		if _, err := toolSvc.UpdateDraftTool(ctx, &blankPrincipalAuth, &UpdateDraftToolRequest{
			TenantRef:       "tenant-alpha",
			ToolID:          "tool-blank-actor",
			FunctionalState: "published",
		}); err == nil {
			t.Fatal("expected forbidden state transition to fail")
		}
		afterFail, _ := toolStore.Get(ctx, "tenant-alpha", "tool-blank-actor")
		if len(afterFail.AuditTrail) != 1 {
			t.Fatalf("failed UpdateDraftTool produced spurious audit entry: %+v", afterFail.AuditTrail)
		}

		// Failed UpdateDraftMetadata on published asset produces zero audit entries
		catStore := NewInMemoryStore()
		catSvc := NewCatalogService(catStore)
		pub := createTestAsset("tenant-alpha", "pub-no-audit", "pub", AssetKindSkill, LifecycleStatePublished)
		_, _ = catStore.Create(ctx, pub)
		if _, err := catSvc.UpdateDraftMetadata(ctx, adminAuth("tenant-alpha"), UpdateDraftMetadataRequest{
			TenantRef: "tenant-alpha", AssetID: "pub-no-audit", DisplayName: "Tamper",
		}); err == nil {
			t.Fatal("expected UpdateDraftMetadata on published asset to fail")
		}
		pubAfter, _ := catStore.Get(ctx, "tenant-alpha", "pub-no-audit")
		if len(pubAfter.AuditTrail) != 0 {
			t.Fatalf("failed UpdateDraftMetadata wrote fake audit entry: %+v", pubAfter.AuditTrail)
		}
	})
}

func TestREM04_AuditE_RuntimeAvailabilityAuthoritySeparation(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()

	authorAuth := NewAuthContext("author-1", "tenant-alpha", []string{"tenant-alpha"}, PermStudioLibraryRead, PermStudioArtifactManage).WithEnvironment("env-prod", "env-prod")
	healthReporterAuth := NewAuthContext("runtime-probe-svc", "tenant-alpha", []string{"tenant-alpha"}, PermStudioLibraryRead).WithEnvironment("env-prod", "env-prod")
	healthCtx := WithAuthenticatedRuntimeHealthReporter(ctx, AuthenticatedRuntimeHealthReporter{
		ReporterID: "runtime-probe-svc", TenantID: "tenant-alpha", EnvironmentID: "env-prod",
	})

	t.Run("1_AuthoringPermissionAloneCannotUpdateRuntimeAvailability", func(t *testing.T) {
		store := NewInMemoryToolStore()
		svc := NewDefaultToolService(store).WithRuntimeHealthAuthority(stubRuntimeHealthAuthority{
			authorized: true, source: "cap-std-015-health", evidence: "probe-01",
		})
		if _, err := svc.CreateDraftTool(ctx, &authorAuth, &CreateDraftToolRequest{
			TenantRef: "tenant-alpha", ID: "tool-auth-sep", Name: "Auth Sep", Purpose: "Test authority separation",
			SupportedOperations: []string{"ping"},
		}); err != nil {
			t.Fatalf("CreateDraftTool failed: %v", err)
		}

		// Tool author (PermStudioArtifactManage WITHOUT PermStudioRuntimeHealthReport) MUST get 403!
		err := svc.SetRuntimeAvailability(ctx, &authorAuth, "tenant-alpha", "tool-auth-sep", RuntimeAvailabilityStatus{
			IsAvailable: true, HealthStatus: "available", CheckedAt: now,
			AuthoritativeSource: "self-claimed", EvidenceRef: "fake",
		})
		assertStatusCode(t, "authoring perm cannot set runtime availability", err, 403, ErrorCodePermissionDenied)
	})

	t.Run("2_DraftAuthoringCannotSelfAttestProviderAvailability", func(t *testing.T) {
		store := NewInMemoryToolStore()
		svc := NewDefaultToolService(store)
		_, err := svc.CreateDraftTool(ctx, &authorAuth, &CreateDraftToolRequest{
			TenantRef: "tenant-alpha", ID: "tool-self-attest", Name: "Self Attest", Purpose: "Reject self-attested provider available",
			ProviderRefs: []ProviderReference{{
				ProviderID: "prov-1", ProviderType: "integration",
				Availability: RuntimeAvailabilityStatus{IsAvailable: true, HealthStatus: "available", CheckedAt: now},
			}},
		})
		assertStatusCode(t, "draft self-attested provider availability", err, 400, ErrorCodeInvalidMetadata)
	})

	t.Run("3_UnwiredAuthorityFailsClosedOnAvailableAndRequiresProvenance", func(t *testing.T) {
		store := NewInMemoryToolStore()
		svc := NewDefaultToolService(store) // NO RuntimeHealthAuthority wired
		_, _ = svc.CreateDraftTool(ctx, &authorAuth, &CreateDraftToolRequest{
			TenantRef: "tenant-alpha", ID: "tool-unwired", Name: "Unwired", Purpose: "Fail closed without CAP-STD-015 authority",
		})

		// Claiming 'available' without wired CAP-STD-015 authority MUST fail closed (403)
		errAvail := svc.SetRuntimeAvailability(healthCtx, &healthReporterAuth, "tenant-alpha", "tool-unwired", RuntimeAvailabilityStatus{
			IsAvailable: true, HealthStatus: "available", CheckedAt: now,
			AuthoritativeSource: "self-declared", EvidenceRef: "ev-1",
		})
		assertStatusCode(t, "unwired authority blocks available", errAvail, 403, ErrorCodePermissionDenied)

		// Operational degradation without authoritative_source/evidence_ref MUST fail (400)
		errNoProv := svc.SetRuntimeAvailability(healthCtx, &healthReporterAuth, "tenant-alpha", "tool-unwired", RuntimeAvailabilityStatus{
			IsAvailable: false, HealthStatus: "degraded", CheckedAt: now,
		})
		assertStatusCode(t, "degraded without provenance", errNoProv, 400, ErrorCodeInvalidMetadata)

		// Operational degradation WITH provenance succeeds; unknown/unverified also preserved
		for _, st := range []RuntimeAvailabilityStatus{
			{IsAvailable: false, HealthStatus: "degraded", CheckedAt: now.Add(-2 * time.Second), AuthoritativeSource: "monitor-1", EvidenceRef: "ev-deg"},
			{IsAvailable: false, HealthStatus: "unavailable", CheckedAt: now.Add(-1 * time.Second), AuthoritativeSource: "monitor-1", EvidenceRef: "ev-unavail"},
			{IsAvailable: false, HealthStatus: "unknown", CheckedAt: now},
		} {
			if err := svc.SetRuntimeAvailability(healthCtx, &healthReporterAuth, "tenant-alpha", "tool-unwired", st); err != nil {
				t.Fatalf("expected %s report to succeed: %v", st.HealthStatus, err)
			}
		}
	})

	t.Run("4_WiredAuthorityRejectionFreshnessTTLMonotonicityAndNonExecution", func(t *testing.T) {
		store := NewInMemoryToolStore()
		rejectSvc := NewDefaultToolService(store).WithRuntimeHealthAuthority(stubRuntimeHealthAuthority{
			authorized: false, reason: "untrusted probe origin",
		})
		_, _ = rejectSvc.CreateDraftTool(ctx, &authorAuth, &CreateDraftToolRequest{
			TenantRef: "tenant-alpha", ID: "tool-wired", Name: "Wired", Purpose: "Test CAP-STD-015 authority verification",
		})

		// Rejected by authority -> 403
		errRej := rejectSvc.SetRuntimeAvailability(healthCtx, &healthReporterAuth, "tenant-alpha", "tool-wired", RuntimeAvailabilityStatus{
			IsAvailable: true, HealthStatus: "available", CheckedAt: now,
		})
		assertStatusCode(t, "authority rejected health report", errRej, 403, ErrorCodePermissionDenied)

		// Authority error -> fail closed 403
		errSvc := NewDefaultToolService(store).WithRuntimeHealthAuthority(stubRuntimeHealthAuthority{
			err: errors.New("authority unreachable"),
		})
		errUnreach := errSvc.SetRuntimeAvailability(healthCtx, &healthReporterAuth, "tenant-alpha", "tool-wired", RuntimeAvailabilityStatus{
			IsAvailable: true, HealthStatus: "available", CheckedAt: now,
		})
		assertStatusCode(t, "authority error fails closed", errUnreach, 403, ErrorCodePermissionDenied)

		// Authorized authority with 2-minute TTL
		okSvc := NewDefaultToolService(store).
			WithRuntimeHealthAuthority(stubRuntimeHealthAuthority{
				authorized: true, source: "cap-std-015-runtime-owner", evidence: "attest-999", ttl: 2 * time.Minute,
			}).
			WithRuntimeHealthMaxAge(2 * time.Minute)

		// Future timestamp beyond skew rejected (400)
		errFuture := okSvc.SetRuntimeAvailability(healthCtx, &healthReporterAuth, "tenant-alpha", "tool-wired", RuntimeAvailabilityStatus{
			IsAvailable: true, HealthStatus: "available", CheckedAt: now.Add(5 * time.Minute),
		})
		assertStatusCode(t, "future checked_at rejected", errFuture, 400, ErrorCodeInvalidMetadata)

		// Expired report beyond TTL rejected (400 stale-reference)
		errExpired := okSvc.SetRuntimeAvailability(healthCtx, &healthReporterAuth, "tenant-alpha", "tool-wired", RuntimeAvailabilityStatus{
			IsAvailable: true, HealthStatus: "available", CheckedAt: now.Add(-10 * time.Minute),
		})
		assertStatusCode(t, "expired available report rejected", errExpired, 400, ErrorCodeStaleReference)

		// Fresh authoritative report succeeds and stamps authority provenance
		t1 := now.Add(-10 * time.Second)
		if err := okSvc.SetRuntimeAvailability(healthCtx, &healthReporterAuth, "tenant-alpha", "tool-wired", RuntimeAvailabilityStatus{
			IsAvailable: true, HealthStatus: "available", CheckedAt: t1,
		}); err != nil {
			t.Fatalf("fresh authoritative report failed: %v", err)
		}
		insp, err := okSvc.InspectTool(ctx, &healthReporterAuth, "tenant-alpha", "tool-wired")
		if err != nil {
			t.Fatalf("InspectTool failed: %v", err)
		}
		if !insp.RuntimeAvailability.IsAvailable || insp.RuntimeAvailability.HealthStatus != "available" ||
			insp.RuntimeAvailability.AuthoritativeSource != "cap-std-015-runtime-owner" || insp.RuntimeAvailability.EvidenceRef != "attest-999" {
			t.Fatalf("unexpected authoritative availability projection: %+v", insp.RuntimeAvailability)
		}
		if insp.IsExecutable {
			t.Fatal("REQ-PROD-006 violation: IsExecutable must remain false even when runtime is available")
		}
		// Execution verbs remain permanently blocked (REQ-PROD-006) even when tool is available
		for _, execErr := range []error{
			okSvc.Invoke(ctx, &healthReporterAuth, "tool-wired", nil),
			okSvc.Execute(ctx, &healthReporterAuth, "tool-wired", nil),
			okSvc.Run(ctx, &healthReporterAuth, "tool-wired", nil),
			okSvc.Call(ctx, &healthReporterAuth, "tool-wired", nil),
			okSvc.Trigger(ctx, &healthReporterAuth, "tool-wired", nil),
		} {
			assertStatusCode(t, "REQ-PROD-006 execution blocked when available", execErr, 400, ErrorCodeExecutionBlocked)
		}

		// Monotonicity: replaying an OLDER timestamp (t1 - 30s) MUST fail with 400 stale-reference
		errReplay := okSvc.SetRuntimeAvailability(healthCtx, &healthReporterAuth, "tenant-alpha", "tool-wired", RuntimeAvailabilityStatus{
			IsAvailable: false, HealthStatus: "degraded", CheckedAt: t1.Add(-30 * time.Second),
			AuthoritativeSource: "cap-std-015-runtime-owner", EvidenceRef: "old-probe",
		})
		assertStatusCode(t, "monotonicity rejects out-of-order older CheckedAt", errReplay, 400, ErrorCodeStaleReference)

		// Freshness decay on read: when maxAge is shorter than age of t1, InspectTool & ValidateToolContract project 'stale'
		shortTTLSvc := NewDefaultToolService(store).WithRuntimeHealthMaxAge(1 * time.Second)
		staleInsp, err := shortTTLSvc.InspectTool(ctx, &healthReporterAuth, "tenant-alpha", "tool-wired")
		if err != nil {
			t.Fatalf("stale InspectTool failed: %v", err)
		}
		if staleInsp.RuntimeAvailability.IsAvailable || staleInsp.RuntimeAvailability.HealthStatus != "stale" {
			t.Fatalf("expected expired available report to project 'stale' on read, got %+v", staleInsp.RuntimeAvailability)
		}
		staleVal, err := shortTTLSvc.ValidateToolContract(ctx, &healthReporterAuth, &ValidateToolContractRequest{
			TenantRef: "tenant-alpha", ToolID: "tool-wired",
		})
		if err != nil {
			t.Fatalf("stale ValidateToolContract failed: %v", err)
		}
		if staleVal.DecoupledRuntimeStatus != "stale" {
			t.Fatalf("expected ValidateToolContract DecoupledRuntimeStatus='stale', got %q", staleVal.DecoupledRuntimeStatus)
		}
	})
}

// TestREM0304_L2AdversarialRegressions directly tests every P1/P2/P3 finding identified
// during independent adversarial L2 Round 1 review of PR #250.
func TestREM0304_L2AdversarialRegressions(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()

	authorAuth := NewAuthContext("author-l2", "tenant-alpha", []string{"tenant-alpha"},
		PermStudioLibraryRead, PermStudioArtifactManage, PermStudioSkillManage, PermCmdrStudioVersionManage,
	).WithEnvironment("env-dev", "env-dev")
	healthAuth := NewAuthContext("health-l2", "tenant-alpha", []string{"tenant-alpha"},
		PermStudioLibraryRead,
	).WithEnvironment("env-dev", "env-dev")
	healthL2Ctx := WithAuthenticatedRuntimeHealthReporter(ctx, AuthenticatedRuntimeHealthReporter{
		ReporterID: "health-l2", TenantID: "tenant-alpha", EnvironmentID: "env-dev",
	})

	t.Run("P1_1_ZeroCheckedAtWatermarkResetAndOperationalTimestampRequired", func(t *testing.T) {
		store := NewInMemoryToolStore()
		svc := NewDefaultToolService(store).WithRuntimeHealthAuthority(stubRuntimeHealthAuthority{
			authorized: true, source: "cap-std-015-owner", evidence: "ev-p1-1", ttl: 5 * time.Minute,
		})
		if _, err := svc.CreateDraftTool(ctx, &authorAuth, &CreateDraftToolRequest{
			TenantRef: "tenant-alpha", ID: "tool-wm", Name: "Watermark Tool", Purpose: "Test replay defense",
		}); err != nil {
			t.Fatalf("CreateDraftTool: %v", err)
		}

		// Operational statuses without CheckedAt MUST be rejected (400 invalid-metadata).
		for _, st := range []string{"degraded", "unavailable", "partial", "stale"} {
			err := svc.SetRuntimeAvailability(healthL2Ctx, &healthAuth, "tenant-alpha", "tool-wm", RuntimeAvailabilityStatus{
				IsAvailable: false, HealthStatus: st, AuthoritativeSource: "mon", EvidenceRef: "ev-0",
			})
			assertStatusCode(t, "operational status "+st+" requires CheckedAt", err, 400, ErrorCodeInvalidMetadata)
		}

		// T1 available -> T2 unavailable.
		t1 := now.Add(-30 * time.Second)
		t2 := now.Add(-5 * time.Second)
		if err := svc.SetRuntimeAvailability(healthL2Ctx, &healthAuth, "tenant-alpha", "tool-wm", RuntimeAvailabilityStatus{
			IsAvailable: true, HealthStatus: "available", CheckedAt: t1,
		}); err != nil {
			t.Fatalf("T1 available: %v", err)
		}
		if err := svc.SetRuntimeAvailability(healthL2Ctx, &healthAuth, "tenant-alpha", "tool-wm", RuntimeAvailabilityStatus{
			IsAvailable: false, HealthStatus: "unavailable", CheckedAt: t2, AuthoritativeSource: "mon", EvidenceRef: "ev-outage",
		}); err != nil {
			t.Fatalf("T2 unavailable: %v", err)
		}

		// Attempting to reset watermark to zero via unknown/unverified MUST fail with 400 stale-reference!
		errReset := svc.SetRuntimeAvailability(healthL2Ctx, &healthAuth, "tenant-alpha", "tool-wm", RuntimeAvailabilityStatus{
			IsAvailable: false, HealthStatus: "unknown", CheckedAt: time.Time{},
		})
		assertStatusCode(t, "zero CheckedAt cannot reset non-zero watermark", errReset, 400, ErrorCodeStaleReference)

		// Store-level direct zero CheckedAt overwrite also fails closed with ErrStaleReference.
		if err := store.UpdateRuntimeAvailability(ctx, "tenant-alpha", "tool-wm", RuntimeAvailabilityStatus{
			IsAvailable: false, HealthStatus: "unknown", CheckedAt: time.Time{},
		}); !errors.Is(err, ErrStaleReference) {
			t.Fatalf("expected ErrStaleReference on store zero watermark reset, got %v", err)
		}

		// Replaying T1 after blocked reset STILL fails with 400 stale-reference; tool stays unavailable.
		errReplay := svc.SetRuntimeAvailability(healthL2Ctx, &healthAuth, "tenant-alpha", "tool-wm", RuntimeAvailabilityStatus{
			IsAvailable: true, HealthStatus: "available", CheckedAt: t1,
		})
		assertStatusCode(t, "replaying T1 after blocked reset fails", errReplay, 400, ErrorCodeStaleReference)
		insp, _ := svc.InspectTool(ctx, &healthAuth, "tenant-alpha", "tool-wm")
		if insp.RuntimeAvailability.IsAvailable || insp.RuntimeAvailability.HealthStatus != "unavailable" {
			t.Fatalf("expected tool to remain unavailable, got %+v", insp.RuntimeAvailability)
		}
	})

	t.Run("P1_2_And_P3_1_AuthorityTTLPerReportPersistenceCaseInsensitiveAndFutureSkewProjection", func(t *testing.T) {
		store := NewInMemoryToolStore()
		// Default service maxAge = 5m, authority grants tighter per-report TTL = 20s.
		svc := NewDefaultToolService(store).WithRuntimeHealthAuthority(stubRuntimeHealthAuthority{
			authorized: true, source: "cap-std-015-tight", evidence: "ev-ttl-tight", ttl: 20 * time.Second,
		})
		if _, err := svc.CreateDraftTool(ctx, &authorAuth, &CreateDraftToolRequest{
			TenantRef: "tenant-alpha", ID: "tool-ttl", Name: "TTL Tool", Purpose: "Test persisted ExpiresAt",
		}); err != nil {
			t.Fatalf("CreateDraftTool: %v", err)
		}

		// Write with CheckedAt = now - 25s exceeds authority's 20s TTL -> rejected on write!
		errTooOld := svc.SetRuntimeAvailability(healthL2Ctx, &healthAuth, "tenant-alpha", "tool-ttl", RuntimeAvailabilityStatus{
			IsAvailable: true, HealthStatus: "available", CheckedAt: now.Add(-25 * time.Second), Message: "All probes healthy",
		})
		assertStatusCode(t, "write exceeding authority TTL rejected", errTooOld, 400, ErrorCodeStaleReference)

		// Write with CheckedAt = now - 5s succeeds and persists ExpiresAt = CheckedAt + 20s (caller forged ExpiresAt ignored).
		tFresh := now.Add(-5 * time.Second)
		if err := svc.SetRuntimeAvailability(healthL2Ctx, &healthAuth, "tenant-alpha", "tool-ttl", RuntimeAvailabilityStatus{
			IsAvailable: true, HealthStatus: "available", CheckedAt: tFresh, ExpiresAt: now.Add(24 * time.Hour), Message: "All probes healthy",
		}); err != nil {
			t.Fatalf("fresh tight-TTL write failed: %v", err)
		}
		stored, _ := store.Get(ctx, "tenant-alpha", "tool-ttl")
		wantExp := tFresh.Add(20 * time.Second)
		if !stored.RuntimeAvailability.ExpiresAt.Equal(wantExp) {
			t.Fatalf("expected persisted ExpiresAt=%v (forged ignored), got %v", wantExp, stored.RuntimeAvailability.ExpiresAt)
		}

		// Once ExpiresAt passes (tested via projectFreshRuntimeAvailability at wantExp+1s), default 5m service
		// projects 'stale' AND replaces stale 'All probes healthy' message (P3-1)!
		decayed := svc.projectFreshRuntimeAvailability(stored.RuntimeAvailability, wantExp.Add(time.Second))
		if decayed.IsAvailable || decayed.HealthStatus != "stale" || strings.Contains(decayed.Message, "All probes healthy") {
			t.Fatalf("expected authority ExpiresAt decay to stale with replaced message, got %+v", decayed)
		}

		// Inline ValidateToolContract with uppercase "AVAILABLE" and 24h old CheckedAt -> projected 'stale'.
		oldInline := &ToolDefinition{
			ID: "tool-inline", TenantID: "tenant-alpha", EnvironmentID: "env-dev", Name: "Inline", Purpose: "Check case-insensitive freshness",
			FunctionalState: ToolStateDraft, ExecutionNature: ExecutionNatureDeterministic, SupportedOperations: []string{"op"},
			RuntimeAvailability: RuntimeAvailabilityStatus{IsAvailable: true, HealthStatus: "AVAILABLE", CheckedAt: now.Add(-24 * time.Hour), Message: "All probes healthy"},
		}
		resOld, err := svc.ValidateToolContract(ctx, &healthAuth, &ValidateToolContractRequest{TenantRef: "tenant-alpha", Tool: oldInline})
		if err != nil || resOld.DecoupledRuntimeStatus != "stale" {
			t.Fatalf("expected uppercase expired inline tool to project 'stale', err=%v status=%q", err, resOld.DecoupledRuntimeStatus)
		}

		// Inline ValidateToolContract with future CheckedAt (+24h) -> projected 'stale'.
		futureInline := oldInline.Clone()
		futureInline.RuntimeAvailability = RuntimeAvailabilityStatus{IsAvailable: true, HealthStatus: "available", CheckedAt: now.Add(24 * time.Hour)}
		resFut, err := svc.ValidateToolContract(ctx, &healthAuth, &ValidateToolContractRequest{TenantRef: "tenant-alpha", Tool: futureInline})
		if err != nil || resFut.DecoupledRuntimeStatus != "stale" {
			t.Fatalf("expected future-skewed inline tool to project 'stale', err=%v status=%q", err, resFut.DecoupledRuntimeStatus)
		}

		// Inline ValidateToolContract with missing CheckedAt -> projected 'unverified'.
		zeroInline := oldInline.Clone()
		zeroInline.RuntimeAvailability = RuntimeAvailabilityStatus{IsAvailable: true, HealthStatus: "available"}
		resZero, err := svc.ValidateToolContract(ctx, &healthAuth, &ValidateToolContractRequest{TenantRef: "tenant-alpha", Tool: zeroInline})
		if err != nil || resZero.DecoupledRuntimeStatus != "unverified" {
			t.Fatalf("expected zero-checked_at inline tool to project 'unverified', err=%v status=%q", err, resZero.DecoupledRuntimeStatus)
		}

		// P3-1: whitespace/control-only authority rejection reason falls back to non-empty default error message.
		blankReasonSvc := NewDefaultToolService(store).WithRuntimeHealthAuthority(stubRuntimeHealthAuthority{
			authorized: false, reason: "\n\t  \r",
		})
		errBlankReason := blankReasonSvc.SetRuntimeAvailability(healthL2Ctx, &healthAuth, "tenant-alpha", "tool-ttl", RuntimeAvailabilityStatus{
			IsAvailable: true, HealthStatus: "available", CheckedAt: now,
		})
		env, ok := errBlankReason.(*ErrorEnvelope)
		if !ok || env.HTTPStatus != 403 || strings.TrimSpace(env.Message) == "" {
			t.Fatalf("expected non-empty fallback 403 message for blank authority reason, got %+v", errBlankReason)
		}
	})

	t.Run("P2_1_And_P3_1_AuditSecretRedactionCorrelationSanitizationAndNilEmptyTags", func(t *testing.T) {
		samples := []struct {
			name   string
			input  string
			secret string
		}{
			{"quoted_password", `password="supersecretvalue1"`, "supersecretvalue1"},
			{"passwd_kv", `passwd=supersecretpasswd1`, "supersecretpasswd1"},
			{"auth_header_kv", `auth_header=mysecretauthhdr99`, "mysecretauthhdr99"},
			{"single_quoted_token", `token='mysecrettoken99'`, "mysecrettoken99"},
			{"json_api_key", `{"api_key": "topsecretjsonkey"}`, "topsecretjsonkey"},
			{"api_key_sk_token", "api_key=" + "sk-" + "1234567890abcdef", "sk-" + "1234567890abcdef"},
			{"prefixed_db_password", `db_password=myDbPass1234`, "myDbPass1234"},
			{"prefixed_jwt_token", `jwt_token=eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxIn0.sig123456`, "eyJhbGciOiJIUzI1NiJ9"},
			{"basic_auth_header", `Authorization: Basic dXNlcjpwYXNzMTIz`, "dXNlcjpwYXNzMTIz"},
			{"cred_url", `https://admin:s3cr3tpass@db.internal/v1`, "s3cr3tpass"},
			{"stripe_live_key", "key " + "sk_" + "live_" + "1234567890abcdef", "sk_" + "live_" + "1234567890abcdef"},
			{"github_ghu_token", "tok " + "ghu_" + "1234567890abcdef", "ghu_" + "1234567890abcdef"},
		}
		for _, tc := range samples {
			out := scrubAuditText(tc.input)
			if strings.Contains(out, tc.secret) {
				t.Errorf("scrubAuditText(%s) leaked secret %q in %q", tc.name, tc.secret, out)
			}
			if !strings.Contains(out, "[REDACTED]") || strings.Contains(out, "[REDACTED]]") {
				t.Errorf("scrubAuditText(%s) produced malformed redaction marker: %q", tc.name, out)
			}
			if again := scrubAuditText(out); again != out {
				t.Errorf("scrubAuditText(%s) is not idempotent: first=%q second=%q", tc.name, out, again)
			}
		}

		// Whitespace/control-injected CorrelationID and PrincipalID must be scrubbed in AuditRecords.
		store := NewInMemoryStore()
		svc := NewCatalogService(store)
		_, _ = store.Create(ctx, &Asset{
			ID: "asset-scrub", TenantID: "tenant-alpha", EnvironmentID: "env-dev", Type: AssetKindSkill,
			Name: "Scrub Asset", DisplayName: "Before", LifecycleState: LifecycleStateDraft, FunctionalState: FunctionalStatePartial,
			Version: VersionInfo{VersionID: "v1", SemVer: "1.0.0"}, CreatedAt: now, UpdatedAt: now,
		})
		dirtyAuth := NewAuthContext("alice\nINJECTED password=pwnedsecret", "tenant-alpha", []string{"tenant-alpha"},
			PermStudioLibraryRead, PermStudioSkillManage,
		).WithEnvironment("env-dev", "env-dev")

		// Blank whitespace CorrelationID regenerates a non-empty ID; nil-vs-empty tags yields no_field_change (P3-1).
		respNoOp, err := svc.UpdateDraftMetadata(ctx, dirtyAuth, UpdateDraftMetadataRequest{
			TenantRef: "tenant-alpha", AssetID: "asset-scrub", Tags: []string{}, CorrelationID: "   \t\n ",
		})
		if err != nil {
			t.Fatalf("UpdateDraftMetadata no-op failed: %v", err)
		}
		a1 := respNoOp.Asset.AuditTrail[len(respNoOp.Asset.AuditTrail)-1]
		if strings.TrimSpace(a1.CorrelationID) == "" || strings.ContainsAny(a1.CorrelationID, "\n\r\t") {
			t.Fatalf("expected regenerated clean CorrelationID, got %q", a1.CorrelationID)
		}
		if strings.Contains(a1.Actor, "pwnedsecret") || strings.ContainsAny(a1.Actor, "\n\r") {
			t.Fatalf("actor leaked secret or control char: %q", a1.Actor)
		}
		if a1.OldMetadata != `{"changed":false}` || a1.NewMetadata != `{"changed":false}` {
			t.Fatalf("P3-1: nil-vs-empty tags should be structured no-op JSON, got old=%q new=%q", a1.OldMetadata, a1.NewMetadata)
		}

		// Secret-injected CorrelationID is scrubbed before persisting.
		respDirtyCorr, err := svc.AssignOwner(ctx, dirtyAuth, AssignOwnerRequest{
			TenantRef: "tenant-alpha", AssetID: "asset-scrub",
			NewOwner:      Owner{OwnerID: "owner-1", OwnerName: "SecOps", OwnerType: "team"},
			CorrelationID: "corr-1\nINJECTED password=rawcorrsecret",
		})
		if err != nil {
			t.Fatalf("AssignOwner failed: %v", err)
		}
		a2 := respDirtyCorr.Asset.AuditTrail[len(respDirtyCorr.Asset.AuditTrail)-1]
		if strings.Contains(a2.CorrelationID, "rawcorrsecret") || strings.ContainsAny(a2.CorrelationID, "\n\r") {
			t.Fatalf("AuditRecord.CorrelationID leaked secret or control char: %q", a2.CorrelationID)
		}
	})

	t.Run("P2_2_GovernancePutBindsProvenanceUpdatedByAndUpdatedAtToAuditEntry", func(t *testing.T) {
		store := NewInMemoryStore()
		pub := &Asset{
			ID: "asset-pub-gov", TenantID: "tenant-alpha", EnvironmentID: "env-dev", Type: AssetKindSkill,
			Name: "Pub Gov", DisplayName: "Pub Gov", LifecycleState: LifecycleStatePublished, FunctionalState: FunctionalStateReady,
			Version:    VersionInfo{VersionID: "v1", SemVer: "1.0.0", CreatedAt: now.Add(-time.Hour), IsImmutable: true},
			Provenance: Provenance{CreatedBy: "creator-1", CreatedAt: now.Add(-time.Hour), UpdatedBy: "creator-1", UpdatedAt: now.Add(-time.Minute)},
			CreatedAt:  now.Add(-time.Hour), UpdatedAt: now.Add(-time.Minute),
		}
		created, err := store.Create(ctx, pub)
		if err != nil {
			t.Fatalf("store.Create: %v", err)
		}

		// Spoofed Provenance.UpdatedBy != AuditRecord.Actor MUST fail closed with ErrImmutableAssetMutation!
		spoofActor := created.Clone()
		spoofActor.Owner = Owner{OwnerID: "o2", OwnerName: "Owner Two", OwnerType: "team"}
		spoofActor.Provenance.UpdatedBy = "spoofed-root"
		spoofActor.Provenance.UpdatedAt = now
		spoofActor.AuditTrail = append(spoofActor.AuditTrail, AuditRecord{
			Timestamp: now, Actor: "alice", Reason: "assign", Action: "assign_owner", Version: "1.0.0", TenantID: "tenant-alpha",
		})
		if err := store.Put(ctx, spoofActor); !errors.Is(err, ErrImmutableAssetMutation) {
			t.Fatalf("expected ErrImmutableAssetMutation for spoofed Provenance.UpdatedBy, got %v", err)
		}

		// Backdated Provenance.UpdatedAt MUST fail closed with ErrImmutableAssetMutation!
		backdated := created.Clone()
		backdated.Owner = Owner{OwnerID: "o2", OwnerName: "Owner Two", OwnerType: "team"}
		oldTS := now.Add(-2 * time.Hour)
		backdated.Provenance.UpdatedBy = "alice"
		backdated.Provenance.UpdatedAt = oldTS
		backdated.AuditTrail = append(backdated.AuditTrail, AuditRecord{
			Timestamp: oldTS, Actor: "alice", Reason: "assign", Action: "assign_owner", Version: "1.0.0", TenantID: "tenant-alpha",
		})
		if err := store.Put(ctx, backdated); !errors.Is(err, ErrImmutableAssetMutation) {
			t.Fatalf("expected ErrImmutableAssetMutation for backdated Provenance.UpdatedAt, got %v", err)
		}

		// Legitimate governance Put with UpdatedBy/UpdatedAt bound to AuditRecord succeeds.
		legit := created.Clone()
		legit.Owner = Owner{OwnerID: "o2", OwnerName: "Owner Two", OwnerType: "team"}
		legit.Provenance.UpdatedBy = "alice"
		legit.Provenance.UpdatedAt = now
		legit.AuditTrail = append(legit.AuditTrail, AuditRecord{
			Timestamp: now, Actor: "alice", Reason: "assign", Action: "assign_owner", Version: "1.0.0", TenantID: "tenant-alpha",
		})
		if err := store.Put(ctx, legit); err != nil {
			t.Fatalf("expected valid governance Put bound to AuditRecord to succeed, got %v", err)
		}
	})

	t.Run("P2_3_DraftProviderRefsRejectOperationalStatesAndForgedProvenance", func(t *testing.T) {
		store := NewInMemoryToolStore()
		svc := NewDefaultToolService(store)
		badAvails := []struct {
			name string
			av   RuntimeAvailabilityStatus
		}{
			{"degraded", RuntimeAvailabilityStatus{HealthStatus: "degraded"}},
			{"unavailable", RuntimeAvailabilityStatus{HealthStatus: "unavailable"}},
			{"partial", RuntimeAvailabilityStatus{HealthStatus: "partial"}},
			{"stale", RuntimeAvailabilityStatus{HealthStatus: "stale"}},
			{"forged_source_on_unverified", RuntimeAvailabilityStatus{HealthStatus: "unverified", AuthoritativeSource: "cap-std-015-owner"}},
			{"forged_evidence_on_unknown", RuntimeAvailabilityStatus{HealthStatus: "unknown", EvidenceRef: "ev-forged"}},
			{"forged_checked_at", RuntimeAvailabilityStatus{HealthStatus: "unknown", CheckedAt: now.Add(365 * 24 * time.Hour)}},
			{"forged_expires_at", RuntimeAvailabilityStatus{HealthStatus: "unknown", ExpiresAt: now.Add(time.Hour)}},
		}
		for i, tc := range badAvails {
			_, err := svc.CreateDraftTool(ctx, &authorAuth, &CreateDraftToolRequest{
				TenantRef: "tenant-alpha", ID: fmt.Sprintf("tool-bad-prov-%d", i), Name: "BadProv", Purpose: "Reject forged provider availability",
				ProviderRefs: []ProviderReference{{ProviderID: "p1", ProviderType: "runtime-host", Availability: tc.av}},
			})
			assertStatusCode(t, "draft provider_refs rejects "+tc.name, err, 400, ErrorCodeInvalidMetadata)
		}
		// Clean unknown without provenance is permitted.
		if _, err := svc.CreateDraftTool(ctx, &authorAuth, &CreateDraftToolRequest{
			TenantRef: "tenant-alpha", ID: "tool-ok-prov", Name: "OkProv", Purpose: "Accept clean unknown provider status",
			ProviderRefs: []ProviderReference{{ProviderID: "p1", ProviderType: "runtime-host", Availability: RuntimeAvailabilityStatus{HealthStatus: "unknown"}}},
		}); err != nil {
			t.Fatalf("expected clean unknown provider ref to succeed, got %v", err)
		}
	})

	t.Run("P2_4_UpdateDraftToolExactSecurityCriticalDiffsAndNoOp", func(t *testing.T) {
		store := NewInMemoryToolStore()
		svc := NewDefaultToolService(store)
		if _, err := svc.CreateDraftTool(ctx, &authorAuth, &CreateDraftToolRequest{
			TenantRef: "tenant-alpha", ID: "tool-diff", Name: "Tool Diff", Purpose: "Initial purpose",
			ExecutionNature: ExecutionNatureDeterministic, ActionClass: ActionClass0Observation,
			SupportedOperations: []string{"read"},
		}); err != nil {
			t.Fatalf("CreateDraftTool: %v", err)
		}

		// Re-submitting identical Name must record no_field_change (no false positive).
		noOp, err := svc.UpdateDraftTool(ctx, &authorAuth, &UpdateDraftToolRequest{
			TenantRef: "tenant-alpha", ToolID: "tool-diff", Name: "Tool Diff",
		})
		if err != nil {
			t.Fatalf("UpdateDraftTool no-op failed: %v", err)
		}
		aNoOp := noOp.AuditTrail[len(noOp.AuditTrail)-1]
		if aNoOp.OldMetadata != `{"changed":false}` || aNoOp.NewMetadata != `{"changed":false}` {
			t.Fatalf("expected structured no-op JSON on unchanged re-submission, got old=%q new=%q", aNoOp.OldMetadata, aNoOp.NewMetadata)
		}

		// Escalating security-critical fields MUST capture exact pre and post values!
		newClass := ActionClass4Destructive
		newSE := SideEffectContext{HasSideEffects: true, MutationScope: "remote-target", IsReversible: false, Description: "mutates target with password=secret999"}
		newOwner := Owner{OwnerID: "owner-sec", OwnerName: "SecOps", OwnerType: "team"}
		esc, err := svc.UpdateDraftTool(ctx, &authorAuth, &UpdateDraftToolRequest{
			TenantRef: "tenant-alpha", ToolID: "tool-diff",
			ActionClass:         &newClass,
			ExecutionNature:     ExecutionNatureAICapable,
			Owner:               &newOwner,
			SideEffects:         &newSE,
			Boundary:            &ToolContractBoundary{ObjectKind: "tool"},
			SupportedOperations: []string{"read", "isolate"},
			Operations:          []ToolOperation{{OperationID: "op-1", Name: "isolate", Description: "Isolate host", SideEffectContext: newSE}},
			Parameters:          []Parameter{{Name: "host_id", Type: "string", Required: true}},
			OutputParameters:    []Parameter{{Name: "status", Type: "string", Required: true}},
			Dependencies:        []Dependency{{Kind: "secret_reference", RefID: "sec-1"}},
			ProviderRefs:        []ProviderReference{{ProviderID: "edr-host", ProviderType: "runtime-host"}},
			Consumers:           []Consumer{{ConsumerType: "workflow", ConsumerRef: "wf-ir"}},
			Limitations:         []string{"single-host-only"},
		})
		if err != nil {
			t.Fatalf("UpdateDraftTool escalation failed: %v", err)
		}
		aEsc := esc.AuditTrail[len(esc.AuditTrail)-1]
		for _, wantOld := range []string{`"action_class":0`, `"execution_nature":"deterministic"`, `"owner_id":"unknown"`, `"has_side_effects":false`, `"supported_operations":["read"]`} {
			if !strings.Contains(aEsc.OldMetadata, wantOld) {
				t.Errorf("OldMetadata missing %q: %q", wantOld, aEsc.OldMetadata)
			}
		}
		for _, wantNew := range []string{`"action_class":4`, `"execution_nature":"ai-capable"`, `"owner_id":"owner-sec"`, `"owner_type":"team"`, `"has_side_effects":true`, `"supported_operations":["read","isolate"]`, `"operation_id":"op-1"`, `"name":"host_id"`, `"name":"status"`, `"ref_id":"sec-1"`, `"provider_id":"edr-host"`, `"consumer_ref":"wf-ir"`, `"limitations":["single-host-only"]`} {
			if !strings.Contains(aEsc.NewMetadata, wantNew) {
				t.Errorf("NewMetadata missing %q: %q", wantNew, aEsc.NewMetadata)
			}
		}
		if strings.Contains(aEsc.NewMetadata, "secret999") || strings.Contains(aEsc.NewMetadata, "[REDACTED]]") {
			t.Fatalf("UpdateDraftTool audit leaked secret or malformed marker in NewMetadata: %q", aEsc.NewMetadata)
		}
		if strings.Contains(aEsc.NewMetadata, `"name":"Tool Diff"`) {
			t.Fatalf("unchanged field 'name' should not appear in diff: %q", aEsc.NewMetadata)
		}

		// Codex P2: Nested-only contract edits (Parameter DefaultValue/Description, sensitive DefaultValue,
		// Dependency VersionConstraint, Operation nested Parameters & SideEffectContext, ProviderRefs Freshness)
		// MUST yield distinct OldMetadata != NewMetadata with exact scrubbed values (never lossy identical summaries).
		nested1, err := svc.UpdateDraftTool(ctx, &authorAuth, &UpdateDraftToolRequest{
			TenantRef: "tenant-alpha", ToolID: "tool-diff",
			Parameters: []Parameter{
				{Name: "host_id", Type: "string", Required: true, Description: "Original target host", DefaultValue: "host-a"},
				{Name: "api_token", Type: "string", Required: false, Description: "Opaque token", DefaultValue: "opaque_tok_v1_secret"},
			},
			Dependencies: []Dependency{{Kind: "tool", RefID: "dep-core", VersionConstraint: ">=1.0.0"}},
			Operations: []ToolOperation{{
				OperationID:       "op-1",
				Name:              "isolate",
				Description:       "Isolate v1",
				Parameters:        []Parameter{{Name: "timeout", Type: "int", Description: "old timeout", DefaultValue: 30}},
				SideEffectContext: SideEffectContext{HasSideEffects: true, MutationScope: "local-session", Description: "scope v1"},
			}},
			ProviderRefs: []ProviderReference{{ProviderID: "edr-host", ProviderType: "runtime-host", Freshness: "5m"}},
		})
		if err != nil {
			t.Fatalf("UpdateDraftTool nested1 failed: %v", err)
		}
		nested2, err := svc.UpdateDraftTool(ctx, &authorAuth, &UpdateDraftToolRequest{
			TenantRef: "tenant-alpha", ToolID: "tool-diff",
			Parameters: []Parameter{
				{Name: "host_id", Type: "string", Required: true, Description: "Updated host desc with passwd=nestsec1", DefaultValue: "host-b"},
				{Name: "api_token", Type: "string", Required: false, Description: "Opaque token", DefaultValue: "opaque_tok_v2_secret"},
			},
			Dependencies: []Dependency{{Kind: "tool", RefID: "dep-core", VersionConstraint: ">=2.0.0"}},
			Operations: []ToolOperation{{
				OperationID:       "op-1",
				Name:              "isolate",
				Description:       "Isolate v2",
				Parameters:        []Parameter{{Name: "timeout", Type: "int", Description: "new timeout", DefaultValue: 60}},
				SideEffectContext: SideEffectContext{HasSideEffects: true, MutationScope: "remote-target", Description: "scope v2 password=opsec2"},
			}},
			ProviderRefs: []ProviderReference{{ProviderID: "edr-host", ProviderType: "runtime-host", Freshness: "1m"}},
		})
		if err != nil {
			t.Fatalf("UpdateDraftTool nested2 failed: %v", err)
		}
		_ = nested1
		aNested := nested2.AuditTrail[len(nested2.AuditTrail)-1]
		if aNested.OldMetadata == aNested.NewMetadata {
			t.Fatalf("Codex P2 regression: nested contract edits produced identical OldMetadata and NewMetadata: %q", aNested.OldMetadata)
		}
		for _, wantOld := range []string{"Original target host", "host-a", ">=1.0.0", "old timeout", "local-session", "scope v1", `"freshness":"5m"`} {
			if !strings.Contains(aNested.OldMetadata, wantOld) {
				t.Errorf("nested OldMetadata missing %q: %q", wantOld, aNested.OldMetadata)
			}
		}
		for _, wantNew := range []string{"Updated host desc", "host-b", ">=2.0.0", "new timeout", "remote-target", "scope v2", `"freshness":"1m"`} {
			if !strings.Contains(aNested.NewMetadata, wantNew) {
				t.Errorf("nested NewMetadata missing %q: %q", wantNew, aNested.NewMetadata)
			}
		}
		for _, leaked := range []string{"opaque_tok_v1_secret", "opaque_tok_v2_secret", "nestsec1", "opsec2", "[REDACTED]]"} {
			if strings.Contains(aNested.OldMetadata, leaked) || strings.Contains(aNested.NewMetadata, leaked) {
				t.Fatalf("nested audit diff leaked %q: old=%q new=%q", leaked, aNested.OldMetadata, aNested.NewMetadata)
			}
		}
	})
}
