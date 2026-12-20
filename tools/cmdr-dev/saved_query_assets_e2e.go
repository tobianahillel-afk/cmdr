package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"sort"
	"strings"
)

const (
	savedQueryAssetsRuntimeProgressPath = "work/lots/E10-INV-006B-RUNTIME/PROGRESS.json"
	savedQueryAssetsHandoffProgressPath = "work/lots/E10-INV-006C-HANDOFF/PROGRESS.json"
	savedQueryAssetsClosureHandoffPath  = "engineering/implementation/saved-query-assets/bounded-handoff.json"
	savedQueryAssetsRuntimeDirectory    = "product-runtime/saved-query-assets"
)

var savedQueryAssetsAdversarialTests = []string{
	"TestProjectMatchesPredeclaredContractFixtures",
	"TestProjectionDeepCopiesCallerOwnedAsset",
	"TestProjectRejectsAdditionalInvalidInputs",
	"TestIncompatibleOverridesStaleAndDiagnosticsAreSorted",
	"TestBuildExecutionHandoffPreservesVersionValuesAndContext",
	"TestBuildExecutionHandoffDeepCopiesProjectionAndParameterValues",
	"TestBuildExecutionHandoffRejectsIneligibleProjection",
	"TestBuildExecutionHandoffRejectsScopeMismatch",
	"TestBuildExecutionHandoffRejectsUnknownAndDuplicateParameterBindings",
	"TestExecutionHandoffDraftContainsNoSearchJobIdentityOrState",
	"TestAUDIT_J_SavedQueryAssetsScopeAndOwnerResolution",
	"TestPhase3SavedQueryAssetsLifecycleVersioningAndEventSearchExecution",
	"TestPhase3SavedQueryAssetsNegativeAndStoreCoverage",
}

var savedQueryAssetsRequiredLimitations = []string{
	"class-2 mutation",
	"canonical Saved Search or Query Asset persistence schema",
	"Saved View",
	"Detection Rule",
	"Search Job creation and execution",
	"storage engine",
	"provider",
	"retention",
	"collaboration backend",
	"final query dialect",
	"dedicated final Saved Search or Query Asset UI",
	"production",
	"full-capability",
}

type SavedQueryAssetsRuntimeProgress struct {
	SchemaVersion      int    `json:"schema_version"`
	WorkUnit           string `json:"work_unit"`
	Status             string `json:"status"`
	FinalValidatedHead string `json:"final_validated_head"`
	Validation         struct {
		PushWorkflowRun        int64  `json:"push_workflow_run"`
		PullRequestWorkflowRun int64  `json:"pull_request_workflow_run"`
		Result                 string `json:"result"`
		SavedQueryAssets       string `json:"saved_query_assets_contract"`
		SecurityTests          string `json:"security_tests"`
		SAST                   string `json:"sast"`
		SCA                    string `json:"sca"`
		PerformanceRegistry    string `json:"performance_registry"`
		Architecture           string `json:"architecture"`
		RuntimeDependencies    string `json:"runtime_dependencies"`
		BoundaryEdges          string `json:"boundary_edges"`
	} `json:"validation"`
	RuntimeObservation struct {
		Contract                   string  `json:"contract"`
		RuntimeState               string  `json:"runtime_state"`
		Fixtures                   int     `json:"fixtures"`
		Positive                   int     `json:"positive"`
		Negative                   int     `json:"negative"`
		Incompatible               int     `json:"incompatible"`
		Stale                      int     `json:"stale"`
		RuntimeDependencies        int     `json:"runtime_dependencies"`
		PushGlobalCoveragePercent  float64 `json:"push_global_coverage_percent"`
		PullRequestCoveragePercent float64 `json:"pull_request_global_coverage_percent"`
		SASTFindings               int     `json:"sast_findings"`
		SCAActionableFindings      int     `json:"sca_actionable_findings"`
	} `json:"runtime_observation"`
	SecurityObservation struct {
		RuntimeBoundaries           int     `json:"runtime_boundaries"`
		RegisteredScopes            int     `json:"registered_scopes"`
		AuthorizationRequired       int     `json:"authorization_required"`
		TenantIsolationRequired     int     `json:"tenant_isolation_required"`
		CoverageFloorPercent        float64 `json:"coverage_floor_percent"`
		ChangedSecurityFloorPercent float64 `json:"changed_security_critical_floor_percent"`
		PullRequestChangedScopes    int     `json:"pull_request_changed_scopes"`
	} `json:"security_observation"`
	Invariants         []string `json:"invariants"`
	ProductSpecMutated bool     `json:"product_spec_mutated"`
	NextUnlocked       []string `json:"next_unlocked"`
}

type SavedQueryAssetsHandoffProgress struct {
	SchemaVersion      int    `json:"schema_version"`
	WorkUnit           string `json:"work_unit"`
	Status             string `json:"status"`
	FinalValidatedHead string `json:"final_validated_head"`
	Validation         struct {
		PushWorkflowRun        int64  `json:"push_workflow_run"`
		PullRequestWorkflowRun int64  `json:"pull_request_workflow_run"`
		Result                 string `json:"result"`
		SavedQueryAssets       string `json:"saved_query_assets_contract"`
		SecurityTests          string `json:"security_tests"`
		SAST                   string `json:"sast"`
		SCA                    string `json:"sca"`
		RuntimeDependencies    string `json:"runtime_dependencies"`
		BoundaryEdges          string `json:"boundary_edges"`
		PerformanceRegistry    string `json:"performance_registry"`
	} `json:"validation"`
	HandoffObservation struct {
		Immutable                          bool    `json:"immutable"`
		ExactQueryVersionPreserved         bool    `json:"exact_query_version_preserved"`
		OpaqueParameterValuesPreserved     bool    `json:"opaque_parameter_values_preserved"`
		SourceContextCopied                bool    `json:"source_context_copied"`
		SourceReevaluationRequired         bool    `json:"source_reevaluation_required"`
		PermissionReevaluationRequired     bool    `json:"permission_reevaluation_required"`
		ReturnContextAssetIdentityOnly     bool    `json:"return_context_asset_identity_only"`
		SearchJobCreated                   bool    `json:"search_job_created"`
		SearchJobExecuted                  bool    `json:"search_job_executed"`
		DirectEventSearchRuntimeDependency bool    `json:"direct_event_search_runtime_dependency"`
		PushGlobalCoveragePercent          float64 `json:"push_global_coverage_percent"`
		PullRequestCoveragePercent         float64 `json:"pull_request_global_coverage_percent"`
		SASTFindings                       int     `json:"sast_findings"`
		SCAActionableFindings              int     `json:"sca_actionable_findings"`
	} `json:"handoff_observation"`
	Invariants         []string `json:"invariants"`
	ProductSpecMutated bool     `json:"product_spec_mutated"`
	NextUnlocked       []string `json:"next_unlocked"`
}

type SavedQueryAssetsClosureHandoff struct {
	SchemaVersion                 int      `json:"schema_version"`
	HandoffKind                   string   `json:"handoff_kind"`
	Readiness                     string   `json:"readiness"`
	Capability                    string   `json:"capability"`
	ProductionReadinessClaim      bool     `json:"production_readiness_claim"`
	FullCapabilityCompletionClaim bool     `json:"full_capability_completion_claim"`
	Class2MutationEnabled         bool     `json:"class2_mutation_enabled"`
	ProviderSelected              bool     `json:"provider_selected"`
	StorageEngineSelected         bool     `json:"storage_engine_selected"`
	RetentionPolicySelected       bool     `json:"retention_policy_selected"`
	CollaborationBackendSelected  bool     `json:"collaboration_backend_selected"`
	FinalQueryDialectSelected     bool     `json:"final_query_dialect_selected"`
	DedicatedFinalUIClaim         bool     `json:"dedicated_final_ui_claim"`
	BlockingOpenDecisions         []string `json:"blocking_open_decisions"`
	EvidenceSources               []string `json:"evidence_sources"`
	Limitations                   []string `json:"limitations"`
	NextConditions                []string `json:"next_conditions"`
}

type SavedQueryAssetsAdversarialSummary struct {
	Expected []string `json:"expected"`
	Passed   []string `json:"passed"`
	Count    int      `json:"count"`
}

type SavedQueryAssetsE2EAuditSummary struct {
	Capability                        string  `json:"capability"`
	ContractID                        string  `json:"contract_id"`
	AdversarialTests                  int     `json:"adversarial_tests"`
	RuntimeCoveragePercent            float64 `json:"runtime_coverage_percent"`
	SASTFindings                      int     `json:"sast_findings"`
	SCAActionableFindings             int     `json:"sca_actionable_findings"`
	ProjectionP95MS                   float64 `json:"projection_p95_ms"`
	ProjectionBudgetMS                float64 `json:"projection_budget_ms"`
	HandoffP95MS                      float64 `json:"handoff_p95_ms"`
	HandoffBudgetMS                   float64 `json:"handoff_budget_ms"`
	RuntimeUnchangedSinceVerification bool    `json:"runtime_unchanged_since_verification"`
	BlockingOpenDecisions             int     `json:"blocking_open_decisions"`
	Limitations                       int     `json:"limitations"`
	ProductionReadinessClaim          bool    `json:"production_readiness_claim"`
	FullCapabilityClaim               bool    `json:"full_capability_claim"`
	Status                            string  `json:"status"`
}

func runSavedQueryAssetsE2EAudit(root, _ string, state CurrentState) (SavedQueryAssetsE2EAuditSummary, error) {
	if _, err := runSpecBaseline(root, state.ProductSpec.CanonicalPath, state.ProductSpec.BaselineCommit, "engineering/spec-index/baseline.json", true); err != nil {
		return SavedQueryAssetsE2EAuditSummary{}, fmt.Errorf("Saved Query Assets Product Spec baseline: %w", err)
	}
	contract, err := runSavedQueryAssetsContractAudit(root)
	if err != nil {
		return SavedQueryAssetsE2EAuditSummary{}, err
	}
	var runtime SavedQueryAssetsRuntimeProgress
	if err := decodeStrict(root, savedQueryAssetsRuntimeProgressPath, &runtime); err != nil {
		return SavedQueryAssetsE2EAuditSummary{}, err
	}
	var handoffProgress SavedQueryAssetsHandoffProgress
	if err := decodeStrict(root, savedQueryAssetsHandoffProgressPath, &handoffProgress); err != nil {
		return SavedQueryAssetsE2EAuditSummary{}, err
	}
	var closure SavedQueryAssetsClosureHandoff
	if err := decodeStrict(root, savedQueryAssetsClosureHandoffPath, &closure); err != nil {
		return SavedQueryAssetsE2EAuditSummary{}, err
	}
	if err := validateSavedQueryAssetsRuntimeProgress(runtime); err != nil {
		return SavedQueryAssetsE2EAuditSummary{}, err
	}
	if err := validateSavedQueryAssetsHandoffProgress(handoffProgress); err != nil {
		return SavedQueryAssetsE2EAuditSummary{}, err
	}
	if err := validateSavedQueryAssetsClosureHandoff(closure); err != nil {
		return SavedQueryAssetsE2EAuditSummary{}, err
	}

	currentHead, err := currentSourceCommit(root)
	if err != nil {
		return SavedQueryAssetsE2EAuditSummary{}, err
	}
	runtimeUnchanged, err := validateSavedQueryAssetsRuntimeUnchangedOrReverified(root, handoffProgress.FinalValidatedHead, currentHead)
	if err != nil {
		return SavedQueryAssetsE2EAuditSummary{}, err
	}
	adversarial, err := runSavedQueryAssetsAdversarialRuntimeTests(root)
	if err != nil {
		return SavedQueryAssetsE2EAuditSummary{}, err
	}
	performance, err := runPerformanceBenchmarkTargets(root, "pr", defaultCIEnvironment, []string{
		"PERF-TGT-SAVED-QUERY-ASSETS-PROJECTION",
		"PERF-TGT-SAVED-QUERY-ASSETS-HANDOFF",
	})
	if err != nil {
		return SavedQueryAssetsE2EAuditSummary{}, err
	}
	projectionObserved, projectionBudget, err := savedQueryAssetsPerformanceMetric(
		performance, "PERF-TGT-SAVED-QUERY-ASSETS-PROJECTION", "query-asset-projection-p95-latency",
	)
	if err != nil {
		return SavedQueryAssetsE2EAuditSummary{}, err
	}
	handoffObserved, handoffBudget, err := savedQueryAssetsPerformanceMetric(
		performance, "PERF-TGT-SAVED-QUERY-ASSETS-HANDOFF", "execution-handoff-p95-latency",
	)
	if err != nil {
		return SavedQueryAssetsE2EAuditSummary{}, err
	}
	if contract.Status != "PASS" || contract.RuntimeState != "implemented" ||
		contract.RuntimeDependencies != 0 || contract.Fixtures != 18 ||
		contract.PositiveFixtures != 5 || contract.NegativeFixtures != 13 ||
		contract.IncompatibleCases != 2 || contract.StaleCases != 1 {
		return SavedQueryAssetsE2EAuditSummary{}, fmt.Errorf("Saved Query Assets contract evidence is incomplete")
	}
	if adversarial.Count != len(savedQueryAssetsAdversarialTests) ||
		!sameStringSet(adversarial.Passed, savedQueryAssetsAdversarialTests) {
		return SavedQueryAssetsE2EAuditSummary{}, fmt.Errorf("Saved Query Assets adversarial evidence is incomplete")
	}

	coverage := runtime.RuntimeObservation.PushGlobalCoveragePercent
	for _, value := range []float64{
		runtime.RuntimeObservation.PullRequestCoveragePercent,
		handoffProgress.HandoffObservation.PushGlobalCoveragePercent,
		handoffProgress.HandoffObservation.PullRequestCoveragePercent,
	} {
		if value < coverage {
			coverage = value
		}
	}
	return SavedQueryAssetsE2EAuditSummary{
		Capability: "CAP-INV-006", ContractID: contract.ContractID,
		AdversarialTests: adversarial.Count, RuntimeCoveragePercent: coverage,
		SASTFindings:          runtime.RuntimeObservation.SASTFindings + handoffProgress.HandoffObservation.SASTFindings,
		SCAActionableFindings: runtime.RuntimeObservation.SCAActionableFindings + handoffProgress.HandoffObservation.SCAActionableFindings,
		ProjectionP95MS:       projectionObserved, ProjectionBudgetMS: projectionBudget,
		HandoffP95MS: handoffObserved, HandoffBudgetMS: handoffBudget,
		RuntimeUnchangedSinceVerification: runtimeUnchanged,
		BlockingOpenDecisions:             len(closure.BlockingOpenDecisions),
		Limitations:                       len(closure.Limitations),
		ProductionReadinessClaim:          closure.ProductionReadinessClaim,
		FullCapabilityClaim:               closure.FullCapabilityCompletionClaim,
		Status:                            "PASS",
	}, nil
}

func validateSavedQueryAssetsRuntimeProgress(progress SavedQueryAssetsRuntimeProgress) error {
	if progress.SchemaVersion != 1 || progress.WorkUnit != "E10-INV-006B-RUNTIME" ||
		progress.Status != "VERIFIED" || progress.Validation.Result != "PASS" || progress.ProductSpecMutated {
		return fmt.Errorf("Saved Query Assets runtime progress is not verified")
	}
	normalized, err := validateFullCommitID(progress.FinalValidatedHead)
	if err != nil || normalized != progress.FinalValidatedHead {
		return fmt.Errorf("Saved Query Assets runtime progress has invalid final validated head")
	}
	if progress.Validation.PushWorkflowRun <= 0 || progress.Validation.PullRequestWorkflowRun <= 0 ||
		progress.Validation.SavedQueryAssets != "PASS" || progress.Validation.SecurityTests != "PASS" ||
		progress.Validation.SAST != "PASS" || progress.Validation.SCA != "PASS" ||
		progress.Validation.PerformanceRegistry != "PASS" || progress.Validation.Architecture != "PASS" ||
		progress.Validation.RuntimeDependencies != "PASS" || progress.Validation.BoundaryEdges != "PASS" {
		return fmt.Errorf("Saved Query Assets runtime validation evidence is incomplete")
	}
	if progress.RuntimeObservation.Contract != "QUERY-ASSET-READONLY-CONTRACT-V1" ||
		progress.RuntimeObservation.RuntimeState != "implemented" ||
		progress.RuntimeObservation.Fixtures != 18 || progress.RuntimeObservation.Positive != 5 ||
		progress.RuntimeObservation.Negative != 13 || progress.RuntimeObservation.Incompatible != 2 ||
		progress.RuntimeObservation.Stale != 1 || progress.RuntimeObservation.RuntimeDependencies != 0 ||
		progress.RuntimeObservation.PushGlobalCoveragePercent < 90 ||
		progress.RuntimeObservation.PullRequestCoveragePercent < 90 ||
		progress.RuntimeObservation.SASTFindings != 0 || progress.RuntimeObservation.SCAActionableFindings != 0 {
		return fmt.Errorf("Saved Query Assets runtime progress does not satisfy bounded security evidence")
	}
	s := progress.SecurityObservation
	if s.RuntimeBoundaries != 6 || s.RegisteredScopes != 6 || s.AuthorizationRequired != 6 ||
		s.TenantIsolationRequired != 6 || s.CoverageFloorPercent != 80 ||
		s.ChangedSecurityFloorPercent != 90 || s.PullRequestChangedScopes != 6 {
		return fmt.Errorf("Saved Query Assets runtime security observation is incomplete")
	}
	if len(progress.Invariants) < 8 ||
		!sameStringSet(progress.NextUnlocked, []string{"E10-INV-006C-HANDOFF"}) {
		return fmt.Errorf("Saved Query Assets runtime progress handoff metadata is incomplete")
	}
	return nil
}

func validateSavedQueryAssetsHandoffProgress(progress SavedQueryAssetsHandoffProgress) error {
	if progress.SchemaVersion != 1 || progress.WorkUnit != "E10-INV-006C-HANDOFF" ||
		progress.Status != "VERIFIED" || progress.Validation.Result != "PASS" || progress.ProductSpecMutated {
		return fmt.Errorf("Saved Query Assets handoff progress is not verified")
	}
	normalized, err := validateFullCommitID(progress.FinalValidatedHead)
	if err != nil || normalized != progress.FinalValidatedHead {
		return fmt.Errorf("Saved Query Assets handoff progress has invalid final validated head")
	}
	if progress.Validation.PushWorkflowRun <= 0 || progress.Validation.PullRequestWorkflowRun <= 0 ||
		progress.Validation.SavedQueryAssets != "PASS" || progress.Validation.SecurityTests != "PASS" ||
		progress.Validation.SAST != "PASS" || progress.Validation.SCA != "PASS" ||
		progress.Validation.RuntimeDependencies != "PASS" || progress.Validation.BoundaryEdges != "PASS" ||
		progress.Validation.PerformanceRegistry != "PASS" {
		return fmt.Errorf("Saved Query Assets handoff validation evidence is incomplete")
	}
	h := progress.HandoffObservation
	if !h.Immutable || !h.ExactQueryVersionPreserved || !h.OpaqueParameterValuesPreserved ||
		!h.SourceContextCopied || !h.SourceReevaluationRequired || !h.PermissionReevaluationRequired ||
		!h.ReturnContextAssetIdentityOnly || h.SearchJobCreated || h.SearchJobExecuted ||
		h.DirectEventSearchRuntimeDependency || h.PushGlobalCoveragePercent < 90 ||
		h.PullRequestCoveragePercent < 90 || h.SASTFindings != 0 || h.SCAActionableFindings != 0 {
		return fmt.Errorf("Saved Query Assets handoff progress does not satisfy bounded evidence")
	}
	if len(progress.Invariants) < 9 ||
		!sameStringSet(progress.NextUnlocked, []string{"E10-INV-006D-CLOSURE"}) {
		return fmt.Errorf("Saved Query Assets handoff progress metadata is incomplete")
	}
	return nil
}

func validateSavedQueryAssetsClosureHandoff(handoff SavedQueryAssetsClosureHandoff) error {
	if handoff.SchemaVersion != 1 || handoff.HandoffKind != "saved-query-assets-bounded-core" ||
		handoff.Readiness != "BOUNDED_SAVED_QUERY_ASSETS_VALIDATED_NOT_FULL_CAPABILITY" ||
		handoff.Capability != "CAP-INV-006" {
		return fmt.Errorf("invalid Saved Query Assets bounded handoff identity/readiness")
	}
	if handoff.ProductionReadinessClaim || handoff.FullCapabilityCompletionClaim ||
		handoff.Class2MutationEnabled || handoff.ProviderSelected || handoff.StorageEngineSelected ||
		handoff.RetentionPolicySelected || handoff.CollaborationBackendSelected ||
		handoff.FinalQueryDialectSelected || handoff.DedicatedFinalUIClaim {
		return fmt.Errorf("Saved Query Assets bounded handoff overclaims scope or readiness")
	}
	if !sameStringSet(handoff.BlockingOpenDecisions, []string{"OPEN-013"}) {
		return fmt.Errorf("Saved Query Assets handoff must preserve OPEN-013")
	}
	if !sameStringSet(handoff.EvidenceSources, []string{
		savedQueryAssetsRuntimeProgressPath, savedQueryAssetsHandoffProgressPath,
	}) {
		return fmt.Errorf("Saved Query Assets handoff evidence sources mismatch")
	}
	for _, fragment := range savedQueryAssetsRequiredLimitations {
		if !containsFoldFragment(handoff.Limitations, fragment) {
			return fmt.Errorf("Saved Query Assets handoff omits limitation containing %q", fragment)
		}
	}
	if len(handoff.NextConditions) < 5 {
		return fmt.Errorf("Saved Query Assets handoff requires at least five explicit next conditions")
	}
	return nil
}

func runSavedQueryAssetsAdversarialRuntimeTests(root string) (SavedQueryAssetsAdversarialSummary, error) {
	dir, err := resolveRepoPath(root, savedQueryAssetsRuntimeDirectory, false)
	if err != nil {
		return SavedQueryAssetsAdversarialSummary{}, err
	}
	pattern := "^(" + strings.Join(savedQueryAssetsAdversarialTests, "|") + ")$"
	cmd := exec.Command("go", "test", "-json", "-count=1", "-run", pattern, ".") // #nosec G204 -- executable fixed; regex assembled from compile-time test names.
	cmd.Dir = dir
	cmd.Env = withGoWorkOff(append(os.Environ(), "GOTOOLCHAIN=local"))
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	if err := cmd.Run(); err != nil {
		return SavedQueryAssetsAdversarialSummary{}, fmt.Errorf("Saved Query Assets adversarial runtime tests failed: %w", err)
	}
	return parseSavedQueryAssetsAdversarialTestEvents(stdout.Bytes())
}

func parseSavedQueryAssetsAdversarialTestEvents(data []byte) (SavedQueryAssetsAdversarialSummary, error) {
	type testEvent struct {
		Action string `json:"Action"`
		Test   string `json:"Test"`
	}
	passed := map[string]bool{}
	scanner := bufio.NewScanner(bytes.NewReader(data))
	for scanner.Scan() {
		var event testEvent
		if err := json.Unmarshal(scanner.Bytes(), &event); err != nil {
			return SavedQueryAssetsAdversarialSummary{}, fmt.Errorf("decode Saved Query Assets go test event: %w", err)
		}
		if event.Action == "pass" && containsString(savedQueryAssetsAdversarialTests, event.Test) {
			passed[event.Test] = true
		}
	}
	if err := scanner.Err(); err != nil {
		return SavedQueryAssetsAdversarialSummary{}, err
	}
	var values []string
	for test := range passed {
		values = append(values, test)
	}
	sort.Strings(values)
	expected := append([]string(nil), savedQueryAssetsAdversarialTests...)
	sort.Strings(expected)
	summary := SavedQueryAssetsAdversarialSummary{Expected: expected, Passed: values, Count: len(values)}
	if !sameStringSet(values, expected) {
		return summary, fmt.Errorf("Saved Query Assets adversarial runtime tests incomplete: passed=%v expected=%v", values, expected)
	}
	return summary, nil
}

func savedQueryAssetsPerformanceMetric(summary PerformanceBenchmarkAuditSummary, targetID, metricID string) (float64, float64, error) {
	if summary.Status != "pass" {
		return 0, 0, fmt.Errorf("Saved Query Assets performance benchmark status is %q", summary.Status)
	}
	for _, result := range summary.Results {
		if result.TargetID != targetID {
			continue
		}
		for _, metric := range result.Metrics {
			if metric.ID == metricID {
				if !metric.AbsolutePass || !metric.RelativePass || metric.Budget <= 0 || metric.Observed > metric.Budget {
					return metric.Observed, metric.Budget, fmt.Errorf("Saved Query Assets performance metric %s failed budget", metricID)
				}
				return metric.Observed, metric.Budget, nil
			}
		}
	}
	return 0, 0, fmt.Errorf("Saved Query Assets performance result missing %s/%s", targetID, metricID)
}

func validateSavedQueryAssetsRuntimeUnchangedOrReverified(root, evidenceHead, currentHead string) (bool, error) {
	unchanged, err := reverifyPinnedGoToolchainTransition(root, evidenceHead, currentHead, savedQueryAssetsRuntimeDirectory)
	if err == nil {
		return unchanged, nil
	}
	if followupErr := validateSavedQueryAssetsHardeningFollowupProof(root, evidenceHead, currentHead); followupErr == nil {
		return false, nil
	}
	if succErr := validateRuntimeSuccessorReverificationProof(root, currentHead, savedQueryAssetsRuntimeDirectory, "E10-INV-006E"); succErr == nil {
		return false, nil
	} else {
		return false, fmt.Errorf("%w; successor reverification rejected: %v", err, succErr)
	}
}

// validateSavedQueryAssetsHardeningFollowupProof accepts only the exact L2-approved
// PR #253 REM-08 (AUDIT-J) 6-file or PR #256 Phase 3 8-file CAP-INV-006 delta
// (pinned by Git blob SHA-1) anchored to the verified historical Go module blob,
// paired with fresh go test and go vet.
func validateSavedQueryAssetsHardeningFollowupProof(root, oldCommit, currentCommit string) error {
	oldCommit, err := validateFullCommitID(oldCommit)
	if err != nil {
		return fmt.Errorf("invalid historical saved-query-assets evidence head: %w", err)
	}
	currentCommit, err = validateFullCommitID(currentCommit)
	if err != nil {
		return fmt.Errorf("invalid current source head: %w", err)
	}
	if err := ensureGitAncestor(root, oldCommit, currentCommit); err != nil {
		return fmt.Errorf("saved-query-assets evidence ancestry: %w", err)
	}
	approvedPR253 := map[string]string{
		"product-runtime/saved-query-assets/go.mod":             "7392be13a7ada8586f66d1b2b5f75810c52fcb84",
		"product-runtime/saved-query-assets/handoff.go":         "e773f6b31be8cb1af6f3fa3373dae5341b26f3c0",
		"product-runtime/saved-query-assets/projection.go":      "c0c955c6b286a005584e220d5df3db9716dcc265",
		"product-runtime/saved-query-assets/scope_auth.go":      "f7197ef64b62fd5c55cd536c58ad7d70fa7b1965",
		"product-runtime/saved-query-assets/scope_auth_test.go": "e2e4d777f7d3150194b21d5f02ece2db70c64429",
		"product-runtime/saved-query-assets/types.go":           "ffc1dc9ced4d62b430e57fe5f8d1cd75ab5a600e",
	}
	approvedPR256 := map[string]string{
		"product-runtime/saved-query-assets/go.mod":             "d11d5ac2c14a18433ba3c0045835dfa0e16502e5",
		"product-runtime/saved-query-assets/handoff.go":         "e773f6b31be8cb1af6f3fa3373dae5341b26f3c0",
		"product-runtime/saved-query-assets/projection.go":      "c0c955c6b286a005584e220d5df3db9716dcc265",
		"product-runtime/saved-query-assets/scope_auth.go":      "f7197ef64b62fd5c55cd536c58ad7d70fa7b1965",
		"product-runtime/saved-query-assets/scope_auth_test.go": "e2e4d777f7d3150194b21d5f02ece2db70c64429",
		"product-runtime/saved-query-assets/service.go":         "591bb69f06a3456477ff532c379848bf613b0d8e",
		"product-runtime/saved-query-assets/service_test.go":    "021170765eca11a173a629ea065ec7939119559d",
		"product-runtime/saved-query-assets/types.go":           "ffc1dc9ced4d62b430e57fe5f8d1cd75ab5a600e",
	}
	diff := exec.Command("git", "-C", root, "diff", "--name-only", oldCommit, currentCommit, "--", savedQueryAssetsRuntimeDirectory) // #nosec G204,G702 -- validated full commit SHAs and fixed runtime path.
	out, err := diff.Output()
	if err != nil {
		return fmt.Errorf("inspect saved-query-assets source delta: %w", err)
	}
	paths := strings.Fields(strings.TrimSpace(string(out)))
	var approved map[string]string
	switch len(paths) {
	case len(approvedPR253):
		approved = approvedPR253
	case len(approvedPR256):
		approved = approvedPR256
	default:
		return fmt.Errorf("expected exactly %d or %d independently approved saved-query-assets files, got %v", len(approvedPR253), len(approvedPR256), paths)
	}
	for _, path := range paths {
		want, ok := approved[path]
		if !ok {
			return fmt.Errorf("unverified saved-query-assets runtime delta path %s", path)
		}
		blob := exec.Command("git", "-C", root, "rev-parse", "--verify", currentCommit+":"+path) // #nosec G204,G702 -- validated full commit SHA and allowlisted path.
		got, err := blob.Output()
		if err != nil || strings.TrimSpace(string(got)) != want {
			return fmt.Errorf("saved-query-assets blob differs from reviewed PR #253/#256 hardening for %s", path)
		}
		if path == "product-runtime/saved-query-assets/go.mod" {
			orig := exec.Command("git", "-C", root, "rev-parse", "--verify", oldCommit+":"+path) // #nosec G204,G702 -- validated full commit SHA and static path.
			origBlob, err := orig.Output()
			if err != nil || strings.TrimSpace(string(origBlob)) != "6c1ebc18e40d413a998916d42194cc0230d33a1a" {
				return fmt.Errorf("historical saved-query-assets go.mod blob mismatch")
			}
		}
	}
	dir, err := resolveRepoPath(root, savedQueryAssetsRuntimeDirectory, false)
	if err != nil {
		return err
	}
	for _, args := range [][]string{
		{"test", "-count=1", "./..."},
		{"vet", "./..."},
	} {
		fresh := exec.Command("go", args...) // #nosec G204 -- fixed executable and static go command list.
		fresh.Dir = dir
		fresh.Env = withGoWorkOff(append(os.Environ(), "GOTOOLCHAIN=local"))
		if _, err := fresh.CombinedOutput(); err != nil {
			return fmt.Errorf("fresh saved-query-assets hardening validation failed: %w", err)
		}
	}
	return nil
}
