package main

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"math"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	certificationObligationsJSONPath = "engineering/implementation/functional-certification-obligations.json"
	certificationMatrixMarkdownPath  = "engineering/implementation/FUNCTIONAL-CERTIFICATION-MATRIX.md"

	BlockerCategoryInternalDependency    = "INTERNAL_DEPENDENCY_PENDING"
	BlockerCategoryProductDecision       = "PRODUCT_DECISION_PENDING"
	BlockerCategoryThirdPartyIntegration = "THIRD_PARTY_INTEGRATION_PENDING"
	BlockerCategoryDeploymentValidation  = "DEPLOYMENT_VALIDATION_PENDING"
)

type CertificationAccountingRules struct {
	StrictCompletenessKeepsBlocked         bool `json:"strict_completeness_keeps_blocked_in_denominator"`
	BoundedPreparationsExcludedFromEngaged bool `json:"bounded_preparations_excluded_from_engaged_totals"`
	BlanketWCAG22AAClaimed                 bool `json:"blanket_wcag_2_2_aa_claimed"`
	Unbounded100PercentConformanceClaimed  bool `json:"unbounded_100_percent_conformance_claimed"`
}

type CertificationBlockerBreakdown struct {
	InternalDependencyPending    int `json:"internal_dependency_pending"`
	ProductDecisionPending       int `json:"product_decision_pending"`
	ThirdPartyIntegrationPending int `json:"third_party_integration_pending"`
	DeploymentValidationPending  int `json:"deployment_validation_pending"`
}

func (b CertificationBlockerBreakdown) Total() int {
	return b.InternalDependencyPending + b.ProductDecisionPending + b.ThirdPartyIntegrationPending + b.DeploymentValidationPending
}

func (b *CertificationBlockerBreakdown) Add(category string) {
	switch category {
	case BlockerCategoryInternalDependency:
		b.InternalDependencyPending++
	case BlockerCategoryProductDecision:
		b.ProductDecisionPending++
	case BlockerCategoryThirdPartyIntegration:
		b.ThirdPartyIntegrationPending++
	case BlockerCategoryDeploymentValidation:
		b.DeploymentValidationPending++
	}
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
	Capabilities                  int                           `json:"capabilities"`
	TotalObligations              int                           `json:"total_obligations"`
	Complete                      int                           `json:"complete"`
	Partial                       int                           `json:"partial"`
	Absent                        int                           `json:"absent"`
	Blocked                       int                           `json:"blocked"`
	Unverified                    int                           `json:"unverified"`
	StrictCompletenessPercent     float64                       `json:"strict_completeness_percent"`
	ActionableObligations         int                           `json:"actionable_obligations"`
	ActionableCompletenessPercent float64                       `json:"actionable_completeness_percent"`
	BlockerBreakdown              CertificationBlockerBreakdown `json:"blocker_breakdown"`
	Verdicts                      map[string]int                `json:"verdicts"`
}

type CertificationPrepSummary struct {
	Capabilities              int                           `json:"capabilities"`
	CapabilityIDs             []string                      `json:"capability_ids"`
	TotalObligations          int                           `json:"total_obligations"`
	Complete                  int                           `json:"complete"`
	Partial                   int                           `json:"partial"`
	Absent                    int                           `json:"absent"`
	Blocked                   int                           `json:"blocked"`
	Unverified                int                           `json:"unverified"`
	StrictCompletenessPercent float64                       `json:"strict_completeness_percent"`
	BlockerBreakdown          CertificationBlockerBreakdown `json:"blocker_breakdown"`
}

type CertificationDomainRollup struct {
	Domain                        string                        `json:"domain"`
	Capabilities                  int                           `json:"capabilities"`
	TotalObligations              int                           `json:"total_obligations"`
	Complete                      int                           `json:"complete"`
	Partial                       int                           `json:"partial"`
	Absent                        int                           `json:"absent"`
	Blocked                       int                           `json:"blocked"`
	Unverified                    int                           `json:"unverified"`
	StrictCompletenessPercent     float64                       `json:"strict_completeness_percent"`
	ActionableObligations         int                           `json:"actionable_obligations"`
	ActionableCompletenessPercent float64                       `json:"actionable_completeness_percent"`
	BlockerBreakdown              CertificationBlockerBreakdown `json:"blocker_breakdown"`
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
	Blocked                       int      `json:"blocked"`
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
	ID                         string   `json:"id"`
	Cap                        string   `json:"cap"`
	SpecRef                    string   `json:"spec_ref"`
	SpecPath                   string   `json:"spec_path"`
	Summary                    string   `json:"summary"`
	Status                     string   `json:"status"`
	Code                       string   `json:"code"`
	Tests                      string   `json:"tests"`
	Integration                string   `json:"integration"`
	Blocker                    string   `json:"blocker"`
	BlockerCategory            string   `json:"blocker_category,omitempty"`
	BlockerOwnerRefs           []string `json:"blocker_owner_refs,omitempty"`
	SecondaryBlockerCategories []string `json:"secondary_blocker_categories,omitempty"`
	VerifiedTestSymbols        []string `json:"verified_test_symbols,omitempty"`
	ExpectedBehavior           string   `json:"expected_behavior,omitempty"`
	AuditedCommit              string   `json:"audited_commit,omitempty"`
	PositiveNegativeVerified   bool     `json:"positive_negative_verified,omitempty"`
}

type CertificationNormativeReview struct {
	AuthorID            string            `json:"author_id"`
	ReviewerID          string            `json:"reviewer_id"`
	ReviewerRole        string            `json:"reviewer_role"`
	ReviewVerdict       string            `json:"review_verdict"`
	ReviewCommit        string            `json:"review_commit"`
	ReviewedObligations int               `json:"reviewed_obligations_count"`
	ReviewedComplete    int               `json:"reviewed_complete_count"`
	SpecFileSHA256      map[string]string `json:"spec_file_sha256"`
}

type CertificationObligationsDataset struct {
	SchemaVersion                int                           `json:"schema_version"`
	ArtifactKind                 string                        `json:"artifact_kind"`
	CampaignID                   string                        `json:"campaign_id"`
	CertificationLot             string                        `json:"certification_lot"`
	ProductSpecBaseline          string                        `json:"product_spec_baseline"`
	AuditedReferenceBaseline     string                        `json:"audited_reference_baseline"`
	ReconciledMainCommit         string                        `json:"reconciled_main_commit"`
	OverallVerdict               string                        `json:"overall_verdict"`
	NormativeReview              *CertificationNormativeReview `json:"normative_review"`
	AccountingRules              CertificationAccountingRules  `json:"accounting_rules"`
	ProductProgress              CertificationProductProgress  `json:"product_progress"`
	EngagedSummary               CertificationEngagedSummary   `json:"engaged_summary"`
	BoundedPreparationsSummary   CertificationPrepSummary      `json:"bounded_preparations_summary"`
	Domains                      []CertificationDomainRollup   `json:"domains"`
	CapabilityDashboard          []CertificationCapabilityRow  `json:"capability_dashboard"`
	BoundedPreparationsDashboard []CertificationCapabilityRow  `json:"bounded_preparations_dashboard"`
	EngagedObligations           []CertificationObligationRow  `json:"engaged_obligations"`
	BoundedPreparations          []CertificationObligationRow  `json:"bounded_preparations"`
}

type CertificationMatrixAuditSummary struct {
	DatasetPath                 string                        `json:"dataset_path"`
	MarkdownPath                string                        `json:"markdown_path"`
	EngagedCapabilities         int                           `json:"engaged_capabilities"`
	EngagedObligations          int                           `json:"engaged_obligations"`
	EngagedComplete             int                           `json:"engaged_complete"`
	EngagedPartial              int                           `json:"engaged_partial"`
	EngagedAbsent               int                           `json:"engaged_absent"`
	EngagedBlocked              int                           `json:"engaged_blocked"`
	EngagedUnverified           int                           `json:"engaged_unverified"`
	StrictCompletenessPercent   float64                       `json:"strict_completeness_percent"`
	EngagedBlockerBreakdown     CertificationBlockerBreakdown `json:"engaged_blocker_breakdown"`
	BoundedPrepCapabilities     int                           `json:"bounded_prep_capabilities"`
	BoundedPrepObligations      int                           `json:"bounded_prep_obligations"`
	BoundedPrepBlockerBreakdown CertificationBlockerBreakdown `json:"bounded_prep_blocker_breakdown"`
	VerifiedSpecPaths           int                           `json:"verified_spec_paths"`
	VerifiedCodeFiles           int                           `json:"verified_code_files"`
	VerifiedTestFiles           int                           `json:"verified_test_files"`
	VerifiedTestSymbols         int                           `json:"verified_test_symbols"`
	CodeTestTreeDigest          string                        `json:"code_test_tree_digest,omitempty"`
	NormativeReviewVerified     bool                          `json:"normative_review_verified"`
	ForbiddenOverclaimsDetected int                           `json:"forbidden_overclaims_detected"`
	Status                      string                        `json:"status"`
}

var (
	certificationCapIDPattern = regexp.MustCompile(`^CAP-[A-Z]+-[0-9]+$`)
	mdObligationRowPattern    = regexp.MustCompile(`^\| ` + "`OBL-[A-Z0-9-]+`" + ` \|`)
	mdCapabilityRowPattern    = regexp.MustCompile(`^\| ` + "`CAP-[A-Z]+-[0-9]+`" + ` \|`)
	allowedObligationStatuses = map[string]bool{
		"COMPLETE":   true,
		"PARTIAL":    true,
		"ABSENT":     true,
		"BLOCKED":    true,
		"UNVERIFIED": true,
	}
	allowedBlockerCategories = map[string]bool{
		BlockerCategoryInternalDependency:    true,
		BlockerCategoryProductDecision:       true,
		BlockerCategoryThirdPartyIntegration: true,
		BlockerCategoryDeploymentValidation:  true,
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
		"BLOCKED":               true,
	}
	forbiddenMatrixOverclaimsLower = []string{
		"100.0%",
		"100.00%",
		"100%",
		"wcag 2.2 aa certified",
		"search-and-hunting",
	}
	disallowedExpectedBehaviorPlaceholders = map[string]bool{
		"todo":     true,
		"tbd":      true,
		"n/a":      true,
		"none":     true,
		"pass":     true,
		"verified": true,
		"complete": true,
		"ok":       true,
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

// expandCitedPaths deterministically expands comma/semicolon-separated repository paths
// supporting single-level brace expansion (e.g. dir/{a,b}_test.go). Rejects wildcards,
// traversal escapes, backslashes, nested/unbalanced braces, and paths outside approved roots.
func expandCitedPaths(raw string) ([]string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || strings.EqualFold(trimmed, "none") {
		return nil, fmt.Errorf("cited path list is empty or none")
	}
	var segments []string
	var cur strings.Builder
	depth := 0
	for i := 0; i < len(trimmed); i++ {
		ch := trimmed[i]
		switch ch {
		case '{':
			if depth > 0 {
				return nil, fmt.Errorf("nested brace expansion is not allowed in %q", raw)
			}
			depth++
			cur.WriteByte(ch)
		case '}':
			if depth == 0 {
				return nil, fmt.Errorf("unbalanced closing brace in %q", raw)
			}
			depth--
			cur.WriteByte(ch)
		case ',', ';':
			if depth == 0 {
				s := strings.TrimSpace(cur.String())
				if s == "" {
					return nil, fmt.Errorf("empty path segment in %q", raw)
				}
				segments = append(segments, s)
				cur.Reset()
			} else {
				cur.WriteByte(ch)
			}
		default:
			cur.WriteByte(ch)
		}
	}
	if depth != 0 {
		return nil, fmt.Errorf("unbalanced opening brace in %q", raw)
	}
	if tail := strings.TrimSpace(cur.String()); tail != "" {
		segments = append(segments, tail)
	} else {
		return nil, fmt.Errorf("trailing separator in %q", raw)
	}

	var expanded []string
	seen := make(map[string]bool)
	addClean := func(candidate string) error {
		c := strings.TrimSpace(candidate)
		if c == "" {
			return fmt.Errorf("empty expanded path in %q", raw)
		}
		if strings.ContainsAny(c, `*?\`) || strings.HasPrefix(c, "/") || strings.Contains(c, "..") {
			return fmt.Errorf("invalid or wildcard path %q in %q", c, raw)
		}
		cleaned := path.Clean(c)
		if cleaned != c {
			return fmt.Errorf("non-canonical path %q in %q", c, raw)
		}
		if !strings.HasPrefix(cleaned, "product-runtime/") && !strings.HasPrefix(cleaned, "tools/cmdr-dev/") {
			return fmt.Errorf("path %q must reside under product-runtime/ or tools/cmdr-dev/", cleaned)
		}
		if !seen[cleaned] {
			seen[cleaned] = true
			expanded = append(expanded, cleaned)
		}
		return nil
	}

	for _, seg := range segments {
		openIdx := strings.IndexByte(seg, '{')
		if openIdx < 0 {
			if err := addClean(seg); err != nil {
				return nil, err
			}
			continue
		}
		closeIdx := strings.IndexByte(seg, '}')
		if closeIdx <= openIdx+1 || strings.IndexByte(seg[closeIdx+1:], '{') >= 0 {
			return nil, fmt.Errorf("malformed brace group in %q", seg)
		}
		prefix := seg[:openIdx]
		suffix := seg[closeIdx+1:]
		items := strings.Split(seg[openIdx+1:closeIdx], ",")
		for _, item := range items {
			it := strings.TrimSpace(item)
			if it == "" {
				return nil, fmt.Errorf("empty brace item in %q", seg)
			}
			if err := addClean(prefix + it + suffix); err != nil {
				return nil, err
			}
		}
	}
	if len(expanded) == 0 {
		return nil, fmt.Errorf("no concrete paths resolved from %q", raw)
	}
	return expanded, nil
}

type testBlockQuality struct {
	nonEmpty          bool
	hasAssertion      bool
	unconditionalSkip bool
}

type parsedGoTestFile struct {
	funcs    map[string]testBlockQuality
	subtests map[string]map[string]testBlockQuality
}

var (
	goTestingAssertMethods = map[string]bool{
		"Error":   true,
		"Errorf":  true,
		"Fail":    true,
		"FailNow": true,
		"Fatal":   true,
		"Fatalf":  true,
	}
	goTestingSkipMethods = map[string]bool{
		"Skip":    true,
		"Skipf":   true,
		"SkipNow": true,
	}
)

func isAnyTestingParamType(expr ast.Expr, testingAliases map[string]bool, dotImported bool) bool {
	if isPointerToTestingType(expr, testingAliases, dotImported, "T") ||
		isPointerToTestingType(expr, testingAliases, dotImported, "B") ||
		isPointerToTestingType(expr, testingAliases, dotImported, "F") {
		return true
	}
	switch x := expr.(type) {
	case *ast.SelectorExpr:
		id, ok := x.X.(*ast.Ident)
		return ok && testingAliases[id.Name] && x.Sel != nil && x.Sel.Name == "TB"
	case *ast.Ident:
		return dotImported && x.Name == "TB"
	default:
		return false
	}
}

func extractTestingParamNames(ft *ast.FuncType, testingAliases map[string]bool, dotImported bool) map[string]bool {
	out := make(map[string]bool)
	if ft == nil || ft.Params == nil {
		return out
	}
	for _, field := range ft.Params.List {
		if !isAnyTestingParamType(field.Type, testingAliases, dotImported) {
			continue
		}
		for _, n := range field.Names {
			if n != nil && n.Name != "" && n.Name != "_" {
				out[n.Name] = true
			}
		}
	}
	return out
}

func extractGoTestingAliases(file *ast.File) (map[string]bool, bool) {
	testingAliases := make(map[string]bool)
	dotImported := false
	for _, imp := range file.Imports {
		if imp == nil || imp.Path == nil {
			continue
		}
		unq, uErr := strconv.Unquote(imp.Path.Value)
		if uErr != nil || unq != "testing" {
			continue
		}
		if imp.Name == nil {
			testingAliases["testing"] = true
		} else if imp.Name.Name == "." {
			dotImported = true
		} else if imp.Name.Name != "_" {
			testingAliases[imp.Name.Name] = true
		}
	}
	return testingAliases, dotImported
}

func evalConstBoolExpr(expr ast.Expr) (bool, bool) {
	switch e := expr.(type) {
	case *ast.ParenExpr:
		return evalConstBoolExpr(e.X)
	case *ast.Ident:
		if e.Name == "true" {
			return true, true
		}
		if e.Name == "false" {
			return false, true
		}
	case *ast.UnaryExpr:
		if e.Op == token.NOT {
			if v, ok := evalConstBoolExpr(e.X); ok {
				return !v, true
			}
		}
	case *ast.BinaryExpr:
		if e.Op == token.LAND || e.Op == token.LOR {
			lv, lok := evalConstBoolExpr(e.X)
			rv, rok := evalConstBoolExpr(e.Y)
			if lok && rok {
				if e.Op == token.LAND {
					return lv && rv, true
				}
				return lv || rv, true
			}
			if e.Op == token.LAND && ((lok && !lv) || (rok && !rv)) {
				return false, true
			}
			if e.Op == token.LOR && ((lok && lv) || (rok && rv)) {
				return true, true
			}
		}
		if e.Op == token.EQL || e.Op == token.NEQ {
			lx, lok := e.X.(*ast.BasicLit)
			rx, rok := e.Y.(*ast.BasicLit)
			if lok && rok && lx.Kind == rx.Kind {
				eq := lx.Value == rx.Value
				if e.Op == token.EQL {
					return eq, true
				}
				return !eq, true
			}
		}
	}
	return false, false
}

func isDirectGoSkipCall(call *ast.CallExpr, activeIdents map[string]bool) bool {
	if call == nil {
		return false
	}
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || sel.Sel == nil || !goTestingSkipMethods[sel.Sel.Name] {
		return false
	}
	recv, ok := sel.X.(*ast.Ident)
	return ok && activeIdents[recv.Name]
}

func stmtHasUnconditionalGoSkip(stmt ast.Stmt, activeIdents map[string]bool) bool {
	switch s := stmt.(type) {
	case *ast.ExprStmt:
		if call, ok := s.X.(*ast.CallExpr); ok && isDirectGoSkipCall(call, activeIdents) {
			return true
		}
	case *ast.DeferStmt:
		if isDirectGoSkipCall(s.Call, activeIdents) {
			return true
		}
	case *ast.BlockStmt:
		for _, inner := range s.List {
			if stmtHasUnconditionalGoSkip(inner, activeIdents) {
				return true
			}
		}
	case *ast.IfStmt:
		if val, isConst := evalConstBoolExpr(s.Cond); isConst {
			if val && s.Body != nil {
				for _, inner := range s.Body.List {
					if stmtHasUnconditionalGoSkip(inner, activeIdents) {
						return true
					}
				}
			} else if !val && s.Else != nil {
				return stmtHasUnconditionalGoSkip(s.Else, activeIdents)
			}
		}
	}
	return false
}

func callPassesActiveIdent(call *ast.CallExpr, activeIdents map[string]bool) bool {
	for _, arg := range call.Args {
		if id, ok := arg.(*ast.Ident); ok && activeIdents[id.Name] {
			return true
		}
	}
	return false
}

func inspectGoTestBlock(
	body *ast.BlockStmt,
	testingAliases map[string]bool,
	dotImported bool,
	activeIdents map[string]bool,
	pkgHelpers map[string]bool,
	pkgAssertMethods map[string]bool,
) testBlockQuality {
	if body == nil || len(body.List) == 0 {
		return testBlockQuality{nonEmpty: false}
	}
	q := testBlockQuality{nonEmpty: true}
	for _, st := range body.List {
		if stmtHasUnconditionalGoSkip(st, activeIdents) {
			q.unconditionalSkip = true
			break
		}
	}

	// Pre-scan reachable statements to find local identifiers actually invoked as functions,
	// so dead/uncalled closures (`_ = func() { t.Fatal(...) }` or unused `fn := func() { ... }`) are never credited (L2 P1-2).
	calledLocalFuncs := make(map[string]bool)
	var collectCalled func(n ast.Node)
	collectCalled = func(n ast.Node) {
		if n == nil {
			return
		}
		switch x := n.(type) {
		case *ast.IfStmt:
			if x.Init != nil {
				collectCalled(x.Init)
			}
			if val, isConst := evalConstBoolExpr(x.Cond); isConst {
				if val {
					collectCalled(x.Body)
				} else if x.Else != nil {
					collectCalled(x.Else)
				}
				return
			}
			collectCalled(x.Cond)
			collectCalled(x.Body)
			if x.Else != nil {
				collectCalled(x.Else)
			}
			return
		case *ast.CallExpr:
			if id, ok := x.Fun.(*ast.Ident); ok {
				calledLocalFuncs[id.Name] = true
			}
			collectCalled(x.Fun)
			for _, arg := range x.Args {
				collectCalled(arg)
			}
			return
		case *ast.AssignStmt:
			for _, rhs := range x.Rhs {
				if _, isFL := rhs.(*ast.FuncLit); isFL {
					continue
				}
				collectCalled(rhs)
			}
			return
		}
		ast.Inspect(n, func(child ast.Node) bool {
			if child == nil || child == n {
				return true
			}
			switch child.(type) {
			case *ast.IfStmt, *ast.CallExpr, *ast.AssignStmt:
				collectCalled(child)
				return false
			}
			return true
		})
	}
	collectCalled(body)

	localIdents := make(map[string]bool, len(activeIdents))
	for k, v := range activeIdents {
		localIdents[k] = v
	}

	var walkNode func(n ast.Node, idents map[string]bool)
	walkFuncLit := func(fl *ast.FuncLit, idents map[string]bool, checkSubtestSkip bool) {
		if fl == nil || fl.Body == nil {
			return
		}
		extra := extractTestingParamNames(fl.Type, testingAliases, dotImported)
		next := idents
		if len(extra) > 0 {
			next = make(map[string]bool, len(idents)+len(extra))
			for k, v := range idents {
				next[k] = v
			}
			for k := range extra {
				next[k] = true
			}
		}
		if checkSubtestSkip {
			subQ := inspectGoTestBlock(fl.Body, testingAliases, dotImported, next, pkgHelpers, pkgAssertMethods)
			if subQ.unconditionalSkip {
				q.unconditionalSkip = true
				return
			}
			if subQ.hasAssertion {
				q.hasAssertion = true
			}
			return
		}
		walkNode(fl.Body, next)
	}

	walkNode = func(n ast.Node, idents map[string]bool) {
		if n == nil {
			return
		}
		switch x := n.(type) {
		case *ast.IfStmt:
			if x.Init != nil {
				walkNode(x.Init, idents)
			}
			if val, isConst := evalConstBoolExpr(x.Cond); isConst {
				if val {
					walkNode(x.Body, idents)
				} else if x.Else != nil {
					walkNode(x.Else, idents)
				}
				return
			}
			walkNode(x.Cond, idents)
			walkNode(x.Body, idents)
			if x.Else != nil {
				walkNode(x.Else, idents)
			}
			return
		case *ast.AssignStmt:
			// Only inspect FuncLit RHS when assigned to a non-blank local variable that is actually called!
			for idx, rhs := range x.Rhs {
				if fl, ok := rhs.(*ast.FuncLit); ok {
					if idx < len(x.Lhs) {
						if lhsID, okID := x.Lhs[idx].(*ast.Ident); okID && lhsID.Name != "_" && calledLocalFuncs[lhsID.Name] {
							walkFuncLit(fl, idents, false)
						}
					}
					continue
				}
				walkNode(rhs, idents)
			}
			return
		case *ast.ValueSpec:
			for idx, rhs := range x.Values {
				if fl, ok := rhs.(*ast.FuncLit); ok {
					if idx < len(x.Names) && x.Names[idx] != nil && x.Names[idx].Name != "_" && calledLocalFuncs[x.Names[idx].Name] {
						walkFuncLit(fl, idents, false)
					}
					continue
				}
				walkNode(rhs, idents)
			}
			return
		case *ast.FuncLit:
			// Bare uncalled FuncLit (not invoked or passed as call arg): do NOT credit assertions!
			return
		case *ast.CallExpr:
			// Check direct t.Run("sub", func(t *testing.T) { ... }) for subtest unconditional skips (L2 P1-1)!
			if sel, ok := x.Fun.(*ast.SelectorExpr); ok && sel.Sel != nil {
				if recv, ok := sel.X.(*ast.Ident); ok && idents[recv.Name] {
					if goTestingAssertMethods[sel.Sel.Name] {
						q.hasAssertion = true
					}
					if sel.Sel.Name == "Run" && len(x.Args) == 2 {
						if fl, ok := x.Args[1].(*ast.FuncLit); ok {
							walkFuncLit(fl, idents, true)
							return
						}
					}
				}
				if pkgAssertMethods[sel.Sel.Name] {
					q.hasAssertion = true
				}
			} else if fnID, ok := x.Fun.(*ast.Ident); ok {
				if pkgHelpers[fnID.Name] && callPassesActiveIdent(x, idents) {
					q.hasAssertion = true
				}
			}
			// Walk immediately-invoked FuncLit (`func() { ... }()`) and FuncLit call arguments!
			if fl, ok := x.Fun.(*ast.FuncLit); ok {
				walkFuncLit(fl, idents, false)
			} else {
				walkNode(x.Fun, idents)
			}
			for _, arg := range x.Args {
				if fl, ok := arg.(*ast.FuncLit); ok {
					walkFuncLit(fl, idents, false)
				} else {
					walkNode(arg, idents)
				}
			}
			return
		}
		ast.Inspect(n, func(child ast.Node) bool {
			if child == nil || child == n {
				return true
			}
			switch child.(type) {
			case *ast.IfStmt, *ast.AssignStmt, *ast.ValueSpec, *ast.FuncLit, *ast.CallExpr:
				walkNode(child, idents)
				return false
			}
			return true
		})
	}
	walkNode(body, localIdents)
	return q
}

// buildDirGoAssertHelpers parses all *_test.go files in a package directory once and computes,
// via bounded fixed-point propagation, which top-level helper functions (taking *testing.T/TB)
// and test harness methods perform genuine testing assertions (rejecting symlinks via resolveRepoPath).
func buildDirGoAssertHelpers(root, dirAbs string) (map[string]bool, map[string]bool) {
	helpers := make(map[string]bool)
	methods := make(map[string]bool)
	relDir, rErr := filepath.Rel(root, dirAbs)
	if rErr != nil {
		return helpers, methods
	}
	cleanDirAbs, cErr := resolveRepoPath(root, filepath.ToSlash(relDir), false)
	if cErr != nil {
		return helpers, methods
	}
	entries, err := os.ReadDir(cleanDirAbs)
	if err != nil {
		return helpers, methods
	}
	type declInfo struct {
		name           string
		isMethod       bool
		body           *ast.BlockStmt
		testingAliases map[string]bool
		dotImported    bool
		activeIdents   map[string]bool
		recvTestingFld map[string]bool // receiver.field names of type *testing.T/TB
	}
	fset := token.NewFileSet()
	structTestingFields := make(map[string]map[string]bool) // typeName -> fieldName -> true
	var parsedFiles []*ast.File
	var fileAliases []map[string]bool
	var fileDot []bool

	for _, e := range entries {
		if e.IsDir() || e.Type()&os.ModeSymlink != 0 || !strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}
		fileRel := filepath.ToSlash(filepath.Join(relDir, e.Name()))
		abs, fErr := resolveRepoPath(root, fileRel, false)
		if fErr != nil {
			continue
		}
		f, pErr := parser.ParseFile(fset, abs, nil, 0)
		if pErr != nil {
			continue
		}
		aliases, dot := extractGoTestingAliases(f)
		if len(aliases) == 0 && !dot {
			continue
		}
		parsedFiles = append(parsedFiles, f)
		fileAliases = append(fileAliases, aliases)
		fileDot = append(fileDot, dot)
		// Discover test harness structs that embed or store *testing.T / testing.TB
		for _, decl := range f.Decls {
			gd, ok := decl.(*ast.GenDecl)
			if !ok {
				continue
			}
			for _, spec := range gd.Specs {
				ts, ok := spec.(*ast.TypeSpec)
				if !ok || ts.Name == nil {
					continue
				}
				st, ok := ts.Type.(*ast.StructType)
				if !ok || st.Fields == nil {
					continue
				}
				for _, fld := range st.Fields.List {
					if !isAnyTestingParamType(fld.Type, aliases, dot) {
						continue
					}
					if structTestingFields[ts.Name.Name] == nil {
						structTestingFields[ts.Name.Name] = make(map[string]bool)
					}
					if len(fld.Names) == 0 {
						// Embedded *testing.T / testing.TB
						structTestingFields[ts.Name.Name]["T"] = true
						structTestingFields[ts.Name.Name]["TB"] = true
					}
					for _, fn := range fld.Names {
						if fn != nil && fn.Name != "" {
							structTestingFields[ts.Name.Name][fn.Name] = true
						}
					}
				}
			}
		}
	}

	var decls []declInfo
	for idx, f := range parsedFiles {
		aliases, dot := fileAliases[idx], fileDot[idx]
		for _, d := range f.Decls {
			fn, ok := d.(*ast.FuncDecl)
			if !ok || fn.Name == nil || fn.Body == nil {
				continue
			}
			active := extractTestingParamNames(fn.Type, aliases, dot)
			isMethod := fn.Recv != nil && len(fn.Recv.List) > 0
			var recvFields map[string]bool
			if isMethod {
				recvTypeName := ""
				switch rt := fn.Recv.List[0].Type.(type) {
				case *ast.StarExpr:
					if id, ok := rt.X.(*ast.Ident); ok {
						recvTypeName = id.Name
					}
				case *ast.Ident:
					recvTypeName = rt.Name
				}
				if flds := structTestingFields[recvTypeName]; len(flds) > 0 {
					recvFields = flds
					if len(fn.Recv.List[0].Names) == 1 && fn.Recv.List[0].Names[0] != nil {
						rName := fn.Recv.List[0].Names[0].Name
						if flds["T"] || flds["TB"] {
							active[rName] = true
						}
					}
				}
			}
			if len(active) == 0 && len(recvFields) == 0 {
				continue
			}
			decls = append(decls, declInfo{
				name:           fn.Name.Name,
				isMethod:       isMethod,
				body:           fn.Body,
				testingAliases: aliases,
				dotImported:    dot,
				activeIdents:   active,
				recvTestingFld: recvFields,
			})
		}
	}

	// Fixed-point propagation (max 8 passes) over package-local test helpers and harness methods
	for pass := 0; pass < 8; pass++ {
		changed := false
		for _, d := range decls {
			if (!d.isMethod && helpers[d.name]) || (d.isMethod && methods[d.name]) {
				continue
			}
			// Also recognize recv.<field>.Fatalf(...) on test harness structs storing *testing.T
			hasDirectFieldAssert := false
			if len(d.recvTestingFld) > 0 {
				ast.Inspect(d.body, func(n ast.Node) bool {
					if hasDirectFieldAssert {
						return false
					}
					call, ok := n.(*ast.CallExpr)
					if !ok {
						return true
					}
					sel, ok := call.Fun.(*ast.SelectorExpr)
					if !ok || sel.Sel == nil || !goTestingAssertMethods[sel.Sel.Name] {
						return true
					}
					if inner, ok := sel.X.(*ast.SelectorExpr); ok && inner.Sel != nil && d.recvTestingFld[inner.Sel.Name] {
						hasDirectFieldAssert = true
						return false
					}
					return true
				})
			}
			q := inspectGoTestBlock(d.body, d.testingAliases, d.dotImported, d.activeIdents, helpers, methods)
			if hasDirectFieldAssert || q.hasAssertion {
				if d.isMethod {
					methods[d.name] = true
				} else {
					helpers[d.name] = true
				}
				changed = true
			}
		}
		if !changed {
			break
		}
	}
	return helpers, methods
}

func goTestingKindForName(name string) (string, bool) {
	if name == "TestMain" {
		return "", false
	}
	for _, spec := range []struct {
		prefix string
		kind   string
	}{
		{"Test", "T"},
		{"Benchmark", "B"},
		{"Fuzz", "F"},
	} {
		if !strings.HasPrefix(name, spec.prefix) {
			continue
		}
		rest := name[len(spec.prefix):]
		if rest != "" {
			r, _ := utf8.DecodeRuneInString(rest)
			if unicode.IsLower(r) {
				return "", false
			}
		}
		return spec.kind, true
	}
	return "", false
}

func isPointerToTestingType(expr ast.Expr, testingAliases map[string]bool, dotImported bool, wantType string) bool {
	star, ok := expr.(*ast.StarExpr)
	if !ok {
		return false
	}
	switch x := star.X.(type) {
	case *ast.SelectorExpr:
		id, ok := x.X.(*ast.Ident)
		return ok && testingAliases[id.Name] && x.Sel != nil && x.Sel.Name == wantType
	case *ast.Ident:
		return dotImported && x.Name == wantType
	default:
		return false
	}
}

func extractSingleTestingParamName(ft *ast.FuncType, testingAliases map[string]bool, dotImported bool, wantType string) (string, bool) {
	if ft == nil || ft.Params == nil {
		return "", false
	}
	if ft.TypeParams != nil && ft.TypeParams.NumFields() > 0 {
		return "", false
	}
	if ft.Results != nil && ft.Results.NumFields() > 0 {
		return "", false
	}
	if len(ft.Params.List) != 1 {
		return "", false
	}
	field := ft.Params.List[0]
	if len(field.Names) > 1 {
		return "", false
	}
	if !isPointerToTestingType(field.Type, testingAliases, dotImported, wantType) {
		return "", false
	}
	if len(field.Names) == 1 {
		return field.Names[0].Name, true
	}
	return "", true
}

func collectGoSubtests(
	body *ast.BlockStmt,
	testingAliases map[string]bool,
	dotImported bool,
	wantType string,
	activeIdents map[string]bool,
	pkgHelpers map[string]bool,
	pkgAssertMethods map[string]bool,
	out map[string]testBlockQuality,
) {
	if body == nil || len(activeIdents) == 0 {
		return
	}
	var walk func(n ast.Node, idents map[string]bool)
	walk = func(n ast.Node, idents map[string]bool) {
		if n == nil {
			return
		}
		if call, ok := n.(*ast.CallExpr); ok && len(call.Args) == 2 {
			if sel, ok := call.Fun.(*ast.SelectorExpr); ok && sel.Sel != nil && sel.Sel.Name == "Run" {
				if recv, ok := sel.X.(*ast.Ident); ok && idents[recv.Name] {
					if lit, ok := call.Args[0].(*ast.BasicLit); ok && lit.Kind == token.STRING {
						validCB := false
						var nestedLit *ast.FuncLit
						var nestedParam string
						var subQuality testBlockQuality
						switch cb := call.Args[1].(type) {
						case *ast.FuncLit:
							if pName, ok := extractSingleTestingParamName(cb.Type, testingAliases, dotImported, wantType); ok {
								validCB = true
								nestedLit = cb
								nestedParam = pName
								subIdents := make(map[string]bool, len(idents)+1)
								for k, v := range idents {
									subIdents[k] = v
								}
								if pName != "" && pName != "_" {
									subIdents[pName] = true
								}
								subQuality = inspectGoTestBlock(cb.Body, testingAliases, dotImported, subIdents, pkgHelpers, pkgAssertMethods)
							}
						case *ast.Ident:
							validCB = true
							subQuality = testBlockQuality{nonEmpty: true, hasAssertion: pkgHelpers[cb.Name]}
						case *ast.SelectorExpr:
							validCB = true
							subQuality = testBlockQuality{nonEmpty: true, hasAssertion: cb.Sel != nil && pkgAssertMethods[cb.Sel.Name]}
						}
						if validCB {
							if unq, err := strconv.Unquote(lit.Value); err == nil && unq != "" {
								out[unq] = subQuality
							}
							if nestedLit != nil && nestedLit.Body != nil {
								nextIdents := make(map[string]bool, len(idents)+1)
								for k, v := range idents {
									nextIdents[k] = v
								}
								if nestedParam != "" && nestedParam != "_" {
									nextIdents[nestedParam] = true
								}
								for _, st := range nestedLit.Body.List {
									walk(st, nextIdents)
								}
								return
							}
						}
					}
				}
			}
		}
		ast.Inspect(n, func(child ast.Node) bool {
			if child == nil || child == n {
				return true
			}
			if call, ok := child.(*ast.CallExpr); ok {
				walk(call, idents)
				return false
			}
			return true
		})
	}
	for _, st := range body.List {
		walk(st, activeIdents)
	}
}

func parseGoTestSymbols(absPath string, src []byte, pkgHelpers, pkgAssertMethods map[string]bool) (*parsedGoTestFile, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, absPath, src, 0)
	if err != nil {
		return nil, fmt.Errorf("parse Go test AST %s: %w", absPath, err)
	}
	testingAliases, dotImported := extractGoTestingAliases(file)
	out := &parsedGoTestFile{
		funcs:    make(map[string]testBlockQuality),
		subtests: make(map[string]map[string]testBlockQuality),
	}
	if len(testingAliases) == 0 && !dotImported {
		return out, nil
	}
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Recv != nil || fn.Name == nil || fn.Body == nil {
			continue
		}
		name := fn.Name.Name
		wantType, validName := goTestingKindForName(name)
		if !validName {
			continue
		}
		paramName, validSig := extractSingleTestingParamName(fn.Type, testingAliases, dotImported, wantType)
		if !validSig {
			continue
		}
		active := make(map[string]bool)
		if paramName != "" && paramName != "_" {
			active[paramName] = true
		}
		q := inspectGoTestBlock(fn.Body, testingAliases, dotImported, active, pkgHelpers, pkgAssertMethods)
		out.funcs[name] = q
		if (wantType == "T" || wantType == "B") && paramName != "" && paramName != "_" {
			subs := make(map[string]testBlockQuality)
			collectGoSubtests(fn.Body, testingAliases, dotImported, wantType, active, pkgHelpers, pkgAssertMethods, subs)
			if len(subs) > 0 {
				out.subtests[name] = subs
			}
		}
	}
	return out, nil
}

type jsTokKind int

const (
	jsTokIdent jsTokKind = iota + 1
	jsTokString
	jsTokPunct
	jsTokOther
)

type jsToken struct {
	kind jsTokKind
	val  string
	line int
}

var jsRegexPrecedingKeywords = map[string]bool{
	"return": true, "case": true, "throw": true, "typeof": true,
	"void": true, "delete": true, "in": true, "of": true,
	"yield": true, "await": true, "else": true, "do": true, "new": true,
}

// tokenizeJS lexes JS/MJS source respecting comments, quoted strings, nested template literals
// (${...} brace stacks), and regex literals (/.../flags with [...] character classes).
func tokenizeJS(src string) []jsToken {
	n := len(src)
	var toks []jsToken
	isIdentStart := func(c byte) bool {
		return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_' || c == '$'
	}
	isIdentPart := func(c byte) bool {
		return isIdentStart(c) || (c >= '0' && c <= '9')
	}
	canPrecedeRegex := func() bool {
		if len(toks) == 0 {
			return true
		}
		last := toks[len(toks)-1]
		if last.kind == jsTokIdent {
			return jsRegexPrecedingKeywords[last.val]
		}
		if last.kind == jsTokPunct {
			switch last.val {
			case "(", "[", "{", ",", ";", ":", "?", "=", "!", "&", "|", "^", "~", "+", "-", "*", "%", "<", ">":
				return true
			}
		}
		return false
	}

	// templateStack tracks open brace depths inside `${ ... }` template interpolations.
	var templateStack []int
	braceDepth := 0
	lineNum := 1
	i := 0
	skipTemplateChunk := func() {
		for i < n {
			if src[i] == '\n' {
				lineNum++
			}
			if src[i] == '\\' && i+1 < n {
				if src[i+1] == '\n' {
					lineNum++
				}
				i += 2
				continue
			}
			if src[i] == '`' {
				i++
				toks = append(toks, jsToken{kind: jsTokOther, val: "`", line: lineNum})
				return
			}
			if src[i] == '$' && i+1 < n && src[i+1] == '{' {
				i += 2
				braceDepth++
				templateStack = append(templateStack, braceDepth)
				toks = append(toks, jsToken{kind: jsTokPunct, val: "{", line: lineNum})
				return
			}
			i++
		}
	}

	for i < n {
		c := src[i]
		if c == '\n' {
			lineNum++
			i++
			continue
		}
		if c == ' ' || c == '\t' || c == '\r' {
			i++
			continue
		}
		if c == '/' && i+1 < n && src[i+1] == '/' {
			i += 2
			for i < n && src[i] != '\n' {
				i++
			}
			continue
		}
		if c == '/' && i+1 < n && src[i+1] == '*' {
			i += 2
			for i+1 < n && !(src[i] == '*' && src[i+1] == '/') {
				if src[i] == '\n' {
					lineNum++
				}
				i++
			}
			if i+1 < n {
				i += 2
			}
			continue
		}
		if c == '/' && canPrecedeRegex() {
			i++
			inClass := false
			for i < n && src[i] != '\n' {
				if src[i] == '\\' && i+1 < n {
					i += 2
					continue
				}
				if src[i] == '[' {
					inClass = true
				} else if src[i] == ']' {
					inClass = false
				} else if src[i] == '/' && !inClass {
					i++
					for i < n && ((src[i] >= 'a' && src[i] <= 'z') || (src[i] >= 'A' && src[i] <= 'Z')) {
						i++
					}
					break
				}
				i++
			}
			toks = append(toks, jsToken{kind: jsTokOther, val: "/re/", line: lineNum})
			continue
		}
		if c == '"' || c == '\'' {
			quote := c
			start := i
			startLine := lineNum
			i++
			for i < n {
				if src[i] == '\n' {
					lineNum++
				}
				if src[i] == '\\' && i+1 < n {
					if src[i+1] == '\n' {
						lineNum++
					}
					i += 2
					continue
				}
				if src[i] == quote {
					raw := src[start : i+1]
					i++
					var val string
					if quote == '"' {
						if unq, err := strconv.Unquote(raw); err == nil {
							val = unq
						}
					} else {
						inner := raw[1 : len(raw)-1]
						inner = strings.ReplaceAll(inner, `\'`, `'`)
						inner = strings.ReplaceAll(inner, `\\`, `\`)
						val = inner
					}
					toks = append(toks, jsToken{kind: jsTokString, val: val, line: startLine})
					break
				}
				i++
			}
			continue
		}
		if c == '`' {
			i++
			skipTemplateChunk()
			continue
		}
		if c == '{' {
			braceDepth++
			toks = append(toks, jsToken{kind: jsTokPunct, val: "{", line: lineNum})
			i++
			continue
		}
		if c == '}' {
			if len(templateStack) > 0 && templateStack[len(templateStack)-1] == braceDepth {
				templateStack = templateStack[:len(templateStack)-1]
				braceDepth--
				toks = append(toks, jsToken{kind: jsTokPunct, val: "}", line: lineNum})
				i++
				skipTemplateChunk()
				continue
			}
			if braceDepth > 0 {
				braceDepth--
			}
			toks = append(toks, jsToken{kind: jsTokPunct, val: "}", line: lineNum})
			i++
			continue
		}
		if isIdentStart(c) {
			start := i
			i++
			for i < n && isIdentPart(src[i]) {
				i++
			}
			toks = append(toks, jsToken{kind: jsTokIdent, val: src[start:i], line: lineNum})
			continue
		}
		if c >= '0' && c <= '9' {
			start := i
			i++
			for i < n && (isIdentPart(src[i]) || src[i] == '.') {
				i++
			}
			toks = append(toks, jsToken{kind: jsTokOther, val: src[start:i], line: lineNum})
			continue
		}
		toks = append(toks, jsToken{kind: jsTokPunct, val: string(c), line: lineNum})
		i++
	}
	return toks
}

// extractNodeTestBindings parses ESM import and CommonJS require declarations from "node:test"
// and returns the exact local identifier names bound to test/it (rejecting shadowed local function decls).
func extractNodeTestBindings(toks []jsToken) map[string]bool {
	bindings := make(map[string]bool)
	n := len(toks)
	for i := 0; i < n; i++ {
		// ESM: import ... from "node:test"
		if toks[i].kind == jsTokIdent && toks[i].val == "import" {
			// Scan forward to `from "node:test"` within this statement
			j := i + 1
			fromIdx := -1
			for j < n {
				if toks[j].kind == jsTokPunct && toks[j].val == ";" {
					break
				}
				if toks[j].kind == jsTokIdent && toks[j].val == "from" && j+1 < n && toks[j+1].kind == jsTokString {
					if toks[j+1].val == "node:test" {
						fromIdx = j
					}
					break
				}
				j++
			}
			if fromIdx < 0 {
				continue
			}
			k := i + 1
			// Optional default import: `import test from "node:test"` or `import test, { ... } from "node:test"`
			if k < fromIdx && toks[k].kind == jsTokIdent {
				bindings[toks[k].val] = true
				k++
				if k < fromIdx && toks[k].kind == jsTokPunct && toks[k].val == "," {
					k++
				}
			}
			// Optional named imports: `{ test, it as myIt }`
			if k < fromIdx && toks[k].kind == jsTokPunct && toks[k].val == "{" {
				k++
				for k < fromIdx && !(toks[k].kind == jsTokPunct && toks[k].val == "}") {
					if toks[k].kind == jsTokIdent {
						exported := toks[k].val
						local := exported
						k++
						if k+1 < fromIdx && toks[k].kind == jsTokIdent && toks[k].val == "as" && toks[k+1].kind == jsTokIdent {
							local = toks[k+1].val
							k += 2
						}
						if exported == "test" || exported == "it" || exported == "default" {
							bindings[local] = true
						}
					} else {
						k++
					}
				}
			}
			i = fromIdx + 1
			continue
		}
		// CommonJS: const/let/var test = require("node:test") or const { test, it: myIt } = require("node:test")
		if toks[i].kind == jsTokIdent && toks[i].val == "require" && i+3 < n &&
			toks[i+1].kind == jsTokPunct && toks[i+1].val == "(" &&
			toks[i+2].kind == jsTokString && toks[i+2].val == "node:test" &&
			toks[i+3].kind == jsTokPunct && toks[i+3].val == ")" {
			if i >= 2 && toks[i-1].kind == jsTokPunct && toks[i-1].val == "=" {
				if toks[i-2].kind == jsTokIdent {
					bindings[toks[i-2].val] = true
				} else if toks[i-2].kind == jsTokPunct && toks[i-2].val == "}" {
					openBrace := i - 3
					for openBrace >= 0 && !(toks[openBrace].kind == jsTokPunct && toks[openBrace].val == "{") {
						openBrace--
					}
					if openBrace >= 0 {
						k := openBrace + 1
						for k < i-2 {
							if toks[k].kind == jsTokIdent {
								exported := toks[k].val
								local := exported
								k++
								if k+1 < i-2 && toks[k].kind == jsTokPunct && toks[k].val == ":" && toks[k+1].kind == jsTokIdent {
									local = toks[k+1].val
									k += 2
								}
								if exported == "test" || exported == "it" || exported == "default" {
									bindings[local] = true
								}
							} else {
								k++
							}
						}
					}
				}
			}
		}
	}
	// Fail-closed against local `function <ident>(` shadowing any imported binding.
	for i := 0; i+2 < n; i++ {
		if toks[i].kind == jsTokIdent && toks[i].val == "function" && toks[i+1].kind == jsTokIdent && toks[i+2].kind == jsTokPunct && toks[i+2].val == "(" {
			delete(bindings, toks[i+1].val)
		}
	}
	return bindings
}

// jsOptionsObjHasSkipOrTodo inspects a `{ ... }` options object literal at toks[openIdx]
// returning (closingIdx, hasSkipOrTodo, ok). Any `skip` or `todo` property whose value is
// anything other than literal `false` is rejected fail-closed.
func jsOptionsObjHasSkipOrTodo(toks []jsToken, openIdx int) (int, bool, bool) {
	if openIdx >= len(toks) || toks[openIdx].kind != jsTokPunct || toks[openIdx].val != "{" {
		return openIdx, false, false
	}
	depth := 0
	for i := openIdx; i < len(toks); i++ {
		if toks[i].kind == jsTokPunct {
			if toks[i].val == "{" {
				depth++
				continue
			}
			if toks[i].val == "}" {
				depth--
				if depth == 0 {
					return i, false, true
				}
				continue
			}
		}
		if depth == 1 && (toks[i].kind == jsTokIdent || toks[i].kind == jsTokString) && (toks[i].val == "skip" || toks[i].val == "todo") {
			prevOK := i > openIdx && toks[i-1].kind == jsTokPunct && (toks[i-1].val == "{" || toks[i-1].val == ",")
			if !prevOK {
				continue
			}
			if i+1 < len(toks) && toks[i+1].kind == jsTokPunct && toks[i+1].val == ":" {
				if i+2 < len(toks) && toks[i+2].kind == jsTokIdent && toks[i+2].val == "false" &&
					i+3 < len(toks) && toks[i+3].kind == jsTokPunct && (toks[i+3].val == "," || toks[i+3].val == "}") {
					continue
				}
				return i, true, true
			}
			if i+1 < len(toks) && toks[i+1].kind == jsTokPunct && (toks[i+1].val == "," || toks[i+1].val == "}") {
				return i, true, true
			}
		}
	}
	return len(toks), true, false
}

// splitJSCallArgs splits the top-level argument token index ranges [start, end) of a call
// whose opening `(` is at toks[openParenIdx]. Returns (args, ok).
func splitJSCallArgs(toks []jsToken, openParenIdx int) ([][2]int, bool) {
	if openParenIdx >= len(toks) || toks[openParenIdx].kind != jsTokPunct || toks[openParenIdx].val != "(" {
		return nil, false
	}
	var args [][2]int
	depthParen, depthBrace, depthBracket := 1, 0, 0
	argStart := openParenIdx + 1
	for i := openParenIdx + 1; i < len(toks); i++ {
		if toks[i].kind == jsTokPunct {
			switch toks[i].val {
			case "(":
				depthParen++
			case ")":
				depthParen--
				if depthParen == 0 && depthBrace == 0 && depthBracket == 0 {
					if i > argStart {
						args = append(args, [2]int{argStart, i})
					}
					return args, true
				}
			case "{":
				depthBrace++
			case "}":
				if depthBrace > 0 {
					depthBrace--
				}
			case "[":
				depthBracket++
			case "]":
				if depthBracket > 0 {
					depthBracket--
				}
			case ",":
				if depthParen == 1 && depthBrace == 0 && depthBracket == 0 {
					if i == argStart {
						return nil, false
					}
					args = append(args, [2]int{argStart, i})
					argStart = i + 1
				}
			}
		}
	}
	return nil, false
}

func isNodeAssertSpecifier(spec string) bool {
	return spec == "node:assert" || spec == "node:assert/strict" || spec == "assert" || spec == "assert/strict"
}

// extractNodeAssertBindings extracts local bindings imported from node:assert / node:assert/strict.
func extractNodeAssertBindings(toks []jsToken) (defaultBindings map[string]bool, namedBindings map[string]bool) {
	defaultBindings = make(map[string]bool)
	namedBindings = make(map[string]bool)
	n := len(toks)
	for i := 0; i < n; i++ {
		if toks[i].kind == jsTokIdent && toks[i].val == "import" {
			j := i + 1
			fromIdx := -1
			for j < n {
				if toks[j].kind == jsTokPunct && toks[j].val == ";" {
					break
				}
				if toks[j].kind == jsTokIdent && toks[j].val == "from" && j+1 < n && toks[j+1].kind == jsTokString {
					if isNodeAssertSpecifier(toks[j+1].val) {
						fromIdx = j
					}
					break
				}
				j++
			}
			if fromIdx < 0 {
				continue
			}
			k := i + 1
			if k+2 < fromIdx && toks[k].kind == jsTokPunct && toks[k].val == "*" &&
				toks[k+1].kind == jsTokIdent && toks[k+1].val == "as" && toks[k+2].kind == jsTokIdent {
				defaultBindings[toks[k+2].val] = true
				i = fromIdx + 1
				continue
			}
			if k < fromIdx && toks[k].kind == jsTokIdent {
				defaultBindings[toks[k].val] = true
				k++
				if k < fromIdx && toks[k].kind == jsTokPunct && toks[k].val == "," {
					k++
				}
			}
			if k < fromIdx && toks[k].kind == jsTokPunct && toks[k].val == "{" {
				k++
				for k < fromIdx && !(toks[k].kind == jsTokPunct && toks[k].val == "}") {
					if toks[k].kind == jsTokIdent {
						exported := toks[k].val
						local := exported
						k++
						if k+1 < fromIdx && toks[k].kind == jsTokIdent && toks[k].val == "as" && toks[k+1].kind == jsTokIdent {
							local = toks[k+1].val
							k += 2
						}
						if exported == "default" {
							defaultBindings[local] = true
						} else {
							namedBindings[local] = true
						}
					} else {
						k++
					}
				}
			}
			i = fromIdx + 1
			continue
		}
		if toks[i].kind == jsTokIdent && toks[i].val == "require" && i+3 < n &&
			toks[i+1].kind == jsTokPunct && toks[i+1].val == "(" &&
			toks[i+2].kind == jsTokString && isNodeAssertSpecifier(toks[i+2].val) &&
			toks[i+3].kind == jsTokPunct && toks[i+3].val == ")" {
			if i >= 2 && toks[i-1].kind == jsTokPunct && toks[i-1].val == "=" {
				if toks[i-2].kind == jsTokIdent {
					defaultBindings[toks[i-2].val] = true
				} else if toks[i-2].kind == jsTokPunct && toks[i-2].val == "}" {
					openBrace := i - 3
					for openBrace >= 0 && !(toks[openBrace].kind == jsTokPunct && toks[openBrace].val == "{") {
						openBrace--
					}
					if openBrace >= 0 {
						k := openBrace + 1
						for k < i-2 {
							if toks[k].kind == jsTokIdent {
								exported := toks[k].val
								local := exported
								k++
								if k+1 < i-2 && toks[k].kind == jsTokPunct && toks[k].val == ":" && toks[k+1].kind == jsTokIdent {
									local = toks[k+1].val
									k += 2
								}
								if exported == "default" {
									defaultBindings[local] = true
								} else {
									namedBindings[local] = true
								}
							} else {
								k++
							}
						}
					}
				}
			}
		}
	}
	for i := 0; i+2 < n; i++ {
		if toks[i].kind == jsTokIdent && toks[i].val == "function" && toks[i+1].kind == jsTokIdent && toks[i+2].kind == jsTokPunct && toks[i+2].val == "(" {
			delete(defaultBindings, toks[i+1].val)
			delete(namedBindings, toks[i+1].val)
		}
	}
	return defaultBindings, namedBindings
}

func evalJSConstBoolCond(toks []jsToken, start, end int) (bool, bool) {
	for start < end && toks[start].kind == jsTokPunct && toks[start].val == "(" &&
		findMatchingJSParen(toks, start, end) == end-1 {
		start++
		end--
	}
	if start >= end {
		return false, false
	}
	if start+1 == end {
		if toks[start].kind == jsTokIdent {
			if toks[start].val == "true" {
				return true, true
			}
			if toks[start].val == "false" {
				return false, true
			}
		}
		if toks[start].kind == jsTokOther && toks[start].val == "0" {
			return false, true
		}
		if toks[start].kind == jsTokOther && toks[start].val == "1" {
			return true, true
		}
	}
	if toks[start].kind == jsTokPunct && toks[start].val == "!" {
		if v, ok := evalJSConstBoolCond(toks, start+1, end); ok {
			return !v, true
		}
	}
	return false, false
}

func skipJSClosureBody(toks []jsToken, i, end int) int {
	// Skip arrow `([params]) => { ... }` or `ident => { ... }` or `function [name](...) { ... }`
	if i < end && toks[i].kind == jsTokIdent && toks[i].val == "async" {
		i++
	}
	if i < end && toks[i].kind == jsTokIdent && toks[i].val == "function" {
		i++
		if i < end && toks[i].kind == jsTokIdent {
			i++
		}
		if i < end && toks[i].kind == jsTokPunct && toks[i].val == "(" {
			cp := findMatchingJSParen(toks, i, end)
			if cp >= 0 && cp+1 < end && toks[cp+1].kind == jsTokPunct && toks[cp+1].val == "{" {
				cb := findMatchingJSBrace(toks, cp+1, end)
				if cb >= 0 {
					return cb + 1
				}
			}
		}
		return -1
	}
	if i < end && toks[i].kind == jsTokPunct && toks[i].val == "(" {
		cp := findMatchingJSParen(toks, i, end)
		if cp >= 0 && cp+2 < end && toks[cp+1].kind == jsTokPunct && toks[cp+1].val == "=" &&
			toks[cp+2].kind == jsTokPunct && toks[cp+2].val == ">" {
			aa := cp + 3
			if aa < end && toks[aa].kind == jsTokPunct && toks[aa].val == "{" {
				cb := findMatchingJSBrace(toks, aa, end)
				if cb >= 0 {
					return cb + 1
				}
			} else if aa < end {
				j := aa
				for j < end && !(toks[j].kind == jsTokPunct && toks[j].val == ";") &&
					(j == aa || toks[j].line == toks[aa].line) {
					j++
				}
				return j
			}
		}
		return -1
	}
	if i < end && toks[i].kind == jsTokIdent && i+2 < end &&
		toks[i+1].kind == jsTokPunct && toks[i+1].val == "=" &&
		toks[i+2].kind == jsTokPunct && toks[i+2].val == ">" {
		aa := i + 3
		if aa < end && toks[aa].kind == jsTokPunct && toks[aa].val == "{" {
			cb := findMatchingJSBrace(toks, aa, end)
			if cb >= 0 {
				return cb + 1
			}
		} else if aa < end {
			j := aa
			for j < end && !(toks[j].kind == jsTokPunct && toks[j].val == ";") &&
				(j == aa || toks[j].line == toks[aa].line) {
				j++
			}
			return j
		}
	}
	return -1
}

func jsIdentCalledInSlice(toks []jsToken, start, end int, name string) bool {
	for i := start; i+1 < end; i++ {
		if toks[i].kind == jsTokIdent && toks[i].val == name &&
			toks[i+1].kind == jsTokPunct && toks[i+1].val == "(" {
			if i > start && toks[i-1].kind == jsTokPunct && toks[i-1].val == "." {
				continue
			}
			if i > start && toks[i-1].kind == jsTokIdent && toks[i-1].val == "function" {
				continue
			}
			return true
		}
	}
	return false
}

func jsTokenSliceHasAssertion(toks []jsToken, start, end int, ctxParam string, defaultAssert, namedAssert, helperFuncs map[string]bool) bool {
	for i := start; i < end; i++ {
		// Skip dead `if (false) { ... }` / `if (!true) { ... }` blocks (L2 P1-2).
		if toks[i].kind == jsTokIdent && toks[i].val == "if" && i+1 < end &&
			toks[i+1].kind == jsTokPunct && toks[i+1].val == "(" {
			cp := findMatchingJSParen(toks, i+1, end)
			if cp > i+1 {
				if val, isConst := evalJSConstBoolCond(toks, i+2, cp); isConst && !val {
					after := cp + 1
					if after < end && toks[after].kind == jsTokPunct && toks[after].val == "{" {
						if cb := findMatchingJSBrace(toks, after, end); cb > after {
							i = cb
							continue
						}
					} else if after < end {
						j := after
						for j < end && !(toks[j].kind == jsTokPunct && toks[j].val == ";") &&
							(j == after || toks[j].line == toks[after].line) {
							j++
						}
						i = j - 1
						continue
					}
				}
			}
		}
		// Skip uncalled local function/arrow declarations (`const f = () => { assert.ok(true); }` where `f(` is never invoked, L2 P1-2).
		if toks[i].kind == jsTokIdent && (toks[i].val == "const" || toks[i].val == "let" || toks[i].val == "var") &&
			i+3 < end && toks[i+1].kind == jsTokIdent && toks[i+2].kind == jsTokPunct && toks[i+2].val == "=" {
			varName := toks[i+1].val
			if nextIdx := skipJSClosureBody(toks, i+3, end); nextIdx > i+3 {
				if !jsIdentCalledInSlice(toks, nextIdx, end, varName) {
					i = nextIdx - 1
					continue
				}
			}
		}
		if toks[i].kind == jsTokIdent && toks[i].val == "function" && i+2 < end && toks[i+1].kind == jsTokIdent &&
			toks[i+2].kind == jsTokPunct && toks[i+2].val == "(" {
			fnName := toks[i+1].val
			if nextIdx := skipJSClosureBody(toks, i, end); nextIdx > i {
				if !jsIdentCalledInSlice(toks, start, i, fnName) && !jsIdentCalledInSlice(toks, nextIdx, end, fnName) {
					i = nextIdx - 1
					continue
				}
			}
		}
		if toks[i].kind != jsTokIdent {
			continue
		}
		if toks[i].val == "throw" {
			return true
		}
		// Skip property names after `.`
		if i > start && toks[i-1].kind == jsTokPunct && toks[i-1].val == "." {
			continue
		}
		if defaultAssert[toks[i].val] {
			if i+1 < end && toks[i+1].kind == jsTokPunct && toks[i+1].val == "(" {
				return true
			}
			if i+3 < end && toks[i+1].kind == jsTokPunct && toks[i+1].val == "." &&
				toks[i+2].kind == jsTokIdent && toks[i+3].kind == jsTokPunct && toks[i+3].val == "(" {
				return true
			}
		}
		if namedAssert[toks[i].val] && i+1 < end && toks[i+1].kind == jsTokPunct && toks[i+1].val == "(" {
			return true
		}
		if ctxParam != "" && toks[i].val == ctxParam && i+3 < end &&
			toks[i+1].kind == jsTokPunct && toks[i+1].val == "." &&
			toks[i+2].kind == jsTokIdent && toks[i+2].val == "assert" {
			// Require an actual invocation `t.assert(...)` or `t.assert.<method>(...)`, never bare property access (Codex P2).
			if toks[i+3].kind == jsTokPunct && toks[i+3].val == "(" {
				return true
			}
			if i+5 < end && toks[i+3].kind == jsTokPunct && toks[i+3].val == "." &&
				toks[i+4].kind == jsTokIdent && toks[i+5].kind == jsTokPunct && toks[i+5].val == "(" {
				return true
			}
		}
		if helperFuncs[toks[i].val] && i+1 < end && toks[i+1].kind == jsTokPunct && toks[i+1].val == "(" {
			return true
		}
	}
	return false
}

func findMatchingJSBrace(toks []jsToken, openIdx, limit int) int {
	if openIdx >= limit || toks[openIdx].kind != jsTokPunct || toks[openIdx].val != "{" {
		return -1
	}
	depth := 0
	for i := openIdx; i < limit; i++ {
		if toks[i].kind == jsTokPunct {
			if toks[i].val == "{" {
				depth++
			} else if toks[i].val == "}" {
				depth--
				if depth == 0 {
					return i
				}
			}
		}
	}
	return -1
}

func findMatchingJSParen(toks []jsToken, openIdx, limit int) int {
	if openIdx >= limit || toks[openIdx].kind != jsTokPunct || toks[openIdx].val != "(" {
		return -1
	}
	depth := 0
	for i := openIdx; i < limit; i++ {
		if toks[i].kind == jsTokPunct {
			if toks[i].val == "(" {
				depth++
			} else if toks[i].val == ")" {
				depth--
				if depth == 0 {
					return i
				}
			}
		}
	}
	return -1
}

func extractNodeAssertHelperFuncs(toks []jsToken, defaultAssert, namedAssert map[string]bool) map[string]bool {
	type jsFuncBody struct {
		name  string
		start int
		end   int
	}
	var funcs []jsFuncBody
	n := len(toks)
	for i := 0; i+3 < n; i++ {
		if toks[i].kind == jsTokIdent && toks[i].val == "function" && toks[i+1].kind == jsTokIdent &&
			toks[i+2].kind == jsTokPunct && toks[i+2].val == "(" {
			closeP := findMatchingJSParen(toks, i+2, n)
			if closeP < 0 || closeP+1 >= n || toks[closeP+1].kind != jsTokPunct || toks[closeP+1].val != "{" {
				continue
			}
			closeB := findMatchingJSBrace(toks, closeP+1, n)
			if closeB > closeP+1 {
				funcs = append(funcs, jsFuncBody{name: toks[i+1].val, start: closeP + 2, end: closeB})
			}
		}
	}
	helpers := make(map[string]bool)
	for pass := 0; pass < 6; pass++ {
		changed := false
		for _, f := range funcs {
			if helpers[f.name] {
				continue
			}
			if jsTokenSliceHasAssertion(toks, f.start, f.end, "", defaultAssert, namedAssert, helpers) {
				helpers[f.name] = true
				changed = true
			}
		}
		if !changed {
			break
		}
	}
	return helpers
}

func jsBlockHasUnconditionalSkip(toks []jsToken, bodyStart, bodyEnd int, ctxParam string, isBlock bool) bool {
	if ctxParam == "" || bodyStart >= bodyEnd {
		return false
	}
	// Expression-body arrow `(t) => t.skip()` / `t => t.todo()` (L2 P1-1).
	if !isBlock {
		i := bodyStart
		if toks[i].kind == jsTokIdent && toks[i].val == "await" {
			i++
		}
		if i+3 < bodyEnd && toks[i].kind == jsTokIdent && toks[i].val == ctxParam &&
			toks[i+1].kind == jsTokPunct && toks[i+1].val == "." &&
			toks[i+2].kind == jsTokIdent && (toks[i+2].val == "skip" || toks[i+2].val == "todo") &&
			toks[i+3].kind == jsTokPunct && toks[i+3].val == "(" {
			return true
		}
	}
	// Walk statements inside callback block; detect top-level t.skip()/t.todo(), `if (true) { t.skip(); }`,
	// ASI newline-terminated single-statement `if (c) f()\n t.skip()`, and nested `t.test(..., { skip/todo })` / nested subtest skips!
	braceDepth := 0
	parenDepth := 0
	inCondStmt := false
	condLine := -1
	for i := bodyStart; i < bodyEnd; i++ {
		tk := toks[i]
		if braceDepth == 0 && parenDepth == 0 && inCondStmt && condLine > 0 && tk.line > condLine {
			// Single-statement `if (c) stmt` without `{` ended on previous line (ASI).
			inCondStmt = false
			condLine = -1
		}
		if tk.kind == jsTokPunct {
			switch tk.val {
			case "{":
				braceDepth++
				continue
			case "}":
				if braceDepth > 0 {
					braceDepth--
				}
				if braceDepth == 0 {
					inCondStmt = false
					condLine = -1
				}
				continue
			case "(":
				parenDepth++
				continue
			case ")":
				if parenDepth > 0 {
					parenDepth--
				}
				continue
			case ";":
				if braceDepth == 0 && parenDepth == 0 {
					inCondStmt = false
					condLine = -1
				}
				continue
			}
		}
		if braceDepth == 0 && parenDepth == 0 && tk.kind == jsTokIdent {
			if tk.val == "if" && i+1 < bodyEnd && toks[i+1].kind == jsTokPunct && toks[i+1].val == "(" {
				cp := findMatchingJSParen(toks, i+1, bodyEnd)
				if cp > i+1 {
					if val, isConst := evalJSConstBoolCond(toks, i+2, cp); isConst && val {
						after := cp + 1
						if after < bodyEnd && toks[after].kind == jsTokPunct && toks[after].val == "{" {
							if cb := findMatchingJSBrace(toks, after, bodyEnd); cb > after {
								if jsBlockHasUnconditionalSkip(toks, after+1, cb, ctxParam, true) {
									return true
								}
								i = cb
								continue
							}
						} else if after < bodyEnd {
							// `if (true) t.skip()` — evaluate single statement directly without setting inCondStmt!
							i = cp
							continue
						}
					}
					inCondStmt = true
					condLine = toks[cp].line
					if cp+1 < bodyEnd && toks[cp+1].kind == jsTokPunct && toks[cp+1].val == "{" {
						condLine = -1 // block-scoped `if (...) { ... }`: cleared on matching `}`
					}
					i = cp
					continue
				}
			}
			switch tk.val {
			case "for", "while", "switch", "catch":
				inCondStmt = true
				condLine = -1
				continue
			}
			if !inCondStmt && tk.val == ctxParam && i+3 < bodyEnd &&
				toks[i+1].kind == jsTokPunct && toks[i+1].val == "." &&
				toks[i+2].kind == jsTokIdent && toks[i+3].kind == jsTokPunct && toks[i+3].val == "(" {
				if toks[i+2].val == "skip" || toks[i+2].val == "todo" {
					return true
				}
				// Nested subtest `t.test("child", { skip: true }, ...)` or `t.test("child", (st) => st.skip())` (L2 P1-1)!
				if toks[i+2].val == "test" {
					if args, okArgs := splitJSCallArgs(toks, i+3); okArgs {
						if len(args) == 3 {
							_, hasSkip, optOK := jsOptionsObjHasSkipOrTodo(toks, args[1][0])
							if !optOK || hasSkip {
								return true
							}
							subQ := inspectJSTestCallback(toks, args[2][0], args[2][1], nil, nil, nil)
							if subQ.unconditionalSkip {
								return true
							}
						} else if len(args) == 2 {
							subQ := inspectJSTestCallback(toks, args[1][0], args[1][1], nil, nil, nil)
							if subQ.unconditionalSkip {
								return true
							}
						}
					}
				}
			}
		}
	}
	return false
}

func inspectJSTestCallback(toks []jsToken, cbStart, cbEnd int, defaultAssert, namedAssert, helperFuncs map[string]bool) testBlockQuality {
	if cbEnd <= cbStart {
		return testBlockQuality{}
	}
	i := cbStart
	if toks[i].kind == jsTokIdent && toks[i].val == "async" {
		i++
	}
	if i >= cbEnd {
		return testBlockQuality{}
	}
	ctxParam := ""
	bodyStart := -1
	bodyEnd := -1
	isBlock := false

	// Function expression: [async] function [name](params) { ... }
	if toks[i].kind == jsTokIdent && toks[i].val == "function" {
		i++
		if i < cbEnd && toks[i].kind == jsTokIdent {
			i++
		}
		if i < cbEnd && toks[i].kind == jsTokPunct && toks[i].val == "(" {
			closeP := findMatchingJSParen(toks, i, cbEnd)
			if closeP < 0 {
				return testBlockQuality{}
			}
			if i+1 < closeP && toks[i+1].kind == jsTokIdent {
				ctxParam = toks[i+1].val
			}
			if closeP+1 < cbEnd && toks[closeP+1].kind == jsTokPunct && toks[closeP+1].val == "{" {
				closeB := findMatchingJSBrace(toks, closeP+1, cbEnd)
				if closeB < 0 {
					return testBlockQuality{}
				}
				bodyStart = closeP + 2
				bodyEnd = closeB
				isBlock = true
			}
		}
	} else if toks[i].kind == jsTokPunct && toks[i].val == "(" {
		// Arrow function: [async] (params) => ...
		closeP := findMatchingJSParen(toks, i, cbEnd)
		if closeP >= 0 && closeP+2 < cbEnd &&
			toks[closeP+1].kind == jsTokPunct && toks[closeP+1].val == "=" &&
			toks[closeP+2].kind == jsTokPunct && toks[closeP+2].val == ">" {
			if i+1 < closeP && toks[i+1].kind == jsTokIdent {
				ctxParam = toks[i+1].val
			}
			afterArrow := closeP + 3
			if afterArrow < cbEnd && toks[afterArrow].kind == jsTokPunct && toks[afterArrow].val == "{" {
				closeB := findMatchingJSBrace(toks, afterArrow, cbEnd)
				if closeB < 0 {
					return testBlockQuality{}
				}
				bodyStart = afterArrow + 1
				bodyEnd = closeB
				isBlock = true
			} else if afterArrow < cbEnd {
				bodyStart = afterArrow
				bodyEnd = cbEnd
			}
		}
	} else if toks[i].kind == jsTokIdent && i+2 < cbEnd &&
		toks[i+1].kind == jsTokPunct && toks[i+1].val == "=" &&
		toks[i+2].kind == jsTokPunct && toks[i+2].val == ">" {
		// Single-ident arrow: [async] t => ...
		ctxParam = toks[i].val
		afterArrow := i + 3
		if afterArrow < cbEnd && toks[afterArrow].kind == jsTokPunct && toks[afterArrow].val == "{" {
			closeB := findMatchingJSBrace(toks, afterArrow, cbEnd)
			if closeB < 0 {
				return testBlockQuality{}
			}
			bodyStart = afterArrow + 1
			bodyEnd = closeB
			isBlock = true
		} else if afterArrow < cbEnd {
			bodyStart = afterArrow
			bodyEnd = cbEnd
		}
	} else if toks[i].kind == jsTokIdent && i+1 == cbEnd {
		// Named function reference: test("name", helperFn)
		return testBlockQuality{nonEmpty: true, hasAssertion: helperFuncs[toks[i].val]}
	}

	if bodyStart < 0 || bodyEnd < bodyStart {
		return testBlockQuality{}
	}
	if bodyEnd == bodyStart {
		return testBlockQuality{nonEmpty: false}
	}
	q := testBlockQuality{nonEmpty: true}
	q.unconditionalSkip = jsBlockHasUnconditionalSkip(toks, bodyStart, bodyEnd, ctxParam, isBlock)
	q.hasAssertion = jsTokenSliceHasAssertion(toks, bodyStart, bodyEnd, ctxParam, defaultAssert, namedAssert, helperFuncs)
	return q
}

// parseNodeTestSymbols extracts active (non-skipped, non-todo) node:test calls bound strictly
// to identifiers imported from "node:test", inspecting callback bodies for non-empty assertions
// and absence of unconditional skips (F09).
func parseNodeTestSymbols(src []byte) map[string]testBlockQuality {
	toks := tokenizeJS(string(src))
	out := make(map[string]testBlockQuality)
	bindings := extractNodeTestBindings(toks)
	if len(bindings) == 0 {
		return out
	}
	defaultAssert, namedAssert := extractNodeAssertBindings(toks)
	helperFuncs := extractNodeAssertHelperFuncs(toks, defaultAssert, namedAssert)
	for i := 0; i < len(toks); i++ {
		if toks[i].kind != jsTokIdent || !bindings[toks[i].val] {
			continue
		}
		if i > 0 {
			prev := toks[i-1]
			if prev.kind == jsTokPunct && prev.val == "." {
				continue
			}
			if prev.kind == jsTokIdent && (prev.val == "new" || prev.val == "function") {
				continue
			}
		}
		if i+1 >= len(toks) || toks[i+1].kind != jsTokPunct || toks[i+1].val != "(" {
			continue
		}
		args, ok := splitJSCallArgs(toks, i+1)
		if !ok || (len(args) != 2 && len(args) != 3) {
			continue
		}
		// Arg 0 must be a single non-empty string literal test name
		if args[0][1]-args[0][0] != 1 || toks[args[0][0]].kind != jsTokString || strings.TrimSpace(toks[args[0][0]].val) == "" {
			continue
		}
		name := toks[args[0][0]].val
		if len(args) == 2 {
			// 2-arg form: test("name", callback) — reject an object literal as 2nd arg (no callback!)
			if toks[args[1][0]].kind == jsTokPunct && toks[args[1][0]].val == "{" {
				continue
			}
			out[name] = inspectJSTestCallback(toks, args[1][0], args[1][1], defaultAssert, namedAssert, helperFuncs)
			continue
		}
		// 3-arg form: test("name", { ... }, callback) — 2nd arg MUST be an exact inline object literal
		// with no truthy/dynamic skip/todo options (unresolved options variables fail closed!).
		if toks[args[1][0]].kind != jsTokPunct || toks[args[1][0]].val != "{" {
			continue
		}
		closeIdx, skipped, optsOK := jsOptionsObjHasSkipOrTodo(toks, args[1][0])
		if !optsOK || skipped || closeIdx != args[1][1]-1 {
			continue
		}
		// 3rd arg callback must be non-empty
		if args[2][1] <= args[2][0] {
			continue
		}
		out[name] = inspectJSTestCallback(toks, args[2][0], args[2][1], defaultAssert, namedAssert, helperFuncs)
	}
	return out
}

type certificationSymbolIndex struct {
	root         string
	goFiles      map[string]*parsedGoTestFile
	goDirHelpers map[string]map[string]bool
	goDirMethods map[string]map[string]bool
	jsFiles      map[string]map[string]testBlockQuality
	gitCommits   map[string]bool
	headCommit   string
}

func newCertificationSymbolIndex(root string) *certificationSymbolIndex {
	return &certificationSymbolIndex{
		root:         root,
		goFiles:      make(map[string]*parsedGoTestFile),
		goDirHelpers: make(map[string]map[string]bool),
		goDirMethods: make(map[string]map[string]bool),
		jsFiles:      make(map[string]map[string]testBlockQuality),
		gitCommits:   make(map[string]bool),
	}
}

func (idx *certificationSymbolIndex) verifySymbol(relFile, symbol string) error {
	if strings.HasSuffix(relFile, "_test.go") {
		parsed, ok := idx.goFiles[relFile]
		if !ok {
			src, err := readRepoFile(idx.root, relFile)
			if err != nil {
				return fmt.Errorf("read Go test file %q: %w", relFile, err)
			}
			absPath := filepath.Join(idx.root, filepath.FromSlash(relFile))
			dirAbs := filepath.Dir(absPath)
			helpers, loaded := idx.goDirHelpers[dirAbs]
			methods := idx.goDirMethods[dirAbs]
			if !loaded {
				helpers, methods = buildDirGoAssertHelpers(idx.root, dirAbs)
				idx.goDirHelpers[dirAbs] = helpers
				idx.goDirMethods[dirAbs] = methods
			}
			parsed, err = parseGoTestSymbols(absPath, src, helpers, methods)
			if err != nil {
				return err
			}
			idx.goFiles[relFile] = parsed
		}
		if slash := strings.IndexByte(symbol, '/'); slash >= 0 {
			parent := symbol[:slash]
			sub := symbol[slash+1:]
			parentQ, parentOK := parsed.funcs[parent]
			if !parentOK {
				return fmt.Errorf("Go test symbol %q not found in %s (missing valid Go test parent %q)", symbol, relFile, parent)
			}
			if parentQ.unconditionalSkip {
				return fmt.Errorf("Go test parent %q in %s contains an unconditional skip", parent, relFile)
			}
			subQ, subOK := parsed.subtests[parent][sub]
			if sub == "" || !subOK {
				return fmt.Errorf("Go subtest %q not found on active testing parameter in %s::%s", sub, relFile, parent)
			}
			if !subQ.nonEmpty {
				return fmt.Errorf("Go subtest %q in %s has an empty body", symbol, relFile)
			}
			if subQ.unconditionalSkip {
				return fmt.Errorf("Go subtest %q in %s contains an unconditional skip", symbol, relFile)
			}
			if !subQ.hasAssertion {
				return fmt.Errorf("Go subtest %q in %s contains no verifiable testing assertion", symbol, relFile)
			}
			return nil
		}
		q, ok := parsed.funcs[symbol]
		if !ok {
			return fmt.Errorf("Go test function %q not found as valid top-level Go testing function in %s", symbol, relFile)
		}
		if !q.nonEmpty {
			return fmt.Errorf("Go test function %q in %s has an empty body", symbol, relFile)
		}
		if q.unconditionalSkip {
			return fmt.Errorf("Go test function %q in %s contains an unconditional skip", symbol, relFile)
		}
		if !q.hasAssertion {
			return fmt.Errorf("Go test function %q in %s contains no verifiable testing assertion", symbol, relFile)
		}
		return nil
	}
	if strings.HasSuffix(relFile, ".test.mjs") || strings.HasSuffix(relFile, ".test.js") {
		syms, ok := idx.jsFiles[relFile]
		if !ok {
			src, err := readRepoFile(idx.root, relFile)
			if err != nil {
				return fmt.Errorf("read JS/MJS test file %q: %w", relFile, err)
			}
			syms = parseNodeTestSymbols(src)
			idx.jsFiles[relFile] = syms
		}
		q, found := syms[symbol]
		if !found {
			return fmt.Errorf("active node:test symbol %q not found in %s", symbol, relFile)
		}
		if !q.nonEmpty {
			return fmt.Errorf("node:test symbol %q in %s has an empty callback body", symbol, relFile)
		}
		if q.unconditionalSkip {
			return fmt.Errorf("node:test symbol %q in %s contains an unconditional skip", symbol, relFile)
		}
		if !q.hasAssertion {
			return fmt.Errorf("node:test symbol %q in %s contains no verifiable assertion", symbol, relFile)
		}
		return nil
	}
	return fmt.Errorf("test symbol file %q must end with _test.go, .test.mjs, or .test.js", relFile)
}

func (idx *certificationSymbolIndex) verifyGitCommit(commit string) error {
	if idx.gitCommits[commit] {
		return nil
	}
	if idx.headCommit == "" {
		head, err := localGitHead(idx.root)
		if err != nil {
			return fmt.Errorf("resolve local git HEAD: %w", err)
		}
		idx.headCommit = head
	}
	if err := ensureGitAncestor(idx.root, commit, idx.headCommit); err != nil {
		return err
	}
	idx.gitCommits[commit] = true
	return nil
}

type certificationMatrixAuditOptions struct {
	checkLedger           bool
	checkSecurityEvidence bool
	checkWorkGraph        bool
	checkTestSymbols      bool
	checkTestEvidence     bool
	checkGitCommits       bool
}

func runCertificationMatrixAudit(root string) (CertificationMatrixAuditSummary, error) {
	return runCertificationMatrixAuditWithOptions(root, certificationMatrixAuditOptions{
		checkLedger:           true,
		checkSecurityEvidence: true,
		checkWorkGraph:        true,
		checkTestSymbols:      true,
		checkTestEvidence:     true,
		checkGitCommits:       true,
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
		checkTestSymbols:      true,
		checkTestEvidence:     true,
		checkGitCommits:       true,
	})
}

func formatBlockerCategoryCell(row CertificationObligationRow) string {
	if row.Status != "BLOCKED" {
		return row.Blocker
	}
	return fmt.Sprintf("`%s` — %s", row.BlockerCategory, row.Blocker)
}

func rowCitesHTTPSurface(row CertificationObligationRow) bool {
	combined := strings.ToLower(row.Code + " " + row.Tests)
	for _, marker := range []string{"http", "html", "frontend", ".mjs", "search_page"} {
		if strings.Contains(combined, marker) {
			return true
		}
	}
	return false
}

func validateExpectedBehavior(row CertificationObligationRow) error {
	eb := strings.TrimSpace(row.ExpectedBehavior)
	if len(eb) < 20 {
		return fmt.Errorf("complete obligation %s requires a substantive expected_behavior invariant (>= 20 chars)", row.ID)
	}
	lowerEB := strings.ToLower(eb)
	if disallowedExpectedBehaviorPlaceholders[lowerEB] {
		return fmt.Errorf("complete obligation %s expected_behavior %q is a disallowed placeholder", row.ID, eb)
	}
	if strings.Contains(lowerEB, "verified via positive and adversarial negative assertions against") {
		return fmt.Errorf("complete obligation %s expected_behavior uses disallowed boilerplate template", row.ID)
	}
	lowerSummary := strings.ToLower(strings.TrimSpace(row.Summary))
	if lowerSummary != "" && (lowerEB == lowerSummary || strings.HasPrefix(lowerEB, lowerSummary)) {
		return fmt.Errorf("complete obligation %s expected_behavior must state testable positive/negative behavior rather than echoing summary verbatim", row.ID)
	}
	// Product & layer consistency guards (R2-F-01): prevent cross-product or non-HTTP misattributions.
	if strings.HasPrefix(lowerEB, "cmdr studio ") && !strings.HasPrefix(row.Cap, "CAP-STD-") {
		return fmt.Errorf("complete obligation %s (%s) expected_behavior falsely attributes behavior to CMDR Studio", row.ID, row.Cap)
	}
	if strings.HasPrefix(lowerEB, "investigate ") && !strings.HasPrefix(row.Cap, "CAP-INV-") {
		return fmt.Errorf("complete obligation %s (%s) expected_behavior falsely attributes behavior to Investigate", row.ID, row.Cap)
	}
	if strings.HasPrefix(lowerEB, "command ") && !strings.HasPrefix(row.Cap, "CAP-CMD-") {
		return fmt.Errorf("complete obligation %s (%s) expected_behavior falsely attributes behavior to Command", row.ID, row.Cap)
	}
	if strings.Contains(lowerEB, "step-up") && row.Cap != "CAP-SET-009" {
		return fmt.Errorf("complete obligation %s (%s) expected_behavior falsely claims Platform Settings Step-Up gating", row.ID, row.Cap)
	}
	if strings.Contains(lowerEB, "csp/no-store headers and server-validated csrf") && !rowCitesHTTPSurface(row) {
		return fmt.Errorf("complete obligation %s (%s) expected_behavior falsely claims mounted HTTP/HTML CSP/CSRF surface without citing an HTTP/frontend file", row.ID, row.Cap)
	}
	return nil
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
	rawLower := strings.ToLower(string(rawJSON))
	if forbidden, found := containsForbiddenMatrixText(rawLower); found {
		summary.ForbiddenOverclaimsDetected++
		return summary, fmt.Errorf("%s contains forbidden overclaim/stale path %q", certificationObligationsJSONPath, forbidden)
	}
	if strings.Contains(rawLower, "external_blocked") {
		return summary, fmt.Errorf("%s contains deprecated coarse EXTERNAL_BLOCKED reference; must use BLOCKED + 4 canonical A08 blocker categories", certificationObligationsJSONPath)
	}

	var doc CertificationObligationsDataset
	datasetFullPath := filepath.Join(root, filepath.FromSlash(certificationObligationsJSONPath))
	if err := decodeStrict(root, datasetFullPath, &doc); err != nil {
		return summary, fmt.Errorf("load certification obligations dataset: %w", err)
	}

	if doc.SchemaVersion != 3 {
		return summary, fmt.Errorf("certification obligations dataset schema_version must be 3, got %d", doc.SchemaVersion)
	}
	if doc.NormativeReview == nil {
		return summary, fmt.Errorf("certification obligations dataset requires normative_review metadata (schema_version=3 / F09)")
	}
	nr := doc.NormativeReview
	if strings.TrimSpace(nr.AuthorID) == "" || strings.TrimSpace(nr.ReviewerID) == "" || strings.TrimSpace(nr.ReviewerRole) == "" {
		return summary, fmt.Errorf("normative_review requires non-empty author_id, reviewer_id, and reviewer_role")
	}
	if strings.EqualFold(strings.TrimSpace(nr.AuthorID), strings.TrimSpace(nr.ReviewerID)) {
		return summary, fmt.Errorf("normative_review reviewer_id (%q) must be independent from author_id (%q)", nr.ReviewerID, nr.AuthorID)
	}
	if nr.ReviewVerdict != "APPROVED" {
		return summary, fmt.Errorf("normative_review review_verdict must be APPROVED, got %q", nr.ReviewVerdict)
	}
	nrCommit, nrErr := validateFullCommitID(nr.ReviewCommit)
	if nrErr != nil {
		return summary, fmt.Errorf("normative_review review_commit invalid: %w", nrErr)
	}
	if doc.ArtifactKind != "atomic-functional-certification-matrix" {
		return summary, fmt.Errorf("unexpected certification dataset artifact_kind %q", doc.ArtifactKind)
	}
	const canonicalSpecBaseline = "82e630fce3a7f6236e03709116eca6dd0a1acd40"
	if doc.ProductSpecBaseline != canonicalSpecBaseline {
		return summary, fmt.Errorf("product_spec_baseline %q does not match canonical baseline %s", doc.ProductSpecBaseline, canonicalSpecBaseline)
	}
	if !doc.AccountingRules.StrictCompletenessKeepsBlocked ||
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
	verifiedCodeFiles := make(map[string]bool)
	verifiedTestFiles := make(map[string]bool)
	allCitedSymbols := make(map[string]bool)
	verifiedSymbolsTotal := 0
	symIdx := newCertificationSymbolIndex(root)
	if opts.checkGitCommits {
		if err := symIdx.verifyGitCommit(nrCommit); err != nil {
			return summary, fmt.Errorf("normative_review review_commit %s not an ancestor of HEAD: %w", nrCommit, err)
		}
	}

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

		// A08: Strict 4-category blocker taxonomy validation
		if row.Status == "BLOCKED" {
			if row.Integration != "BLOCKED" {
				return fmt.Errorf("blocked obligation %s must have integration=BLOCKED, got %q", row.ID, row.Integration)
			}
			if !allowedBlockerCategories[row.BlockerCategory] {
				return fmt.Errorf("blocked obligation %s has invalid blocker_category %q", row.ID, row.BlockerCategory)
			}
			if len(row.BlockerOwnerRefs) == 0 {
				return fmt.Errorf("blocked obligation %s must declare at least one blocker_owner_refs entry", row.ID)
			}
			seenRefs := make(map[string]bool, len(row.BlockerOwnerRefs))
			for _, ref := range row.BlockerOwnerRefs {
				tr := strings.TrimSpace(ref)
				if tr == "" || tr != ref {
					return fmt.Errorf("blocked obligation %s has empty or padded blocker_owner_refs entry %q", row.ID, ref)
				}
				if seenRefs[tr] {
					return fmt.Errorf("blocked obligation %s has duplicate blocker_owner_refs entry %q", row.ID, tr)
				}
				seenRefs[tr] = true
			}
			seenSec := make(map[string]bool, len(row.SecondaryBlockerCategories))
			for _, sec := range row.SecondaryBlockerCategories {
				if !allowedBlockerCategories[sec] || sec == row.BlockerCategory || seenSec[sec] {
					return fmt.Errorf("blocked obligation %s has invalid secondary_blocker_categories entry %q", row.ID, sec)
				}
				seenSec[sec] = true
			}
			if strings.TrimSpace(row.Blocker) == "" || strings.EqualFold(strings.TrimSpace(row.Blocker), "none") {
				return fmt.Errorf("blocked obligation %s must describe its blocker", row.ID)
			}
			if len(row.VerifiedTestSymbols) > 0 || row.PositiveNegativeVerified {
				return fmt.Errorf("blocked obligation %s must not claim verified_test_symbols or positive_negative_verified", row.ID)
			}
		} else {
			if row.Integration == "BLOCKED" {
				return fmt.Errorf("non-blocked obligation %s cannot set integration=BLOCKED", row.ID)
			}
			if row.BlockerCategory != "" || len(row.BlockerOwnerRefs) > 0 || len(row.SecondaryBlockerCategories) > 0 {
				return fmt.Errorf("non-blocked obligation %s must not set blocker_category, blocker_owner_refs, or secondary_blocker_categories", row.ID)
			}
		}

		// A05: Disk-verified code/test files & Go AST / node:test symbol proof verification
		if row.Status == "COMPLETE" {
			if err := validateExpectedBehavior(row); err != nil {
				return err
			}
			if !row.PositiveNegativeVerified {
				return fmt.Errorf("complete obligation %s must set positive_negative_verified=true", row.ID)
			}
			commit, cErr := validateFullCommitID(row.AuditedCommit)
			if cErr != nil {
				return fmt.Errorf("complete obligation %s audited_commit invalid: %w", row.ID, cErr)
			}
			if opts.checkGitCommits {
				if err := symIdx.verifyGitCommit(commit); err != nil {
					return fmt.Errorf("complete obligation %s audited_commit %s not an ancestor of HEAD: %w", row.ID, commit, err)
				}
			}

			codePaths, err := expandCitedPaths(row.Code)
			if err != nil {
				return fmt.Errorf("complete obligation %s invalid code path list: %w", row.ID, err)
			}
			if opts.checkTestSymbols {
				for _, cp := range codePaths {
					if !verifiedCodeFiles[cp] {
						info, sErr := statRepoPath(root, cp)
						if sErr != nil || !info.Mode().IsRegular() {
							return fmt.Errorf("complete obligation %s references non-existent code file %q", row.ID, cp)
						}
						verifiedCodeFiles[cp] = true
					}
				}
			}

			testPaths, err := expandCitedPaths(row.Tests)
			if err != nil {
				return fmt.Errorf("complete obligation %s invalid tests path list: %w", row.ID, err)
			}
			testPathSet := make(map[string]bool, len(testPaths))
			for _, tp := range testPaths {
				testPathSet[tp] = true
				if opts.checkTestSymbols && !verifiedTestFiles[tp] {
					info, sErr := statRepoPath(root, tp)
					if sErr != nil || !info.Mode().IsRegular() {
						return fmt.Errorf("complete obligation %s references non-existent test file %q", row.ID, tp)
					}
					verifiedTestFiles[tp] = true
				}
			}

			if len(row.VerifiedTestSymbols) == 0 {
				return fmt.Errorf("complete obligation %s must list at least one concrete verified_test_symbols entry (file::symbol)", row.ID)
			}
			seenRowSyms := make(map[string]bool, len(row.VerifiedTestSymbols))
			for _, rawSym := range row.VerifiedTestSymbols {
				if rawSym != strings.TrimSpace(rawSym) || rawSym == "" {
					return fmt.Errorf("complete obligation %s contains empty or whitespace-padded verified_test_symbols entry %q", row.ID, rawSym)
				}
				if seenRowSyms[rawSym] {
					return fmt.Errorf("complete obligation %s contains duplicate verified_test_symbols entry %q", row.ID, rawSym)
				}
				seenRowSyms[rawSym] = true
				parts := strings.SplitN(rawSym, "::", 2)
				if len(parts) != 2 || strings.TrimSpace(parts[0]) == "" || strings.TrimSpace(parts[1]) == "" ||
					parts[0] != strings.TrimSpace(parts[0]) || parts[1] != strings.TrimSpace(parts[1]) {
					return fmt.Errorf("complete obligation %s verified_test_symbols entry %q must follow '<rel-test-file>::<TestSymbol>'", row.ID, rawSym)
				}
				symFile, symName := parts[0], parts[1]
				if strings.ContainsAny(symFile, `*?\`) || strings.Contains(symFile, "..") || path.Clean(symFile) != symFile {
					return fmt.Errorf("complete obligation %s verified_test_symbols file %q is not a clean repo path", row.ID, symFile)
				}
				if !testPathSet[symFile] {
					return fmt.Errorf("complete obligation %s verified_test_symbols file %q is not listed in row.tests (%q)", row.ID, symFile, row.Tests)
				}
				if opts.checkTestSymbols {
					if err := symIdx.verifySymbol(symFile, symName); err != nil {
						return fmt.Errorf("complete obligation %s symbol verification failed: %w", row.ID, err)
					}
				}
				allCitedSymbols[rawSym] = true
				verifiedSymbolsTotal++
			}
		} else if row.Status == "ABSENT" || row.Status == "UNVERIFIED" {
			if len(row.VerifiedTestSymbols) > 0 || row.PositiveNegativeVerified {
				return fmt.Errorf("%s obligation %s must not claim verified_test_symbols or positive_negative_verified", strings.ToLower(row.Status), row.ID)
			}
		}
		return nil
	}

	type counts struct {
		total, complete, partial, absent, blocked, unverified int
		breakdown                                             CertificationBlockerBreakdown
		nonExternalGapIDs                                     map[string]bool
	}
	newCounts := func() *counts {
		return &counts{nonExternalGapIDs: map[string]bool{}}
	}
	addCount := func(c *counts, row CertificationObligationRow) {
		c.total++
		switch row.Status {
		case "COMPLETE":
			c.complete++
		case "PARTIAL":
			c.partial++
			if row.ID != "" {
				c.nonExternalGapIDs[row.ID] = true
			}
		case "ABSENT":
			c.absent++
			if row.ID != "" {
				c.nonExternalGapIDs[row.ID] = true
			}
		case "BLOCKED":
			c.blocked++
			c.breakdown.Add(row.BlockerCategory)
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
		addCount(c, row)
		addCount(engagedTotal, row)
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
		addCount(c, row)
		addCount(prepTotal, row)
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
			row.Absent != c.absent || row.Blocked != c.blocked || row.Unverified != c.unverified {
			return summary, fmt.Errorf("capability_dashboard counts for %s do not match atomic rows", row.Capability)
		}
		expectedStrict := roundTwoDecimals((float64(c.complete) / float64(c.total)) * 100.0)
		if !almostEqualTwoDecimals(row.StrictCompletenessPercent, expectedStrict) {
			return summary, fmt.Errorf("capability %s strict_completeness_percent=%.2f != expected %.2f (must keep BLOCKED in denominator)", row.Capability, row.StrictCompletenessPercent, expectedStrict)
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
		da.breakdown.InternalDependencyPending += c.breakdown.InternalDependencyPending
		da.breakdown.ProductDecisionPending += c.breakdown.ProductDecisionPending
		da.breakdown.ThirdPartyIntegrationPending += c.breakdown.ThirdPartyIntegrationPending
		da.breakdown.DeploymentValidationPending += c.breakdown.DeploymentValidationPending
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
			d.Blocked != da.blocked || d.Unverified != da.unverified {
			return summary, fmt.Errorf("domain rollup %q counts do not match capability_dashboard", d.Domain)
		}
		if d.BlockerBreakdown != da.breakdown || d.BlockerBreakdown.Total() != d.Blocked {
			return summary, fmt.Errorf("domain rollup %q blocker_breakdown %+v does not match atomic breakdown %+v", d.Domain, d.BlockerBreakdown, da.breakdown)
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
		es.Absent != engagedTotal.absent || es.Blocked != engagedTotal.blocked ||
		es.Unverified != engagedTotal.unverified {
		return summary, fmt.Errorf("engaged_summary counts do not match engaged_obligations")
	}
	if es.BlockerBreakdown != engagedTotal.breakdown || es.BlockerBreakdown.Total() != es.Blocked {
		return summary, fmt.Errorf("engaged_summary blocker_breakdown %+v does not match atomic breakdown %+v", es.BlockerBreakdown, engagedTotal.breakdown)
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
			row.Absent != c.absent || row.Blocked != c.blocked || row.Unverified != c.unverified {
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
		ps.Absent != prepTotal.absent || ps.Blocked != prepTotal.blocked ||
		ps.Unverified != prepTotal.unverified {
		return summary, fmt.Errorf("bounded_preparations_summary counts do not match bounded_preparations")
	}
	if ps.BlockerBreakdown != prepTotal.breakdown || ps.BlockerBreakdown.Total() != ps.Blocked {
		return summary, fmt.Errorf("bounded_preparations_summary blocker_breakdown %+v does not match atomic breakdown %+v", ps.BlockerBreakdown, prepTotal.breakdown)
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
	mdLower := strings.ToLower(mdText)
	if forbidden, found := containsForbiddenMatrixText(mdLower); found {
		summary.ForbiddenOverclaimsDetected++
		return summary, fmt.Errorf("%s contains forbidden overclaim/stale path %q", certificationMatrixMarkdownPath, forbidden)
	}
	if strings.Contains(mdLower, "external_blocked") {
		return summary, fmt.Errorf("%s contains deprecated coarse EXTERNAL_BLOCKED reference; must use BLOCKED + 4 canonical A08 blocker categories", certificationMatrixMarkdownPath)
	}

	// Header parity: Campaign, Certification Lot, and Reconciled Runtime main Commit (F-03)
	if !strings.Contains(mdText, fmt.Sprintf("(`%s`)", doc.CertificationLot)) {
		return summary, fmt.Errorf("%s heading missing certification_lot %q", certificationMatrixMarkdownPath, doc.CertificationLot)
	}
	if !strings.Contains(mdText, fmt.Sprintf("- **Campaign:** `%s` (Certification Lot `%s`)", doc.CampaignID, doc.CertificationLot)) {
		return summary, fmt.Errorf("%s campaign header does not match dataset (%s / %s)", certificationMatrixMarkdownPath, doc.CampaignID, doc.CertificationLot)
	}
	if !strings.Contains(mdText, fmt.Sprintf("- **Reconciled Runtime `main` Commit:** `%s`", doc.ReconciledMainCommit)) {
		return summary, fmt.Errorf("%s reconciled_main_commit header does not match dataset %q", certificationMatrixMarkdownPath, doc.ReconciledMainCommit)
	}
	recCommit, recErr := validateFullCommitID(doc.ReconciledMainCommit)
	if recErr != nil {
		return summary, fmt.Errorf("reconciled_main_commit invalid: %w", recErr)
	}
	if opts.checkGitCommits {
		if err := symIdx.verifyGitCommit(recCommit); err != nil {
			return summary, fmt.Errorf("reconciled_main_commit %s not an ancestor of HEAD: %w", recCommit, err)
		}
	}

	mdLines := make(map[string]bool)
	mdOblRowCount := 0
	mdCapRowCount := 0
	for _, rawLine := range strings.Split(mdText, "\n") {
		ln := strings.TrimRight(rawLine, "\r")
		mdLines[ln] = true
		if mdObligationRowPattern.MatchString(ln) {
			mdOblRowCount++
		}
		if mdCapabilityRowPattern.MatchString(ln) {
			mdCapRowCount++
		}
	}

	// Exact Markdown row cardinality parity (F-05: rejects extra fabricated obligation or capability rows)
	expectedOblCount := len(doc.EngagedObligations) + len(doc.BoundedPreparations)
	if mdOblRowCount != expectedOblCount {
		return summary, fmt.Errorf("%s obligation row count (%d) != dataset count (%d)", certificationMatrixMarkdownPath, mdOblRowCount, expectedOblCount)
	}
	expectedCapCount := len(doc.CapabilityDashboard) + len(doc.BoundedPreparationsDashboard)
	if mdCapRowCount != expectedCapCount {
		return summary, fmt.Errorf("%s capability dashboard row count (%d) != dataset count (%d)", certificationMatrixMarkdownPath, mdCapRowCount, expectedCapCount)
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
			d.Domain, d.Capabilities, d.TotalObligations, d.Complete, d.Partial, d.Absent, d.Blocked, d.Unverified,
			d.StrictCompletenessPercent, formatActionableCell(d.Complete, d.ActionableObligations, d.ActionableCompletenessPercent))
		if !mdLines[expectedDomainLine] {
			return summary, fmt.Errorf("%s domain rollup row for %q does not match dataset JSON", certificationMatrixMarkdownPath, d.Domain)
		}
	}

	// 2. Full TOTAL ENGAGED row (including actionable column)
	expectedTotalLine := fmt.Sprintf("| **TOTAL ENGAGED (%d CAPs)** | **%d** | **%d** | **%d** | **%d** | **%d** | **%d** | **%d** | **%.2f%%** | **%s** |",
		es.Capabilities, es.Capabilities, es.TotalObligations, es.Complete, es.Partial, es.Absent, es.Blocked, es.Unverified,
		es.StrictCompletenessPercent, formatActionableCell(es.Complete, es.ActionableObligations, es.ActionableCompletenessPercent))
	if !mdLines[expectedTotalLine] {
		return summary, fmt.Errorf("%s total engaged summary row does not match dataset JSON", certificationMatrixMarkdownPath)
	}

	// 3. Separate bounded preparations summary row
	prepActTotal := ps.TotalObligations - ps.Blocked
	prepActPct := 0.0
	if prepActTotal > 0 {
		prepActPct = roundTwoDecimals((float64(ps.Complete) / float64(prepActTotal)) * 100.0)
	}
	expectedPrepSummaryLine := fmt.Sprintf("| *Separate Bounded Preps (%s — excluded above)* | *%d* | *%d* | *%d* | *%d* | *%d* | *%d* | *%d* | *%.2f%%* | *%s* |",
		strings.Join(ps.CapabilityIDs, ", "), ps.Capabilities, ps.TotalObligations, ps.Complete, ps.Partial, ps.Absent, ps.Blocked, ps.Unverified,
		ps.StrictCompletenessPercent, formatActionableCell(ps.Complete, prepActTotal, prepActPct))
	if !mdLines[expectedPrepSummaryLine] {
		return summary, fmt.Errorf("%s separate bounded preps summary row does not match dataset JSON", certificationMatrixMarkdownPath)
	}

	// 3b. A08 4-category blocker taxonomy rollup table parity
	totBlk := es.Blocked + ps.Blocked
	blockerCats := []struct {
		cat  string
		eng  int
		prep int
	}{
		{BlockerCategoryInternalDependency, es.BlockerBreakdown.InternalDependencyPending, ps.BlockerBreakdown.InternalDependencyPending},
		{BlockerCategoryProductDecision, es.BlockerBreakdown.ProductDecisionPending, ps.BlockerBreakdown.ProductDecisionPending},
		{BlockerCategoryThirdPartyIntegration, es.BlockerBreakdown.ThirdPartyIntegrationPending, ps.BlockerBreakdown.ThirdPartyIntegrationPending},
		{BlockerCategoryDeploymentValidation, es.BlockerBreakdown.DeploymentValidationPending, ps.BlockerBreakdown.DeploymentValidationPending},
	}
	for _, bc := range blockerCats {
		tot := bc.eng + bc.prep
		share := 0.0
		if totBlk > 0 {
			share = roundTwoDecimals((float64(tot) / float64(totBlk)) * 100.0)
		}
		expectedCatLine := fmt.Sprintf("| `%s` | %d | %d | %d | %.2f%% |", bc.cat, bc.eng, bc.prep, tot, share)
		if !mdLines[expectedCatLine] {
			return summary, fmt.Errorf("%s A08 blocker taxonomy rollup row for %s does not match dataset JSON (expected %q)", certificationMatrixMarkdownPath, bc.cat, expectedCatLine)
		}
	}
	expectedBlkTotalLine := fmt.Sprintf("| **TOTAL BLOCKED** | **%d** | **%d** | **%d** | **all blocked** |", es.Blocked, ps.Blocked, totBlk)
	if !mdLines[expectedBlkTotalLine] {
		return summary, fmt.Errorf("%s A08 blocker taxonomy total row does not match dataset JSON (expected %q)", certificationMatrixMarkdownPath, expectedBlkTotalLine)
	}

	// 4. All engaged capability dashboard rows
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
			s.Capability, s.Domain, s.TotalObligations, s.Complete, s.Partial, s.Absent, s.Blocked, s.Unverified,
			s.StrictCompletenessPercent, s.Complete, s.ActionableObligations, s.MeasuredModuleCoveragePercent, s.IntegrationLevel, gapsTxt, s.Verdict, s.NextAction)
		if !mdLines[expectedCapLine] {
			return summary, fmt.Errorf("%s capability dashboard row for %s does not match dataset JSON", certificationMatrixMarkdownPath, s.Capability)
		}
	}

	// 5. Both separate bounded preparation dashboard rows
	for _, s := range doc.BoundedPreparationsDashboard {
		expectedPrepRow := fmt.Sprintf("| `%s` | %s | %d | %d | %d | %d | %d | %d | %.2f%% | %s | `%s` | %s |",
			s.Capability, s.Name, s.TotalObligations, s.Complete, s.Partial, s.Absent, s.Blocked, s.Unverified,
			s.StrictCompletenessPercent, s.Module, s.Verdict, s.NextAction)
		if !mdLines[expectedPrepRow] {
			return summary, fmt.Errorf("%s bounded preparation dashboard row for %s does not match dataset JSON", certificationMatrixMarkdownPath, s.Capability)
		}
	}

	// 6. All atomic obligation rows (full fields + A08 blocker category verified)
	checkAtomicMarkdownRow := func(r CertificationObligationRow) error {
		expectedRow := fmt.Sprintf("| `%s` | `%s` | `%s` | %s | `%s` | `%s` | `%s` | `%s` | %s |",
			r.ID, r.Cap, r.SpecRef, r.Summary, r.Status, r.Code, r.Tests, r.Integration, formatBlockerCategoryCell(r))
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

	// F09: Verify independent normative_review counts and exact canonical spec_file_sha256 digests!
	if nr.ReviewedObligations != engagedTotal.total || nr.ReviewedComplete != engagedTotal.complete {
		return summary, fmt.Errorf("normative_review reviewed counts (%d/%d) != engaged counts (%d/%d)", nr.ReviewedObligations, nr.ReviewedComplete, engagedTotal.total, engagedTotal.complete)
	}
	if len(nr.SpecFileSHA256) != len(verifiedSpecPaths) {
		return summary, fmt.Errorf("normative_review spec_file_sha256 count (%d) != cited spec_path count (%d)", len(nr.SpecFileSHA256), len(verifiedSpecPaths))
	}
	for sp := range verifiedSpecPaths {
		recorded, ok := nr.SpecFileSHA256[sp]
		if !ok {
			return summary, fmt.Errorf("normative_review missing spec_file_sha256 for cited canonical spec %q", sp)
		}
		if !sha256DigestPattern.MatchString(recorded) {
			return summary, fmt.Errorf("normative_review spec_file_sha256[%q] must match sha256:<64-hex>", sp)
		}
		live, dErr := sha256RepoFile(root, sp)
		if dErr != nil {
			return summary, fmt.Errorf("normative_review hash live spec %q: %w", sp, dErr)
		}
		if live != recorded {
			return summary, fmt.Errorf("normative_review spec_file_sha256 mismatch for %q: recorded %s != live %s", sp, recorded, live)
		}
	}

	// F09: Verify real execution-backed certification-test-evidence.json bound to exact SHA-256 of cited code & test files!
	if opts.checkTestEvidence {
		treeDigest, evErr := validateCertificationTestEvidence(root, symIdx, opts, verifiedCodeFiles, verifiedTestFiles, allCitedSymbols)
		if evErr != nil {
			return summary, evErr
		}
		summary.CodeTestTreeDigest = treeDigest
	}

	summary.EngagedCapabilities = es.Capabilities
	summary.EngagedObligations = es.TotalObligations
	summary.EngagedComplete = es.Complete
	summary.EngagedPartial = es.Partial
	summary.EngagedAbsent = es.Absent
	summary.EngagedBlocked = es.Blocked
	summary.EngagedUnverified = es.Unverified
	summary.StrictCompletenessPercent = es.StrictCompletenessPercent
	summary.EngagedBlockerBreakdown = es.BlockerBreakdown
	summary.BoundedPrepCapabilities = ps.Capabilities
	summary.BoundedPrepObligations = ps.TotalObligations
	summary.BoundedPrepBlockerBreakdown = ps.BlockerBreakdown
	summary.VerifiedSpecPaths = len(verifiedSpecPaths)
	summary.VerifiedCodeFiles = len(verifiedCodeFiles)
	summary.VerifiedTestFiles = len(verifiedTestFiles)
	summary.VerifiedTestSymbols = verifiedSymbolsTotal
	summary.NormativeReviewVerified = true
	summary.Status = "PASS"
	return summary, nil
}
