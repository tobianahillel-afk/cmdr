package tier1_features

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/tobianahillel-afk/cmdr/tests/e2e/harness"
)

type HandoffDocument struct {
	SchemaVersion        int                    `json:"schema_version"`
	WorkUnit             string                 `json:"work_unit"`
	Result               string                 `json:"result"`
	ImplementationCommit string                 `json:"implementation_commit"`
	FinalValidatedHead   string                 `json:"final_validated_head"`
	RuntimeTreeDigest    string                 `json:"runtime_tree_digest,omitempty"`
	PullRequest          int                    `json:"pull_request"`
	Evidence             map[string]interface{} `json:"evidence,omitempty"`
	Invariants           []string               `json:"invariants,omitempty"`
	ProductSpecMutated   bool                   `json:"product_spec_mutated"`
	NextUnlocked         []string               `json:"next_unlocked,omitempty"`
}

// T1.F6.1: Execute cmdr-dev implementation-ledger-audit and verify exit code 0.
func TestT1_F6_1_ImplementationLedgerAuditExecution(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	res := harness.RunCmdrDev(ctx, "implementation-ledger-audit", "--json")
	if res.ExitCode != 0 {
		t.Fatalf("cmdr-dev implementation-ledger-audit failed with code %d: %s", res.ExitCode, res.Stderr)
	}
	t.Log("T1.F6.1 PASS: implementation-ledger-audit completed with exit code 0")
}

// T1.F6.2: Verify work/lots/E10-INV-002G/HANDOFF.json references valid Git commit hash.
func TestT1_F6_2_HandoffCommitValid(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	root, err := harness.RepoRoot()
	if err != nil {
		t.Fatalf("failed to locate repo root: %v", err)
	}

	handoffPath := filepath.Join(root, "work", "lots", "E10-INV-002G", "HANDOFF.json")
	data, err := os.ReadFile(handoffPath)
	if err != nil {
		t.Fatalf("failed to read HANDOFF.json: %v", err)
	}

	var handoff HandoffDocument
	if err := json.Unmarshal(data, &handoff); err != nil {
		t.Fatalf("failed to parse HANDOFF.json: %v", err)
	}

	if !harness.GitCommitExists(ctx, handoff.FinalValidatedHead) {
		t.Fatalf("final_validated_head commit '%s' does not exist in git history", handoff.FinalValidatedHead)
	}
	t.Logf("T1.F6.2 PASS: validated commit %s exists in Git storage", handoff.FinalValidatedHead)
}

// T1.F6.3: Verify zero diff between the effective validated head (original or immutable
// successor reverification) and HEAD for product-runtime/event-search, while historical
// E10-INV-002G/HANDOFF.json remains untouched.
func TestT1_F6_3_ZeroDiffEventSearchValidatedHead(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	root, err := harness.RepoRoot()
	if err != nil {
		t.Fatalf("failed to locate repo root: %v", err)
	}

	handoffPath := filepath.Join(root, "work", "lots", "E10-INV-002G", "HANDOFF.json")
	data, err := os.ReadFile(handoffPath)
	if err != nil {
		t.Fatalf("failed to read HANDOFF.json: %v", err)
	}

	var handoff HandoffDocument
	if err := json.Unmarshal(data, &handoff); err != nil {
		t.Fatalf("failed to parse HANDOFF.json: %v", err)
	}

	head, err := harness.GitHeadCommit(ctx)
	if err != nil {
		t.Fatalf("failed to get HEAD commit: %v", err)
	}

	successorSidecarPath := filepath.Join(root, "work", "lots", "E10-INV-002G", "RUNTIME-EVIDENCE-SUCCESSOR.json")
	if _, statErr := os.Stat(successorSidecarPath); statErr == nil {
		if handoff.RuntimeTreeDigest != "" {
			t.Fatalf("T1.F6.3 FAIL: historical E10-INV-002G/HANDOFF.json must remain untouched (no runtime_tree_digest) when successor sidecar exists")
		}
		res := harness.RunCmdrDev(ctx, "implementation-ledger-audit", "--json")
		if res.ExitCode != 0 {
			t.Fatalf("T1.F6.3 FAIL: implementation-ledger-audit rejected E10-INV-002G successor evidence (exit %d): %s", res.ExitCode, res.Stderr)
		}
		var audit struct {
			Status string `json:"status"`
			Claims []struct {
				WorkUnit               string `json:"work_unit"`
				SuccessorWorkUnit      string `json:"successor_work_unit"`
				SuccessorValidatedHead string `json:"successor_validated_head"`
				AttestationState       string `json:"attestation_state"`
				RuntimeTreeDigest      string `json:"runtime_tree_digest"`
			} `json:"claims"`
		}
		if err := harness.ParseJSON(res.Stdout, &audit); err != nil {
			t.Fatalf("T1.F6.3 FAIL: failed to parse implementation-ledger-audit JSON: %v", err)
		}
		var claimFound bool
		var succHead, succUnit, attState string
		for _, c := range audit.Claims {
			if c.WorkUnit == "E10-INV-002G" && c.SuccessorWorkUnit != "" && c.SuccessorValidatedHead != "" {
				claimFound = true
				succUnit = c.SuccessorWorkUnit
				succHead = c.SuccessorValidatedHead
				attState = c.AttestationState
				break
			}
		}
		if audit.Status != "PASS" || !claimFound {
			t.Fatalf("T1.F6.3 FAIL: E10-INV-002G immutable successor attestation not confirmed in passing ledger audit (status=%s)", audit.Status)
		}
		diff, err := harness.GitDiffPath(ctx, succHead, head, "product-runtime/event-search")
		if err != nil {
			t.Fatalf("failed to compute git diff against successor head %s: %v", succHead, err)
		}
		if diff != "" {
			t.Fatalf("T1.F6.3 FAIL: product-runtime/event-search changed after successor head %s (%s):\n%s", succHead, succUnit, diff)
		}
		t.Logf("T1.F6.3 PASS: verified immutable successor %s (%s, state=%s) with 0 diff in product-runtime/event-search while historical E10-INV-002G/HANDOFF.json remains untouched", succUnit, succHead, attState)
		return
	}

	diff, err := harness.GitDiffPath(ctx, handoff.FinalValidatedHead, head, "product-runtime/event-search")
	if err != nil {
		t.Fatalf("failed to compute git diff: %v", err)
	}

	if diff != "" {
		t.Fatalf("T1.F6.3 FAIL: product-runtime/event-search diff detected against %s without immutable successor attestation:\n%s", handoff.FinalValidatedHead, diff)
	}
	t.Log("T1.F6.3 PASS: exactly 0 diff in product-runtime/event-search between validated head and HEAD")
}

// T1.F6.4: Verify traceability dimension in mainline-health-gate passes.
func TestT1_F6_4_TraceabilityDimensionPasses(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	res := harness.RunCmdrDev(ctx, "mainline-health-gate", "--json")
	if res.ExitCode != 0 && res.ExitCode != 1 && res.ExitCode != 2 {
		t.Fatalf("mainline-health-gate failed unexpectedly (exit %d): %s\n%s", res.ExitCode, res.Stderr, res.Stdout)
	}

	var report struct {
		Status     string `json:"status"`
		Dimensions map[string]struct {
			Name   string   `json:"name"`
			Passed bool     `json:"passed"`
			Status string   `json:"status"`
			Errors []string `json:"errors"`
		} `json:"dimensions"`
	}
	if err := harness.ParseJSON(res.Stdout, &report); err != nil {
		t.Fatalf("failed to parse mainline-health-gate JSON output: %v\nStdout: %s\nStderr: %s", err, res.Stdout, res.Stderr)
	}

	dim, ok := report.Dimensions["traceability"]
	if !ok {
		t.Fatalf("mainline-health-gate JSON report missing 'traceability' dimension")
	}
	if !dim.Passed || dim.Status != "PASS" {
		t.Fatalf("traceability dimension did not pass in mainline-health-gate (passed=%t, status=%s, errors=%v)",
			dim.Passed, dim.Status, dim.Errors)
	}
	t.Logf("T1.F6.4 PASS: traceability dimension verified (status=%s)", dim.Status)
}

// T1.F6.5: Verify handoff hash matches manifest work unit ID and schema.
func TestT1_F6_5_HandoffSchemaAndIDConsistency(t *testing.T) {
	root, err := harness.RepoRoot()
	if err != nil {
		t.Fatalf("failed to locate repo root: %v", err)
	}

	handoffPath := filepath.Join(root, "work", "lots", "E10-INV-002G", "HANDOFF.json")
	data, err := os.ReadFile(handoffPath)
	if err != nil {
		t.Fatalf("failed to read HANDOFF.json: %v", err)
	}

	var handoff HandoffDocument
	if err := harness.StrictUnmarshal(data, &handoff); err != nil {
		t.Fatalf("HANDOFF.json failed strict schema validation: %v", err)
	}

	var rawFields map[string]interface{}
	if err := json.Unmarshal(data, &rawFields); err != nil {
		t.Fatalf("corrupted HANDOFF.json: %v", err)
	}
	for _, reqField := range []string{"schema_version", "work_unit", "result", "implementation_commit", "final_validated_head", "pull_request", "product_spec_mutated"} {
		if _, ok := rawFields[reqField]; !ok {
			t.Fatalf("HANDOFF.json missing required field %q", reqField)
		}
	}

	if handoff.SchemaVersion <= 0 {
		t.Fatalf("expected positive schema_version, got %d", handoff.SchemaVersion)
	}
	if handoff.WorkUnit != "E10-INV-002G" {
		t.Fatalf("expected work_unit 'E10-INV-002G', got '%s'", handoff.WorkUnit)
	}
	if handoff.Result != "VERIFIED" && handoff.Result != "ACCEPTED" {
		t.Fatalf("expected result VERIFIED or ACCEPTED, got '%s'", handoff.Result)
	}
	if handoff.FinalValidatedHead == "" || handoff.ImplementationCommit == "" {
		t.Fatalf("expected non-empty implementation_commit and final_validated_head")
	}
	t.Log("T1.F6.5 PASS: handoff schema, result, and work unit ID strictly verified")
}
