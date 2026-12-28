package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func securityTestArchitecture(runtime ...ArchitectureBoundary) ArchitectureRegistry {
	boundaries := []ArchitectureBoundary{{
		ID: "product-spec", Kind: "product-documentation", Roots: []string{"cmdr-product-spec/**"},
	}}
	boundaries = append(boundaries, runtime...)
	return ArchitectureRegistry{SchemaVersion: 1, DefaultPolicy: "deny-unregistered-path", Boundaries: boundaries}
}

func securityTestGates(authActive, tenantActive bool) SecurityGateRegistry {
	authReadiness, authKey := "deferred-runtime", ""
	if authActive {
		authReadiness, authKey = "active", "auth-test-v1"
	}
	tenantReadiness, tenantKey := "deferred-runtime", ""
	if tenantActive {
		tenantReadiness, tenantKey = "active", "tenant-test-v1"
	}
	return SecurityGateRegistry{Gates: []SecurityGate{
		{ID: "SEC-AUTH-NEG-001", Readiness: authReadiness, ImplementationKey: authKey},
		{ID: "SEC-TENANT-ISO-001", Readiness: tenantReadiness, ImplementationKey: tenantKey},
	}}
}

func baseRuntimePolicy(scopes ...RuntimeSecurityScope) RuntimeSecurityPolicy {
	return RuntimeSecurityPolicy{
		SchemaVersion: 1, DefaultPolicy: "deny-unregistered-runtime-boundary",
		GlobalCoverageFloorPercent: 80, ChangedSecurityCriticalCoverageFloor: 90,
		AuthorizationGateID: "SEC-AUTH-NEG-001", TenantIsolationGateID: "SEC-TENANT-ISO-001",
		Scopes: scopes,
	}
}

func ptrFloat(v float64) *float64 { return &v }
func ptrBool(v bool) *bool        { return &v }

func TestSecurityTestAuditReportsNotApplicableWithoutRuntime(t *testing.T) {
	evidence := RuntimeSecurityEvidence{
		SchemaVersion: 1, Status: "not-applicable",
		Reason: "no product runtime",
	}
	summary, err := evaluateSecurityTestPolicy(
		securityTestArchitecture(), securityTestGates(false, false),
		baseRuntimePolicy(), evidence, nil, "0123456789abcdef0123456789abcdef01234567",
	)
	if err != nil {
		t.Fatal(err)
	}
	if summary.CoverageStatus != "not-applicable" || summary.RuntimeBoundaries != 0 || summary.RegisteredScopes != 0 {
		t.Fatalf("unexpected not-applicable summary: %#v", summary)
	}
}

func TestSecurityTestAuditRejectsUnregisteredRuntimeBoundary(t *testing.T) {
	runtime := ArchitectureBoundary{ID: "api", Kind: "product-runtime", Roots: []string{"services/api/**"}}
	evidence := RuntimeSecurityEvidence{SchemaVersion: 1, Status: "measured", SourceCommit: "0123456789abcdef0123456789abcdef01234567", GlobalCoveragePercent: ptrFloat(90)}
	if _, err := evaluateSecurityTestPolicy(
		securityTestArchitecture(runtime), securityTestGates(false, false),
		baseRuntimePolicy(), evidence, []string{"services/api/a.go"}, evidence.SourceCommit,
	); err == nil {
		t.Fatal("expected unregistered runtime boundary rejection")
	}
}

func TestSecurityTestAuditEnforcesCoverageAndNegativeTests(t *testing.T) {
	runtime := ArchitectureBoundary{ID: "api", Kind: "product-runtime", Roots: []string{"services/api/**"}}
	scope := RuntimeSecurityScope{
		BoundaryID: "api", Owner: "security-platform",
		SecurityCriticalPaths: []string{"services/api/auth/**"},
		AuthorizationRequired: true, AuthorizationRationale: "API authorizes subject access",
		TenantIsolationRequired: true, TenantIsolationRationale: "API is tenant scoped",
	}
	commit := "0123456789abcdef0123456789abcdef01234567"
	evidence := RuntimeSecurityEvidence{
		SchemaVersion: 1, Status: "measured", SourceCommit: commit, GlobalCoveragePercent: ptrFloat(82),
		Scopes: []RuntimeSecurityEvidenceScope{{
			BoundaryID: "api", ImplementationState: "implemented", ChangedSecurityCritical: true,
			ChangedSecurityCriticalPercent: ptrFloat(91),
			AuthorizationNegativePassed:    ptrBool(true), TenantIsolationNegativePassed: ptrBool(true),
		}},
	}
	summary, err := evaluateSecurityTestPolicy(
		securityTestArchitecture(runtime), securityTestGates(true, true),
		baseRuntimePolicy(scope), evidence, []string{"services/api/auth/policy.go"}, commit,
	)
	if err != nil {
		t.Fatal(err)
	}
	if summary.CoverageStatus != "measured" || summary.ChangedSecurityCriticalScopes != 1 {
		t.Fatalf("unexpected measured summary: %#v", summary)
	}
}

func TestSecurityTestAuditRejectsCoverageBelowFloors(t *testing.T) {
	runtime := ArchitectureBoundary{ID: "api", Kind: "product-runtime", Roots: []string{"services/api/**"}}
	scope := RuntimeSecurityScope{
		BoundaryID: "api", Owner: "security-platform",
		SecurityCriticalPaths:    []string{"services/api/auth/**"},
		AuthorizationRationale:   "authorization is outside this synthetic scope",
		TenantIsolationRationale: "tenant isolation is outside this synthetic scope",
	}
	commit := "0123456789abcdef0123456789abcdef01234567"
	for _, tc := range []RuntimeSecurityEvidence{
		{
			SchemaVersion: 1, Status: "measured", SourceCommit: commit, GlobalCoveragePercent: ptrFloat(79.99),
			Scopes: []RuntimeSecurityEvidenceScope{{BoundaryID: "api", ImplementationState: "implemented", ChangedSecurityCritical: false}},
		},
		{
			SchemaVersion: 1, Status: "measured", SourceCommit: commit, GlobalCoveragePercent: ptrFloat(80),
			Scopes: []RuntimeSecurityEvidenceScope{{
				BoundaryID: "api", ImplementationState: "implemented", ChangedSecurityCritical: true, ChangedSecurityCriticalPercent: ptrFloat(89.99),
			}},
		},
	} {
		if _, err := evaluateSecurityTestPolicy(
			securityTestArchitecture(runtime), securityTestGates(false, false),
			baseRuntimePolicy(scope), tc, []string{"services/api/auth/policy.go"}, commit,
		); err == nil {
			t.Fatal("expected coverage floor rejection")
		}
	}
}

func TestSecurityTestAuditRejectsStaleEvidence(t *testing.T) {
	runtime := ArchitectureBoundary{ID: "api", Kind: "product-runtime", Roots: []string{"services/api/**"}}
	scope := RuntimeSecurityScope{
		BoundaryID: "api", Owner: "security-platform",
		SecurityCriticalPaths:  []string{"services/api/**"},
		AuthorizationRationale: "not required", TenantIsolationRationale: "not required",
	}
	evidence := RuntimeSecurityEvidence{
		SchemaVersion: 1, Status: "measured",
		SourceCommit:          "0123456789abcdef0123456789abcdef01234567",
		GlobalCoveragePercent: ptrFloat(90),
		Scopes:                []RuntimeSecurityEvidenceScope{{BoundaryID: "api", ImplementationState: "implemented", ChangedSecurityCritical: true, ChangedSecurityCriticalPercent: ptrFloat(95)}},
	}
	if _, err := evaluateSecurityTestPolicy(
		securityTestArchitecture(runtime), securityTestGates(false, false),
		baseRuntimePolicy(scope), evidence, []string{"services/api/x.go"},
		"abcdef0123456789abcdef0123456789abcdef01",
	); err == nil {
		t.Fatal("expected stale evidence rejection")
	}
}

func TestSecurityScopeRejectsPathOutsideBoundary(t *testing.T) {
	boundary := ArchitectureBoundary{ID: "api", Kind: "product-runtime", Roots: []string{"services/api/**"}}
	scope := RuntimeSecurityScope{
		BoundaryID: "api", Owner: "security-platform",
		SecurityCriticalPaths:  []string{"services/other/**"},
		AuthorizationRationale: "not required", TenantIsolationRationale: "not required",
	}
	if err := validateRuntimeSecurityScope(scope, boundary); err == nil {
		t.Fatal("expected out-of-bound security path rejection")
	}
}

func TestSecurityTestAuditAcceptsReservedPreimplementationRuntime(t *testing.T) {
	runtime := ArchitectureBoundary{ID: "api", Kind: "product-runtime", Roots: []string{"services/api/**"}}
	scope := RuntimeSecurityScope{
		BoundaryID: "api", Owner: "E9-PILOT-001C",
		SecurityCriticalPaths: []string{"services/api/**"},
		AuthorizationRequired: true, AuthorizationRationale: "authorization is required before executable runtime",
		TenantIsolationRequired: true, TenantIsolationRationale: "tenant isolation is required before executable runtime",
	}
	evidence := RuntimeSecurityEvidence{
		SchemaVersion: 1, Status: "preimplementation",
		Reason: "runtime boundary is reserved but contains no executable source",
		Scopes: []RuntimeSecurityEvidenceScope{{
			BoundaryID: "api", ImplementationState: "preimplementation",
		}},
	}
	summary, err := evaluateSecurityTestPolicyWithImplementationStates(
		securityTestArchitecture(runtime), securityTestGates(false, false),
		baseRuntimePolicy(scope), evidence, []string{"services/api/README.md"},
		"0123456789abcdef0123456789abcdef01234567",
		map[string]string{"api": "preimplementation"},
	)
	if err != nil {
		t.Fatal(err)
	}
	if summary.CoverageStatus != "preimplementation" || summary.PreimplementationScopes != 1 ||
		summary.ImplementedScopes != 0 || summary.AuthorizationRequired != 1 || summary.TenantIsolationRequired != 1 {
		t.Fatalf("unexpected preimplementation summary: %#v", summary)
	}
}

func TestSecurityTestAuditRejectsPreimplementationClaimAfterRuntimeImplementation(t *testing.T) {
	runtime := ArchitectureBoundary{ID: "api", Kind: "product-runtime", Roots: []string{"services/api/**"}}
	scope := RuntimeSecurityScope{
		BoundaryID: "api", Owner: "security-platform",
		SecurityCriticalPaths:  []string{"services/api/**"},
		AuthorizationRationale: "not required yet", TenantIsolationRationale: "not required yet",
	}
	evidence := RuntimeSecurityEvidence{
		SchemaVersion: 1, Status: "preimplementation", Reason: "stale reservation",
		Scopes: []RuntimeSecurityEvidenceScope{{BoundaryID: "api", ImplementationState: "preimplementation"}},
	}
	if _, err := evaluateSecurityTestPolicyWithImplementationStates(
		securityTestArchitecture(runtime), securityTestGates(false, false),
		baseRuntimePolicy(scope), evidence, []string{"services/api/runtime.go"},
		"0123456789abcdef0123456789abcdef01234567",
		map[string]string{"api": "implemented"},
	); err == nil {
		t.Fatal("expected stale preimplementation evidence rejection")
	}
}

func TestDetectRuntimeBoundaryImplementationState(t *testing.T) {
	root := t.TempDir()
	runtimeRoot := filepath.Join(root, "services", "api")
	if err := os.MkdirAll(runtimeRoot, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(runtimeRoot, "README.md"), []byte("reserved\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	boundary := ArchitectureBoundary{ID: "api", Kind: "product-runtime", Roots: []string{"services/api/**"}}
	state, err := detectRuntimeBoundaryImplementationState(root, boundary)
	if err != nil {
		t.Fatal(err)
	}
	if state != "preimplementation" {
		t.Fatalf("expected preimplementation, got %s", state)
	}
	if err := os.WriteFile(filepath.Join(runtimeRoot, "runtime.go"), []byte("package api\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	state, err = detectRuntimeBoundaryImplementationState(root, boundary)
	if err != nil {
		t.Fatal(err)
	}
	if state != "implemented" {
		t.Fatalf("expected implemented, got %s", state)
	}
}

func TestParsePilotCoverageProfileMeasuresGlobalAndChangedStatements(t *testing.T) {
	profile := []byte("mode: atomic\n" +
		pilotSecurityModuleIdentity + "/envelope.go:10.1,12.2 2 1\n" +
		pilotSecurityModuleIdentity + "/envelope.go:14.1,18.2 3 0\n" +
		pilotSecurityModuleIdentity + "/other.go:1.1,2.2 1 1\n")
	got, err := parsePilotCoverageProfile(profile, []string{"product-runtime/context-envelope/envelope.go"})
	if err != nil {
		t.Fatal(err)
	}
	if got.GlobalPercent != 50 {
		t.Fatalf("global coverage: got %.2f want 50", got.GlobalPercent)
	}
	if got.ChangedExecutableStmts != 5 || got.ChangedExecutablePercent != 40 {
		t.Fatalf("changed coverage mismatch: %#v", got)
	}
}

func TestParsePilotCoverageProfileRejectsForeignModule(t *testing.T) {
	profile := []byte("mode: atomic\nexample.invalid/other/file.go:1.1,2.2 1 1\n")
	if _, err := parsePilotCoverageProfile(profile, nil); err == nil {
		t.Fatal("expected foreign coverage source rejection")
	}
}

func TestRuntimeSecurityAdaptersAreExplicitForKnownRuntimes(t *testing.T) {
	adapters := runtimeSecurityAdapters()
	for _, id := range []string{pilotRuntimeBoundaryID, eventSearchRuntimeBoundaryID, eventInspectionRuntimeBoundaryID, "event-inspection-http-host-runtime", huntManagementRuntimeBoundaryID, savedQueryAssetsRuntimeBoundaryID, caseQueueRuntimeBoundaryID, "command-work-queue-runtime", "investigation-timeline-runtime", "command-investigate-host-runtime", "platform-settings-runtime", "studio-catalog-runtime", "case-search-workbench-runtime"} {
		adapter, ok := adapters[id]
		if !ok {
			t.Fatalf("missing explicit runtime security adapter %s", id)
		}
		if adapter.RuntimeKind != "go" || adapter.RuntimeRoot == "" || adapter.ModuleIdentity == "" ||
			adapter.AuthorizationTestRegex == "" || adapter.TenantTestRegex == "" {
			t.Fatalf("incomplete Go runtime security adapter %s: %#v", id, adapter)
		}
	}
	frontend, ok := adapters["event-search-frontend-runtime"]
	if !ok {
		t.Fatal("missing explicit Event Search frontend runtime security adapter")
	}
	if frontend.RuntimeKind != "node" || frontend.RuntimeRoot != eventSearchFrontendSecurityRuntimeRoot ||
		len(frontend.TestFiles) != 10 || len(frontend.CoverageIncludes) != 7 ||
		frontend.AuthorizationTestRegex == "" || frontend.TenantTestRegex == "" ||
		!containsString(frontend.TestFiles, "e2e.test.mjs") ||
		!containsString(frontend.TestFiles, "inspection.test.mjs") ||
		!containsString(frontend.TestFiles, "inspection-http.test.mjs") ||
		!containsString(frontend.TestFiles, "lot5-remediation.test.mjs") ||
		!containsString(frontend.TestFiles, "lot7-ux-and-actions.test.mjs") ||
		!containsString(frontend.TestFiles, "a01-a04-a06-remediation.test.mjs") ||
		!containsString(frontend.CoverageIncludes, "inspection.mjs") ||
		!containsString(frontend.CoverageIncludes, "inspection-http.mjs") ||
		!containsString(frontend.CoverageIncludes, "search-http.mjs") {
		t.Fatalf("incomplete frontend runtime security adapter: %#v", frontend)
	}
	if len(adapters) != 14 {
		t.Fatalf("unexpected implicit runtime security adapters: %#v", adapters)
	}
	if err := validateAllRuntimeSecurityAdapters(adapters); err != nil {
		t.Fatalf("runtime security adapter manifests failed ENG-05 validation: %v", err)
	}
}

func TestParseEventSearchCoverageProfileMeasuresExactModule(t *testing.T) {
	adapter := runtimeSecurityAdapters()[eventSearchRuntimeBoundaryID]
	profile := []byte("mode: atomic\n" +
		eventSearchSecurityModuleIdentity + "/validator.go:10.1,12.2 2 1\n" +
		eventSearchSecurityModuleIdentity + "/validator.go:14.1,18.2 3 0\n")
	got, err := parseRuntimeCoverageProfile(profile, []string{"product-runtime/event-search/validator.go"}, adapter)
	if err != nil {
		t.Fatal(err)
	}
	if got.TotalStatements != 5 || got.CoveredStatements != 2 || got.GlobalPercent != 40 {
		t.Fatalf("unexpected Event Search coverage: %#v", got)
	}
	if got.ChangedExecutableStmts != 5 || got.ChangedExecutablePercent != 40 {
		t.Fatalf("unexpected changed Event Search coverage: %#v", got)
	}
}

func TestParseNodeLCOVMeasuresExactFrontendSource(t *testing.T) {
	root := t.TempDir()
	moduleRoot := filepath.Join(root, "product-runtime", "event-search-frontend")
	if err := os.MkdirAll(moduleRoot, 0o750); err != nil {
		t.Fatal(err)
	}
	lcov := []byte("TN:\nSF:state.mjs\nDA:1,1\nDA:2,1\nDA:3,0\nLF:3\nLH:2\nend_of_record\n")
	adapter := runtimeSecurityAdapter{
		BoundaryID:       "event-search-frontend-runtime",
		RuntimeRoot:      "product-runtime/event-search-frontend",
		RuntimeKind:      "node",
		CoverageIncludes: []string{"state.mjs"},
	}
	measurement, err := parseNodeLCOV(root, moduleRoot, lcov, []string{"product-runtime/event-search-frontend/state.mjs"}, adapter)
	if err != nil {
		t.Fatal(err)
	}
	if measurement.TotalStatements != 3 || measurement.CoveredStatements != 2 {
		t.Fatalf("unexpected node coverage counts: %#v", measurement)
	}
	if measurement.GlobalPercent < 66.6 || measurement.ChangedExecutablePercent < 66.6 || measurement.ChangedExecutableStmts != 3 {
		t.Fatalf("unexpected node coverage percentages: %#v", measurement)
	}
}

func TestParseNodeLCOVMeasuresMultipleExplicitFrontendSources(t *testing.T) {
	root := t.TempDir()
	moduleRoot := filepath.Join(root, "product-runtime", "event-search-frontend")
	if err := os.MkdirAll(moduleRoot, 0o750); err != nil {
		t.Fatal(err)
	}
	lcov := []byte("SF:state.mjs\nLF:2\nLH:2\nend_of_record\nSF:shell.mjs\nLF:3\nLH:3\nend_of_record\n")
	adapter := runtimeSecurityAdapter{
		BoundaryID:       "event-search-frontend-runtime",
		RuntimeRoot:      "product-runtime/event-search-frontend",
		RuntimeKind:      "node",
		CoverageIncludes: []string{"state.mjs", "shell.mjs"},
	}
	measurement, err := parseNodeLCOV(
		root,
		moduleRoot,
		lcov,
		[]string{"product-runtime/event-search-frontend/shell.mjs"},
		adapter,
	)
	if err != nil {
		t.Fatal(err)
	}
	if measurement.TotalStatements != 5 || measurement.CoveredStatements != 5 || measurement.GlobalPercent != 100 {
		t.Fatalf("unexpected multi-source node coverage: %#v", measurement)
	}
	if measurement.ChangedExecutableStmts != 3 || measurement.ChangedExecutablePercent != 100 {
		t.Fatalf("unexpected changed shell coverage: %#v", measurement)
	}
}

func TestParseNodeLCOVRejectsCoverageOutsideExpectedSource(t *testing.T) {
	root := t.TempDir()
	moduleRoot := filepath.Join(root, "product-runtime", "event-search-frontend")
	if err := os.MkdirAll(moduleRoot, 0o750); err != nil {
		t.Fatal(err)
	}
	lcov := []byte("SF:other.mjs\nLF:1\nLH:1\nend_of_record\n")
	adapter := runtimeSecurityAdapter{
		BoundaryID:       "event-search-frontend-runtime",
		RuntimeRoot:      "product-runtime/event-search-frontend",
		RuntimeKind:      "node",
		CoverageIncludes: []string{"state.mjs"},
	}
	if _, err := parseNodeLCOV(root, moduleRoot, lcov, nil, adapter); err == nil {
		t.Fatal("expected unexpected Node coverage source rejection")
	}
}

func TestVerifyGoNegativeTestSelectionRequiresActualCases(t *testing.T) {
	const selector = "^TestSecurity$/(" +
		"^case-denied$|^cross-tenant$)"
	event := func(action, pkg, name string) string {
		return `{"Action":"` + action + `","Package":"` + pkg + `","Test":"` + name + `"}` + "\n"
	}
	const pkg = "example.invalid/runtime"
	pass := func(name string) string { return event("pass", pkg, name) }
	run := func(name string) string { return event("run", pkg, name) }
	complete := run("TestSecurity/case-denied") + pass("TestSecurity/case-denied") +
		run("TestSecurity/cross-tenant") + pass("TestSecurity/cross-tenant")
	tests := []struct {
		name      string
		output    string
		wantError bool
	}{
		{"all-selected", complete, false},
		{"subpackage-within-module", event("run", pkg+"/workbench", "TestSecurity/case-denied") + event("pass", pkg+"/workbench", "TestSecurity/case-denied") + event("run", pkg+"/workbench", "TestSecurity/cross-tenant") + event("pass", pkg+"/workbench", "TestSecurity/cross-tenant"), false},
		{"prefix-colliding-external-module", event("run", pkg+"2", "TestSecurity/case-denied") + event("pass", pkg+"2", "TestSecurity/case-denied") + event("run", pkg+"2", "TestSecurity/cross-tenant") + event("pass", pkg+"2", "TestSecurity/cross-tenant"), true},
		{"complete-but-in-wrong-package", event("run", "example.invalid/unrelated", "TestSecurity/case-denied") + event("pass", "example.invalid/unrelated", "TestSecurity/case-denied") + event("run", "example.invalid/unrelated", "TestSecurity/cross-tenant") + event("pass", "example.invalid/unrelated", "TestSecurity/cross-tenant"), true},
		{"first-required-only-in-wrong-package", run("TestSecurity/cross-tenant") + pass("TestSecurity/cross-tenant") + event("run", "example.invalid/unrelated", "TestSecurity/case-denied") + event("pass", "example.invalid/unrelated", "TestSecurity/case-denied"), true},
		{"parent-only", run("TestSecurity") + pass("TestSecurity"), true},
		{"no-tests", `{"Action":"pass","Package":"example.invalid/runtime"}` + "\n", true},
		{"one-alternative-missing", run("TestSecurity/case-denied") + pass("TestSecurity/case-denied"), true},
		{"pass-without-run", pass("TestSecurity/case-denied") + pass("TestSecurity/cross-tenant"), true},
		{"run-but-not-pass", run("TestSecurity/case-denied") + run("TestSecurity/cross-tenant") + pass("TestSecurity/cross-tenant"), true},
		{"skip-but-not-pass", event("skip", pkg, "TestSecurity/case-denied") + run("TestSecurity/cross-tenant") + pass("TestSecurity/cross-tenant"), true},
		{"wrong-parent", run("TestOther/case-denied") + pass("TestOther/case-denied") + run("TestOther/cross-tenant") + pass("TestOther/cross-tenant"), true},
		{"cross-package-split", run("TestSecurity/case-denied") + pass("TestSecurity/case-denied") +
			event("run", "example.invalid/other", "TestSecurity/cross-tenant") +
			event("pass", "example.invalid/other", "TestSecurity/cross-tenant"), true},
		{"missing-package", event("run", "", "TestSecurity/case-denied") + event("pass", "", "TestSecurity/case-denied") +
			run("TestSecurity/cross-tenant") + pass("TestSecurity/cross-tenant"), true},
		{"deeper-nested-subtest", run("TestSecurity/case-denied/nested") + pass("TestSecurity/case-denied/nested") +
			run("TestSecurity/cross-tenant") + pass("TestSecurity/cross-tenant"), true},
		{"pass-precedes-run", pass("TestSecurity/case-denied") + run("TestSecurity/case-denied") +
			run("TestSecurity/cross-tenant") + pass("TestSecurity/cross-tenant"), true},
		{"invalid-json", "not JSON", true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := verifyGoNegativeTestSelection([]byte(tc.output), selector, pkg)
			if (err != nil) != tc.wantError {
				t.Fatalf("selector evidence accepted incorrectly: %v", err)
			}
		})
	}
	if err := verifyGoNegativeTestSelection([]byte(run("TestSecurity")+pass("TestSecurity")), "^TestSecurity$", pkg); err != nil {
		t.Fatalf("single top-level Go negative-test selection wrongly rejected: %v", err)
	}
	if err := verifyGoNegativeTestSelection([]byte(pass("TestSecurity")), "^TestSecurity$/^absent$", pkg); err == nil {
		t.Fatal("parent PASS forged a subtest PASS")
	}
	if err := verifyGoNegativeTestSelection([]byte(pass("TestSecurity/case-denied")), "^TestSecurity$/(^case-denied$|[", pkg); err == nil {
		t.Fatal("malformed selector accepted")
	}
	if err := verifyGoNegativeTestSelection([]byte(complete), selector, ""); err == nil {
		t.Fatal("missing adapter module identity accepted")
	}
}

func TestGoTimelineSecurityNegativeTestsExecuteAllDeclaredCases(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	adapter := runtimeSecurityAdapters()["investigation-timeline-runtime"]
	if err := runRuntimeNegativeTest(root, adapter, adapter.AuthorizationTestRegex, "authorization"); err != nil {
		t.Fatal(err)
	}
	if err := runRuntimeNegativeTest(root, adapter, adapter.TenantTestRegex, "tenant isolation"); err != nil {
		t.Fatal(err)
	}
	missing := strings.Replace(adapter.AuthorizationTestRegex, "^case-denied$", "^nonexistent-case$", 1)
	if err := runRuntimeNegativeTest(root, adapter, missing, "authorization"); err == nil {
		t.Fatal("Go tool reported success without all required negative fixtures")
	}
}

func TestGoTimelineSecurityNegativeTestsRequireModuleIdentity(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	adapter := runtimeSecurityAdapters()["investigation-timeline-runtime"]
	if err := runRuntimeNegativeTest(root, adapter, adapter.AuthorizationTestRegex, "authorization"); err != nil {
		t.Fatal(err)
	}
	adapter.ModuleIdentity = "github.com/tobianahillel-afk/cmdr/product-runtime/investigation-timeline/impostor"
	if err := runRuntimeNegativeTest(root, adapter, adapter.AuthorizationTestRegex, "authorization"); err == nil {
		t.Fatal("wrong runtime module was allowed to supply security-test evidence")
	}
}

func TestSecurityTestAuditEnforcesProductModuleBoundary(t *testing.T) {
	moduleBoundary := ArchitectureBoundary{ID: "mod-x-runtime", Kind: "product-module", Roots: []string{"product-runtime/mod-x/**"}}
	commit := "0123456789abcdef0123456789abcdef01234567"
	evidence := RuntimeSecurityEvidence{
		SchemaVersion:         1,
		Status:                "measured",
		SourceCommit:          commit,
		GlobalCoveragePercent: ptrFloat(92),
	}
	if _, err := evaluateSecurityTestPolicy(
		securityTestArchitecture(moduleBoundary), securityTestGates(true, true),
		baseRuntimePolicy(), evidence, nil, commit,
	); err == nil {
		t.Fatal("expected unregistered product-module boundary to fail security policy evaluation")
	}
	scope := RuntimeSecurityScope{
		BoundaryID:               "mod-x-runtime",
		Owner:                    "security-platform",
		SecurityCriticalPaths:    []string{"product-runtime/mod-x/**"},
		AuthorizationRequired:    true,
		AuthorizationRationale:   "module enforces auth",
		TenantIsolationRequired:  true,
		TenantIsolationRationale: "module enforces tenant isolation",
	}
	evidence.Scopes = []RuntimeSecurityEvidenceScope{{
		BoundaryID:                    "mod-x-runtime",
		ImplementationState:           "implemented",
		ChangedSecurityCritical:       false,
		AuthorizationNegativePassed:   ptrBool(true),
		TenantIsolationNegativePassed: ptrBool(true),
	}}
	summary, err := evaluateSecurityTestPolicy(
		securityTestArchitecture(moduleBoundary), securityTestGates(true, true),
		baseRuntimePolicy(scope), evidence, []string{"engineering/testing/runtime-security-evidence.json"}, commit,
	)
	if err != nil {
		t.Fatalf("expected registered product-module boundary to pass: %v", err)
	}
	if summary.RuntimeBoundaries != 1 || summary.RegisteredScopes != 1 {
		t.Fatalf("unexpected product-module summary: %+v", summary)
	}
}

func TestRunCommittedRuntimeSecurityEvidenceAudit_DetectsStaleSecurityGatesGo(t *testing.T) {
	runGit := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...) // #nosec G204 -- fixed git command on test TempDir
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v failed: %v (%s)", args, err, string(out))
		}
		return strings.TrimSpace(string(out))
	}

	root := seedSyntheticSecurityRepo(t)
	gatesGoPath := filepath.Join(root, "tools", "cmdr-dev", "security_gates.go")
	writeTextFixture(t, gatesGoPath, "package main\n")

	runGit("-C", root, "init")
	runGit("-C", root, "config", "user.name", "Test")
	runGit("-C", root, "config", "user.email", "test@example.com")
	runGit("-C", root, "add", ".")
	runGit("-C", root, "commit", "-m", "baseline")
	baseCommit := runGit("-C", root, "rev-parse", "HEAD")

	writeJSONFixture(t, filepath.Join(root, filepath.FromSlash(runtimeSecurityEvidencePath)), RuntimeSecurityEvidence{
		SchemaVersion:         1,
		Status:                "measured",
		Reason:                "measured runtime security evidence",
		SourceCommit:          baseCommit,
		GlobalCoveragePercent: ptrFloat(92.0),
		Scopes: []RuntimeSecurityEvidenceScope{
			{
				BoundaryID:                    "mod-a-runtime",
				ImplementationState:           "implemented",
				ChangedSecurityCritical:       false,
				AuthorizationNegativePassed:   ptrBool(true),
				TenantIsolationNegativePassed: ptrBool(true),
			},
			{
				BoundaryID:                    "mod-b-runtime",
				ImplementationState:           "implemented",
				ChangedSecurityCritical:       false,
				AuthorizationNegativePassed:   ptrBool(true),
				TenantIsolationNegativePassed: ptrBool(true),
			},
		},
	})
	runGit("-C", root, "add", runtimeSecurityEvidencePath)
	runGit("-C", root, "commit", "-m", "record baseline evidence")

	if _, err := runCommittedRuntimeSecurityEvidenceAudit(root); err != nil {
		t.Fatalf("expected baseline evidence audit to pass before security_gates.go edit: %v", err)
	}

	writeTextFixture(t, gatesGoPath, "package main\n\n// modified after source_commit\n")
	runGit("-C", root, "add", "tools/cmdr-dev/security_gates.go")
	runGit("-C", root, "commit", "-m", "modify security_gates.go")

	if _, err := runCommittedRuntimeSecurityEvidenceAudit(root); err == nil || !strings.Contains(err.Error(), "stale") {
		t.Fatalf("expected modifying tools/cmdr-dev/security_gates.go after source_commit to fail closed as stale, got: %v", err)
	}
}

func TestComputeWatchedTreeDigestAndPolicyValidation(t *testing.T) {
	runGit := func(root string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", root}, args...)...) // #nosec G204 -- fixed git command on test TempDir
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v failed: %v (%s)", args, err, string(out))
		}
		return strings.TrimSpace(string(out))
	}

	// Invalid commit fails closed.
	if _, err := computeWatchedTreeDigest(t.TempDir(), "not-a-commit"); err == nil {
		t.Fatal("expected invalid commit to fail computeWatchedTreeDigest")
	}

	// Repo with zero watched entries fails closed.
	emptyRepo := t.TempDir()
	writeTextFixture(t, filepath.Join(emptyRepo, "README.md"), "empty\n")
	runGit(emptyRepo, "init")
	runGit(emptyRepo, "config", "user.name", "Test")
	runGit(emptyRepo, "config", "user.email", "test@example.com")
	runGit(emptyRepo, "add", "README.md")
	runGit(emptyRepo, "commit", "-m", "only readme")
	emptyHead := runGit(emptyRepo, "rev-parse", "HEAD")
	if _, err := computeWatchedTreeDigest(emptyRepo, emptyHead); err == nil {
		t.Fatal("expected repo with zero watched tree entries to fail closed")
	}

	// Deterministic across repeated calls and unchanged across unwatched commits, changes on watched commits.
	repo := seedSyntheticSecurityRepo(t)
	runGit(repo, "init")
	runGit(repo, "config", "user.name", "Test")
	runGit(repo, "config", "user.email", "test@example.com")
	runGit(repo, "add", ".")
	runGit(repo, "commit", "-m", "baseline")
	c1 := runGit(repo, "rev-parse", "HEAD")
	d1, err := computeWatchedTreeDigest(repo, c1)
	if err != nil {
		t.Fatalf("computeWatchedTreeDigest c1 failed: %v", err)
	}
	if !watchedTreeDigestPattern.MatchString(d1) {
		t.Fatalf("invalid digest format: %q", d1)
	}
	d1Again, err := computeWatchedTreeDigest(repo, c1)
	if err != nil || d1Again != d1 {
		t.Fatalf("expected deterministic digest, got %q vs %q (err=%v)", d1Again, d1, err)
	}

	writeTextFixture(t, filepath.Join(repo, "README.md"), "unwatched\n")
	runGit(repo, "add", "README.md")
	runGit(repo, "commit", "-m", "unwatched")
	c2 := runGit(repo, "rev-parse", "HEAD")
	d2, err := computeWatchedTreeDigest(repo, c2)
	if err != nil || d2 != d1 {
		t.Fatalf("expected unwatched commit digest to stay %q, got %q (err=%v)", d1, d2, err)
	}

	writeTextFixture(t, filepath.Join(repo, "product-runtime", "mod-a", "mod.go"), "package moda\n\nfunc Changed() bool { return true }\n")
	runGit(repo, "add", "product-runtime/mod-a/mod.go")
	runGit(repo, "commit", "-m", "watched")
	c3 := runGit(repo, "rev-parse", "HEAD")
	d3, err := computeWatchedTreeDigest(repo, c3)
	if err != nil || d3 == d1 {
		t.Fatalf("expected watched commit digest to differ from %q, got %q (err=%v)", d1, d3, err)
	}

	// evaluateSecurityTestPolicy rejects malformed watched_tree_digest and accepts valid sha256:<64-hex>.
	runtime := ArchitectureBoundary{ID: "api", Kind: "product-runtime", Roots: []string{"services/api/**"}}
	scope := RuntimeSecurityScope{
		BoundaryID: "api", Owner: "security-platform",
		SecurityCriticalPaths:  []string{"services/api/**"},
		AuthorizationRationale: "not required", TenantIsolationRationale: "not required",
	}
	commit := "0123456789abcdef0123456789abcdef01234567"
	validEv := RuntimeSecurityEvidence{
		SchemaVersion:         1,
		Status:                "measured",
		Reason:                "measured",
		SourceCommit:          commit,
		WatchedTreeDigest:     d3,
		GlobalCoveragePercent: ptrFloat(92),
		Scopes: []RuntimeSecurityEvidenceScope{{
			BoundaryID: "api", ImplementationState: "implemented", ChangedSecurityCritical: false,
		}},
	}
	if _, err := evaluateSecurityTestPolicy(
		securityTestArchitecture(runtime), securityTestGates(false, false),
		baseRuntimePolicy(scope), validEv, []string{"README.md"}, commit,
	); err != nil {
		t.Fatalf("expected valid watched_tree_digest in evaluateSecurityTestPolicy to pass: %v", err)
	}

	badEv := validEv
	badEv.WatchedTreeDigest = "sha256:bad"
	if _, err := evaluateSecurityTestPolicy(
		securityTestArchitecture(runtime), securityTestGates(false, false),
		baseRuntimePolicy(scope), badEv, []string{"README.md"}, commit,
	); err == nil {
		t.Fatal("expected malformed watched_tree_digest in evaluateSecurityTestPolicy to fail")
	}
}

func TestENG05_SecurityManifestRejectsWildcardAndGenericSingleTestReuse(t *testing.T) {
	validManifest := func() runtimeSecurityAdapter {
		return runtimeSecurityAdapter{
			BoundaryID:             "sample-runtime",
			RuntimeRoot:            "product-runtime/sample",
			RuntimeKind:            "go",
			ModuleIdentity:         "example.invalid/sample",
			AuthorizationTestRegex: "^TestAuthDenied$",
			TenantTestRegex:        "^TestCrossTenantDenied$",
			SecurityGuarantees: []SecurityGuaranteeRequirement{
				{Guarantee: "authentication", Required: true, RequiredTests: []string{"TestSessionInvalidRejected"}},
				{Guarantee: "authorization", Required: true, RequiredTests: []string{"TestAuthDenied"}},
				{Guarantee: "tenant_isolation", Required: true, RequiredTests: []string{"TestCrossTenantDenied"}},
				{Guarantee: "environment_isolation", Required: true, RequiredTests: []string{"TestCrossEnvDenied"}},
				{Guarantee: "revocation", Required: true, RequiredTests: []string{"TestRevokedPrincipalDenied"}},
				{Guarantee: "redaction", Required: true, RequiredTests: []string{"TestSecretsRedacted"}},
				{Guarantee: "integrity", Required: true, RequiredTests: []string{"TestForgedTokenRejected"}},
				{Guarantee: "concurrency", Required: true, RequiredTests: []string{"TestConcurrentWritesSafe"}},
				{Guarantee: "persistence", Required: true, RequiredTests: []string{"TestDurableReloadSafe"}},
			},
		}
	}

	if err := validateRuntimeSecurityAdapterManifest(validManifest()); err != nil {
		t.Fatalf("expected valid explicit manifest to pass: %v", err)
	}

	// 1. Permissive wildcard regex in AuthorizationTestRegex or TenantTestRegex must fail closed.
	wildAuth := validManifest()
	wildAuth.AuthorizationTestRegex = "^Test.*Authorization.*"
	if err := validateRuntimeSecurityAdapterManifest(wildAuth); err == nil {
		t.Fatal("expected wildcard AuthorizationTestRegex to fail closed")
	}
	wildTenant := validManifest()
	wildTenant.TenantTestRegex = "^TestTenant.+"
	if err := validateRuntimeSecurityAdapterManifest(wildTenant); err == nil {
		t.Fatal("expected wildcard TenantTestRegex to fail closed")
	}
	charClassAuth := validManifest()
	charClassAuth.AuthorizationTestRegex = "^Test[A-Za-z]*$"
	if err := validateRuntimeSecurityAdapterManifest(charClassAuth); err == nil {
		t.Fatal("expected character-class/quantifier AuthorizationTestRegex to fail closed")
	}
	quantTenant := validManifest()
	quantTenant.TenantTestRegex = "^TestTenant.{1,99}$"
	if err := validateRuntimeSecurityAdapterManifest(quantTenant); err == nil {
		t.Fatal("expected quantifier TenantTestRegex to fail closed")
	}

	// 2. Wildcard inside RequiredTests must fail closed.
	wildGuarantee := validManifest()
	wildGuarantee.SecurityGuarantees[1].RequiredTests = []string{"TestAuth.*"}
	if err := validateRuntimeSecurityAdapterManifest(wildGuarantee); err == nil {
		t.Fatal("expected wildcard in SecurityGuarantees to fail closed")
	}

	// 3. Generic single authorization test reused across all categories MUST fail closed.
	genericAll := validManifest()
	for i := range genericAll.SecurityGuarantees {
		genericAll.SecurityGuarantees[i].Required = true
		genericAll.SecurityGuarantees[i].RequiredTests = []string{"TestGenericAuthorization"}
	}
	if err := validateRuntimeSecurityAdapterManifest(genericAll); err == nil {
		t.Fatal("expected single generic authorization test reused across all guarantees to fail closed")
	}

	// 4. Identical authorization and tenant_isolation sets must fail closed.
	sameAuthTenant := validManifest()
	sameAuthTenant.SecurityGuarantees[2].RequiredTests = []string{"TestAuthDenied"}
	if err := validateRuntimeSecurityAdapterManifest(sameAuthTenant); err == nil {
		t.Fatal("expected identical authorization and tenant_isolation test sets to fail closed")
	}

	// 5. Missing canonical guarantee fails closed.
	missingGuarantee := validManifest()
	missingGuarantee.SecurityGuarantees = missingGuarantee.SecurityGuarantees[:8]
	if err := validateRuntimeSecurityAdapterManifest(missingGuarantee); err == nil {
		t.Fatal("expected missing canonical guarantee to fail closed")
	}

	// 6. verifyGoExactMandatoryTests enforces exact run+pass in exact module and rejects skip/fail/missing.
	pkg := "example.invalid/sample"
	line := func(action, p, test string) string {
		return `{"Action":"` + action + `","Package":"` + p + `","Test":"` + test + `"}` + "\n"
	}
	okStream := line("run", pkg, "TestAuthDenied") + line("pass", pkg, "TestAuthDenied") +
		line("run", pkg, "TestCrossTenantDenied") + line("pass", pkg, "TestCrossTenantDenied")
	if err := verifyGoExactMandatoryTests([]byte(okStream), []string{"TestAuthDenied", "TestCrossTenantDenied"}, pkg); err != nil {
		t.Fatalf("expected valid Go mandatory test stream to pass: %v", err)
	}
	skipStream := line("run", pkg, "TestAuthDenied") + line("skip", pkg, "TestAuthDenied")
	if err := verifyGoExactMandatoryTests([]byte(skipStream), []string{"TestAuthDenied"}, pkg); err == nil {
		t.Fatal("expected skipped mandatory Go test to fail closed")
	}
	if err := verifyGoExactMandatoryTests([]byte(line("run", pkg, "TestGenericAuthorization")+line("pass", pkg, "TestGenericAuthorization")), []string{"TestCrossTenantDenied"}, pkg); err == nil {
		t.Fatal("expected generic auth test to fail when distinct tenant isolation test is required")
	}
}
