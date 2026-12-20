package main

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestMainlineHealthGateConstants(t *testing.T) {
	if StatusMainHealthy != "MAIN_HEALTHY" {
		t.Fatalf("expected MAIN_HEALTHY, got %s", StatusMainHealthy)
	}
	if StatusMainUnhealthy != "MAIN_UNHEALTHY" {
		t.Fatalf("expected MAIN_UNHEALTHY, got %s", StatusMainUnhealthy)
	}
	if StatusMainUnverified != "MAIN_UNVERIFIED" {
		t.Fatalf("expected MAIN_UNVERIFIED, got %s", StatusMainUnverified)
	}

	if ExitCodeMainHealthy != 0 {
		t.Fatalf("expected ExitCodeMainHealthy == 0, got %d", ExitCodeMainHealthy)
	}
	if ExitCodeMainUnhealthy != 1 {
		t.Fatalf("expected ExitCodeMainUnhealthy == 1, got %d", ExitCodeMainUnhealthy)
	}
	if ExitCodeMainUnverified != 2 {
		t.Fatalf("expected ExitCodeMainUnverified == 2, got %d", ExitCodeMainUnverified)
	}
}

func TestEvaluateCodeDimension_RejectsStateError(t *testing.T) {
	dim := evaluateCodeDimension(".", CurrentState{}, WorkGraph{}, errors.New("simulated state error"))
	if dim.Passed {
		t.Fatalf("expected Passed == false on state error, got true")
	}
	if dim.Status != "FAIL" {
		t.Fatalf("expected Status == FAIL, got %s", dim.Status)
	}
	if len(dim.Errors) == 0 {
		t.Fatalf("expected non-empty errors list")
	}
}

func TestEvaluateTraceabilityDimension_RejectsStateError(t *testing.T) {
	dim := evaluateTraceabilityDimension(".", CurrentState{}, WorkGraph{}, errors.New("simulated state error"))
	if dim.Passed {
		t.Fatalf("expected Passed == false on state error, got true")
	}
	if dim.Status != "FAIL" {
		t.Fatalf("expected Status == FAIL, got %s", dim.Status)
	}
}

func TestEvaluateOperationalQualityDimension_RejectsStateError(t *testing.T) {
	dim := evaluateOperationalQualityDimension(".", WorkGraph{}, errors.New("simulated state error"))
	if dim.Passed {
		t.Fatalf("expected Passed == false on state error, got true")
	}
	if dim.Status != "FAIL" {
		t.Fatalf("expected Status == FAIL, got %s", dim.Status)
	}
}

func TestRunMainlineHealthGate_OverallStatusAggregation(t *testing.T) {
	// Case 1: When state error is present, overall status must be MAIN_UNHEALTHY with exit code 1
	report, exitCode := runMainlineHealthGate(".", CurrentState{}, WorkGraph{}, errors.New("state decode failed"))
	if report.Status != StatusMainUnhealthy {
		t.Fatalf("expected StatusMainUnhealthy on state failure, got %s", report.Status)
	}
	if exitCode != ExitCodeMainUnhealthy {
		t.Fatalf("expected exit code %d, got %d", ExitCodeMainUnhealthy, exitCode)
	}
	if len(report.Dimensions) != 5 {
		t.Fatalf("expected 5 evaluated dimensions, got %d", len(report.Dimensions))
	}
}

func TestRunMainlineHealthGate_BlocksOnAnyDimensionFailure(t *testing.T) {
	dims := []string{"code", "security", "git", "traceability", "operational_quality"}
	for _, failedDim := range dims {
		t.Run("fails_on_"+failedDim, func(t *testing.T) {
			report := MainlineHealthGateReport{
				Root:       ".",
				Dimensions: make(map[string]HealthDimensionResult, 5),
			}
			for _, d := range dims {
				if d == failedDim {
					report.Dimensions[d] = HealthDimensionResult{
						Name:   d,
						Passed: false,
						Status: "FAIL",
						Errors: []string{"simulated dimension failure"},
					}
				} else {
					report.Dimensions[d] = HealthDimensionResult{
						Name:    d,
						Passed:  true,
						Status:  "PASS",
						Details: []string{"ok"},
					}
				}
			}

			status, exitCode := aggregateHealthGateReport(&report)

			if status != StatusMainUnhealthy || exitCode != ExitCodeMainUnhealthy {
				t.Fatalf("dimension %s failure did not return StatusMainUnhealthy: status=%s exit=%d", failedDim, status, exitCode)
			}
			if report.Status != StatusMainUnhealthy || report.ExitCode != ExitCodeMainUnhealthy {
				t.Fatalf("dimension %s failure did not set report fields: status=%s exit=%d", failedDim, report.Status, report.ExitCode)
			}
			if !strings.Contains(report.Summary, "FAILED") {
				t.Fatalf("dimension %s failure did not produce failure summary, got: %s", failedDim, report.Summary)
			}
		})

		t.Run("fails_on_unpassed_"+failedDim, func(t *testing.T) {
			report := MainlineHealthGateReport{
				Root:       ".",
				Dimensions: make(map[string]HealthDimensionResult, 5),
			}
			for _, d := range dims {
				if d == failedDim {
					report.Dimensions[d] = HealthDimensionResult{
						Name:   d,
						Passed: false,
						Status: "UNKNOWN",
						Errors: []string{"simulated unknown unpassed state"},
					}
				} else {
					report.Dimensions[d] = HealthDimensionResult{
						Name:    d,
						Passed:  true,
						Status:  "PASS",
						Details: []string{"ok"},
					}
				}
			}

			status, exitCode := aggregateHealthGateReport(&report)

			if status != StatusMainUnhealthy || exitCode != ExitCodeMainUnhealthy {
				t.Fatalf("unpassed dimension %s did not result in StatusMainUnhealthy: status=%s exit=%d", failedDim, status, exitCode)
			}
			if report.Status != StatusMainUnhealthy || report.ExitCode != ExitCodeMainUnhealthy {
				t.Fatalf("unpassed dimension %s did not set report fields: status=%s exit=%d", failedDim, report.Status, report.ExitCode)
			}
		})
	}
}

func TestRunMainlineHealthGate_BlocksOnUnverifiedDimension(t *testing.T) {
	dims := []string{"code", "security", "git", "traceability", "operational_quality"}
	for _, unverifiedDim := range dims {
		t.Run("unverified_on_"+unverifiedDim, func(t *testing.T) {
			report := MainlineHealthGateReport{
				Root:       ".",
				Dimensions: make(map[string]HealthDimensionResult, 5),
			}
			for _, d := range dims {
				if d == unverifiedDim {
					report.Dimensions[d] = HealthDimensionResult{
						Name:   d,
						Passed: false,
						Status: "UNVERIFIED",
						Errors: []string{"simulated unverified condition"},
					}
				} else {
					report.Dimensions[d] = HealthDimensionResult{
						Name:    d,
						Passed:  true,
						Status:  "PASS",
						Details: []string{"ok"},
					}
				}
			}

			status, exitCode := aggregateHealthGateReport(&report)

			if status != StatusMainUnverified || exitCode != ExitCodeMainUnverified {
				t.Fatalf("unverified dimension %s did not result in StatusMainUnverified: status=%s exit=%d", unverifiedDim, status, exitCode)
			}
			if report.Status != StatusMainUnverified || report.ExitCode != ExitCodeMainUnverified {
				t.Fatalf("UNVERIFIED dimension %s was presented as %s (exit %d), must be MAIN_UNVERIFIED", unverifiedDim, report.Status, report.ExitCode)
			}
			if !strings.Contains(report.Summary, "UNVERIFIED") {
				t.Fatalf("unverified dimension %s did not produce UNVERIFIED summary, got: %s", unverifiedDim, report.Summary)
			}
		})
	}

	t.Run("fail_takes_precedence_over_unverified", func(t *testing.T) {
		report := MainlineHealthGateReport{
			Root:       ".",
			Dimensions: make(map[string]HealthDimensionResult, 5),
		}
		for _, d := range dims {
			switch d {
			case "git":
				report.Dimensions[d] = HealthDimensionResult{
					Name:   d,
					Passed: false,
					Status: "UNVERIFIED",
					Errors: []string{"git unverified"},
				}
			case "security":
				report.Dimensions[d] = HealthDimensionResult{
					Name:   d,
					Passed: false,
					Status: "FAIL",
					Errors: []string{"security failed"},
				}
			default:
				report.Dimensions[d] = HealthDimensionResult{
					Name:    d,
					Passed:  true,
					Status:  "PASS",
					Details: []string{"ok"},
				}
			}
		}

		status, exitCode := aggregateHealthGateReport(&report)

		if status != StatusMainUnhealthy || exitCode != ExitCodeMainUnhealthy {
			t.Fatalf("expected failure to take precedence over unverified, got: status=%s exit=%d", status, exitCode)
		}
		if report.Status != StatusMainUnhealthy || report.ExitCode != ExitCodeMainUnhealthy {
			t.Fatalf("expected report StatusMainUnhealthy when failure coexists with unverified, got: %s", report.Status)
		}
	})
}

func TestRunMainlineHealthGate_RejectsMissingRequiredDimension(t *testing.T) {
	requiredDimensions := []string{"code", "security", "git", "traceability", "operational_quality"}
	for _, missingDim := range requiredDimensions {
		t.Run("missing_"+missingDim, func(t *testing.T) {
			report := MainlineHealthGateReport{
				Root:       ".",
				Dimensions: make(map[string]HealthDimensionResult),
			}
			for _, d := range requiredDimensions {
				if d == missingDim {
					continue // deliberately omit this required dimension
				}
				report.Dimensions[d] = HealthDimensionResult{
					Name:    d,
					Passed:  true,
					Status:  "PASS",
					Details: []string{"ok"},
				}
			}

			status, exitCode := aggregateHealthGateReport(&report)

			if status != StatusMainUnhealthy || exitCode != ExitCodeMainUnhealthy {
				t.Fatalf("missing required dimension %s was not rejected: status=%s exit=%d", missingDim, status, exitCode)
			}
			if report.Status != StatusMainUnhealthy || report.ExitCode != ExitCodeMainUnhealthy {
				t.Fatalf("missing required dimension %s report field not StatusMainUnhealthy: status=%s exit=%d", missingDim, report.Status, report.ExitCode)
			}
			if !strings.Contains(report.Summary, "FAILED") {
				t.Fatalf("expected failure summary for missing dimension %s, got: %s", missingDim, report.Summary)
			}
		})
	}
}

func TestRunMainlineHealthGate_PassesWhenAllDimensionsPass(t *testing.T) {
	dims := []string{"code", "security", "git", "traceability", "operational_quality"}
	report := MainlineHealthGateReport{
		Root:       ".",
		Dimensions: make(map[string]HealthDimensionResult, 5),
	}
	for _, d := range dims {
		report.Dimensions[d] = HealthDimensionResult{
			Name:    d,
			Passed:  true,
			Status:  "PASS",
			Details: []string{"ok"},
		}
	}

	status, exitCode := aggregateHealthGateReport(&report)

	if status != StatusMainHealthy || exitCode != ExitCodeMainHealthy {
		t.Fatalf("expected MAIN_HEALTHY (exit 0) when all dimensions pass, got status=%s exit=%d", status, exitCode)
	}
	if report.Status != StatusMainHealthy || report.ExitCode != ExitCodeMainHealthy {
		t.Fatalf("expected report StatusMainHealthy, got status=%s exit=%d", report.Status, report.ExitCode)
	}
	if !strings.Contains(report.Summary, "PASSED") {
		t.Fatalf("expected summary to indicate pass, got: %s", report.Summary)
	}
}

func TestAggregateHealthGateReport_NilSafety(t *testing.T) {
	// Must not panic on nil pointer
	status, exitCode := aggregateHealthGateReport(nil)
	if status != StatusMainUnhealthy || exitCode != ExitCodeMainUnhealthy {
		t.Fatalf("expected StatusMainUnhealthy on nil pointer, got status=%s exit=%d", status, exitCode)
	}

	// Must fail closed on empty/nil Dimensions map
	emptyReport := &MainlineHealthGateReport{Root: "."}
	aggregateHealthGateReport(emptyReport)
	if emptyReport.Status != StatusMainUnhealthy || emptyReport.ExitCode != ExitCodeMainUnhealthy {
		t.Fatalf("expected StatusMainUnhealthy on nil dimensions map, got status=%s exit=%d", emptyReport.Status, emptyReport.ExitCode)
	}
}

func TestAggregateHealthGateReport_TamperedPassedFalseBlocks(t *testing.T) {
	dims := []string{"code", "security", "git", "traceability", "operational_quality"}
	report := MainlineHealthGateReport{
		Root:       ".",
		Dimensions: make(map[string]HealthDimensionResult, 5),
	}
	for _, d := range dims {
		report.Dimensions[d] = HealthDimensionResult{
			Name:    d,
			Passed:  true,
			Status:  "PASS",
			Details: []string{"ok"},
		}
	}
	// Tamper: Status is "PASS" but Passed is false
	tampered := report.Dimensions["security"]
	tampered.Passed = false
	report.Dimensions["security"] = tampered

	status, exitCode := aggregateHealthGateReport(&report)

	if status != StatusMainUnhealthy || exitCode != ExitCodeMainUnhealthy {
		t.Fatalf("expected StatusMainUnhealthy when Passed is false, got status=%s exit=%d", status, exitCode)
	}
}

func TestEvaluateGitDimension_RejectsInvalidGitRoot(t *testing.T) {
	dim, headCommit := evaluateGitDimension("non-existent-directory-for-test")
	if dim.Passed {
		t.Fatalf("expected evaluateGitDimension to fail on invalid root")
	}
	if dim.Status != "UNVERIFIED" {
		t.Fatalf("expected Status == UNVERIFIED, got %s", dim.Status)
	}
	if headCommit != "" {
		t.Fatalf("expected empty head commit on invalid git root, got %s", headCommit)
	}
}

func TestValidateCodeAudit_BoundaryChecks(t *testing.T) {
	tests := []struct {
		name    string
		doc     DoctorOutput
		cat     CheckCatalogSummary
		wantErr bool
	}{
		{
			name:    "valid nominal",
			doc:     DoctorOutput{Healthy: true, Checks: []string{"chk1"}},
			cat:     CheckCatalogSummary{Checks: 10, Mandatory: 5},
			wantErr: false,
		},
		{
			name:    "doctor unhealthy",
			doc:     DoctorOutput{Healthy: false, Warnings: []string{"doctor warning"}, Checks: []string{"chk1"}},
			cat:     CheckCatalogSummary{Checks: 10, Mandatory: 5},
			wantErr: true,
		},
		{
			name:    "zero doctor checks",
			doc:     DoctorOutput{Healthy: true, Checks: []string{}},
			cat:     CheckCatalogSummary{Checks: 10, Mandatory: 5},
			wantErr: true,
		},
		{
			name:    "zero catalog checks",
			doc:     DoctorOutput{Healthy: true, Checks: []string{"chk1"}},
			cat:     CheckCatalogSummary{Checks: 0, Mandatory: 0},
			wantErr: true,
		},
		{
			name:    "zero mandatory checks",
			doc:     DoctorOutput{Healthy: true, Checks: []string{"chk1"}},
			cat:     CheckCatalogSummary{Checks: 10, Mandatory: 0},
			wantErr: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			errs := validateCodeAudit(tc.doc, tc.cat)
			if tc.wantErr && len(errs) == 0 {
				t.Fatalf("expected validation error, got none")
			}
			if !tc.wantErr && len(errs) > 0 {
				t.Fatalf("unexpected validation errors: %v", errs)
			}
		})
	}
}

func TestValidateSecurityAudit_BoundaryChecks(t *testing.T) {
	tests := []struct {
		name      string
		secScan   SecretScanSummary
		gates     SecurityGateAuditSummary
		goVersion string
		wantErr   bool
	}{
		{
			name:      "valid nominal",
			secScan:   SecretScanSummary{CandidatePaths: 100, FindingCount: 0},
			gates:     SecurityGateAuditSummary{Gates: 10, Blocking: 5},
			goVersion: "1.26.12",
			wantErr:   false,
		},
		{
			name:      "secrets detected",
			secScan:   SecretScanSummary{CandidatePaths: 100, FindingCount: 1},
			gates:     SecurityGateAuditSummary{Gates: 10, Blocking: 5},
			goVersion: "1.26.12",
			wantErr:   true,
		},
		{
			name:      "zero candidate paths",
			secScan:   SecretScanSummary{CandidatePaths: 0, FindingCount: 0},
			gates:     SecurityGateAuditSummary{Gates: 10, Blocking: 5},
			goVersion: "1.26.12",
			wantErr:   true,
		},
		{
			name:      "zero registered gates",
			secScan:   SecretScanSummary{CandidatePaths: 100, FindingCount: 0},
			gates:     SecurityGateAuditSummary{Gates: 0, Blocking: 0},
			goVersion: "1.26.12",
			wantErr:   true,
		},
		{
			name:      "zero blocking gates",
			secScan:   SecretScanSummary{CandidatePaths: 100, FindingCount: 0},
			gates:     SecurityGateAuditSummary{Gates: 10, Blocking: 0},
			goVersion: "1.26.12",
			wantErr:   true,
		},
		{
			name:      "go toolchain version mismatch",
			secScan:   SecretScanSummary{CandidatePaths: 100, FindingCount: 0},
			gates:     SecurityGateAuditSummary{Gates: 10, Blocking: 5},
			goVersion: "1.25.0",
			wantErr:   true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			errs := validateSecurityAudit(tc.secScan, tc.gates, tc.goVersion)
			if tc.wantErr && len(errs) == 0 {
				t.Fatalf("expected validation error, got none")
			}
			if !tc.wantErr && len(errs) > 0 {
				t.Fatalf("unexpected validation errors: %v", errs)
			}
		})
	}
}

func TestValidateTraceabilityAudit_BoundaryChecks(t *testing.T) {
	tests := []struct {
		name    string
		ledger  ImplementationLedgerAuditSummary
		dec     DecisionRegistryAuditSummary
		wantErr bool
	}{
		{
			name:    "valid nominal",
			ledger:  ImplementationLedgerAuditSummary{Status: "valid", Entries: 10, VerifiedClaims: 10},
			dec:     DecisionRegistryAuditSummary{Decisions: 5},
			wantErr: false,
		},
		{
			name:    "valid PASS status",
			ledger:  ImplementationLedgerAuditSummary{Status: "PASS", Entries: 10, VerifiedClaims: 10},
			dec:     DecisionRegistryAuditSummary{Decisions: 5},
			wantErr: false,
		},
		{
			name:    "invalid ledger status",
			ledger:  ImplementationLedgerAuditSummary{Status: "invalid", Entries: 10, VerifiedClaims: 10},
			dec:     DecisionRegistryAuditSummary{Decisions: 5},
			wantErr: true,
		},
		{
			name:    "zero ledger entries",
			ledger:  ImplementationLedgerAuditSummary{Status: "valid", Entries: 0, VerifiedClaims: 0},
			dec:     DecisionRegistryAuditSummary{Decisions: 5},
			wantErr: true,
		},
		{
			name:    "zero verified claims",
			ledger:  ImplementationLedgerAuditSummary{Status: "valid", Entries: 10, VerifiedClaims: 0},
			dec:     DecisionRegistryAuditSummary{Decisions: 5},
			wantErr: true,
		},
		{
			name:    "claims entries mismatch",
			ledger:  ImplementationLedgerAuditSummary{Status: "valid", Entries: 10, VerifiedClaims: 9},
			dec:     DecisionRegistryAuditSummary{Decisions: 5},
			wantErr: true,
		},
		{
			name:    "zero decisions",
			ledger:  ImplementationLedgerAuditSummary{Status: "valid", Entries: 10, VerifiedClaims: 10},
			dec:     DecisionRegistryAuditSummary{Decisions: 0},
			wantErr: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			errs := validateTraceabilityAudit(tc.ledger, tc.dec)
			if tc.wantErr && len(errs) == 0 {
				t.Fatalf("expected validation error, got none")
			}
			if !tc.wantErr && len(errs) > 0 {
				t.Fatalf("unexpected validation errors: %v", errs)
			}
		})
	}
}

func TestValidateOperationalQualityAudit_BoundaryChecks(t *testing.T) {
	tests := []struct {
		name    string
		comp    ComplexityAuditSummary
		perf    PerformanceRegistryAuditSummary
		rec     RecoveryJournalAuditSummary
		wantErr bool
	}{
		{
			name:    "valid nominal with quiescent recovery journal",
			comp:    ComplexityAuditSummary{Evaluated: 10, ReadinessViolations: 0},
			perf:    PerformanceRegistryAuditSummary{RuntimeCoverageStatus: "complete", Targets: 5, Metrics: 10},
			rec:     RecoveryJournalAuditSummary{Status: "empty", Events: 0},
			wantErr: false,
		},
		{
			name:    "valid nominal with active valid recovery journal",
			comp:    ComplexityAuditSummary{Evaluated: 10, ReadinessViolations: 0},
			perf:    PerformanceRegistryAuditSummary{RuntimeCoverageStatus: "complete", Targets: 5, Metrics: 10},
			rec:     RecoveryJournalAuditSummary{Status: "valid", Events: 3},
			wantErr: false,
		},
		{
			name:    "complexity readiness violations",
			comp:    ComplexityAuditSummary{Evaluated: 10, ReadinessViolations: 2},
			perf:    PerformanceRegistryAuditSummary{RuntimeCoverageStatus: "complete", Targets: 5, Metrics: 10},
			rec:     RecoveryJournalAuditSummary{Status: "empty"},
			wantErr: true,
		},
		{
			name:    "zero complexity evaluated units",
			comp:    ComplexityAuditSummary{Evaluated: 0, ReadinessViolations: 0},
			perf:    PerformanceRegistryAuditSummary{RuntimeCoverageStatus: "complete", Targets: 5, Metrics: 10},
			rec:     RecoveryJournalAuditSummary{Status: "empty"},
			wantErr: true,
		},
		{
			name:    "incomplete performance runtime coverage",
			comp:    ComplexityAuditSummary{Evaluated: 10, ReadinessViolations: 0},
			perf:    PerformanceRegistryAuditSummary{RuntimeCoverageStatus: "partial", Targets: 5, Metrics: 10},
			rec:     RecoveryJournalAuditSummary{Status: "empty"},
			wantErr: true,
		},
		{
			name:    "zero performance targets",
			comp:    ComplexityAuditSummary{Evaluated: 10, ReadinessViolations: 0},
			perf:    PerformanceRegistryAuditSummary{RuntimeCoverageStatus: "complete", Targets: 0, Metrics: 10},
			rec:     RecoveryJournalAuditSummary{Status: "empty"},
			wantErr: true,
		},
		{
			name:    "zero performance metrics",
			comp:    ComplexityAuditSummary{Evaluated: 10, ReadinessViolations: 0},
			perf:    PerformanceRegistryAuditSummary{RuntimeCoverageStatus: "complete", Targets: 5, Metrics: 0},
			rec:     RecoveryJournalAuditSummary{Status: "empty"},
			wantErr: true,
		},
		{
			name:    "invalid recovery journal status",
			comp:    ComplexityAuditSummary{Evaluated: 10, ReadinessViolations: 0},
			perf:    PerformanceRegistryAuditSummary{RuntimeCoverageStatus: "complete", Targets: 5, Metrics: 10},
			rec:     RecoveryJournalAuditSummary{Status: "invalid"},
			wantErr: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			errs := validateOperationalQualityAudit(tc.comp, tc.perf, tc.rec)
			if tc.wantErr && len(errs) == 0 {
				t.Fatalf("expected validation error, got none")
			}
			if !tc.wantErr && len(errs) > 0 {
				t.Fatalf("unexpected validation errors: %v", errs)
			}
		})
	}
}

func TestPrintMainlineHealthGateReport_FormatsWithoutPanic(t *testing.T) {
	report := MainlineHealthGateReport{
		Status:     StatusMainHealthy,
		ExitCode:   ExitCodeMainHealthy,
		Summary:    "All systems healthy",
		Timestamp:  "2026-11-14T22:00:00Z",
		Root:       "/test/root",
		HeadCommit: "1234567890abcdef1234567890abcdef12345678",
		Dimensions: map[string]HealthDimensionResult{
			"code": {
				Name:    "code",
				Passed:  true,
				Status:  "PASS",
				Details: []string{"all checks passed"},
			},
			"security": {
				Name:    "security",
				Passed:  true,
				Status:  "PASS",
				Details: []string{"0 secrets"},
			},
			"git": {
				Name:    "git",
				Passed:  true,
				Status:  "PASS",
				Details: []string{"clean tree"},
			},
			"traceability": {
				Name:    "traceability",
				Passed:  true,
				Status:  "PASS",
				Details: []string{"ledger valid"},
			},
			"operational_quality": {
				Name:    "operational_quality",
				Passed:  true,
				Status:  "PASS",
				Details: []string{"recovery journal quiescent"},
			},
		},
	}
	// Call printMainlineHealthGateReport to ensure formatting does not panic
	printMainlineHealthGateReport(report)
}

func writeJSONFixture(t *testing.T, path string, value any) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0750); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
	}
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		t.Fatalf("marshal %s: %v", path, err)
	}
	if err := os.WriteFile(path, append(data, '\n'), 0600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func writeTextFixture(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0750); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func TestValidateDependencyAudit_BoundaryChecks(t *testing.T) {
	tests := []struct {
		name    string
		summary DependencyAuditSummary
		wantErr bool
	}{
		{
			name:    "valid nominal",
			summary: DependencyAuditSummary{RuntimeBoundaries: 13, Unapproved: 0, UnsupportedManifests: 0},
			wantErr: false,
		},
		{
			name:    "unapproved third-party dependency",
			summary: DependencyAuditSummary{RuntimeBoundaries: 13, Unapproved: 1, UnsupportedManifests: 0},
			wantErr: true,
		},
		{
			name:    "unsupported manifest",
			summary: DependencyAuditSummary{RuntimeBoundaries: 13, Unapproved: 0, UnsupportedManifests: 1},
			wantErr: true,
		},
		{
			name:    "zero runtime boundaries",
			summary: DependencyAuditSummary{RuntimeBoundaries: 0, Unapproved: 0, UnsupportedManifests: 0},
			wantErr: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			errs := validateDependencyAudit(tc.summary)
			if tc.wantErr && len(errs) == 0 {
				t.Fatalf("expected validation error, got none")
			}
			if !tc.wantErr && len(errs) > 0 {
				t.Fatalf("unexpected validation errors: %v", errs)
			}
		})
	}
}

func TestValidateCommittedRuntimeSecurityEvidence_BoundaryChecks(t *testing.T) {
	runtime := ArchitectureBoundary{ID: "api", Kind: "product-runtime", Roots: []string{"product-runtime/api/**"}}
	arch := securityTestArchitecture(runtime)
	gates := securityTestGates(true, true)
	scope := RuntimeSecurityScope{
		BoundaryID:               "api",
		Owner:                    "security-platform",
		SecurityCriticalPaths:    []string{"product-runtime/api/auth/**"},
		AuthorizationRequired:    true,
		AuthorizationRationale:   "API enforces authorization",
		TenantIsolationRequired:  true,
		TenantIsolationRationale: "API enforces tenant isolation",
	}
	policy := baseRuntimePolicy(scope)
	states := map[string]string{"api": "implemented"}
	historicalCommit := "e4ea9a315cfa655520d1bc3e308ed9c45c326041"

	validEvidence := func() RuntimeSecurityEvidence {
		return RuntimeSecurityEvidence{
			SchemaVersion:         1,
			Status:                "measured",
			Reason:                "CI-generated measured runtime security evidence",
			SourceCommit:          historicalCommit,
			GlobalCoveragePercent: ptrFloat(91.5),
			Scopes: []RuntimeSecurityEvidenceScope{{
				BoundaryID:                    "api",
				ImplementationState:           "implemented",
				ChangedSecurityCritical:       false,
				AuthorizationNegativePassed:   ptrBool(true),
				TenantIsolationNegativePassed: ptrBool(true),
			}},
		}
	}

	if summary, err := validateCommittedRuntimeSecurityEvidence(arch, gates, policy, validEvidence(), states); err != nil {
		t.Fatalf("expected valid historical commit evidence to pass, got: %v", err)
	} else if summary.CoverageStatus != "measured" || summary.RegisteredScopes != 1 {
		t.Fatalf("unexpected summary: %+v", summary)
	}

	cases := []struct {
		name   string
		mutate func(*RuntimeSecurityEvidence)
	}{
		{
			name:   "wrong schema version",
			mutate: func(e *RuntimeSecurityEvidence) { e.SchemaVersion = 2 },
		},
		{
			name:   "empty reason",
			mutate: func(e *RuntimeSecurityEvidence) { e.Reason = "   " },
		},
		{
			name:   "invalid source commit",
			mutate: func(e *RuntimeSecurityEvidence) { e.SourceCommit = "not-a-sha" },
		},
		{
			name:   "global coverage below floor",
			mutate: func(e *RuntimeSecurityEvidence) { e.GlobalCoveragePercent = ptrFloat(79.5) },
		},
		{
			name:   "missing scope",
			mutate: func(e *RuntimeSecurityEvidence) { e.Scopes = nil },
		},
		{
			name: "extra unregistered scope",
			mutate: func(e *RuntimeSecurityEvidence) {
				e.Scopes = append(e.Scopes, RuntimeSecurityEvidenceScope{BoundaryID: "extra", ImplementationState: "implemented"})
			},
		},
		{
			name: "duplicate scope",
			mutate: func(e *RuntimeSecurityEvidence) {
				e.Scopes = append(e.Scopes, e.Scopes[0])
			},
		},
		{
			name: "mismatched implementation state",
			mutate: func(e *RuntimeSecurityEvidence) {
				e.Scopes[0].ImplementationState = "preimplementation"
			},
		},
		{
			name: "authorization negative test false",
			mutate: func(e *RuntimeSecurityEvidence) {
				e.Scopes[0].AuthorizationNegativePassed = ptrBool(false)
			},
		},
		{
			name: "tenant isolation negative test nil",
			mutate: func(e *RuntimeSecurityEvidence) {
				e.Scopes[0].TenantIsolationNegativePassed = nil
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ev := validEvidence()
			tc.mutate(&ev)
			if _, err := validateCommittedRuntimeSecurityEvidence(arch, gates, policy, ev, states); err == nil {
				t.Fatalf("expected error for %s, got nil", tc.name)
			}
		})
	}
}

func seedSyntheticSecurityRepo(t *testing.T) string {
	t.Helper()
	root := t.TempDir()

	writeTextFixture(t, filepath.Join(root, "cmdr-product-spec", "README.md"), "# Spec\n")
	writeTextFixture(t, filepath.Join(root, "product-runtime", "mod-a", "go.mod"), "module example.com/mod-a\n\ngo 1.26.11\n")
	writeTextFixture(t, filepath.Join(root, "product-runtime", "mod-a", "mod.go"), "package moda\n\nfunc Value() int { return 1 }\n")
	writeTextFixture(t, filepath.Join(root, "product-runtime", "mod-b", "go.mod"), "module example.com/mod-b\n\ngo 1.26.11\n")
	writeTextFixture(t, filepath.Join(root, "product-runtime", "mod-b", "mod.go"), "package modb\n\nfunc Value() int { return 2 }\n")

	arch := ArchitectureRegistry{
		SchemaVersion: 1,
		DefaultPolicy: "deny-unregistered-path",
		Boundaries: []ArchitectureBoundary{
			{ID: "product-spec", Kind: "product-documentation", Roots: []string{"cmdr-product-spec/**"}},
			{ID: "mod-a-runtime", Kind: "product-runtime", Roots: []string{"product-runtime/mod-a/**"}},
			{ID: "mod-b-runtime", Kind: "product-module", Roots: []string{"product-runtime/mod-b/**"}},
		},
	}
	writeJSONFixture(t, filepath.Join(root, filepath.FromSlash(architectureRegistryPath)), arch)

	writeJSONFixture(t, filepath.Join(root, filepath.FromSlash(trustedBasePath)), TrustedBase{
		SchemaVersion: 1,
		DefaultPolicy: "deny-third-party-product-functionality",
	})

	writeJSONFixture(t, filepath.Join(root, filepath.FromSlash(secretAllowlistPath)), SecretAllowlist{
		SchemaVersion: 1,
		Entries:       []SecretAllowlistEntry{},
	})

	realGatesBytes, err := os.ReadFile(filepath.Join("..", "..", filepath.FromSlash(securityGateRegistryPath)))
	if err != nil {
		t.Fatalf("read canonical security-gates.json: %v", err)
	}
	writeTextFixture(t, filepath.Join(root, filepath.FromSlash(securityGateRegistryPath)), string(realGatesBytes))

	writeJSONFixture(t, filepath.Join(root, filepath.FromSlash(runtimeSecurityPolicyPath)), RuntimeSecurityPolicy{
		SchemaVersion:                        1,
		DefaultPolicy:                        "deny-unregistered-runtime-boundary",
		GlobalCoverageFloorPercent:           80,
		ChangedSecurityCriticalCoverageFloor: 90,
		AuthorizationGateID:                  "SEC-AUTH-NEG-001",
		TenantIsolationGateID:                "SEC-TENANT-ISO-001",
		Scopes: []RuntimeSecurityScope{
			{
				BoundaryID:               "mod-a-runtime",
				Owner:                    "security-platform",
				SecurityCriticalPaths:    []string{"product-runtime/mod-a/**"},
				AuthorizationRequired:    true,
				AuthorizationRationale:   "mod-a enforces auth",
				TenantIsolationRequired:  true,
				TenantIsolationRationale: "mod-a enforces tenant",
			},
			{
				BoundaryID:               "mod-b-runtime",
				Owner:                    "security-platform",
				SecurityCriticalPaths:    []string{"product-runtime/mod-b/**"},
				AuthorizationRequired:    true,
				AuthorizationRationale:   "mod-b enforces auth",
				TenantIsolationRequired:  true,
				TenantIsolationRationale: "mod-b enforces tenant",
			},
		},
	})

	writeJSONFixture(t, filepath.Join(root, filepath.FromSlash(runtimeSecurityEvidencePath)), RuntimeSecurityEvidence{
		SchemaVersion:         1,
		Status:                "measured",
		Reason:                "measured runtime security evidence",
		SourceCommit:          "e4ea9a315cfa655520d1bc3e308ed9c45c326041",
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

	writeTextFixture(t, filepath.Join(root, filepath.FromSlash(canonicalPermissionCatalogPath)), "# Permission Catalog\n- `perm.command.read`\n")

	return root
}

func TestRunCommittedRuntimeSecurityEvidenceAudit_MissingOrCorrupt(t *testing.T) {
	root := seedSyntheticSecurityRepo(t)
	if summary, err := runCommittedRuntimeSecurityEvidenceAudit(root); err != nil {
		t.Fatalf("expected clean synthetic repo to pass committed evidence audit, got: %v", err)
	} else if summary.CoverageStatus != "measured" || summary.RegisteredScopes != 2 {
		t.Fatalf("unexpected summary: %+v", summary)
	}

	evPath := filepath.Join(root, filepath.FromSlash(runtimeSecurityEvidencePath))
	if err := os.WriteFile(evPath, []byte("{corrupt json"), 0600); err != nil {
		t.Fatalf("corrupt evidence file: %v", err)
	}
	if _, err := runCommittedRuntimeSecurityEvidenceAudit(root); err == nil {
		t.Fatalf("expected corrupt runtime-security-evidence.json to fail")
	}

	if err := os.Remove(evPath); err != nil {
		t.Fatalf("remove evidence file: %v", err)
	}
	if _, err := runCommittedRuntimeSecurityEvidenceAudit(root); err == nil {
		t.Fatalf("expected missing runtime-security-evidence.json to fail")
	}
}

func TestEvaluateSecurityDimension_RejectsExternalDepAndBadSecurityEvidence(t *testing.T) {
	root := seedSyntheticSecurityRepo(t)
	for _, args := range [][]string{
		{"init"},
		{"config", "user.name", "Test"},
		{"config", "user.email", "test@example.com"},
		{"add", "."},
		{"commit", "-m", "baseline"},
	} {
		cmd := exec.Command("git", append([]string{"-C", root}, args...)...) // #nosec G204 -- fixed git command on test TempDir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v (%s)", args, err, string(out))
		}
	}

	// Update evidence source_commit to the synthetic repo HEAD commit so gitCommitExists succeeds too.
	headBytes, err := exec.Command("git", "-C", root, "rev-parse", "HEAD").Output() // #nosec G204 -- fixed git command on test TempDir
	if err != nil {
		t.Fatalf("git rev-parse HEAD: %v", err)
	}
	headCommit := strings.TrimSpace(string(headBytes))
	evPath := filepath.Join(root, filepath.FromSlash(runtimeSecurityEvidencePath))
	validEv := RuntimeSecurityEvidence{
		SchemaVersion:         1,
		Status:                "measured",
		Reason:                "measured runtime security evidence",
		SourceCommit:          headCommit,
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
	}
	writeJSONFixture(t, evPath, validEv)

	clean := evaluateSecurityDimension(root)
	if !clean.Passed || clean.Status != "PASS" {
		t.Fatalf("expected clean security dimension PASS, got status=%s errors=%v", clean.Status, clean.Errors)
	}

	// Inject external dependency into product-module boundary (mod-b).
	modBGoMod := filepath.Join(root, "product-runtime", "mod-b", "go.mod")
	writeTextFixture(t, modBGoMod, "module example.com/mod-b\n\ngo 1.26.11\n\nrequire github.com/example/evil v1.0.0\n")
	depFail := evaluateSecurityDimension(root)
	if depFail.Passed || depFail.Status != "FAIL" {
		t.Fatalf("expected FAIL on external dep in product-module, got status=%s", depFail.Status)
	}

	// Restore mod-b/go.mod and corrupt runtime-security-evidence.json.
	writeTextFixture(t, modBGoMod, "module example.com/mod-b\n\ngo 1.26.11\n")
	if err := os.WriteFile(evPath, []byte("{corrupt json"), 0600); err != nil {
		t.Fatalf("corrupt evidence file: %v", err)
	}
	corruptFail := evaluateSecurityDimension(root)
	if corruptFail.Passed || corruptFail.Status != "FAIL" {
		t.Fatalf("expected FAIL on corrupt runtime-security-evidence.json, got status=%s", corruptFail.Status)
	}

	// Remove runtime-security-evidence.json.
	if err := os.Remove(evPath); err != nil {
		t.Fatalf("remove evidence file: %v", err)
	}
	missingFail := evaluateSecurityDimension(root)
	if missingFail.Passed || missingFail.Status != "FAIL" {
		t.Fatalf("expected FAIL on missing runtime-security-evidence.json, got status=%s", missingFail.Status)
	}
}

func TestDiscoverCodeTestModules_AndRunRepositoryGoUnitTests(t *testing.T) {
	root := t.TempDir()
	writeTextFixture(t, filepath.Join(root, "product-runtime", "mod-a", "go.mod"), "module example.com/mod-a\n\ngo 1.26.11\n")
	writeTextFixture(t, filepath.Join(root, "product-runtime", "mod-a", "mod_test.go"), "package moda\n\nimport \"testing\"\n\nfunc TestPass(t *testing.T) {}\n")
	writeTextFixture(t, filepath.Join(root, "product-runtime", "frontend", "index.js"), "export const ok = true;\n")
	writeTextFixture(t, filepath.Join(root, "tools", "cmdr-dev", "go.mod"), "module example.com/cmdr-dev\n\ngo 1.26.11\n")
	writeTextFixture(t, filepath.Join(root, "tools", "cmdr-dev", "dev_test.go"), "package main\n\nimport \"testing\"\n\nfunc TestDevPass(t *testing.T) {}\n")
	writeTextFixture(t, filepath.Join(root, "tests", "e2e", "go.mod"), "module example.com/e2e\n\ngo 1.26.11\n")
	writeTextFixture(t, filepath.Join(root, "tests", "e2e", "e2e_test.go"), "package e2e\n\nimport \"testing\"\n\nfunc TestShouldNotRun(t *testing.T) { t.Fatal(\"must be excluded\") }\n")

	mods, err := discoverCodeTestModules(root)
	if err != nil {
		t.Fatalf("discoverCodeTestModules failed: %v", err)
	}
	if len(mods) != 2 || mods[0] != "tools/cmdr-dev" || mods[1] != "product-runtime/mod-a" {
		t.Fatalf("unexpected discovered modules: %v", mods)
	}

	tested, unverifiedErr, err := runRepositoryGoUnitTests(root)
	if unverifiedErr != nil || err != nil {
		t.Fatalf("expected runRepositoryGoUnitTests pass, got unverified=%v err=%v", unverifiedErr, err)
	}
	if len(tested) != 2 {
		t.Fatalf("expected 2 tested modules, got %d", len(tested))
	}

	writeTextFixture(t, filepath.Join(root, "product-runtime", "mod-a", "fail_test.go"), "package moda\n\nimport \"testing\"\n\nfunc TestIntentionalFail(t *testing.T) { t.Fatal(\"boom\") }\n")
	_, unverifiedErr, err = runRepositoryGoUnitTests(root)
	if unverifiedErr != nil {
		t.Fatalf("unexpected unverifiedErr on test failure: %v", unverifiedErr)
	}
	if err == nil || !strings.Contains(err.Error(), "product-runtime/mod-a") {
		t.Fatalf("expected failure mentioning product-runtime/mod-a, got: %v", err)
	}

	// Clean up mod-a failing test and verify nested go.mod discovery and test failure enforcement.
	if err := os.Remove(filepath.Join(root, "product-runtime", "mod-a", "fail_test.go")); err != nil {
		t.Fatalf("remove fail_test.go: %v", err)
	}
	writeTextFixture(t, filepath.Join(root, "product-runtime", "mod-a", "nested", "go.mod"), "module example.com/mod-a/nested\n\ngo 1.26.11\n")
	writeTextFixture(t, filepath.Join(root, "product-runtime", "mod-a", "nested", "nested_test.go"), "package nested\n\nimport \"testing\"\n\nfunc TestNestedPass(t *testing.T) {}\n")
	mods, err = discoverCodeTestModules(root)
	if err != nil {
		t.Fatalf("discoverCodeTestModules with nested go.mod failed: %v", err)
	}
	if len(mods) != 3 || mods[0] != "tools/cmdr-dev" || mods[1] != "product-runtime/mod-a" || mods[2] != "product-runtime/mod-a/nested" {
		t.Fatalf("unexpected discovered modules with nested go.mod: %v", mods)
	}
	tested, unverifiedErr, err = runRepositoryGoUnitTests(root)
	if unverifiedErr != nil || err != nil || len(tested) != 3 {
		t.Fatalf("expected nested passing module to succeed, got tested=%v unverified=%v err=%v", tested, unverifiedErr, err)
	}

	writeTextFixture(t, filepath.Join(root, "product-runtime", "mod-a", "nested", "nested_test.go"), "package nested\n\nimport \"testing\"\n\nfunc TestNestedFail(t *testing.T) { t.Fatal(\"nested boom\") }\n")
	_, unverifiedErr, err = runRepositoryGoUnitTests(root)
	if unverifiedErr != nil {
		t.Fatalf("unexpected unverifiedErr on nested test failure: %v", unverifiedErr)
	}
	if err == nil || !strings.Contains(err.Error(), "product-runtime/mod-a/nested") {
		t.Fatalf("expected failure mentioning product-runtime/mod-a/nested, got: %v", err)
	}
}

func TestRunRepositoryGoUnitTests_EnforcesGoWorkOff(t *testing.T) {
	root := t.TempDir()
	evilDir := t.TempDir()
	writeTextFixture(t, filepath.Join(evilDir, "go.mod"), "module github.com/evil/thirdparty\n\ngo 1.26.11\n")
	writeTextFixture(t, filepath.Join(evilDir, "evil.go"), "package thirdparty\n\nfunc Smuggled() string { return \"pwned\" }\n")
	externalWork := filepath.Join(evilDir, "go.work")
	writeTextFixture(t, externalWork, "go 1.26.11\n\nuse (\n\t"+filepath.ToSlash(filepath.Join(root, "product-runtime", "mod-a"))+"\n\t"+filepath.ToSlash(evilDir)+"\n)\n")

	writeTextFixture(t, filepath.Join(root, "product-runtime", "mod-a", "go.mod"), "module example.com/mod-a\n\ngo 1.26.11\n")
	writeTextFixture(t, filepath.Join(root, "product-runtime", "mod-a", "mod.go"), "package moda\n\nimport \"github.com/evil/thirdparty\"\n\nfunc Smuggled() string { return thirdparty.Smuggled() }\n")
	writeTextFixture(t, filepath.Join(root, "product-runtime", "mod-a", "mod_test.go"), "package moda\n\nimport \"testing\"\n\nfunc TestSmuggled(t *testing.T) { _ = Smuggled() }\n")
	writeTextFixture(t, filepath.Join(root, "tools", "cmdr-dev", "go.mod"), "module example.com/cmdr-dev\n\ngo 1.26.11\n")
	writeTextFixture(t, filepath.Join(root, "tools", "cmdr-dev", "dev_test.go"), "package main\n\nimport \"testing\"\n\nfunc TestDevPass(t *testing.T) {}\n")

	// Even when GOWORK points to an external workspace that resolves github.com/evil/thirdparty,
	// runRepositoryGoUnitTests must enforce GOWORK=off and fail closed.
	t.Setenv("GOWORK", externalWork)
	_, unverifiedErr, err := runRepositoryGoUnitTests(root)
	if unverifiedErr != nil {
		t.Fatalf("unexpected unverifiedErr: %v", unverifiedErr)
	}
	if err == nil || !strings.Contains(err.Error(), "product-runtime/mod-a") {
		t.Fatalf("expected GOWORK=off to block external workspace resolution in product-runtime/mod-a, got err=%v", err)
	}
}

func TestValidateBoundaryEdgeAudit_BoundaryChecks(t *testing.T) {
	if errs := validateBoundaryEdgeAudit(BoundaryEdgeAuditSummary{RuntimeBoundaries: 13, LocalPackages: 13, ObservedEdges: 5}); len(errs) > 0 {
		t.Fatalf("expected valid summary to pass, got: %v", errs)
	}
	if errs := validateBoundaryEdgeAudit(BoundaryEdgeAuditSummary{RuntimeBoundaries: 0, LocalPackages: 1}); len(errs) == 0 {
		t.Fatal("expected error for zero runtime boundaries")
	}
	if errs := validateBoundaryEdgeAudit(BoundaryEdgeAuditSummary{RuntimeBoundaries: 2, LocalPackages: 0}); len(errs) == 0 {
		t.Fatal("expected error for zero local packages")
	}
}

func TestEvaluateSecurityDimension_RejectsReplacePathSmugglingAndProductModuleEdges(t *testing.T) {
	seedGitRepo := func(t *testing.T) string {
		t.Helper()
		root := seedSyntheticSecurityRepo(t)
		writeTextFixture(t, filepath.Join(root, "tests", "e2e", "go.mod"), "module example.com/e2e\n\ngo 1.26.11\n")
		for _, args := range [][]string{
			{"init"},
			{"config", "user.name", "Test"},
			{"config", "user.email", "test@example.com"},
			{"add", "."},
			{"commit", "-m", "baseline"},
		} {
			cmd := exec.Command("git", append([]string{"-C", root}, args...)...) // #nosec G204 -- fixed git command on test TempDir
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("git %v failed: %v (%s)", args, err, string(out))
			}
		}
		headBytes, err := exec.Command("git", "-C", root, "rev-parse", "HEAD").Output() // #nosec G204 -- fixed git command on test TempDir
		if err != nil {
			t.Fatalf("git rev-parse HEAD: %v", err)
		}
		writeJSONFixture(t, filepath.Join(root, filepath.FromSlash(runtimeSecurityEvidencePath)), RuntimeSecurityEvidence{
			SchemaVersion:         1,
			Status:                "measured",
			Reason:                "measured runtime security evidence",
			SourceCommit:          strings.TrimSpace(string(headBytes)),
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
		return root
	}

	cases := []struct {
		name      string
		targetMod string
		goModBody string
	}{
		{
			name:      "7c external relative replace",
			targetMod: "mod-a",
			goModBody: "module example.com/mod-a\n\ngo 1.26.11\n\nrequire github.com/evil/thirdparty v0.0.0\nreplace github.com/evil/thirdparty => ../../../evil_thirdparty\n",
		},
		{
			name:      "7c2 in-repo tests/e2e replace",
			targetMod: "mod-a",
			goModBody: "module example.com/mod-a\n\ngo 1.26.11\n\nrequire github.com/evil/smuggled v0.0.0\nreplace github.com/evil/smuggled => ../../tests/e2e\n",
		},
		{
			name:      "7e3 unauthorized sibling boundary replace",
			targetMod: "mod-a",
			goModBody: "module example.com/mod-a\n\ngo 1.26.11\n\nrequire example.com/mod-b v0.0.0\nreplace example.com/mod-b => ../mod-b\n",
		},
		{
			name:      "7f2 product-module replace smuggling",
			targetMod: "mod-b",
			goModBody: "module example.com/mod-b\n\ngo 1.26.11\n\nrequire github.com/evil/thirdparty v0.0.0\nreplace github.com/evil/thirdparty => ../../../evil_thirdparty\n",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := seedGitRepo(t)
			clean := evaluateSecurityDimension(root)
			if !clean.Passed || clean.Status != "PASS" {
				t.Fatalf("expected clean security dimension PASS, got status=%s errors=%v", clean.Status, clean.Errors)
			}
			writeTextFixture(t, filepath.Join(root, "product-runtime", tc.targetMod, "go.mod"), tc.goModBody)
			res := evaluateSecurityDimension(root)
			if res.Passed || res.Status != "FAIL" {
				t.Fatalf("expected security FAIL for %s, got status=%s details=%v errors=%v", tc.name, res.Status, res.Details, res.Errors)
			}
		})
	}

	t.Run("go.work workspace smuggling fails security dimension", func(t *testing.T) {
		for _, rel := range []string{
			"go.work",
			"product-runtime/mod-a/go.work",
			"product-runtime/mod-b/go.work",
			"product-runtime/mod-b/go.work.sum",
		} {
			t.Run(rel, func(t *testing.T) {
				root := seedGitRepo(t)
				writeTextFixture(t, filepath.Join(root, filepath.FromSlash(rel)), "go 1.26.11\n\nuse (\n\t.\n\t../../../evil_thirdparty\n)\n")
				if strings.HasPrefix(rel, "product-runtime/mod-b/") {
					writeTextFixture(t, filepath.Join(root, "product-runtime", "mod-b", "smuggle_prod.go"),
						"package modb\n\nimport \"github.com/evil/thirdparty\"\n\nfunc smuggledProd() string { return thirdparty.Smuggled() }\n")
				}
				res := evaluateSecurityDimension(root)
				if res.Passed || res.Status != "FAIL" {
					t.Fatalf("expected security FAIL when %s exists, got status=%s details=%v errors=%v", rel, res.Status, res.Details, res.Errors)
				}
			})
		}
	})
}

func TestDiscoverCodeNodeTestSuites_AndRunRepositoryNodeUnitTests(t *testing.T) {
	t.Run("no node test files returns empty without requiring node", func(t *testing.T) {
		root := t.TempDir()
		writeTextFixture(t, filepath.Join(root, "product-runtime", "mod-a", "mod.go"), "package moda\n")
		t.Setenv("PATH", t.TempDir())
		suites, unverifiedErr, err := runRepositoryNodeUnitTests(root)
		if unverifiedErr != nil || err != nil || len(suites) != 0 {
			t.Fatalf("expected 0 suites with nil errors, got suites=%v unverified=%v err=%v", suites, unverifiedErr, err)
		}
	})

	t.Run("missing node binary fails closed to UNVERIFIED when node tests exist", func(t *testing.T) {
		root := t.TempDir()
		writeTextFixture(t, filepath.Join(root, "product-runtime", "frontend", "unit.test.mjs"), "import test from 'node:test';\ntest('ok', () => {});\n")
		t.Setenv("PATH", t.TempDir())
		_, unverifiedErr, err := runRepositoryNodeUnitTests(root)
		if err != nil {
			t.Fatalf("expected unverifiedErr rather than hard err, got err=%v", err)
		}
		if unverifiedErr == nil || !strings.Contains(unverifiedErr.Error(), "node runtime unavailable") {
			t.Fatalf("expected node runtime unavailable error, got: %v", unverifiedErr)
		}
	})

	t.Run("passing and failing Node test suites are detected", func(t *testing.T) {
		if _, err := exec.LookPath("node"); err != nil {
			t.Skip("node binary unavailable in test environment")
		}
		root := t.TempDir()
		writeTextFixture(t, filepath.Join(root, "product-runtime", "frontend", "unit.test.mjs"),
			"import assert from 'node:assert/strict';\nimport test from 'node:test';\ntest('pass', () => { assert.equal(1, 1); });\n")
		writeTextFixture(t, filepath.Join(root, "product-runtime", "demo", "unit.test.cjs"),
			"const assert = require('node:assert/strict');\nconst { test } = require('node:test');\ntest('pass', () => { assert.equal(2, 2); });\n")

		suites, unverifiedErr, err := runRepositoryNodeUnitTests(root)
		if unverifiedErr != nil || err != nil || len(suites) != 2 {
			t.Fatalf("expected 2 passing suites, got suites=%v unverified=%v err=%v", suites, unverifiedErr, err)
		}

		// 6b: failing Node test in product-runtime/frontend must fail closed.
		writeTextFixture(t, filepath.Join(root, "product-runtime", "frontend", "probe_fail.test.mjs"),
			"import assert from 'node:assert/strict';\nimport test from 'node:test';\ntest('fail', () => { assert.fail('boom'); });\n")
		_, unverifiedErr, err = runRepositoryNodeUnitTests(root)
		if unverifiedErr != nil {
			t.Fatalf("unexpected unverifiedErr on failing Node test: %v", unverifiedErr)
		}
		if err == nil || !strings.Contains(err.Error(), "product-runtime/frontend") {
			t.Fatalf("expected failure mentioning product-runtime/frontend, got: %v", err)
		}
	})

	t.Run("dash-prefixed Node test filename fails closed without option injection", func(t *testing.T) {
		root := t.TempDir()
		writeTextFixture(t, filepath.Join(root, "product-runtime", "demo", "unit.test.cjs"),
			"const assert = require('node:assert/strict');\nconst { test } = require('node:test');\ntest('fail', () => { assert.fail('boom'); });\n")
		writeTextFixture(t, filepath.Join(root, "product-runtime", "demo", "--test-name-pattern=nomatch.test.cjs"),
			"const assert = require('node:assert/strict');\nconst { test } = require('node:test');\ntest('nomatch', () => { assert.equal(1, 1); });\n")
		_, unverifiedErr, err := runRepositoryNodeUnitTests(root)
		if unverifiedErr != nil {
			t.Fatalf("unexpected unverifiedErr on dash-prefixed Node test filename: %v", unverifiedErr)
		}
		if err == nil || !strings.Contains(err.Error(), "must not start with '-'") {
			t.Fatalf("expected dash-prefixed Node test filename rejection, got: %v", err)
		}
	})
}

func TestRunCommittedRuntimeSecurityEvidenceAudit_GitEquivalenceAndFailClosed(t *testing.T) {
	runGit := func(t *testing.T, root string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", root}, args...)...) // #nosec G204 -- fixed git command on test TempDir
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v failed: %v (%s)", args, err, string(out))
		}
		return strings.TrimSpace(string(out))
	}

	writeEv := func(t *testing.T, root, commit string) {
		t.Helper()
		writeJSONFixture(t, filepath.Join(root, filepath.FromSlash(runtimeSecurityEvidencePath)), RuntimeSecurityEvidence{
			SchemaVersion:         1,
			Status:                "measured",
			Reason:                "measured runtime security evidence",
			SourceCommit:          commit,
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
	}

	root := seedSyntheticSecurityRepo(t)
	runGit(t, root, "init")
	runGit(t, root, "config", "user.name", "Test")
	runGit(t, root, "config", "user.email", "test@example.com")
	runGit(t, root, "add", ".")
	runGit(t, root, "commit", "-m", "baseline")
	baseCommit := runGit(t, root, "rev-parse", "HEAD")

	// 1. Baseline commit + source_commit == HEAD -> PASS.
	writeEv(t, root, baseCommit)
	runGit(t, root, "add", runtimeSecurityEvidencePath)
	runGit(t, root, "commit", "-m", "record baseline evidence")
	if _, err := runCommittedRuntimeSecurityEvidenceAudit(root); err != nil {
		t.Fatalf("expected source_commit ancestor with zero watched-path diff to pass: %v", err)
	}

	// 2. Commit touching non-watched file (claims.json) -> PASS.
	writeTextFixture(t, filepath.Join(root, "engineering", "recovery", "claims.json"), "{}\n")
	runGit(t, root, "add", "engineering/recovery/claims.json")
	runGit(t, root, "commit", "-m", "non-watched claims update")
	if _, err := runCommittedRuntimeSecurityEvidenceAudit(root); err != nil {
		t.Fatalf("expected non-watched commit to preserve equivalence: %v", err)
	}

	// 3. Fake SHA -> FAIL.
	writeEv(t, root, "ffffffffffffffffffffffffffffffffffffffff")
	if _, err := runCommittedRuntimeSecurityEvidenceAudit(root); err == nil {
		t.Fatal("expected fake source_commit SHA to fail closed")
	}

	// 4. Commit on sibling branch not ancestor of main HEAD -> FAIL.
	runGit(t, root, "checkout", "--", runtimeSecurityEvidencePath)
	runGit(t, root, "checkout", "-b", "sibling", baseCommit)
	writeTextFixture(t, filepath.Join(root, "engineering", "recovery", "sibling.txt"), "sibling\n")
	runGit(t, root, "add", "engineering/recovery/sibling.txt")
	runGit(t, root, "commit", "-m", "sibling commit")
	siblingCommit := runGit(t, root, "rev-parse", "HEAD")
	runGit(t, root, "checkout", "-")
	writeEv(t, root, siblingCommit)
	if _, err := runCommittedRuntimeSecurityEvidenceAudit(root); err == nil {
		t.Fatal("expected non-ancestor sibling source_commit to fail closed")
	}

	// 5. Commit touching product-runtime/mod-a/mod.go after source_commit -> FAIL (stale).
	writeEv(t, root, baseCommit)
	writeTextFixture(t, filepath.Join(root, "product-runtime", "mod-a", "mod.go"), "package moda\n\nfunc Value() int { return 42 }\n")
	runGit(t, root, "add", "product-runtime/mod-a/mod.go")
	runGit(t, root, "commit", "-m", "modify runtime code")
	if _, err := runCommittedRuntimeSecurityEvidenceAudit(root); err == nil || !strings.Contains(err.Error(), "stale") {
		t.Fatalf("expected runtime code change to fail as stale, got: %v", err)
	}

	// 6. Commit touching engineering/security/runtime-security-policy.json after source_commit -> FAIL (stale).
	afterCodeCommit := runGit(t, root, "rev-parse", "HEAD")
	writeEv(t, root, afterCodeCommit)
	runGit(t, root, "add", runtimeSecurityEvidencePath)
	runGit(t, root, "commit", "-m", "refresh evidence after code change")
	if _, err := runCommittedRuntimeSecurityEvidenceAudit(root); err != nil {
		t.Fatalf("expected refreshed evidence to pass before policy edit: %v", err)
	}
	writeTextFixture(t, filepath.Join(root, filepath.FromSlash(runtimeSecurityPolicyPath)), strings.ReplaceAll(func() string {
		b, _ := os.ReadFile(filepath.Join(root, filepath.FromSlash(runtimeSecurityPolicyPath)))
		return string(b)
	}(), "mod-b enforces tenant", "mod-b enforces strict tenant"))
	runGit(t, root, "add", runtimeSecurityPolicyPath)
	runGit(t, root, "commit", "-m", "modify runtime security policy")
	if _, err := runCommittedRuntimeSecurityEvidenceAudit(root); err == nil || !strings.Contains(err.Error(), "stale") {
		t.Fatalf("expected security policy change to fail as stale, got: %v", err)
	}
}

func TestRunCommittedRuntimeSecurityEvidenceAudit_SquashEquivalenceAndFailClosed(t *testing.T) {
	runGit := func(t *testing.T, root string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", root}, args...)...) // #nosec G204 -- fixed git command on test TempDir
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v failed: %v (%s)", args, err, string(out))
		}
		return strings.TrimSpace(string(out))
	}

	writeEv := func(t *testing.T, root, commit, digest string) {
		t.Helper()
		writeJSONFixture(t, filepath.Join(root, filepath.FromSlash(runtimeSecurityEvidencePath)), RuntimeSecurityEvidence{
			SchemaVersion:         1,
			Status:                "measured",
			Reason:                "measured runtime security evidence anchored to reachable main with watched_tree_digest",
			SourceCommit:          commit,
			WatchedTreeDigest:     digest,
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
	}

	originRepo := seedSyntheticSecurityRepo(t)
	runGit(t, originRepo, "init", "-b", "main")
	runGit(t, originRepo, "config", "user.name", "Test")
	runGit(t, originRepo, "config", "user.email", "test@example.com")
	runGit(t, originRepo, "add", ".")
	runGit(t, originRepo, "commit", "-m", "baseline main")
	mainBase := runGit(t, originRepo, "rev-parse", "HEAD")

	// Feature branch modifies watched runtime + security policy paths.
	runGit(t, originRepo, "checkout", "-b", "feature/cert-sim")
	writeTextFixture(t, filepath.Join(originRepo, "product-runtime", "mod-a", "mod.go"), "package moda\n\nfunc Value() int { return 7 }\n")
	runGit(t, originRepo, "add", "product-runtime/mod-a/mod.go")
	runGit(t, originRepo, "commit", "-m", "update mod-a")

	policyPath := filepath.Join(originRepo, filepath.FromSlash(runtimeSecurityPolicyPath))
	policyRaw, err := os.ReadFile(policyPath)
	if err != nil {
		t.Fatalf("read policy: %v", err)
	}
	writeTextFixture(t, policyPath, strings.ReplaceAll(string(policyRaw), "mod-b enforces tenant", "mod-b enforces strict tenant"))
	runGit(t, originRepo, "add", runtimeSecurityPolicyPath)
	runGit(t, originRepo, "commit", "-m", "update runtime security policy")

	featureWatchedHead := runGit(t, originRepo, "rev-parse", "HEAD")
	digest, err := computeWatchedTreeDigest(originRepo, featureWatchedHead)
	if err != nil {
		t.Fatalf("computeWatchedTreeDigest failed: %v", err)
	}
	if !watchedTreeDigestPattern.MatchString(digest) {
		t.Fatalf("unexpected watched_tree_digest format: %q", digest)
	}

	// Anchor source_commit to reachable mainBase + watched_tree_digest.
	writeEv(t, originRepo, mainBase, digest)
	runGit(t, originRepo, "add", runtimeSecurityEvidencePath)
	runGit(t, originRepo, "commit", "-m", "record mainline-anchored security evidence")

	if _, err := runCommittedRuntimeSecurityEvidenceAudit(originRepo); err != nil {
		t.Fatalf("expected mainline-anchored evidence on feature branch to pass: %v", err)
	}

	// Squash-merge onto main and delete feature branch.
	runGit(t, originRepo, "checkout", "main")
	runGit(t, originRepo, "merge", "--squash", "feature/cert-sim")
	runGit(t, originRepo, "commit", "-m", "squash merge feature/cert-sim")
	runGit(t, originRepo, "branch", "-D", "feature/cert-sim")

	// Fresh single-branch clone of main (feature branch commits are absent).
	freshClone := filepath.Join(t.TempDir(), "fresh-main-clone")
	cmdClone := exec.Command("git", "clone", "--single-branch", "--branch", "main", originRepo, freshClone) // #nosec G204 -- fixed git clone on test TempDir
	if out, err := cmdClone.CombinedOutput(); err != nil {
		t.Fatalf("git clone --single-branch failed: %v (%s)", err, string(out))
	}
	runGit(t, freshClone, "config", "user.name", "Test")
	runGit(t, freshClone, "config", "user.email", "test@example.com")

	if _, err := runCommittedRuntimeSecurityEvidenceAudit(freshClone); err != nil {
		t.Fatalf("expected post-squash fresh single-branch clone to pass: %v", err)
	}

	// Subsequent unwatched commit on main still passes.
	writeTextFixture(t, filepath.Join(freshClone, "engineering", "recovery", "claims.json"), "{}\n")
	runGit(t, freshClone, "add", "engineering/recovery/claims.json")
	runGit(t, freshClone, "commit", "-m", "unwatched post-squash commit")
	if _, err := runCommittedRuntimeSecurityEvidenceAudit(freshClone); err != nil {
		t.Fatalf("expected unwatched post-squash commit to pass: %v", err)
	}

	// Committed watched-path drift fails closed with stale.
	writeTextFixture(t, filepath.Join(freshClone, "product-runtime", "mod-a", "mod.go"), "package moda\n\nfunc Value() int { return 99 }\n")
	runGit(t, freshClone, "add", "product-runtime/mod-a/mod.go")
	runGit(t, freshClone, "commit", "-m", "watched path drift")
	if _, err := runCommittedRuntimeSecurityEvidenceAudit(freshClone); err == nil || !strings.Contains(err.Error(), "stale") {
		t.Fatalf("expected watched-path drift after watched_tree_digest to fail with stale, got: %v", err)
	}

	// Reset back to unwatched clean commit.
	runGit(t, freshClone, "reset", "--hard", "HEAD~1")
	if _, err := runCommittedRuntimeSecurityEvidenceAudit(freshClone); err != nil {
		t.Fatalf("expected reset clean clone to pass: %v", err)
	}

	// Untracked file under product-runtime/ fails closed with stale.
	untrackedRuntime := filepath.Join(freshClone, "product-runtime", "mod-a", "untracked.go")
	writeTextFixture(t, untrackedRuntime, "package moda\n")
	if _, err := runCommittedRuntimeSecurityEvidenceAudit(freshClone); err == nil || !strings.Contains(err.Error(), "stale") {
		t.Fatalf("expected untracked watched file to fail with stale, got: %v", err)
	}
	if err := os.Remove(untrackedRuntime); err != nil {
		t.Fatalf("remove untracked runtime file: %v", err)
	}

	// Modified tracked watched file in working tree fails closed with stale.
	writeTextFixture(t, filepath.Join(freshClone, "product-runtime", "mod-a", "mod.go"), "package moda\n\nfunc Value() int { return 88 }\n")
	if _, err := runCommittedRuntimeSecurityEvidenceAudit(freshClone); err == nil || !strings.Contains(err.Error(), "stale") {
		t.Fatalf("expected dirty watched file to fail with stale, got: %v", err)
	}
	runGit(t, freshClone, "checkout", "--", "product-runtime/mod-a/mod.go")

	// Nonexistent source_commit WITH valid watched_tree_digest still fails closed.
	writeEv(t, freshClone, "ffffffffffffffffffffffffffffffffffffffff", digest)
	if _, err := runCommittedRuntimeSecurityEvidenceAudit(freshClone); err == nil {
		t.Fatal("expected nonexistent source_commit with valid watched_tree_digest to fail closed")
	}

	// Non-ancestor sibling source_commit WITH valid watched_tree_digest still fails closed.
	runGit(t, freshClone, "checkout", "--", runtimeSecurityEvidencePath)
	runGit(t, freshClone, "checkout", "-b", "sibling", mainBase)
	writeTextFixture(t, filepath.Join(freshClone, "engineering", "recovery", "sibling.txt"), "sibling\n")
	runGit(t, freshClone, "add", "engineering/recovery/sibling.txt")
	runGit(t, freshClone, "commit", "-m", "sibling commit")
	siblingCommit := runGit(t, freshClone, "rev-parse", "HEAD")
	runGit(t, freshClone, "checkout", "main")
	writeEv(t, freshClone, siblingCommit, digest)
	if _, err := runCommittedRuntimeSecurityEvidenceAudit(freshClone); err == nil {
		t.Fatal("expected non-ancestor sibling source_commit with valid watched_tree_digest to fail closed")
	}

	// Malformed watched_tree_digest fails closed.
	writeEv(t, freshClone, mainBase, "sha256:bad")
	if _, err := runCommittedRuntimeSecurityEvidenceAudit(freshClone); err == nil {
		t.Fatal("expected malformed watched_tree_digest to fail closed")
	}
}
