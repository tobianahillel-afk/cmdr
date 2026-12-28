package main

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

const certificationTestEvidencePath = "engineering/testing/certification-test-evidence.json"

type CertificationGoModuleRun struct {
	ModuleDir string `json:"module_dir"`
	Command   string `json:"command"`
	Passed    int    `json:"passed"`
	Failed    int    `json:"failed"`
	Skipped   int    `json:"skipped"`
}

type CertificationNodeSuiteRun struct {
	TestFile string `json:"test_file"`
	Command  string `json:"command"`
	Passed   int    `json:"passed"`
	Failed   int    `json:"failed"`
	Skipped  int    `json:"skipped"`
}

type CertificationSymbolExecution struct {
	Runner     string `json:"runner"`
	Package    string `json:"package,omitempty"`
	Outcome    string `json:"outcome"`
	FileSHA256 string `json:"file_sha256"`
}

type CertificationTestEvidence struct {
	SchemaVersion      int                                     `json:"schema_version"`
	EvidenceKind       string                                  `json:"evidence_kind"`
	GeneratedAt        string                                  `json:"generated_at"`
	SourceCommit       string                                  `json:"source_commit"`
	CodeTestTreeDigest string                                  `json:"code_test_tree_digest"`
	FileDigests        map[string]string                       `json:"file_digests"`
	GoModulesExecuted  []CertificationGoModuleRun              `json:"go_modules_executed"`
	NodeSuitesExecuted []CertificationNodeSuiteRun             `json:"node_suites_executed"`
	VerifiedSymbols    map[string]CertificationSymbolExecution `json:"verified_symbols"`
}

type CertificationTestEvidenceSummary struct {
	EvidencePath       string `json:"evidence_path"`
	SourceCommit       string `json:"source_commit"`
	CodeTestTreeDigest string `json:"code_test_tree_digest"`
	FileDigestsCount   int    `json:"file_digests_count"`
	GoModulesExecuted  int    `json:"go_modules_executed"`
	NodeSuitesExecuted int    `json:"node_suites_executed"`
	VerifiedSymbols    int    `json:"verified_symbols"`
	Status             string `json:"status"`
}

var sha256DigestPattern = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

func sha256RepoFile(root, rel string) (string, error) {
	raw, err := readRepoFile(root, rel)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}

func computeCertificationCodeTestTreeDigest(fileDigests map[string]string) string {
	keys := make([]string, 0, len(fileDigests))
	for k := range fileDigests {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	h := sha256.New()
	for _, k := range keys {
		h.Write([]byte(k))
		h.Write([]byte{0})
		h.Write([]byte(fileDigests[k]))
		h.Write([]byte{'\n'})
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil))
}

func validateCleanCertRepoPath(rel string) error {
	c := path.Clean(strings.TrimSpace(rel))
	if c == "" || c != rel || strings.HasPrefix(c, "/") || strings.Contains(c, "..") || strings.ContainsAny(c, `*?\`) {
		return fmt.Errorf("invalid certification path %q", rel)
	}
	if !strings.HasPrefix(c, "product-runtime/") && !strings.HasPrefix(c, "tools/cmdr-dev/") {
		return fmt.Errorf("certification path %q must reside under product-runtime/ or tools/cmdr-dev/", rel)
	}
	return nil
}

func findOwningGoModuleDir(root, relTestFile string) (string, error) {
	if err := validateCleanCertRepoPath(relTestFile); err != nil {
		return "", err
	}
	cur := path.Dir(relTestFile)
	for cur != "." && cur != "/" && cur != "" {
		if info, err := statRepoPath(root, path.Join(cur, "go.mod")); err == nil && info.Mode().IsRegular() {
			return cur, nil
		}
		parent := path.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	return "", fmt.Errorf("no owning go.mod found for %s", relTestFile)
}

func readGoModulePath(root, modDir string) (string, error) {
	raw, err := readRepoFile(root, path.Join(modDir, "go.mod"))
	if err != nil {
		return "", err
	}
	for _, line := range strings.Split(string(raw), "\n") {
		tr := strings.TrimSpace(line)
		if strings.HasPrefix(tr, "module ") {
			mod := strings.TrimSpace(strings.TrimPrefix(tr, "module "))
			mod = strings.Trim(mod, `"`)
			if mod != "" {
				return mod, nil
			}
		}
	}
	return "", fmt.Errorf("module directive missing in %s/go.mod", modDir)
}

func expectedGoPackageForTestFile(root, modDir, relTestFile string) (string, error) {
	modPath, err := readGoModulePath(root, modDir)
	if err != nil {
		return "", err
	}
	fileDir := path.Dir(relTestFile)
	if fileDir == modDir {
		return modPath, nil
	}
	relSub := strings.TrimPrefix(fileDir, modDir+"/")
	if relSub == fileDir || relSub == "" {
		return "", fmt.Errorf("test file %s is not under module %s", relTestFile, modDir)
	}
	return modPath + "/" + relSub, nil
}

func normalizeGoSubtestEventName(sym string) string {
	idx := strings.IndexByte(sym, '/')
	if idx < 0 {
		return sym
	}
	parent := sym[:idx]
	sub := sym[idx+1:]
	var b strings.Builder
	b.Grow(len(sub))
	for _, r := range sub {
		if r == ' ' || r == '\t' || r == '\n' || r == '\r' {
			b.WriteByte('_')
		} else {
			b.WriteRune(r)
		}
	}
	return parent + "/" + b.String()
}

type goTestJSONEvent struct {
	Action  string `json:"Action"`
	Package string `json:"Package"`
	Test    string `json:"Test"`
}

func executeGoModuleForCertificationEvidence(root, modDir string) (CertificationGoModuleRun, map[string]map[string]string, error) {
	if err := validateCleanCertRepoPath(modDir); err != nil {
		return CertificationGoModuleRun{}, nil, err
	}
	absModDir, rErr := resolveRepoPath(root, modDir, false)
	if rErr != nil {
		return CertificationGoModuleRun{}, nil, fmt.Errorf("resolve Go module dir %s: %w", modDir, rErr)
	}
	cmd := exec.Command("go", "test", "-json", "-count=1", "./...") // #nosec G204,G702 -- fixed go test -json invocation in validated repository module directory
	cmd.Dir = absModDir
	cmd.Env = append(os.Environ(), "GOWORK=off")
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	runErr := cmd.Run()

	// outcomes[pkg][testName] = "pass" | "fail" | "skip"
	outcomes := make(map[string]map[string]string)
	run := CertificationGoModuleRun{
		ModuleDir: modDir,
		Command:   fmt.Sprintf("go -C %s test -json -count=1 ./...", modDir),
	}
	scanner := bufio.NewScanner(&stdout)
	buf := make([]byte, 0, 256*1024)
	scanner.Buffer(buf, 8*1024*1024)
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 || line[0] != '{' {
			continue
		}
		var ev goTestJSONEvent
		if err := json.Unmarshal(line, &ev); err != nil {
			continue
		}
		if ev.Test == "" {
			continue
		}
		switch ev.Action {
		case "pass", "fail", "skip":
			if outcomes[ev.Package] == nil {
				outcomes[ev.Package] = make(map[string]string)
			}
			outcomes[ev.Package][ev.Test] = ev.Action
		}
	}
	if sErr := scanner.Err(); sErr != nil {
		return run, nil, fmt.Errorf("scan go test -json output for %s: %w", modDir, sErr)
	}
	// Propagate ANY subtest fail/skip up to its ancestor test(s) AND count ALL fails/skips (top-level + subtests).
	for _, pkgMap := range outcomes {
		ancestorOverrides := make(map[string]string)
		for testName, act := range pkgMap {
			isSub := strings.Contains(testName, "/")
			switch act {
			case "pass":
				if !isSub {
					run.Passed++
				}
			case "fail":
				run.Failed++
				if isSub {
					parts := strings.Split(testName, "/")
					for i := 1; i < len(parts); i++ {
						anc := strings.Join(parts[:i], "/")
						ancestorOverrides[anc] = "fail"
					}
				}
			case "skip":
				run.Skipped++
				if isSub {
					parts := strings.Split(testName, "/")
					for i := 1; i < len(parts); i++ {
						anc := strings.Join(parts[:i], "/")
						if ancestorOverrides[anc] != "fail" {
							ancestorOverrides[anc] = "skip"
						}
					}
				}
			}
		}
		for anc, badAct := range ancestorOverrides {
			pkgMap[anc] = badAct
		}
	}
	if runErr != nil {
		return run, outcomes, fmt.Errorf("go test -json failed in %s: %w (%s)", modDir, runErr, strings.TrimSpace(stderr.String()))
	}
	if run.Failed > 0 {
		return run, outcomes, fmt.Errorf("go test -json recorded %d failed test(s)/subtest(s) in %s", run.Failed, modDir)
	}
	if run.Skipped > 0 {
		return run, outcomes, fmt.Errorf("go test -json recorded %d skipped test(s)/subtest(s) in %s", run.Skipped, modDir)
	}
	if run.Passed == 0 {
		return run, outcomes, fmt.Errorf("go test -json executed 0 passing tests in %s", modDir)
	}
	return run, outcomes, nil
}

var tapResultLinePattern = regexp.MustCompile(`^(ok|not ok) (\d+) - (.+)$`)

func parseNodeTAPTestLine(rest string) (name string, directive string) {
	// Split unescaped " # " TAP directive while unescaping `\#` -> `#` in test names.
	for i := 0; i < len(rest); i++ {
		if rest[i] == '#' && i > 0 && rest[i-1] == ' ' {
			// Count preceding backslashes (none if space is right before '#').
			dir := strings.TrimSpace(rest[i+1:])
			upper := strings.ToUpper(dir)
			if strings.HasPrefix(upper, "SKIP") || strings.HasPrefix(upper, "TODO") {
				return strings.ReplaceAll(strings.TrimSpace(rest[:i]), `\#`, `#`), upper
			}
		}
	}
	return strings.ReplaceAll(strings.TrimSpace(rest), `\#`, `#`), ""
}

func executeNodeSuiteForCertificationEvidence(root, relTestFile string) (CertificationNodeSuiteRun, map[string]string, error) {
	if err := validateCleanCertRepoPath(relTestFile); err != nil {
		return CertificationNodeSuiteRun{}, nil, err
	}
	absFile, rErr := resolveRepoPath(root, relTestFile, false)
	if rErr != nil {
		return CertificationNodeSuiteRun{}, nil, fmt.Errorf("resolve Node test file %s: %w", relTestFile, rErr)
	}
	cmd := exec.Command("node", "--test", "--test-reporter=tap", absFile) // #nosec G204,G702 -- fixed node --test TAP execution on validated repository test file
	cmd.Dir = root
	cmd.Env = append(os.Environ(), "GOWORK=off")
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	runErr := cmd.Run()

	outcomes := make(map[string]string)
	run := CertificationNodeSuiteRun{
		TestFile: relTestFile,
		Command:  fmt.Sprintf("node --test --test-reporter=tap %s", relTestFile),
	}
	subtestFailed := false
	subtestSkipped := false
	for _, rawLine := range strings.Split(stdout.String(), "\n") {
		line := strings.TrimRight(rawLine, "\r")
		trimmed := strings.TrimLeft(line, " \t")
		indented := len(trimmed) < len(line)
		m := tapResultLinePattern.FindStringSubmatch(trimmed)
		if m == nil {
			continue
		}
		statusWord, rest := m[1], m[3]
		name, dir := parseNodeTAPTestLine(rest)
		if name == "" {
			continue
		}
		if indented {
			// Inspect indented TAP subtests so skipped/todo/failed subtests NEVER hide under a passing parent!
			if statusWord == "not ok" {
				run.Failed++
				subtestFailed = true
			} else if strings.HasPrefix(dir, "SKIP") || strings.HasPrefix(dir, "TODO") {
				run.Skipped++
				subtestSkipped = true
			}
			continue
		}
		if statusWord == "not ok" || subtestFailed {
			outcomes[name] = "fail"
			if statusWord == "not ok" {
				run.Failed++
			}
		} else if strings.HasPrefix(dir, "SKIP") || strings.HasPrefix(dir, "TODO") || subtestSkipped {
			outcomes[name] = "skip"
			if strings.HasPrefix(dir, "SKIP") || strings.HasPrefix(dir, "TODO") {
				run.Skipped++
			}
		} else {
			outcomes[name] = "pass"
			run.Passed++
		}
		subtestFailed = false
		subtestSkipped = false
	}
	if runErr != nil {
		return run, outcomes, fmt.Errorf("node --test failed for %s: %w (%s)", relTestFile, runErr, strings.TrimSpace(stderr.String()))
	}
	if run.Failed > 0 {
		return run, outcomes, fmt.Errorf("node --test recorded %d failed test(s)/subtest(s) in %s", run.Failed, relTestFile)
	}
	if run.Skipped > 0 {
		return run, outcomes, fmt.Errorf("node --test recorded %d skipped/todo test(s)/subtest(s) in %s", run.Skipped, relTestFile)
	}
	if run.Passed == 0 {
		return run, outcomes, fmt.Errorf("node --test executed 0 passing tests in %s", relTestFile)
	}
	return run, outcomes, nil
}

func generateCertificationTestEvidence(root string, sourceCommitOverride string) (CertificationTestEvidenceSummary, error) {
	summary := CertificationTestEvidenceSummary{
		EvidencePath: certificationTestEvidencePath,
		Status:       "FAIL",
	}
	var doc CertificationObligationsDataset
	datasetFullPath := filepath.Join(root, filepath.FromSlash(certificationObligationsJSONPath))
	if err := decodeStrict(root, datasetFullPath, &doc); err != nil {
		return summary, fmt.Errorf("load certification obligations dataset: %w", err)
	}

	sourceCommit := strings.TrimSpace(sourceCommitOverride)
	if sourceCommit == "" {
		head, err := localGitHead(root)
		if err != nil {
			return summary, fmt.Errorf("resolve HEAD for certification test evidence: %w", err)
		}
		sourceCommit = head
	}
	validCommit, err := validateFullCommitID(sourceCommit)
	if err != nil {
		return summary, fmt.Errorf("invalid source_commit %q: %w", sourceCommit, err)
	}

	fileDigests := make(map[string]string)
	goModulesNeeded := make(map[string]bool)
	goFileToModule := make(map[string]string)
	goFileToPkg := make(map[string]string)
	nodeFilesNeeded := make(map[string]bool)
	symbolRefs := make(map[string]bool)

	allRows := append(append([]CertificationObligationRow{}, doc.EngagedObligations...), doc.BoundedPreparations...)
	for _, row := range allRows {
		if row.Status != "COMPLETE" {
			continue
		}
		codePaths, err := expandCitedPaths(row.Code)
		if err != nil {
			return summary, fmt.Errorf("obligation %s code paths: %w", row.ID, err)
		}
		for _, cp := range codePaths {
			if _, ok := fileDigests[cp]; !ok {
				dig, dErr := sha256RepoFile(root, cp)
				if dErr != nil {
					return summary, fmt.Errorf("hash code file %s: %w", cp, dErr)
				}
				fileDigests[cp] = dig
			}
		}
		testPaths, err := expandCitedPaths(row.Tests)
		if err != nil {
			return summary, fmt.Errorf("obligation %s test paths: %w", row.ID, err)
		}
		for _, tp := range testPaths {
			if _, ok := fileDigests[tp]; !ok {
				dig, dErr := sha256RepoFile(root, tp)
				if dErr != nil {
					return summary, fmt.Errorf("hash test file %s: %w", tp, dErr)
				}
				fileDigests[tp] = dig
			}
		}
		for _, rawSym := range row.VerifiedTestSymbols {
			parts := strings.SplitN(rawSym, "::", 2)
			if len(parts) != 2 {
				return summary, fmt.Errorf("obligation %s malformed verified_test_symbols %q", row.ID, rawSym)
			}
			symFile := parts[0]
			if _, ok := fileDigests[symFile]; !ok {
				dig, dErr := sha256RepoFile(root, symFile)
				if dErr != nil {
					return summary, fmt.Errorf("hash test file %s: %w", symFile, dErr)
				}
				fileDigests[symFile] = dig
			}
			symbolRefs[rawSym] = true
			if strings.HasSuffix(symFile, "_test.go") {
				if _, ok := goFileToModule[symFile]; !ok {
					modDir, mErr := findOwningGoModuleDir(root, symFile)
					if mErr != nil {
						return summary, mErr
					}
					pkgPath, pErr := expectedGoPackageForTestFile(root, modDir, symFile)
					if pErr != nil {
						return summary, pErr
					}
					goFileToModule[symFile] = modDir
					goFileToPkg[symFile] = pkgPath
					goModulesNeeded[modDir] = true
				}
			} else if strings.HasSuffix(symFile, ".test.mjs") || strings.HasSuffix(symFile, ".test.js") {
				nodeFilesNeeded[symFile] = true
			} else {
				return summary, fmt.Errorf("unsupported test file extension for %s", symFile)
			}
		}
	}

	modList := make([]string, 0, len(goModulesNeeded))
	for m := range goModulesNeeded {
		modList = append(modList, m)
	}
	sort.Strings(modList)

	goRuns := make([]CertificationGoModuleRun, 0, len(modList))
	goOutcomesByPkg := make(map[string]map[string]string)
	for _, modDir := range modList {
		run, outcomes, rErr := executeGoModuleForCertificationEvidence(root, modDir)
		if rErr != nil {
			return summary, rErr
		}
		goRuns = append(goRuns, run)
		for pkg, m := range outcomes {
			if goOutcomesByPkg[pkg] == nil {
				goOutcomesByPkg[pkg] = make(map[string]string, len(m))
			}
			for k, v := range m {
				goOutcomesByPkg[pkg][k] = v
			}
		}
	}

	nodeList := make([]string, 0, len(nodeFilesNeeded))
	for f := range nodeFilesNeeded {
		nodeList = append(nodeList, f)
	}
	sort.Strings(nodeList)

	nodeRuns := make([]CertificationNodeSuiteRun, 0, len(nodeList))
	nodeOutcomesByFile := make(map[string]map[string]string)
	for _, nf := range nodeList {
		run, outcomes, rErr := executeNodeSuiteForCertificationEvidence(root, nf)
		if rErr != nil {
			return summary, rErr
		}
		nodeRuns = append(nodeRuns, run)
		nodeOutcomesByFile[nf] = outcomes
	}

	verifiedSyms := make(map[string]CertificationSymbolExecution, len(symbolRefs))
	sortedSyms := make([]string, 0, len(symbolRefs))
	for s := range symbolRefs {
		sortedSyms = append(sortedSyms, s)
	}
	sort.Strings(sortedSyms)

	for _, rawSym := range sortedSyms {
		parts := strings.SplitN(rawSym, "::", 2)
		symFile, symName := parts[0], parts[1]
		if strings.HasSuffix(symFile, "_test.go") {
			pkg := goFileToPkg[symFile]
			pkgOutcomes := goOutcomesByPkg[pkg]
			outcome, ok := pkgOutcomes[symName]
			if !ok {
				outcome, ok = pkgOutcomes[normalizeGoSubtestEventName(symName)]
			}
			if !ok {
				return summary, fmt.Errorf("Go test symbol %s (%s) was not executed by go test -json", rawSym, pkg)
			}
			if outcome != "pass" {
				return summary, fmt.Errorf("Go test symbol %s (%s) did not pass (outcome=%q)", rawSym, pkg, outcome)
			}
			verifiedSyms[rawSym] = CertificationSymbolExecution{
				Runner:     "go-test-json",
				Package:    pkg,
				Outcome:    outcome,
				FileSHA256: fileDigests[symFile],
			}
		} else {
			outcome, ok := nodeOutcomesByFile[symFile][symName]
			if !ok {
				return summary, fmt.Errorf("Node test symbol %s was not executed by node --test", rawSym)
			}
			if outcome != "pass" {
				return summary, fmt.Errorf("Node test symbol %s did not pass (outcome=%q)", rawSym, outcome)
			}
			verifiedSyms[rawSym] = CertificationSymbolExecution{
				Runner:     "node-test-tap",
				Outcome:    outcome,
				FileSHA256: fileDigests[symFile],
			}
		}
	}

	ev := CertificationTestEvidence{
		SchemaVersion:      1,
		EvidenceKind:       "certification-test-execution-evidence",
		GeneratedAt:        time.Now().UTC().Format(time.RFC3339),
		SourceCommit:       validCommit,
		CodeTestTreeDigest: computeCertificationCodeTestTreeDigest(fileDigests),
		FileDigests:        fileDigests,
		GoModulesExecuted:  goRuns,
		NodeSuitesExecuted: nodeRuns,
		VerifiedSymbols:    verifiedSyms,
	}

	encoded, err := json.MarshalIndent(ev, "", "  ")
	if err != nil {
		return summary, fmt.Errorf("marshal certification test evidence: %w", err)
	}
	encoded = append(encoded, '\n')
	if _, err := writeRepoFile(root, certificationTestEvidencePath, encoded); err != nil {
		return summary, fmt.Errorf("write %s: %w", certificationTestEvidencePath, err)
	}

	summary.SourceCommit = ev.SourceCommit
	summary.CodeTestTreeDigest = ev.CodeTestTreeDigest
	summary.FileDigestsCount = len(ev.FileDigests)
	summary.GoModulesExecuted = len(ev.GoModulesExecuted)
	summary.NodeSuitesExecuted = len(ev.NodeSuitesExecuted)
	summary.VerifiedSymbols = len(ev.VerifiedSymbols)
	summary.Status = "PASS"
	return summary, nil
}

func validateCertificationTestEvidence(
	root string,
	symIdx *certificationSymbolIndex,
	opts certificationMatrixAuditOptions,
	citedCodeFiles map[string]bool,
	citedTestFiles map[string]bool,
	citedSymbols map[string]bool,
) (string, error) {
	var ev CertificationTestEvidence
	evFullPath := filepath.Join(root, filepath.FromSlash(certificationTestEvidencePath))
	if err := decodeStrict(root, evFullPath, &ev); err != nil {
		return "", fmt.Errorf("load %s: %w", certificationTestEvidencePath, err)
	}
	if ev.SchemaVersion != 1 {
		return "", fmt.Errorf("%s schema_version must be 1, got %d", certificationTestEvidencePath, ev.SchemaVersion)
	}
	if ev.EvidenceKind != "certification-test-execution-evidence" {
		return "", fmt.Errorf("%s unexpected evidence_kind %q", certificationTestEvidencePath, ev.EvidenceKind)
	}
	if _, err := time.Parse(time.RFC3339, strings.TrimSpace(ev.GeneratedAt)); err != nil {
		return "", fmt.Errorf("%s generated_at must be RFC3339: %w", certificationTestEvidencePath, err)
	}
	commit, err := validateFullCommitID(ev.SourceCommit)
	if err != nil {
		return "", fmt.Errorf("%s source_commit invalid: %w", certificationTestEvidencePath, err)
	}
	if opts.checkGitCommits {
		if err := symIdx.verifyGitCommit(commit); err != nil {
			return "", fmt.Errorf("%s source_commit %s not an ancestor of HEAD: %w", certificationTestEvidencePath, commit, err)
		}
	}
	if !sha256DigestPattern.MatchString(ev.CodeTestTreeDigest) {
		return "", fmt.Errorf("%s code_test_tree_digest must match sha256:<64-hex>", certificationTestEvidencePath)
	}
	if len(ev.GoModulesExecuted) == 0 && len(ev.NodeSuitesExecuted) == 0 {
		return "", fmt.Errorf("%s must record at least one executed Go module or Node suite", certificationTestEvidencePath)
	}
	executedGoMods := make(map[string]bool, len(ev.GoModulesExecuted))
	for _, r := range ev.GoModulesExecuted {
		if err := validateCleanCertRepoPath(r.ModuleDir); err != nil || r.Passed <= 0 || r.Failed != 0 || r.Skipped != 0 {
			return "", fmt.Errorf("%s invalid Go module run %+v (require valid module_dir, passed>0, failed=0, skipped=0)", certificationTestEvidencePath, r)
		}
		if executedGoMods[r.ModuleDir] {
			return "", fmt.Errorf("%s duplicate Go module run %q", certificationTestEvidencePath, r.ModuleDir)
		}
		executedGoMods[r.ModuleDir] = true
	}
	executedNodeSuites := make(map[string]bool, len(ev.NodeSuitesExecuted))
	for _, r := range ev.NodeSuitesExecuted {
		if err := validateCleanCertRepoPath(r.TestFile); err != nil || r.Passed <= 0 || r.Failed != 0 || r.Skipped != 0 {
			return "", fmt.Errorf("%s invalid Node suite run %+v (require valid test_file, passed>0, failed=0, skipped=0)", certificationTestEvidencePath, r)
		}
		if executedNodeSuites[r.TestFile] {
			return "", fmt.Errorf("%s duplicate Node suite run %q", certificationTestEvidencePath, r.TestFile)
		}
		executedNodeSuites[r.TestFile] = true
	}

	// Build exact required file set = citedCodeFiles U citedTestFiles.
	requiredFiles := make(map[string]bool, len(citedCodeFiles)+len(citedTestFiles))
	for f := range citedCodeFiles {
		requiredFiles[f] = true
	}
	for f := range citedTestFiles {
		requiredFiles[f] = true
	}
	if len(ev.FileDigests) != len(requiredFiles) {
		return "", fmt.Errorf("%s file_digests count (%d) != cited code+test file count (%d)", certificationTestEvidencePath, len(ev.FileDigests), len(requiredFiles))
	}

	liveDigests := make(map[string]string, len(requiredFiles))
	for rel := range requiredFiles {
		recorded, ok := ev.FileDigests[rel]
		if !ok {
			return "", fmt.Errorf("%s missing file_digests entry for cited file %q", certificationTestEvidencePath, rel)
		}
		if !sha256DigestPattern.MatchString(recorded) {
			return "", fmt.Errorf("%s file_digests[%q] must match sha256:<64-hex>", certificationTestEvidencePath, rel)
		}
		live, dErr := sha256RepoFile(root, rel)
		if dErr != nil {
			return "", fmt.Errorf("%s hash live cited file %q: %w", certificationTestEvidencePath, rel, dErr)
		}
		if live != recorded {
			return "", fmt.Errorf("%s stale file digest for %q: recorded %s != live %s (regenerate via cmdr-dev certification-test-evidence)", certificationTestEvidencePath, rel, recorded, live)
		}
		liveDigests[rel] = live
	}

	computedTreeDigest := computeCertificationCodeTestTreeDigest(liveDigests)
	if computedTreeDigest != ev.CodeTestTreeDigest {
		return "", fmt.Errorf("%s code_test_tree_digest mismatch: recorded %s != computed %s", certificationTestEvidencePath, ev.CodeTestTreeDigest, computedTreeDigest)
	}

	// Reject any non-pass or extraneous symbol records in ev.VerifiedSymbols (L2 P2-1).
	for sym, execRec := range ev.VerifiedSymbols {
		if execRec.Outcome != "pass" {
			return "", fmt.Errorf("%s verified_symbols[%q] outcome=%q (must be \"pass\"; skipped/failed tests are forbidden)", certificationTestEvidencePath, sym, execRec.Outcome)
		}
		if !citedSymbols[sym] {
			return "", fmt.Errorf("%s contains extraneous unreferenced symbol %q in verified_symbols", certificationTestEvidencePath, sym)
		}
	}
	if len(ev.VerifiedSymbols) != len(citedSymbols) {
		return "", fmt.Errorf("%s verified_symbols count (%d) != cited test symbols count (%d)", certificationTestEvidencePath, len(ev.VerifiedSymbols), len(citedSymbols))
	}

	goModCache := make(map[string]string)
	goPkgCache := make(map[string]string)
	for rawSym := range citedSymbols {
		execRec, ok := ev.VerifiedSymbols[rawSym]
		if !ok {
			return "", fmt.Errorf("%s missing real execution record for cited test symbol %q", certificationTestEvidencePath, rawSym)
		}
		if execRec.Outcome != "pass" {
			return "", fmt.Errorf("%s cited test symbol %q outcome=%q (must be \"pass\"; skipped/failed tests are forbidden)", certificationTestEvidencePath, rawSym, execRec.Outcome)
		}
		parts := strings.SplitN(rawSym, "::", 2)
		symFile := parts[0]
		if strings.HasSuffix(symFile, "_test.go") {
			if execRec.Runner != "go-test-json" || strings.TrimSpace(execRec.Package) == "" {
				return "", fmt.Errorf("%s Go symbol %q must use runner=go-test-json with non-empty package", certificationTestEvidencePath, rawSym)
			}
			modDir, okMod := goModCache[symFile]
			wantPkg := goPkgCache[symFile]
			if !okMod {
				var mErr, pErr error
				modDir, mErr = findOwningGoModuleDir(root, symFile)
				if mErr != nil {
					return "", fmt.Errorf("%s resolve owning Go module for %q: %w", certificationTestEvidencePath, symFile, mErr)
				}
				wantPkg, pErr = expectedGoPackageForTestFile(root, modDir, symFile)
				if pErr != nil {
					return "", fmt.Errorf("%s resolve expected Go package for %q: %w", certificationTestEvidencePath, symFile, pErr)
				}
				goModCache[symFile] = modDir
				goPkgCache[symFile] = wantPkg
			}
			if !executedGoMods[modDir] {
				return "", fmt.Errorf("%s missing go_modules_executed entry for module %q owning %q", certificationTestEvidencePath, modDir, rawSym)
			}
			if execRec.Package != wantPkg {
				return "", fmt.Errorf("%s Go symbol %q package %q != expected module package %q", certificationTestEvidencePath, rawSym, execRec.Package, wantPkg)
			}
		} else {
			if execRec.Runner != "node-test-tap" {
				return "", fmt.Errorf("%s Node symbol %q must use runner=node-test-tap", certificationTestEvidencePath, rawSym)
			}
			if !executedNodeSuites[symFile] {
				return "", fmt.Errorf("%s missing node_suites_executed entry for suite %q owning %q", certificationTestEvidencePath, symFile, rawSym)
			}
		}
		if execRec.FileSHA256 != liveDigests[symFile] {
			return "", fmt.Errorf("%s symbol %q file_sha256 %s != live file digest %s", certificationTestEvidencePath, rawSym, execRec.FileSHA256, liveDigests[symFile])
		}
	}

	return ev.CodeTestTreeDigest, nil
}
