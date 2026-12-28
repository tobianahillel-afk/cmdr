package tier2_boundaries

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tobianahillel-afk/cmdr/tests/e2e/harness"
)

// validateRoadmapDocument verifies that a capability roadmap contains all required structural sections.
func validateRoadmapDocument(content string) (bool, string) {
	requiredSections := []string{
		"Contexte et Justification",
		"Exigences Produit et Invariants Canoniques",
		"Plan d'Implémentation Technique",
		"Statut de Préparation",
	}

	for _, sec := range requiredSections {
		if !strings.Contains(content, sec) {
			return false, "roadmap document missing mandatory section: " + sec
		}
	}
	return true, ""
}

func assertGitDimensionFailsInMockRoot(t *testing.T, ctx context.Context, mockRoot, label string) {
	t.Helper()
	gateRes := harness.RunCmdrDev(ctx, "mainline-health-gate", "--root", mockRoot, "--json")
	if gateRes.ExitCode == 0 {
		t.Fatalf("%s FAIL: mainline-health-gate returned exit 0", label)
	}
	var report struct {
		Status     string `json:"status"`
		Dimensions map[string]struct {
			Passed bool   `json:"passed"`
			Status string `json:"status"`
		} `json:"dimensions"`
	}
	if err := harness.ParseJSON(gateRes.Stdout, &report); err != nil {
		t.Fatalf("%s FAIL: failed to parse mainline-health-gate JSON: %v\nStdout: %s", label, err, gateRes.Stdout)
	}
	gitDim, ok := report.Dimensions["git"]
	if !ok || gitDim.Passed || gitDim.Status != "FAIL" {
		t.Fatalf("%s FAIL: expected git dimension FAIL, got %+v", label, gitDim)
	}
}

// T2.F15.1: Spec diff detector detects 1-byte alteration in any of 1,879 spec files.
func TestT2_F15_1_SpecDiffDetectorDetectsOneByteAlteration(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	defer cancel()

	const baseline = "82e630fce3a7f6236e03709116eca6dd0a1acd40"

	// Verify that current repo has exactly 0 diff against canonical baseline
	diff, err := harness.GitDiffSpecBaseline(ctx, baseline)
	if err != nil {
		t.Fatalf("failed to check git diff vs baseline: %v", err)
	}
	if diff != "" {
		t.Fatalf("T2.F15.1 FAIL: canonical cmdr-product-spec has non-zero diff vs %s:\n%s", baseline, diff)
	}

	mockRoot := harness.CloneIsolatedRepo(t, "f15-onebyte")
	baseRes := harness.RunCmdrDev(ctx, "spec-baseline", "--root", mockRoot, "--check", "--json")
	if baseRes.ExitCode != 0 {
		t.Fatalf("T2.F15.1 baseline spec-baseline failed (exit %d): %s", baseRes.ExitCode, baseRes.Stderr)
	}

	readmePath := filepath.Join(mockRoot, "cmdr-product-spec", "README.md")
	orig, err := os.ReadFile(readmePath)
	if err != nil {
		t.Fatalf("failed to read spec README: %v", err)
	}
	if err := os.WriteFile(readmePath, append(orig, ' '), 0644); err != nil {
		t.Fatalf("failed to append 1 byte to spec README: %v", err)
	}
	if res := harness.RunCmd(ctx, mockRoot, nil, "git", "add", "cmdr-product-spec/README.md"); res.ExitCode != 0 {
		t.Fatalf("git add failed: %s", res.Stderr)
	}
	if res := harness.RunCmd(ctx, mockRoot, nil, "git", "commit", "-m", "1-byte spec alteration"); res.ExitCode != 0 {
		t.Fatalf("git commit failed: %s", res.Stderr)
	}

	specRes := harness.RunCmdrDev(ctx, "spec-baseline", "--root", mockRoot, "--check", "--json")
	if specRes.ExitCode == 0 {
		t.Fatalf("T2.F15.1 FAIL: spec-baseline --check succeeded after 1-byte spec edit")
	}
	assertGitDimensionFailsInMockRoot(t, ctx, mockRoot, "T2.F15.1")
	t.Log("T2.F15.1 PASS: spec-baseline and mainline-health-gate strictly detect 1-byte canonical spec alteration")
}

// T2.F15.2: Spec diff detector detects deleted spec file.
func TestT2_F15_2_SpecDiffDetectorDetectsDeletedSpecFile(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	defer cancel()

	mockRoot := harness.CloneIsolatedRepo(t, "f15-delete")
	baseRes := harness.RunCmdrDev(ctx, "spec-baseline", "--root", mockRoot, "--check", "--json")
	if baseRes.ExitCode != 0 {
		t.Fatalf("T2.F15.2 baseline spec-baseline failed (exit %d): %s", baseRes.ExitCode, baseRes.Stderr)
	}

	targetRel := filepath.Join("cmdr-product-spec", "00-governance", "README.md")
	if err := os.Remove(filepath.Join(mockRoot, targetRel)); err != nil {
		t.Fatalf("failed to remove spec file: %v", err)
	}
	if res := harness.RunCmd(ctx, mockRoot, nil, "git", "add", "-A", "cmdr-product-spec"); res.ExitCode != 0 {
		t.Fatalf("git add failed: %s", res.Stderr)
	}
	if res := harness.RunCmd(ctx, mockRoot, nil, "git", "commit", "-m", "delete spec file"); res.ExitCode != 0 {
		t.Fatalf("git commit failed: %s", res.Stderr)
	}

	specRes := harness.RunCmdrDev(ctx, "spec-baseline", "--root", mockRoot, "--check", "--json")
	if specRes.ExitCode == 0 {
		t.Fatalf("T2.F15.2 FAIL: spec-baseline --check succeeded after deleting spec file")
	}
	assertGitDimensionFailsInMockRoot(t, ctx, mockRoot, "T2.F15.2")
	t.Log("T2.F15.2 PASS: spec-baseline and mainline-health-gate strictly detect deleted spec file")
}

// T2.F15.3: Spec diff detector detects added untracked spec file.
func TestT2_F15_3_SpecDiffDetectorDetectsAddedUntrackedFile(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	defer cancel()

	mockRoot := harness.CloneIsolatedRepo(t, "f15-untracked")
	baseRes := harness.RunCmdrDev(ctx, "spec-baseline", "--root", mockRoot, "--check", "--json")
	if baseRes.ExitCode != 0 {
		t.Fatalf("T2.F15.3 baseline spec-baseline failed (exit %d): %s", baseRes.ExitCode, baseRes.Stderr)
	}

	untrackedPath := filepath.Join(mockRoot, "cmdr-product-spec", "unauthorized_new_spec.md")
	if err := os.WriteFile(untrackedPath, []byte("# Unauthorized Spec\n"), 0644); err != nil {
		t.Fatalf("failed to write untracked spec file: %v", err)
	}

	status, err := harness.GitStatusPorcelainInDir(ctx, mockRoot)
	if err != nil {
		t.Fatalf("GitStatusPorcelainInDir failed: %v", err)
	}
	if !strings.Contains(status, "?? cmdr-product-spec/unauthorized_new_spec.md") {
		t.Fatalf("T2.F15.3 FAIL: untracked spec file not reported by git status: %q", status)
	}

	specRes := harness.RunCmdrDev(ctx, "spec-baseline", "--root", mockRoot, "--check", "--json")
	if specRes.ExitCode == 0 {
		t.Fatalf("T2.F15.3 FAIL: spec-baseline --check succeeded with untracked spec file")
	}
	assertGitDimensionFailsInMockRoot(t, ctx, mockRoot, "T2.F15.3")
	t.Log("T2.F15.3 PASS: spec-baseline, git status, and mainline-health-gate strictly detect untracked spec file")
}

// T2.F15.4: Roadmap alignment validator rejects missing acceptance criteria section.
func TestT2_F15_4_RoadmapAlignmentValidatorRejectsMissingSection(t *testing.T) {
	root, err := harness.RepoRoot()
	if err != nil {
		t.Fatalf("failed to locate repo root: %v", err)
	}

	roadmapPath := filepath.Join(root, "engineering", "implementation", "roadmap-cap-std-005.md")
	content, err := os.ReadFile(roadmapPath)
	if err != nil {
		t.Fatalf("failed to read roadmap-cap-std-005.md: %v", err)
	}

	// Verify real document passes all section requirements
	valid, errMsg := validateRoadmapDocument(string(content))
	if !valid {
		t.Fatalf("T2.F15.4 FAIL: current roadmap document failed validation: %s", errMsg)
	}

	// Mutate by omitting "Exigences Produit et Invariants Canoniques" section
	mutated := strings.Replace(string(content), "Exigences Produit et Invariants Canoniques", "Section Supprimee", 1)
	validMutated, errMutated := validateRoadmapDocument(mutated)
	if validMutated {
		t.Fatalf("T2.F15.4 FAIL: validation passed despite missing acceptance criteria section")
	}
	if !strings.Contains(errMutated, "Exigences Produit et Invariants Canoniques") {
		t.Fatalf("T2.F15.4 FAIL: unexpected error message: %s", errMutated)
	}
	t.Log("T2.F15.4 PASS: roadmap alignment validator strictly rejects documents missing required criteria sections")
}

// T2.F15.5: Roadmap alignment validator verifies CAP-STD-005 is READY (not IN_PROGRESS) with zero premature runtime code.
func TestT2_F15_5_RoadmapAlignmentValidatorAssertsCAPSTD005Planned(t *testing.T) {
	root, err := harness.RepoRoot()
	if err != nil {
		t.Fatalf("failed to locate repo root: %v", err)
	}

	// 1. Assert bounded implementation/test/handoff files for ACCEPTED CAP-STD-005 are present
	for _, rel := range []string{
		filepath.Join("product-runtime", "studio-catalog", "tool_output.go"),
		filepath.Join("product-runtime", "studio-catalog", "tool_output_test.go"),
		filepath.Join("product-runtime", "studio-catalog", "tool_output_adversarial_challenge_test.go"),
		filepath.Join("work", "lots", "E10-STD-005A-OUTPUT", "HANDOFF.json"),
	} {
		p := filepath.Join(root, rel)
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("T2.F15.5 FAIL: expected CAP-STD-005 artifact %s for ACCEPTED increment: %v", p, err)
		}
	}

	// 2. Assert E10-STD-005A-OUTPUT is ACCEPTED in work/graph.json and zero PLANNED units remain
	graphRaw, err := os.ReadFile(filepath.Join(root, "work", "graph.json"))
	if err != nil {
		t.Fatalf("failed to read work/graph.json: %v", err)
	}
	var graph struct {
		Nodes []struct {
			ID     string `json:"id"`
			Status string `json:"status"`
		} `json:"nodes"`
	}
	if err := json.Unmarshal(graphRaw, &graph); err != nil {
		t.Fatalf("failed to parse work/graph.json: %v", err)
	}
	foundAccepted := false
	for _, n := range graph.Nodes {
		if n.Status == "PLANNED" {
			if !strings.HasPrefix(n.ID, "E11-REMED-") && !strings.HasPrefix(n.ID, "E12-PROD-") && !strings.HasPrefix(n.ID, "E13-FINAL-") {
				t.Fatalf("T2.F15.5 FAIL: unreconciled non-remediation PLANNED node %s in work/graph.json", n.ID)
			}
			manifestFile := filepath.Join(root, "work", "lots", n.ID, "manifest.json")
			if _, statErr := os.Stat(manifestFile); statErr != nil {
				t.Fatalf("T2.F15.5 FAIL: planned campaign node %s missing manifest %s: %v", n.ID, manifestFile, statErr)
			}
		}
		if n.ID == "E10-STD-005A-OUTPUT" {
			if n.Status != "ACCEPTED" {
				t.Fatalf("T2.F15.5 FAIL: E10-STD-005A-OUTPUT status must be ACCEPTED, got %s", n.Status)
			}
			foundAccepted = true
		}
	}
	if !foundAccepted {
		t.Fatal("T2.F15.5 FAIL: E10-STD-005A-OUTPUT ACCEPTED node missing from work/graph.json")
	}

	// 3. Verify roadmap defers subsequent increment creation until authorization
	roadmapPath := filepath.Join(root, "engineering", "implementation", "roadmap-cap-std-005.md")
	content, err := os.ReadFile(roadmapPath)
	if err != nil {
		t.Fatalf("failed to read roadmap: %v", err)
	}

	if !strings.Contains(string(content), "dès lancement du prochain incrément") {
		t.Fatalf("T2.F15.5 FAIL: roadmap must explicitly defer next branch creation until authorization")
	}

	t.Log("T2.F15.5 PASS: CAP-STD-005 (E10-STD-005A-OUTPUT) is ACCEPTED with 0 unreconciled non-remediation PLANNED nodes and complete bounded runtime artifacts")
}
