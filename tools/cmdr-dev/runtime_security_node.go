package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

const nodeTestNDJSONReporterSource = `export default async function* reporter(source) {
  for await (const event of source) {
    if (event.type === "test:start" || event.type === "test:pass" || event.type === "test:fail") {
      const errObj = event.data?.details?.error;
      const failureType = typeof errObj?.failureType === "string" ? errObj.failureType : "";
      const cancelled = failureType === "cancelledByParent" || failureType === "testTimeoutFailure" || failureType === "parent";
      yield JSON.stringify({
        type: event.type,
        name: typeof event.data?.name === "string" ? event.data.name : "",
        nesting: typeof event.data?.nesting === "number" ? event.data.nesting : 0,
        file: typeof event.data?.file === "string" ? event.data.file : "",
        skip: event.data?.skip !== undefined && event.data?.skip !== false,
        todo: event.data?.todo !== undefined && event.data?.todo !== false,
        cancelled,
        testType: typeof event.data?.details?.type === "string" ? event.data.details.type : "",
        failureType,
      }) + "\n";
    }
  }
}
`

type nodeTestEvent struct {
	Type        string `json:"type"`
	Name        string `json:"name"`
	Nesting     int    `json:"nesting"`
	File        string `json:"file"`
	Skip        bool   `json:"skip"`
	Todo        bool   `json:"todo"`
	Cancelled   bool   `json:"cancelled"`
	TestType    string `json:"testType"`
	FailureType string `json:"failureType"`
}

func isNodeExecutableSourceName(name string) bool {
	lower := strings.ToLower(name)
	isJS := strings.HasSuffix(lower, ".mjs") || strings.HasSuffix(lower, ".js") || strings.HasSuffix(lower, ".cjs")
	if !isJS {
		return false
	}
	for _, testSuffix := range []string{".test.mjs", ".test.js", ".test.cjs", ".spec.mjs", ".spec.js", ".spec.cjs"} {
		if strings.HasSuffix(lower, testSuffix) {
			return false
		}
	}
	return true
}

// discoverNodeRuntimeExecutableFiles walks a Node product-runtime root and
// returns every non-test executable JavaScript/ESM source file relative to
// runtimeRoot. Symlinks are rejected fail-closed so no new critical module can
// silently escape coverage measurement (ENG-04).
func discoverNodeRuntimeExecutableFiles(root, runtimeRoot string) ([]string, error) {
	moduleRoot, err := resolveRepoPath(root, runtimeRoot, false)
	if err != nil {
		return nil, err
	}
	var discovered []string
	err = walkRepoDir(root, runtimeRoot, func(current string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.Type()&os.ModeSymlink != 0 {
			return fmt.Errorf("node runtime %s contains symlink %s", runtimeRoot, current)
		}
		if entry.IsDir() {
			name := entry.Name()
			if name == "testdata" || name == "node_modules" || strings.HasPrefix(name, ".") {
				return filepath.SkipDir
			}
			return nil
		}
		if !isNodeExecutableSourceName(entry.Name()) {
			return nil
		}
		absPath, err := resolveRepoPath(root, current, false)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(moduleRoot, absPath)
		if err != nil {
			return err
		}
		discovered = append(discovered, filepath.ToSlash(rel))
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Strings(discovered)
	return discovered, nil
}

func validateNodeCoverageCompleteness(root string, adapter runtimeSecurityAdapter) error {
	discovered, err := discoverNodeRuntimeExecutableFiles(root, adapter.RuntimeRoot)
	if err != nil {
		return fmt.Errorf("%s discover node executable files: %w", adapter.BoundaryID, err)
	}
	if len(discovered) == 0 {
		return fmt.Errorf("%s node runtime contains no executable JS/MJS source files", adapter.BoundaryID)
	}
	included := make(map[string]bool, len(adapter.CoverageIncludes))
	for _, include := range adapter.CoverageIncludes {
		norm := filepath.ToSlash(strings.TrimSpace(include))
		if norm == "" {
			return fmt.Errorf("%s node coverage include is empty", adapter.BoundaryID)
		}
		if included[norm] {
			return fmt.Errorf("%s node coverage duplicates include %q", adapter.BoundaryID, norm)
		}
		included[norm] = true
	}
	var unmeasured []string
	discoveredSet := make(map[string]bool, len(discovered))
	for _, file := range discovered {
		discoveredSet[file] = true
		if !included[file] {
			unmeasured = append(unmeasured, filepath.ToSlash(filepath.Join(adapter.RuntimeRoot, filepath.FromSlash(file))))
		}
	}
	if len(unmeasured) > 0 {
		return fmt.Errorf("%s node coverage adapter omitted executable runtime file(s): %s", adapter.BoundaryID, strings.Join(unmeasured, ", "))
	}
	var unknown []string
	for include := range included {
		if !discoveredSet[include] {
			unknown = append(unknown, include)
		}
	}
	sort.Strings(unknown)
	if len(unknown) > 0 {
		return fmt.Errorf("%s node coverage adapter includes nonexistent runtime file(s): %s", adapter.BoundaryID, strings.Join(unknown, ", "))
	}
	return nil
}

func measureNodeRuntimeCoverage(root, tempDir string, changedPaths []string, adapter runtimeSecurityAdapter) (RuntimeCoverageMeasurement, error) {
	moduleRoot, err := resolveRepoPath(root, adapter.RuntimeRoot, false)
	if err != nil {
		return RuntimeCoverageMeasurement{}, err
	}
	if len(adapter.TestFiles) == 0 || len(adapter.CoverageIncludes) == 0 {
		return RuntimeCoverageMeasurement{}, fmt.Errorf("%s node adapter is incomplete", adapter.BoundaryID)
	}
	if err := validateNodeCoverageCompleteness(root, adapter); err != nil {
		return RuntimeCoverageMeasurement{}, err
	}
	lcovName := strings.ReplaceAll(adapter.BoundaryID, "/", "-") + ".lcov"
	lcovPath, err := resolveRepoPath(root, filepath.Join(tempDir, lcovName), true)
	if err != nil {
		return RuntimeCoverageMeasurement{}, err
	}
	args := []string{"--test", "--experimental-test-coverage"}
	for _, include := range adapter.CoverageIncludes {
		args = append(args, "--test-coverage-include="+include)
	}
	args = append(args,
		"--test-coverage-lines=90",
		"--test-reporter=spec",
		"--test-reporter=lcov",
		"--test-reporter-destination=stdout",
		"--test-reporter-destination="+lcovPath,
	)
	args = append(args, adapter.TestFiles...)
	// #nosec G204,G702 -- executable and flags are fixed; adapter values are compiled constants and no shell is used.
	cmd := exec.Command("node", args...)
	cmd.Dir = moduleRoot
	cmd.Env = withGoWorkOff(os.Environ())
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return RuntimeCoverageMeasurement{}, fmt.Errorf("%s node coverage test failed: %s", adapter.BoundaryID, compactProcessDiagnostic(stdout.String(), stderr.String(), err))
	}
	data, err := readRepoFile(root, lcovPath)
	if err != nil {
		return RuntimeCoverageMeasurement{}, err
	}
	return parseNodeLCOV(root, moduleRoot, data, changedPaths, adapter)
}

func nodeReporterFileURL(path string) string {
	slash := filepath.ToSlash(filepath.Clean(path))
	if !strings.HasPrefix(slash, "/") {
		slash = "/" + slash
	}
	return (&url.URL{Scheme: "file", Path: slash}).String()
}

// extractExactAnchoredTestNames converts an anchored literal alternation such as
// "^(case-a|case-b)$" or "^case-a$" into exact literal test names and rejects
// any wildcard or unanchored selector.
func extractExactAnchoredTestNames(pattern string) ([]string, error) {
	trimmed := strings.TrimSpace(pattern)
	if trimmed == "" {
		return nil, fmt.Errorf("empty test selector")
	}
	if !strings.HasPrefix(trimmed, "^") || !strings.HasSuffix(trimmed, "$") {
		return nil, fmt.Errorf("selector %q must be anchored with ^...$", pattern)
	}
	inner := strings.TrimSuffix(strings.TrimPrefix(trimmed, "^"), "$")
	if strings.HasPrefix(inner, "(") && strings.HasSuffix(inner, ")") {
		inner = strings.TrimSuffix(strings.TrimPrefix(inner, "("), ")")
	}
	rawParts := strings.Split(inner, "|")
	var names []string
	seen := map[string]bool{}
	for _, part := range rawParts {
		part = strings.TrimSuffix(strings.TrimPrefix(part, "^"), "$")
		if err := validateExactMandatoryTestName(part); err != nil {
			return nil, fmt.Errorf("selector %q contains non-literal test name %q: %w", pattern, part, err)
		}
		if !seen[part] {
			seen[part] = true
			names = append(names, part)
		}
	}
	if len(names) == 0 {
		return nil, fmt.Errorf("selector %q defines no mandatory test names", pattern)
	}
	return names, nil
}

func buildExactNodeNamePattern(requiredTests []string) string {
	topNames := map[string]bool{}
	var ordered []string
	for _, full := range requiredTests {
		top, _, _ := strings.Cut(full, "/")
		if !topNames[top] {
			topNames[top] = true
			ordered = append(ordered, regexp.QuoteMeta(top))
		}
		if full != top && !topNames[full] {
			topNames[full] = true
			ordered = append(ordered, regexp.QuoteMeta(full))
		}
	}
	sort.Strings(ordered)
	// Also allow subtest leaf names so Node's --test-name-pattern matches both
	// parent and required nested subtests without silently skipping subtests.
	leafSeen := map[string]bool{}
	for _, full := range requiredTests {
		if _, sub, hasSub := strings.Cut(full, "/"); hasSub {
			for _, seg := range strings.Split(sub, "/") {
				q := regexp.QuoteMeta(seg)
				if !leafSeen[q] && !topNames[seg] {
					leafSeen[q] = true
					ordered = append(ordered, q)
				}
			}
		}
	}
	return "^(" + strings.Join(ordered, "|") + ")$"
}

func runNodeRuntimeNegativeTest(root string, adapter runtimeSecurityAdapter, pattern, label string) error {
	names, err := extractExactAnchoredTestNames(pattern)
	if err != nil {
		return fmt.Errorf("%s %s negative test selector invalid: %w", adapter.BoundaryID, label, err)
	}
	return runNodeRuntimeMandatoryTests(root, adapter, names, label)
}

// runNodeRuntimeMandatoryTests executes Node's built-in test runner with a
// structured NDJSON reporter and verifies that every explicitly mandated test
// (and required subtest) actually started, passed, was neither skipped nor
// marked todo/cancelled, and originated from the adapter's declared test files.
// A zero exit code with zero matching tests ALWAYS fails closed (ENG-03).
func runNodeRuntimeMandatoryTests(root string, adapter runtimeSecurityAdapter, requiredTests []string, label string) error {
	moduleRoot, err := resolveRepoPath(root, adapter.RuntimeRoot, false)
	if err != nil {
		return err
	}
	if len(adapter.TestFiles) == 0 {
		return fmt.Errorf("%s node adapter has no test files", adapter.BoundaryID)
	}
	if len(requiredTests) == 0 {
		return fmt.Errorf("%s %s requires at least one explicit mandatory test name", adapter.BoundaryID, label)
	}
	for _, name := range requiredTests {
		if err := validateExactMandatoryTestName(name); err != nil {
			return fmt.Errorf("%s %s mandatory test name invalid: %w", adapter.BoundaryID, label, err)
		}
	}

	reporterDir, err := os.MkdirTemp(root, ".cmdr-node-reporter-")
	if err != nil {
		return fmt.Errorf("%s create node test reporter temp dir: %w", adapter.BoundaryID, err)
	}
	defer func() {
		_ = os.RemoveAll(reporterDir) // #nosec G703 -- reporterDir is created beneath validated repository root.
	}()
	reporterPath := filepath.Join(reporterDir, "reporter.mjs")
	if _, err := writeRepoFile(root, reporterPath, []byte(nodeTestNDJSONReporterSource)); err != nil {
		return fmt.Errorf("%s write node test reporter: %w", adapter.BoundaryID, err)
	}

	pattern := buildExactNodeNamePattern(requiredTests)
	args := []string{
		"--test",
		"--test-reporter=" + nodeReporterFileURL(reporterPath),
		"--test-name-pattern=" + pattern,
	}
	args = append(args, adapter.TestFiles...)
	// #nosec G204,G702 -- executable and flags are fixed; test files and names are validated constants and no shell is used.
	cmd := exec.Command("node", args...)
	cmd.Dir = moduleRoot
	cmd.Env = withGoWorkOff(os.Environ())
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	runErr := cmd.Run()
	if runErr != nil {
		return fmt.Errorf("%s %s node test execution failed: %s", adapter.BoundaryID, label, compactProcessDiagnostic(stdout.String(), stderr.String(), runErr))
	}
	if err := verifyNodeMandatoryTestExecution(stdout.Bytes(), moduleRoot, adapter.TestFiles, requiredTests); err != nil {
		return fmt.Errorf("%s %s node test evidence invalid: %w", adapter.BoundaryID, label, err)
	}
	return nil
}

func normalizeNodeEventFile(moduleRoot, eventFile string) (string, bool) {
	raw := strings.TrimSpace(strings.TrimPrefix(eventFile, "file://"))
	if raw == "" {
		return "", false
	}
	p := raw
	if !filepath.IsAbs(p) {
		p = filepath.Join(moduleRoot, filepath.FromSlash(p))
	}
	rel, err := filepath.Rel(moduleRoot, filepath.Clean(p))
	if err != nil || strings.HasPrefix(rel, "..") || filepath.IsAbs(rel) {
		return "", false
	}
	return filepath.ToSlash(rel), true
}

// verifyNodeMandatoryTestExecution validates the structured NDJSON event stream
// emitted by nodeTestNDJSONReporterSource. It rejects zero-match exit-0 runs,
// file-wrapper-only events, skipped/todo/cancelled tests, pass-without-start
// metadata entries, foreign test files, and any test/subtest failure.
func verifyNodeMandatoryTestExecution(output []byte, moduleRoot string, expectedTestFiles []string, requiredTests []string) error {
	if len(requiredTests) == 0 {
		return fmt.Errorf("required Node test list is empty")
	}
	allowedFiles := make(map[string]bool, len(expectedTestFiles))
	fileBasenames := make(map[string]bool, len(expectedTestFiles))
	for _, tf := range expectedTestFiles {
		norm := filepath.ToSlash(strings.TrimSpace(tf))
		if norm == "" {
			continue
		}
		allowedFiles[norm] = true
		fileBasenames[filepath.Base(norm)] = true
	}

	const (
		nodeStateStarted uint8 = 1 << iota
		nodeStatePassed
		nodeStateSkipped
		nodeStateTodo
		nodeStateCancelled
		nodeStateFailed
	)
	observed := map[string]uint8{}
	stacks := map[string][]string{}
	eventCount := 0

	scanner := bufio.NewScanner(bytes.NewReader(output))
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var ev nodeTestEvent
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			return fmt.Errorf("invalid Node test JSON event %q: %w", line, err)
		}
		eventCount++
		if ev.Type != "test:start" && ev.Type != "test:pass" && ev.Type != "test:fail" {
			continue
		}
		relFile, ok := normalizeNodeEventFile(moduleRoot, ev.File)
		if !ok || !allowedFiles[relFile] {
			if ev.Type == "test:fail" {
				return fmt.Errorf("node test failed in %q (%q)", ev.File, ev.Name)
			}
			continue
		}
		name := strings.TrimSpace(ev.Name)
		if name == "" || ev.Nesting < 0 {
			continue
		}
		// Ignore top-level file wrapper entries emitted when Node runs a file
		// with zero matching tests (e.g. name == "state.test.mjs", nesting == 0).
		if ev.Nesting == 0 && fileBasenames[name] {
			if ev.Type == "test:fail" {
				return fmt.Errorf("node test file %q failed", relFile)
			}
			continue
		}

		stack := stacks[relFile]
		if ev.Type == "test:start" {
			if ev.Nesting > len(stack) {
				return fmt.Errorf("invalid Node test nesting %d for %q in %s", ev.Nesting, name, relFile)
			}
			stack = append(stack[:ev.Nesting], name)
			stacks[relFile] = stack
			fullName := strings.Join(stack, "/")
			observed[fullName] |= nodeStateStarted
			continue
		}

		var fullName string
		if ev.Nesting < len(stack) && stack[ev.Nesting] == name {
			fullName = strings.Join(stack[:ev.Nesting+1], "/")
			stacks[relFile] = stack[:ev.Nesting]
		} else {
			// Pass/fail without matching prior test:start (metadata-only / forged).
			prefix := stack
			if ev.Nesting < len(prefix) {
				prefix = prefix[:ev.Nesting]
			}
			parts := append(append([]string(nil), prefix...), name)
			fullName = strings.Join(parts, "/")
		}

		if ev.Type == "test:fail" {
			observed[fullName] |= nodeStateFailed
			return fmt.Errorf("node test %q in %s failed (failureType=%q)", fullName, relFile, ev.FailureType)
		}
		if ev.Skip {
			observed[fullName] |= nodeStateSkipped
		}
		if ev.Todo {
			observed[fullName] |= nodeStateTodo
		}
		if ev.Cancelled {
			observed[fullName] |= nodeStateCancelled
		}
		if !ev.Skip && !ev.Todo && !ev.Cancelled && observed[fullName]&nodeStateStarted != 0 {
			observed[fullName] |= nodeStatePassed
		}
	}
	if err := scanner.Err(); err != nil {
		return fmt.Errorf("scan Node test reporter output: %w", err)
	}
	if eventCount == 0 {
		return fmt.Errorf("node test runner produced zero structured test events")
	}

	for _, req := range requiredTests {
		state, exists := observed[req]
		if !exists {
			return fmt.Errorf("required Node test %q did not execute", req)
		}
		if state&nodeStateFailed != 0 {
			return fmt.Errorf("required Node test %q failed", req)
		}
		if state&nodeStateSkipped != 0 {
			return fmt.Errorf("required Node test %q was skipped", req)
		}
		if state&nodeStateTodo != 0 {
			return fmt.Errorf("required Node test %q was marked todo", req)
		}
		if state&nodeStateCancelled != 0 {
			return fmt.Errorf("required Node test %q was cancelled", req)
		}
		if state&(nodeStateStarted|nodeStatePassed) != (nodeStateStarted | nodeStatePassed) {
			return fmt.Errorf("required Node test %q did not start and pass cleanly (state=%d)", req, state)
		}
	}
	return nil
}

func parseNodeLCOV(root, moduleRoot string, data []byte, changedPaths []string, adapter runtimeSecurityAdapter) (RuntimeCoverageMeasurement, error) {
	changed := map[string]bool{}
	for _, path := range changedPaths {
		changed[filepath.ToSlash(path)] = true
	}
	expected := map[string]bool{}
	for _, include := range adapter.CoverageIncludes {
		expected[filepath.ToSlash(filepath.Join(adapter.RuntimeRoot, filepath.FromSlash(include)))] = true
	}
	seen := map[string]bool{}
	var current string
	var lf, lh int
	var total, covered, changedTotal, changedCovered int
	flush := func() error {
		if current == "" {
			return nil
		}
		if lf <= 0 || lh < 0 || lh > lf {
			return fmt.Errorf("invalid LCOV line totals for %s", current)
		}
		repoPath, err := normalizeNodeCoveragePath(root, moduleRoot, current)
		if err != nil {
			return err
		}
		if !expected[repoPath] {
			return fmt.Errorf("node coverage source %s is outside expected sources", repoPath)
		}
		seen[repoPath] = true
		total += lf
		covered += lh
		if changed[repoPath] {
			changedTotal += lf
			changedCovered += lh
		}
		current, lf, lh = "", 0, 0
		return nil
	}

	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		switch {
		case strings.HasPrefix(line, "SF:"):
			if current != "" {
				return RuntimeCoverageMeasurement{}, fmt.Errorf("LCOV source record missing end_of_record")
			}
			current = strings.TrimSpace(strings.TrimPrefix(line, "SF:"))
		case strings.HasPrefix(line, "LF:"):
			value, err := strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(line, "LF:")))
			if err != nil {
				return RuntimeCoverageMeasurement{}, fmt.Errorf("invalid LCOV LF value")
			}
			lf = value
		case strings.HasPrefix(line, "LH:"):
			value, err := strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(line, "LH:")))
			if err != nil {
				return RuntimeCoverageMeasurement{}, fmt.Errorf("invalid LCOV LH value")
			}
			lh = value
		case line == "end_of_record":
			if err := flush(); err != nil {
				return RuntimeCoverageMeasurement{}, err
			}
		}
	}
	if current != "" {
		if err := flush(); err != nil {
			return RuntimeCoverageMeasurement{}, err
		}
	}
	if total == 0 {
		return RuntimeCoverageMeasurement{}, fmt.Errorf("%s node LCOV contains no executable lines", adapter.BoundaryID)
	}
	for source := range expected {
		if !seen[source] {
			return RuntimeCoverageMeasurement{}, fmt.Errorf("node coverage omitted expected source %s", source)
		}
	}
	result := RuntimeCoverageMeasurement{
		GlobalPercent:     100 * float64(covered) / float64(total),
		TotalStatements:   total,
		CoveredStatements: covered,
	}
	if changedTotal > 0 {
		result.ChangedExecutableStmts = changedTotal
		result.ChangedExecutablePercent = 100 * float64(changedCovered) / float64(changedTotal)
	}
	return result, nil
}

func normalizeNodeCoveragePath(root, moduleRoot, reported string) (string, error) {
	reported = strings.TrimSpace(strings.TrimPrefix(reported, "file://"))
	if reported == "" {
		return "", fmt.Errorf("node LCOV source path is empty")
	}
	path := reported
	if !filepath.IsAbs(path) {
		path = filepath.Join(moduleRoot, filepath.FromSlash(path))
	}
	rel, err := filepath.Rel(root, filepath.Clean(path))
	if err != nil {
		return "", err
	}
	normalized, err := normalizeChangedPaths([]string{filepath.ToSlash(rel)})
	if err != nil || len(normalized) != 1 {
		return "", fmt.Errorf("node LCOV source escapes repository: %s", reported)
	}
	return normalized[0], nil
}

func compactProcessDiagnostic(stdout, stderr string, runErr error) string {
	for _, value := range []string{stderr, stdout} {
		value = strings.TrimSpace(value)
		if value != "" {
			if len(value) > 4000 {
				return value[:4000] + "...[truncated]"
			}
			return value
		}
	}
	return runErr.Error()
}
