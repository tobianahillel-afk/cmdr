package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

func certMatrixRepoRoot(t *testing.T) string {
	t.Helper()
	root, err := resolveRoot("../..")
	if err != nil {
		t.Fatalf("resolve repo root: %v", err)
	}
	return root
}

func copyFileForMatrixTest(t *testing.T, src, dst string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(dst), 0o750); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(dst), err)
	}
	b, err := os.ReadFile(src)
	if err != nil {
		t.Fatalf("read %s: %v", src, err)
	}
	if err := os.WriteFile(dst, b, 0o600); err != nil {
		t.Fatalf("write %s: %v", dst, err)
	}
}

func stageCertificationMatrixFixture(t *testing.T) string {
	t.Helper()
	repoRoot := certMatrixRepoRoot(t)
	tmp := t.TempDir()

	// Copy only certification matrix dataset & markdown (do NOT couple unit tests to live
	// mutable ledger.json / runtime-security-evidence.json / work/graph.json, which E2E
	// single-dimension fault tests mutate independently while expecting code unit tests to stay PASS).
	for _, rel := range []string{
		certificationObligationsJSONPath,
		certificationMatrixMarkdownPath,
	} {
		copyFileForMatrixTest(t,
			filepath.Join(repoRoot, filepath.FromSlash(rel)),
			filepath.Join(tmp, filepath.FromSlash(rel)),
		)
	}

	raw, err := os.ReadFile(filepath.Join(repoRoot, filepath.FromSlash(certificationObligationsJSONPath)))
	if err != nil {
		t.Fatalf("read dataset: %v", err)
	}
	var doc CertificationObligationsDataset
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("unmarshal dataset: %v", err)
	}

	writeJSON := func(rel string, v any) {
		dst := filepath.Join(tmp, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(dst), 0o750); err != nil {
			t.Fatalf("mkdir %s: %v", filepath.Dir(dst), err)
		}
		b, err := json.MarshalIndent(v, "", "  ")
		if err != nil {
			t.Fatalf("marshal %s: %v", rel, err)
		}
		if err := os.WriteFile(dst, append(b, '\n'), 0o600); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
	}

	// Synthesize isolated fixture ledger.json matching the dataset's ledgered capabilities
	var ledgerEntries []ImplementationLedgerEntry
	for _, row := range doc.CapabilityDashboard {
		if row.Ledgered {
			ledgerEntries = append(ledgerEntries, ImplementationLedgerEntry{
				Capability:      row.Capability,
				WorkUnit:        "U-" + row.Capability,
				ManifestPath:    "work/lots/U-" + row.Capability + "/manifest.json",
				HandoffPath:     "work/lots/U-" + row.Capability + "/HANDOFF.json",
				RuntimeBoundary: "fixture-boundary",
				RuntimeRoot:     "product-runtime/fixture/**",
			})
		}
	}
	writeJSON(implementationLedgerPath, ImplementationLedger{
		SchemaVersion:       1,
		LedgerKind:          "verified-runtime-implementation-evidence",
		ProductSpecBaseline: doc.ProductSpecBaseline,
		Entries:             ledgerEntries,
	})

	// Synthesize isolated fixture runtime-security-evidence.json matching dataset coverage
	cov := doc.ProductProgress.GlobalRuntimeCoveragePercent
	writeJSON(runtimeSecurityEvidencePath, RuntimeSecurityEvidence{
		SchemaVersion:         1,
		Status:                "measured",
		Reason:                "isolated fixture evidence",
		SourceCommit:          doc.ReconciledMainCommit,
		GlobalCoveragePercent: &cov,
	})

	// Synthesize isolated fixture work/graph.json matching dataset total/accepted unit counts
	nodes := make([]WorkNode, 0, doc.ProductProgress.WorkGraphTotalUnits)
	for i := 0; i < doc.ProductProgress.WorkGraphTotalUnits; i++ {
		status := "IN_PROGRESS"
		if i < doc.ProductProgress.WorkGraphAcceptedUnits {
			status = "ACCEPTED"
		}
		nodes = append(nodes, WorkNode{
			ID:     fmt.Sprintf("NODE-%03d", i+1),
			Title:  "Fixture Node",
			Type:   "task",
			Status: status,
		})
	}
	writeJSON(graphPath, WorkGraph{
		SchemaVersion: 1,
		GraphKind:     "engineering-work-graph",
		Nodes:         nodes,
	})

	allRows := append(append([]CertificationObligationRow{}, doc.EngagedObligations...), doc.BoundedPreparations...)

	// Materialize minimal canonical spec files, cited code files, and synthetic Go/MJS test files
	// containing ONLY the declared verified_test_symbols so A05 symbol audits run fast and isolated.
	seenSpecs := map[string]bool{}
	seenCode := map[string]bool{}
	goTestSyms := map[string]map[string]map[string]bool{}
	jsTestSyms := map[string]map[string]bool{}

	for _, r := range allRows {
		if !seenSpecs[r.SpecPath] {
			seenSpecs[r.SpecPath] = true
			target := filepath.Join(tmp, filepath.FromSlash(r.SpecPath))
			if err := os.MkdirAll(filepath.Dir(target), 0o750); err != nil {
				t.Fatalf("mkdir spec: %v", err)
			}
			if err := os.WriteFile(target, []byte("# spec\n"), 0o600); err != nil {
				t.Fatalf("write spec: %v", err)
			}
		}
		if r.Status != "COMPLETE" {
			continue
		}
		codePaths, err := expandCitedPaths(r.Code)
		if err != nil {
			t.Fatalf("expand code for %s: %v", r.ID, err)
		}
		for _, cp := range codePaths {
			if seenCode[cp] {
				continue
			}
			seenCode[cp] = true
			target := filepath.Join(tmp, filepath.FromSlash(cp))
			if err := os.MkdirAll(filepath.Dir(target), 0o750); err != nil {
				t.Fatalf("mkdir code: %v", err)
			}
			if err := os.WriteFile(target, []byte("// fixture code\n"), 0o600); err != nil {
				t.Fatalf("write code: %v", err)
			}
		}
		testPaths, err := expandCitedPaths(r.Tests)
		if err != nil {
			t.Fatalf("expand tests for %s: %v", r.ID, err)
		}
		for _, tp := range testPaths {
			if strings.HasSuffix(tp, ".go") {
				if goTestSyms[tp] == nil {
					goTestSyms[tp] = map[string]map[string]bool{}
				}
			} else if strings.HasSuffix(tp, ".mjs") || strings.HasSuffix(tp, ".js") {
				if jsTestSyms[tp] == nil {
					jsTestSyms[tp] = map[string]bool{}
				}
			}
		}
		for _, symEntry := range r.VerifiedTestSymbols {
			parts := strings.SplitN(symEntry, "::", 2)
			if len(parts) != 2 {
				continue
			}
			rel, sym := parts[0], parts[1]
			if strings.HasSuffix(rel, ".go") {
				if goTestSyms[rel] == nil {
					goTestSyms[rel] = map[string]map[string]bool{}
				}
				parent, sub := sym, ""
				if idx := strings.IndexByte(sym, '/'); idx >= 0 {
					parent, sub = sym[:idx], sym[idx+1:]
				}
				if goTestSyms[rel][parent] == nil {
					goTestSyms[rel][parent] = map[string]bool{}
				}
				if sub != "" {
					goTestSyms[rel][parent][sub] = true
				}
			} else if strings.HasSuffix(rel, ".mjs") || strings.HasSuffix(rel, ".js") {
				if jsTestSyms[rel] == nil {
					jsTestSyms[rel] = map[string]bool{}
				}
				jsTestSyms[rel][sym] = true
			}
		}
	}

	for rel, funcs := range goTestSyms {
		var sb strings.Builder
		sb.WriteString("package fixture\n\nimport \"testing\"\n\n")
		sb.WriteString("// TestCommentOnlyFake is only in a comment and must NOT count as a Go test symbol.\n")
		sb.WriteString("func helperNonTestFunc() {}\n\n")
		names := make([]string, 0, len(funcs))
		for fn := range funcs {
			names = append(names, fn)
		}
		sort.Strings(names)
		for _, fn := range names {
			sb.WriteString("func " + fn + "(t *testing.T) {\n")
			subs := make([]string, 0, len(funcs[fn]))
			for sub := range funcs[fn] {
				subs = append(subs, sub)
			}
			sort.Strings(subs)
			for _, sub := range subs {
				sb.WriteString(fmt.Sprintf("\tt.Run(%q, func(t *testing.T) {})\n", sub))
			}
			sb.WriteString("}\n")
		}
		target := filepath.Join(tmp, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(target), 0o750); err != nil {
			t.Fatalf("mkdir go test: %v", err)
		}
		if err := os.WriteFile(target, []byte(sb.String()), 0o600); err != nil {
			t.Fatalf("write go test: %v", err)
		}
	}

	for rel, syms := range jsTestSyms {
		var sb strings.Builder
		sb.WriteString("import test from \"node:test\";\n")
		sb.WriteString("// test(\"comment-only-js-fake\", () => {});\n")
		sb.WriteString("const fakeMention = 'test(\"string-only-js-fake\", () => {})';\n")
		names := make([]string, 0, len(syms))
		for s := range syms {
			names = append(names, s)
		}
		sort.Strings(names)
		for _, s := range names {
			sb.WriteString(fmt.Sprintf("test(%q, () => {});\n", s))
		}
		target := filepath.Join(tmp, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(target), 0o750); err != nil {
			t.Fatalf("mkdir js test: %v", err)
		}
		if err := os.WriteFile(target, []byte(sb.String()), 0o600); err != nil {
			t.Fatalf("write js test: %v", err)
		}
	}

	// Create a non-spec file inside repo root to test traversal escape rejection
	if err := os.WriteFile(filepath.Join(tmp, "README.md"), []byte("# readme\n"), 0o600); err != nil {
		t.Fatalf("write README: %v", err)
	}
	return tmp
}

func TestCertificationMatrixAudit_LiveRepositoryPasses(t *testing.T) {
	// Verify full cross-file audit against the self-contained fixture (keeps code unit tests
	// decoupled from live ledger.json / runtime-security-evidence.json during E2E fault injection),
	// AND verify live dataset + Markdown + canonical spec paths + real Go AST / MJS test symbols on disk.
	tmp := stageCertificationMatrixFixture(t)
	summary, err := runCertificationMatrixAudit(tmp)
	if err != nil {
		t.Fatalf("expected staged full certification matrix audit to pass, got: %v", err)
	}
	if summary.Status != "PASS" {
		t.Fatalf("expected status PASS, got %s", summary.Status)
	}
	if summary.EngagedCapabilities < 35 || summary.EngagedObligations < 324 {
		t.Fatalf("expected at least 35 CAPs / 324 obligations, got %d / %d", summary.EngagedCapabilities, summary.EngagedObligations)
	}
	if summary.BoundedPrepCapabilities != 2 || summary.BoundedPrepObligations != 17 {
		t.Fatalf("expected 2 bounded preps / 17 obligations, got %d / %d", summary.BoundedPrepCapabilities, summary.BoundedPrepObligations)
	}
	if summary.VerifiedSpecPaths < 37 || summary.VerifiedCodeFiles < 40 || summary.VerifiedTestFiles < 100 || summary.VerifiedTestSymbols < 266 {
		t.Fatalf("unexpected A05 proof counters: %+v", summary)
	}
	if summary.EngagedBlockerBreakdown.Total() != summary.EngagedBlocked {
		t.Fatalf("A08 blocker breakdown mismatch: %+v vs blocked=%d", summary.EngagedBlockerBreakdown, summary.EngagedBlocked)
	}

	// Verify live repository dataset, Markdown parity, canonical spec paths, real Git commits,
	// and real on-disk Go AST + node:test MJS symbols across product-runtime/**!
	root := certMatrixRepoRoot(t)
	liveSummary, err := runCertificationMatrixAuditWithOptions(root, certificationMatrixAuditOptions{
		checkLedger:           false,
		checkSecurityEvidence: false,
		checkWorkGraph:        false,
		checkTestSymbols:      true,
		checkGitCommits:       true,
	})
	if err != nil {
		t.Fatalf("expected live repository certification matrix + real disk AST/MJS symbol audit to pass, got: %v", err)
	}
	if liveSummary.Status != "PASS" || liveSummary.VerifiedSpecPaths < 37 || liveSummary.VerifiedTestSymbols < 266 {
		t.Fatalf("unexpected live summary: %+v", liveSummary)
	}
}

func TestCertificationMatrixAudit_TamperRejection(t *testing.T) {
	mutateJSON := func(t *testing.T, fn func(*CertificationObligationsDataset)) string {
		t.Helper()
		tmp := stageCertificationMatrixFixture(t)
		p := filepath.Join(tmp, filepath.FromSlash(certificationObligationsJSONPath))
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatalf("read json: %v", err)
		}
		var doc CertificationObligationsDataset
		if err := json.Unmarshal(b, &doc); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		fn(&doc)
		out, err := json.MarshalIndent(doc, "", "  ")
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		if err := os.WriteFile(p, append(out, '\n'), 0o600); err != nil {
			t.Fatalf("write json: %v", err)
		}
		return tmp
	}

	mutateMD := func(t *testing.T, fn func(string) string) string {
		t.Helper()
		tmp := stageCertificationMatrixFixture(t)
		mp := filepath.Join(tmp, filepath.FromSlash(certificationMatrixMarkdownPath))
		b, err := os.ReadFile(mp)
		if err != nil {
			t.Fatalf("read md: %v", err)
		}
		orig := string(b)
		mutated := fn(orig)
		if mutated == orig {
			t.Fatalf("test setup error: mutateMD produced no change")
		}
		if err := os.WriteFile(mp, []byte(mutated), 0o600); err != nil {
			t.Fatalf("write md: %v", err)
		}
		return tmp
	}

	findCompleteIdx := func(doc *CertificationObligationsDataset, suffix string) int {
		for i, ob := range doc.EngagedObligations {
			if ob.Status == "COMPLETE" && len(ob.VerifiedTestSymbols) > 0 && strings.HasSuffix(strings.SplitN(ob.VerifiedTestSymbols[0], "::", 2)[0], suffix) {
				return i
			}
		}
		return -1
	}
	findBlockedIdx := func(doc *CertificationObligationsDataset) int {
		for i, ob := range doc.EngagedObligations {
			if ob.Status == "BLOCKED" {
				return i
			}
		}
		return -1
	}

	t.Run("rejects_dropping_blocked_from_strict_denominator", func(t *testing.T) {
		tmp := mutateJSON(t, func(doc *CertificationObligationsDataset) {
			doc.CapabilityDashboard[0].StrictCompletenessPercent = doc.CapabilityDashboard[0].ActionableCompletenessPercent
		})
		if _, err := runCertificationMatrixAudit(tmp); err == nil || !strings.Contains(err.Error(), "strict_completeness_percent") {
			t.Fatalf("expected strict_completeness_percent failure, got: %v", err)
		}
	})

	t.Run("rejects_unrounded_float_tolerance_p3_1", func(t *testing.T) {
		tmp := mutateJSON(t, func(doc *CertificationObligationsDataset) {
			doc.EngagedSummary.StrictCompletenessPercent += 0.0049
		})
		if _, err := runCertificationMatrixAudit(tmp); err == nil || !strings.Contains(err.Error(), "strict_completeness_percent") {
			t.Fatalf("expected strict 2-decimal precision rejection, got: %v", err)
		}
	})

	t.Run("rejects_duplicate_obligation_id", func(t *testing.T) {
		tmp := mutateJSON(t, func(doc *CertificationObligationsDataset) {
			doc.EngagedObligations[1].ID = doc.EngagedObligations[0].ID
		})
		if _, err := runCertificationMatrixAudit(tmp); err == nil || !strings.Contains(err.Error(), "duplicate obligation id") {
			t.Fatalf("expected duplicate obligation id failure, got: %v", err)
		}
	})

	t.Run("rejects_nonexistent_spec_path_regression", func(t *testing.T) {
		tmp := mutateJSON(t, func(doc *CertificationObligationsDataset) {
			doc.EngagedObligations[0].SpecPath = "cmdr-product-spec/07-investigate/modules/nonexistent-dir/event-search.md"
			doc.EngagedObligations[0].SpecRef = doc.EngagedObligations[0].SpecPath + "#§1"
		})
		if _, err := runCertificationMatrixAudit(tmp); err == nil || !strings.Contains(err.Error(), "non-existent canonical spec file") {
			t.Fatalf("expected non-existent canonical spec file failure, got: %v", err)
		}
	})

	t.Run("rejects_spec_path_dotdot_traversal_escape_p2_1", func(t *testing.T) {
		tmp := mutateJSON(t, func(doc *CertificationObligationsDataset) {
			doc.EngagedObligations[0].SpecPath = "cmdr-product-spec/../README.md"
			doc.EngagedObligations[0].SpecRef = "cmdr-product-spec/../README.md#§1"
		})
		if _, err := runCertificationMatrixAudit(tmp); err == nil || !strings.Contains(err.Error(), "clean canonical path") {
			t.Fatalf("expected spec_path traversal rejection, got: %v", err)
		}
	})

	t.Run("rejects_whitespace_padded_cap_inv_112_smuggling_p2_1", func(t *testing.T) {
		tmp := mutateJSON(t, func(doc *CertificationObligationsDataset) {
			smuggled := doc.BoundedPreparations[0]
			smuggled.Cap = " CAP-INV-112 "
			doc.EngagedObligations = append(doc.EngagedObligations, smuggled)
			doc.BoundedPreparations = doc.BoundedPreparations[1:]
		})
		if _, err := runCertificationMatrixAudit(tmp); err == nil || !strings.Contains(err.Error(), "invalid cap") {
			t.Fatalf("expected whitespace-padded cap rejection, got: %v", err)
		}
	})

	t.Run("rejects_inflating_bounded_prep_into_engaged", func(t *testing.T) {
		tmp := mutateJSON(t, func(doc *CertificationObligationsDataset) {
			doc.EngagedObligations = append(doc.EngagedObligations, doc.BoundedPreparations[0])
			doc.BoundedPreparations = doc.BoundedPreparations[1:]
		})
		if _, err := runCertificationMatrixAudit(tmp); err == nil || !strings.Contains(err.Error(), "must not be counted inside engaged_obligations") {
			t.Fatalf("expected bounded prep inflation rejection, got: %v", err)
		}
	})

	t.Run("a05_rejects_nonexistent_go_test_symbol_and_comment_or_helper_spoof", func(t *testing.T) {
		tmp := mutateJSON(t, func(doc *CertificationObligationsDataset) {
			idx := findCompleteIdx(doc, ".go")
			file := strings.SplitN(doc.EngagedObligations[idx].VerifiedTestSymbols[0], "::", 2)[0]
			doc.EngagedObligations[idx].VerifiedTestSymbols = []string{file + "::TestDoesNotExistAtAll"}
		})
		if _, err := runCertificationMatrixAudit(tmp); err == nil || !strings.Contains(err.Error(), "not found as top-level") {
			t.Fatalf("expected nonexistent Go test symbol rejection, got: %v", err)
		}

		tmpComment := mutateJSON(t, func(doc *CertificationObligationsDataset) {
			idx := findCompleteIdx(doc, ".go")
			file := strings.SplitN(doc.EngagedObligations[idx].VerifiedTestSymbols[0], "::", 2)[0]
			doc.EngagedObligations[idx].VerifiedTestSymbols = []string{file + "::TestCommentOnlyFake"}
		})
		if _, err := runCertificationMatrixAudit(tmpComment); err == nil || !strings.Contains(err.Error(), "not found as top-level") {
			t.Fatalf("expected comment-only Go symbol spoof rejection, got: %v", err)
		}

		tmpHelper := mutateJSON(t, func(doc *CertificationObligationsDataset) {
			idx := findCompleteIdx(doc, ".go")
			file := strings.SplitN(doc.EngagedObligations[idx].VerifiedTestSymbols[0], "::", 2)[0]
			doc.EngagedObligations[idx].VerifiedTestSymbols = []string{file + "::helperNonTestFunc"}
		})
		if _, err := runCertificationMatrixAudit(tmpHelper); err == nil || !strings.Contains(err.Error(), "not found as top-level") {
			t.Fatalf("expected non-test Go helper symbol rejection, got: %v", err)
		}
	})

	t.Run("a05_rejects_nonexistent_js_mjs_test_symbol_and_comment_or_string_spoof", func(t *testing.T) {
		tmp := mutateJSON(t, func(doc *CertificationObligationsDataset) {
			idx := findCompleteIdx(doc, ".mjs")
			file := strings.SplitN(doc.EngagedObligations[idx].VerifiedTestSymbols[0], "::", 2)[0]
			doc.EngagedObligations[idx].VerifiedTestSymbols = []string{file + "::nonexistent-mjs-test"}
		})
		if _, err := runCertificationMatrixAudit(tmp); err == nil || !strings.Contains(err.Error(), "node:test symbol") {
			t.Fatalf("expected nonexistent MJS test symbol rejection, got: %v", err)
		}

		tmpComment := mutateJSON(t, func(doc *CertificationObligationsDataset) {
			idx := findCompleteIdx(doc, ".mjs")
			file := strings.SplitN(doc.EngagedObligations[idx].VerifiedTestSymbols[0], "::", 2)[0]
			doc.EngagedObligations[idx].VerifiedTestSymbols = []string{file + "::comment-only-js-fake"}
		})
		if _, err := runCertificationMatrixAudit(tmpComment); err == nil || !strings.Contains(err.Error(), "node:test symbol") {
			t.Fatalf("expected comment-only MJS symbol spoof rejection, got: %v", err)
		}

		tmpStr := mutateJSON(t, func(doc *CertificationObligationsDataset) {
			idx := findCompleteIdx(doc, ".mjs")
			file := strings.SplitN(doc.EngagedObligations[idx].VerifiedTestSymbols[0], "::", 2)[0]
			doc.EngagedObligations[idx].VerifiedTestSymbols = []string{file + "::string-only-js-fake"}
		})
		if _, err := runCertificationMatrixAudit(tmpStr); err == nil || !strings.Contains(err.Error(), "node:test symbol") {
			t.Fatalf("expected string-literal MJS symbol spoof rejection, got: %v", err)
		}
	})

	t.Run("a05_rejects_symbol_outside_cited_tests_wildcards_and_missing_proof_fields", func(t *testing.T) {
		tmpUnbound := mutateJSON(t, func(doc *CertificationObligationsDataset) {
			idx := findCompleteIdx(doc, ".go")
			doc.EngagedObligations[idx].VerifiedTestSymbols = []string{"product-runtime/other/unbound_test.go::TestFoo"}
		})
		if _, err := runCertificationMatrixAudit(tmpUnbound); err == nil || !strings.Contains(err.Error(), "is not listed in row.tests") {
			t.Fatalf("expected unbound symbol file rejection, got: %v", err)
		}

		tmpWildcard := mutateJSON(t, func(doc *CertificationObligationsDataset) {
			idx := findCompleteIdx(doc, ".go")
			doc.EngagedObligations[idx].Code = "product-runtime/studio-catalog/*.go"
		})
		if _, err := runCertificationMatrixAudit(tmpWildcard); err == nil || !strings.Contains(err.Error(), "wildcard") {
			t.Fatalf("expected wildcard code path rejection, got: %v", err)
		}

		tmpNoSyms := mutateJSON(t, func(doc *CertificationObligationsDataset) {
			idx := findCompleteIdx(doc, ".go")
			doc.EngagedObligations[idx].VerifiedTestSymbols = nil
		})
		if _, err := runCertificationMatrixAudit(tmpNoSyms); err == nil || !strings.Contains(err.Error(), "verified_test_symbols") {
			t.Fatalf("expected empty verified_test_symbols rejection, got: %v", err)
		}

		tmpPlaceholderEB := mutateJSON(t, func(doc *CertificationObligationsDataset) {
			idx := findCompleteIdx(doc, ".go")
			doc.EngagedObligations[idx].ExpectedBehavior = "verified"
		})
		if _, err := runCertificationMatrixAudit(tmpPlaceholderEB); err == nil || !strings.Contains(err.Error(), "expected_behavior") {
			t.Fatalf("expected placeholder expected_behavior rejection, got: %v", err)
		}

		tmpPosNeg := mutateJSON(t, func(doc *CertificationObligationsDataset) {
			idx := findCompleteIdx(doc, ".go")
			doc.EngagedObligations[idx].PositiveNegativeVerified = false
		})
		if _, err := runCertificationMatrixAudit(tmpPosNeg); err == nil || !strings.Contains(err.Error(), "positive_negative_verified") {
			t.Fatalf("expected positive_negative_verified=false rejection, got: %v", err)
		}

		tmpBadCommit := mutateJSON(t, func(doc *CertificationObligationsDataset) {
			idx := findCompleteIdx(doc, ".go")
			doc.EngagedObligations[idx].AuditedCommit = "short-sha"
		})
		if _, err := runCertificationMatrixAudit(tmpBadCommit); err == nil || !strings.Contains(err.Error(), "audited_commit") {
			t.Fatalf("expected invalid audited_commit rejection, got: %v", err)
		}
	})

	t.Run("a05_rejects_nonexistent_audited_commit_in_real_git_repo", func(t *testing.T) {
		tmp := mutateJSON(t, func(doc *CertificationObligationsDataset) {
			idx := findCompleteIdx(doc, ".go")
			doc.EngagedObligations[idx].AuditedCommit = "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef"
		})
		cmdInit := exec.Command("git", "-C", tmp, "init", "-q")
		if out, err := cmdInit.CombinedOutput(); err != nil {
			t.Fatalf("git init fixture: %v (%s)", err, string(out))
		}
		if _, err := runCertificationMatrixAudit(tmp); err == nil || !strings.Contains(err.Error(), "not present in git history") {
			t.Fatalf("expected nonexistent audited_commit git failure, got: %v", err)
		}
	})

	t.Run("a08_rejects_deprecated_external_blocked_invalid_categories_and_rollup_tamper", func(t *testing.T) {
		tmpLegacy := mutateJSON(t, func(doc *CertificationObligationsDataset) {
			idx := findBlockedIdx(doc)
			doc.EngagedObligations[idx].Status = "EXTERNAL_BLOCKED"
		})
		if _, err := runCertificationMatrixAudit(tmpLegacy); err == nil || !strings.Contains(err.Error(), "EXTERNAL_BLOCKED") {
			t.Fatalf("expected deprecated EXTERNAL_BLOCKED rejection, got: %v", err)
		}

		tmpBadCat := mutateJSON(t, func(doc *CertificationObligationsDataset) {
			idx := findBlockedIdx(doc)
			doc.EngagedObligations[idx].BlockerCategory = "BOGUS_CATEGORY"
		})
		if _, err := runCertificationMatrixAudit(tmpBadCat); err == nil || !strings.Contains(err.Error(), "invalid blocker_category") {
			t.Fatalf("expected invalid blocker_category rejection, got: %v", err)
		}

		tmpNoOwner := mutateJSON(t, func(doc *CertificationObligationsDataset) {
			idx := findBlockedIdx(doc)
			doc.EngagedObligations[idx].BlockerOwnerRefs = nil
		})
		if _, err := runCertificationMatrixAudit(tmpNoOwner); err == nil || !strings.Contains(err.Error(), "blocker_owner_refs") {
			t.Fatalf("expected empty blocker_owner_refs rejection, got: %v", err)
		}

		tmpBadBreakdown := mutateJSON(t, func(doc *CertificationObligationsDataset) {
			doc.EngagedSummary.BlockerBreakdown.InternalDependencyPending++
			doc.EngagedSummary.BlockerBreakdown.ProductDecisionPending--
		})
		if _, err := runCertificationMatrixAudit(tmpBadBreakdown); err == nil || !strings.Contains(err.Error(), "blocker_breakdown") {
			t.Fatalf("expected tampered blocker_breakdown rejection, got: %v", err)
		}

		tmpMDTamper := mutateMD(t, func(s string) string {
			return strings.Replace(s, "| `INTERNAL_DEPENDENCY_PENDING` | 28 | 2 | 30 | 45.45% |", "| `INTERNAL_DEPENDENCY_PENDING` | 0 | 0 | 0 | 0.00% |", 1)
		})
		if _, err := runCertificationMatrixAudit(tmpMDTamper); err == nil || !strings.Contains(err.Error(), "A08 blocker taxonomy rollup row") {
			t.Fatalf("expected tampered Markdown A08 rollup rejection, got: %v", err)
		}
	})

	t.Run("rejects_tampered_product_progress_and_forbidden_overclaims", func(t *testing.T) {
		tmp := mutateJSON(t, func(doc *CertificationObligationsDataset) {
			doc.ProductProgress.CapabilitiesFullyVerifiedUnbounded = 1
		})
		if _, err := runCertificationMatrixAudit(tmp); err == nil || !strings.Contains(err.Error(), "capabilities_fully_verified_unbounded") {
			t.Fatalf("expected unbounded counter rejection, got: %v", err)
		}
		for _, forbidden := range []string{"100.0%", "100.00%", "100%", "WCAG 2.2 AA Certified", "search-and-hunting"} {
			tmpF := mutateMD(t, func(s string) string {
				return s + "\nFake claim: " + forbidden + "\n"
			})
			if _, err := runCertificationMatrixAudit(tmpF); err == nil || !strings.Contains(err.Error(), "forbidden overclaim") {
				t.Fatalf("expected forbidden overclaim rejection for %q, got: %v", forbidden, err)
			}
		}
	})

	t.Run("rejects_tampered_markdown_obligation_and_dashboard_rows", func(t *testing.T) {
		baseTmp := stageCertificationMatrixFixture(t)
		rawJSON, err := os.ReadFile(filepath.Join(baseTmp, filepath.FromSlash(certificationObligationsJSONPath)))
		if err != nil {
			t.Fatalf("read staged dataset: %v", err)
		}
		var doc CertificationObligationsDataset
		if err := json.Unmarshal(rawJSON, &doc); err != nil {
			t.Fatalf("unmarshal staged dataset: %v", err)
		}
		var obl10406 CertificationObligationRow
		for _, ob := range doc.EngagedObligations {
			if ob.ID == "OBL-INV-104-06" {
				obl10406 = ob
				break
			}
		}
		oldOblPrefix := fmt.Sprintf("| `%s` | `%s` | `%s` | %s | `%s` |", obl10406.ID, obl10406.Cap, obl10406.SpecRef, obl10406.Summary, obl10406.Status)
		newOblPrefix := fmt.Sprintf("| `%s` | `%s` | `%s` | %s | `PARTIAL` |", obl10406.ID, obl10406.Cap, obl10406.SpecRef, obl10406.Summary)
		tmp := mutateMD(t, func(s string) string {
			return strings.Replace(s, oldOblPrefix, newOblPrefix, 1)
		})
		if _, err := runCertificationMatrixAudit(tmp); err == nil || !strings.Contains(err.Error(), "atomic obligation row") {
			t.Fatalf("expected tampered Markdown obligation status rejection, got: %v", err)
		}

		es := doc.EngagedSummary
		oldTotal := fmt.Sprintf("**%d/%d (%.2f%%)**", es.Complete, es.ActionableObligations, es.ActionableCompletenessPercent)
		if es.ActionableObligations > 0 && es.Complete == es.ActionableObligations {
			oldTotal = fmt.Sprintf("**%d/%d (all actionable)**", es.Complete, es.ActionableObligations)
		}
		tmp3 := mutateMD(t, func(s string) string {
			return strings.Replace(s, oldTotal, "**999/999 (99.99%)**", 1)
		})
		if _, err := runCertificationMatrixAudit(tmp3); err == nil || !strings.Contains(err.Error(), "total engaged summary row") {
			t.Fatalf("expected tampered Markdown total row rejection, got: %v", err)
		}
	})

	t.Run("traceability_mode_isolates_security_dimension_while_full_cli_fails_closed", func(t *testing.T) {
		tmp := stageCertificationMatrixFixture(t)
		evPath := filepath.Join(tmp, filepath.FromSlash(runtimeSecurityEvidencePath))
		if err := os.WriteFile(evPath, []byte("{corrupt json\n"), 0o600); err != nil {
			t.Fatalf("corrupt security evidence: %v", err)
		}
		if _, err := runCertificationMatrixAudit(tmp); err == nil || !strings.Contains(err.Error(), "runtime security evidence") {
			t.Fatalf("expected full CLI audit to fail closed on corrupt runtime-security-evidence.json, got: %v", err)
		}
		traceSummary, err := runCertificationMatrixAuditForTraceability(tmp)
		if err != nil || traceSummary.Status != "PASS" {
			t.Fatalf("expected traceability-scoped audit to remain isolated from security-owned evidence, got summary=%+v err=%v", traceSummary, err)
		}
	})
}
