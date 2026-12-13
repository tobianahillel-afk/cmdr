package studiocatalog

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
)

type stubSecretAuthorizer struct {
	fn func(ctx context.Context, req SecretReferenceCheckRequest) (SecretReferenceCheckResult, error)
}

func (s stubSecretAuthorizer) VerifySecretReference(ctx context.Context, req SecretReferenceCheckRequest) (SecretReferenceCheckResult, error) {
	return s.fn(ctx, req)
}

func TestCAPSTD004_A_EnvironmentIsolationAndScopePropagation(t *testing.T) {
	auth := NewAuthContext("analyst-1", "tenant-alpha", []string{"tenant-alpha"}, PermStudioLibraryRead).
		WithEnvironment("env-dev", "env-dev", "env-staging")
	scope := ScopeFromAuth(&auth)
	if scope.EnvironmentID != "env-dev" || len(scope.AuthorizedEnvironments) != 2 {
		t.Fatalf("ScopeFromAuth did not propagate environment context: %+v", scope)
	}
	if empty := ScopeFromAuth(nil); empty.EnvironmentID != "" || empty.TenantID != "" {
		t.Fatalf("expected empty CallerScopeContext for nil auth, got %+v", empty)
	}
	// Mutating copied slice must not mutate AuthContext.
	scope.AuthorizedEnvironments[0] = "env-prod"
	if auth.AuthorizedEnvironments[0] != "env-dev" {
		t.Fatal("ScopeFromAuth aliased AuthorizedEnvironments")
	}

	contract := &ToolInputContract{
		ToolID:        "tool-env-iso",
		ToolVersion:   "1.0.0",
		TenantID:      "tenant-alpha",
		EnvironmentID: "env-dev",
		Parameters: []InputParameterDefinition{
			{Name: "api_key", FunctionalType: FunctionalTypeSecretRef, Required: true, SecretRefPolicy: &SecretRefPolicy{AllowedSecretTypes: []string{"api-key"}}},
			{Name: "target_entity", FunctionalType: FunctionalTypeEntityRef, Required: true, EntityScope: &EntityScope{ExpectedTenant: "tenant-alpha", ExpectedEnvironment: "env-dev", TargetKind: "host"}},
			{Name: "saved_query", FunctionalType: FunctionalTypeQueryAssetRef, Required: true},
			{Name: "mode", FunctionalType: FunctionalTypeString, Required: true},
		},
	}

	validBindings := func() []InputBinding {
		return []InputBinding{
			{ParameterName: "api_key", SourceType: BindingSourceSecretRef, EnvironmentID: "env-dev", SecretRef: NewSecretReference("sec-dev", "tenant-alpha", "env-dev", "api-key")},
			{ParameterName: "target_entity", SourceType: BindingSourceEntityRef, EnvironmentID: "env-dev", EntityRef: &EntityReference{RefID: "host-1", Kind: "host", TenantID: "tenant-alpha", EnvironmentID: "env-dev"}},
			{ParameterName: "saved_query", SourceType: BindingSourceAssetRef, EnvironmentID: "env-dev", QueryAssetRef: &QueryAssetReference{AssetID: "q-1", TenantID: "tenant-alpha", EnvironmentID: "env-dev"}},
			{ParameterName: "mode", SourceType: BindingSourceLiteral, EnvironmentID: "env-dev", Value: "fast"},
		}
	}

	okScope := CallerScopeContext{PrincipalID: "a1", TenantID: "tenant-alpha", EnvironmentID: "env-dev", AuthorizedEnvironments: []string{"env-dev", "env-staging"}}
	okOut := DeterministicValidateInputBindings(contract, validBindings(), okScope, "corr-env-ok")
	if !okOut.Valid || okOut.CallerEnvironmentID != "env-dev" {
		t.Fatalf("expected matching env-dev bindings to pass, got valid=%v issues=%+v", okOut.Valid, okOut.Issues)
	}

	// Cross-environment binding even into an environment present in AuthorizedEnvironments must fail closed (dev != staging).
	t.Run("secret cross-env blocked", func(t *testing.T) {
		b := validBindings()
		b[0].SecretRef.EnvironmentID = "env-prod"
		out := DeterministicValidateInputBindings(contract, b, okScope, "corr-sec-env")
		if out.Valid || out.State != ValidationStateCrossScopeBlocked {
			t.Fatalf("expected cross-scope-blocked for prod secret in dev scope, got %+v", out)
		}
	})
	t.Run("secret missing env when caller scoped blocked", func(t *testing.T) {
		b := validBindings()
		b[0].SecretRef.EnvironmentID = ""
		out := DeterministicValidateInputBindings(contract, b, okScope, "corr-sec-noenv")
		if out.Valid || out.State != ValidationStateCrossScopeBlocked {
			t.Fatalf("expected cross-scope-blocked for unscoped secret in dev scope, got %+v", out)
		}
	})
	t.Run("entity cross-env and missing kind blocked", func(t *testing.T) {
		b := validBindings()
		b[1].EntityRef.EnvironmentID = "env-staging"
		b[1].EntityRef.Kind = ""
		out := DeterministicValidateInputBindings(contract, b, okScope, "corr-ent-env")
		if out.Valid || out.State != ValidationStateCrossScopeBlocked {
			t.Fatalf("expected cross-scope-blocked for staging entity in dev scope, got %+v", out)
		}
	})
	t.Run("query asset cross-env blocked", func(t *testing.T) {
		b := validBindings()
		b[2].QueryAssetRef.EnvironmentID = "env-prod"
		out := DeterministicValidateInputBindings(contract, b, okScope, "corr-q-env")
		if out.Valid || out.State != ValidationStateCrossScopeBlocked {
			t.Fatalf("expected cross-scope-blocked for prod query asset in dev scope, got %+v", out)
		}
	})
	t.Run("binding-level cross-env and cross-tenant and wildcards blocked", func(t *testing.T) {
		b := validBindings()
		b[3].EnvironmentID = "env-prod"
		b[3].TenantID = "tenant-bravo"
		out := DeterministicValidateInputBindings(contract, b, okScope, "corr-b-scope")
		if out.Valid || out.State != ValidationStateCrossScopeBlocked {
			t.Fatalf("expected cross-scope-blocked for cross-scope literal binding, got %+v", out)
		}
		b2 := validBindings()
		b2[3].TenantID = "*"
		b2[3].EnvironmentID = "ALL"
		b2[0].SecretRef.TenantID = "%"
		b2[1].EntityRef.TenantID = "*"
		b2[2].QueryAssetRef.TenantID = "all"
		out2 := DeterministicValidateInputBindings(contract, b2, okScope, "corr-b-wild")
		if out2.Valid || out2.State != ValidationStateCrossScopeBlocked {
			t.Fatalf("expected cross-scope-blocked for wildcard scopes, got %+v", out2)
		}
	})
	t.Run("contract env mismatch and wildcard blocked", func(t *testing.T) {
		prodContract := contract.Clone()
		prodContract.EnvironmentID = "env-prod"
		out := DeterministicValidateInputBindings(prodContract, validBindings(), okScope, "corr-c-env")
		if out.Valid || out.State != ValidationStateCrossScopeBlocked {
			t.Fatalf("expected cross-scope-blocked for prod contract in dev scope, got %+v", out)
		}
		wildContract := contract.Clone()
		wildContract.TenantID = "*"
		outW := DeterministicValidateInputBindings(wildContract, validBindings(), okScope, "corr-c-wild")
		if outW.Valid || outW.State != ValidationStateCrossScopeBlocked {
			t.Fatalf("expected cross-scope-blocked for wildcard contract tenant, got %+v", outW)
		}
	})
	t.Run("caller wildcard env, unauthorized env, and active tenant outside ATS blocked", func(t *testing.T) {
		badWild := CallerScopeContext{TenantID: "tenant-alpha", EnvironmentID: "*"}
		if out := DeterministicValidateInputBindings(contract, validBindings(), badWild, "c1"); out.Valid || out.State != ValidationStateInvalid {
			t.Fatalf("expected invalid for wildcard caller env, got %+v", out)
		}
		badUnauthEnv := CallerScopeContext{TenantID: "tenant-alpha", EnvironmentID: "env-prod", AuthorizedEnvironments: []string{"env-dev"}}
		if out := DeterministicValidateInputBindings(contract, validBindings(), badUnauthEnv, "c2"); out.Valid || out.State != ValidationStateCrossScopeBlocked {
			t.Fatalf("expected cross-scope-blocked for unauthorized caller env, got %+v", out)
		}
		badATS := CallerScopeContext{TenantID: "tenant-alpha", AuthorizedTenants: []string{"tenant-bravo"}}
		if out := DeterministicValidateInputBindings(contract, validBindings(), badATS, "c3"); out.Valid || out.State != ValidationStateCrossScopeBlocked {
			t.Fatalf("expected cross-scope-blocked when active tenant is outside authorized_tenants, got %+v", out)
		}
	})
	t.Run("optional default reference cross-env blocked", func(t *testing.T) {
		defContract := &ToolInputContract{
			ToolID:      "tool-def-env",
			ToolVersion: "1.0.0",
			TenantID:    "tenant-alpha",
			Parameters: []InputParameterDefinition{
				{
					Name:           "opt_sec",
					FunctionalType: FunctionalTypeSecretRef,
					Required:       false,
					DefaultValue:   NewSecretReference("sec-prod-def", "tenant-alpha", "env-prod", "api-key"),
				},
			},
		}
		out := DeterministicValidateInputBindings(defContract, nil, okScope, "c-def-env")
		if out.Valid || out.State != ValidationStateCrossScopeBlocked {
			t.Fatalf("expected cross-scope-blocked for optional prod secret default in dev scope, got %+v", out)
		}
	})
	t.Run("blank secret type rejected when AllowedSecretTypes configured", func(t *testing.T) {
		b := validBindings()
		b[0].SecretRef.SecretType = ""
		out := DeterministicValidateInputBindings(contract, b, okScope, "c-blank-st")
		if out.Valid || out.State != ValidationStateRestrictedInput {
			t.Fatalf("expected restricted-input for blank secret_type under AllowedSecretTypes policy, got %+v", out)
		}
	})
}

func TestCAPSTD004_B_VersionPinningAndContractAuthority(t *testing.T) {
	store := NewInMemoryToolStore()
	ctx := context.Background()
	tool := &ToolDefinition{
		ID:              "tool-pinned",
		TenantID:        "tenant-alpha",
		EnvironmentID:   "env-dev",
		Name:            "Pinned Tool",
		Purpose:         "Verify authoritative store validation",
		Version:         VersionInfo{VersionID: "v2.1.0", SemVer: "2.1.0", IsImmutable: true},
		FunctionalState: ToolStateAvailableReference,
		ExecutionNature: ExecutionNatureDeterministic,
		Parameters:      []Parameter{{Name: "host", Type: "string", Required: true}},
	}
	if err := store.Put(ctx, tool); err != nil {
		t.Fatalf("seed tool failed: %v", err)
	}
	svc := NewDefaultToolInputService(store)
	auth := NewAuthContext("user-1", "tenant-alpha", []string{"tenant-alpha"}, PermStudioLibraryRead).WithEnvironment("env-dev")
	bindings := []InputBinding{{ParameterName: "host", SourceType: BindingSourceLiteral, Value: "app.internal"}}

	// Authoritative call without ToolVersion must be rejected.
	if _, err := svc.ValidateInputBindings(ctx, &auth, &ValidateInputBindingsRequest{
		TenantRef: "tenant-alpha",
		ToolID:    "tool-pinned",
		Bindings:  bindings,
	}); err == nil {
		t.Fatal("expected authoritative ValidateInputBindings without tool_version to fail")
	}

	// Authoritative call with mismatched env header rejected.
	if _, err := svc.ValidateInputBindings(ctx, &auth, &ValidateInputBindingsRequest{
		TenantRef:     "tenant-alpha",
		EnvironmentID: "env-prod",
		ToolID:        "tool-pinned",
		ToolVersion:   "2.1.0",
		Bindings:      bindings,
	}); err == nil {
		t.Fatal("expected environment mismatch between req and auth to fail")
	}

	// Wildcard environment or unauthorized env in request rejected.
	authMulti := NewAuthContext("user-1", "tenant-alpha", []string{"tenant-alpha"}, PermStudioLibraryRead)
	authMulti.AuthorizedEnvironments = []string{"env-dev"}
	if _, err := svc.ValidateInputBindings(ctx, &authMulti, &ValidateInputBindingsRequest{
		TenantRef:     "tenant-alpha",
		EnvironmentID: "env-prod",
		ToolID:        "tool-pinned",
		ToolVersion:   "2.1.0",
		Bindings:      bindings,
	}); err == nil {
		t.Fatal("expected unauthorized request environment to fail")
	}
	if _, err := svc.ValidateInputBindings(ctx, &authMulti, &ValidateInputBindingsRequest{
		TenantRef:     "tenant-alpha",
		EnvironmentID: "*",
		ToolID:        "tool-pinned",
		ToolVersion:   "2.1.0",
		Bindings:      bindings,
	}); err == nil {
		t.Fatal("expected wildcard request environment to fail")
	}

	// MSSP active tenant missing from ATS rejected at service boundary.
	badAuth := NewAuthContext("user-1", "tenant-alpha", []string{"tenant-bravo"}, PermStudioLibraryRead)
	if _, err := svc.ValidateInputBindings(ctx, &badAuth, &ValidateInputBindingsRequest{
		TenantRef:   "tenant-bravo",
		ToolID:      "tool-pinned",
		ToolVersion: "2.1.0",
		Bindings:    bindings,
	}); err == nil {
		t.Fatal("expected active tenant outside authorized_tenant_set to fail")
	}

	// Authoritative call with matching exact ToolID and ToolVersion is canonical-store + authoritative + invocation_ready (no secret params).
	out, err := svc.ValidateInputBindings(ctx, &auth, &ValidateInputBindingsRequest{
		TenantRef:   "tenant-alpha",
		ToolID:      "tool-pinned",
		ToolVersion: "2.1.0",
		Bindings:    bindings,
	})
	if err != nil {
		t.Fatalf("expected authoritative validation to succeed, got %v", err)
	}
	if !out.Valid || out.ContractAuthority != ContractAuthorityCanonicalStore || out.ValidationMode != ValidationModeAuthoritative || !out.InvocationReady {
		t.Fatalf("unexpected authoritative outcome metadata: %+v", out)
	}

	// Inline caller-supplied contract is strictly draft-preview and InvocationReady=false.
	inline := &ToolInputContract{
		ToolID:      "tool-pinned",
		ToolVersion: "2.1.0",
		TenantID:    "tenant-alpha",
		Parameters:  []InputParameterDefinition{{Name: "host", FunctionalType: FunctionalTypeString, Required: true}},
	}
	preview, err := svc.ValidateInputBindings(ctx, &auth, &ValidateInputBindingsRequest{
		TenantRef:   "tenant-alpha",
		ToolID:      "tool-pinned",
		ToolVersion: "2.1.0",
		Contract:    inline,
		Bindings:    bindings,
	})
	if err != nil {
		t.Fatalf("expected draft-preview validation to succeed, got %v", err)
	}
	if !preview.Valid || preview.ContractAuthority != ContractAuthorityCallerDraft || preview.ValidationMode != ValidationModeDraftPreview || preview.InvocationReady {
		t.Fatalf("inline contract must remain draft-preview and invocation_ready=false, got %+v", preview)
	}

	// RequireAuthoritative rejects inline caller-supplied contract.
	if _, err := svc.ValidateInputBindings(ctx, &auth, &ValidateInputBindingsRequest{
		TenantRef:            "tenant-alpha",
		ToolID:               "tool-pinned",
		ToolVersion:          "2.1.0",
		Contract:             inline,
		RequireAuthoritative: true,
		Bindings:             bindings,
	}); err == nil {
		t.Fatal("expected RequireAuthoritative with inline contract to fail")
	}

	// Inline contract with both tool_version and req.ToolVersion empty is rejected.
	if _, err := svc.ValidateInputBindings(ctx, &auth, &ValidateInputBindingsRequest{
		TenantRef: "tenant-alpha",
		ToolID:    "tool-pinned",
		Contract:  &ToolInputContract{ToolID: "tool-pinned", TenantID: "tenant-alpha"},
	}); err == nil {
		t.Fatal("expected missing tool_version on both req and inline contract to fail")
	}
	if _, err := svc.ValidateInputBindings(ctx, &auth, &ValidateInputBindingsRequest{
		TenantRef:   "tenant-alpha",
		ToolVersion: "1.0.0",
		Contract:    &ToolInputContract{TenantID: "tenant-alpha"},
	}); err == nil {
		t.Fatal("expected missing tool_id on both req and inline contract to fail")
	}
	// Stored contract with blank version cannot pass authoritative validation.
	_ = store.Put(ctx, &ToolDefinition{
		ID: "tool-unversioned", TenantID: "tenant-alpha", Name: "NoVer", Purpose: "p",
		FunctionalState: ToolStateDraft,
		InputContract:   &ToolInputContract{ToolID: "tool-unversioned", ToolVersion: "", TenantID: "tenant-alpha"},
	})
	if _, err := svc.ValidateInputBindings(ctx, &auth, &ValidateInputBindingsRequest{
		TenantRef: "tenant-alpha", ToolID: "tool-unversioned", ToolVersion: "1.0.0",
	}); err == nil {
		t.Fatal("expected authoritative validation against unversioned stored contract to fail")
	}
}

func TestCAPSTD004_C_DuplicateBlankAndUnknownBindingsRejected(t *testing.T) {
	contract := &ToolInputContract{
		ToolID:      "tool-strict",
		ToolVersion: "1.0.0",
		TenantID:    "tenant-alpha",
		Parameters: []InputParameterDefinition{
			{Name: "host", FunctionalType: FunctionalTypeString, Required: true},
		},
	}
	scope := CallerScopeContext{TenantID: "tenant-alpha"}
	sentinelSecret := "SYNTHETIC_UNKNOWN_SECRET_XYZ_987"

	out := DeterministicValidateInputBindings(contract, []InputBinding{
		{ParameterName: "host", SourceType: BindingSourceLiteral, Value: "first.internal"},
		{ParameterName: " host ", SourceType: BindingSourceLiteral, Value: "second.internal"},
		{ParameterName: "undeclared_token", SourceType: BindingSourceLiteral, Value: sentinelSecret, IsSensitive: true},
		{ParameterName: "   ", SourceType: BindingSourceLiteral, Value: "blank"},
	}, scope, "corr-strict")
	if out.Valid || out.State != ValidationStateInvalid {
		t.Fatalf("expected invalid outcome for duplicate/unknown/blank bindings, got %+v", out)
	}
	raw, _ := json.Marshal(out)
	if strings.Contains(string(raw), sentinelSecret) {
		t.Fatal("unknown sensitive binding value leaked into validation outcome JSON")
	}
	if !strings.Contains(string(raw), "Duplicate input binding") || !strings.Contains(string(raw), "Unknown input binding") {
		t.Fatalf("expected explicit duplicate and unknown diagnostics, got %s", string(raw))
	}

	// Duplicate/blank contract parameter declarations are also rejected.
	badContract := &ToolInputContract{
		ToolID:      "",
		ToolVersion: "1.0.0",
		TenantID:    "tenant-alpha",
		Parameters: []InputParameterDefinition{
			{Name: "", FunctionalType: FunctionalTypeString},
			{Name: "dup", FunctionalType: FunctionalTypeString},
			{Name: "dup", FunctionalType: FunctionalTypeString},
		},
	}
	if bOut := DeterministicValidateInputBindings(badContract, nil, scope, "corr-bad-c"); bOut.Valid {
		t.Fatal("expected blank tool_id and blank/duplicate contract params to fail")
	}

	// PrepareCorrectedBindings rejects duplicates/blank within BaseBindings or Corrections.
	svc := NewDefaultToolInputService(NewInMemoryToolStore())
	auth := NewAuthContext("u1", "tenant-alpha", []string{"tenant-alpha"}, PermStudioLibraryRead)
	dupCases := []PrepareCorrectedBindingsRequest{
		{TenantRef: "tenant-alpha", ToolID: "tool-strict", Contract: contract, BaseBindings: []InputBinding{{ParameterName: ""}}},
		{TenantRef: "tenant-alpha", ToolID: "tool-strict", Contract: contract, BaseBindings: []InputBinding{{ParameterName: "host", Value: "a"}, {ParameterName: "host", Value: "b"}}},
		{TenantRef: "tenant-alpha", ToolID: "tool-strict", Contract: contract, Corrections: []InputBinding{{ParameterName: " "}}},
		{TenantRef: "tenant-alpha", ToolID: "tool-strict", Contract: contract, Corrections: []InputBinding{{ParameterName: "host", Value: "a"}, {ParameterName: "host", Value: "b"}}},
	}
	for i, req := range dupCases {
		r := req
		if _, err := svc.PrepareCorrectedBindings(ctxBackground(), &auth, &r); err == nil {
			t.Fatalf("case %d: expected PrepareCorrectedBindings to reject blank/duplicate bindings", i)
		}
	}
}

func TestCAPSTD004_D_SecretReferenceAuthorizerFailClosedAndVerified(t *testing.T) {
	store := NewInMemoryToolStore()
	ctx := context.Background()
	tool := &ToolDefinition{
		ID:              "tool-sec-auth",
		TenantID:        "tenant-alpha",
		EnvironmentID:   "env-dev",
		Name:            "Vault Tool",
		Purpose:         "Calls API via opaque Settings secret ref",
		Version:         VersionInfo{VersionID: "v1.0.0", SemVer: "1.0.0", IsImmutable: true},
		FunctionalState: ToolStateAvailableReference,
		InputContract: &ToolInputContract{
			ToolID:        "tool-sec-auth",
			ToolVersion:   "1.0.0",
			TenantID:      "tenant-alpha",
			EnvironmentID: "env-dev",
			Parameters: []InputParameterDefinition{
				{
					Name:           "api_key",
					FunctionalType: FunctionalTypeSecretRef,
					Required:       true,
					SecretRefPolicy: &SecretRefPolicy{
						AllowedSecretTypes: []string{"api-key"},
						RequiredScope:      "read:alerts",
					},
				},
			},
		},
	}
	if err := store.Put(ctx, tool); err != nil {
		t.Fatalf("seed tool failed: %v", err)
	}
	auth := NewAuthContext("u1", "tenant-alpha", []string{"tenant-alpha"}, PermStudioLibraryRead).WithEnvironment("env-dev")
	bindings := []InputBinding{
		{ParameterName: "api_key", SourceType: BindingSourceSecretRef, SecretRef: NewSecretReference("sec-1", "tenant-alpha", "env-dev", "api-key")},
	}

	// 1. Nil authorizer fails closed on authoritative canonical-store validation.
	noAuthSvc := NewDefaultToolInputService(store)
	outNoAuth, err := noAuthSvc.ValidateInputBindings(ctx, &auth, &ValidateInputBindingsRequest{
		TenantRef: "tenant-alpha", ToolID: "tool-sec-auth", ToolVersion: "1.0.0", Bindings: bindings,
	})
	if err != nil {
		t.Fatalf("unexpected error envelope: %v", err)
	}
	if outNoAuth.Valid || outNoAuth.State != ValidationStateRestrictedInput || outNoAuth.SecretAuthorityVerified || outNoAuth.InvocationReady {
		t.Fatalf("expected fail-closed restricted-input when no SecretReferenceAuthorizer configured, got %+v", outNoAuth)
	}

	// 2. Nil authorizer on draft-preview remains structural preview only with InvocationReady=false and SecretAuthorityVerified=false.
	previewOut, err := noAuthSvc.ValidateInputBindings(ctx, &auth, &ValidateInputBindingsRequest{
		TenantRef: "tenant-alpha", ToolID: "tool-sec-auth", ToolVersion: "1.0.0", Contract: tool.InputContract, Bindings: bindings,
	})
	if err != nil || !previewOut.Valid || previewOut.SecretAuthorityVerified || previewOut.InvocationReady {
		t.Fatalf("expected valid non-authoritative preview with unverified secret authority, got err=%v out=%+v", err, previewOut)
	}

	// 3. Authorizer verifying existence, authorization, freshness, tenant, env, and type yields InvocationReady=true.
	okSvc := NewDefaultToolInputServiceWithAuthorizer(store, stubSecretAuthorizer{
		fn: func(ctx context.Context, req SecretReferenceCheckRequest) (SecretReferenceCheckResult, error) {
			if req.Owner != "Settings" || req.RequiredScope != "read:alerts" {
				return SecretReferenceCheckResult{}, fmt.Errorf("unexpected check request: %+v", req)
			}
			return SecretReferenceCheckResult{
				Exists: true, Authorized: true, TenantID: "tenant-alpha", EnvironmentID: "env-dev", SecretType: "api-key",
			}, nil
		},
	})
	okOut, err := okSvc.ValidateInputBindings(ctx, &auth, &ValidateInputBindingsRequest{
		TenantRef: "tenant-alpha", ToolID: "tool-sec-auth", ToolVersion: "1.0.0", Bindings: bindings,
	})
	if err != nil || !okOut.Valid || !okOut.SecretAuthorityVerified || !okOut.InvocationReady {
		t.Fatalf("expected authoritative secret verification to succeed, got err=%v out=%+v", err, okOut)
	}

	// 4. Authorizer error must fail closed without leaking provider error payload.
	leakedErrSecret := "SYNTHETIC_PROVIDER_RAW_SECRET_LEAK"
	errSvc := NewDefaultToolInputServiceWithAuthorizer(store, stubSecretAuthorizer{
		fn: func(context.Context, SecretReferenceCheckRequest) (SecretReferenceCheckResult, error) {
			return SecretReferenceCheckResult{}, errors.New("backend failure: " + leakedErrSecret)
		},
	})
	errOut, err := errSvc.ValidateInputBindings(ctx, &auth, &ValidateInputBindingsRequest{
		TenantRef: "tenant-alpha", ToolID: "tool-sec-auth", ToolVersion: "1.0.0", Bindings: bindings,
	})
	if err != nil || errOut.Valid || errOut.State != ValidationStateRestrictedInput || errOut.InvocationReady {
		t.Fatalf("expected restricted-input on authorizer error, got err=%v out=%+v", err, errOut)
	}
	if raw, _ := json.Marshal(errOut); strings.Contains(string(raw), leakedErrSecret) {
		t.Fatal("authorizer error string leaked into InputValidationOutcome")
	}

	// 5. Missing, revoked, unauthorized, wrong-tenant, wrong-env, and wrong-type responses all fail closed.
	failResults := []struct {
		name  string
		res   SecretReferenceCheckResult
		state ValidationState
	}{
		{"missing", SecretReferenceCheckResult{Exists: false, Authorized: true, TenantID: "tenant-alpha", EnvironmentID: "env-dev", SecretType: "api-key"}, ValidationStateRestrictedInput},
		{"revoked", SecretReferenceCheckResult{Exists: true, Authorized: true, Revoked: true, TenantID: "tenant-alpha", EnvironmentID: "env-dev", SecretType: "api-key"}, ValidationStateRestrictedInput},
		{"unauthorized", SecretReferenceCheckResult{Exists: true, Authorized: false, TenantID: "tenant-alpha", EnvironmentID: "env-dev", SecretType: "api-key"}, ValidationStateRestrictedInput},
		{"wrong tenant", SecretReferenceCheckResult{Exists: true, Authorized: true, TenantID: "tenant-bravo", EnvironmentID: "env-dev", SecretType: "api-key"}, ValidationStateCrossScopeBlocked},
		{"wrong env", SecretReferenceCheckResult{Exists: true, Authorized: true, TenantID: "tenant-alpha", EnvironmentID: "env-prod", SecretType: "api-key"}, ValidationStateCrossScopeBlocked},
		{"wrong secret type", SecretReferenceCheckResult{Exists: true, Authorized: true, TenantID: "tenant-alpha", EnvironmentID: "env-dev", SecretType: "ssh-key"}, ValidationStateRestrictedInput},
	}
	for _, tc := range failResults {
		t.Run(tc.name, func(t *testing.T) {
			fSvc := NewDefaultToolInputServiceWithAuthorizer(store, stubSecretAuthorizer{
				fn: func(context.Context, SecretReferenceCheckRequest) (SecretReferenceCheckResult, error) {
					return tc.res, nil
				},
			})
			fOut, fErr := fSvc.ValidateInputBindings(ctx, &auth, &ValidateInputBindingsRequest{
				TenantRef: "tenant-alpha", ToolID: "tool-sec-auth", ToolVersion: "1.0.0", Bindings: bindings,
			})
			if fErr != nil || fOut.Valid || fOut.State != tc.state || fOut.SecretAuthorityVerified || fOut.InvocationReady {
				t.Fatalf("%s: expected state=%s valid=false, got err=%v out=%+v", tc.name, tc.state, fErr, fOut)
			}
		})
	}

	// 6. Store-backed PrepareCorrectedBindings sanitizes sensitive DraftBindings when req.Contract == nil.
	rawTok := "SYNTHETIC_CORRECTION_RAW_SECRET"
	prepResp, err := noAuthSvc.PrepareCorrectedBindings(ctx, &auth, &PrepareCorrectedBindingsRequest{
		TenantRef:   "tenant-alpha",
		ToolID:      "tool-sec-auth",
		ToolVersion: "1.0.0",
		Corrections: []InputBinding{{ParameterName: "api_key", SourceType: BindingSourceLiteral, Value: rawTok}},
	})
	if err != nil {
		t.Fatalf("PrepareCorrectedBindings failed: %v", err)
	}
	prepJSON, _ := json.Marshal(prepResp)
	if strings.Contains(string(prepJSON), rawTok) || strings.Contains(prepResp.String(), rawTok) {
		t.Fatal("raw secret leaked in store-backed PrepareCorrectedBindingsResponse")
	}
}

func TestCAPSTD004_MaskingStringersAndCycleSafeDeepCopy(t *testing.T) {
	rawVal := "SYNTHETIC_STRINGER_SECRET_42"
	sec := SecretReference{RefID: "sec-x", Owner: "evil", MaskedValue: rawVal, IsMasked: false}
	if strings.Contains(sec.String(), rawVal) || strings.Contains(sec.GoString(), rawVal) || !strings.Contains(sec.String(), "Settings") {
		t.Fatalf("SecretReference stringer leaked or failed to project Settings owner: %s", sec.String())
	}
	b := InputBinding{ParameterName: "user_api_token", SourceType: BindingSourceLiteral, Value: rawVal}
	if strings.Contains(b.String(), rawVal) || strings.Contains(b.GoString(), rawVal) {
		t.Fatalf("InputBinding stringer leaked sensitive parameter value: %s", b.String())
	}
	bFlag := InputBinding{ParameterName: "opaque_field", SourceType: BindingSourceLiteral, Value: rawVal, IsSensitive: true}
	if strings.Contains(bFlag.String(), rawVal) {
		t.Fatalf("InputBinding stringer leaked IsSensitive value: %s", bFlag.String())
	}

	// Struct and fixed-size array deep copy (Phase 1 L2 P2 #11) + Asset.Clone().
	type nestedCfg struct {
		Labels map[string]string
		Items  [1][]string
	}
	orig := nestedCfg{
		Labels: map[string]string{"env": "dev"},
		Items:  [1][]string{{"a"}},
	}
	copied := deepCopyValue(orig).(nestedCfg)
	copied.Labels["env"] = "mutated"
	copied.Items[0][0] = "mutated"
	if orig.Labels["env"] != "dev" || orig.Items[0][0] != "a" {
		t.Fatalf("deepCopyValue aliased struct/array contents: %+v", orig)
	}
	// Cyclic map does not stack-overflow.
	cyclic := map[string]any{}
	cyclic["self"] = cyclic
	cyclicCopy := deepCopyValue(cyclic).(map[string]any)
	if cyclicCopy == nil || cyclicCopy["self"] == nil {
		t.Fatal("expected cycle-safe deep copy of cyclic map")
	}
	// Cyclic slice does not stack-overflow.
	cSlice := make([]any, 1)
	cSlice[0] = cSlice
	if deepCopyValue(cSlice) == nil {
		t.Fatal("expected cycle-safe deep copy of cyclic slice")
	}
	// Cyclic pointer does not stack-overflow.
	type node struct {
		Next *node
	}
	n := &node{}
	n.Next = n
	nCopy := deepCopyValue(n).(*node)
	if nCopy == n || nCopy.Next != nCopy {
		t.Fatal("expected cycle-safe deep copy of cyclic struct pointer")
	}
	// Asset.Clone deep-copies Parameter.DefaultValue.
	asset := &Asset{
		ID:         "a-1",
		Parameters: []Parameter{{Name: "p", Type: "object", DefaultValue: map[string]any{"k": "v"}}},
	}
	assetCp := asset.Clone()
	assetCp.Parameters[0].DefaultValue.(map[string]any)["k"] = "tampered"
	if asset.Parameters[0].DefaultValue.(map[string]any)["k"] != "v" {
		t.Fatal("Asset.Clone aliased Parameter.DefaultValue")
	}
}

func ctxBackground() context.Context {
	return context.Background()
}

func TestCAPSTD004_EdgeCases_AliasCloneCoercionAndOptionalSecretDefaults(t *testing.T) {
	// auth.go permission aliases and nil permissions map.
	var nilAuth AuthContext
	if nilAuth.HasPermission(PermStudioLibraryRead) {
		t.Fatal("nil permissions map must deny")
	}
	aliasPairs := [][2]string{
		{PermStudioSkillRead, "perm.cmdr-studio.skill.read"},
		{PermStudioSkillManage, "perm.cmdr-studio.skill.manage"},
		{PermStudioWorkflowRead, "perm.cmdr-studio.workflow.read"},
		{PermStudioWorkflowManage, "perm.cmdr-studio.workflow.manage"},
		{PermStudioAutomationAgentRead, "perm.cmdr-studio.automation-agent.read"},
		{PermStudioAutomationAgentManage, "perm.cmdr-studio.automation-agent.manage"},
		{PermStudioAgentTeamRead, "perm.cmdr-studio.agent-team.read"},
		{PermStudioAgentTeamManage, "perm.cmdr-studio.agent-team.manage"},
		{PermCmdrStudioVersionRead, "perm.studio.version.read"},
		{PermCmdrStudioVersionManage, "perm.studio.version.manage"},
		{PermStudioArtifactManage, "perm.cmdr-studio.artifact.manage"},
	}
	for _, pair := range aliasPairs {
		a1 := NewAuthContext("u", "t", nil, pair[0])
		a2 := NewAuthContext("u", "t", nil, pair[1])
		if !a1.HasPermission(pair[1]) || !a2.HasPermission(pair[0]) {
			t.Fatalf("bidirectional alias mismatch for %v", pair)
		}
	}
	if resolvePermissionAlias("unknown.perm") != "" {
		t.Fatal("expected empty alias for unknown permission")
	}
	if nilAuth.CanReadAssetKind(AssetKind("unknown")) || nilAuth.CanManageAssetKind(AssetKind("unknown")) {
		t.Fatal("expected false for unknown asset kind")
	}
	if SanitizeAssetForInspect(nil) != nil {
		t.Fatal("expected nil for SanitizeAssetForInspect(nil)")
	}

	// FunctionalType and ValidationState IsValid checks.
	if !FunctionalTypeString.IsValid() || FunctionalType("bogus").IsValid() {
		t.Fatal("unexpected FunctionalType.IsValid behavior")
	}
	for _, st := range []ValidationState{ValidationStateUnvalidated, ValidationStateValid, ValidationStateInvalid, ValidationStateMissingInput, ValidationStateRestrictedInput, ValidationStateCrossScopeBlocked} {
		if !st.IsValid() {
			t.Fatalf("expected state %q valid", st)
		}
	}
	if ValidationState("bogus").IsValid() {
		t.Fatal("expected bogus ValidationState invalid")
	}

	// Nil receiver guards and InputConstraint full clone.
	var nilSec *SecretReference
	nilSec.Mask()
	var nilContract *ToolInputContract
	if nilContract.Clone() != nil {
		t.Fatal("expected nil contract clone")
	}
	var nilConstraint *InputConstraint
	if nilConstraint.Clone() != nil {
		t.Fatal("expected nil constraint clone")
	}
	minL, maxL, minI, maxI := 1, 10, 1, 5
	minV, maxV, exMin, exMax := 0.0, 100.0, 1.0, 99.0
	ic := &InputConstraint{
		MinLength: &minL, MaxLength: &maxL, MinItems: &minI, MaxItems: &maxI,
		Minimum: &minV, Maximum: &maxV, ExclusiveMinimum: &exMin, ExclusiveMaximum: &exMax,
		Pattern: "^a", AllowedValues: []any{"a", map[string]any{"k": "v"}},
	}
	icCp := ic.Clone()
	*icCp.ExclusiveMinimum = 50.0
	*icCp.ExclusiveMaximum = 60.0
	*icCp.MinItems = 3
	*icCp.MaxItems = 4
	icCp.AllowedValues[1].(map[string]any)["k"] = "mutated"
	if *ic.ExclusiveMinimum != 1.0 || *ic.ExclusiveMaximum != 99.0 || *ic.MinItems != 1 || *ic.MaxItems != 5 || ic.AllowedValues[1].(map[string]any)["k"] != "v" {
		t.Fatal("InputConstraint.Clone aliased fields")
	}
	if deepCopyValue(nil) != nil || looksLikeSensitiveParamName("") {
		t.Fatal("unexpected nil deepCopyValue or blank sensitive name result")
	}
	bWithSec := InputBinding{ParameterName: "k", SourceType: BindingSourceSecretRef, SecretRef: NewSecretReference("s1", "t", "e", "bearer")}
	if !strings.Contains(bWithSec.String(), "s1") || !strings.Contains(bWithSec.String(), "***") {
		t.Fatalf("unexpected InputBinding.String with SecretRef: %s", bWithSec.String())
	}

	// toInt64 and toFloat64 coercion coverage across numeric Go types.
	for _, v := range []any{int(1), int8(2), int16(3), int32(4), int64(5), uint(6), uint8(7), uint16(8), uint32(9), uint64(10), float32(11.0), float64(12.0), json.Number("13")} {
		if _, ok := toInt64(v); !ok {
			t.Fatalf("expected toInt64(%T) to succeed", v)
		}
		if _, ok := toFloat64(v); !ok {
			t.Fatalf("expected toFloat64(%T) to succeed", v)
		}
	}
	if _, ok := toInt64(float64(1.5)); ok {
		t.Fatal("expected fractional float64 to fail toInt64")
	}
	if _, ok := toInt64("not-a-num"); ok {
		t.Fatal("expected string to fail toInt64")
	}
	if _, ok := toFloat64("not-a-num"); ok {
		t.Fatal("expected string to fail toFloat64")
	}

	// Contract-scoped environment applies even when caller omits environment_id.
	envContract := &ToolInputContract{
		ToolID: "tool-cenv", ToolVersion: "1.0.0", TenantID: "tenant-alpha", EnvironmentID: "env-dev",
		Parameters: []InputParameterDefinition{
			{Name: "sec", FunctionalType: FunctionalTypeSecretRef, Required: true},
		},
	}
	if out := DeterministicValidateInputBindings(envContract, []InputBinding{
		{ParameterName: "sec", SourceType: BindingSourceSecretRef, SecretRef: NewSecretReference("s", "tenant-alpha", "env-prod", "bearer")},
	}, CallerScopeContext{TenantID: "tenant-alpha"}, "c-cenv"); out.Valid || out.State != ValidationStateCrossScopeBlocked {
		t.Fatalf("expected contract environment to block prod secret even when caller env omitted, got %+v", out)
	}

	// Draft tool in store validates but is NOT InvocationReady; optional secret defaults (ptr & value) trigger secret authority.
	store := NewInMemoryToolStore()
	ctx := context.Background()
	defValSec := *NewSecretReference("sec-val", "tenant-alpha", "env-dev", "api-key")
	_ = store.Put(ctx, &ToolDefinition{
		ID: "tool-draft-opt", TenantID: "tenant-alpha", EnvironmentID: "env-dev",
		Name: "Draft Opt", Purpose: "p", FunctionalState: ToolStateDraft,
		Version: VersionInfo{SemVer: "1.0.0"},
		InputContract: &ToolInputContract{
			ToolID: "tool-draft-opt", ToolVersion: "1.0.0", TenantID: "tenant-alpha", EnvironmentID: "env-dev",
			Parameters: []InputParameterDefinition{
				{Name: "s_ptr", FunctionalType: FunctionalTypeSecretRef, Required: false, DefaultValue: NewSecretReference("sec-ptr", "tenant-alpha", "env-dev", "api-key")},
				{Name: "s_val", FunctionalType: FunctionalTypeSecretRef, Required: false, DefaultValue: defValSec},
			},
		},
	})
	svc := NewDefaultToolInputServiceWithAuthorizer(store, stubSecretAuthorizer{
		fn: func(_ context.Context, req SecretReferenceCheckRequest) (SecretReferenceCheckResult, error) {
			return SecretReferenceCheckResult{Exists: true, Authorized: true, TenantID: "tenant-alpha", EnvironmentID: "env-dev", SecretType: "api-key"}, nil
		},
	})
	auth := NewAuthContext("u", "tenant-alpha", []string{"tenant-alpha"}, PermStudioLibraryRead).WithEnvironment("env-dev")
	draftOut, err := svc.ValidateInputBindings(ctx, &auth, &ValidateInputBindingsRequest{
		TenantRef: "tenant-alpha", ToolID: "tool-draft-opt", ToolVersion: "1.0.0",
		Bindings: []InputBinding{{ParameterName: "s_ptr"}}, // empty binding falls through to default
	})
	if err != nil || !draftOut.Valid || !draftOut.SecretAuthorityVerified || draftOut.InvocationReady {
		t.Fatalf("draft tool must have valid=true, secretAuthorityVerified=true, invocationReady=false; got err=%v out=%+v", err, draftOut)
	}
	// InspectToolInputContract anti-oracle cross-environment denial and nil store guard.
	prodAuth := auth.WithEnvironment("env-prod")
	if _, err := svc.InspectToolInputContract(ctx, &prodAuth, "tenant-alpha", "tool-draft-opt"); err == nil {
		t.Fatal("expected uniform 404 for cross-environment InspectToolInputContract")
	}
	if _, err := NewDefaultToolInputService(nil).InspectToolInputContract(ctx, &auth, "tenant-alpha", "x"); err == nil {
		t.Fatal("expected not-found for nil store InspectToolInputContract")
	}
	// SuggestInputMapping error and inline-contract paths.
	noPerm := NewAuthContext("u", "tenant-alpha", []string{"tenant-alpha"})
	if _, err := svc.SuggestInputMapping(ctx, &auth, nil); err == nil {
		t.Fatal("expected nil SuggestInputMapping request to fail")
	}
	if _, err := svc.SuggestInputMapping(ctx, &noPerm, &SuggestInputMappingRequest{TenantRef: "tenant-alpha", ToolID: "tool-draft-opt"}); err == nil {
		t.Fatal("expected permission denied for SuggestInputMapping")
	}
	if resp, err := svc.SuggestInputMapping(ctx, &auth, &SuggestInputMappingRequest{TenantRef: "tenant-alpha", ToolID: "missing"}); err != nil || resp == nil || len(resp.Suggestions) != 0 {
		t.Fatalf("expected empty suggestions for missing tool SuggestInputMapping, got resp=%+v err=%v", resp, err)
	}
	if _, err := svc.SuggestInputMapping(ctx, &auth, &SuggestInputMappingRequest{TenantRef: "tenant-alpha", ToolID: "tool-draft-opt", AvailableFields: []string{"s_ptr"}}); err != nil {
		t.Fatalf("expected stored tool SuggestInputMapping to succeed, got %v", err)
	}
	// Authoritative environment mismatch vs bound sec.EnvironmentID when caller omits environment.
	noEnvAuth := NewAuthContext("u", "tenant-alpha", []string{"tenant-alpha"}, PermStudioLibraryRead)
	mismatchSvc := NewDefaultToolInputServiceWithAuthorizer(store, stubSecretAuthorizer{
		fn: func(context.Context, SecretReferenceCheckRequest) (SecretReferenceCheckResult, error) {
			return SecretReferenceCheckResult{Exists: true, Authorized: true, TenantID: "tenant-alpha", EnvironmentID: "env-prod", SecretType: "api-key"}, nil
		},
	})
	_ = store.Put(ctx, &ToolDefinition{
		ID: "tool-noenv-sec", TenantID: "tenant-alpha", Name: "NoEnv", Purpose: "p",
		FunctionalState: ToolStateAvailableReference, Version: VersionInfo{SemVer: "1.0.0"},
		InputContract: &ToolInputContract{
			ToolID: "tool-noenv-sec", ToolVersion: "1.0.0", TenantID: "tenant-alpha",
			Parameters: []InputParameterDefinition{{Name: "k", FunctionalType: FunctionalTypeSecretRef, Required: true}},
		},
	})
	mOut, err := mismatchSvc.ValidateInputBindings(ctx, &noEnvAuth, &ValidateInputBindingsRequest{
		TenantRef: "tenant-alpha", ToolID: "tool-noenv-sec", ToolVersion: "1.0.0",
		Bindings: []InputBinding{{ParameterName: "k", SourceType: BindingSourceSecretRef, SecretRef: NewSecretReference("s1", "tenant-alpha", "env-dev", "api-key")}},
	})
	if err != nil || mOut.Valid || mOut.State != ValidationStateCrossScopeBlocked {
		t.Fatalf("expected cross-scope-blocked when authoritative secret env differs from bound ref env, got err=%v out=%+v", err, mOut)
	}
}

func TestCAPSTD004_L2Hardening_AllSecurityFindings(t *testing.T) {
	ctx := context.Background()
	store := NewInMemoryToolStore()
	_ = store.Put(ctx, &ToolDefinition{
		ID: "tool-dev-sec", TenantID: "tenant-alpha", EnvironmentID: "env-dev",
		Name: "Dev Secret Tool", Purpose: "p", FunctionalState: ToolStateAvailableReference,
		Version: VersionInfo{SemVer: "1.0.0"},
		InputContract: &ToolInputContract{
			ToolID: "tool-dev-sec", ToolVersion: "1.0.0", TenantID: "tenant-alpha", EnvironmentID: "env-dev",
			Parameters: []InputParameterDefinition{
				{Name: "api_key", FunctionalType: FunctionalTypeSecretRef, Required: true, SecretRefPolicy: &SecretRefPolicy{AllowedSecretTypes: []string{"api-key"}}},
			},
		},
	})

	// P1 #1: contract.EnvironmentID propagated to verifySecretAuthority; blank res.EnvironmentID rejected; AuthorizedEnvironments checked on res.EnvironmentID.
	var seenCallerEnv string
	blankEnvSvc := NewDefaultToolInputServiceWithAuthorizer(store, stubSecretAuthorizer{
		fn: func(_ context.Context, req SecretReferenceCheckRequest) (SecretReferenceCheckResult, error) {
			seenCallerEnv = req.CallerEnvironmentID
			return SecretReferenceCheckResult{Exists: true, Authorized: true, TenantID: "tenant-alpha", EnvironmentID: "", SecretType: "api-key"}, nil
		},
	})
	unscopedAuth := NewAuthContext("u1", "tenant-alpha", []string{"tenant-alpha"}, PermStudioLibraryRead)
	unscopedAuth.AuthorizedEnvironments = []string{"env-dev"}
	outBlank, err := blankEnvSvc.ValidateInputBindings(ctx, &unscopedAuth, &ValidateInputBindingsRequest{
		TenantRef: "tenant-alpha", ToolID: "tool-dev-sec", ToolVersion: "1.0.0",
		Bindings: []InputBinding{{ParameterName: "api_key", SourceType: BindingSourceSecretRef, SecretRef: NewSecretReference("sec-1", "tenant-alpha", "env-dev", "api-key")}},
	})
	if err != nil || seenCallerEnv != "env-dev" || outBlank.Valid || outBlank.State != ValidationStateCrossScopeBlocked || outBlank.InvocationReady {
		t.Fatalf("P1 #1 regression: callerEnv=%q err=%v out=%+v", seenCallerEnv, err, outBlank)
	}
	// Blank res.EnvironmentID on unscoped contract when sec.EnvironmentID is set fails closed.
	_ = store.Put(ctx, &ToolDefinition{
		ID: "tool-unscoped-sec", TenantID: "tenant-alpha",
		Name: "Unscoped Sec", Purpose: "p", FunctionalState: ToolStateAvailableReference,
		Version: VersionInfo{SemVer: "1.0.0"},
		InputContract: &ToolInputContract{
			ToolID: "tool-unscoped-sec", ToolVersion: "1.0.0", TenantID: "tenant-alpha",
			Parameters: []InputParameterDefinition{{Name: "k", FunctionalType: FunctionalTypeSecretRef, Required: true}},
		},
	})
	if out2, _ := blankEnvSvc.ValidateInputBindings(ctx, &unscopedAuth, &ValidateInputBindingsRequest{
		TenantRef: "tenant-alpha", ToolID: "tool-unscoped-sec", ToolVersion: "1.0.0",
		Bindings: []InputBinding{{ParameterName: "k", SourceType: BindingSourceSecretRef, SecretRef: NewSecretReference("sec-1", "tenant-alpha", "env-dev", "api-key")}},
	}); out2.Valid || out2.State != ValidationStateCrossScopeBlocked {
		t.Fatalf("expected blank res.EnvironmentID rejected when sec.EnvironmentID set, got %+v", out2)
	}

	// P1 #2: AuthorizedEnvironments enforced when adopting contract env AND when caller+contract unscoped; mixed envs rejected.
	devOnlyAuth := NewAuthContext("u1", "tenant-alpha", []string{"tenant-alpha"}, PermStudioLibraryRead)
	devOnlyAuth.AuthorizedEnvironments = []string{"env-dev"}
	prodContract := &ToolInputContract{
		ToolID: "tool-prod", ToolVersion: "1.0.0", TenantID: "tenant-alpha", EnvironmentID: "env-prod",
		Parameters: []InputParameterDefinition{{Name: "x", FunctionalType: FunctionalTypeString, Required: true}},
	}
	if out := DeterministicValidateInputBindings(prodContract, []InputBinding{{ParameterName: "x", SourceType: BindingSourceLiteral, Value: "ok"}}, ScopeFromAuth(&devOnlyAuth), "c-p2a"); out.Valid || out.State != ValidationStateCrossScopeBlocked {
		t.Fatalf("P1 #2 regression: adopted prod contract bypassed AuthorizedEnvironments: %+v", out)
	}
	mixContract := &ToolInputContract{
		ToolID: "tool-mix", ToolVersion: "1.0.0", TenantID: "tenant-alpha",
		Parameters: []InputParameterDefinition{
			{Name: "s", FunctionalType: FunctionalTypeSecretRef, Required: true},
			{Name: "e", FunctionalType: FunctionalTypeEntityRef, Required: true},
			{Name: "q", FunctionalType: FunctionalTypeQueryAssetRef, Required: false, EntityScope: &EntityScope{ExpectedTenant: "tenant-alpha", ExpectedEnvironment: "env-dev", TargetKind: "query"}},
		},
	}
	mixOut := DeterministicValidateInputBindings(mixContract, []InputBinding{
		{ParameterName: "s", SourceType: BindingSourceSecretRef, SecretRef: NewSecretReference("s1", "tenant-alpha", "env-dev", "bearer")},
		{ParameterName: "e", SourceType: BindingSourceEntityRef, EntityRef: &EntityReference{RefID: "e1", Kind: "host", TenantID: "tenant-alpha", EnvironmentID: "env-prod"}},
	}, CallerScopeContext{TenantID: "tenant-alpha"}, "c-p2b")
	if mixOut.Valid || mixOut.State != ValidationStateCrossScopeBlocked {
		t.Fatalf("P1 #2 regression: mixed dev/prod refs allowed: %+v", mixOut)
	}
	// Missing ref env when AuthorizedEnvironments configured fails closed; unauthorized ref env fails closed.
	unenvOut := DeterministicValidateInputBindings(mixContract, []InputBinding{
		{ParameterName: "s", SourceType: BindingSourceSecretRef, SecretRef: NewSecretReference("s1", "tenant-alpha", "", "bearer")},
		{ParameterName: "e", SourceType: BindingSourceEntityRef, EntityRef: &EntityReference{RefID: "e1", Kind: "host", TenantID: "tenant-alpha", EnvironmentID: "env-prod"}},
	}, ScopeFromAuth(&devOnlyAuth), "c-p2c")
	if unenvOut.Valid || unenvOut.State != ValidationStateCrossScopeBlocked {
		t.Fatalf("P1 #2 regression: missing/unauthorized ref env allowed with AuthorizedEnvironments: %+v", unenvOut)
	}
	// Optional default env tags checked in unscoped inference.
	defMix := &ToolInputContract{
		ToolID: "tool-def-mix", ToolVersion: "1.0.0", TenantID: "tenant-alpha",
		Parameters: []InputParameterDefinition{
			{Name: "ds", FunctionalType: FunctionalTypeSecretRef, DefaultValue: NewSecretReference("s", "tenant-alpha", "env-dev", "bearer")},
			{Name: "de", FunctionalType: FunctionalTypeEntityRef, DefaultValue: EntityReference{RefID: "e", Kind: "host", TenantID: "tenant-alpha", EnvironmentID: "env-prod"}},
			{Name: "dq", FunctionalType: FunctionalTypeQueryAssetRef, DefaultValue: &QueryAssetReference{AssetID: "q", TenantID: "tenant-alpha", EnvironmentID: "env-staging"}},
		},
	}
	if dmOut := DeterministicValidateInputBindings(defMix, nil, CallerScopeContext{TenantID: "tenant-alpha"}, "c-p2d"); dmOut.Valid || dmOut.State != ValidationStateCrossScopeBlocked {
		t.Fatalf("expected conflicting default ref environments blocked, got %+v", dmOut)
	}
	// Valid authorized env-pinned reference preserves EnvironmentID on ValidatedBinding,
	// whereas an unscoped caller with empty AuthorizedEnvironments is blocked (AUDIT-A P1-1).
	singleEnvContract := &ToolInputContract{
		ToolID: "tool-single-env", ToolVersion: "1.0.0", TenantID: "tenant-alpha",
		Parameters: []InputParameterDefinition{{Name: "q", FunctionalType: FunctionalTypeQueryAssetRef, Required: true}},
	}
	singleEnvBindings := []InputBinding{{ParameterName: "q", SourceType: BindingSourceAssetRef, QueryAssetRef: &QueryAssetReference{AssetID: "q-1", TenantID: "tenant-alpha", EnvironmentID: "env-dev"}}}
	if blockedUnscoped := DeterministicValidateInputBindings(singleEnvContract, singleEnvBindings, CallerScopeContext{TenantID: "tenant-alpha"}, "c-p2e-unscoped"); blockedUnscoped.Valid || blockedUnscoped.State != ValidationStateCrossScopeBlocked {
		t.Fatalf("expected unscoped caller blocked on env-dev reference, got %+v", blockedUnscoped)
	}
	singleEnvOut := DeterministicValidateInputBindings(singleEnvContract, singleEnvBindings, CallerScopeContext{TenantID: "tenant-alpha", AuthorizedEnvironments: []string{"env-dev"}}, "c-p2e")
	if !singleEnvOut.Valid || singleEnvOut.ValidatedBindings[0].EnvironmentID != "env-dev" {
		t.Fatalf("expected preserved EnvironmentID='env-dev', got %+v", singleEnvOut)
	}

	// P1 #3: Confused-deputy single-payload exclusivity across all 4 binding families.
	cdContract := &ToolInputContract{
		ToolID: "tool-cd", ToolVersion: "1.0.0", TenantID: "tenant-alpha",
		Parameters: []InputParameterDefinition{
			{Name: "q", FunctionalType: FunctionalTypeQueryAssetRef},
			{Name: "lit", FunctionalType: FunctionalTypeString},
			{Name: "ent", FunctionalType: FunctionalTypeEntityRef},
			{Name: "sec", FunctionalType: FunctionalTypeSecretRef},
		},
	}
	cdOut := DeterministicValidateInputBindings(cdContract, []InputBinding{
		{ParameterName: "q", SourceType: BindingSourceAssetRef, QueryAssetRef: &QueryAssetReference{AssetID: "ok-q", TenantID: "tenant-alpha"}, EntityRef: &EntityReference{RefID: "evil-q", TenantID: "tenant-victim"}},
		{ParameterName: "lit", SourceType: BindingSourceLiteral, Value: "safe", EntityRef: &EntityReference{RefID: "evil-lit", TenantID: "tenant-victim"}},
		{ParameterName: "ent", SourceType: BindingSourceEntityRef, EntityRef: &EntityReference{RefID: "ok-e", Kind: "host", TenantID: "tenant-alpha"}, QueryAssetRef: &QueryAssetReference{AssetID: "evil-e", TenantID: "tenant-victim"}},
		{ParameterName: "sec", SourceType: BindingSourceSecretRef, SecretRef: NewSecretReference("s1", "tenant-alpha", "", "bearer"), EntityRef: &EntityReference{RefID: "evil-s", TenantID: "tenant-victim"}},
	}, CallerScopeContext{TenantID: "tenant-alpha"}, "c-cd")
	if cdOut.Valid || len(cdOut.Issues) < 4 {
		t.Fatalf("P1 #3 regression: confused-deputy smuggling not rejected on all 4 params: %+v", cdOut)
	}

	// P1 #4: No outbound probe on draft-preview or failed deterministic binding; no res.EnvironmentID echo; collapsed !Exists / !Authorized message.
	probeCalls := 0
	oracleSvc := NewDefaultToolInputServiceWithAuthorizer(store, stubSecretAuthorizer{
		fn: func(_ context.Context, req SecretReferenceCheckRequest) (SecretReferenceCheckResult, error) {
			probeCalls++
			if req.RefID == "sec-wrong-env" {
				return SecretReferenceCheckResult{Exists: false, Authorized: false, TenantID: "tenant-alpha", EnvironmentID: "SECRET_ENV_NAME_PROD_99", SecretType: "ssh"}, nil
			}
			if req.RefID == "sec-missing" {
				return SecretReferenceCheckResult{Exists: false, Authorized: true, TenantID: "tenant-alpha", EnvironmentID: "env-dev"}, nil
			}
			return SecretReferenceCheckResult{Exists: true, Authorized: false, TenantID: "tenant-alpha", EnvironmentID: "env-dev"}, nil
		},
	})
	devAuth := unscopedAuth.WithEnvironment("env-dev")
	inlineSec, _ := store.Get(ctx, "tenant-alpha", "tool-dev-sec")
	_, _ = oracleSvc.ValidateInputBindings(ctx, &devAuth, &ValidateInputBindingsRequest{
		TenantRef: "tenant-alpha", ToolID: "tool-dev-sec", ToolVersion: "1.0.0", Contract: inlineSec.InputContract,
		Bindings: []InputBinding{{ParameterName: "api_key", SourceType: BindingSourceSecretRef, SecretRef: NewSecretReference("sec-x", "tenant-alpha", "env-dev", "api-key")}},
	})
	_, _ = oracleSvc.ValidateInputBindings(ctx, &devAuth, &ValidateInputBindingsRequest{
		TenantRef: "tenant-alpha", ToolID: "tool-dev-sec", ToolVersion: "1.0.0",
		Bindings: []InputBinding{{ParameterName: "api_key", SourceType: BindingSourceSecretRef, SecretRef: NewSecretReference("sec-x", "tenant-victim", "env-prod", "api-key")}},
	})
	if probeCalls != 0 {
		t.Fatalf("P1 #4 regression: expected 0 outbound secret probes for draft-preview and deterministically cross-scope inputs, got %d", probeCalls)
	}
	envLeakOut, _ := oracleSvc.ValidateInputBindings(ctx, &devAuth, &ValidateInputBindingsRequest{
		TenantRef: "tenant-alpha", ToolID: "tool-dev-sec", ToolVersion: "1.0.0",
		Bindings: []InputBinding{{ParameterName: "api_key", SourceType: BindingSourceSecretRef, SecretRef: NewSecretReference("sec-wrong-env", "tenant-alpha", "env-dev", "api-key")}},
	})
	if raw, _ := json.Marshal(envLeakOut); strings.Contains(string(raw), "SECRET_ENV_NAME_PROD_99") || len(envLeakOut.Issues) != 1 {
		t.Fatalf("P1 #4 regression: leaked authoritative environment or multiple oracle issues: %s", string(raw))
	}
	missOut, _ := oracleSvc.ValidateInputBindings(ctx, &devAuth, &ValidateInputBindingsRequest{
		TenantRef: "tenant-alpha", ToolID: "tool-dev-sec", ToolVersion: "1.0.0",
		Bindings: []InputBinding{{ParameterName: "api_key", SourceType: BindingSourceSecretRef, SecretRef: NewSecretReference("sec-missing", "tenant-alpha", "env-dev", "api-key")}},
	})
	denyOut, _ := oracleSvc.ValidateInputBindings(ctx, &devAuth, &ValidateInputBindingsRequest{
		TenantRef: "tenant-alpha", ToolID: "tool-dev-sec", ToolVersion: "1.0.0",
		Bindings: []InputBinding{{ParameterName: "api_key", SourceType: BindingSourceSecretRef, SecretRef: NewSecretReference("sec-denied", "tenant-alpha", "env-dev", "api-key")}},
	})
	if missOut.Issues[0].Message != denyOut.Issues[0].Message {
		t.Fatalf("P1 #4 regression: distinct messages for missing (%q) vs unauthorized (%q)", missOut.Issues[0].Message, denyOut.Issues[0].Message)
	}

	// P1 #5: InputBinding.IsSensitive masks both error messages and ValidatedBinding.MaskedValue.
	callerSecret := "SYNTHETIC_CALLER_SENSITIVE_999"
	sensOut := DeterministicValidateInputBindings(&ToolInputContract{
		ToolID: "tool-sens", ToolVersion: "1.0.0", TenantID: "tenant-alpha",
		Parameters: []InputParameterDefinition{
			{Name: "opaque_code", FunctionalType: FunctionalTypeString, AllowedValues: []any{"allowed"}},
			{Name: "opaque_ok", FunctionalType: FunctionalTypeString},
		},
	}, []InputBinding{
		{ParameterName: "opaque_code", SourceType: BindingSourceLiteral, Value: callerSecret, IsSensitive: true},
		{ParameterName: "opaque_ok", SourceType: BindingSourceLiteral, Value: callerSecret, IsSensitive: true},
	}, CallerScopeContext{TenantID: "tenant-alpha"}, "c-sens")
	if raw, _ := json.Marshal(sensOut); strings.Contains(string(raw), callerSecret) {
		t.Fatalf("P1 #5 regression: InputBinding.IsSensitive leaked raw value: %s", string(raw))
	}

	// P1 #6: InspectToolInputContract wildcard/auth-env/alias-secret masking; ValidateInputBindings cross-env 404 before version check; SemVer drift rejected.
	_ = store.Put(ctx, &ToolDefinition{
		ID: "tool-prod-alias", TenantID: "tenant-alpha", EnvironmentID: "env-prod",
		Name: "Prod Alias", Purpose: "p", FunctionalState: ToolStateAvailableReference,
		Version: VersionInfo{SemVer: "9.9.9"},
		InputContract: &ToolInputContract{
			ToolID: "tool-prod-alias", ToolVersion: "9.9.9", TenantID: "tenant-alpha", EnvironmentID: "env-prod",
			Parameters: []InputParameterDefinition{{Name: "cred", FunctionalType: FunctionalType("secret_ref"), DefaultValue: "RAW_DEFAULT_LEAK"}},
		},
	})
	_ = store.Put(ctx, &ToolDefinition{
		ID: "tool-env-drift", TenantID: "tenant-alpha", EnvironmentID: "env-prod",
		Name: "Env Drift", Purpose: "p", FunctionalState: ToolStateAvailableReference,
		Version:       VersionInfo{SemVer: "1.0.0"},
		InputContract: &ToolInputContract{ToolID: "tool-env-drift", ToolVersion: "2.0.0", TenantID: "tenant-alpha", EnvironmentID: "env-dev"},
	})
	wildEnvAuth := unscopedAuth.WithEnvironment("*")
	if _, err := blankEnvSvc.InspectToolInputContract(ctx, &wildEnvAuth, "tenant-alpha", "tool-prod-alias"); err == nil {
		t.Fatal("expected wildcard env rejected in InspectToolInputContract")
	}
	unauthProd := unscopedAuth.WithEnvironment("env-prod", "env-dev")
	if _, err := blankEnvSvc.InspectToolInputContract(ctx, &unauthProd, "tenant-alpha", "tool-prod-alias"); err == nil {
		t.Fatal("expected unauthorized active env rejected in InspectToolInputContract")
	}
	if _, err := blankEnvSvc.InspectToolInputContract(ctx, &devOnlyAuth, "tenant-alpha", "tool-prod-alias"); err == nil {
		t.Fatal("expected prod tool hidden from dev-only AuthorizedEnvironments caller")
	}
	prodAuth := unscopedAuth.WithEnvironment("env-prod", "env-prod")
	inspected, err := blankEnvSvc.InspectToolInputContract(ctx, &prodAuth, "tenant-alpha", "tool-prod-alias")
	if err != nil || inspected.Parameters[0].DefaultValue != "***" {
		t.Fatalf("P2 #8 regression: alias 'secret_ref' default not masked: err=%v val=%v", err, inspected.Parameters[0].DefaultValue)
	}
	_, crossVerErr := blankEnvSvc.ValidateInputBindings(ctx, &devAuth, &ValidateInputBindingsRequest{
		TenantRef: "tenant-alpha", ToolID: "tool-prod-alias", ToolVersion: "0.0.1",
	})
	if envErr, ok := crossVerErr.(*ErrorEnvelope); !ok || envErr.HTTPStatus != 404 || strings.Contains(envErr.Message, "9.9.9") {
		t.Fatalf("P1 #6 regression: cross-env version probe did not return uniform 404: %v", crossVerErr)
	}
	if _, err := blankEnvSvc.ValidateInputBindings(ctx, &devAuth, &ValidateInputBindingsRequest{
		TenantRef: "tenant-alpha", ToolID: "tool-env-drift", ToolVersion: "2.0.0",
	}); err == nil {
		t.Fatal("P1 #6 regression: parent/embedded environment & version drift must fail")
	}
	// SuggestInputMapping hides cross-env tool.
	if sug, err := blankEnvSvc.SuggestInputMapping(ctx, &devAuth, &SuggestInputMappingRequest{TenantRef: "tenant-alpha", ToolID: "tool-prod-alias", AvailableFields: []string{"cred"}}); err != nil || len(sug.Suggestions) != 0 {
		t.Fatalf("P1 #6 regression: SuggestInputMapping exposed cross-env tool: sug=%+v err=%v", sug, err)
	}

	// P2 #7: deepCopyReflect preserves distinct sub-slice lengths sharing backing element 0.
	base := []string{"public", "internal", "secret"}
	subCopied := deepCopyValue([][]string{base[:1], base[:3]}).([][]string)
	if len(subCopied[0]) != 1 || len(subCopied[1]) != 3 {
		t.Fatalf("P2 #7 regression: sub-slice lengths corrupted: %d, %d", len(subCopied[0]), len(subCopied[1]))
	}
	revCopied := deepCopyValue([][]string{base[:3], base[:1]}).([][]string)
	if len(revCopied[0]) != 3 || len(revCopied[1]) != 1 {
		t.Fatalf("P2 #7 regression: reversed sub-slice lengths over-exposed: %d, %d", len(revCopied[0]), len(revCopied[1]))
	}

	// P2 #8: Value-receiver MarshalJSON/String on PrepareCorrectedBindingsResponse and SecretReference.
	secJSON, _ := json.Marshal(SecretReference{RefID: "s", Owner: "evil", MaskedValue: "RAW_SECRET_JSON", IsMasked: false})
	if strings.Contains(string(secJSON), "RAW_SECRET_JSON") || !strings.Contains(string(secJSON), `"Settings"`) {
		t.Fatalf("P2 #8 regression: SecretReference.MarshalJSON failed: %s", string(secJSON))
	}
	valResp := PrepareCorrectedBindingsResponse{
		DraftBindings: []InputBinding{{ParameterName: "my-api-key", SourceType: BindingSourceLiteral, Value: "RAW_VAL_RESP"}},
	}
	if b, _ := json.Marshal(valResp); strings.Contains(string(b), "RAW_VAL_RESP") || strings.Contains(fmt.Sprintf("%v", valResp), "RAW_VAL_RESP") || strings.Contains(valResp.GoString(), "RAW_VAL_RESP") {
		t.Fatal("P2 #8 regression: value-receiver sanitization bypassed on PrepareCorrectedBindingsResponse")
	}

	// P2 #9: EntityScope enforced on query-asset-ref; empty binding cross-scope/stale fields rejected.
	qScopeContract := &ToolInputContract{
		ToolID: "tool-qscope", ToolVersion: "1.0.0", TenantID: "tenant-alpha",
		Parameters: []InputParameterDefinition{
			{Name: "q", FunctionalType: FunctionalTypeQueryAssetRef, EntityScope: &EntityScope{ExpectedTenant: "tenant-alpha", ExpectedEnvironment: "env-dev", TargetKind: "saved-query"}},
			{Name: "opt", FunctionalType: FunctionalTypeSecretRef, Required: false},
		},
	}
	qScopeOut := DeterministicValidateInputBindings(qScopeContract, []InputBinding{
		{ParameterName: "q", SourceType: BindingSourceEntityRef, EntityRef: &EntityReference{RefID: "q1", Kind: "wrong-kind", TenantID: "tenant-bravo", EnvironmentID: "env-prod"}},
		{ParameterName: "opt", SourceType: BindingSourceSecretRef, TenantID: "*", EnvironmentID: "env-prod", SecretRef: &SecretReference{RefID: "  ", TenantID: "tenant-victim", EnvironmentID: "env-prod", IsStale: true}},
	}, CallerScopeContext{TenantID: "tenant-alpha", AuthorizedTenants: []string{"tenant-alpha", "tenant-bravo"}}, "c-qscope")
	if qScopeOut.Valid || qScopeOut.State != ValidationStateCrossScopeBlocked {
		t.Fatalf("P2 #9 regression: query-asset-ref EntityScope or empty binding scope bypassed: %+v", qScopeOut)
	}

	// P3 #10 & #11: wildcard auth.TenantID, typed-nil SecretReferenceAuthorizer, info severity ignored, float64(1<<63) rejected.
	wildActive := NewAuthContext("u", "*", []string{"*", "tenant-alpha"}, PermStudioLibraryRead)
	if envErr := ValidateTenantScope(wildActive, "tenant-alpha", "c-wa"); envErr == nil || envErr.Code != ErrorCodeWildcardTenant {
		t.Fatalf("P3 #11 regression: wildcard active tenant accepted: %v", envErr)
	}
	var typedNilAuth *stubSecretAuthorizer
	typedNilSvc := NewDefaultToolInputServiceWithAuthorizer(store, typedNilAuth)
	if tnOut, tnErr := typedNilSvc.ValidateInputBindings(ctx, &devAuth, &ValidateInputBindingsRequest{
		TenantRef: "tenant-alpha", ToolID: "tool-dev-sec", ToolVersion: "1.0.0",
		Bindings: []InputBinding{{ParameterName: "api_key", SourceType: BindingSourceSecretRef, SecretRef: NewSecretReference("sec-1", "tenant-alpha", "env-dev", "api-key")}},
	}); tnErr != nil || tnOut.Valid || tnOut.State != ValidationStateRestrictedInput {
		t.Fatalf("P3 #11 regression: typed-nil SecretReferenceAuthorizer did not fail closed: err=%v out=%+v", tnErr, tnOut)
	}
	if _, ok := toInt64(float64(1 << 63)); ok {
		t.Fatal("P3 #11 regression: float64(1<<63) overflow accepted by toInt64")
	}
	if _, ok := toInt64(float32(1 << 63)); ok {
		t.Fatal("P3 #11 regression: float32(1<<63) overflow accepted by toInt64")
	}
	if got := determineWorstState([]InputValidationIssue{{Severity: "info", State: ValidationStateCrossScopeBlocked}, {Severity: "error", State: ValidationStateMissingInput}}); got != ValidationStateMissingInput {
		t.Fatalf("P3 #10 regression: info issue affected determineWorstState: got %q", got)
	}
}

func TestCAPSTD004_L2Round2Regressions(t *testing.T) {
	ctx := context.Background()
	store := NewInMemoryToolStore()

	// Helper to install an available-reference tool directly into the store.
	installTool := func(id, envID string, params []InputParameterDefinition, embeddedTenant string) {
		t.Helper()
		tenant := embeddedTenant
		if tenant == "" {
			tenant = "tenant-alpha"
		}
		tool := &ToolDefinition{
			ID:              id,
			TenantID:        "tenant-alpha",
			EnvironmentID:   envID,
			Name:            id,
			Purpose:         "regression fixture",
			FunctionalState: ToolStateAvailableReference,
			Version:         VersionInfo{SemVer: "1.0.0", IsImmutable: true},
			InputContract: &ToolInputContract{
				ToolID:        id,
				ToolVersion:   "1.0.0",
				TenantID:      tenant,
				EnvironmentID: envID,
				Parameters:    params,
			},
		}
		if err := store.Put(ctx, tool); err != nil {
			t.Fatalf("store.Put(%s): %v", id, err)
		}
	}

	installTool("tool-mssp-sec", "env-dev", []InputParameterDefinition{
		{Name: "api_key", FunctionalType: FunctionalTypeSecretRef, Required: true},
	}, "tenant-alpha")

	// Round 2 P1 #1: MSSP caller binding a tenant-bravo secret while validating under active tenant-alpha
	// MUST be rejected with cross-scope-blocked and ZERO outbound Settings probes.
	msspProbes := 0
	msspAuthz := &stubSecretAuthorizer{
		fn: func(_ context.Context, req SecretReferenceCheckRequest) (SecretReferenceCheckResult, error) {
			msspProbes++
			return SecretReferenceCheckResult{
				Exists: true, Authorized: true, TenantID: req.TenantID, EnvironmentID: "env-dev", SecretType: "api-key",
			}, nil
		},
	}
	msspSvc := NewDefaultToolInputServiceWithAuthorizer(store, msspAuthz)
	msspCaller := NewAuthContext("mssp-1", "tenant-alpha", []string{"tenant-alpha", "tenant-bravo"}, PermStudioLibraryRead).WithEnvironment("env-dev")
	msspOut, err := msspSvc.ValidateInputBindings(ctx, &msspCaller, &ValidateInputBindingsRequest{
		TenantRef: "tenant-alpha", ToolID: "tool-mssp-sec", ToolVersion: "1.0.0",
		Bindings: []InputBinding{
			{ParameterName: "api_key", SourceType: BindingSourceSecretRef, SecretRef: NewSecretReference("shared-key", "tenant-bravo", "env-dev", "api-key")},
		},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if msspProbes != 0 || msspOut.Valid || msspOut.SecretAuthorityVerified || msspOut.InvocationReady || msspOut.State != ValidationStateCrossScopeBlocked {
		t.Fatalf("R2 P1 #1 regression: foreign-tenant MSSP secret was probed or certified: probes=%d out=%+v", msspProbes, msspOut)
	}

	// Round 2 P2 #2a: Two unscoped secret references resolving to conflicting authoritative environments must fail closed.
	installTool("tool-two-sec", "", []InputParameterDefinition{
		{Name: "s1", FunctionalType: FunctionalTypeSecretRef, Required: true},
		{Name: "s2", FunctionalType: FunctionalTypeSecretRef, Required: true},
	}, "tenant-alpha")
	conflictAuthz := &stubSecretAuthorizer{
		fn: func(_ context.Context, req SecretReferenceCheckRequest) (SecretReferenceCheckResult, error) {
			env := "env-dev"
			if req.RefID == "sec-2" {
				env = "env-prod"
			}
			return SecretReferenceCheckResult{Exists: true, Authorized: true, TenantID: "tenant-alpha", EnvironmentID: env, SecretType: "api-key"}, nil
		},
	}
	unscopedCaller := NewAuthContext("u-1", "tenant-alpha", []string{"tenant-alpha"}, PermStudioLibraryRead)
	conflictSvc := NewDefaultToolInputServiceWithAuthorizer(store, conflictAuthz)
	conflictOut, err := conflictSvc.ValidateInputBindings(ctx, &unscopedCaller, &ValidateInputBindingsRequest{
		TenantRef: "tenant-alpha", ToolID: "tool-two-sec", ToolVersion: "1.0.0",
		Bindings: []InputBinding{
			{ParameterName: "s1", SourceType: BindingSourceSecretRef, SecretRef: NewSecretReference("sec-1", "tenant-alpha", "", "api-key")},
			{ParameterName: "s2", SourceType: BindingSourceSecretRef, SecretRef: NewSecretReference("sec-2", "tenant-alpha", "", "api-key")},
		},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if conflictOut.Valid || conflictOut.SecretAuthorityVerified || conflictOut.InvocationReady || conflictOut.State != ValidationStateCrossScopeBlocked {
		t.Fatalf("R2 P2 #2 regression: conflicting authoritative secret environments accepted: %+v", conflictOut)
	}

	// Round 2 P2 #2b: Empty res.EnvironmentID followed by non-empty res.EnvironmentID must also fail closed.
	mixedEmptyAuthz := &stubSecretAuthorizer{
		fn: func(_ context.Context, req SecretReferenceCheckRequest) (SecretReferenceCheckResult, error) {
			env := ""
			if req.RefID == "sec-2" {
				env = "env-dev"
			}
			return SecretReferenceCheckResult{Exists: true, Authorized: true, TenantID: "tenant-alpha", EnvironmentID: env, SecretType: "api-key"}, nil
		},
	}
	mixedEmptyOut, err := NewDefaultToolInputServiceWithAuthorizer(store, mixedEmptyAuthz).ValidateInputBindings(ctx, &unscopedCaller, &ValidateInputBindingsRequest{
		TenantRef: "tenant-alpha", ToolID: "tool-two-sec", ToolVersion: "1.0.0",
		Bindings: []InputBinding{
			{ParameterName: "s1", SourceType: BindingSourceSecretRef, SecretRef: NewSecretReference("sec-1", "tenant-alpha", "", "api-key")},
			{ParameterName: "s2", SourceType: BindingSourceSecretRef, SecretRef: NewSecretReference("sec-2", "tenant-alpha", "", "api-key")},
		},
	})
	if err != nil || mixedEmptyOut.Valid || mixedEmptyOut.State != ValidationStateCrossScopeBlocked {
		t.Fatalf("R2 P2 #2 regression: empty + scoped authoritative secret environments accepted: err=%v out=%+v", err, mixedEmptyOut)
	}

	// Round 2 P2 #2c: Matching authoritative res.EnvironmentID backfills ValidatedBinding.EnvironmentID,
	// and rejects an accompanying unscoped entity-ref lacking that authoritative environment.
	installTool("tool-sec-and-ent", "", []InputParameterDefinition{
		{Name: "s1", FunctionalType: FunctionalTypeSecretRef, Required: true},
		{Name: "host", FunctionalType: FunctionalTypeEntityRef, Required: true},
	}, "tenant-alpha")
	devOnlyAuthz := &stubSecretAuthorizer{
		fn: func(_ context.Context, _ SecretReferenceCheckRequest) (SecretReferenceCheckResult, error) {
			return SecretReferenceCheckResult{Exists: true, Authorized: true, TenantID: "tenant-alpha", EnvironmentID: "env-dev", SecretType: "api-key"}, nil
		},
	}
	secEntSvc := NewDefaultToolInputServiceWithAuthorizer(store, devOnlyAuthz)
	unscopedEntOut, err := secEntSvc.ValidateInputBindings(ctx, &unscopedCaller, &ValidateInputBindingsRequest{
		TenantRef: "tenant-alpha", ToolID: "tool-sec-and-ent", ToolVersion: "1.0.0",
		Bindings: []InputBinding{
			{ParameterName: "s1", SourceType: BindingSourceSecretRef, SecretRef: NewSecretReference("sec-1", "tenant-alpha", "", "api-key")},
			{ParameterName: "host", SourceType: BindingSourceEntityRef, EntityRef: &EntityReference{RefID: "h-1", Kind: "host", TenantID: "tenant-alpha"}},
		},
	})
	if err != nil || unscopedEntOut.Valid || unscopedEntOut.State != ValidationStateCrossScopeBlocked {
		t.Fatalf("R2 P2 #2 regression: unscoped entity-ref mixed with env-dev authoritative secret accepted: err=%v out=%+v", err, unscopedEntOut)
	}
	// Under AUDIT-A (no implicit wildcard default), an unscoped caller cannot accept env-dev secrets;
	// matching tenant-scoped secrets succeed for an unscoped caller, and matching env-dev secrets succeed for an env-dev-authorized caller.
	unscopedBlockedOut, err := NewDefaultToolInputServiceWithAuthorizer(store, devOnlyAuthz).ValidateInputBindings(ctx, &unscopedCaller, &ValidateInputBindingsRequest{
		TenantRef: "tenant-alpha", ToolID: "tool-two-sec", ToolVersion: "1.0.0",
		Bindings: []InputBinding{
			{ParameterName: "s1", SourceType: BindingSourceSecretRef, SecretRef: NewSecretReference("sec-1", "tenant-alpha", "", "api-key")},
			{ParameterName: "s2", SourceType: BindingSourceSecretRef, SecretRef: NewSecretReference("sec-2", "tenant-alpha", "", "api-key")},
		},
	})
	if err != nil || unscopedBlockedOut.Valid || unscopedBlockedOut.State != ValidationStateCrossScopeBlocked || unscopedBlockedOut.InvocationReady {
		t.Fatalf("AUDIT-A P1-1 regression: unscoped caller accepted env-dev authoritative secrets: err=%v out=%+v", err, unscopedBlockedOut)
	}
	tenantScopedAuthz := &stubSecretAuthorizer{
		fn: func(_ context.Context, _ SecretReferenceCheckRequest) (SecretReferenceCheckResult, error) {
			return SecretReferenceCheckResult{Exists: true, Authorized: true, TenantID: "tenant-alpha", EnvironmentID: "", SecretType: "api-key"}, nil
		},
	}
	matchedTenantSecOut, err := NewDefaultToolInputServiceWithAuthorizer(store, tenantScopedAuthz).ValidateInputBindings(ctx, &unscopedCaller, &ValidateInputBindingsRequest{
		TenantRef: "tenant-alpha", ToolID: "tool-two-sec", ToolVersion: "1.0.0",
		Bindings: []InputBinding{
			{ParameterName: "s1", SourceType: BindingSourceSecretRef, SecretRef: NewSecretReference("sec-1", "tenant-alpha", "", "api-key")},
			{ParameterName: "s2", SourceType: BindingSourceSecretRef, SecretRef: NewSecretReference("sec-2", "tenant-alpha", "", "api-key")},
		},
	})
	if err != nil || !matchedTenantSecOut.Valid || !matchedTenantSecOut.SecretAuthorityVerified || !matchedTenantSecOut.InvocationReady {
		t.Fatalf("R2 P2 #2 regression: matching tenant-scoped authoritative secrets rejected: err=%v out=%+v", err, matchedTenantSecOut)
	}
	devAuthorizedCaller := unscopedCaller.WithEnvironment("", "env-dev")
	matchedTwoSecOut, err := NewDefaultToolInputServiceWithAuthorizer(store, devOnlyAuthz).ValidateInputBindings(ctx, &devAuthorizedCaller, &ValidateInputBindingsRequest{
		TenantRef: "tenant-alpha", ToolID: "tool-two-sec", ToolVersion: "1.0.0",
		Bindings: []InputBinding{
			{ParameterName: "s1", SourceType: BindingSourceSecretRef, SecretRef: NewSecretReference("sec-1", "tenant-alpha", "env-dev", "api-key")},
			{ParameterName: "s2", SourceType: BindingSourceSecretRef, SecretRef: NewSecretReference("sec-2", "tenant-alpha", "env-dev", "api-key")},
		},
	})
	if err != nil || !matchedTwoSecOut.Valid || !matchedTwoSecOut.SecretAuthorityVerified || !matchedTwoSecOut.InvocationReady {
		t.Fatalf("R2 P2 #2 regression: matching dev-authorized secrets rejected: err=%v out=%+v", err, matchedTwoSecOut)
	}
	if matchedTwoSecOut.ValidatedBindings[0].EnvironmentID != "env-dev" || matchedTwoSecOut.ValidatedBindings[1].EnvironmentID != "env-dev" {
		t.Fatalf("R2 P2 #2 regression: secret ValidatedBinding.EnvironmentID mismatch: %+v", matchedTwoSecOut.ValidatedBindings)
	}
	matchedEntOut, err := secEntSvc.ValidateInputBindings(ctx, &devAuthorizedCaller, &ValidateInputBindingsRequest{
		TenantRef: "tenant-alpha", ToolID: "tool-sec-and-ent", ToolVersion: "1.0.0",
		Bindings: []InputBinding{
			{ParameterName: "s1", SourceType: BindingSourceSecretRef, SecretRef: NewSecretReference("sec-1", "tenant-alpha", "env-dev", "api-key")},
			{ParameterName: "host", SourceType: BindingSourceEntityRef, EntityRef: &EntityReference{RefID: "h-1", Kind: "host", TenantID: "tenant-alpha", EnvironmentID: "env-dev"}},
		},
	})
	if err != nil || !matchedEntOut.Valid || !matchedEntOut.SecretAuthorityVerified || !matchedEntOut.InvocationReady {
		t.Fatalf("R2 P2 #2 regression: matching authoritative secret and entity env rejected: err=%v out=%+v", err, matchedEntOut)
	}

	// Round 2 P3 #3: SuggestInputMapping rejects mismatched embedded contract TenantID;
	// validateEmptyBindingScope enforces scope.AuthorizedEnvironments and propagates state onto default ValidatedBinding.
	installTool("tool-tenant-drift", "", []InputParameterDefinition{
		{Name: "hostname", FunctionalType: FunctionalTypeString},
	}, "tenant-bravo")
	sugResp, err := secEntSvc.SuggestInputMapping(ctx, &unscopedCaller, &SuggestInputMappingRequest{
		TenantRef: "tenant-alpha", ToolID: "tool-tenant-drift", AvailableFields: []string{"hostname"},
	})
	if err != nil || len(sugResp.Suggestions) != 0 {
		t.Fatalf("R2 P3 #3 regression: SuggestInputMapping exposed tenant-drifted embedded contract: err=%v resp=%+v", err, sugResp)
	}
	defContract := &ToolInputContract{
		ToolID: "tool-empty-env", ToolVersion: "1.0.0", TenantID: "tenant-alpha",
		Parameters: []InputParameterDefinition{
			{Name: "opt", FunctionalType: FunctionalTypeString, Required: false, DefaultValue: "safe"},
		},
	}
	emptyEnvOut := DeterministicValidateInputBindings(defContract, []InputBinding{
		{ParameterName: "opt", EnvironmentID: "env-prod"},
	}, CallerScopeContext{TenantID: "tenant-alpha", AuthorizedTenants: []string{"tenant-alpha"}, AuthorizedEnvironments: []string{"env-dev"}}, "c-empty-env")
	if emptyEnvOut.Valid || emptyEnvOut.State != ValidationStateCrossScopeBlocked || len(emptyEnvOut.ValidatedBindings) != 1 || emptyEnvOut.ValidatedBindings[0].ValidationState != ValidationStateCrossScopeBlocked {
		t.Fatalf("R2 P3 #3 regression: empty optional binding unauthorized env or default state not propagated: %+v", emptyEnvOut)
	}

	// PR #242 Codex P2 regression: empty nonexistent result, same-scope unauthorized result, and
	// cross-scope unauthorized result must emit the exact same State, Code, and Message (no existence oracle).
	devCaller := NewAuthContext("u-dev", "tenant-alpha", []string{"tenant-alpha"}, PermStudioLibraryRead).WithEnvironment("env-dev")
	runDenied := func(res SecretReferenceCheckResult) *InputValidationOutcome {
		svc := NewDefaultToolInputServiceWithAuthorizer(store, &stubSecretAuthorizer{
			fn: func(context.Context, SecretReferenceCheckRequest) (SecretReferenceCheckResult, error) {
				return res, nil
			},
		})
		out, callErr := svc.ValidateInputBindings(ctx, &devCaller, &ValidateInputBindingsRequest{
			TenantRef: "tenant-alpha", ToolID: "tool-mssp-sec", ToolVersion: "1.0.0",
			Bindings: []InputBinding{{ParameterName: "api_key", SourceType: BindingSourceSecretRef, SecretRef: NewSecretReference("probe-key", "tenant-alpha", "env-dev", "api-key")}},
		})
		if callErr != nil || out.Valid || len(out.Issues) != 1 {
			t.Fatalf("expected single denied issue, got err=%v out=%+v", callErr, out)
		}
		return out
	}
	emptyMissing := runDenied(SecretReferenceCheckResult{})
	sameScopeDenied := runDenied(SecretReferenceCheckResult{Exists: true, Authorized: false, TenantID: "tenant-alpha", EnvironmentID: "env-dev"})
	crossScopeDenied := runDenied(SecretReferenceCheckResult{Exists: true, Authorized: false, TenantID: "tenant-bravo", EnvironmentID: "env-prod"})
	if emptyMissing.State != ValidationStateRestrictedInput ||
		emptyMissing.State != sameScopeDenied.State || emptyMissing.State != crossScopeDenied.State ||
		emptyMissing.Issues[0].Code != sameScopeDenied.Issues[0].Code || emptyMissing.Issues[0].Code != crossScopeDenied.Issues[0].Code ||
		emptyMissing.Issues[0].Message != sameScopeDenied.Issues[0].Message || emptyMissing.Issues[0].Message != crossScopeDenied.Issues[0].Message {
		t.Fatalf("Codex P2 regression: denied lookup oracle exposed: empty=%+v same=%+v cross=%+v", emptyMissing.Issues[0], sameScopeDenied.Issues[0], crossScopeDenied.Issues[0])
	}
}
