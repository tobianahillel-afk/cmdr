package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestENG03_VerifyNodeMandatoryTestExecutionMatrix(t *testing.T) {
	moduleRoot := t.TempDir()
	testFile := filepath.Join(moduleRoot, "security.test.mjs")
	files := []string{"security.test.mjs"}

	ev := func(typ, name string, nesting int, skip, todo, cancelled bool, failType string) string {
		skipStr, todoStr, cancelStr := "false", "false", "false"
		if skip {
			skipStr = "true"
		}
		if todo {
			todoStr = "true"
		}
		if cancelled {
			cancelStr = "true"
		}
		fileEsc := strings.ReplaceAll(filepath.ToSlash(testFile), `"`, `\"`)
		return `{"type":"` + typ + `","name":"` + name + `","nesting":` + string(rune('0'+nesting)) +
			`,"file":"` + fileEsc + `","skip":` + skipStr + `,"todo":` + todoStr +
			`,"cancelled":` + cancelStr + `,"testType":"test","failureType":"` + failType + `"}` + "\n"
	}

	cases := []struct {
		name      string
		stream    string
		required  []string
		wantError bool
	}{
		{
			name:      "nonexistent_filter_file_wrapper_only",
			stream:    ev("test:start", "security.test.mjs", 0, false, false, false, "") + ev("test:pass", "security.test.mjs", 0, false, false, false, ""),
			required:  []string{"nonexistent-case"},
			wantError: true,
		},
		{
			name:      "renamed_test_rejected",
			stream:    ev("test:start", "new-renamed-case", 0, false, false, false, "") + ev("test:pass", "new-renamed-case", 0, false, false, false, ""),
			required:  []string{"old-expected-case"},
			wantError: true,
		},
		{
			name:      "skipped_test_rejected",
			stream:    ev("test:start", "skipped-case", 0, false, false, false, "") + ev("test:pass", "skipped-case", 0, true, false, false, ""),
			required:  []string{"skipped-case"},
			wantError: true,
		},
		{
			name:      "todo_test_rejected",
			stream:    ev("test:start", "todo-case", 0, false, false, false, "") + ev("test:pass", "todo-case", 0, false, true, false, ""),
			required:  []string{"todo-case"},
			wantError: true,
		},
		{
			name:      "cancelled_test_rejected",
			stream:    ev("test:start", "cancelled-case", 0, false, false, false, "") + ev("test:pass", "cancelled-case", 0, false, false, true, ""),
			required:  []string{"cancelled-case"},
			wantError: true,
		},
		{
			name:      "metadata_only_pass_without_start_rejected",
			stream:    ev("test:pass", "forged-case", 0, false, false, false, ""),
			required:  []string{"forged-case"},
			wantError: true,
		},
		{
			name:      "real_executed_and_passing_test_accepted",
			stream:    ev("test:start", "real-case", 0, false, false, false, "") + ev("test:pass", "real-case", 0, false, false, false, ""),
			required:  []string{"real-case"},
			wantError: false,
		},
		{
			name: "mandatory_subtest_passing_accepted",
			stream: ev("test:start", "parent-case", 0, false, false, false, "") +
				ev("test:start", "sub-case", 1, false, false, false, "") +
				ev("test:pass", "sub-case", 1, false, false, false, "") +
				ev("test:pass", "parent-case", 0, false, false, false, ""),
			required:  []string{"parent-case/sub-case"},
			wantError: false,
		},
		{
			name: "mandatory_subtest_failing_rejected",
			stream: ev("test:start", "parent-case", 0, false, false, false, "") +
				ev("test:start", "sub-case", 1, false, false, false, "") +
				ev("test:fail", "sub-case", 1, false, false, false, "testCodeFailure") +
				ev("test:fail", "parent-case", 0, false, false, false, "subtestsFailed"),
			required:  []string{"parent-case/sub-case"},
			wantError: true,
		},
		{
			name:      "empty_stream_rejected",
			stream:    "",
			required:  []string{"real-case"},
			wantError: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := verifyNodeMandatoryTestExecution([]byte(tc.stream), moduleRoot, files, tc.required)
			if (err != nil) != tc.wantError {
				t.Fatalf("case %s: err=%v wantError=%v", tc.name, err, tc.wantError)
			}
		})
	}
}

func TestENG03_LiveNodeRunnerRejectsZeroMatchSkippedRenamedAndSubtestFailure(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not installed")
	}
	root := t.TempDir()
	runtimeDir := filepath.Join(root, "product-runtime", "sample-node")
	if err := os.MkdirAll(runtimeDir, 0o750); err != nil {
		t.Fatal(err)
	}
	testSrc := `import test from "node:test";
import assert from "node:assert/strict";

test("real-passing-case", () => { assert.equal(1, 1); });
test.skip("declared-skip-case", () => {});
test("runtime-skip-case", (t) => { t.skip("skipped at runtime"); });
test("parent-with-passing-sub", async (t) => {
  await t.test("required-sub-ok", () => { assert.equal(2, 2); });
});
test("parent-with-failing-sub", async (t) => {
  await t.test("required-sub-fail", () => { assert.equal(2, 3); });
});
`
	if err := os.WriteFile(filepath.Join(runtimeDir, "sample.test.mjs"), []byte(testSrc), 0o600); err != nil {
		t.Fatal(err)
	}
	adapter := runtimeSecurityAdapter{
		BoundaryID:  "sample-node-runtime",
		RuntimeRoot: "product-runtime/sample-node",
		RuntimeKind: "node",
		TestFiles:   []string{"sample.test.mjs"},
	}

	// 1. Nonexistent filter: Node exits 0, validator MUST fail closed.
	if err := runNodeRuntimeMandatoryTests(root, adapter, []string{"nonexistent-filter-xyz"}, "nonexistent"); err == nil {
		t.Fatal("expected nonexistent filter to fail closed despite Node exit 0")
	}
	// 2. Renamed test: fails closed.
	if err := runNodeRuntimeMandatoryTests(root, adapter, []string{"old-name-before-rename"}, "renamed"); err == nil {
		t.Fatal("expected renamed test to fail closed")
	}
	// 3. Declared and runtime skipped tests: fail closed.
	if err := runNodeRuntimeMandatoryTests(root, adapter, []string{"declared-skip-case"}, "declared-skip"); err == nil {
		t.Fatal("expected test.skip to fail closed")
	}
	if err := runNodeRuntimeMandatoryTests(root, adapter, []string{"runtime-skip-case"}, "runtime-skip"); err == nil {
		t.Fatal("expected t.skip to fail closed")
	}
	// 4. Real passing test & passing mandatory subtest: succeed.
	if err := runNodeRuntimeMandatoryTests(root, adapter, []string{"real-passing-case", "parent-with-passing-sub/required-sub-ok"}, "passing"); err != nil {
		t.Fatalf("expected real passing test and subtest to succeed, got: %v", err)
	}
	// 5. Failing mandatory subtest: fails closed.
	if err := runNodeRuntimeMandatoryTests(root, adapter, []string{"parent-with-failing-sub/required-sub-fail"}, "failing-sub"); err == nil {
		t.Fatal("expected failing mandatory subtest to fail closed")
	}
}

func TestENG04_NodeCoverageFailsClosedOnUnmeasuredExecutableFile(t *testing.T) {
	root := t.TempDir()
	runtimeDir := filepath.Join(root, "product-runtime", "sample-frontend")
	if err := os.MkdirAll(runtimeDir, 0o750); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"state.mjs", "new-critical.mjs", "state.test.mjs"} {
		if err := os.WriteFile(filepath.Join(runtimeDir, name), []byte("export const x = 1;\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	adapter := runtimeSecurityAdapter{
		BoundaryID:       "sample-frontend-runtime",
		RuntimeRoot:      "product-runtime/sample-frontend",
		RuntimeKind:      "node",
		TestFiles:        []string{"state.test.mjs"},
		CoverageIncludes: []string{"state.mjs"},
	}
	err := validateNodeCoverageCompleteness(root, adapter)
	if err == nil || !strings.Contains(err.Error(), "new-critical.mjs") {
		t.Fatalf("expected unmeasured new-critical.mjs to fail closed, got: %v", err)
	}

	adapter.CoverageIncludes = []string{"state.mjs", "new-critical.mjs"}
	if err := validateNodeCoverageCompleteness(root, adapter); err != nil {
		t.Fatalf("expected complete coverage includes to pass, got: %v", err)
	}

	// Verify real repo event-search-frontend discovers all 6 executable files.
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	frontendAdapter := runtimeSecurityAdapters()["event-search-frontend-runtime"]
	if err := validateNodeCoverageCompleteness(repoRoot, frontendAdapter); err != nil {
		t.Fatalf("real event-search-frontend adapter failed coverage completeness: %v", err)
	}
}
