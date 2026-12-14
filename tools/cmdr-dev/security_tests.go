package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

const (
	runtimeSecurityPolicyPath   = "engineering/security/runtime-security-policy.json"
	runtimeSecurityEvidencePath = "engineering/testing/runtime-security-evidence.json"
)

type RuntimeSecurityScope struct {
	BoundaryID               string   `json:"boundary_id"`
	Owner                    string   `json:"owner"`
	SecurityCriticalPaths    []string `json:"security_critical_paths"`
	AuthorizationRequired    bool     `json:"authorization_required"`
	AuthorizationRationale   string   `json:"authorization_rationale"`
	TenantIsolationRequired  bool     `json:"tenant_isolation_required"`
	TenantIsolationRationale string   `json:"tenant_isolation_rationale"`
}

type RuntimeSecurityPolicy struct {
	SchemaVersion                        int                    `json:"schema_version"`
	DefaultPolicy                        string                 `json:"default_policy"`
	GlobalCoverageFloorPercent           float64                `json:"global_coverage_floor_percent"`
	ChangedSecurityCriticalCoverageFloor float64                `json:"changed_security_critical_coverage_floor_percent"`
	AuthorizationGateID                  string                 `json:"authorization_gate_id"`
	TenantIsolationGateID                string                 `json:"tenant_isolation_gate_id"`
	Scopes                               []RuntimeSecurityScope `json:"scopes"`
}

type RuntimeSecurityEvidenceScope struct {
	BoundaryID                     string   `json:"boundary_id"`
	ImplementationState            string   `json:"implementation_state"`
	ChangedSecurityCritical        bool     `json:"changed_security_critical"`
	ChangedSecurityCriticalPercent *float64 `json:"changed_security_critical_coverage_percent"`
	AuthorizationNegativePassed    *bool    `json:"authorization_negative_passed"`
	TenantIsolationNegativePassed  *bool    `json:"tenant_isolation_negative_passed"`
}

type RuntimeSecurityEvidence struct {
	SchemaVersion         int                            `json:"schema_version"`
	Status                string                         `json:"status"`
	Reason                string                         `json:"reason"`
	SourceCommit          string                         `json:"source_commit"`
	WatchedTreeDigest     string                         `json:"watched_tree_digest,omitempty"`
	GlobalCoveragePercent *float64                       `json:"global_coverage_percent"`
	Scopes                []RuntimeSecurityEvidenceScope `json:"scopes"`
}

type SecurityTestAuditSummary struct {
	RuntimeBoundaries             int      `json:"runtime_boundaries"`
	RegisteredScopes              int      `json:"registered_scopes"`
	PreimplementationScopes       int      `json:"preimplementation_scopes"`
	ImplementedScopes             int      `json:"implemented_scopes"`
	AuthorizationRequired         int      `json:"authorization_required"`
	TenantIsolationRequired       int      `json:"tenant_isolation_required"`
	ChangedSecurityCriticalScopes int      `json:"changed_security_critical_scopes"`
	CoverageStatus                string   `json:"coverage_status"`
	GlobalCoveragePercent         *float64 `json:"global_coverage_percent,omitempty"`
	GlobalCoverageFloorPercent    float64  `json:"global_coverage_floor_percent"`
	ChangedCoverageFloorPercent   float64  `json:"changed_security_critical_coverage_floor_percent"`
	NotApplicableReason           string   `json:"not_applicable_reason,omitempty"`
}

const (
	pilotSecurityRuntimeRoot                     = "product-runtime/context-envelope"
	pilotSecurityModuleIdentity                  = "github.com/tobianahillel-afk/cmdr/product-runtime/context-envelope"
	pilotAuthorizationTestRegexp                 = "^TestProjectMatchesPredeclaredContractFixtures$/^permission-denied-masks-protected-refs$"
	pilotTenantTestRegexp                        = "^TestProjectMatchesPredeclaredContractFixtures$/(^tenant-change-clears-inherited-environment$|^environment-tenant-mismatch-is-cleared$)"
	eventSearchSecurityRuntimeRoot               = "product-runtime/event-search"
	eventSearchSecurityModuleIdentity            = "github.com/tobianahillel-afk/cmdr/product-runtime/event-search"
	eventSearchAuthorizationTestRegexp           = "^TestValidateContractFixtures$/^permission-denied-masks-protected-data$"
	eventSearchTenantTestRegexp                  = "^TestValidateContractFixtures$/(^missing-tenant-is-rejected$|^wildcard-tenant-is-rejected$|^cross-tenant-is-rejected$)"
	eventInspectionSecurityRuntimeRoot           = "product-runtime/event-inspection"
	eventInspectionSecurityModuleIdentity        = "github.com/tobianahillel-afk/cmdr/product-runtime/event-inspection"
	eventInspectionAuthorizationTestRegexp       = "^TestProjectMatchesPredeclaredContractFixtures$/^permission-denied-masks-projection$"
	eventInspectionTenantTestRegexp              = "^TestProjectMatchesPredeclaredContractFixtures$/(^missing-tenant-is-rejected$|^wildcard-tenant-is-rejected$|^cross-tenant-is-rejected$|^event-tenant-mismatch-is-rejected$)"
	huntManagementSecurityRuntimeRoot            = "product-runtime/hunt-management"
	huntManagementSecurityModuleIdentity         = "github.com/tobianahillel-afk/cmdr/product-runtime/hunt-management"
	huntManagementAuthorizationTestRegexp        = "^TestProjectMatchesPredeclaredContractFixtures$/^denied-reference-is-rejected$"
	huntManagementTenantTestRegexp               = "^TestProjectMatchesPredeclaredContractFixtures$/(^missing-tenant-is-rejected$|^wildcard-tenant-is-rejected$|^cross-tenant-workspace-is-rejected$|^cross-tenant-reference-is-rejected$)"
	savedQueryAssetsSecurityRuntimeRoot          = "product-runtime/saved-query-assets"
	savedQueryAssetsSecurityModuleIdentity       = "github.com/tobianahillel-afk/cmdr/product-runtime/saved-query-assets"
	savedQueryAssetsAuthorizationTestRegexp      = "^TestProjectMatchesPredeclaredContractFixtures$/(^asset-access-denied-is-rejected$|^query-access-denied-is-rejected$)"
	savedQueryAssetsTenantTestRegexp             = "^TestProjectMatchesPredeclaredContractFixtures$/(^missing-tenant-is-rejected$|^wildcard-tenant-is-rejected$|^cross-tenant-asset-is-rejected$|^cross-tenant-query-is-rejected$|^cross-tenant-source-is-rejected$)"
	commandWorkQueueSecurityRuntimeRoot          = "product-runtime/work-queue"
	commandWorkQueueSecurityModuleIdentity       = "github.com/tobianahillel-afk/cmdr/product-runtime/work-queue"
	commandWorkQueueAuthorizationTestRegexp      = "^TestCanonicalSixViewsWithRealAuthorization$|^TestReadOnlyQueueFailsClosedForMissingScopeViewAndProvider$"
	commandWorkQueueTenantTestRegexp             = "^TestReadOnlyQueueFailsClosedForMissingScopeViewAndProvider$|^TestCanonicalSixViewsWithRealAuthorization$"
	caseQueueSecurityRuntimeRoot                 = "product-runtime/case-queue"
	caseQueueSecurityModuleIdentity              = "github.com/tobianahillel-afk/cmdr/product-runtime/case-queue"
	caseQueueAuthorizationTestRegexp             = "^TestProjectMatchesPredeclaredContractFixtures$/^permission-filtered-case-is-hidden$"
	caseQueueTenantTestRegexp                    = "^TestProjectMatchesPredeclaredContractFixtures$/(^missing-tenant-is-rejected$|^wildcard-tenant-is-rejected$|^cross-tenant-case-is-rejected$|^cross-tenant-incident-is-rejected$|^cross-tenant-finding-is-rejected$|^cross-tenant-saved-view-is-rejected$)"
	investigationTimelineSecurityRuntimeRoot     = "product-runtime/investigation-timeline"
	investigationTimelineSecurityModuleIdentity  = "github.com/tobianahillel-afk/cmdr/product-runtime/investigation-timeline"
	investigationTimelineAuthorizationTestRegexp = "^TestProjectMatchesContractFixtures$/(^case-denied$|^timeline-denied$|^unknown-case-access-denied$|^hidden-source-masked$)"
	investigationTimelineTenantTestRegexp        = "^TestProjectMatchesContractFixtures$/(^no-tenant-denied$|^wildcard-tenant-denied$|^no-environment-denied$|^cross-tenant-entry-masked$)"
	eventSearchFrontendSecurityRuntimeRoot       = "product-runtime/event-search-frontend"
	eventSearchFrontendAuthorizationTestRegexp   = "^(authorization-state-cannot-be-deeplinked|permission-denied-reveals-no-protected-content|permission-denied-outcome-clears-results-and-exposes-no-protected-projection)$"
	eventSearchFrontendTenantTestRegexp          = "^(tenant-mismatch-is-rejected|tenant-wildcard-is-rejected|transport-tenant-mismatch-fails-closed)$"
)

const eventInspectionHostSecurityRuntimeRoot = "product-runtime/event-inspection-host"
const eventInspectionHostSecurityModuleIdentity = "github.com/tobianahillel-afk/cmdr/product-runtime/event-inspection-host"
const eventInspectionHostAuthorizationTestRegexp = "^TestDeniedSearchNeverCallsTelemetryAndDenialsAreGeneric$"
const eventInspectionHostTenantTestRegexp = "^TestSessionScopeIsNeverTakenFromClient$"

type runtimeSecurityAdapter struct {
	BoundaryID             string
	RuntimeRoot            string
	RuntimeKind            string
	ModuleIdentity         string
	TestFiles              []string
	CoverageIncludes       []string
	AuthorizationTestRegex string
	TenantTestRegex        string
}

func runtimeSecurityAdapters() map[string]runtimeSecurityAdapter {
	return map[string]runtimeSecurityAdapter{
		pilotRuntimeBoundaryID: {
			BoundaryID: pilotRuntimeBoundaryID, RuntimeRoot: pilotSecurityRuntimeRoot, RuntimeKind: "go",
			ModuleIdentity:         pilotSecurityModuleIdentity,
			AuthorizationTestRegex: pilotAuthorizationTestRegexp,
			TenantTestRegex:        pilotTenantTestRegexp,
		},
		eventSearchRuntimeBoundaryID: {
			BoundaryID: eventSearchRuntimeBoundaryID, RuntimeRoot: eventSearchSecurityRuntimeRoot, RuntimeKind: "go",
			ModuleIdentity:         eventSearchSecurityModuleIdentity,
			AuthorizationTestRegex: eventSearchAuthorizationTestRegexp,
			TenantTestRegex:        eventSearchTenantTestRegexp,
		},
		eventInspectionRuntimeBoundaryID: {
			BoundaryID: eventInspectionRuntimeBoundaryID, RuntimeRoot: eventInspectionSecurityRuntimeRoot, RuntimeKind: "go",
			ModuleIdentity:         eventInspectionSecurityModuleIdentity,
			AuthorizationTestRegex: eventInspectionAuthorizationTestRegexp,
			TenantTestRegex:        eventInspectionTenantTestRegexp,
		},
		"event-inspection-http-host-runtime": {
			BoundaryID: "event-inspection-http-host-runtime", RuntimeRoot: eventInspectionHostSecurityRuntimeRoot, RuntimeKind: "go",
			ModuleIdentity:         eventInspectionHostSecurityModuleIdentity,
			AuthorizationTestRegex: eventInspectionHostAuthorizationTestRegexp,
			TenantTestRegex:        eventInspectionHostTenantTestRegexp,
		},
		huntManagementRuntimeBoundaryID: {
			BoundaryID: huntManagementRuntimeBoundaryID, RuntimeRoot: huntManagementSecurityRuntimeRoot, RuntimeKind: "go",
			ModuleIdentity:         huntManagementSecurityModuleIdentity,
			AuthorizationTestRegex: huntManagementAuthorizationTestRegexp,
			TenantTestRegex:        huntManagementTenantTestRegexp,
		},
		savedQueryAssetsRuntimeBoundaryID: {
			BoundaryID: savedQueryAssetsRuntimeBoundaryID, RuntimeRoot: savedQueryAssetsSecurityRuntimeRoot, RuntimeKind: "go",
			ModuleIdentity:         savedQueryAssetsSecurityModuleIdentity,
			AuthorizationTestRegex: savedQueryAssetsAuthorizationTestRegexp,
			TenantTestRegex:        savedQueryAssetsTenantTestRegexp,
		},
		"command-work-queue-runtime": {
			BoundaryID: "command-work-queue-runtime", RuntimeRoot: commandWorkQueueSecurityRuntimeRoot, RuntimeKind: "go",
			ModuleIdentity:         commandWorkQueueSecurityModuleIdentity,
			AuthorizationTestRegex: commandWorkQueueAuthorizationTestRegexp,
			TenantTestRegex:        commandWorkQueueTenantTestRegexp,
		},
		caseQueueRuntimeBoundaryID: {
			BoundaryID: caseQueueRuntimeBoundaryID, RuntimeRoot: caseQueueSecurityRuntimeRoot, RuntimeKind: "go",
			ModuleIdentity:         caseQueueSecurityModuleIdentity,
			AuthorizationTestRegex: caseQueueAuthorizationTestRegexp,
			TenantTestRegex:        caseQueueTenantTestRegexp,
		},
		"command-investigate-host-runtime": {
			BoundaryID:  "command-investigate-host-runtime",
			RuntimeRoot: "product-runtime/command-investigate-host", RuntimeKind: "go",
			ModuleIdentity:         "github.com/tobianahillel-afk/cmdr/product-runtime/command-investigate-host",
			AuthorizationTestRegex: "^TestRealSameOriginCommandToInvestigateNavigationIndependentlyReauthorizes$|^TestSameOriginHostRoutesFailClosedWithoutGrantingOrRedirecting$",
			TenantTestRegex:        "^TestRealSameOriginCommandToInvestigateNavigationIndependentlyReauthorizes$|^TestSameOriginHostRoutesFailClosedWithoutGrantingOrRedirecting$",
		},
		"investigation-timeline-runtime": {
			BoundaryID: "investigation-timeline-runtime", RuntimeRoot: investigationTimelineSecurityRuntimeRoot, RuntimeKind: "go",
			ModuleIdentity:         investigationTimelineSecurityModuleIdentity,
			AuthorizationTestRegex: investigationTimelineAuthorizationTestRegexp,
			TenantTestRegex:        investigationTimelineTenantTestRegexp,
		},
		"event-search-frontend-runtime": {
			BoundaryID: "event-search-frontend-runtime", RuntimeRoot: eventSearchFrontendSecurityRuntimeRoot, RuntimeKind: "node",
			TestFiles:              []string{"state.test.mjs", "shell.test.mjs", "results.test.mjs", "integration.test.mjs", "e2e.test.mjs"},
			CoverageIncludes:       []string{"state.mjs", "shell.mjs", "results.mjs", "integration.mjs"},
			AuthorizationTestRegex: eventSearchFrontendAuthorizationTestRegexp,
			TenantTestRegex:        eventSearchFrontendTenantTestRegexp,
		},
		"platform-settings-runtime": {
			BoundaryID:             "platform-settings-runtime",
			RuntimeRoot:            "product-runtime/platform-settings",
			RuntimeKind:            "go",
			ModuleIdentity:         "github.com/tobianahillel-afk/cmdr/product-runtime/platform-settings",
			AuthorizationTestRegex: "^TestAuthorization.*",
			TenantTestRegex:        "^TestTenantIsolation.*|^TestAuthorizationAndTenantIsolation.*",
		},
		"studio-catalog-runtime": {
			BoundaryID:             "studio-catalog-runtime",
			RuntimeRoot:            "product-runtime/studio-catalog",
			RuntimeKind:            "go",
			ModuleIdentity:         "github.com/tobianahillel-afk/cmdr/product-runtime/studio-catalog",
			AuthorizationTestRegex: "^Test.*Authorization.*|^Test.*Permission.*|^Test.*Access.*",
			TenantTestRegex:        "^Test.*Tenant.*",
		},
		"case-search-workbench-runtime": {
			BoundaryID:             "case-search-workbench-runtime",
			RuntimeRoot:            "product-runtime/case-search-workbench",
			RuntimeKind:            "go",
			ModuleIdentity:         "github.com/tobianahillel-afk/cmdr/product-runtime/case-search-workbench",
			AuthorizationTestRegex: "^TestCaseSearch.*|^TestAuthorized.*",
			TenantTestRegex:        "^TestCaseSearch.*|^TestAuthorized.*",
		},
	}
}

type RuntimeCoverageMeasurement struct {
	GlobalPercent            float64
	ChangedExecutablePercent float64
	ChangedExecutableStmts   int
	TotalStatements          int
	CoveredStatements        int
}

func generateMeasuredRuntimeSecurityEvidence(root, tempDir, changesFile string) (RuntimeSecurityEvidence, bool, error) {
	var architecture ArchitectureRegistry
	if err := decodeStrict(root, filepath.Join(root, filepath.FromSlash(architectureRegistryPath)), &architecture); err != nil {
		return RuntimeSecurityEvidence{}, false, err
	}
	if err := validateArchitectureRegistry(architecture); err != nil {
		return RuntimeSecurityEvidence{}, false, err
	}
	var policy RuntimeSecurityPolicy
	if err := decodeStrict(root, filepath.Join(root, filepath.FromSlash(runtimeSecurityPolicyPath)), &policy); err != nil {
		return RuntimeSecurityEvidence{}, false, err
	}
	if err := validateRuntimeSecurityPolicy(policy); err != nil {
		return RuntimeSecurityEvidence{}, false, err
	}
	if strings.TrimSpace(changesFile) == "" {
		return RuntimeSecurityEvidence{}, false, fmt.Errorf("measured runtime security evidence requires changed-path evidence")
	}
	changed, err := readChangedPaths(root, changesFile)
	if err != nil {
		return RuntimeSecurityEvidence{}, false, err
	}
	states, err := detectRuntimeImplementationStates(root, architecture)
	if err != nil {
		return RuntimeSecurityEvidence{}, false, err
	}

	scopeByBoundary := map[string]RuntimeSecurityScope{}
	for _, scope := range policy.Scopes {
		scopeByBoundary[scope.BoundaryID] = scope
	}
	adapters := runtimeSecurityAdapters()
	measurements := map[string]RuntimeCoverageMeasurement{}
	authorizationPassed := map[string]bool{}
	tenantPassed := map[string]bool{}
	implemented := 0
	preimplementation := 0
	totalStatements := 0
	coveredStatements := 0

	var boundaryIDs []string
	for boundaryID := range states {
		boundaryIDs = append(boundaryIDs, boundaryID)
	}
	sort.Strings(boundaryIDs)
	for _, boundaryID := range boundaryIDs {
		state := states[boundaryID]
		switch state {
		case "preimplementation":
			preimplementation++
			continue
		case "implemented":
			implemented++
		default:
			return RuntimeSecurityEvidence{}, false, fmt.Errorf("unknown runtime implementation state %q", state)
		}

		adapter, ok := adapters[boundaryID]
		if !ok {
			return RuntimeSecurityEvidence{}, false, fmt.Errorf("implemented runtime %s has no measured evidence adapter", boundaryID)
		}
		scope, ok := scopeByBoundary[boundaryID]
		if !ok {
			return RuntimeSecurityEvidence{}, false, fmt.Errorf("implemented runtime %s has no security scope", boundaryID)
		}
		coverage, err := measureRuntimeCoverage(root, tempDir, changed, adapter)
		if err != nil {
			return RuntimeSecurityEvidence{}, false, fmt.Errorf("%s coverage: %w", boundaryID, err)
		}
		measurements[boundaryID] = coverage
		totalStatements += coverage.TotalStatements
		coveredStatements += coverage.CoveredStatements

		if scope.AuthorizationRequired {
			if err := runRuntimeNegativeTest(root, adapter, adapter.AuthorizationTestRegex, "authorization"); err != nil {
				return RuntimeSecurityEvidence{}, false, err
			}
			authorizationPassed[boundaryID] = true
		}
		if scope.TenantIsolationRequired {
			if err := runRuntimeNegativeTest(root, adapter, adapter.TenantTestRegex, "tenant isolation"); err != nil {
				return RuntimeSecurityEvidence{}, false, err
			}
			tenantPassed[boundaryID] = true
		}
	}
	if implemented == 0 {
		return RuntimeSecurityEvidence{}, false, nil
	}
	if totalStatements == 0 {
		return RuntimeSecurityEvidence{}, false, fmt.Errorf("implemented runtimes produced no executable coverage statements")
	}

	head, err := currentRepositoryCommit(root)
	if err != nil {
		return RuntimeSecurityEvidence{}, false, err
	}
	watchedDigest, err := computeWatchedTreeDigest(root, head)
	if err != nil {
		return RuntimeSecurityEvidence{}, false, err
	}
	globalCoverage := 100 * float64(coveredStatements) / float64(totalStatements)
	status := "measured"
	if preimplementation > 0 {
		status = "mixed"
	}
	evidence := RuntimeSecurityEvidence{
		SchemaVersion:         1,
		Status:                status,
		Reason:                "CI-generated measured runtime security evidence for the exact checked-out commit",
		SourceCommit:          head,
		WatchedTreeDigest:     watchedDigest,
		GlobalCoveragePercent: &globalCoverage,
	}
	for _, scope := range policy.Scopes {
		state, ok := states[scope.BoundaryID]
		if !ok {
			return RuntimeSecurityEvidence{}, false, fmt.Errorf("security scope %s has no runtime implementation state", scope.BoundaryID)
		}
		item := RuntimeSecurityEvidenceScope{
			BoundaryID:          scope.BoundaryID,
			ImplementationState: state,
		}
		if state == "implemented" {
			coverage, ok := measurements[scope.BoundaryID]
			if !ok {
				return RuntimeSecurityEvidence{}, false, fmt.Errorf("implemented runtime %s has no coverage measurement", scope.BoundaryID)
			}
			item.ChangedSecurityCritical = scopeChanged(scope, changed)
			if item.ChangedSecurityCritical {
				percent := coverage.GlobalPercent
				if coverage.ChangedExecutableStmts > 0 {
					percent = coverage.ChangedExecutablePercent
				}
				item.ChangedSecurityCriticalPercent = &percent
			}
			if scope.AuthorizationRequired {
				passed := authorizationPassed[scope.BoundaryID]
				item.AuthorizationNegativePassed = &passed
			}
			if scope.TenantIsolationRequired {
				passed := tenantPassed[scope.BoundaryID]
				item.TenantIsolationNegativePassed = &passed
			}
		}
		evidence.Scopes = append(evidence.Scopes, item)
	}
	data, err := json.MarshalIndent(evidence, "", "  ")
	if err != nil {
		return RuntimeSecurityEvidence{}, false, err
	}
	data = append(data, '\n')
	if _, err := writeRepoFile(root, runtimeSecurityEvidencePath, data); err != nil {
		return RuntimeSecurityEvidence{}, false, fmt.Errorf("write measured runtime security evidence: %w", err)
	}
	return evidence, true, nil
}

func measureRuntimeCoverage(root, tempDir string, changedPaths []string, adapter runtimeSecurityAdapter) (RuntimeCoverageMeasurement, error) {
	if adapter.RuntimeKind == "node" {
		return measureNodeRuntimeCoverage(root, tempDir, changedPaths, adapter)
	}
	if adapter.RuntimeKind != "" && adapter.RuntimeKind != "go" {
		return RuntimeCoverageMeasurement{}, fmt.Errorf("unsupported runtime security adapter kind %q", adapter.RuntimeKind)
	}
	moduleRoot, err := resolveRepoPath(root, adapter.RuntimeRoot, false)
	if err != nil {
		return RuntimeCoverageMeasurement{}, err
	}
	coverName := strings.ReplaceAll(adapter.BoundaryID, "/", "-") + ".coverprofile"
	coverPath, err := resolveRepoPath(root, filepath.Join(tempDir, coverName), true)
	if err != nil {
		return RuntimeCoverageMeasurement{}, err
	}
	// #nosec G204,G702 -- executable/flags are fixed; coverPath is repository-confined and no shell is used.
	cmd := exec.Command("go", "test", "-count=1", "-covermode=atomic", "-coverprofile="+coverPath, "./...")
	cmd.Dir = moduleRoot
	cmd.Env = withGoWorkOff(os.Environ())
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return RuntimeCoverageMeasurement{}, fmt.Errorf("%s runtime coverage test failed: %w; go test output: %s", adapter.BoundaryID, err, strings.TrimSpace(stdout.String()+"\n"+stderr.String()))
	}
	data, err := readRepoFile(root, coverPath)
	if err != nil {
		return RuntimeCoverageMeasurement{}, err
	}
	return parseRuntimeCoverageProfile(data, changedPaths, adapter)
}

func runRuntimeNegativeTest(root string, adapter runtimeSecurityAdapter, pattern, label string) error {
	if strings.TrimSpace(pattern) == "" {
		return fmt.Errorf("%s has no %s negative-test pattern", adapter.BoundaryID, label)
	}
	if adapter.RuntimeKind == "node" {
		return runNodeRuntimeNegativeTest(root, adapter, pattern, label)
	}
	if adapter.RuntimeKind != "" && adapter.RuntimeKind != "go" {
		return fmt.Errorf("unsupported runtime security adapter kind %q", adapter.RuntimeKind)
	}
	moduleRoot, err := resolveRepoPath(root, adapter.RuntimeRoot, false)
	if err != nil {
		return err
	}
	// A zero-match -run still exits with status 0 in Go. Require a PASS
	// event for every explicitly named negative case before claiming evidence.
	// #nosec G204,G702 -- fixed Go executable; regex is compiled from explicit runtime adapters.
	cmd := exec.Command("go", "test", "-json", "-count=1", "-run", pattern, "./...")
	cmd.Dir = moduleRoot
	cmd.Env = withGoWorkOff(os.Environ())
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%s %s negative test failed: %w; %s", adapter.BoundaryID, label, err, strings.TrimSpace(stderr.String()))
	}
	if err := verifyGoNegativeTestSelection(stdout.Bytes(), pattern, adapter.ModuleIdentity); err != nil {
		return fmt.Errorf("%s %s negative test evidence invalid: %w", adapter.BoundaryID, label, err)
	}
	return nil
}

// verifyGoNegativeTestSelection prevents the common false-positive in which
// go test -run returns PASS but zero selected subtests actually ran. Each
// explicit alternative in the adapter pattern is a required negative case.
// Go test -json emits per-test pass events, unlike the package-level PASS.
func verifyGoNegativeTestSelection(output []byte, pattern, expectedPackage string) error {
	if strings.TrimSpace(expectedPackage) == "" {
		return fmt.Errorf("missing expected Go module identity for negative-test evidence")
	}
	parts := strings.Split(pattern, "/")
	if len(parts) < 1 || len(parts) > 2 {
		return fmt.Errorf("unsupported Go negative-test selector %q", pattern)
	}
	root, err := regexp.Compile(parts[0])
	if err != nil {
		return fmt.Errorf("invalid Go negative-test root selector: %w", err)
	}
	leafSelectors := []string{parts[0]}
	if len(parts) == 2 {
		leaf := parts[1]
		if strings.HasPrefix(leaf, "(") && strings.HasSuffix(leaf, ")") {
			leaf = strings.TrimSuffix(strings.TrimPrefix(leaf, "("), ")")
		}
		leafSelectors = strings.Split(leaf, "|")
	}
	compiled := make([]*regexp.Regexp, len(leafSelectors))
	for i, expression := range leafSelectors {
		compiled[i], err = regexp.Compile(expression)
		if err != nil {
			return fmt.Errorf("invalid Go negative-test leaf selector %q: %w", expression, err)
		}
	}
	// A package in ./... may imitate the test names of this runtime. Evidence
	// must come from the adapter's exact module identity, not any package.
	const testRun, testPass = uint8(1), uint8(2)
	observed := make(map[string]uint8)
	decoder := json.NewDecoder(bytes.NewReader(output))
	for {
		var event struct {
			Action  string `json:"Action"`
			Package string `json:"Package"`
			Test    string `json:"Test"`
		}
		if err := decoder.Decode(&event); err != nil {
			if err == io.EOF {
				break
			}
			return fmt.Errorf("invalid Go test JSON event: %w", err)
		}
		if event.Package != expectedPackage || event.Test == "" ||
			(event.Action != "run" && event.Action != "pass") {
			continue
		}
		segments := strings.Split(event.Test, "/")
		if len(segments) != len(parts) || !root.MatchString(segments[0]) {
			continue // parent and deeper nested tests cannot substitute for a required case
		}
		name := segments[len(segments)-1]
		if len(parts) == 2 {
			matched := false
			for _, expression := range compiled {
				if expression.MatchString(name) {
					matched = true
					break
				}
			}
			if !matched {
				continue
			}
		}
		if event.Action == "run" {
			observed[event.Test] |= testRun
		} else if observed[event.Test]&testRun != 0 {
			observed[event.Test] |= testPass
		}
	}
	for _, expression := range compiled {
		found := false
		for testName, state := range observed {
			if state != testRun|testPass {
				continue
			}
			segments := strings.Split(testName, "/")
			if expression.MatchString(segments[len(segments)-1]) {
				found = true
				break
			}
		}
		if !found {
			return fmt.Errorf("no required negative test ran and passed in module %q for selector %q", expectedPackage, expression.String())
		}
	}
	return nil
}

func parseRuntimeCoverageProfile(data []byte, changedPaths []string, adapter runtimeSecurityAdapter) (RuntimeCoverageMeasurement, error) {
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) < 2 || !strings.HasPrefix(lines[0], "mode: ") {
		return RuntimeCoverageMeasurement{}, fmt.Errorf("invalid Go coverage profile header")
	}
	changed := map[string]bool{}
	for _, path := range changedPaths {
		changed[filepath.ToSlash(path)] = true
	}
	var total, covered, changedTotal, changedCovered int
	prefix := adapter.ModuleIdentity + "/"
	for _, line := range lines[1:] {
		fields := strings.Fields(line)
		if len(fields) != 3 {
			return RuntimeCoverageMeasurement{}, fmt.Errorf("invalid Go coverage profile record")
		}
		sep := strings.LastIndex(fields[0], ":")
		if sep < 1 {
			return RuntimeCoverageMeasurement{}, fmt.Errorf("coverage record has no source coordinate")
		}
		profilePath := fields[0][:sep]
		if !strings.HasPrefix(profilePath, prefix) {
			return RuntimeCoverageMeasurement{}, fmt.Errorf("coverage source %q is outside runtime module %s", profilePath, adapter.BoundaryID)
		}
		rel := strings.TrimPrefix(profilePath, prefix)
		repoPath := filepath.ToSlash(filepath.Join(adapter.RuntimeRoot, filepath.FromSlash(rel)))
		statements, err := strconv.Atoi(fields[1])
		if err != nil || statements < 0 {
			return RuntimeCoverageMeasurement{}, fmt.Errorf("invalid coverage statement count %q", fields[1])
		}
		count, err := strconv.ParseInt(fields[2], 10, 64)
		if err != nil || count < 0 {
			return RuntimeCoverageMeasurement{}, fmt.Errorf("invalid coverage execution count %q", fields[2])
		}
		total += statements
		if count > 0 {
			covered += statements
		}
		if changed[repoPath] {
			changedTotal += statements
			if count > 0 {
				changedCovered += statements
			}
		}
	}
	if total == 0 {
		return RuntimeCoverageMeasurement{}, fmt.Errorf("%s runtime coverage profile contains no executable statements", adapter.BoundaryID)
	}
	measurement := RuntimeCoverageMeasurement{
		GlobalPercent:     100 * float64(covered) / float64(total),
		TotalStatements:   total,
		CoveredStatements: covered,
	}
	if changedTotal > 0 {
		measurement.ChangedExecutableStmts = changedTotal
		measurement.ChangedExecutablePercent = 100 * float64(changedCovered) / float64(changedTotal)
	}
	return measurement, nil
}

func measurePilotRuntimeCoverage(root, tempDir string, changedPaths []string) (RuntimeCoverageMeasurement, error) {
	return measureRuntimeCoverage(root, tempDir, changedPaths, runtimeSecurityAdapters()[pilotRuntimeBoundaryID])
}

func runPilotRuntimeNegativeTest(root, pattern, label string) error {
	return runRuntimeNegativeTest(root, runtimeSecurityAdapters()[pilotRuntimeBoundaryID], pattern, label)
}

func parsePilotCoverageProfile(data []byte, changedPaths []string) (RuntimeCoverageMeasurement, error) {
	return parseRuntimeCoverageProfile(data, changedPaths, runtimeSecurityAdapters()[pilotRuntimeBoundaryID])
}

func runSecurityTestAudit(root, changesFile string) (SecurityTestAuditSummary, error) {
	var architecture ArchitectureRegistry
	if err := decodeStrict(root, filepath.Join(root, filepath.FromSlash(architectureRegistryPath)), &architecture); err != nil {
		return SecurityTestAuditSummary{}, err
	}
	if err := validateArchitectureRegistry(architecture); err != nil {
		return SecurityTestAuditSummary{}, err
	}
	gates, err := loadSecurityGateRegistry(root)
	if err != nil {
		return SecurityTestAuditSummary{}, err
	}
	var policy RuntimeSecurityPolicy
	if err := decodeStrict(root, filepath.Join(root, filepath.FromSlash(runtimeSecurityPolicyPath)), &policy); err != nil {
		return SecurityTestAuditSummary{}, err
	}
	var evidence RuntimeSecurityEvidence
	if err := decodeStrict(root, filepath.Join(root, filepath.FromSlash(runtimeSecurityEvidencePath)), &evidence); err != nil {
		return SecurityTestAuditSummary{}, err
	}
	var changed []string
	if strings.TrimSpace(changesFile) != "" {
		changed, err = readChangedPaths(root, changesFile)
		if err != nil {
			return SecurityTestAuditSummary{}, err
		}
	}
	head, err := currentRepositoryCommit(root)
	if err != nil {
		return SecurityTestAuditSummary{}, err
	}
	implementationStates, err := detectRuntimeImplementationStates(root, architecture)
	if err != nil {
		return SecurityTestAuditSummary{}, err
	}
	return evaluateSecurityTestPolicyWithImplementationStates(
		architecture, gates, policy, evidence, changed, head, implementationStates,
	)
}

func runCommittedRuntimeSecurityEvidenceAudit(root string) (SecurityTestAuditSummary, error) {
	var architecture ArchitectureRegistry
	if err := decodeStrict(root, filepath.Join(root, filepath.FromSlash(architectureRegistryPath)), &architecture); err != nil {
		return SecurityTestAuditSummary{}, err
	}
	if err := validateArchitectureRegistry(architecture); err != nil {
		return SecurityTestAuditSummary{}, err
	}
	gates, err := loadSecurityGateRegistry(root)
	if err != nil {
		return SecurityTestAuditSummary{}, err
	}
	var policy RuntimeSecurityPolicy
	if err := decodeStrict(root, filepath.Join(root, filepath.FromSlash(runtimeSecurityPolicyPath)), &policy); err != nil {
		return SecurityTestAuditSummary{}, err
	}
	var evidence RuntimeSecurityEvidence
	if err := decodeStrict(root, filepath.Join(root, filepath.FromSlash(runtimeSecurityEvidencePath)), &evidence); err != nil {
		return SecurityTestAuditSummary{}, err
	}
	implementationStates, err := detectRuntimeImplementationStates(root, architecture)
	if err != nil {
		return SecurityTestAuditSummary{}, err
	}
	summary, err := validateCommittedRuntimeSecurityEvidence(
		architecture, gates, policy, evidence, implementationStates,
	)
	if err != nil {
		return summary, err
	}
	if summary.CoverageStatus == "measured" || summary.CoverageStatus == "mixed" {
		if _, gitErr := lstatRepoEntry(root, ".git"); gitErr == nil {
			head, err := currentRepositoryCommit(root)
			if err != nil {
				return summary, fmt.Errorf("resolve repository HEAD for runtime security evidence: %w", err)
			}
			dirty, err := runtimeSecurityWatchedPathsDirty(root)
			if err != nil {
				return summary, err
			}
			if dirty {
				return summary, fmt.Errorf("runtime security evidence source_commit %s is stale relative to HEAD %s: watched runtime or security-policy paths have uncommitted changes", evidence.SourceCommit, head)
			}
			if err := ensureGitAncestor(root, evidence.SourceCommit, head); err != nil {
				return summary, fmt.Errorf("runtime security evidence source_commit %s is not a valid ancestor of HEAD %s: %w", evidence.SourceCommit, head, err)
			}
			stale, err := runtimeSecurityWatchedPathsChanged(root, evidence.SourceCommit, head)
			if err != nil {
				return summary, err
			}
			if evidence.WatchedTreeDigest != "" {
				if !watchedTreeDigestPattern.MatchString(evidence.WatchedTreeDigest) {
					return summary, fmt.Errorf("runtime security evidence watched_tree_digest must match sha256:<64-hex>")
				}
				headDigest, err := computeWatchedTreeDigest(root, head)
				if err != nil {
					return summary, err
				}
				if headDigest != evidence.WatchedTreeDigest {
					return summary, fmt.Errorf("runtime security evidence watched_tree_digest %s is stale relative to HEAD %s (%s): watched runtime or security-policy paths changed", evidence.WatchedTreeDigest, head, headDigest)
				}
			} else if stale {
				return summary, fmt.Errorf("runtime security evidence source_commit %s is stale relative to HEAD %s: watched runtime or security-policy paths changed", evidence.SourceCommit, head)
			}
		}
	}
	return summary, nil
}

var watchedTreeDigestPattern = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

var runtimeSecurityWatchedPaths = []string{
	"product-runtime",
	"engineering/security/runtime-security-policy.json",
	"engineering/security/security-gates.json",
	"engineering/architecture/boundaries.json",
	"tools/cmdr-dev/security_tests.go",
	"tools/cmdr-dev/security_gates.go",
	"tools/cmdr-dev/runtime_security_node.go",
	"tools/cmdr-dev/architecture.go",
	"tools/cmdr-dev/implementation_ledger.go",
}

func computeWatchedTreeDigest(root, commit string) (string, error) {
	normalized, err := validateFullCommitID(commit)
	if err != nil {
		return "", fmt.Errorf("invalid commit for watched tree digest: %w", err)
	}
	args := append([]string{"-C", root, "ls-tree", "-r", "-z", "--full-tree", normalized, "--"}, runtimeSecurityWatchedPaths...)
	cmd := exec.Command("git", args...) // #nosec G204,G702 -- fixed git ls-tree with full-hex validated commit and static watched paths
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("compute watched tree digest for %s: %w (%s)", normalized, err, strings.TrimSpace(stderr.String()))
	}
	rawRecords := bytes.Split(stdout.Bytes(), []byte{0})
	var records []string
	for _, rec := range rawRecords {
		if len(rec) == 0 {
			continue
		}
		records = append(records, string(rec))
	}
	if len(records) == 0 {
		return "", fmt.Errorf("compute watched tree digest for %s: no watched tree entries found", normalized)
	}
	sort.Strings(records)
	watched := append([]string(nil), runtimeSecurityWatchedPaths...)
	sort.Strings(watched)
	h := sha256.New()
	for _, p := range watched {
		h.Write([]byte("watched:"))
		h.Write([]byte(p))
		h.Write([]byte{0})
	}
	h.Write([]byte("entries"))
	h.Write([]byte{0})
	for _, rec := range records {
		h.Write([]byte(rec))
		h.Write([]byte{0})
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil)), nil
}

func runtimeSecurityWatchedPathsDirty(root string) (bool, error) {
	args := append([]string{"-C", root, "status", "--porcelain", "-z", "--untracked-files=all", "--"}, runtimeSecurityWatchedPaths...)
	cmd := exec.Command("git", args...) // #nosec G204,G702 -- fixed git status with static watched paths
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return false, fmt.Errorf("check watched runtime security paths working tree status: %w (%s)", err, strings.TrimSpace(stderr.String()))
	}
	return len(stdout.Bytes()) > 0, nil
}

func runtimeSecurityWatchedPathsChanged(root, fromCommit, toCommit string) (bool, error) {
	from, err := validateFullCommitID(fromCommit)
	if err != nil {
		return false, fmt.Errorf("invalid evidence source_commit: %w", err)
	}
	to, err := validateFullCommitID(toCommit)
	if err != nil {
		return false, fmt.Errorf("invalid repository HEAD commit: %w", err)
	}
	if from == to {
		return false, nil
	}
	args := append([]string{"-C", root, "diff", "--no-ext-diff", "--no-renames", "--quiet", from, to, "--"}, runtimeSecurityWatchedPaths...)
	cmd := exec.Command("git", args...) // #nosec G204,G702 -- fixed git diff with full-hex validated commits and static watched paths
	if err := cmd.Run(); err != nil {
		var exitErr *exec.ExitError
		if ok := errorAs(err, &exitErr); ok && exitErr.ExitCode() == 1 {
			return true, nil
		}
		return false, fmt.Errorf("verify runtime security evidence equivalence between %s and %s: %w", from, to, err)
	}
	return false, nil
}

func validateCommittedRuntimeSecurityEvidence(
	architecture ArchitectureRegistry,
	gates SecurityGateRegistry,
	policy RuntimeSecurityPolicy,
	evidence RuntimeSecurityEvidence,
	implementationStates map[string]string,
) (SecurityTestAuditSummary, error) {
	if err := validateRuntimeSecurityPolicy(policy); err != nil {
		return SecurityTestAuditSummary{}, err
	}
	if evidence.SchemaVersion != 1 {
		return SecurityTestAuditSummary{}, fmt.Errorf("unsupported runtime security evidence schema_version %d", evidence.SchemaVersion)
	}
	if strings.TrimSpace(evidence.Reason) == "" {
		return SecurityTestAuditSummary{}, fmt.Errorf("runtime security evidence requires a non-empty reason")
	}

	var runtime []ArchitectureBoundary
	for _, boundary := range architecture.Boundaries {
		if isProductRuntimeBoundary(boundary.Kind) {
			runtime = append(runtime, boundary)
		}
	}
	sort.Slice(runtime, func(i, j int) bool { return runtime[i].ID < runtime[j].ID })

	summary := SecurityTestAuditSummary{
		RuntimeBoundaries:           len(runtime),
		RegisteredScopes:            len(policy.Scopes),
		GlobalCoverageFloorPercent:  policy.GlobalCoverageFloorPercent,
		ChangedCoverageFloorPercent: policy.ChangedSecurityCriticalCoverageFloor,
	}

	scopeByBoundary := map[string]RuntimeSecurityScope{}
	runtimeByID := map[string]ArchitectureBoundary{}
	for _, boundary := range runtime {
		runtimeByID[boundary.ID] = boundary
	}
	for _, scope := range policy.Scopes {
		if _, duplicate := scopeByBoundary[scope.BoundaryID]; duplicate {
			return summary, fmt.Errorf("duplicate runtime security scope for boundary %s", scope.BoundaryID)
		}
		boundary, ok := runtimeByID[scope.BoundaryID]
		if !ok {
			return summary, fmt.Errorf("runtime security scope %s references non-runtime or unknown boundary", scope.BoundaryID)
		}
		if err := validateRuntimeSecurityScope(scope, boundary); err != nil {
			return summary, err
		}
		scopeByBoundary[scope.BoundaryID] = scope
		if scope.AuthorizationRequired {
			summary.AuthorizationRequired++
		}
		if scope.TenantIsolationRequired {
			summary.TenantIsolationRequired++
		}
	}
	for _, boundary := range runtime {
		if _, ok := scopeByBoundary[boundary.ID]; !ok {
			return summary, fmt.Errorf("product-runtime boundary %s has no explicit security ownership scope", boundary.ID)
		}
	}

	if len(runtime) == 0 {
		if len(policy.Scopes) != 0 || len(implementationStates) != 0 {
			return summary, fmt.Errorf("runtime security state exists while no product-runtime boundary exists")
		}
		if evidence.Status != "not-applicable" {
			return summary, fmt.Errorf("runtime security evidence must be not-applicable while no product runtime exists")
		}
		if evidence.SourceCommit != "" || evidence.WatchedTreeDigest != "" || evidence.GlobalCoveragePercent != nil || len(evidence.Scopes) != 0 {
			return summary, fmt.Errorf("not-applicable runtime security evidence must contain only a reason")
		}
		summary.CoverageStatus = "not-applicable"
		summary.NotApplicableReason = evidence.Reason
		return summary, nil
	}

	if len(implementationStates) != len(runtime) {
		return summary, fmt.Errorf("runtime implementation-state count does not match product-runtime boundaries")
	}
	for _, boundary := range runtime {
		state, ok := implementationStates[boundary.ID]
		if !ok {
			return summary, fmt.Errorf("runtime boundary %s has no detected implementation state", boundary.ID)
		}
		switch state {
		case "preimplementation":
			summary.PreimplementationScopes++
		case "implemented":
			summary.ImplementedScopes++
		default:
			return summary, fmt.Errorf("runtime boundary %s has unknown implementation state %q", boundary.ID, state)
		}
	}

	evidenceByBoundary := map[string]RuntimeSecurityEvidenceScope{}
	for _, item := range evidence.Scopes {
		if _, duplicate := evidenceByBoundary[item.BoundaryID]; duplicate {
			return summary, fmt.Errorf("duplicate runtime security evidence for boundary %s", item.BoundaryID)
		}
		if _, ok := scopeByBoundary[item.BoundaryID]; !ok {
			return summary, fmt.Errorf("runtime security evidence references unregistered scope %s", item.BoundaryID)
		}
		evidenceByBoundary[item.BoundaryID] = item
	}
	if len(evidenceByBoundary) != len(scopeByBoundary) {
		return summary, fmt.Errorf("runtime security evidence scope count does not match registered runtime security scopes")
	}
	for _, boundary := range runtime {
		item := evidenceByBoundary[boundary.ID]
		state := implementationStates[boundary.ID]
		if item.ImplementationState != state {
			return summary, fmt.Errorf("scope %s implementation-state evidence mismatch: got %q want %q",
				boundary.ID, item.ImplementationState, state)
		}
		if state == "preimplementation" {
			if item.ChangedSecurityCritical || item.ChangedSecurityCriticalPercent != nil ||
				item.AuthorizationNegativePassed != nil || item.TenantIsolationNegativePassed != nil {
				return summary, fmt.Errorf("preimplementation scope %s must not claim runtime coverage or negative-test evidence", boundary.ID)
			}
		}
	}

	expectedStatus := "measured"
	if summary.ImplementedScopes == 0 {
		expectedStatus = "preimplementation"
	} else if summary.PreimplementationScopes > 0 {
		expectedStatus = "mixed"
	}
	if evidence.Status != expectedStatus {
		return summary, fmt.Errorf("runtime security evidence status %q does not match detected state %q", evidence.Status, expectedStatus)
	}
	if expectedStatus == "preimplementation" {
		if evidence.SourceCommit != "" || evidence.WatchedTreeDigest != "" || evidence.GlobalCoveragePercent != nil {
			return summary, fmt.Errorf("preimplementation runtime evidence must not claim commit-bound coverage")
		}
		summary.CoverageStatus = "preimplementation"
		summary.NotApplicableReason = evidence.Reason
		return summary, nil
	}

	if !fullCommitIDPattern.MatchString(evidence.SourceCommit) {
		return summary, fmt.Errorf("runtime security evidence source_commit must be a full 40-character hexadecimal commit id")
	}
	if evidence.WatchedTreeDigest != "" && !watchedTreeDigestPattern.MatchString(evidence.WatchedTreeDigest) {
		return summary, fmt.Errorf("runtime security evidence watched_tree_digest must match sha256:<64-hex>")
	}
	if evidence.GlobalCoveragePercent == nil || !validCoveragePercent(*evidence.GlobalCoveragePercent) {
		return summary, fmt.Errorf("runtime security evidence requires a valid global coverage percent")
	}
	if *evidence.GlobalCoveragePercent < policy.GlobalCoverageFloorPercent {
		return summary, fmt.Errorf("global runtime coverage %.2f is below %.2f floor", *evidence.GlobalCoveragePercent, policy.GlobalCoverageFloorPercent)
	}
	summary.CoverageStatus = expectedStatus
	summary.GlobalCoveragePercent = evidence.GlobalCoveragePercent

	gateByID := map[string]SecurityGate{}
	for _, gate := range gates.Gates {
		gateByID[gate.ID] = gate
	}
	for _, boundary := range runtime {
		scope := scopeByBoundary[boundary.ID]
		item := evidenceByBoundary[boundary.ID]
		if implementationStates[boundary.ID] == "preimplementation" {
			continue
		}
		if item.ChangedSecurityCritical {
			summary.ChangedSecurityCriticalScopes++
			if item.ChangedSecurityCriticalPercent == nil || !validCoveragePercent(*item.ChangedSecurityCriticalPercent) {
				return summary, fmt.Errorf("scope %s requires changed security-critical coverage evidence", scope.BoundaryID)
			}
			if *item.ChangedSecurityCriticalPercent < policy.ChangedSecurityCriticalCoverageFloor {
				return summary, fmt.Errorf("scope %s changed security-critical coverage %.2f is below %.2f floor",
					scope.BoundaryID, *item.ChangedSecurityCriticalPercent, policy.ChangedSecurityCriticalCoverageFloor)
			}
		} else if item.ChangedSecurityCriticalPercent != nil {
			return summary, fmt.Errorf("scope %s must not claim changed coverage when no security-critical path changed", scope.BoundaryID)
		}

		if scope.AuthorizationRequired {
			if err := requireActiveNegativeGate(gateByID, policy.AuthorizationGateID, "authorization"); err != nil {
				return summary, err
			}
			if item.AuthorizationNegativePassed == nil || !*item.AuthorizationNegativePassed {
				return summary, fmt.Errorf("scope %s requires passing authorization negative tests", scope.BoundaryID)
			}
		} else if item.AuthorizationNegativePassed != nil {
			return summary, fmt.Errorf("scope %s must not claim authorization negative-test evidence when not required", scope.BoundaryID)
		}
		if scope.TenantIsolationRequired {
			if err := requireActiveNegativeGate(gateByID, policy.TenantIsolationGateID, "tenant isolation"); err != nil {
				return summary, err
			}
			if item.TenantIsolationNegativePassed == nil || !*item.TenantIsolationNegativePassed {
				return summary, fmt.Errorf("scope %s requires passing tenant-isolation negative tests", scope.BoundaryID)
			}
		} else if item.TenantIsolationNegativePassed != nil {
			return summary, fmt.Errorf("scope %s must not claim tenant-isolation evidence when not required", scope.BoundaryID)
		}
	}
	return summary, nil
}

func evaluateSecurityTestPolicy(
	architecture ArchitectureRegistry,
	gates SecurityGateRegistry,
	policy RuntimeSecurityPolicy,
	evidence RuntimeSecurityEvidence,
	changedPaths []string,
	currentCommit string,
) (SecurityTestAuditSummary, error) {
	states := map[string]string{}
	for _, boundary := range architecture.Boundaries {
		if isProductRuntimeBoundary(boundary.Kind) {
			states[boundary.ID] = "implemented"
		}
	}
	return evaluateSecurityTestPolicyWithImplementationStates(
		architecture, gates, policy, evidence, changedPaths, currentCommit, states,
	)
}

func evaluateSecurityTestPolicyWithImplementationStates(
	architecture ArchitectureRegistry,
	gates SecurityGateRegistry,
	policy RuntimeSecurityPolicy,
	evidence RuntimeSecurityEvidence,
	changedPaths []string,
	currentCommit string,
	implementationStates map[string]string,
) (SecurityTestAuditSummary, error) {
	if err := validateRuntimeSecurityPolicy(policy); err != nil {
		return SecurityTestAuditSummary{}, err
	}
	if evidence.SchemaVersion != 1 {
		return SecurityTestAuditSummary{}, fmt.Errorf("unsupported runtime security evidence schema_version %d", evidence.SchemaVersion)
	}

	var runtime []ArchitectureBoundary
	for _, boundary := range architecture.Boundaries {
		if isProductRuntimeBoundary(boundary.Kind) {
			runtime = append(runtime, boundary)
		}
	}
	sort.Slice(runtime, func(i, j int) bool { return runtime[i].ID < runtime[j].ID })

	summary := SecurityTestAuditSummary{
		RuntimeBoundaries:           len(runtime),
		RegisteredScopes:            len(policy.Scopes),
		GlobalCoverageFloorPercent:  policy.GlobalCoverageFloorPercent,
		ChangedCoverageFloorPercent: policy.ChangedSecurityCriticalCoverageFloor,
	}

	scopeByBoundary := map[string]RuntimeSecurityScope{}
	runtimeByID := map[string]ArchitectureBoundary{}
	for _, boundary := range runtime {
		runtimeByID[boundary.ID] = boundary
	}
	for _, scope := range policy.Scopes {
		if _, duplicate := scopeByBoundary[scope.BoundaryID]; duplicate {
			return summary, fmt.Errorf("duplicate runtime security scope for boundary %s", scope.BoundaryID)
		}
		boundary, ok := runtimeByID[scope.BoundaryID]
		if !ok {
			return summary, fmt.Errorf("runtime security scope %s references non-runtime or unknown boundary", scope.BoundaryID)
		}
		if err := validateRuntimeSecurityScope(scope, boundary); err != nil {
			return summary, err
		}
		scopeByBoundary[scope.BoundaryID] = scope
		if scope.AuthorizationRequired {
			summary.AuthorizationRequired++
		}
		if scope.TenantIsolationRequired {
			summary.TenantIsolationRequired++
		}
	}
	for _, boundary := range runtime {
		if _, ok := scopeByBoundary[boundary.ID]; !ok {
			return summary, fmt.Errorf("product-runtime boundary %s has no explicit security ownership scope", boundary.ID)
		}
	}

	if len(runtime) == 0 {
		if len(policy.Scopes) != 0 || len(implementationStates) != 0 {
			return summary, fmt.Errorf("runtime security state exists while no product-runtime boundary exists")
		}
		if evidence.Status != "not-applicable" {
			return summary, fmt.Errorf("runtime security evidence must be not-applicable while no product runtime exists")
		}
		if strings.TrimSpace(evidence.Reason) == "" || evidence.SourceCommit != "" || evidence.WatchedTreeDigest != "" || evidence.GlobalCoveragePercent != nil || len(evidence.Scopes) != 0 {
			return summary, fmt.Errorf("not-applicable runtime security evidence must contain only a reason")
		}
		summary.CoverageStatus = "not-applicable"
		summary.NotApplicableReason = evidence.Reason
		return summary, nil
	}

	if len(implementationStates) != len(runtime) {
		return summary, fmt.Errorf("runtime implementation-state count does not match product-runtime boundaries")
	}
	for _, boundary := range runtime {
		state, ok := implementationStates[boundary.ID]
		if !ok {
			return summary, fmt.Errorf("runtime boundary %s has no detected implementation state", boundary.ID)
		}
		switch state {
		case "preimplementation":
			summary.PreimplementationScopes++
		case "implemented":
			summary.ImplementedScopes++
		default:
			return summary, fmt.Errorf("runtime boundary %s has unknown implementation state %q", boundary.ID, state)
		}
	}

	evidenceByBoundary := map[string]RuntimeSecurityEvidenceScope{}
	for _, item := range evidence.Scopes {
		if _, duplicate := evidenceByBoundary[item.BoundaryID]; duplicate {
			return summary, fmt.Errorf("duplicate runtime security evidence for boundary %s", item.BoundaryID)
		}
		if _, ok := scopeByBoundary[item.BoundaryID]; !ok {
			return summary, fmt.Errorf("runtime security evidence references unregistered scope %s", item.BoundaryID)
		}
		evidenceByBoundary[item.BoundaryID] = item
	}
	if len(evidenceByBoundary) != len(scopeByBoundary) {
		return summary, fmt.Errorf("runtime security evidence scope count does not match registered runtime security scopes")
	}
	for _, boundary := range runtime {
		item := evidenceByBoundary[boundary.ID]
		state := implementationStates[boundary.ID]
		if item.ImplementationState != state {
			return summary, fmt.Errorf("scope %s implementation-state evidence mismatch: got %q want %q",
				boundary.ID, item.ImplementationState, state)
		}
		if state == "preimplementation" {
			if item.ChangedSecurityCritical || item.ChangedSecurityCriticalPercent != nil ||
				item.AuthorizationNegativePassed != nil || item.TenantIsolationNegativePassed != nil {
				return summary, fmt.Errorf("preimplementation scope %s must not claim runtime coverage or negative-test evidence", boundary.ID)
			}
		}
	}

	expectedStatus := "measured"
	if summary.ImplementedScopes == 0 {
		expectedStatus = "preimplementation"
	} else if summary.PreimplementationScopes > 0 {
		expectedStatus = "mixed"
	}
	if evidence.Status != expectedStatus {
		return summary, fmt.Errorf("runtime security evidence status %q does not match detected state %q", evidence.Status, expectedStatus)
	}
	if expectedStatus == "preimplementation" {
		if strings.TrimSpace(evidence.Reason) == "" || evidence.SourceCommit != "" || evidence.WatchedTreeDigest != "" || evidence.GlobalCoveragePercent != nil {
			return summary, fmt.Errorf("preimplementation runtime evidence requires a reason and must not claim commit-bound coverage")
		}
		summary.CoverageStatus = "preimplementation"
		summary.NotApplicableReason = evidence.Reason
		return summary, nil
	}

	if len(changedPaths) == 0 {
		return summary, fmt.Errorf("runtime security audit requires changed-path evidence once executable product runtime exists")
	}
	if !fullCommitIDPattern.MatchString(evidence.SourceCommit) || evidence.SourceCommit != currentCommit {
		return summary, fmt.Errorf("runtime security evidence source_commit does not match checked-out commit")
	}
	if evidence.WatchedTreeDigest != "" && !watchedTreeDigestPattern.MatchString(evidence.WatchedTreeDigest) {
		return summary, fmt.Errorf("runtime security evidence watched_tree_digest must match sha256:<64-hex>")
	}
	if evidence.GlobalCoveragePercent == nil || !validCoveragePercent(*evidence.GlobalCoveragePercent) {
		return summary, fmt.Errorf("runtime security evidence requires a valid global coverage percent")
	}
	if *evidence.GlobalCoveragePercent < policy.GlobalCoverageFloorPercent {
		return summary, fmt.Errorf("global runtime coverage %.2f is below %.2f floor", *evidence.GlobalCoveragePercent, policy.GlobalCoverageFloorPercent)
	}
	summary.CoverageStatus = expectedStatus
	summary.GlobalCoveragePercent = evidence.GlobalCoveragePercent

	gateByID := map[string]SecurityGate{}
	for _, gate := range gates.Gates {
		gateByID[gate.ID] = gate
	}
	for _, boundary := range runtime {
		scope := scopeByBoundary[boundary.ID]
		item := evidenceByBoundary[boundary.ID]
		if implementationStates[boundary.ID] == "preimplementation" {
			continue
		}
		changed := scopeChanged(scope, changedPaths)
		if item.ChangedSecurityCritical != changed {
			return summary, fmt.Errorf("scope %s changed-security-critical evidence mismatch", scope.BoundaryID)
		}
		if changed {
			summary.ChangedSecurityCriticalScopes++
			if item.ChangedSecurityCriticalPercent == nil || !validCoveragePercent(*item.ChangedSecurityCriticalPercent) {
				return summary, fmt.Errorf("scope %s requires changed security-critical coverage evidence", scope.BoundaryID)
			}
			if *item.ChangedSecurityCriticalPercent < policy.ChangedSecurityCriticalCoverageFloor {
				return summary, fmt.Errorf("scope %s changed security-critical coverage %.2f is below %.2f floor",
					scope.BoundaryID, *item.ChangedSecurityCriticalPercent, policy.ChangedSecurityCriticalCoverageFloor)
			}
		} else if item.ChangedSecurityCriticalPercent != nil {
			return summary, fmt.Errorf("scope %s must not claim changed coverage when no security-critical path changed", scope.BoundaryID)
		}

		if scope.AuthorizationRequired {
			if err := requireActiveNegativeGate(gateByID, policy.AuthorizationGateID, "authorization"); err != nil {
				return summary, err
			}
			if item.AuthorizationNegativePassed == nil || !*item.AuthorizationNegativePassed {
				return summary, fmt.Errorf("scope %s requires passing authorization negative tests", scope.BoundaryID)
			}
		} else if item.AuthorizationNegativePassed != nil {
			return summary, fmt.Errorf("scope %s must not claim authorization negative-test evidence when not required", scope.BoundaryID)
		}
		if scope.TenantIsolationRequired {
			if err := requireActiveNegativeGate(gateByID, policy.TenantIsolationGateID, "tenant isolation"); err != nil {
				return summary, err
			}
			if item.TenantIsolationNegativePassed == nil || !*item.TenantIsolationNegativePassed {
				return summary, fmt.Errorf("scope %s requires passing tenant-isolation negative tests", scope.BoundaryID)
			}
		} else if item.TenantIsolationNegativePassed != nil {
			return summary, fmt.Errorf("scope %s must not claim tenant-isolation evidence when not required", scope.BoundaryID)
		}
	}
	return summary, nil
}

func detectRuntimeImplementationStates(root string, architecture ArchitectureRegistry) (map[string]string, error) {
	states := map[string]string{}
	for _, boundary := range architecture.Boundaries {
		if !isProductRuntimeBoundary(boundary.Kind) {
			continue
		}
		state, err := detectRuntimeBoundaryImplementationState(root, boundary)
		if err != nil {
			return nil, err
		}
		states[boundary.ID] = state
	}
	return states, nil
}

func detectRuntimeBoundaryImplementationState(root string, boundary ArchitectureBoundary) (string, error) {
	implemented := false
	for _, pattern := range boundary.Roots {
		prefix := strings.TrimSuffix(patternPrefix(pattern), "/")
		if prefix == "" {
			return "", fmt.Errorf("runtime boundary %s has non-concrete root %q", boundary.ID, pattern)
		}
		info, err := statRepoPath(root, prefix)
		if err != nil {
			return "", fmt.Errorf("runtime boundary %s root: %w", boundary.ID, err)
		}
		if !info.IsDir() {
			return "", fmt.Errorf("runtime boundary %s root must resolve to a directory", boundary.ID)
		}
		err = walkRepoDir(root, prefix, func(current string, entry os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if entry.Type()&os.ModeSymlink != 0 {
				return fmt.Errorf("runtime boundary %s contains symlink %s", boundary.ID, current)
			}
			if entry.IsDir() {
				return nil
			}
			name := strings.ToLower(entry.Name())
			if name == "readme.md" || name == ".gitkeep" {
				return nil
			}
			implemented = true
			return filepath.SkipAll
		})
		if err != nil {
			return "", err
		}
		if implemented {
			break
		}
	}
	if implemented {
		return "implemented", nil
	}
	return "preimplementation", nil
}

func validateRuntimeSecurityPolicy(policy RuntimeSecurityPolicy) error {
	if policy.SchemaVersion != 1 {
		return fmt.Errorf("unsupported runtime security policy schema_version %d", policy.SchemaVersion)
	}
	if policy.DefaultPolicy != "deny-unregistered-runtime-boundary" {
		return fmt.Errorf("runtime security policy default must be deny-unregistered-runtime-boundary")
	}
	if policy.GlobalCoverageFloorPercent < 80 || !validCoveragePercent(policy.GlobalCoverageFloorPercent) {
		return fmt.Errorf("global runtime coverage floor must be between 80 and 100")
	}
	if policy.ChangedSecurityCriticalCoverageFloor < 90 || !validCoveragePercent(policy.ChangedSecurityCriticalCoverageFloor) {
		return fmt.Errorf("changed security-critical coverage floor must be between 90 and 100")
	}
	if policy.AuthorizationGateID != "SEC-AUTH-NEG-001" || policy.TenantIsolationGateID != "SEC-TENANT-ISO-001" {
		return fmt.Errorf("runtime security policy must reference canonical authorization and tenant-isolation gates")
	}
	return nil
}

func validateRuntimeSecurityScope(scope RuntimeSecurityScope, boundary ArchitectureBoundary) error {
	if strings.TrimSpace(scope.Owner) == "" {
		return fmt.Errorf("runtime security scope %s requires an owner", scope.BoundaryID)
	}
	if len(scope.SecurityCriticalPaths) == 0 {
		return fmt.Errorf("runtime security scope %s requires security-critical paths", scope.BoundaryID)
	}
	for _, pattern := range scope.SecurityCriticalPaths {
		normalized, err := normalizeArchitecturePattern(pattern)
		if err != nil {
			return fmt.Errorf("scope %s security-critical path: %w", scope.BoundaryID, err)
		}
		covered := false
		for _, root := range boundary.Roots {
			if patternCovers(root, normalized) {
				covered = true
				break
			}
		}
		if !covered {
			return fmt.Errorf("scope %s security-critical path %q is outside boundary roots", scope.BoundaryID, pattern)
		}
	}
	if strings.TrimSpace(scope.AuthorizationRationale) == "" || strings.TrimSpace(scope.TenantIsolationRationale) == "" {
		return fmt.Errorf("runtime security scope %s requires explicit authorization and tenant-isolation rationales", scope.BoundaryID)
	}
	return nil
}

func scopeChanged(scope RuntimeSecurityScope, changedPaths []string) bool {
	for _, changed := range changedPaths {
		for _, pattern := range scope.SecurityCriticalPaths {
			if triggerPatternMatches(pattern, changed) {
				return true
			}
		}
	}
	return false
}

func requireActiveNegativeGate(gates map[string]SecurityGate, id, label string) error {
	gate, ok := gates[id]
	if !ok {
		return fmt.Errorf("canonical %s negative-test gate %s is missing", label, id)
	}
	if gate.Readiness != "active" || gate.ImplementationKey == "" {
		return fmt.Errorf("%s negative-test gate %s must be active before runtime scope requires it", label, id)
	}
	return nil
}

func validCoveragePercent(value float64) bool {
	return value >= 0 && value <= 100
}

func currentRepositoryCommit(root string) (string, error) {
	cmd := exec.Command("git", "-C", root, "rev-parse", "HEAD") // #nosec G204,G702 -- executable/arguments are fixed and root is a validated CMDR repository root.
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("resolve current repository commit: %w", err)
	}
	commit := strings.TrimSpace(stdout.String())
	if !fullCommitIDPattern.MatchString(commit) {
		return "", fmt.Errorf("current repository commit is not a full Git object id")
	}
	return strings.ToLower(commit), nil
}
