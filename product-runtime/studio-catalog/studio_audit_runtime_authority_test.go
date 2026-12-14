package studiocatalog

import (
	"context"
	"errors"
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
			"display_name=Original Display",
			"risk_classification=low",
			"delivery_mode=planned",
			"tags=[alpha,beta]",
			"is_ai_powered=false",
			"has_non_ai_fallback=false",
		} {
			if !strings.Contains(rec.OldMetadata, wantOld) {
				t.Fatalf("OldMetadata missing pre-mutation value %q: got %q", wantOld, rec.OldMetadata)
			}
		}
		for _, wantNew := range []string{
			"display_name=Updated Display",
			"risk_classification=high",
			"delivery_mode=preview",
			"tags=[alpha,gamma]",
			"is_ai_powered=true",
			"has_non_ai_fallback=true",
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
		if lastNoop.OldMetadata != "no_field_change" || lastNoop.NewMetadata != "no_field_change" {
			t.Fatalf("expected no_field_change diff on no-op update, got old=%q new=%q", lastNoop.OldMetadata, lastNoop.NewMetadata)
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
		if !strings.Contains(rec1.OldMetadata, "is_superseded=false") || !strings.Contains(rec1.OldMetadata, "lifecycle=published") {
			t.Fatalf("older asset OldMetadata missing pre-mutation state: %q", rec1.OldMetadata)
		}
		if !strings.Contains(rec1.NewMetadata, "superseded_by=sup-audit-v2") || rec1.CorrelationID != "corr-sup-audit-01" {
			t.Fatalf("older asset NewMetadata/CorrelationID invalid: %+v", rec1)
		}
		if strings.Contains(rec2.OldMetadata, "sup-audit-v1") || rec2.OldMetadata != "supersedes=" {
			t.Fatalf("AUDIT-D regression: newer asset OldMetadata captured post-mutation state: %q", rec2.OldMetadata)
		}
		if rec2.NewMetadata != "supersedes=sup-audit-v1" || rec2.CorrelationID != "corr-sup-audit-01" {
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
	healthReporterAuth := NewAuthContext("runtime-probe-svc", "tenant-alpha", []string{"tenant-alpha"}, PermStudioLibraryRead, PermStudioRuntimeHealthReport).WithEnvironment("env-prod", "env-prod")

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
		errAvail := svc.SetRuntimeAvailability(ctx, &healthReporterAuth, "tenant-alpha", "tool-unwired", RuntimeAvailabilityStatus{
			IsAvailable: true, HealthStatus: "available", CheckedAt: now,
			AuthoritativeSource: "self-declared", EvidenceRef: "ev-1",
		})
		assertStatusCode(t, "unwired authority blocks available", errAvail, 403, ErrorCodePermissionDenied)

		// Operational degradation without authoritative_source/evidence_ref MUST fail (400)
		errNoProv := svc.SetRuntimeAvailability(ctx, &healthReporterAuth, "tenant-alpha", "tool-unwired", RuntimeAvailabilityStatus{
			IsAvailable: false, HealthStatus: "degraded", CheckedAt: now,
		})
		assertStatusCode(t, "degraded without provenance", errNoProv, 400, ErrorCodeInvalidMetadata)

		// Operational degradation WITH provenance succeeds; unknown/unverified also preserved
		for _, st := range []RuntimeAvailabilityStatus{
			{IsAvailable: false, HealthStatus: "degraded", CheckedAt: now.Add(-2 * time.Second), AuthoritativeSource: "monitor-1", EvidenceRef: "ev-deg"},
			{IsAvailable: false, HealthStatus: "unavailable", CheckedAt: now.Add(-1 * time.Second), AuthoritativeSource: "monitor-1", EvidenceRef: "ev-unavail"},
			{IsAvailable: false, HealthStatus: "unknown", CheckedAt: now},
		} {
			if err := svc.SetRuntimeAvailability(ctx, &healthReporterAuth, "tenant-alpha", "tool-unwired", st); err != nil {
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
		errRej := rejectSvc.SetRuntimeAvailability(ctx, &healthReporterAuth, "tenant-alpha", "tool-wired", RuntimeAvailabilityStatus{
			IsAvailable: true, HealthStatus: "available", CheckedAt: now,
		})
		assertStatusCode(t, "authority rejected health report", errRej, 403, ErrorCodePermissionDenied)

		// Authority error -> fail closed 403
		errSvc := NewDefaultToolService(store).WithRuntimeHealthAuthority(stubRuntimeHealthAuthority{
			err: errors.New("authority unreachable"),
		})
		errUnreach := errSvc.SetRuntimeAvailability(ctx, &healthReporterAuth, "tenant-alpha", "tool-wired", RuntimeAvailabilityStatus{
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
		errFuture := okSvc.SetRuntimeAvailability(ctx, &healthReporterAuth, "tenant-alpha", "tool-wired", RuntimeAvailabilityStatus{
			IsAvailable: true, HealthStatus: "available", CheckedAt: now.Add(5 * time.Minute),
		})
		assertStatusCode(t, "future checked_at rejected", errFuture, 400, ErrorCodeInvalidMetadata)

		// Expired report beyond TTL rejected (400 stale-reference)
		errExpired := okSvc.SetRuntimeAvailability(ctx, &healthReporterAuth, "tenant-alpha", "tool-wired", RuntimeAvailabilityStatus{
			IsAvailable: true, HealthStatus: "available", CheckedAt: now.Add(-10 * time.Minute),
		})
		assertStatusCode(t, "expired available report rejected", errExpired, 400, ErrorCodeStaleReference)

		// Fresh authoritative report succeeds and stamps authority provenance
		t1 := now.Add(-10 * time.Second)
		if err := okSvc.SetRuntimeAvailability(ctx, &healthReporterAuth, "tenant-alpha", "tool-wired", RuntimeAvailabilityStatus{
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
		errReplay := okSvc.SetRuntimeAvailability(ctx, &healthReporterAuth, "tenant-alpha", "tool-wired", RuntimeAvailabilityStatus{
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
