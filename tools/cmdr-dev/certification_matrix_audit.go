package main

import (
	"fmt"
	"math"
	"path/filepath"
	"strings"
)

const (
	certificationObligationsJSONPath = "engineering/implementation/functional-certification-obligations.json"
	certificationMatrixMarkdownPath  = "engineering/implementation/FUNCTIONAL-CERTIFICATION-MATRIX.md"
)

type CertificationAccountingRules struct {
	StrictCompletenessKeepsExternalBlocked bool `json:"strict_completeness_keeps_external_blocked_in_denominator"`
	BoundedPreparationsExcludedFromEngaged bool `json:"bounded_preparations_excluded_from_engaged_totals"`
	BlanketWCAG22AAClaimed                 bool `json:"blanket_wcag_2_2_aa_claimed"`
	Unbounded100PercentConformanceClaimed  bool `json:"unbounded_100_percent_conformance_claimed"`
}

type CertificationProductProgress struct {
	CanonicalCatalogCapabilities           int     `json:"canonical_catalog_capabilities"`
	StartedEngagedCapabilities             int     `json:"started_engaged_capabilities"`
	StartedEngagedPercentOfCatalog         float64 `json:"started_engaged_percent_of_catalog"`
	SeparateBoundedPreparationCapabilities int     `json:"separate_bounded_preparation_capabilities"`
	NotStartedCapabilities                 int     `json:"not_started_capabilities"`
	CapabilitiesWithImplementation         int     `json:"capabilities_with_implementation"`
	CapabilitiesIntegratedProductVerified  int     `json:"capabilities_integrated_product_verified"`
	CapabilitiesIntegrationTestedDomain    int     `json:"capabilities_integration_tested_domain"`
	CapabilitiesVerifiedBounded            int     `json:"capabilities_verified_bounded"`
	CapabilitiesVerifiedDomainBounded      int     `json:"capabilities_verified_domain_bounded"`
	CapabilitiesPartialBounded             int     `json:"capabilities_partial_bounded"`
	CapabilitiesFullyVerifiedUnbounded     int     `json:"capabilities_fully_verified_unbounded"`
	CapabilitiesFormallyLedgered           int     `json:"capabilities_formally_ledgered"`
	CapabilitiesLedgeredSettled            int     `json:"capabilities_ledgered_settled"`
	CapabilitiesLedgeredInFlight           int     `json:"capabilities_ledgered_in_flight"`
	LedgeredPercentOfCatalog               float64 `json:"ledgered_percent_of_catalog"`
	GlobalRuntimeCoveragePercent           float64 `json:"global_runtime_coverage_percent"`
	WorkGraphTotalUnits                    int     `json:"work_graph_total_units"`
	WorkGraphAcceptedUnits                 int     `json:"work_graph_accepted_units"`
}

type CertificationEngagedSummary struct {
	Capabilities                  int            `json:"capabilities"`
	TotalObligations              int            `json:"total_obligations"`
	Complete                      int            `json:"complete"`
	Partial                       int            `json:"partial"`
	Absent                        int            `json:"absent"`
	ExternalBlocked               int            `json:"external_blocked"`
	Unverified                    int            `json:"unverified"`
	StrictCompletenessPercent     float64        `json:"strict_completeness_percent"`
	ActionableObligations         int            `json:"actionable_obligations"`
	ActionableCompletenessPercent float64        `json:"actionable_completeness_percent"`
	Verdicts                      map[string]int `json:"verdicts"`
}

type CertificationPrepSummary struct {
	Capabilities              int      `json:"capabilities"`
	CapabilityIDs             []string `json:"capability_ids"`
	TotalObligations          int      `json:"total_obligations"`
	Complete                  int      `json:"complete"`
	Partial                   int      `json:"partial"`
	Absent                    int      `json:"absent"`
	ExternalBlocked           int      `json:"external_blocked"`
	Unverified                int      `json:"unverified"`
	StrictCompletenessPercent float64  `json:"strict_completeness_percent"`
}

type CertificationDomainRollup struct {
	Domain                        string  `json:"domain"`
	Capabilities                  int     `json:"capabilities"`
	TotalObligations              int     `json:"total_obligations"`
	Complete                      int     `json:"complete"`
	Partial                       int     `json:"partial"`
	Absent                        int     `json:"absent"`
	ExternalBlocked               int     `json:"external_blocked"`
	Unverified                    int     `json:"unverified"`
	StrictCompletenessPercent     float64 `json:"strict_completeness_percent"`
	ActionableObligations         int     `json:"actionable_obligations"`
	ActionableCompletenessPercent float64 `json:"actionable_completeness_percent"`
}

type CertificationCapabilityRow struct {
	Capability                    string   `json:"capability"`
	Domain                        string   `json:"domain"`
	Name                          string   `json:"name"`
	Module                        string   `json:"module"`
	Ledgered                      bool     `json:"ledgered"`
	TotalObligations              int      `json:"total_obligations"`
	Complete                      int      `json:"complete"`
	Partial                       int      `json:"partial"`
	Absent                        int      `json:"absent"`
	ExternalBlocked               int      `json:"external_blocked"`
	Unverified                    int      `json:"unverified"`
	StrictCompletenessPercent     float64  `json:"strict_completeness_percent"`
	ActionableObligations         int      `json:"actionable_obligations"`
	ActionableCompletenessPercent float64  `json:"actionable_completeness_percent"`
	MeasuredModuleCoveragePercent float64  `json:"measured_module_coverage_percent"`
	IntegrationLevel              string   `json:"integration_level"`
	ResidualNonExternalGaps       []string `json:"residual_non_external_gaps"`
	Verdict                       string   `json:"verdict"`
	NextAction                    string   `json:"next_action"`
}

type CertificationObligationRow struct {
	ID          string `json:"id"`
	Cap         string `json:"cap"`
	SpecRef     string `json:"spec_ref"`
	SpecPath    string `json:"spec_path"`
	Summary     string `json:"summary"`
	Status      string `json:"status"`
	Code        string `json:"code"`
	Tests       string `json:"tests"`
	Integration string `json:"integration"`
	Blocker     string `json:"blocker"`
}

type CertificationObligationsDataset struct {
	SchemaVersion                int                          `json:"schema_version"`
	ArtifactKind                 string                       `json:"artifact_kind"`
	CampaignID                   string                       `json:"campaign_id"`
	CertificationLot             string                       `json:"certification_lot"`
	ProductSpecBaseline          string                       `json:"product_spec_baseline"`
	AuditedReferenceBaseline     string                       `json:"audited_reference_baseline"`
	ReconciledMainCommit         string                       `json:"reconciled_main_commit"`
	OverallVerdict               string                       `json:"overall_verdict"`
	AccountingRules              CertificationAccountingRules `json:"accounting_rules"`
	ProductProgress              CertificationProductProgress `json:"product_progress"`
	EngagedSummary               CertificationEngagedSummary  `json:"engaged_summary"`
	BoundedPreparationsSummary   CertificationPrepSummary     `json:"bounded_preparations_summary"`
	Domains                      []CertificationDomainRollup  `json:"domains"`
	CapabilityDashboard          []CertificationCapabilityRow `json:"capability_dashboard"`
	BoundedPreparationsDashboard []CertificationCapabilityRow `json:"bounded_preparations_dashboard"`
	EngagedObligations           []CertificationObligationRow `json:"engaged_obligations"`
	BoundedPreparations          []CertificationObligationRow `json:"bounded_preparations"`
}

type CertificationMatrixAuditSummary struct {
	DatasetPath                 string  `json:"dataset_path"`
	MarkdownPath                string  `json:"markdown_path"`
	EngagedCapabilities         int     `json:"engaged_capabilities"`
	EngagedObligations          int     `json:"engaged_obligations"`
	EngagedComplete             int     `json:"engaged_complete"`
	EngagedPartial              int     `json:"engaged_partial"`
	EngagedAbsent               int     `json:"engaged_absent"`
	EngagedExternalBlocked      int     `json:"engaged_external_blocked"`
	EngagedUnverified           int     `json:"engaged_unverified"`
	StrictCompletenessPercent   float64 `json:"strict_completeness_percent"`
	BoundedPrepCapabilities     int     `json:"bounded_prep_capabilities"`
	BoundedPrepObligations      int     `json:"bounded_prep_obligations"`
	VerifiedSpecPaths           int     `json:"verified_spec_paths"`
	ForbiddenOverclaimsDetected int     `json:"forbidden_overclaims_detected"`
	Status                      string  `json:"status"`
}

var allowedObligationStatuses = map[string]bool{
	"COMPLETE":         true,
	"PARTIAL":          true,
	"ABSENT":           true,
	"EXTERNAL_BLOCKED": true,
	"UNVERIFIED":       true,
}

var forbiddenMatrixOverclaims = []string{
	"100.0%",
	"WCAG 2.2 AA certified",
	"search-and-hunting",
}

func roundTwoDecimals(v float64) float64 {
	return math.Round(v*100) / 100
}

func almostEqualTwoDecimals(a, b float64) bool {
	return math.Abs(roundTwoDecimals(a)-roundTwoDecimals(b)) < 0.005
}

func runCertificationMatrixAudit(root string) (CertificationMatrixAuditSummary, error) {
	summary := CertificationMatrixAuditSummary{
		DatasetPath:  certificationObligationsJSONPath,
		MarkdownPath: certificationMatrixMarkdownPath,
		Status:       "FAIL",
	}

	var doc CertificationObligationsDataset
	datasetFullPath := filepath.Join(root, filepath.FromSlash(certificationObligationsJSONPath))
	if err := decodeStrict(root, datasetFullPath, &doc); err != nil {
		return summary, fmt.Errorf("load certification obligations dataset: %w", err)
	}

	if doc.SchemaVersion != 1 {
		return summary, fmt.Errorf("certification obligations dataset schema_version must be 1, got %d", doc.SchemaVersion)
	}
	if doc.ArtifactKind != "atomic-functional-certification-matrix" {
		return summary, fmt.Errorf("unexpected certification dataset artifact_kind %q", doc.ArtifactKind)
	}
	const canonicalSpecBaseline = "82e630fce3a7f6236e03709116eca6dd0a1acd40"
	if doc.ProductSpecBaseline != canonicalSpecBaseline {
		return summary, fmt.Errorf("product_spec_baseline %q does not match canonical baseline %s", doc.ProductSpecBaseline, canonicalSpecBaseline)
	}
	if !doc.AccountingRules.StrictCompletenessKeepsExternalBlocked ||
		!doc.AccountingRules.BoundedPreparationsExcludedFromEngaged ||
		doc.AccountingRules.BlanketWCAG22AAClaimed ||
		doc.AccountingRules.Unbounded100PercentConformanceClaimed {
		return summary, fmt.Errorf("certification accounting rules violate §85/R-14 honesty invariants")
	}

	if len(doc.EngagedObligations) == 0 {
		return summary, fmt.Errorf("engaged_obligations must not be empty")
	}
	if len(doc.BoundedPreparations) == 0 {
		return summary, fmt.Errorf("bounded_preparations must not be empty")
	}

	seenIDs := make(map[string]bool, len(doc.EngagedObligations)+len(doc.BoundedPreparations))
	verifiedSpecPaths := make(map[string]bool)

	validateObligationRow := func(row CertificationObligationRow, group string) error {
		if strings.TrimSpace(row.ID) == "" {
			return fmt.Errorf("%s contains empty obligation id", group)
		}
		if seenIDs[row.ID] {
			return fmt.Errorf("duplicate obligation id %q", row.ID)
		}
		seenIDs[row.ID] = true

		if strings.TrimSpace(row.Cap) == "" {
			return fmt.Errorf("obligation %s has empty cap", row.ID)
		}
		if !allowedObligationStatuses[row.Status] {
			return fmt.Errorf("obligation %s has invalid status %q", row.ID, row.Status)
		}
		if !strings.HasPrefix(row.SpecPath, "cmdr-product-spec/") {
			return fmt.Errorf("obligation %s spec_path %q must reside under cmdr-product-spec/", row.ID, row.SpecPath)
		}
		if !strings.HasPrefix(row.SpecRef, row.SpecPath) {
			return fmt.Errorf("obligation %s spec_ref %q must start with spec_path %q", row.ID, row.SpecRef, row.SpecPath)
		}
		if !verifiedSpecPaths[row.SpecPath] {
			info, err := statRepoPath(root, row.SpecPath)
			if err != nil || info.IsDir() {
				return fmt.Errorf("obligation %s references non-existent canonical spec file %q", row.ID, row.SpecPath)
			}
			verifiedSpecPaths[row.SpecPath] = true
		}
		if strings.TrimSpace(row.Summary) == "" {
			return fmt.Errorf("obligation %s has empty summary", row.ID)
		}
		return nil
	}

	type counts struct {
		total, complete, partial, absent, blocked, unverified int
	}
	addCount := func(c *counts, status string) {
		c.total++
		switch status {
		case "COMPLETE":
			c.complete++
		case "PARTIAL":
			c.partial++
		case "ABSENT":
			c.absent++
		case "EXTERNAL_BLOCKED":
			c.blocked++
		case "UNVERIFIED":
			c.unverified++
		}
	}

	engagedByCap := map[string]*counts{}
	var engagedTotal counts
	for _, row := range doc.EngagedObligations {
		if err := validateObligationRow(row, "engaged_obligations"); err != nil {
			return summary, err
		}
		if row.Cap == "CAP-INV-112" || row.Cap == "CAP-INV-114" {
			return summary, fmt.Errorf("bounded preparation capability %s must not be counted inside engaged_obligations", row.Cap)
		}
		c := engagedByCap[row.Cap]
		if c == nil {
			c = &counts{}
			engagedByCap[row.Cap] = c
		}
		addCount(c, row.Status)
		addCount(&engagedTotal, row.Status)
	}

	prepByCap := map[string]*counts{}
	var prepTotal counts
	for _, row := range doc.BoundedPreparations {
		if err := validateObligationRow(row, "bounded_preparations"); err != nil {
			return summary, err
		}
		if _, overlap := engagedByCap[row.Cap]; overlap {
			return summary, fmt.Errorf("capability %s overlaps between engaged_obligations and bounded_preparations", row.Cap)
		}
		c := prepByCap[row.Cap]
		if c == nil {
			c = &counts{}
			prepByCap[row.Cap] = c
		}
		addCount(c, row.Status)
		addCount(&prepTotal, row.Status)
	}

	// Verify capability_dashboard against engagedByCap
	if len(doc.CapabilityDashboard) != len(engagedByCap) {
		return summary, fmt.Errorf("capability_dashboard has %d rows, engaged_obligations covers %d capabilities", len(doc.CapabilityDashboard), len(engagedByCap))
	}
	domainAgg := map[string]*counts{}
	domainCapCount := map[string]int{}
	verdictCounts := map[string]int{}
	seenDashCaps := map[string]bool{}
	for _, row := range doc.CapabilityDashboard {
		if seenDashCaps[row.Capability] {
			return summary, fmt.Errorf("duplicate capability %s in capability_dashboard", row.Capability)
		}
		seenDashCaps[row.Capability] = true
		c := engagedByCap[row.Capability]
		if c == nil {
			return summary, fmt.Errorf("capability_dashboard entry %s has no engaged obligations", row.Capability)
		}
		if row.TotalObligations != c.total || row.Complete != c.complete || row.Partial != c.partial ||
			row.Absent != c.absent || row.ExternalBlocked != c.blocked || row.Unverified != c.unverified {
			return summary, fmt.Errorf("capability_dashboard counts for %s do not match atomic rows", row.Capability)
		}
		expectedStrict := roundTwoDecimals((float64(c.complete) / float64(c.total)) * 100.0)
		if !almostEqualTwoDecimals(row.StrictCompletenessPercent, expectedStrict) {
			return summary, fmt.Errorf("capability %s strict_completeness_percent=%.2f != expected %.2f (must keep EXTERNAL_BLOCKED in denominator)", row.Capability, row.StrictCompletenessPercent, expectedStrict)
		}
		actionable := c.total - c.blocked
		if row.ActionableObligations != actionable {
			return summary, fmt.Errorf("capability %s actionable_obligations=%d != expected %d", row.Capability, row.ActionableObligations, actionable)
		}
		if actionable > 0 {
			expectedAct := roundTwoDecimals((float64(c.complete) / float64(actionable)) * 100.0)
			if !almostEqualTwoDecimals(row.ActionableCompletenessPercent, expectedAct) {
				return summary, fmt.Errorf("capability %s actionable_completeness_percent=%.2f != expected %.2f", row.Capability, row.ActionableCompletenessPercent, expectedAct)
			}
		}
		if row.Verdict == "VERIFIED_BOUNDED" && (c.partial > 0 || c.absent > 0 || c.unverified > 0) {
			return summary, fmt.Errorf("capability %s claimed VERIFIED_BOUNDED despite non-zero partial/absent/unverified counts", row.Capability)
		}
		if row.Verdict == "VERIFIED_DOMAIN_BOUNDED" && (c.absent > 0 || c.unverified > 0) {
			return summary, fmt.Errorf("capability %s claimed VERIFIED_DOMAIN_BOUNDED despite absent/unverified obligations", row.Capability)
		}
		if len(row.ResidualNonExternalGaps) != c.partial+c.absent {
			return summary, fmt.Errorf("capability %s residual_non_external_gaps count (%d) != partial+absent (%d)", row.Capability, len(row.ResidualNonExternalGaps), c.partial+c.absent)
		}
		verdictCounts[row.Verdict]++
		da := domainAgg[row.Domain]
		if da == nil {
			da = &counts{}
			domainAgg[row.Domain] = da
		}
		da.total += c.total
		da.complete += c.complete
		da.partial += c.partial
		da.absent += c.absent
		da.blocked += c.blocked
		da.unverified += c.unverified
		domainCapCount[row.Domain]++
	}

	// Verify domain rollups
	if len(doc.Domains) != len(domainAgg) {
		return summary, fmt.Errorf("domains has %d rollups, expected %d", len(doc.Domains), len(domainAgg))
	}
	for _, d := range doc.Domains {
		da := domainAgg[d.Domain]
		if da == nil {
			return summary, fmt.Errorf("unknown domain rollup %q", d.Domain)
		}
		if d.Capabilities != domainCapCount[d.Domain] || d.TotalObligations != da.total ||
			d.Complete != da.complete || d.Partial != da.partial || d.Absent != da.absent ||
			d.ExternalBlocked != da.blocked || d.Unverified != da.unverified {
			return summary, fmt.Errorf("domain rollup %q counts do not match capability_dashboard", d.Domain)
		}
		expectedStrict := roundTwoDecimals((float64(da.complete) / float64(da.total)) * 100.0)
		if !almostEqualTwoDecimals(d.StrictCompletenessPercent, expectedStrict) {
			return summary, fmt.Errorf("domain %q strict_completeness_percent=%.2f != expected %.2f", d.Domain, d.StrictCompletenessPercent, expectedStrict)
		}
	}

	// Verify engaged_summary
	es := doc.EngagedSummary
	if es.Capabilities != len(engagedByCap) || es.TotalObligations != engagedTotal.total ||
		es.Complete != engagedTotal.complete || es.Partial != engagedTotal.partial ||
		es.Absent != engagedTotal.absent || es.ExternalBlocked != engagedTotal.blocked ||
		es.Unverified != engagedTotal.unverified {
		return summary, fmt.Errorf("engaged_summary counts do not match engaged_obligations")
	}
	expectedEngagedStrict := roundTwoDecimals((float64(engagedTotal.complete) / float64(engagedTotal.total)) * 100.0)
	if !almostEqualTwoDecimals(es.StrictCompletenessPercent, expectedEngagedStrict) {
		return summary, fmt.Errorf("engaged_summary strict_completeness_percent=%.2f != expected %.2f", es.StrictCompletenessPercent, expectedEngagedStrict)
	}
	expectedEngagedActionable := engagedTotal.total - engagedTotal.blocked
	if es.ActionableObligations != expectedEngagedActionable {
		return summary, fmt.Errorf("engaged_summary actionable_obligations=%d != expected %d", es.ActionableObligations, expectedEngagedActionable)
	}
	for verdict, count := range verdictCounts {
		if es.Verdicts[verdict] != count {
			return summary, fmt.Errorf("engaged_summary verdict count for %s=%d != expected %d", verdict, es.Verdicts[verdict], count)
		}
	}

	// Verify bounded_preparations_dashboard and summary
	if len(doc.BoundedPreparationsDashboard) != len(prepByCap) {
		return summary, fmt.Errorf("bounded_preparations_dashboard has %d rows, expected %d", len(doc.BoundedPreparationsDashboard), len(prepByCap))
	}
	for _, row := range doc.BoundedPreparationsDashboard {
		c := prepByCap[row.Capability]
		if c == nil {
			return summary, fmt.Errorf("bounded_preparations_dashboard entry %s has no obligations", row.Capability)
		}
		if row.TotalObligations != c.total || row.Complete != c.complete || row.Partial != c.partial ||
			row.Absent != c.absent || row.ExternalBlocked != c.blocked || row.Unverified != c.unverified {
			return summary, fmt.Errorf("bounded_preparations_dashboard counts for %s mismatch", row.Capability)
		}
		if row.Verdict != "BOUNDED_PREPARATION_ONLY" {
			return summary, fmt.Errorf("bounded preparation %s must have verdict BOUNDED_PREPARATION_ONLY, got %q", row.Capability, row.Verdict)
		}
	}
	ps := doc.BoundedPreparationsSummary
	if ps.Capabilities != len(prepByCap) || ps.TotalObligations != prepTotal.total ||
		ps.Complete != prepTotal.complete || ps.Partial != prepTotal.partial ||
		ps.Absent != prepTotal.absent || ps.ExternalBlocked != prepTotal.blocked ||
		ps.Unverified != prepTotal.unverified {
		return summary, fmt.Errorf("bounded_preparations_summary counts do not match bounded_preparations")
	}

	// Verify 7-tier product_progress accounting
	pp := doc.ProductProgress
	if pp.CanonicalCatalogCapabilities != 498 {
		return summary, fmt.Errorf("product_progress canonical_catalog_capabilities=%d != 498", pp.CanonicalCatalogCapabilities)
	}
	if pp.StartedEngagedCapabilities != len(engagedByCap) {
		return summary, fmt.Errorf("product_progress started_engaged_capabilities=%d != %d", pp.StartedEngagedCapabilities, len(engagedByCap))
	}
	if pp.SeparateBoundedPreparationCapabilities != len(prepByCap) {
		return summary, fmt.Errorf("product_progress separate_bounded_preparation_capabilities=%d != %d", pp.SeparateBoundedPreparationCapabilities, len(prepByCap))
	}
	if pp.NotStartedCapabilities != pp.CanonicalCatalogCapabilities-pp.StartedEngagedCapabilities-pp.SeparateBoundedPreparationCapabilities {
		return summary, fmt.Errorf("product_progress not_started_capabilities=%d does not equal 498 - engaged - prep", pp.NotStartedCapabilities)
	}
	if engagedTotal.blocked > 0 && pp.CapabilitiesFullyVerifiedUnbounded != 0 {
		// Every engaged capability currently has >=1 EXTERNAL_BLOCKED obligation
		allBlocked := true
		for _, c := range engagedByCap {
			if c.blocked == 0 {
				allBlocked = false
				break
			}
		}
		if allBlocked {
			return summary, fmt.Errorf("capabilities_fully_verified_unbounded must be 0 when all engaged capabilities have EXTERNAL_BLOCKED obligations")
		}
	}

	// Verify FUNCTIONAL-CERTIFICATION-MATRIX.md matches JSON and contains zero forbidden overclaims
	mdBytes, err := readRepoFile(root, certificationMatrixMarkdownPath)
	if err != nil {
		return summary, fmt.Errorf("read %s: %w", certificationMatrixMarkdownPath, err)
	}
	mdText := string(mdBytes)
	for _, forbidden := range forbiddenMatrixOverclaims {
		if strings.Contains(mdText, forbidden) {
			summary.ForbiddenOverclaimsDetected++
			return summary, fmt.Errorf("%s contains forbidden overclaim/stale path %q", certificationMatrixMarkdownPath, forbidden)
		}
	}
	for id := range seenIDs {
		if !strings.Contains(mdText, "`"+id+"`") {
			return summary, fmt.Errorf("%s is missing atomic obligation row %q", certificationMatrixMarkdownPath, id)
		}
	}
	expectedTotalLine := fmt.Sprintf("| **TOTAL ENGAGED (%d CAPs)** | **%d** | **%d** | **%d** | **%d** | **%d** | **%d** | **%d** | **%.2f%%** |",
		es.Capabilities, es.Capabilities, es.TotalObligations, es.Complete, es.Partial, es.Absent, es.ExternalBlocked, es.Unverified, es.StrictCompletenessPercent)
	if !strings.Contains(mdText, expectedTotalLine) {
		return summary, fmt.Errorf("%s total engaged summary row does not match dataset JSON (%s)", certificationMatrixMarkdownPath, expectedTotalLine)
	}

	summary.EngagedCapabilities = es.Capabilities
	summary.EngagedObligations = es.TotalObligations
	summary.EngagedComplete = es.Complete
	summary.EngagedPartial = es.Partial
	summary.EngagedAbsent = es.Absent
	summary.EngagedExternalBlocked = es.ExternalBlocked
	summary.EngagedUnverified = es.Unverified
	summary.StrictCompletenessPercent = es.StrictCompletenessPercent
	summary.BoundedPrepCapabilities = ps.Capabilities
	summary.BoundedPrepObligations = ps.TotalObligations
	summary.VerifiedSpecPaths = len(verifiedSpecPaths)
	summary.Status = "PASS"
	return summary, nil
}
