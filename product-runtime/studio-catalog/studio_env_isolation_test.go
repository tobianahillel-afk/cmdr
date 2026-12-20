package studiocatalog

import (
	"context"
	"testing"
	"time"
)

// TestREM01_StudioEnvironmentIsolationMatrix verifies AUDIT-A across all Studio services
// (CAP-STD-001 Catalog, CAP-STD-002 Metadata, CAP-STD-003 Tool, CAP-STD-004 ToolInput,
// CAP-STD-005 ToolOutput): two tenants, two environments within a tenant, tenant-scoped
// vs environment-scoped distinction, missing/forbidden environment, authorization
// revocation, wildcards/invalid selectors, distinct read/write permissions, authorized
// MSSP multi-tenant reads, and forbidden cross-tenant mutations.
func TestREM01_StudioEnvironmentIsolationMatrix(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()

	// Seed shared catalog store with two tenants, two environments, and a tenant-scoped asset.
	catStore := NewInMemoryStore()
	catSvc := NewCatalogService(catStore)

	seedAsset := func(tenant, env, id, name string, kind AssetKind, state LifecycleState) *Asset {
		a := createTestAsset(tenant, id, name, kind, state)
		a.EnvironmentID = env
		a.UpdatedAt = now
		if err := catStore.Put(ctx, a); err != nil {
			t.Fatalf("seed asset %s failed: %v", id, err)
		}
		return a
	}

	seedAsset("tenant-alpha", "env-dev", "skl-dev-1", "Dev Alpha Skill", AssetKindSkill, LifecycleStateDraft)
	seedAsset("tenant-alpha", "env-dev", "skl-dev-2", "Dev Alpha Skill v2", AssetKindSkill, LifecycleStateDraft)
	seedAsset("tenant-alpha", "env-prod", "skl-prod-1", "Prod Alpha Skill", AssetKindSkill, LifecycleStateDraft)
	seedAsset("tenant-alpha", "", "skl-tenant-global", "Tenant Scoped Global Skill", AssetKindSkill, LifecycleStateDraft)
	seedAsset("tenant-bravo", "env-prod", "skl-bravo-prod", "Prod Bravo Skill", AssetKindSkill, LifecycleStateDraft)
	seedAsset("tenant-bravo", "env-dev", "skl-bravo-dev", "Dev Bravo Skill", AssetKindSkill, LifecycleStateDraft)
	seedAsset("tenant-charlie", "env-prod", "skl-charlie-prod", "Prod Charlie Skill", AssetKindSkill, LifecycleStateDraft)

	// Seed tool store with two tenants, two environments, and a tenant-scoped tool.
	toolStore := NewInMemoryToolStore()
	toolSvc := NewDefaultToolService(toolStore)
	inputSvc := NewDefaultToolInputService(toolStore)
	outStore := NewInMemoryToolOutputContractStore()
	outputSvc := NewDefaultToolOutputService(outStore, toolStore).WithToolCallProvenanceVerifier(echoToolCallVerifier{})

	seedTool := func(tenant, env, id string, state ToolFunctionalState) *ToolDefinition {
		td := &ToolDefinition{
			ID:                  id,
			TenantID:            tenant,
			EnvironmentID:       env,
			Name:                "Tool " + id,
			DisplayName:         "Tool " + id,
			Purpose:             "Deterministic tool for environment isolation tests",
			Owner:               Owner{OwnerID: "sec-team", OwnerName: "SecOps", OwnerType: "team"},
			Version:             VersionInfo{VersionID: "v1.0.0", SemVer: "1.0.0", CreatedAt: now, IsImmutable: state != ToolStateDraft},
			FunctionalState:     state,
			ExecutionNature:     ExecutionNatureDeterministic,
			SupportedOperations: []string{"lookup"},
			Parameters: []Parameter{
				{Name: "target", Type: "string", Required: true},
			},
			ActionClass:         ActionClass0Observation,
			RiskClassification:  RiskClassificationLow,
			RuntimeAvailability: unverifiedRuntimeAvailability(),
			CreatedAt:           now,
			UpdatedAt:           now,
		}
		if err := toolStore.Put(ctx, td); err != nil {
			t.Fatalf("seed tool %s failed: %v", id, err)
		}
		return td
	}

	seedTool("tenant-alpha", "env-dev", "tool-dev-draft", ToolStateDraft)
	seedTool("tenant-alpha", "env-prod", "tool-prod-immutable", ToolStateAvailableReference)
	seedTool("tenant-alpha", "", "tool-tenant-scoped", ToolStateAvailableReference)
	seedTool("tenant-bravo", "env-prod", "tool-bravo-prod", ToolStateDraft)
	seedTool("tenant-bravo", "env-dev", "tool-bravo-dev", ToolStateDraft)

	fullPerms := []string{
		PermStudioLibraryRead,
		PermStudioSkillRead,
		PermStudioSkillManage,
		PermStudioWorkflowRead,
		PermStudioWorkflowManage,
		PermStudioArtifactManage,
		PermCmdrStudioVersionRead,
		PermCmdrStudioVersionManage,
	}
	devAuth := NewAuthContext("usr-dev", "tenant-alpha", []string{"tenant-alpha"}, fullPerms...).WithEnvironment("env-dev", "env-dev")
	prodAuth := NewAuthContext("usr-prod", "tenant-alpha", []string{"tenant-alpha"}, fullPerms...).WithEnvironment("env-prod", "env-prod")
	unscopedAuth := NewAuthContext("usr-unscoped", "tenant-alpha", []string{"tenant-alpha"}, fullPerms...)

	makeOutContract := func(tenant, env, toolID, ver string) ToolOutputContract {
		c := sampleOutputContract(tenant, env)
		c.ToolID = toolID
		c.ToolVersion = ver
		return c
	}

	// Register output contracts for env-dev, env-prod, and tenant-scoped tools.
	regContract := func(auth AuthContext, tenant, env, toolID string) *ToolOutputContract {
		c := makeOutContract(tenant, env, toolID, "1.0.0")
		reg, errEnv := outputSvc.RegisterOutputContract(ctx, &auth, c, "corr-rem01-reg-"+toolID)
		if errEnv != nil {
			t.Fatalf("RegisterOutputContract(%s) failed: %v", toolID, errEnv)
		}
		return reg
	}
	regContract(devAuth, "tenant-alpha", "env-dev", "tool-dev-draft")
	regContract(prodAuth, "tenant-alpha", "env-prod", "tool-prod-immutable")
	regContract(devAuth, "tenant-alpha", "", "tool-tenant-scoped")

	t.Run("1_TwoEnvironments_CatalogIsolationAndCursorBinding", func(t *testing.T) {
		// Browse in env-dev sees env-dev assets + tenant-scoped asset, NEVER env-prod.
		bResp, err := catSvc.Browse(ctx, devAuth, BrowseRequest{TenantRef: "tenant-alpha", Limit: 1})
		if err != nil {
			t.Fatalf("Browse env-dev failed: %v", err)
		}
		if bResp.Pagination.TotalCount != 3 {
			t.Fatalf("expected 3 visible assets in env-dev (2 dev + 1 tenant-scoped), got %d", bResp.Pagination.TotalCount)
		}
		if bResp.Pagination.CursorNext == "" {
			t.Fatalf("expected pagination cursor for env-dev")
		}
		// Replaying env-dev cursor under env-prod MUST fail with 400 invalid-cursor.
		_, curErr := catSvc.Browse(ctx, prodAuth, BrowseRequest{TenantRef: "tenant-alpha", Limit: 1, Cursor: bResp.Pagination.CursorNext})
		assertStatusCode(t, "Browse cross-env cursor", curErr, 400, ErrorCodeInvalidCursor)

		// Search, Filter, Group in env-dev must never include skl-prod-1.
		sResp, err := catSvc.Search(ctx, devAuth, SearchRequest{TenantRef: "tenant-alpha", QueryText: "Skill", SharedSearchAvailable: true})
		if err != nil {
			t.Fatalf("Search env-dev failed: %v", err)
		}
		for _, item := range sResp.Items {
			if item.ID == "skl-prod-1" || item.EnvironmentID == "env-prod" {
				t.Fatalf("Search leaked env-prod asset %q into env-dev", item.ID)
			}
		}
		fResp, err := catSvc.Filter(ctx, devAuth, FilterRequest{TenantRef: "tenant-alpha", Criteria: FilterCriteria{Kinds: []AssetKind{AssetKindSkill}}})
		if err != nil || fResp.Pagination.TotalCount != 3 {
			t.Fatalf("Filter env-dev expected 3 items, got %v / err=%v", fResp, err)
		}
		gResp, err := catSvc.Group(ctx, devAuth, GroupRequest{TenantRef: "tenant-alpha", GroupBy: FacetKind})
		if err != nil || gResp.TotalItems != 3 {
			t.Fatalf("Group env-dev expected 3 total items, got %v / err=%v", gResp, err)
		}

		// Open in env-dev succeeds and propagates environment_id; opening env-prod returns uniform 404.
		openResp, err := catSvc.Open(ctx, devAuth, OpenRequest{TenantRef: "tenant-alpha", AssetID: "skl-dev-1", ReturnOrigin: "/studio/library"})
		if err != nil || openResp.ContextTokens["environment_id"] != "env-dev" {
			t.Fatalf("Open env-dev expected environment_id token, got resp=%+v err=%v", openResp, err)
		}
		_, err = catSvc.Open(ctx, devAuth, OpenRequest{TenantRef: "tenant-alpha", AssetID: "skl-prod-1", ReturnOrigin: "/studio/library"})
		assertStatusCode(t, "Open cross-env", err, 404, ErrorCodeAssetNotFound)

		// Inspect cross-env returns uniform 404 BEFORE sanitized stub (no existence oracle).
		devNoSkillRead := NewAuthContext("usr-dev-ro", "tenant-alpha", []string{"tenant-alpha"}, PermStudioLibraryRead).WithEnvironment("env-dev", "env-dev")
		_, err = catSvc.Inspect(ctx, devNoSkillRead, InspectRequest{TenantRef: "tenant-alpha", AssetID: "skl-prod-1"})
		assertStatusCode(t, "Inspect cross-env anti-oracle", err, 404, ErrorCodeAssetNotFound)

		// Compare and ClonePreparation reject cross-env asset with uniform 404.
		_, err = catSvc.Compare(ctx, devAuth, CompareRequest{TenantRef: "tenant-alpha", BaseAssetID: "skl-dev-1", TargetAssetID: "skl-prod-1"})
		assertStatusCode(t, "Compare cross-env", err, 404, ErrorCodeAssetNotFound)
		_, err = catSvc.ClonePreparation(ctx, devAuth, ClonePreparationRequest{TenantRef: "tenant-alpha", TargetTenantRef: "tenant-alpha", SourceAssetID: "skl-prod-1"})
		assertStatusCode(t, "ClonePreparation cross-env", err, 404, ErrorCodeAssetNotFound)
	})

	t.Run("2_TwoEnvironments_MetadataAndSupersessionIsolation", func(t *testing.T) {
		_, err := catSvc.ValidateMetadata(ctx, devAuth, ValidateMetadataRequest{TenantRef: "tenant-alpha", AssetID: "skl-prod-1"})
		assertStatusCode(t, "ValidateMetadata cross-env", err, 404, ErrorCodeAssetNotFound)

		_, err = catSvc.SuggestClassificationAndTags(ctx, devAuth, SuggestTagsRequest{TenantRef: "tenant-alpha", AssetID: "skl-prod-1"})
		assertStatusCode(t, "SuggestTags cross-env", err, 404, ErrorCodeAssetNotFound)

		_, err = catSvc.AssignOwner(ctx, devAuth, AssignOwnerRequest{
			TenantRef: "tenant-alpha", AssetID: "skl-prod-1",
			NewOwner: Owner{OwnerID: "o1", OwnerName: "Owner", OwnerType: "user"},
		})
		assertStatusCode(t, "AssignOwner cross-env", err, 404, ErrorCodeAssetNotFound)

		_, err = catSvc.UpdateDraftMetadata(ctx, devAuth, UpdateDraftMetadataRequest{
			TenantRef: "tenant-alpha", AssetID: "skl-prod-1", DisplayName: "Tampered",
		})
		assertStatusCode(t, "UpdateDraftMetadata cross-env", err, 404, ErrorCodeAssetNotFound)

		// Superseding across env-dev and env-prod is denied (uniform 404 for foreign-env target).
		_, err = catSvc.RecordSupersession(ctx, devAuth, RecordSupersessionRequest{
			TenantRef: "tenant-alpha", OlderAssetID: "skl-dev-1", NewerAssetID: "skl-prod-1",
		})
		assertStatusCode(t, "RecordSupersession cross-env", err, 404, ErrorCodeAssetNotFound)

		// Superseding between tenant-scoped ("") and env-scoped ("env-dev") is rejected with 403 cross-scope-blocked.
		_, err = catSvc.RecordSupersession(ctx, devAuth, RecordSupersessionRequest{
			TenantRef: "tenant-alpha", OlderAssetID: "skl-dev-1", NewerAssetID: "skl-tenant-global",
		})
		assertStatusCode(t, "RecordSupersession mixed tenant-scoped vs env-scoped", err, 403, ErrorCodeCrossScopeBlocked)

		// Multi-env authorized caller still cannot link env-dev to env-prod.
		multiEnvAuth := NewAuthContext("usr-multi", "tenant-alpha", []string{"tenant-alpha"}, fullPerms...)
		multiEnvAuth.AuthorizedEnvironments = []string{"env-dev", "env-prod"}
		_, err = catSvc.RecordSupersession(ctx, multiEnvAuth, RecordSupersessionRequest{
			TenantRef: "tenant-alpha", OlderAssetID: "skl-dev-1", NewerAssetID: "skl-prod-1",
		})
		assertStatusCode(t, "RecordSupersession multi-env cross-env mismatch", err, 403, ErrorCodeCrossScopeBlocked)

		// GetSupersessionHistory never traverses into a foreign environment even if pre-seeded.
		devNode := createTestAsset("tenant-alpha", "hist-dev", "Hist Dev", AssetKindSkill, LifecycleStateDraft)
		devNode.EnvironmentID = "env-dev"
		devNode.Supersession.Supersedes = "hist-prod"
		prodNode := createTestAsset("tenant-alpha", "hist-prod", "Hist Prod", AssetKindSkill, LifecycleStateSuperseded)
		prodNode.EnvironmentID = "env-prod"
		prodNode.Supersession.IsSuperseded = true
		prodNode.Supersession.SupersededBy = "hist-dev"
		_ = catStore.Put(ctx, devNode)
		_ = catStore.Put(ctx, prodNode)

		histResp, err := catSvc.GetSupersessionHistory(ctx, devAuth, SupersessionHistoryRequest{TenantRef: "tenant-alpha", AssetID: "hist-dev"})
		if err != nil {
			t.Fatalf("GetSupersessionHistory env-dev failed: %v", err)
		}
		if len(histResp.Chain) != 1 || histResp.Chain[0].AssetID != "hist-dev" {
			t.Fatalf("GetSupersessionHistory leaked cross-env node: %+v", histResp.Chain)
		}
	})

	t.Run("3_TwoEnvironments_ToolInputAndOutputIsolation", func(t *testing.T) {
		// CAP-STD-003 ToolService
		_, err := toolSvc.InspectTool(ctx, &devAuth, "tenant-alpha", "tool-prod-immutable")
		assertStatusCode(t, "InspectTool cross-env", err, 404, ErrorCodeAssetNotFound)

		// Tenant-scoped tool IS visible to env-dev caller.
		if resp, err := toolSvc.InspectTool(ctx, &devAuth, "tenant-alpha", "tool-tenant-scoped"); err != nil || resp.Tool.ID != "tool-tenant-scoped" {
			t.Fatalf("expected tenant-scoped tool visible to env-dev caller, got resp=%v err=%v", resp, err)
		}

		// ValidateToolContract: stored foreign-env tool -> 404; inline foreign-env tool -> 403 cross-scope-blocked.
		_, err = toolSvc.ValidateToolContract(ctx, &devAuth, &ValidateToolContractRequest{TenantRef: "tenant-alpha", ToolID: "tool-prod-immutable"})
		assertStatusCode(t, "ValidateToolContract stored cross-env", err, 404, ErrorCodeAssetNotFound)
		_, err = toolSvc.ValidateToolContract(ctx, &devAuth, &ValidateToolContractRequest{
			TenantRef: "tenant-alpha",
			Tool:      &ToolDefinition{ID: "inline-prod", TenantID: "tenant-alpha", EnvironmentID: "env-prod", Name: "Inline", Purpose: "p"},
		})
		assertStatusCode(t, "ValidateToolContract inline cross-env", err, 403, ErrorCodeCrossScopeBlocked)

		// CreateDraftTool: explicit foreign env -> 403; omitted env -> inherits active caller env ("env-dev").
		_, err = toolSvc.CreateDraftTool(ctx, &devAuth, &CreateDraftToolRequest{
			TenantRef: "tenant-alpha", EnvironmentID: "env-prod", ID: "tool-bad-env", Name: "Bad", Purpose: "p",
		})
		assertStatusCode(t, "CreateDraftTool cross-env", err, 403, ErrorCodeCrossScopeBlocked)
		created, err := toolSvc.CreateDraftTool(ctx, &devAuth, &CreateDraftToolRequest{
			TenantRef: "tenant-alpha", ID: "tool-inherited-env", Name: "Inherited", Purpose: "Verify env inheritance",
			SupportedOperations: []string{"op"},
		})
		if err != nil || created.EnvironmentID != "env-dev" || len(created.AuditTrail) == 0 || created.AuditTrail[0].EnvironmentID != "env-dev" {
			t.Fatalf("CreateDraftTool should inherit active caller env-dev, got tool=%+v err=%v", created, err)
		}

		// UpdateDraftTool on foreign-env immutable tool returns uniform 404 (not 400 immutable-asset-mutation!).
		_, err = toolSvc.UpdateDraftTool(ctx, &devAuth, &UpdateDraftToolRequest{
			TenantRef: "tenant-alpha", ToolID: "tool-prod-immutable", Description: "probe",
		})
		assertStatusCode(t, "UpdateDraftTool cross-env anti-oracle", err, 404, ErrorCodeAssetNotFound)

		// SetRuntimeAvailability on foreign-env tool returns uniform 404.
		devHealthAuth := NewAuthContext("probe-dev", "tenant-alpha", nil, PermStudioLibraryRead).WithEnvironment("env-dev", "env-dev")
		devHealthCtx := WithAuthenticatedRuntimeHealthReporter(ctx, AuthenticatedRuntimeHealthReporter{
			ReporterID: "probe-dev", TenantID: "tenant-alpha", EnvironmentID: "env-dev", AuthoritativeSource: "probe",
		})
		err = toolSvc.SetRuntimeAvailability(devHealthCtx, &devHealthAuth, "tenant-alpha", "tool-prod-immutable", RuntimeAvailabilityStatus{
			IsAvailable: false, HealthStatus: "degraded", CheckedAt: now, AuthoritativeSource: "probe", EvidenceRef: "ev-1",
		})
		assertStatusCode(t, "SetRuntimeAvailability cross-env", err, 404, ErrorCodeAssetNotFound)

		// CAP-STD-004 ToolInputService: SuggestInputMapping rejects inline cross-env contract.
		_, err = inputSvc.SuggestInputMapping(ctx, &devAuth, &SuggestInputMappingRequest{
			TenantRef:       "tenant-alpha",
			Contract:        &ToolInputContract{ToolID: "t", ToolVersion: "1.0.0", TenantID: "tenant-alpha", EnvironmentID: "env-prod"},
			AvailableFields: []string{"target"},
		})
		assertStatusCode(t, "SuggestInputMapping inline cross-env", err, 403, ErrorCodeCrossScopeBlocked)

		// CAP-STD-005 ToolOutputService: cross-env inspect fails 404; mismatched env vs tenant-scoped tool fails 400 cross-scope-blocked.
		_, errEnv := outputSvc.InspectToolOutputContract(ctx, &devAuth, "tenant-alpha", "tool-prod-immutable", "corr-out-xenv")
		assertStatusCode(t, "InspectToolOutputContract cross-env", errEnv, 404, ErrorCodeAssetNotFound)
		mismatchContract := makeOutContract("tenant-alpha", "env-dev", "tool-tenant-scoped", "1.0.0")
		_, errEnv = outputSvc.RegisterOutputContract(ctx, &devAuth, mismatchContract, "corr-out-mismatch")
		assertStatusCode(t, "RegisterOutputContract env-mismatch on tenant-scoped tool", errEnv, 400, ErrorCodeCrossScopeBlocked)
	})

	t.Run("4_MissingEnvironment_NoImplicitWildcardFallback", func(t *testing.T) {
		// Unscoped caller (EnvironmentID=="" and AuthorizedEnvironments==nil) sees ONLY tenant-scoped objects, NEVER env-scoped ones.
		bResp, err := catSvc.Browse(ctx, unscopedAuth, BrowseRequest{TenantRef: "tenant-alpha"})
		if err != nil {
			t.Fatalf("Browse unscoped failed: %v", err)
		}
		if bResp.Pagination.TotalCount != 1 || bResp.Items[0].ID != "skl-tenant-global" {
			t.Fatalf("unscoped caller must only see tenant-scoped asset, got %+v", bResp.Items)
		}
		_, err = catSvc.Inspect(ctx, unscopedAuth, InspectRequest{TenantRef: "tenant-alpha", AssetID: "skl-prod-1"})
		assertStatusCode(t, "Inspect unscoped -> env-prod", err, 404, ErrorCodeAssetNotFound)
		_, err = toolSvc.InspectTool(ctx, &unscopedAuth, "tenant-alpha", "tool-prod-immutable")
		assertStatusCode(t, "InspectTool unscoped -> env-prod", err, 404, ErrorCodeAssetNotFound)
		_, err = toolSvc.CreateDraftTool(ctx, &unscopedAuth, &CreateDraftToolRequest{
			TenantRef: "tenant-alpha", EnvironmentID: "env-prod", ID: "tool-unscoped-try", Name: "Try", Purpose: "p",
		})
		assertStatusCode(t, "CreateDraftTool unscoped requesting env-prod", err, 403, ErrorCodeCrossScopeBlocked)

		// Unscoped caller cannot self-assign env-prod via ValidateInputBindingsRequest.EnvironmentID.
		_, err = inputSvc.ValidateInputBindings(ctx, &unscopedAuth, &ValidateInputBindingsRequest{
			TenantRef: "tenant-alpha", EnvironmentID: "env-prod", ToolID: "tool-prod-immutable", ToolVersion: "1.0.0",
		})
		assertStatusCode(t, "ValidateInputBindings unscoped self-asserted env", err, 403, ErrorCodeCrossScopeBlocked)

		// Unscoped caller cannot adopt env-prod inline contract in DeterministicValidateInputBindings.
		inlineProd := sampleToolInputContract("tenant-alpha", "tool-prod-inline")
		inlineProd.EnvironmentID = "env-prod"
		detOut := DeterministicValidateInputBindings(inlineProd, nil, ScopeFromAuth(&unscopedAuth), "corr-unscoped-inline")
		if detOut.Valid || detOut.State != ValidationStateCrossScopeBlocked {
			t.Fatalf("unscoped caller must not adopt env-prod inline contract, got %+v", detOut)
		}

		// Unscoped caller cannot inspect env-prod output contract, but CAN inspect tenant-scoped output contract.
		_, errEnv := outputSvc.InspectToolOutputContract(ctx, &unscopedAuth, "tenant-alpha", "tool-prod-immutable", "corr-out-unscoped")
		assertStatusCode(t, "InspectToolOutputContract unscoped -> env-prod", errEnv, 404, ErrorCodeAssetNotFound)
		if got, errEnv := outputSvc.InspectToolOutputContract(ctx, &unscopedAuth, "tenant-alpha", "tool-tenant-scoped", "corr-out-global"); errEnv != nil || got == nil {
			t.Fatalf("expected unscoped caller to inspect tenant-scoped output contract, got %v / %v", got, errEnv)
		}
	})

	t.Run("5_ForbiddenEnvironment_And_AuthorizationRevocation", func(t *testing.T) {
		// Active env not present in AuthorizedEnvironments fails closed at entry across all services.
		badActive := NewAuthContext("usr-bad", "tenant-alpha", []string{"tenant-alpha"}, fullPerms...).WithEnvironment("env-prod", "env-dev")
		_, err := catSvc.Browse(ctx, badActive, BrowseRequest{TenantRef: "tenant-alpha"})
		assertStatusCode(t, "Browse active env not in AuthorizedEnvironments", err, 403, ErrorCodeCrossScopeBlocked)
		_, err = toolSvc.InspectTool(ctx, &badActive, "tenant-alpha", "tool-prod-immutable")
		assertStatusCode(t, "InspectTool active env not in AuthorizedEnvironments", err, 403, ErrorCodeCrossScopeBlocked)
		_, errEnv := outputSvc.InspectToolOutputContract(ctx, &badActive, "tenant-alpha", "tool-prod-immutable", "corr-bad-active")
		assertStatusCode(t, "InspectToolOutputContract active env not in AuthorizedEnvironments", errEnv, 403, ErrorCodeCrossScopeBlocked)

		// Revocation scenario: caller starts authorized for [env-dev, env-prod], then loses env-prod.
		sessionAuth := NewAuthContext("usr-rev", "tenant-alpha", []string{"tenant-alpha"}, fullPerms...).WithEnvironment("env-prod", "env-dev", "env-prod")
		if _, err := catSvc.Inspect(ctx, sessionAuth, InspectRequest{TenantRef: "tenant-alpha", AssetID: "skl-prod-1"}); err != nil {
			t.Fatalf("pre-revocation Inspect should succeed: %v", err)
		}
		if _, err := toolSvc.InspectTool(ctx, &sessionAuth, "tenant-alpha", "tool-prod-immutable"); err != nil {
			t.Fatalf("pre-revocation InspectTool should succeed: %v", err)
		}
		// Revoke env-prod from AuthorizedEnvironments and switch caller to env-dev.
		revokedSameActive := sessionAuth.WithEnvironment("env-prod", "env-dev")
		_, err = catSvc.Inspect(ctx, revokedSameActive, InspectRequest{TenantRef: "tenant-alpha", AssetID: "skl-prod-1"})
		assertStatusCode(t, "post-revocation Inspect (stale active env)", err, 403, ErrorCodeCrossScopeBlocked)

		revokedSwitched := sessionAuth.WithEnvironment("env-dev", "env-dev")
		_, err = catSvc.Inspect(ctx, revokedSwitched, InspectRequest{TenantRef: "tenant-alpha", AssetID: "skl-prod-1"})
		assertStatusCode(t, "post-revocation Inspect (switched env)", err, 404, ErrorCodeAssetNotFound)
		_, err = toolSvc.InspectTool(ctx, &revokedSwitched, "tenant-alpha", "tool-prod-immutable")
		assertStatusCode(t, "post-revocation InspectTool", err, 404, ErrorCodeAssetNotFound)
	})

	t.Run("6_WildcardsAndInvalidEnvironmentSelectors", func(t *testing.T) {
		badEnvs := []string{"*", "%", "all", "ALL", "env-dev\n", "env-prod\x00"}
		for _, bad := range badEnvs {
			a := NewAuthContext("usr-wc", "tenant-alpha", []string{"tenant-alpha"}, fullPerms...).WithEnvironment(bad)
			_, err := catSvc.Browse(ctx, a, BrowseRequest{TenantRef: "tenant-alpha"})
			assertStatusCode(t, "Browse bad env "+bad, err, 403, ErrorCodeCrossScopeBlocked)
			_, err = toolSvc.InspectTool(ctx, &a, "tenant-alpha", "tool-dev-draft")
			assertStatusCode(t, "InspectTool bad env "+bad, err, 403, ErrorCodeCrossScopeBlocked)
			_, err = inputSvc.InspectToolInputContract(ctx, &a, "tenant-alpha", "tool-dev-draft")
			assertStatusCode(t, "InspectToolInputContract bad env "+bad, err, 403, ErrorCodeCrossScopeBlocked)
		}
		// Blank or wildcard entry in AuthorizedEnvironments fails closed.
		for _, badList := range [][]string{{"*"}, {"env-dev", " "}, {"env-dev", "all"}, {"env-dev\r"}} {
			a := NewAuthContext("usr-wclist", "tenant-alpha", []string{"tenant-alpha"}, fullPerms...)
			a.AuthorizedEnvironments = badList
			_, err := catSvc.Browse(ctx, a, BrowseRequest{TenantRef: "tenant-alpha"})
			assertStatusCode(t, "Browse bad AuthorizedEnvironments", err, 403, ErrorCodeCrossScopeBlocked)
		}
		// ValidateMSSPTenantSet trims authorized tenant entries.
		if errEnv := ValidateMSSPTenantSet([]string{"tenant-alpha"}, []string{" tenant-alpha "}, "corr-mssp-trim"); errEnv != nil {
			t.Fatalf("expected trimmed authorized tenant match, got %v", errEnv)
		}
	})

	t.Run("7_DistinctReadVsMutationPermissions", func(t *testing.T) {
		readOnlyDev := NewAuthContext("usr-ro", "tenant-alpha", []string{"tenant-alpha"}, PermStudioLibraryRead, PermStudioSkillRead).WithEnvironment("env-dev", "env-dev")
		// Reads in env-dev succeed.
		if _, err := catSvc.Inspect(ctx, readOnlyDev, InspectRequest{TenantRef: "tenant-alpha", AssetID: "skl-dev-1"}); err != nil {
			t.Fatalf("read-only Inspect in env-dev failed: %v", err)
		}
		if _, err := toolSvc.InspectTool(ctx, &readOnlyDev, "tenant-alpha", "tool-dev-draft"); err != nil {
			t.Fatalf("read-only InspectTool in env-dev failed: %v", err)
		}
		// Mutations in env-dev return 403 permission-denied.
		_, err := catSvc.AssignOwner(ctx, readOnlyDev, AssignOwnerRequest{
			TenantRef: "tenant-alpha", AssetID: "skl-dev-1", NewOwner: Owner{OwnerID: "x", OwnerName: "X", OwnerType: "user"},
		})
		assertStatusCode(t, "AssignOwner read-only", err, 403, ErrorCodePermissionDenied)
		_, err = catSvc.UpdateDraftMetadata(ctx, readOnlyDev, UpdateDraftMetadataRequest{
			TenantRef: "tenant-alpha", AssetID: "skl-dev-1", DisplayName: "Denied",
		})
		assertStatusCode(t, "UpdateDraftMetadata read-only", err, 403, ErrorCodePermissionDenied)
		_, err = toolSvc.CreateDraftTool(ctx, &readOnlyDev, &CreateDraftToolRequest{
			TenantRef: "tenant-alpha", EnvironmentID: "env-dev", Name: "Denied", Purpose: "p",
		})
		assertStatusCode(t, "CreateDraftTool read-only", err, 403, ErrorCodePermissionDenied)
		// Same read-only caller targeting env-prod gets uniform 404 (not 403) on AssignOwner.
		_, err = catSvc.AssignOwner(ctx, readOnlyDev, AssignOwnerRequest{
			TenantRef: "tenant-alpha", AssetID: "skl-prod-1", NewOwner: Owner{OwnerID: "x", OwnerName: "X", OwnerType: "user"},
		})
		assertStatusCode(t, "AssignOwner read-only cross-env anti-oracle", err, 404, ErrorCodeAssetNotFound)
	})

	t.Run("8_MSSPAuthorizedMultiTenantRead_And_9_CrossTenantMutationForbidden", func(t *testing.T) {
		msspAuth := NewAuthContext("usr-mssp", "tenant-alpha", []string{"tenant-alpha", "tenant-bravo"}, fullPerms...).WithEnvironment("env-prod", "env-prod")

		// Reads in tenant-alpha and tenant-bravo (env-prod) succeed.
		bBravo, err := catSvc.Browse(ctx, msspAuth, BrowseRequest{TenantRef: "tenant-bravo"})
		if err != nil || bBravo.Pagination.TotalCount != 1 || bBravo.Items[0].ID != "skl-bravo-prod" {
			t.Fatalf("MSSP Browse tenant-bravo env-prod expected only skl-bravo-prod, got resp=%+v err=%v", bBravo, err)
		}
		if resp, err := toolSvc.InspectTool(ctx, &msspAuth, "tenant-bravo", "tool-bravo-prod"); err != nil || resp.Tool.ID != "tool-bravo-prod" {
			t.Fatalf("MSSP InspectTool tenant-bravo env-prod failed: resp=%v err=%v", resp, err)
		}
		// Env-dev in tenant-bravo stays isolated even for authorized MSSP caller in env-prod.
		_, err = toolSvc.InspectTool(ctx, &msspAuth, "tenant-bravo", "tool-bravo-dev")
		assertStatusCode(t, "MSSP InspectTool cross-env in ATS tenant", err, 404, ErrorCodeAssetNotFound)
		// Non-ATS tenant-charlie is forbidden with 403.
		_, err = catSvc.Browse(ctx, msspAuth, BrowseRequest{TenantRef: "tenant-charlie"})
		assertStatusCode(t, "MSSP Browse unauthorized tenant-charlie", err, 403, ErrorCodeUnauthorizedTenantInSet)

		// ALL cross-tenant mutations targeting tenant-bravo are strictly forbidden even though tenant-bravo is in ATS!
		_, err = catSvc.AssignOwner(ctx, msspAuth, AssignOwnerRequest{
			TenantRef: "tenant-bravo", AssetID: "skl-bravo-prod", NewOwner: Owner{OwnerID: "x", OwnerName: "X", OwnerType: "user"},
		})
		assertStatusCode(t, "MSSP AssignOwner cross-tenant", err, 403, ErrorCodeCrossTenantMutationForbidden)

		_, err = catSvc.UpdateDraftMetadata(ctx, msspAuth, UpdateDraftMetadataRequest{
			TenantRef: "tenant-bravo", AssetID: "skl-bravo-prod", DisplayName: "Cross-tenant mutation",
		})
		assertStatusCode(t, "MSSP UpdateDraftMetadata cross-tenant", err, 403, ErrorCodeCrossTenantMutationForbidden)

		_, err = catSvc.RecordSupersession(ctx, msspAuth, RecordSupersessionRequest{
			TenantRef: "tenant-bravo", OlderAssetID: "skl-bravo-prod", NewerAssetID: "skl-bravo-dev",
		})
		assertStatusCode(t, "MSSP RecordSupersession cross-tenant", err, 403, ErrorCodeCrossTenantMutationForbidden)

		_, err = catSvc.ClonePreparation(ctx, msspAuth, ClonePreparationRequest{
			TenantRef: "tenant-bravo", TargetTenantRef: "tenant-bravo", SourceAssetID: "skl-bravo-prod",
		})
		assertStatusCode(t, "MSSP ClonePreparation outside active tenant", err, 403, ErrorCodeCrossTenantMutationForbidden)

		_, err = toolSvc.CreateDraftTool(ctx, &msspAuth, &CreateDraftToolRequest{
			TenantRef: "tenant-bravo", EnvironmentID: "env-prod", Name: "Foreign", Purpose: "p",
		})
		assertStatusCode(t, "MSSP CreateDraftTool cross-tenant", err, 403, ErrorCodeCrossTenantMutationForbidden)

		_, err = toolSvc.UpdateDraftTool(ctx, &msspAuth, &UpdateDraftToolRequest{
			TenantRef: "tenant-bravo", ToolID: "tool-bravo-prod", Description: "Foreign",
		})
		assertStatusCode(t, "MSSP UpdateDraftTool cross-tenant", err, 403, ErrorCodeCrossTenantMutationForbidden)

		err = toolSvc.SetRuntimeAvailability(ctx, &msspAuth, "tenant-bravo", "tool-bravo-prod", RuntimeAvailabilityStatus{
			IsAvailable: false, HealthStatus: "degraded", CheckedAt: now,
		})
		assertStatusCode(t, "MSSP SetRuntimeAvailability cross-tenant", err, 403, ErrorCodeCrossTenantMutationForbidden)

		_, err = inputSvc.PrepareCorrectedBindings(ctx, &msspAuth, &PrepareCorrectedBindingsRequest{
			TenantRef: "tenant-bravo", ToolID: "tool-bravo-prod", ToolVersion: "1.0.0",
		})
		assertStatusCode(t, "MSSP PrepareCorrectedBindings cross-tenant", err, 403, ErrorCodeCrossTenantMutationForbidden)

		_, errEnv := outputSvc.RegisterOutputContract(ctx, &msspAuth, makeOutContract("tenant-bravo", "env-prod", "tool-bravo-prod", "1.0.0"), "corr-mssp-out")
		assertStatusCode(t, "MSSP RegisterOutputContract cross-tenant", errEnv, 403, ErrorCodeCrossScopeBlocked)
	})
}

// TestREM01_L2HardeningRegressions covers every finding raised by L2 Round 1 (47fc2a60):
// P1-1 (unscoped caller + tenant-scoped tool + env-scoped bindings/secrets),
// P1-2 (unscoped caller + tenant-scoped output contract + env-scoped ArtifactRefs),
// P2-1 (whitespace control-rune laundering "\n"/"\r"/"\t" and ValidateEnvironmentContext),
// P2-2 (multi-env catalog cursor revocation when AuthorizedEnvironments shrinks),
// P2-3 (InspectToolOutputContract tool/contract environment drift),
// and cross-env enforcement on ValidateToolOutputContract / EvaluateTechnicalOutcome / ExplainToolError / PrepareConsumerOutputLink.
func TestREM01_L2HardeningRegressions(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()

	fullPerms := []string{
		PermStudioLibraryRead,
		PermStudioSkillRead,
		PermStudioArtifactManage,
		PermCmdrStudioVersionRead,
		PermInvestigateArtifactRead,
		PermGovernResultRead,
		PermCommandRead,
	}
	unscoped := NewAuthContext("usr-unscoped", "tenant-alpha", []string{"tenant-alpha"}, fullPerms...)
	devAuth := NewAuthContext("usr-dev", "tenant-alpha", []string{"tenant-alpha"}, fullPerms...).WithEnvironment("env-dev", "env-dev")
	prodAuth := NewAuthContext("usr-prod", "tenant-alpha", []string{"tenant-alpha"}, fullPerms...).WithEnvironment("env-prod", "env-prod")

	t.Run("P1_1_UnscopedCallerCannotBindOrProbeEnvScopedResourcesViaTenantScopedTool", func(t *testing.T) {
		toolStore := NewInMemoryToolStore()
		_ = toolStore.Put(ctx, &ToolDefinition{
			ID: "tool-global-refs", TenantID: "tenant-alpha", EnvironmentID: "",
			Name: "Global Ref Tool", Purpose: "Tenant-scoped tool with ref params",
			FunctionalState: ToolStateAvailableReference,
			Version:         VersionInfo{VersionID: "v1.0.0", SemVer: "1.0.0", CreatedAt: now, IsImmutable: true},
			ExecutionNature: ExecutionNatureDeterministic,
			InputContract: &ToolInputContract{
				ToolID: "tool-global-refs", ToolVersion: "1.0.0", TenantID: "tenant-alpha", EnvironmentID: "",
				Parameters: []InputParameterDefinition{
					{Name: "api_key", FunctionalType: FunctionalTypeSecretRef, Required: false},
					{Name: "host", FunctionalType: FunctionalTypeEntityRef, Required: false},
					{Name: "query", FunctionalType: FunctionalTypeQueryAssetRef, Required: false},
				},
			},
		})

		probeCount := 0
		secretAuth := stubSecretAuthorizer{
			fn: func(_ context.Context, _ SecretReferenceCheckRequest) (SecretReferenceCheckResult, error) {
				probeCount++
				return SecretReferenceCheckResult{
					Exists: true, Authorized: true, TenantID: "tenant-alpha", EnvironmentID: "env-prod", SecretType: "api-key",
				}, nil
			},
		}
		inputSvc := NewDefaultToolInputServiceWithAuthorizer(toolStore, secretAuth)

		// 1. Unscoped caller supplying env-prod EntityRef / QueryAssetRef / SecretRef is blocked BEFORE outbound probe.
		out1, err := inputSvc.ValidateInputBindings(ctx, &unscoped, &ValidateInputBindingsRequest{
			TenantRef: "tenant-alpha", ToolID: "tool-global-refs", ToolVersion: "1.0.0",
			Bindings: []InputBinding{
				{ParameterName: "api_key", SourceType: BindingSourceSecretRef, SecretRef: NewSecretReference("sec-prod", "tenant-alpha", "env-prod", "api-key")},
				{ParameterName: "host", SourceType: BindingSourceEntityRef, EntityRef: &EntityReference{RefID: "host-prod", Kind: "host", TenantID: "tenant-alpha", EnvironmentID: "env-prod"}},
				{ParameterName: "query", SourceType: BindingSourceAssetRef, QueryAssetRef: &QueryAssetReference{AssetID: "q-prod", TenantID: "tenant-alpha", EnvironmentID: "env-prod"}},
			},
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if out1.Valid || out1.State != ValidationStateCrossScopeBlocked || out1.InvocationReady || probeCount != 0 {
			t.Fatalf("P1-1 regression: unscoped caller bypassed env check or triggered probe (calls=%d): %+v", probeCount, out1)
		}

		// 2. Unscoped caller supplying blank-env SecretRef where Settings returns env-prod secret MUST still fail closed.
		out2, err := inputSvc.ValidateInputBindings(ctx, &unscoped, &ValidateInputBindingsRequest{
			TenantRef: "tenant-alpha", ToolID: "tool-global-refs", ToolVersion: "1.0.0",
			Bindings: []InputBinding{
				{ParameterName: "api_key", SourceType: BindingSourceSecretRef, SecretRef: NewSecretReference("sec-blank-to-prod", "tenant-alpha", "", "api-key")},
			},
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if out2.Valid || out2.State != ValidationStateCrossScopeBlocked || out2.InvocationReady || out2.SecretAuthorityVerified {
			t.Fatalf("P1-1 regression: unscoped caller accepted env-prod Settings response: %+v", out2)
		}

		// 3. Empty binding carrying env-prod metadata on unscoped caller is also cross-scope-blocked.
		out3, err := inputSvc.ValidateInputBindings(ctx, &unscoped, &ValidateInputBindingsRequest{
			TenantRef: "tenant-alpha", ToolID: "tool-global-refs", ToolVersion: "1.0.0",
			Bindings: []InputBinding{
				{ParameterName: "host", SourceType: BindingSourceEntityRef, EnvironmentID: "env-prod"},
			},
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if out3.Valid || out3.State != ValidationStateCrossScopeBlocked {
			t.Fatalf("P1-1 regression: empty binding env-prod not blocked for unscoped caller: %+v", out3)
		}
	})

	t.Run("P1_2_UnscopedCallerCannotSealEnvViaArtifactRefsInEvaluateTechnicalOutcome", func(t *testing.T) {
		toolStore := NewInMemoryToolStore()
		_ = toolStore.Put(ctx, &ToolDefinition{
			ID: "tool-global-out", TenantID: "tenant-alpha", EnvironmentID: "",
			Name: "Global Output Tool", Purpose: "Tenant-scoped output tool",
			FunctionalState: ToolStateAvailableReference,
			Version:         VersionInfo{VersionID: "v1.0.0", SemVer: "1.0.0", CreatedAt: now, IsImmutable: true},
			ExecutionNature: ExecutionNatureDeterministic,
		})
		outStore := NewInMemoryToolOutputContractStore()
		outSvc := NewDefaultToolOutputService(outStore, toolStore).WithToolCallProvenanceVerifier(echoToolCallVerifier{})

		c := sampleOutputContract("tenant-alpha", "")
		c.ToolID = "tool-global-out"
		c.ToolVersion = "1.0.0"
		if _, errEnv := outSvc.RegisterOutputContract(ctx, &unscoped, c, "corr-p12-reg"); errEnv != nil {
			t.Fatalf("register tenant-scoped contract failed: %v", errEnv)
		}

		prov := sampleProvenance("tenant-alpha", "", "corr-p12-eval")
		prov.ToolID = "tool-global-out"
		prov.ToolVersion = "1.0.0"
		prov.EnvironmentID = ""
		_, errEnv := outSvc.EvaluateTechnicalOutcome(ctx, &unscoped, "tenant-alpha", "tool-global-out", RawTechnicalOutputInput{
			State:          ToolExecStateComplete,
			StructuredData: map[string]any{"records": []string{"ok"}},
			ArtifactRefs: []OutputArtifactRef{
				{RefID: "art-prod-1", Kind: "log", TenantID: "tenant-alpha", EnvironmentID: "env-prod", Owner: "studio", ReadOnly: true},
			},
			Provenance: prov,
		}, nil)
		assertStatusCode(t, "P1-2 EvaluateTechnicalOutcome unscoped caller with env-prod artifact", errEnv, 403, ErrorCodeCrossScopeBlocked)

		// Cross-env checks for ValidateToolOutputContract, EvaluateTechnicalOutcome, ExplainToolError, PrepareConsumerOutputLink.
		prodC := sampleOutputContract("tenant-alpha", "env-prod")
		prodC.ToolID = "tool-prod-out"
		prodC.ToolVersion = "1.0.0"
		_ = toolStore.Put(ctx, &ToolDefinition{
			ID: "tool-prod-out", TenantID: "tenant-alpha", EnvironmentID: "env-prod",
			Name: "Prod Out Tool", Purpose: "p", FunctionalState: ToolStateAvailableReference,
			Version: VersionInfo{VersionID: "v1.0.0", SemVer: "1.0.0", CreatedAt: now, IsImmutable: true},
		})
		if _, errEnv := outSvc.RegisterOutputContract(ctx, &prodAuth, prodC, "corr-prod-reg"); errEnv != nil {
			t.Fatalf("register prod contract failed: %v", errEnv)
		}
		vRes, errEnv := outSvc.ValidateToolOutputContract(ctx, &devAuth, "tenant-alpha", &prodC, "corr-val-xenv")
		if errEnv != nil || vRes.Valid {
			t.Fatalf("ValidateToolOutputContract must mark cross-env contract invalid, got res=%+v err=%v", vRes, errEnv)
		}
		prodProv := sampleProvenance("tenant-alpha", "env-prod", "corr-prod-eval")
		prodProv.ToolID = "tool-prod-out"
		prodProv.ToolVersion = "1.0.0"
		prodOutcome, errEnv := outSvc.EvaluateTechnicalOutcome(ctx, &prodAuth, "tenant-alpha", "tool-prod-out", RawTechnicalOutputInput{
			State:          ToolExecStateFailed,
			StructuredData: map[string]any{"records": []string{}},
			Error:          &ExecutionError{Code: "DNS_TIMEOUT", Category: "timeout", Message: "timed out"},
			Provenance:     prodProv,
		}, nil)
		if errEnv != nil || prodOutcome == nil {
			t.Fatalf("prod EvaluateTechnicalOutcome failed: %v", errEnv)
		}
		_, errEnv = outSvc.ExplainToolError(ctx, &devAuth, "tenant-alpha", prodOutcome, &prodC)
		assertStatusCode(t, "ExplainToolError cross-env", errEnv, 403, ErrorCodeCrossScopeBlocked)
		_, errEnv = outSvc.PrepareConsumerOutputLink(ctx, &devAuth, ConsumerOutputLinkRequest{
			TenantRef: "tenant-alpha", EnvironmentRef: "env-prod", TargetProduct: "investigate",
			TargetObjectRef: "case-1", Outcome: prodOutcome, CorrelationID: "corr-prod-eval",
		})
		assertStatusCode(t, "PrepareConsumerOutputLink cross-env", errEnv, 403, ErrorCodeCrossScopeBlocked)
		// Whitespace control-rune in PrepareConsumerOutputLink EnvironmentRef fails closed (P2-1).
		_, errEnv = outSvc.PrepareConsumerOutputLink(ctx, &prodAuth, ConsumerOutputLinkRequest{
			TenantRef: "tenant-alpha", EnvironmentRef: "\n", TargetProduct: "investigate",
			TargetObjectRef: "case-1", Outcome: prodOutcome, CorrelationID: "corr-prod-eval",
		})
		assertStatusCode(t, "PrepareConsumerOutputLink newline env", errEnv, 403, ErrorCodeCrossScopeBlocked)
	})

	t.Run("P2_1_WhitespaceControlRuneLaunderingBlockedEverywhere", func(t *testing.T) {
		toolSvc := NewDefaultToolService(NewInMemoryToolStore())
		inputSvc := NewDefaultToolInputService(NewInMemoryToolStore())

		for _, ctrl := range []string{"\n", "\r", "\t", " \n "} {
			if EnvironmentVisibleToCaller(devAuth, ctrl) {
				t.Fatalf("EnvironmentVisibleToCaller laundered control rune %q", ctrl)
			}
			_, err := toolSvc.CreateDraftTool(ctx, &devAuth, &CreateDraftToolRequest{
				TenantRef: "tenant-alpha", EnvironmentID: ctrl, Name: "Ctrl", Purpose: "p",
			})
			assertStatusCode(t, "CreateDraftTool control env", err, 403, ErrorCodeCrossScopeBlocked)

			_, err = toolSvc.ValidateToolContract(ctx, &devAuth, &ValidateToolContractRequest{
				TenantRef: "tenant-alpha",
				Tool:      &ToolDefinition{ID: "t-ctrl", TenantID: "tenant-alpha", EnvironmentID: ctrl, Name: "Ctrl", Purpose: "p"},
			})
			assertStatusCode(t, "ValidateToolContract control env", err, 403, ErrorCodeCrossScopeBlocked)

			_, err = inputSvc.SuggestInputMapping(ctx, &devAuth, &SuggestInputMappingRequest{
				TenantRef:       "tenant-alpha",
				Contract:        &ToolInputContract{ToolID: "t", ToolVersion: "1.0.0", TenantID: "tenant-alpha", EnvironmentID: ctrl},
				AvailableFields: []string{"x"},
			})
			assertStatusCode(t, "SuggestInputMapping control env", err, 403, ErrorCodeCrossScopeBlocked)

			outCtrl := DeterministicValidateToolOutputContract(&ToolOutputContract{
				ToolID: "t", ToolVersion: "1.0.0", TenantID: "tenant-alpha", EnvironmentID: ctrl,
				Fields: []OutputFieldDefinition{{Name: "r", FunctionalType: "string"}},
			}, "corr-ctrl-out")
			if outCtrl.Valid {
				t.Fatalf("DeterministicValidateToolOutputContract laundered control env %q", ctrl)
			}

			// ScopeFromAuth preserves control runes and DeterministicValidateInputBindings rejects them.
			ctrlAuth := devAuth.WithEnvironment("env-dev" + ctrl)
			scope := ScopeFromAuth(&ctrlAuth)
			if !hasControlRune(scope.EnvironmentID) {
				t.Fatalf("ScopeFromAuth stripped control rune from %q", ctrlAuth.EnvironmentID)
			}
			inRes := DeterministicValidateInputBindings(sampleToolInputContract("tenant-alpha", "t"), nil, scope, "corr-ctrl-in")
			if inRes.Valid || inRes.State != ValidationStateCrossScopeBlocked {
				t.Fatalf("DeterministicValidateInputBindings did not reject control env %q: %+v", ctrl, inRes)
			}
		}
		// Bad AuthorizedEnvironments inside CallerScopeContext fails DeterministicValidateInputBindings.
		badScope := CallerScopeContext{TenantID: "tenant-alpha", AuthorizedEnvironments: []string{"*"}}
		if res := DeterministicValidateInputBindings(sampleToolInputContract("tenant-alpha", "t"), nil, badScope, "corr-bad-ae"); res.Valid || res.State != ValidationStateCrossScopeBlocked {
			t.Fatalf("expected wildcard AuthorizedEnvironments blocked in DeterministicValidateInputBindings, got %+v", res)
		}
	})

	t.Run("P2_2_MultiEnvCursorRevocationBinding", func(t *testing.T) {
		catStore := NewInMemoryStore()
		catSvc := NewCatalogService(catStore)
		for _, spec := range []struct{ id, env string }{
			{"a-1", ""}, {"a-2", "env-dev"}, {"a-3", "env-prod"},
		} {
			a := createTestAsset("tenant-alpha", spec.id, spec.id, AssetKindSkill, LifecycleStateDraft)
			a.EnvironmentID = spec.env
			a.UpdatedAt = now
			_ = catStore.Put(ctx, a)
		}
		multiAuth := NewAuthContext("usr-multi", "tenant-alpha", []string{"tenant-alpha"}, fullPerms...)
		multiAuth.AuthorizedEnvironments = []string{"env-dev", "env-prod"}
		page1, err := catSvc.Browse(ctx, multiAuth, BrowseRequest{TenantRef: "tenant-alpha", Limit: 1, SortField: "id", SortDirection: "asc"})
		if err != nil || page1.Pagination.CursorNext == "" {
			t.Fatalf("multi-env Browse page 1 failed: %v", err)
		}
		// Revoke env-prod while keeping EnvironmentID == "": replaying cursor MUST fail with 400 invalid-cursor.
		revokedMulti := NewAuthContext("usr-multi", "tenant-alpha", []string{"tenant-alpha"}, fullPerms...)
		revokedMulti.AuthorizedEnvironments = []string{"env-dev"}
		_, curErr := catSvc.Browse(ctx, revokedMulti, BrowseRequest{
			TenantRef: "tenant-alpha", Limit: 1, SortField: "id", SortDirection: "asc", Cursor: page1.Pagination.CursorNext,
		})
		assertStatusCode(t, "P2-2 revoked multi-env cursor replay", curErr, 400, ErrorCodeInvalidCursor)
	})

	t.Run("P2_3_InspectToolOutputContractRejectsToolContractEnvDrift", func(t *testing.T) {
		toolStore := NewInMemoryToolStore()
		outStore := NewInMemoryToolOutputContractStore()
		outSvc := NewDefaultToolOutputService(outStore, toolStore).WithToolCallProvenanceVerifier(echoToolCallVerifier{})

		_ = toolStore.Put(ctx, &ToolDefinition{
			ID: "tool-drift", TenantID: "tenant-alpha", EnvironmentID: "env-prod",
			Name: "Drift Tool", Purpose: "p", FunctionalState: ToolStateAvailableReference,
			Version: VersionInfo{VersionID: "v1.0.0", SemVer: "1.0.0", CreatedAt: now, IsImmutable: true},
		})
		driftedContract := sampleOutputContract("tenant-alpha", "env-dev")
		driftedContract.ToolID = "tool-drift"
		driftedContract.ToolVersion = "1.0.0"
		if err := outStore.Put(ctx, driftedContract); err != nil {
			t.Fatalf("seed drifted contract failed: %v", err)
		}
		multiAuth := NewAuthContext("usr-multi", "tenant-alpha", []string{"tenant-alpha"}, fullPerms...)
		multiAuth.AuthorizedEnvironments = []string{"env-dev", "env-prod"}
		_, errEnv := outSvc.InspectToolOutputContract(ctx, &multiAuth, "tenant-alpha", "tool-drift", "corr-drift-404")
		assertStatusCode(t, "P2-3 InspectToolOutputContract env drift", errEnv, 404, ErrorCodeAssetNotFound)
	})
}
