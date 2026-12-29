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

func runFixtureGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	full := append([]string{"-C", dir}, args...)
	cmd := exec.Command("git", full...)
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Fixture",
		"GIT_AUTHOR_EMAIL=fixture@cmdr.local",
		"GIT_COMMITTER_NAME=Fixture",
		"GIT_COMMITTER_EMAIL=fixture@cmdr.local",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
	}
	return strings.TrimSpace(string(out))
}

func stageCertificationMatrixFixture(t *testing.T) string {
	t.Helper()
	repoRoot := certMatrixRepoRoot(t)
	tmp := t.TempDir()

	// Initialize a real 1-commit git repo so fail-closed git ancestry verification runs on every fixture test.
	runFixtureGit(t, tmp, "init", "-q")
	if err := os.WriteFile(filepath.Join(tmp, "README.md"), []byte("# readme\n"), 0o600); err != nil {
		t.Fatalf("write README: %v", err)
	}
	runFixtureGit(t, tmp, "add", "README.md")
	runFixtureGit(t, tmp, "commit", "-q", "-m", "fixture base")
	fixtureCommit := runFixtureGit(t, tmp, "rev-parse", "HEAD")

	raw, err := os.ReadFile(filepath.Join(repoRoot, filepath.FromSlash(certificationObligationsJSONPath)))
	if err != nil {
		t.Fatalf("read dataset: %v", err)
	}
	var doc CertificationObligationsDataset
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("unmarshal dataset: %v", err)
	}

	// Rebind audited_commit, reconciled_main_commit & normative_review in the isolated fixture to the real fixture commit
	oldMainCommit := doc.ReconciledMainCommit
	doc.SchemaVersion = 3
	doc.ReconciledMainCommit = fixtureCommit
	for i := range doc.EngagedObligations {
		if doc.EngagedObligations[i].Status == "COMPLETE" {
			doc.EngagedObligations[i].AuditedCommit = fixtureCommit
		}
	}
	for i := range doc.BoundedPreparations {
		if doc.BoundedPreparations[i].Status == "COMPLETE" {
			doc.BoundedPreparations[i].AuditedCommit = fixtureCommit
		}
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

	rawMD, err := os.ReadFile(filepath.Join(repoRoot, filepath.FromSlash(certificationMatrixMarkdownPath)))
	if err != nil {
		t.Fatalf("read markdown: %v", err)
	}
	mdFixed := strings.ReplaceAll(string(rawMD), oldMainCommit, fixtureCommit)
	mdDst := filepath.Join(tmp, filepath.FromSlash(certificationMatrixMarkdownPath))
	if err := os.MkdirAll(filepath.Dir(mdDst), 0o750); err != nil {
		t.Fatalf("mkdir md: %v", err)
	}
	if err := os.WriteFile(mdDst, []byte(mdFixed), 0o600); err != nil {
		t.Fatalf("write md: %v", err)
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
			if err := os.WriteFile(target, []byte("package fixture\nfunc TestProductionNotATest(t any) {}\n"), 0o600); err != nil {
				t.Fatalf("write code: %v", err)
			}
		}
		testPaths, err := expandCitedPaths(r.Tests)
		if err != nil {
			t.Fatalf("expand tests for %s: %v", r.ID, err)
		}
		for _, tp := range testPaths {
			if strings.HasSuffix(tp, "_test.go") {
				if goTestSyms[tp] == nil {
					goTestSyms[tp] = map[string]map[string]bool{}
				}
			} else if strings.HasSuffix(tp, ".test.mjs") || strings.HasSuffix(tp, ".test.js") {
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
			if strings.HasSuffix(rel, "_test.go") {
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
			} else if strings.HasSuffix(rel, ".test.mjs") || strings.HasSuffix(rel, ".test.js") {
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
		sb.WriteString("func helperNonTestFunc() {}\n")
		sb.WriteString("func TestWrongSignature(x int) string { return \"\" }\n")
		sb.WriteString("func TestMain(m *testing.M) {}\n")
		sb.WriteString("func Testlowercase(t *testing.T) {}\n")
		sb.WriteString("func TestBodyless(t *testing.T)\n")
		sb.WriteString("func TestEmptyBodyFake(t *testing.T) {}\n")
		sb.WriteString("func TestNoAssertFake(t *testing.T) { x := 1 + 1; _ = x }\n")
		sb.WriteString("func TestDeadIfFalseFake(t *testing.T) { if false { t.Fatal(\"dead\") } }\n")
		sb.WriteString("func TestUncalledClosureFake(t *testing.T) { _ = func() { t.Fatal(\"uncalled\") } }\n")
		sb.WriteString("func TestUncondSkipFake(t *testing.T) { t.Skip(\"later\"); if t.Name() == \"\" { t.Fatal(\"unreachable\") } }\n")
		sb.WriteString("func TestSubtestSkipFake(t *testing.T) { t.Run(\"sub\", func(t *testing.T) { t.Skip(\"later\"); if t.Name() == \"\" { t.Fatal(\"unreachable\") } }) }\n")
		sb.WriteString("type fakeRunner struct{}\nfunc (fakeRunner) Run(name string, x int) {}\n\n")
		names := make([]string, 0, len(funcs))
		for fn := range funcs {
			names = append(names, fn)
		}
		sort.Strings(names)
		for _, fn := range names {
			sb.WriteString("func " + fn + "(t *testing.T) {\n")
			sb.WriteString("\tvar svc fakeRunner\n\tsvc.Run(\"spoof-non-testing-run\", 1)\n")
			sb.WriteString("\tif t.Name() == \"\" {\n\t\tt.Fatal(\"fixture assertion\")\n\t}\n")
			subs := make([]string, 0, len(funcs[fn]))
			for sub := range funcs[fn] {
				subs = append(subs, sub)
			}
			sort.Strings(subs)
			for _, sub := range subs {
				sb.WriteString(fmt.Sprintf("\tt.Run(%q, func(t *testing.T) { if t.Name() == \"\" { t.Fatal(\"subtest assertion\") } })\n", sub))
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
		sb.WriteString("import assert from \"node:assert/strict\";\n")
		sb.WriteString("// test(\"comment-only-js-fake\", () => { assert.ok(true); });\n")
		sb.WriteString("const fakeMention = 'test(\"string-only-js-fake\", () => { assert.ok(true); })';\n")
		sb.WriteString("const reSpoof = /'/; const afterRe = 'test(\"regex-desync-spoof\", () => { assert.ok(true); })';\n")
		sb.WriteString("const tmplSpoof = `a ${`b`} test(\"template-desync-spoof\", () => { assert.ok(true); })`;\n")
		sb.WriteString("test(\"skipped-js-test\", { skip: true }, () => { assert.ok(true); });\n")
		sb.WriteString("test(\"todo-js-test\", { todo: 'later' }, () => { assert.ok(true); });\n")
		sb.WriteString("const skipOpts = { skip: true };\n")
		sb.WriteString("test(\"unresolved-opts-js-spoof\", skipOpts, () => { assert.ok(true); });\n")
		sb.WriteString("test(\"one-arg-js-spoof\");\n")
		sb.WriteString("new test(\"ctor-js-spoof\", () => { assert.ok(true); });\n")
		sb.WriteString("test(\"empty-body-js-fake\", () => {});\n")
		sb.WriteString("test(\"no-assert-js-fake\", () => { const a = 1 + 1; return a; });\n")
		sb.WriteString("test(\"dead-if-false-js-fake\", () => { if (false) { assert.ok(true); } });\n")
		sb.WriteString("test(\"uncalled-arrow-js-fake\", () => { const f = () => { assert.ok(true); }; });\n")
		sb.WriteString("test(\"unused-t-assert-js-fake\", (t) => { const unused = t.assert; });\n")
		sb.WriteString("test(\"unused-t-assert-prop-js-fake\", (t) => { const fn = t.assert.ok; });\n")
		sb.WriteString("test(\"uncond-skip-js-fake\", (t) => { t.skip(\"later\"); assert.ok(true); });\n")
		sb.WriteString("test(\"expr-arrow-skip-js-fake\", (t) => t.skip(\"later\"));\n")
		sb.WriteString("test(\"subtest-skip-js-fake\", async (t) => { await t.test(\"child\", { skip: true }, () => { assert.ok(true); }); });\n")
		names := make([]string, 0, len(syms))
		for s := range syms {
			names = append(names, s)
		}
		sort.Strings(names)
		for _, s := range names {
			sb.WriteString(fmt.Sprintf("test(%q, () => { assert.ok(true); });\n", s))
		}
		target := filepath.Join(tmp, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(target), 0o750); err != nil {
			t.Fatalf("mkdir js test: %v", err)
		}
		if err := os.WriteFile(target, []byte(sb.String()), 0o600); err != nil {
			t.Fatalf("write js test: %v", err)
		}
	}

	// Build schema_version=3 normative_review bound to staged spec SHA-256 hashes!
	specHashes := make(map[string]string, len(seenSpecs))
	for sp := range seenSpecs {
		dig, dErr := sha256RepoFile(tmp, sp)
		if dErr != nil {
			t.Fatalf("hash staged spec %s: %v", sp, dErr)
		}
		specHashes[sp] = dig
	}
	doc.NormativeReview = &CertificationNormativeReview{
		AuthorID:            "fixture-implementer-agent",
		ReviewerID:          "fixture-independent-l2-normative-reviewer",
		ReviewerRole:        "independent-readonly-l2-normative-auditor",
		ReviewVerdict:       "APPROVED",
		ReviewCommit:        fixtureCommit,
		ReviewedObligations: doc.EngagedSummary.TotalObligations,
		ReviewedComplete:    doc.EngagedSummary.Complete,
		SpecFileSHA256:      specHashes,
	}
	writeJSON(certificationObligationsJSONPath, doc)

	// Synthesize isolated certification-test-evidence.json bound to exact staged code+test SHA-256 digests!
	fileDigests := make(map[string]string, len(seenCode)+len(goTestSyms)+len(jsTestSyms))
	for cp := range seenCode {
		dig, dErr := sha256RepoFile(tmp, cp)
		if dErr != nil {
			t.Fatalf("hash staged code %s: %v", cp, dErr)
		}
		fileDigests[cp] = dig
	}
	for tp := range goTestSyms {
		dig, dErr := sha256RepoFile(tmp, tp)
		if dErr != nil {
			t.Fatalf("hash staged go test %s: %v", tp, dErr)
		}
		fileDigests[tp] = dig
	}
	for tp := range jsTestSyms {
		dig, dErr := sha256RepoFile(tmp, tp)
		if dErr != nil {
			t.Fatalf("hash staged js test %s: %v", tp, dErr)
		}
		fileDigests[tp] = dig
	}
	evSyms := make(map[string]CertificationSymbolExecution)
	for _, r := range allRows {
		if r.Status != "COMPLETE" {
			continue
		}
		for _, rawSym := range r.VerifiedTestSymbols {
			parts := strings.SplitN(rawSym, "::", 2)
			if len(parts) != 2 {
				continue
			}
			symFile := parts[0]
			if strings.HasSuffix(symFile, "_test.go") {
				evSyms[rawSym] = CertificationSymbolExecution{
					Runner:     "go-test-json",
					Package:    "github.com/tobianahillel-afk/cmdr/" + filepath.ToSlash(filepath.Dir(symFile)),
					Outcome:    "pass",
					FileSHA256: fileDigests[symFile],
				}
			} else {
				evSyms[rawSym] = CertificationSymbolExecution{
					Runner:     "node-test-tap",
					Outcome:    "pass",
					FileSHA256: fileDigests[symFile],
				}
			}
		}
	}
	// Stage minimal go.mod files in each Go module directory referenced by staged Go tests so unconditional module/package binding is verified (L2 P2-1)!
	goModsMap := make(map[string]bool)
	nodeSuitesMap := make(map[string]bool)
	for tp := range goTestSyms {
		parts := strings.Split(filepath.ToSlash(tp), "/")
		modDir := parts[0]
		if len(parts) >= 2 {
			modDir = parts[0] + "/" + parts[1]
		}
		if !goModsMap[modDir] {
			goModsMap[modDir] = true
			modPath := filepath.Join(tmp, filepath.FromSlash(modDir), "go.mod")
			if err := os.MkdirAll(filepath.Dir(modPath), 0o750); err != nil {
				t.Fatalf("mkdir go.mod dir: %v", err)
			}
			modContent := fmt.Sprintf("module github.com/tobianahillel-afk/cmdr/%s\n\ngo 1.26.12\n", modDir)
			if err := os.WriteFile(modPath, []byte(modContent), 0o600); err != nil {
				t.Fatalf("write go.mod %s: %v", modDir, err)
			}
		}
	}
	for tp := range jsTestSyms {
		nodeSuitesMap[tp] = true
	}
	goModRuns := make([]CertificationGoModuleRun, 0, len(goModsMap))
	for m := range goModsMap {
		goModRuns = append(goModRuns, CertificationGoModuleRun{
			ModuleDir: m, Command: fmt.Sprintf("go -C %s test -json -count=1 ./...", m), Passed: 10, Failed: 0, Skipped: 0,
		})
	}
	sort.Slice(goModRuns, func(i, j int) bool { return goModRuns[i].ModuleDir < goModRuns[j].ModuleDir })
	nodeRuns := make([]CertificationNodeSuiteRun, 0, len(nodeSuitesMap))
	for s := range nodeSuitesMap {
		nodeRuns = append(nodeRuns, CertificationNodeSuiteRun{
			TestFile: s, Command: fmt.Sprintf("node --test --test-reporter=tap %s", s), Passed: 5, Failed: 0, Skipped: 0,
		})
	}
	sort.Slice(nodeRuns, func(i, j int) bool { return nodeRuns[i].TestFile < nodeRuns[j].TestFile })

	writeJSON(certificationTestEvidencePath, CertificationTestEvidence{
		SchemaVersion:      1,
		EvidenceKind:       "certification-test-execution-evidence",
		GeneratedAt:        "2026-12-28T22:00:00Z",
		SourceCommit:       fixtureCommit,
		CodeTestTreeDigest: computeCertificationCodeTestTreeDigest(fileDigests),
		FileDigests:        fileDigests,
		GoModulesExecuted:  goModRuns,
		NodeSuitesExecuted: nodeRuns,
		VerifiedSymbols:    evSyms,
	})

	return tmp
}

func TestCertificationMatrixAudit_LiveRepositoryPasses(t *testing.T) {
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

	// Verify live repository dataset, Markdown parity, canonical spec paths, real Git ancestry,
	// and real on-disk Go AST + node:test MJS symbols across product-runtime/**!
	root := certMatrixRepoRoot(t)
	liveSummary, err := runCertificationMatrixAuditWithOptions(root, certificationMatrixAuditOptions{
		checkLedger:           false,
		checkSecurityEvidence: false,
		checkWorkGraph:        false,
		checkTestSymbols:      true,
		checkTestEvidence:     true,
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

	t.Run("rejects_nonexistent_spec_path_and_dotdot_traversal", func(t *testing.T) {
		tmp := mutateJSON(t, func(doc *CertificationObligationsDataset) {
			doc.EngagedObligations[0].SpecPath = "cmdr-product-spec/07-investigate/modules/nonexistent-dir/event-search.md"
			doc.EngagedObligations[0].SpecRef = doc.EngagedObligations[0].SpecPath + "#§1"
		})
		if _, err := runCertificationMatrixAudit(tmp); err == nil || !strings.Contains(err.Error(), "non-existent canonical spec file") {
			t.Fatalf("expected non-existent canonical spec file failure, got: %v", err)
		}
		tmpEsc := mutateJSON(t, func(doc *CertificationObligationsDataset) {
			doc.EngagedObligations[0].SpecPath = "cmdr-product-spec/../README.md"
			doc.EngagedObligations[0].SpecRef = "cmdr-product-spec/../README.md#§1"
		})
		if _, err := runCertificationMatrixAudit(tmpEsc); err == nil || !strings.Contains(err.Error(), "clean canonical path") {
			t.Fatalf("expected spec_path traversal rejection, got: %v", err)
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

	t.Run("a05_go_ast_rejects_non_test_files_bad_signatures_testmain_lowercase_bodyless_and_fake_subtests", func(t *testing.T) {
		for name, mutate := range map[string]func(*CertificationObligationsDataset){
			"nonexistent_symbol": func(doc *CertificationObligationsDataset) {
				idx := findCompleteIdx(doc, "_test.go")
				file := strings.SplitN(doc.EngagedObligations[idx].VerifiedTestSymbols[0], "::", 2)[0]
				doc.EngagedObligations[idx].VerifiedTestSymbols = []string{file + "::TestDoesNotExistAtAll"}
			},
			"comment_only": func(doc *CertificationObligationsDataset) {
				idx := findCompleteIdx(doc, "_test.go")
				file := strings.SplitN(doc.EngagedObligations[idx].VerifiedTestSymbols[0], "::", 2)[0]
				doc.EngagedObligations[idx].VerifiedTestSymbols = []string{file + "::TestCommentOnlyFake"}
			},
			"non_test_helper": func(doc *CertificationObligationsDataset) {
				idx := findCompleteIdx(doc, "_test.go")
				file := strings.SplitN(doc.EngagedObligations[idx].VerifiedTestSymbols[0], "::", 2)[0]
				doc.EngagedObligations[idx].VerifiedTestSymbols = []string{file + "::helperNonTestFunc"}
			},
			"wrong_signature": func(doc *CertificationObligationsDataset) {
				idx := findCompleteIdx(doc, "_test.go")
				file := strings.SplitN(doc.EngagedObligations[idx].VerifiedTestSymbols[0], "::", 2)[0]
				doc.EngagedObligations[idx].VerifiedTestSymbols = []string{file + "::TestWrongSignature"}
			},
			"test_main": func(doc *CertificationObligationsDataset) {
				idx := findCompleteIdx(doc, "_test.go")
				file := strings.SplitN(doc.EngagedObligations[idx].VerifiedTestSymbols[0], "::", 2)[0]
				doc.EngagedObligations[idx].VerifiedTestSymbols = []string{file + "::TestMain"}
			},
			"lowercase_test_name": func(doc *CertificationObligationsDataset) {
				idx := findCompleteIdx(doc, "_test.go")
				file := strings.SplitN(doc.EngagedObligations[idx].VerifiedTestSymbols[0], "::", 2)[0]
				doc.EngagedObligations[idx].VerifiedTestSymbols = []string{file + "::Testlowercase"}
			},
			"bodyless_decl": func(doc *CertificationObligationsDataset) {
				idx := findCompleteIdx(doc, "_test.go")
				file := strings.SplitN(doc.EngagedObligations[idx].VerifiedTestSymbols[0], "::", 2)[0]
				doc.EngagedObligations[idx].VerifiedTestSymbols = []string{file + "::TestBodyless"}
			},
			"fake_non_testing_run_subtest": func(doc *CertificationObligationsDataset) {
				idx := findCompleteIdx(doc, "_test.go")
				base := doc.EngagedObligations[idx].VerifiedTestSymbols[0]
				doc.EngagedObligations[idx].VerifiedTestSymbols = []string{base + "/spoof-non-testing-run"}
			},
			"production_go_file_not_test_go": func(doc *CertificationObligationsDataset) {
				idx := findCompleteIdx(doc, "_test.go")
				codePaths, _ := expandCitedPaths(doc.EngagedObligations[idx].Code)
				doc.EngagedObligations[idx].Tests = codePaths[0]
				doc.EngagedObligations[idx].VerifiedTestSymbols = []string{codePaths[0] + "::TestProductionNotATest"}
			},
		} {
			tmp := mutateJSON(t, mutate)
			if _, err := runCertificationMatrixAudit(tmp); err == nil {
				t.Fatalf("a05 Go AST falsification case %s unexpectedly passed", name)
			}
		}
	})

	t.Run("a05_js_mjs_rejects_comments_strings_regex_templates_skip_todo_one_arg_and_ctor_spoofs", func(t *testing.T) {
		for _, badSym := range []string{
			"nonexistent-mjs-test",
			"comment-only-js-fake",
			"string-only-js-fake",
			"regex-desync-spoof",
			"template-desync-spoof",
			"skipped-js-test",
			"todo-js-test",
			"unresolved-opts-js-spoof",
			"one-arg-js-spoof",
			"ctor-js-spoof",
		} {
			tmp := mutateJSON(t, func(doc *CertificationObligationsDataset) {
				idx := findCompleteIdx(doc, ".test.mjs")
				file := strings.SplitN(doc.EngagedObligations[idx].VerifiedTestSymbols[0], "::", 2)[0]
				doc.EngagedObligations[idx].VerifiedTestSymbols = []string{file + "::" + badSym}
			})
			if _, err := runCertificationMatrixAudit(tmp); err == nil || !strings.Contains(err.Error(), "node:test symbol") {
				t.Fatalf("expected MJS spoof %q to fail closed, got: %v", badSym, err)
			}
		}

		// Codex P2: Unbound local `test()` when only `{ describe }` is imported from "node:test" MUST fail closed,
		// while aliased `import { test as myTest } from "node:test"` resolves only `myTest(...)`!
		unboundSrc := []byte("import { describe } from \"node:test\";\nfunction test(name, cb) {}\ntest(\"not-a-node-test\", () => {});\n")
		if syms := parseNodeTestSymbols(unboundSrc); len(syms) != 0 {
			t.Fatalf("expected unbound local test() with describe-only import to yield 0 symbols, got %v", syms)
		}
		aliasedSrc := []byte("import { test as myTest } from \"node:test\";\nimport assert from \"node:assert/strict\";\nmyTest(\"aliased-active\", () => { assert.ok(true); });\nit(\"unimported-it\", () => { assert.ok(true); });\n")
		syms := parseNodeTestSymbols(aliasedSrc)
		if q, ok := syms["aliased-active"]; !ok || !q.nonEmpty || !q.hasAssertion || q.unconditionalSkip {
			t.Fatalf("expected aliased-active to be recognized with assertion, got %+v", syms)
		}
		if _, bad := syms["unimported-it"]; bad {
			t.Fatalf("expected unimported-it to be excluded, got %+v", syms)
		}
	})

	t.Run("a05_rejects_unbound_files_wildcards_boilerplate_expected_behavior_and_unverified_claims", func(t *testing.T) {
		tmpUnbound := mutateJSON(t, func(doc *CertificationObligationsDataset) {
			idx := findCompleteIdx(doc, "_test.go")
			doc.EngagedObligations[idx].VerifiedTestSymbols = []string{"product-runtime/other/unbound_test.go::TestFoo"}
		})
		if _, err := runCertificationMatrixAudit(tmpUnbound); err == nil || !strings.Contains(err.Error(), "is not listed in row.tests") {
			t.Fatalf("expected unbound symbol file rejection, got: %v", err)
		}

		tmpWildcard := mutateJSON(t, func(doc *CertificationObligationsDataset) {
			idx := findCompleteIdx(doc, "_test.go")
			doc.EngagedObligations[idx].Code = "product-runtime/studio-catalog/*.go"
		})
		if _, err := runCertificationMatrixAudit(tmpWildcard); err == nil || !strings.Contains(err.Error(), "wildcard") {
			t.Fatalf("expected wildcard code path rejection, got: %v", err)
		}

		tmpEchoSummary := mutateJSON(t, func(doc *CertificationObligationsDataset) {
			idx := findCompleteIdx(doc, "_test.go")
			doc.EngagedObligations[idx].ExpectedBehavior = doc.EngagedObligations[idx].Summary + " extra text"
		})
		if _, err := runCertificationMatrixAudit(tmpEchoSummary); err == nil || !strings.Contains(err.Error(), "echoing summary") {
			t.Fatalf("expected summary-echo expected_behavior rejection, got: %v", err)
		}

		tmpBoilerplate := mutateJSON(t, func(doc *CertificationObligationsDataset) {
			idx := findCompleteIdx(doc, "_test.go")
			doc.EngagedObligations[idx].ExpectedBehavior = "Different start — verified via positive and adversarial negative assertions against spec."
		})
		if _, err := runCertificationMatrixAudit(tmpBoilerplate); err == nil || !strings.Contains(err.Error(), "boilerplate") {
			t.Fatalf("expected boilerplate expected_behavior rejection, got: %v", err)
		}

		tmpUnverifiedProof := mutateJSON(t, func(doc *CertificationObligationsDataset) {
			idx := findCompleteIdx(doc, "_test.go")
			doc.EngagedObligations[idx].Status = "UNVERIFIED"
			doc.EngagedObligations[idx].PositiveNegativeVerified = true
		})
		if _, err := runCertificationMatrixAudit(tmpUnverifiedProof); err == nil || !strings.Contains(err.Error(), "unverified obligation") {
			t.Fatalf("expected UNVERIFIED row with proof fields to fail closed, got: %v", err)
		}

		// R2-F-01: Cross-product & non-HTTP expected_behavior misattribution must fail closed.
		tmpCrossProd := mutateJSON(t, func(doc *CertificationObligationsDataset) {
			for i, ob := range doc.EngagedObligations {
				if ob.Status == "COMPLETE" && strings.HasPrefix(ob.Cap, "CAP-INV-") {
					doc.EngagedObligations[i].ExpectedBehavior = "CMDR Studio " + ob.Cap + " enforces permanent 400 execution-blocked rejection across all five execution verbs."
					break
				}
			}
		})
		if _, err := runCertificationMatrixAudit(tmpCrossProd); err == nil || !strings.Contains(err.Error(), "falsely attributes behavior to CMDR Studio") {
			t.Fatalf("expected cross-product Studio expected_behavior rejection, got: %v", err)
		}

		tmpNonHTTP := mutateJSON(t, func(doc *CertificationObligationsDataset) {
			for i, ob := range doc.EngagedObligations {
				if ob.Status == "COMPLETE" && !rowCitesHTTPSurface(ob) {
					doc.EngagedObligations[i].ExpectedBehavior = "Mounted " + ob.Cap + " HTTP/HTML surface renders state with CSP/no-store headers and server-validated CSRF controls."
					break
				}
			}
		})
		if _, err := runCertificationMatrixAudit(tmpNonHTTP); err == nil || !strings.Contains(err.Error(), "falsely claims mounted HTTP/HTML") {
			t.Fatalf("expected non-HTTP CSP/CSRF expected_behavior rejection, got: %v", err)
		}
	})

	t.Run("a05_rejects_nonexistent_and_foreign_branch_audited_commit_in_real_git_repo", func(t *testing.T) {
		const bogusSHA = "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef"
		tmp := mutateJSON(t, func(doc *CertificationObligationsDataset) {
			idx := findCompleteIdx(doc, "_test.go")
			doc.EngagedObligations[idx].AuditedCommit = bogusSHA
		})
		if _, err := runCertificationMatrixAudit(tmp); err == nil || !strings.Contains(err.Error(), bogusSHA) {
			t.Fatalf("expected mutated bogus SHA %s in error, got: %v", bogusSHA, err)
		}

		// Create an unmerged foreign-branch commit (exists in git object DB, NOT an ancestor of HEAD!)
		tmp2 := stageCertificationMatrixFixture(t)
		runFixtureGit(t, tmp2, "checkout", "-q", "-b", "side-branch")
		if err := os.WriteFile(filepath.Join(tmp2, "side.txt"), []byte("side\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		runFixtureGit(t, tmp2, "add", "side.txt")
		runFixtureGit(t, tmp2, "commit", "-q", "-m", "side commit")
		sideSHA := runFixtureGit(t, tmp2, "rev-parse", "HEAD")
		runFixtureGit(t, tmp2, "checkout", "-q", "-")

		p := filepath.Join(tmp2, filepath.FromSlash(certificationObligationsJSONPath))
		b, _ := os.ReadFile(p)
		var doc CertificationObligationsDataset
		_ = json.Unmarshal(b, &doc)
		idx := findCompleteIdx(&doc, "_test.go")
		doc.EngagedObligations[idx].AuditedCommit = sideSHA
		out, _ := json.MarshalIndent(doc, "", "  ")
		_ = os.WriteFile(p, append(out, '\n'), 0o600)

		if _, err := runCertificationMatrixAudit(tmp2); err == nil || !strings.Contains(err.Error(), sideSHA) || !strings.Contains(err.Error(), "not an ancestor of HEAD") {
			t.Fatalf("expected unmerged foreign-branch commit %s to fail ancestry check, got: %v", sideSHA, err)
		}
	})

	t.Run("a08_rejects_deprecated_external_blocked_anywhere_invalid_categories_and_md_cardinality_tamper", func(t *testing.T) {
		tmpLegacyJSON := mutateJSON(t, func(doc *CertificationObligationsDataset) {
			idx := findBlockedIdx(doc)
			doc.EngagedObligations[idx].Blocker = "Contains EXTERNAL_BLOCKED prose"
		})
		if _, err := runCertificationMatrixAudit(tmpLegacyJSON); err == nil || !strings.Contains(err.Error(), "EXTERNAL_BLOCKED") {
			t.Fatalf("expected EXTERNAL_BLOCKED anywhere in JSON to fail closed, got: %v", err)
		}

		tmpLegacyMD := mutateMD(t, func(s string) string {
			return s + "\nNote: legacy EXTERNAL_BLOCKED text.\n"
		})
		if _, err := runCertificationMatrixAudit(tmpLegacyMD); err == nil || !strings.Contains(err.Error(), "EXTERNAL_BLOCKED") {
			t.Fatalf("expected EXTERNAL_BLOCKED anywhere in Markdown to fail closed, got: %v", err)
		}

		tmpExtraMDRow := mutateMD(t, func(s string) string {
			return s + "\n| `OBL-FAKE-999-01` | `CAP-STD-001` | `spec` | fake | `COMPLETE` | `c` | `t` | `PRODUCT_VERIFIED` | none |\n"
		})
		if _, err := runCertificationMatrixAudit(tmpExtraMDRow); err == nil || !strings.Contains(err.Error(), "obligation row count") {
			t.Fatalf("expected extra fabricated Markdown obligation row to fail closed, got: %v", err)
		}

		tmpHeaderDrift := mutateMD(t, func(s string) string {
			nl := strings.IndexByte(s, '\n')
			if nl < 0 {
				return s
			}
			return "# CMDR — Atomic Functional Certification Matrix (`E11-REMED-008A-CERT`)" + s[nl:]
		})
		if _, err := runCertificationMatrixAudit(tmpHeaderDrift); err == nil || !strings.Contains(err.Error(), "heading missing certification_lot") {
			t.Fatalf("expected stale Markdown lot header to fail closed, got: %v", err)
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
	})

	t.Run("rejects_forbidden_overclaims_and_traceability_isolation", func(t *testing.T) {
		for _, forbidden := range []string{"100.0%", "100.00%", "100%", "WCAG 2.2 AA Certified", "search-and-hunting"} {
			tmpF := mutateMD(t, func(s string) string {
				return s + "\nFake claim: " + forbidden + "\n"
			})
			if _, err := runCertificationMatrixAudit(tmpF); err == nil || !strings.Contains(err.Error(), "forbidden overclaim") {
				t.Fatalf("expected forbidden overclaim rejection for %q, got: %v", forbidden, err)
			}
		}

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

	// === F09 — Six Mandatory Adversarial Falsification Tests ===
	mutateEvidence := func(t *testing.T, fn func(*CertificationTestEvidence, string)) string {
		t.Helper()
		tmp := stageCertificationMatrixFixture(t)
		p := filepath.Join(tmp, filepath.FromSlash(certificationTestEvidencePath))
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatalf("read test evidence: %v", err)
		}
		var ev CertificationTestEvidence
		if err := json.Unmarshal(b, &ev); err != nil {
			t.Fatalf("unmarshal test evidence: %v", err)
		}
		fn(&ev, tmp)
		out, err := json.MarshalIndent(ev, "", "  ")
		if err != nil {
			t.Fatalf("marshal test evidence: %v", err)
		}
		if err := os.WriteFile(p, append(out, '\n'), 0o600); err != nil {
			t.Fatalf("write test evidence: %v", err)
		}
		return tmp
	}

	t.Run("f09_1_rejects_empty_go_and_js_test_bodies", func(t *testing.T) {
		tmpGo := mutateJSON(t, func(doc *CertificationObligationsDataset) {
			idx := findCompleteIdx(doc, "_test.go")
			f := strings.SplitN(doc.EngagedObligations[idx].VerifiedTestSymbols[0], "::", 2)[0]
			doc.EngagedObligations[idx].VerifiedTestSymbols[0] = f + "::TestEmptyBodyFake"
		})
		if _, err := runCertificationMatrixAudit(tmpGo); err == nil || !strings.Contains(err.Error(), "empty body") {
			t.Fatalf("F09-1: expected empty Go test body rejection, got: %v", err)
		}
		tmpJS := mutateJSON(t, func(doc *CertificationObligationsDataset) {
			idx := findCompleteIdx(doc, ".test.mjs")
			f := strings.SplitN(doc.EngagedObligations[idx].VerifiedTestSymbols[0], "::", 2)[0]
			doc.EngagedObligations[idx].VerifiedTestSymbols[0] = f + "::empty-body-js-fake"
		})
		if _, err := runCertificationMatrixAudit(tmpJS); err == nil || !strings.Contains(err.Error(), "empty callback body") {
			t.Fatalf("F09-1: expected empty JS test body rejection, got: %v", err)
		}
	})

	t.Run("f09_2_rejects_assertionless_go_and_js_test_bodies", func(t *testing.T) {
		for _, fakeGo := range []string{"TestNoAssertFake", "TestDeadIfFalseFake", "TestUncalledClosureFake"} {
			tmpGo := mutateJSON(t, func(doc *CertificationObligationsDataset) {
				idx := findCompleteIdx(doc, "_test.go")
				f := strings.SplitN(doc.EngagedObligations[idx].VerifiedTestSymbols[0], "::", 2)[0]
				doc.EngagedObligations[idx].VerifiedTestSymbols[0] = f + "::" + fakeGo
			})
			if _, err := runCertificationMatrixAudit(tmpGo); err == nil || !strings.Contains(err.Error(), "no verifiable testing assertion") {
				t.Fatalf("F09-2: expected assertion-less/dead Go test %s rejection, got: %v", fakeGo, err)
			}
		}
		for _, fakeJS := range []string{"no-assert-js-fake", "dead-if-false-js-fake", "uncalled-arrow-js-fake", "unused-t-assert-js-fake", "unused-t-assert-prop-js-fake"} {
			tmpJS := mutateJSON(t, func(doc *CertificationObligationsDataset) {
				idx := findCompleteIdx(doc, ".test.mjs")
				f := strings.SplitN(doc.EngagedObligations[idx].VerifiedTestSymbols[0], "::", 2)[0]
				doc.EngagedObligations[idx].VerifiedTestSymbols[0] = f + "::" + fakeJS
			})
			if _, err := runCertificationMatrixAudit(tmpJS); err == nil || !strings.Contains(err.Error(), "no verifiable assertion") {
				t.Fatalf("F09-2: expected assertion-less/dead JS test %s rejection, got: %v", fakeJS, err)
			}
		}
	})

	t.Run("f09_3_rejects_unconditional_skip_in_go_and_js_tests", func(t *testing.T) {
		for _, fakeGo := range []string{"TestUncondSkipFake", "TestSubtestSkipFake"} {
			tmpGo := mutateJSON(t, func(doc *CertificationObligationsDataset) {
				idx := findCompleteIdx(doc, "_test.go")
				f := strings.SplitN(doc.EngagedObligations[idx].VerifiedTestSymbols[0], "::", 2)[0]
				doc.EngagedObligations[idx].VerifiedTestSymbols[0] = f + "::" + fakeGo
			})
			if _, err := runCertificationMatrixAudit(tmpGo); err == nil || !strings.Contains(err.Error(), "unconditional skip") {
				t.Fatalf("F09-3: expected unconditional Go skip (%s) rejection, got: %v", fakeGo, err)
			}
		}
		for _, fakeJS := range []string{"uncond-skip-js-fake", "expr-arrow-skip-js-fake", "subtest-skip-js-fake"} {
			tmpJS := mutateJSON(t, func(doc *CertificationObligationsDataset) {
				idx := findCompleteIdx(doc, ".test.mjs")
				f := strings.SplitN(doc.EngagedObligations[idx].VerifiedTestSymbols[0], "::", 2)[0]
				doc.EngagedObligations[idx].VerifiedTestSymbols[0] = f + "::" + fakeJS
			})
			if _, err := runCertificationMatrixAudit(tmpJS); err == nil || !strings.Contains(err.Error(), "unconditional skip") {
				t.Fatalf("F09-3: expected unconditional JS skip (%s) rejection, got: %v", fakeJS, err)
			}
		}
	})

	t.Run("f09_4_rejects_unexecuted_or_skipped_test_in_execution_evidence", func(t *testing.T) {
		tmpMissing := mutateEvidence(t, func(ev *CertificationTestEvidence, _ string) {
			for k := range ev.VerifiedSymbols {
				delete(ev.VerifiedSymbols, k)
				break
			}
		})
		if _, err := runCertificationMatrixAudit(tmpMissing); err == nil || !strings.Contains(err.Error(), "verified_symbols count") {
			t.Fatalf("F09-4: expected missing execution record rejection, got: %v", err)
		}
		tmpSkipped := mutateEvidence(t, func(ev *CertificationTestEvidence, _ string) {
			for k, rec := range ev.VerifiedSymbols {
				rec.Outcome = "skip"
				ev.VerifiedSymbols[k] = rec
				break
			}
		})
		if _, err := runCertificationMatrixAudit(tmpSkipped); err == nil || !strings.Contains(err.Error(), `must be "pass"`) {
			t.Fatalf("F09-4: expected skipped symbol outcome rejection, got: %v", err)
		}
		tmpModSkip := mutateEvidence(t, func(ev *CertificationTestEvidence, _ string) {
			ev.GoModulesExecuted[0].Skipped = 1
		})
		if _, err := runCertificationMatrixAudit(tmpModSkip); err == nil || !strings.Contains(err.Error(), "invalid Go module run") {
			t.Fatalf("F09-4: expected module skipped>0 rejection, got: %v", err)
		}
		tmpMissingMod := mutateEvidence(t, func(ev *CertificationTestEvidence, _ string) {
			ev.GoModulesExecuted = ev.GoModulesExecuted[1:]
		})
		if _, err := runCertificationMatrixAudit(tmpMissingMod); err == nil || !strings.Contains(err.Error(), "missing go_modules_executed") {
			t.Fatalf("F09-4 (P2-1): expected missing owning Go module rejection, got: %v", err)
		}
		tmpWrongPkg := mutateEvidence(t, func(ev *CertificationTestEvidence, _ string) {
			for k, rec := range ev.VerifiedSymbols {
				if rec.Runner == "go-test-json" {
					rec.Package = "github.com/tobianahillel-afk/cmdr/fake/pkg"
					ev.VerifiedSymbols[k] = rec
					break
				}
			}
		})
		if _, err := runCertificationMatrixAudit(tmpWrongPkg); err == nil || !strings.Contains(err.Error(), "!= expected module package") {
			t.Fatalf("F09-4 (P2-1): expected mismatched Go package rejection, got: %v", err)
		}
		tmpExtraSym := mutateEvidence(t, func(ev *CertificationTestEvidence, _ string) {
			ev.VerifiedSymbols["fake/extra_test.go::TestExtra"] = CertificationSymbolExecution{
				Runner: "go-test-json", Package: "fake", Outcome: "pass", FileSHA256: "sha256:" + strings.Repeat("a", 64),
			}
		})
		if _, err := runCertificationMatrixAudit(tmpExtraSym); err == nil || !strings.Contains(err.Error(), "extraneous unreferenced symbol") {
			t.Fatalf("F09-4 (P2-1): expected extraneous symbol rejection, got: %v", err)
		}
	})

	t.Run("f09_5_rejects_stale_or_tampered_code_or_test_file_sha256", func(t *testing.T) {
		tmpMutCode := stageCertificationMatrixFixture(t)
		rawEv, _ := os.ReadFile(filepath.Join(tmpMutCode, filepath.FromSlash(certificationTestEvidencePath)))
		var ev CertificationTestEvidence
		_ = json.Unmarshal(rawEv, &ev)
		var targetCode string
		for f := range ev.FileDigests {
			if strings.HasSuffix(f, ".go") && !strings.HasSuffix(f, "_test.go") {
				targetCode = f
				break
			}
		}
		if targetCode == "" {
			t.Fatal("fixture missing cited .go code file")
		}
		absCode := filepath.Join(tmpMutCode, filepath.FromSlash(targetCode))
		orig, _ := os.ReadFile(absCode)
		if err := os.WriteFile(absCode, append(orig, []byte("\n// tampered 1 byte\n")...), 0o600); err != nil {
			t.Fatalf("mutate code file: %v", err)
		}
		if _, err := runCertificationMatrixAudit(tmpMutCode); err == nil || !strings.Contains(err.Error(), "stale file digest") {
			t.Fatalf("F09-5: expected stale code file SHA-256 rejection, got: %v", err)
		}

		tmpBadTree := mutateEvidence(t, func(ev *CertificationTestEvidence, _ string) {
			ev.CodeTestTreeDigest = "sha256:" + strings.Repeat("0", 64)
		})
		if _, err := runCertificationMatrixAudit(tmpBadTree); err == nil || !strings.Contains(err.Error(), "code_test_tree_digest mismatch") {
			t.Fatalf("F09-5: expected tampered code_test_tree_digest rejection, got: %v", err)
		}
	})

	t.Run("f09_6_rejects_self_attested_or_tampered_normative_review", func(t *testing.T) {
		tmpSchema2 := mutateJSON(t, func(doc *CertificationObligationsDataset) {
			doc.SchemaVersion = 2
		})
		if _, err := runCertificationMatrixAudit(tmpSchema2); err == nil || !strings.Contains(err.Error(), "schema_version must be 3") {
			t.Fatalf("F09-6: expected schema_version=2 rejection, got: %v", err)
		}
		tmpSelf := mutateJSON(t, func(doc *CertificationObligationsDataset) {
			doc.NormativeReview.ReviewerID = doc.NormativeReview.AuthorID
		})
		if _, err := runCertificationMatrixAudit(tmpSelf); err == nil || !strings.Contains(err.Error(), "must be independent from author_id") {
			t.Fatalf("F09-6: expected self-attested reviewer_id==author_id rejection, got: %v", err)
		}
		tmpPending := mutateJSON(t, func(doc *CertificationObligationsDataset) {
			doc.NormativeReview.ReviewVerdict = "PENDING"
		})
		if _, err := runCertificationMatrixAudit(tmpPending); err == nil || !strings.Contains(err.Error(), "review_verdict must be APPROVED") {
			t.Fatalf("F09-6: expected non-APPROVED verdict rejection, got: %v", err)
		}
		tmpSpecMut := stageCertificationMatrixFixture(t)
		rawDoc, _ := os.ReadFile(filepath.Join(tmpSpecMut, filepath.FromSlash(certificationObligationsJSONPath)))
		var doc CertificationObligationsDataset
		_ = json.Unmarshal(rawDoc, &doc)
		var sp string
		for k := range doc.NormativeReview.SpecFileSHA256 {
			sp = k
			break
		}
		if err := os.WriteFile(filepath.Join(tmpSpecMut, filepath.FromSlash(sp)), []byte("# mutated spec\n"), 0o600); err != nil {
			t.Fatalf("mutate staged spec: %v", err)
		}
		if _, err := runCertificationMatrixAudit(tmpSpecMut); err == nil || !strings.Contains(err.Error(), "spec_file_sha256 mismatch") {
			t.Fatalf("F09-6: expected spec_file_sha256 mismatch rejection, got: %v", err)
		}
	})
}
