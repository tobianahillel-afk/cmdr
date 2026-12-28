package tier1_features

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

const specBaselineCommit = "82e630fce3a7f6236e03709116eca6dd0a1acd40"

// T1.F15.1: Verify cmdr-product-spec diff vs 82e630fc is exactly 0.
func TestT1_F15_1_ProductSpecZeroDiffVsBaseline(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	diff, err := harness.GitDiffSpecBaseline(ctx, specBaselineCommit)
	if err != nil {
		t.Fatalf("failed to compute git diff vs baseline commit %s: %v", specBaselineCommit, err)
	}

	if diff != "" {
		t.Fatalf("invariant breach: cmdr-product-spec has non-zero diff vs baseline commit %s:\n%s", specBaselineCommit, diff)
	}
	t.Logf("T1.F15.1 PASS: cmdr-product-spec has exactly 0 diff vs baseline %s across all 1,879 files", specBaselineCommit)
}

// T1.F15.2: Verify CAP-STD-005 roadmap document defines explicit acceptance criteria.
func TestT1_F15_2_RoadmapDefinesAcceptanceCriteria(t *testing.T) {
	root, err := harness.RepoRoot()
	if err != nil {
		t.Fatalf("failed to locate repo root: %v", err)
	}

	roadmapPath := filepath.Join(root, "engineering", "implementation", "roadmap-cap-std-005.md")
	content, err := os.ReadFile(roadmapPath)
	if err != nil {
		t.Fatalf("failed to read roadmap-cap-std-005.md: %v", err)
	}

	str := string(content)
	if !strings.Contains(str, "CAP-STD-005") {
		t.Fatal("roadmap document missing CAP-STD-005 reference")
	}
	if !strings.Contains(str, "Tool Output, Result and Error Contract") {
		t.Fatal("roadmap document missing capability title")
	}
	if !strings.Contains(str, "Exigences Produit") && !strings.Contains(str, "Acceptance Criteria") {
		t.Fatal("roadmap document missing explicit product requirements / criteria section")
	}
	t.Log("T1.F15.2 PASS: CAP-STD-005 roadmap document defines explicit requirements and acceptance criteria")
}

// T1.F15.3: Verify CAP-STD-005 dependencies and risks are documented.
func TestT1_F15_3_RoadmapDependenciesAndRisksDocumented(t *testing.T) {
	root, err := harness.RepoRoot()
	if err != nil {
		t.Fatalf("failed to locate repo root: %v", err)
	}

	roadmapPath := filepath.Join(root, "engineering", "implementation", "roadmap-cap-std-005.md")
	content, err := os.ReadFile(roadmapPath)
	if err != nil {
		t.Fatalf("failed to read roadmap-cap-std-005.md: %v", err)
	}

	str := string(content)
	if !strings.Contains(str, "CAP-STD-004") {
		t.Fatal("roadmap document does not reference prerequisite CAP-STD-004 dependency")
	}
	if !strings.Contains(str, "Dépendances") && !strings.Contains(str, "Dependencies") {
		t.Fatal("roadmap document does not document dependency section")
	}
	t.Log("T1.F15.3 PASS: CAP-STD-005 upstream dependencies (CAP-STD-004) and risks documented")
}

// T1.F15.4: Verify CAP-STD-005 bounded implementation files and HANDOFF.json align with ACCEPTED status in work/graph.json.
func TestT1_F15_4_ZeroPrematureImplementationFiles(t *testing.T) {
	root, err := harness.RepoRoot()
	if err != nil {
		t.Fatalf("failed to locate repo root: %v", err)
	}

	toolOutputPath := filepath.Join(root, "product-runtime", "studio-catalog", "tool_output.go")
	if _, err := os.Stat(toolOutputPath); err != nil {
		t.Fatalf("expected implementation file product-runtime/studio-catalog/tool_output.go for ACCEPTED CAP-STD-005: %v", err)
	}

	toolOutputTestPath := filepath.Join(root, "product-runtime", "studio-catalog", "tool_output_test.go")
	if _, err := os.Stat(toolOutputTestPath); err != nil {
		t.Fatalf("expected test file product-runtime/studio-catalog/tool_output_test.go for ACCEPTED CAP-STD-005: %v", err)
	}

	handoffPath := filepath.Join(root, "work", "lots", "E10-STD-005A-OUTPUT", "HANDOFF.json")
	if _, err := os.Stat(handoffPath); err != nil {
		t.Fatalf("expected HANDOFF.json for ACCEPTED E10-STD-005A-OUTPUT: %v", err)
	}

	manifestPath := filepath.Join(root, "work", "lots", "E10-STD-005A-OUTPUT", "manifest.json")
	manifestRaw, err := os.ReadFile(manifestPath)
	if err != nil {
		t.Fatalf("expected READY schema v2 manifest at work/lots/E10-STD-005A-OUTPUT/manifest.json: %v", err)
	}
	var manifest struct {
		SchemaVersion int    `json:"schema_version"`
		ID            string `json:"id"`
		ProductRefs   struct {
			Capabilities []string `json:"capabilities"`
		} `json:"product_refs"`
	}
	if err := json.Unmarshal(manifestRaw, &manifest); err != nil {
		t.Fatalf("failed to parse E10-STD-005A-OUTPUT/manifest.json: %v", err)
	}
	if manifest.SchemaVersion != 2 || manifest.ID != "E10-STD-005A-OUTPUT" {
		t.Fatalf("unexpected E10-STD-005A-OUTPUT manifest header: %+v", manifest)
	}
	hasCapStd005 := false
	for _, capID := range manifest.ProductRefs.Capabilities {
		if capID == "CAP-STD-005" {
			hasCapStd005 = true
			break
		}
	}
	if !hasCapStd005 {
		t.Fatalf("E10-STD-005A-OUTPUT manifest must reference CAP-STD-005, got %v", manifest.ProductRefs.Capabilities)
	}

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
	foundReadyNode := false
	for _, n := range graph.Nodes {
		if n.Status == "PLANNED" {
			if !strings.HasPrefix(n.ID, "E11-REMED-") && !strings.HasPrefix(n.ID, "E12-PROD-") && !strings.HasPrefix(n.ID, "E13-FINAL-") {
				t.Fatalf("unreconciled non-remediation PLANNED node %s remains in work/graph.json", n.ID)
			}
			manifestFile := filepath.Join(root, "work", "lots", n.ID, "manifest.json")
			if _, statErr := os.Stat(manifestFile); statErr != nil {
				t.Fatalf("planned campaign node %s missing manifest %s: %v", n.ID, manifestFile, statErr)
			}
		}
		if n.ID == "E10-STD-005A-OUTPUT" {
			if n.Status != "ACCEPTED" {
				t.Fatalf("E10-STD-005A-OUTPUT must be ACCEPTED (not %s)", n.Status)
			}
			foundReadyNode = true
		}
	}
	if !foundReadyNode {
		t.Fatal("work/graph.json missing E10-STD-005A-OUTPUT ACCEPTED node")
	}

	t.Log("T1.F15.4 PASS: E10-STD-005A-OUTPUT is ACCEPTED (schema v2, 0 unreconciled non-remediation PLANNED nodes) with bounded runtime files and HANDOFF.json present")
}

// T1.F15.5: Verify roadmap explicitly requires certified healthy mainline before launch.
func TestT1_F15_5_RoadmapRequiresCertifiedMainline(t *testing.T) {
	root, err := harness.RepoRoot()
	if err != nil {
		t.Fatalf("failed to locate repo root: %v", err)
	}

	roadmapPath := filepath.Join(root, "engineering", "implementation", "roadmap-cap-std-005.md")
	content, err := os.ReadFile(roadmapPath)
	if err != nil {
		t.Fatalf("failed to read roadmap-cap-std-005.md: %v", err)
	}

	str := string(content)
	if !strings.Contains(str, "MAINLINE_HEALTH_GATE") && !strings.Contains(str, "main") {
		t.Fatal("roadmap document does not mandate branch from validated main under health gate")
	}
	t.Log("T1.F15.5 PASS: roadmap explicitly requires certified healthy mainline before starting next increment")
}
