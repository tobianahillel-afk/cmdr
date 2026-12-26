package main

import (
	"fmt"
	"math"
	"path"
	"path/filepath"
	"regexp"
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

var (
	certificationCapIDPattern = regexp.MustCompile(`^CAP-[A-Z]+-[0-9]+$`)
	allowedObligationStatuses = map[string]bool{
		"COMPLETE":         true,
		"PARTIAL":          true,
		"ABSENT":           true,
		"EXTERNAL_BLOCKED": true,
		"UNVERIFIED":       true,
	}
	allowedEngagedVerdicts = map[string]bool{
		"VERIFIED_BOUNDED":        true,
		"VERIFIED_DOMAIN_BOUNDED": true,
		"PARTIAL_BOUNDED":         true,
	}
	allowedIntegrationLevels = map[string]bool{
		"IMPLEMENTED_COMPONENT": true,
		"INTEGRATION_TESTED":    true,
		"PRODUCT_WIRED":         true,
		"PRODUCT_VERIFIED":      true,
		"EXTERNAL_BLOCKED":      true,
	}
	forbiddenMatrixOverclaimsLower = []string{
		"100.0%",
		"100.00%",
		"100%",
		"wcag 2.2 aa certified",
		"search-and-hunting",
	}
)

func roundTwoDecimals(v float64) float64 {
	return math.Round(v*100) / 100
}

func almostEqualTwoDecimals(actual, expected float64) bool {
	return math.Abs(actual-roundTwoDecimals(expected)) < 0.0001
}

func checkExactIDSet(got []string, want map[string]bool, label string) error {
	if len(got) != len(want) {
		return fmt.Errorf("%s count (%d) != expected (%d)", label, len(got), len(want))
	}
	seen := make(map[string]bool, len(got))
	for _, id := range got {
		if seen[id] {
			return fmt.Errorf("%s contains duplicate id %q", label, id)
		}
		seen[id] = true
		if !want[id] {
			return fmt.Errorf("%s contains unexpected id %q", label, id)
		}
	}
	return nil
}

func containsForbiddenMatrixText(lowerText string) (string, bool) {
	for _, forbidden := range forbiddenMatrixOverclaimsLower {
		if strings.Contains(lowerText, forbidden) {
			return forbidden, true
		}
	}
	return "", false
}

type certificationMatrixAuditOptions struct {
	checkLedger           bool
	checkSecurityEvidence bool
	checkWorkGraph        bool
}

func runCertificationMatrixAudit(root string) (CertificationMatrixAuditSummary, error) {
	return runCertificationMatrixAuditWithOptions(root, certificationMatrixAuditOptions{
		checkLedger:           true,
		checkSecurityEvidence: true,
		checkWorkGraph:        true,
	})
}

// runCertificationMatrixAuditForTraceability runs the certification matrix audit inside
// MAINLINE_HEALTH_GATE's traceability dimension without reading security-dimension-owned
// runtime-security-evidence.json, preserving orthogonal single-dimension fault isolation.
func runCertificationMatrixAuditForTraceability(root string) (CertificationMatrixAuditSummary, error) {
	return runCertificationMatrixAuditWithOptions(root, certificationMatrixAuditOptions{
		checkLedger:           true,
		checkSecurityEvidence: false,
		checkWorkGraph:        true,
	})
}

func runCertificationMatrixAuditWithOptions(root string, opts certificationMatrixAuditOptions) (CertificationMatrixAuditSummary, error) {
	summary := CertificationMatrixAuditSummary{
		DatasetPath:  certificationObligationsJSONPath,
		MarkdownPath: certificationMatrixMarkdownPath,
		Status:       "FAIL",
	}

	rawJSON, err := readRepoFile(root, certificationObligationsJSONPath)
	if err != nil {
		return summary, fmt.Errorf("read certification obligations dataset: %w", err)
	}
	if forbidden, found := containsForbiddenMatrixText(strings.ToLower(string(rawJSON))); found {
		summary.ForbiddenOverclaimsDetected++
		return summary, fmt.Errorf("%s contains forbidden overclaim/stale path %q", certificationObligationsJSONPath, forbidden)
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

	declaredPrepCaps := map[string]bool{
		"CAP-INV-112": true,
		"CAP-INV-114": true,
	}
	for _, id := range doc.BoundedPreparationsSummary.CapabilityIDs {
		trimmed := strings.TrimSpace(id)
		if trimmed == "" || trimmed != id || !certificationCapIDPattern.MatchString(id) {
			return summary, fmt.Errorf("bounded_preparations_summary.capability_ids contains invalid capability id %q", id)
		}
		declaredPrepCaps[id] = true
	}

	seenIDs := make(map[string]bool, len(doc.EngagedObligations)+len(doc.BoundedPreparations))
	verifiedSpecPaths := make(map[string]bool)

	validateObligationRow := func(row CertificationObligationRow, group string) error {
		if strings.TrimSpace(row.ID) == "" || row.ID != strings.TrimSpace(row.ID) {
			return fmt.Errorf("%s contains empty or whitespace-padded obligation id %q", group, row.ID)
		}
		if seenIDs[row.ID] {
			return fmt.Errorf("duplicate obligation id %q", row.ID)
		}
		seenIDs[row.ID] = true

		if strings.TrimSpace(row.Cap) == "" || row.Cap != strings.TrimSpace(row.Cap) || !certificationCapIDPattern.MatchString(row.Cap) {
			return fmt.Errorf("obligation %s has invalid cap %q", row.ID, row.Cap)
		}
		if !allowedObligationStatuses[row.Status] {
			return fmt.Errorf("obligation %s has invalid status %q", row.ID, row.Status)
		}
		if !allowedIntegrationLevels[row.Integration] {
			return fmt.Errorf("obligation %s has invalid integration level %q", row.ID, row.Integration)
		}
		if strings.Contains(row.SpecPath, "\\") || path.Clean(row.SpecPath) != row.SpecPath || !strings.HasPrefix(row.SpecPath, "cmdr-product-spec/") {
			return fmt.Errorf("obligation %s spec_path %q must be a clean canonical path under cmdr-product-spec/", row.ID, row.SpecPath)
		}
		if row.SpecRef != row.SpecPath && !strings.HasPrefix(row.SpecRef, row.SpecPath+"#") {
			return fmt.Errorf("obligation %s spec_ref %q must equal spec_path or start with spec_path+'#'", row.ID, row.SpecRef)
		}
		if !verifiedSpecPaths[row.SpecPath] {
			info, err := statRepoPath(root, row.SpecPath)
			if err != nil || !info.Mode().IsRegular() {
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
		nonExternalGapIDs                                     map[string]bool
	}
	newCounts := func() *counts {
		return &counts{nonExternalGapIDs: map[string]bool{}}
	}
	addCount := func(c *counts, status, id string) {
		c.total++
		switch status {
		case "COMPLETE":
			c.complete++
		case "PARTIAL":
			c.partial++
			if id != "" {
				c.nonExternalGapIDs[id] = true
			}
		case "ABSENT":
			c.absent++
			if id != "" {
				c.nonExternalGapIDs[id] = true
			}
		case "EXTERNAL_BLOCKED":
			c.blocked++
		case "UNVERIFIED":
			c.unverified++
		}
	}

	engagedByCap := map[string]*counts{}
	engagedTotal := newCounts()
	for _, row := range doc.EngagedObligations {
		if err := validateObligationRow(row, "engaged_obligations"); err != nil {
			return summary, err
		}
		if declaredPrepCaps[row.Cap] {
			return summary, fmt.Errorf("bounded preparation capability %s must not be counted inside engaged_obligations", row.Cap)
		}
		c := engagedByCap[row.Cap]
		if c == nil {
			c = newCounts()
			engagedByCap[row.Cap] = c
		}
		addCount(c, row.Status, row.ID)
		addCount(engagedTotal, row.Status, row.ID)
	}

	prepByCap := map[string]*counts{}
	prepTotal := newCounts()
	for _, row := range doc.BoundedPreparations {
		if err := validateObligationRow(row, "bounded_preparations"); err != nil {
			return summary, err
		}
		if _, overlap := engagedByCap[row.Cap]; overlap {
			return summary, fmt.Errorf("capability %s overlaps between engaged_obligations and bounded_preparations", row.Cap)
		}
		c := prepByCap[row.Cap]
		if c == nil {
			c = newCounts()
			prepByCap[row.Cap] = c
		}
		addCount(c, row.Status, row.ID)
		addCount(prepTotal, row.Status, row.ID)
	}

	// Verify capability_dashboard against engagedByCap
	if len(doc.CapabilityDashboard) != len(engagedByCap) {
		return summary, fmt.Errorf("capability_dashboard has %d rows, engaged_obligations covers %d capabilities", len(doc.CapabilityDashboard), len(engagedByCap))
	}
	domainAgg := map[string]*counts{}
	domainCapCount := map[string]int{}
	verdictCounts := map[string]int{}
	seenDashCaps := map[string]bool{}
	productVerifiedCaps := 0
	integrationTestedCaps := 0
	ledgeredDashboardCaps := map[string]bool{}
	fullyVerifiedUnboundedCaps := 0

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
		expectedAct := 0.0
		if actionable > 0 {
			expectedAct = roundTwoDecimals((float64(c.complete) / float64(actionable)) * 100.0)
		}
		if !almostEqualTwoDecimals(row.ActionableCompletenessPercent, expectedAct) {
			return summary, fmt.Errorf("capability %s actionable_completeness_percent=%.2f != expected %.2f", row.Capability, row.ActionableCompletenessPercent, expectedAct)
		}
		if !allowedIntegrationLevels[row.IntegrationLevel] {
			return summary, fmt.Errorf("capability %s has invalid integration_level %q", row.Capability, row.IntegrationLevel)
		}
		if row.IntegrationLevel == "PRODUCT_VERIFIED" {
			productVerifiedCaps++
		} else if row.IntegrationLevel == "INTEGRATION_TESTED" {
			integrationTestedCaps++
		}
		if row.Ledgered {
			ledgeredDashboardCaps[row.Capability] = true
		}
		if !allowedEngagedVerdicts[row.Verdict] {
			return summary, fmt.Errorf("capability %s has invalid verdict %q", row.Capability, row.Verdict)
		}
		switch row.Verdict {
		case "VERIFIED_BOUNDED":
			if c.complete == 0 || c.partial > 0 || c.absent > 0 || c.unverified > 0 {
				return summary, fmt.Errorf("capability %s claimed VERIFIED_BOUNDED despite invalid counts (complete=%d partial=%d absent=%d unverified=%d)", row.Capability, c.complete, c.partial, c.absent, c.unverified)
			}
		case "VERIFIED_DOMAIN_BOUNDED":
			if c.absent > 0 || c.unverified > 0 || c.partial == 0 {
				return summary, fmt.Errorf("capability %s claimed VERIFIED_DOMAIN_BOUNDED despite invalid counts (partial=%d absent=%d unverified=%d)", row.Capability, c.partial, c.absent, c.unverified)
			}
		case "PARTIAL_BOUNDED":
			if c.unverified > 0 || (c.partial == 0 && c.absent == 0) {
				return summary, fmt.Errorf("capability %s claimed PARTIAL_BOUNDED despite invalid counts (partial=%d absent=%d unverified=%d)", row.Capability, c.partial, c.absent, c.unverified)
			}
		}
		if err := checkExactIDSet(row.ResidualNonExternalGaps, c.nonExternalGapIDs, fmt.Sprintf("capability %s residual_non_external_gaps", row.Capability)); err != nil {
			return summary, err
		}
		if c.total > 0 && c.complete == c.total {
			fullyVerifiedUnboundedCaps++
		}

		verdictCounts[row.Verdict]++
		da := domainAgg[row.Domain]
		if da == nil {
			da = newCounts()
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
	seenDomains := map[string]bool{}
	for _, d := range doc.Domains {
		if seenDomains[d.Domain] {
			return summary, fmt.Errorf("duplicate domain rollup %q", d.Domain)
		}
		seenDomains[d.Domain] = true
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
		expectedDomActionable := da.total - da.blocked
		if d.ActionableObligations != expectedDomActionable {
			return summary, fmt.Errorf("domain %q actionable_obligations=%d != expected %d", d.Domain, d.ActionableObligations, expectedDomActionable)
		}
		expectedDomActPct := 0.0
		if expectedDomActionable > 0 {
			expectedDomActPct = roundTwoDecimals((float64(da.complete) / float64(expectedDomActionable)) * 100.0)
		}
		if !almostEqualTwoDecimals(d.ActionableCompletenessPercent, expectedDomActPct) {
			return summary, fmt.Errorf("domain %q actionable_completeness_percent=%.2f != expected %.2f", d.Domain, d.ActionableCompletenessPercent, expectedDomActPct)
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
	expectedEngagedActPct := 0.0
	if expectedEngagedActionable > 0 {
		expectedEngagedActPct = roundTwoDecimals((float64(engagedTotal.complete) / float64(expectedEngagedActionable)) * 100.0)
	}
	if !almostEqualTwoDecimals(es.ActionableCompletenessPercent, expectedEngagedActPct) {
		return summary, fmt.Errorf("engaged_summary actionable_completeness_percent=%.2f != expected %.2f", es.ActionableCompletenessPercent, expectedEngagedActPct)
	}
	if len(es.Verdicts) != len(verdictCounts) {
		return summary, fmt.Errorf("engaged_summary verdicts map has %d keys, expected %d", len(es.Verdicts), len(verdictCounts))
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
	seenPrepCaps := map[string]bool{}
	prepCapSet := map[string]bool{}
	for capID := range prepByCap {
		prepCapSet[capID] = true
	}
	for _, row := range doc.BoundedPreparationsDashboard {
		if seenPrepCaps[row.Capability] {
			return summary, fmt.Errorf("duplicate capability %s in bounded_preparations_dashboard", row.Capability)
		}
		seenPrepCaps[row.Capability] = true
		c := prepByCap[row.Capability]
		if c == nil {
			return summary, fmt.Errorf("bounded_preparations_dashboard entry %s has no obligations", row.Capability)
		}
		if row.TotalObligations != c.total || row.Complete != c.complete || row.Partial != c.partial ||
			row.Absent != c.absent || row.ExternalBlocked != c.blocked || row.Unverified != c.unverified {
			return summary, fmt.Errorf("bounded_preparations_dashboard counts for %s mismatch", row.Capability)
		}
		expectedPrepStrict := roundTwoDecimals((float64(c.complete) / float64(c.total)) * 100.0)
		if !almostEqualTwoDecimals(row.StrictCompletenessPercent, expectedPrepStrict) {
			return summary, fmt.Errorf("bounded preparation %s strict_completeness_percent=%.2f != expected %.2f", row.Capability, row.StrictCompletenessPercent, expectedPrepStrict)
		}
		prepAct := c.total - c.blocked
		if row.ActionableObligations != prepAct {
			return summary, fmt.Errorf("bounded preparation %s actionable_obligations=%d != expected %d", row.Capability, row.ActionableObligations, prepAct)
		}
		expectedPrepActPct := 0.0
		if prepAct > 0 {
			expectedPrepActPct = roundTwoDecimals((float64(c.complete) / float64(prepAct)) * 100.0)
		}
		if !almostEqualTwoDecimals(row.ActionableCompletenessPercent, expectedPrepActPct) {
			return summary, fmt.Errorf("bounded preparation %s actionable_completeness_percent=%.2f != expected %.2f", row.Capability, row.ActionableCompletenessPercent, expectedPrepActPct)
		}
		if err := checkExactIDSet(row.ResidualNonExternalGaps, c.nonExternalGapIDs, fmt.Sprintf("bounded preparation %s residual_non_external_gaps", row.Capability)); err != nil {
			return summary, err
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
	if err := checkExactIDSet(ps.CapabilityIDs, prepCapSet, "bounded_preparations_summary.capability_ids"); err != nil {
		return summary, err
	}
	expectedPrepSummaryStrict := roundTwoDecimals((float64(prepTotal.complete) / float64(prepTotal.total)) * 100.0)
	if !almostEqualTwoDecimals(ps.StrictCompletenessPercent, expectedPrepSummaryStrict) {
		return summary, fmt.Errorf("bounded_preparations_summary strict_completeness_percent=%.2f != expected %.2f", ps.StrictCompletenessPercent, expectedPrepSummaryStrict)
	}

	// Verify all 19 fields of 7-tier product_progress accounting against dataset, ledger, security evidence, and work graph
	pp := doc.ProductProgress
	if pp.CanonicalCatalogCapabilities != 498 {
		return summary, fmt.Errorf("product_progress canonical_catalog_capabilities=%d != 498", pp.CanonicalCatalogCapabilities)
	}
	if pp.StartedEngagedCapabilities != len(engagedByCap) {
		return summary, fmt.Errorf("product_progress started_engaged_capabilities=%d != %d", pp.StartedEngagedCapabilities, len(engagedByCap))
	}
	if !almostEqualTwoDecimals(pp.StartedEngagedPercentOfCatalog, (float64(len(engagedByCap))/float64(pp.CanonicalCatalogCapabilities))*100.0) {
		return summary, fmt.Errorf("product_progress started_engaged_percent_of_catalog=%.2f mismatches %d/%d", pp.StartedEngagedPercentOfCatalog, len(engagedByCap), pp.CanonicalCatalogCapabilities)
	}
	if pp.SeparateBoundedPreparationCapabilities != len(prepByCap) {
		return summary, fmt.Errorf("product_progress separate_bounded_preparation_capabilities=%d != %d", pp.SeparateBoundedPreparationCapabilities, len(prepByCap))
	}
	if pp.NotStartedCapabilities != pp.CanonicalCatalogCapabilities-pp.StartedEngagedCapabilities-pp.SeparateBoundedPreparationCapabilities {
		return summary, fmt.Errorf("product_progress not_started_capabilities=%d does not equal 498 - engaged - prep", pp.NotStartedCapabilities)
	}
	if pp.CapabilitiesWithImplementation != len(engagedByCap) {
		return summary, fmt.Errorf("product_progress capabilities_with_implementation=%d != %d", pp.CapabilitiesWithImplementation, len(engagedByCap))
	}
	if pp.CapabilitiesIntegratedProductVerified != productVerifiedCaps {
		return summary, fmt.Errorf("product_progress capabilities_integrated_product_verified=%d != %d", pp.CapabilitiesIntegratedProductVerified, productVerifiedCaps)
	}
	if pp.CapabilitiesIntegrationTestedDomain != integrationTestedCaps {
		return summary, fmt.Errorf("product_progress capabilities_integration_tested_domain=%d != %d", pp.CapabilitiesIntegrationTestedDomain, integrationTestedCaps)
	}
	if pp.CapabilitiesVerifiedBounded != verdictCounts["VERIFIED_BOUNDED"] {
		return summary, fmt.Errorf("product_progress capabilities_verified_bounded=%d != %d", pp.CapabilitiesVerifiedBounded, verdictCounts["VERIFIED_BOUNDED"])
	}
	if pp.CapabilitiesVerifiedDomainBounded != verdictCounts["VERIFIED_DOMAIN_BOUNDED"] {
		return summary, fmt.Errorf("product_progress capabilities_verified_domain_bounded=%d != %d", pp.CapabilitiesVerifiedDomainBounded, verdictCounts["VERIFIED_DOMAIN_BOUNDED"])
	}
	if pp.CapabilitiesPartialBounded != verdictCounts["PARTIAL_BOUNDED"] {
		return summary, fmt.Errorf("product_progress capabilities_partial_bounded=%d != %d", pp.CapabilitiesPartialBounded, verdictCounts["PARTIAL_BOUNDED"])
	}
	if pp.CapabilitiesFullyVerifiedUnbounded != fullyVerifiedUnboundedCaps {
		return summary, fmt.Errorf("product_progress capabilities_fully_verified_unbounded=%d != expected %d", pp.CapabilitiesFullyVerifiedUnbounded, fullyVerifiedUnboundedCaps)
	}

	if opts.checkLedger {
		var ledger ImplementationLedger
		if err := decodeStrict(root, filepath.Join(root, filepath.FromSlash(implementationLedgerPath)), &ledger); err != nil {
			return summary, fmt.Errorf("load implementation ledger for product_progress cross-check: %w", err)
		}
		ledgerCapSet := make(map[string]bool, len(ledger.Entries))
		for _, entry := range ledger.Entries {
			ledgerCapSet[entry.Capability] = true
		}
		if len(ledgeredDashboardCaps) != len(ledgerCapSet) {
			return summary, fmt.Errorf("capability_dashboard ledgered count (%d) != ledger.json entries (%d)", len(ledgeredDashboardCaps), len(ledgerCapSet))
		}
		for capID := range ledgerCapSet {
			if !ledgeredDashboardCaps[capID] {
				return summary, fmt.Errorf("ledgered capability %s is not marked ledgered=true in capability_dashboard", capID)
			}
		}
		if pp.CapabilitiesFormallyLedgered != len(ledgerCapSet) {
			return summary, fmt.Errorf("product_progress capabilities_formally_ledgered=%d != ledger.json %d", pp.CapabilitiesFormallyLedgered, len(ledgerCapSet))
		}
	} else if pp.CapabilitiesFormallyLedgered != len(ledgeredDashboardCaps) {
		return summary, fmt.Errorf("product_progress capabilities_formally_ledgered=%d != dashboard ledgered count %d", pp.CapabilitiesFormallyLedgered, len(ledgeredDashboardCaps))
	}
	if pp.CapabilitiesLedgeredInFlight < 0 || pp.CapabilitiesLedgeredSettled < 0 ||
		pp.CapabilitiesLedgeredSettled+pp.CapabilitiesLedgeredInFlight != pp.CapabilitiesFormallyLedgered {
		return summary, fmt.Errorf("product_progress ledgered settled (%d) + in_flight (%d) != formally_ledgered (%d)", pp.CapabilitiesLedgeredSettled, pp.CapabilitiesLedgeredInFlight, pp.CapabilitiesFormallyLedgered)
	}
	if !almostEqualTwoDecimals(pp.LedgeredPercentOfCatalog, (float64(pp.CapabilitiesFormallyLedgered)/float64(pp.CanonicalCatalogCapabilities))*100.0) {
		return summary, fmt.Errorf("product_progress ledgered_percent_of_catalog=%.2f mismatches %d/%d", pp.LedgeredPercentOfCatalog, pp.CapabilitiesFormallyLedgered, pp.CanonicalCatalogCapabilities)
	}

	if pp.GlobalRuntimeCoveragePercent <= 0 || pp.GlobalRuntimeCoveragePercent >= 100.0 {
		return summary, fmt.Errorf("product_progress global_runtime_coverage_percent=%.2f out of valid bounded range (0, 100)", pp.GlobalRuntimeCoveragePercent)
	}
	if opts.checkSecurityEvidence {
		var secEvidence RuntimeSecurityEvidence
		if err := decodeStrict(root, filepath.Join(root, filepath.FromSlash(runtimeSecurityEvidencePath)), &secEvidence); err != nil {
			return summary, fmt.Errorf("load runtime security evidence for product_progress cross-check: %w", err)
		}
		if secEvidence.GlobalCoveragePercent == nil || !almostEqualTwoDecimals(pp.GlobalRuntimeCoveragePercent, *secEvidence.GlobalCoveragePercent) {
			return summary, fmt.Errorf("product_progress global_runtime_coverage_percent=%.2f mismatches runtime-security-evidence.json", pp.GlobalRuntimeCoveragePercent)
		}
	}

	if opts.checkWorkGraph {
		var graph WorkGraph
		if err := decodeStrict(root, filepath.Join(root, filepath.FromSlash(graphPath)), &graph); err != nil {
			return summary, fmt.Errorf("load work graph for product_progress cross-check: %w", err)
		}
		acceptedGraphNodes := 0
		for _, node := range graph.Nodes {
			if node.Status == "ACCEPTED" {
				acceptedGraphNodes++
			}
		}
		if pp.WorkGraphTotalUnits != len(graph.Nodes) {
			return summary, fmt.Errorf("product_progress work_graph_total_units=%d != work/graph.json %d", pp.WorkGraphTotalUnits, len(graph.Nodes))
		}
		if pp.WorkGraphAcceptedUnits != acceptedGraphNodes {
			return summary, fmt.Errorf("product_progress work_graph_accepted_units=%d != work/graph.json %d", pp.WorkGraphAcceptedUnits, acceptedGraphNodes)
		}
	} else if pp.WorkGraphTotalUnits <= 0 || pp.WorkGraphAcceptedUnits < 0 || pp.WorkGraphAcceptedUnits > pp.WorkGraphTotalUnits {
		return summary, fmt.Errorf("product_progress work_graph counts invalid (%d/%d)", pp.WorkGraphAcceptedUnits, pp.WorkGraphTotalUnits)
	}

	// Verify FUNCTIONAL-CERTIFICATION-MATRIX.md matches JSON row-for-row and contains zero forbidden overclaims
	mdBytes, err := readRepoFile(root, certificationMatrixMarkdownPath)
	if err != nil {
		return summary, fmt.Errorf("read %s: %w", certificationMatrixMarkdownPath, err)
	}
	mdText := string(mdBytes)
	if forbidden, found := containsForbiddenMatrixText(strings.ToLower(mdText)); found {
		summary.ForbiddenOverclaimsDetected++
		return summary, fmt.Errorf("%s contains forbidden overclaim/stale path %q", certificationMatrixMarkdownPath, forbidden)
	}

	// Build exact line set of Markdown for full-row verification
	mdLines := make(map[string]bool)
	for _, rawLine := range strings.Split(mdText, "\n") {
		mdLines[strings.TrimRight(rawLine, "\r")] = true
	}

	formatActionableCell := func(complete, actionable int, pct float64) string {
		if actionable > 0 && complete == actionable {
			return fmt.Sprintf("%d/%d (all actionable)", complete, actionable)
		}
		return fmt.Sprintf("%d/%d (%.2f%%)", complete, actionable, pct)
	}

	// 1. Domain rollup rows
	for _, d := range doc.Domains {
		expectedDomainLine := fmt.Sprintf("| %s | %d | %d | %d | %d | %d | %d | %d | **%.2f%%** | %s |",
			d.Domain, d.Capabilities, d.TotalObligations, d.Complete, d.Partial, d.Absent, d.ExternalBlocked, d.Unverified,
			d.StrictCompletenessPercent, formatActionableCell(d.Complete, d.ActionableObligations, d.ActionableCompletenessPercent))
		if !mdLines[expectedDomainLine] {
			return summary, fmt.Errorf("%s domain rollup row for %q does not match dataset JSON", certificationMatrixMarkdownPath, d.Domain)
		}
	}

	// 2. Full TOTAL ENGAGED row (including actionable column)
	expectedTotalLine := fmt.Sprintf("| **TOTAL ENGAGED (%d CAPs)** | **%d** | **%d** | **%d** | **%d** | **%d** | **%d** | **%d** | **%.2f%%** | **%s** |",
		es.Capabilities, es.Capabilities, es.TotalObligations, es.Complete, es.Partial, es.Absent, es.ExternalBlocked, es.Unverified,
		es.StrictCompletenessPercent, formatActionableCell(es.Complete, es.ActionableObligations, es.ActionableCompletenessPercent))
	if !mdLines[expectedTotalLine] {
		return summary, fmt.Errorf("%s total engaged summary row does not match dataset JSON", certificationMatrixMarkdownPath)
	}

	// 3. Separate bounded preparations summary row
	prepActTotal := ps.TotalObligations - ps.ExternalBlocked
	prepActPct := 0.0
	if prepActTotal > 0 {
		prepActPct = roundTwoDecimals((float64(ps.Complete) / float64(prepActTotal)) * 100.0)
	}
	expectedPrepSummaryLine := fmt.Sprintf("| *Separate Bounded Preps (%s — excluded above)* | *%d* | *%d* | *%d* | *%d* | *%d* | *%d* | *%d* | *%.2f%%* | *%s* |",
		strings.Join(ps.CapabilityIDs, ", "), ps.Capabilities, ps.TotalObligations, ps.Complete, ps.Partial, ps.Absent, ps.ExternalBlocked, ps.Unverified,
		ps.StrictCompletenessPercent, formatActionableCell(ps.Complete, prepActTotal, prepActPct))
	if !mdLines[expectedPrepSummaryLine] {
		return summary, fmt.Errorf("%s separate bounded preps summary row does not match dataset JSON", certificationMatrixMarkdownPath)
	}

	// 4. All 35 engaged capability dashboard rows
	for _, s := range doc.CapabilityDashboard {
		gapsTxt := "none"
		if len(s.ResidualNonExternalGaps) > 0 {
			formatted := make([]string, len(s.ResidualNonExternalGaps))
			for i, g := range s.ResidualNonExternalGaps {
				formatted[i] = "`" + g + "`"
			}
			gapsTxt = strings.Join(formatted, ", ")
		}
		expectedCapLine := fmt.Sprintf("| `%s` | %s | %d | %d | %d | %d | %d | %d | %.2f%% | %d/%d | %.1f%% | `%s` | %s | `%s` | %s |",
			s.Capability, s.Domain, s.TotalObligations, s.Complete, s.Partial, s.Absent, s.ExternalBlocked, s.Unverified,
			s.StrictCompletenessPercent, s.Complete, s.ActionableObligations, s.MeasuredModuleCoveragePercent, s.IntegrationLevel, gapsTxt, s.Verdict, s.NextAction)
		if !mdLines[expectedCapLine] {
			return summary, fmt.Errorf("%s capability dashboard row for %s does not match dataset JSON", certificationMatrixMarkdownPath, s.Capability)
		}
	}

	// 5. Both separate bounded preparation dashboard rows
	for _, s := range doc.BoundedPreparationsDashboard {
		expectedPrepRow := fmt.Sprintf("| `%s` | %s | %d | %d | %d | %d | %d | %d | %.2f%% | %s | `%s` | %s |",
			s.Capability, s.Name, s.TotalObligations, s.Complete, s.Partial, s.Absent, s.ExternalBlocked, s.Unverified,
			s.StrictCompletenessPercent, s.Module, s.Verdict, s.NextAction)
		if !mdLines[expectedPrepRow] {
			return summary, fmt.Errorf("%s bounded preparation dashboard row for %s does not match dataset JSON", certificationMatrixMarkdownPath, s.Capability)
		}
	}

	// 6. All 324 engaged + 17 bounded-prep atomic obligation rows (full fields verified)
	checkAtomicMarkdownRow := func(r CertificationObligationRow) error {
		expectedRow := fmt.Sprintf("| `%s` | `%s` | `%s` | %s | `%s` | `%s` | `%s` | `%s` | %s |",
			r.ID, r.Cap, r.SpecRef, r.Summary, r.Status, r.Code, r.Tests, r.Integration, r.Blocker)
		if !mdLines[expectedRow] {
			return fmt.Errorf("%s atomic obligation row for %q does not match dataset JSON", certificationMatrixMarkdownPath, r.ID)
		}
		return nil
	}
	for _, r := range doc.EngagedObligations {
		if err := checkAtomicMarkdownRow(r); err != nil {
			return summary, err
		}
	}
	for _, r := range doc.BoundedPreparations {
		if err := checkAtomicMarkdownRow(r); err != nil {
			return summary, err
		}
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
