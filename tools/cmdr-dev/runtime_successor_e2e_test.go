package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestValidateRuntimeSuccessorReverificationProof(t *testing.T) {
	if err := validateRuntimeSuccessorReverificationProof(t.TempDir(), "not-a-sha", "product-runtime/event-search", "E10-INV-002G"); err == nil {
		t.Fatal("expected invalid commit SHA rejection")
	}

	root := t.TempDir()
	mustRunGit := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", root}, args...)...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
		}
		return strings.TrimSpace(string(out))
	}
	mustRunGit("init")
	mustRunGit("config", "user.email", "test@example.com")
	mustRunGit("config", "user.name", "Test")

	writeFile := func(rel, content string) {
		t.Helper()
		p := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	writeFile("product-runtime/demo-mod/go.mod", "module example.com/demomod\n\ngo 1.26.0\n")
	writeFile("product-runtime/demo-mod/demo.go", "package demomod\n\nfunc Value() int { return 1 }\n")
	writeFile("product-runtime/demo-mod/demo_test.go", "package demomod\n\nimport \"testing\"\n\nfunc TestValue(t *testing.T) { if Value() != 1 { t.Fatal(\"bad\") } }\n")
	mustRunGit("add", ".")
	mustRunGit("commit", "-m", "v1 runtime")
	v1Head := mustRunGit("rev-parse", "HEAD")

	// Update runtime to v2 (simulating Lot 3 hardening beyond historical v1Head).
	writeFile("product-runtime/demo-mod/demo.go", "package demomod\n\nfunc Value() int { return 2 }\n")
	writeFile("product-runtime/demo-mod/demo_test.go", "package demomod\n\nimport \"testing\"\n\nfunc TestValue(t *testing.T) { if Value() != 2 { t.Fatal(\"bad\") } }\n")
	writeFile("engineering/implementation/ledger.json", `{
  "schema_version": 1,
  "entries": [
    {
      "capability": "CAP-DEMO-001",
      "work_unit": "E10-DEMO-001A",
      "runtime_boundary": "demo-mod-runtime",
      "runtime_root": "product-runtime/demo-mod/**",
      "manifest_path": "work/lots/E10-DEMO-001A/manifest.json",
      "handoff_path": "work/lots/E10-DEMO-001A/HANDOFF.json"
    }
  ]
}
`)
	writeFile("work/graph.json", `{
  "schema_version": 1,
  "nodes": [
    {"id": "E10-DEMO-001A", "title": "Orig", "type": "task", "status": "ACCEPTED", "depends_on": [], "unlocks": ["E10-DEMO-001B-REVERIFY"]},
    {"id": "E10-DEMO-001B-REVERIFY", "title": "Reverify", "type": "task", "status": "IN_PROGRESS", "depends_on": ["E10-DEMO-001A"], "unlocks": []}
  ]
}
`)
	writeFile("work/lots/E10-DEMO-001A/manifest.json", `{
  "schema_version": 2,
  "id": "E10-DEMO-001A",
  "title": "Orig",
  "type": "task",
  "goal": "Orig",
  "product_refs": {"capabilities": ["CAP-DEMO-001"]},
  "allowed_paths": ["product-runtime/demo-mod/**"],
  "forbidden_paths": ["cmdr-product-spec/**"],
  "inputs": ["spec"],
  "outputs": ["code"],
  "invariants": ["inv"],
  "security_properties": ["sec"],
  "acceptance_tests": ["go test"],
  "performance_budget": {"applicable": false, "rationale": "n/a"},
  "migration": {"required": false, "rationale": "n/a"},
  "rollback": {"strategy": "revert", "verification": ["go test"]}
}
`)
	writeFile("work/lots/E10-DEMO-001A/HANDOFF.json", `{
  "schema_version": 1,
  "work_unit": "E10-DEMO-001A",
  "result": "VERIFIED",
  "implementation_commit": "`+v1Head+`",
  "final_validated_head": "`+v1Head+`",
  "pull_request": 100,
  "evidence": {
    "push_run": 1001,
    "pull_request_run": 1002,
    "runtime_files": 2,
    "fixtures": 1,
    "negative_fixtures": 1,
    "runtime_dependencies": 0,
    "cross_boundary_edges": 0,
    "global_coverage_percent": 95.0,
    "sast_findings": 0,
    "sca_actionable_findings": 0
  },
  "product_spec_mutated": false
}
`)
	writeFile("work/lots/E10-DEMO-001B-REVERIFY/manifest.json", `{
  "schema_version": 2,
  "id": "E10-DEMO-001B-REVERIFY",
  "title": "Reverify",
  "type": "task",
  "goal": "Reverify",
  "depends_on": ["E10-DEMO-001A"],
  "product_refs": {"capabilities": ["CAP-DEMO-001"]},
  "allowed_paths": ["product-runtime/demo-mod/**", "work/lots/E10-DEMO-001B-REVERIFY/**"],
  "forbidden_paths": ["cmdr-product-spec/**"],
  "inputs": ["spec"],
  "outputs": ["handoff"],
  "invariants": ["inv"],
  "security_properties": ["sec"],
  "acceptance_tests": ["go test"],
  "performance_budget": {"applicable": false, "rationale": "n/a"},
  "migration": {"required": false, "rationale": "n/a"},
  "rollback": {"strategy": "revert", "verification": ["go test"]}
}
`)
	mustRunGit("add", ".")
	mustRunGit("commit", "-m", "v2 runtime without successor")
	v2Head := mustRunGit("rev-parse", "HEAD")

	// 1. Missing work unit fails closed.
	if err := validateRuntimeSuccessorReverificationProof(root, v2Head, "product-runtime/demo-mod", "E10-OTHER"); err == nil {
		t.Fatal("expected rejection for unknown work unit")
	}
	// 2. Missing RUNTIME-EVIDENCE-SUCCESSOR.json fails closed.
	if err := validateRuntimeSuccessorReverificationProof(root, v2Head, "product-runtime/demo-mod", "E10-DEMO-001A"); err == nil {
		t.Fatal("expected rejection when RUNTIME-EVIDENCE-SUCCESSOR.json is absent")
	}

	v2Digest, err := computeRuntimeRootTreeDigest(root, v2Head, "product-runtime/demo-mod")
	if err != nil {
		t.Fatalf("compute v2 digest: %v", err)
	}
	writeFile("work/lots/E10-DEMO-001A/RUNTIME-EVIDENCE-SUCCESSOR.json", `{
  "schema_version": 2,
  "evidence_kind": "runtime-tree-reverification",
  "predecessor_work_unit": "E10-DEMO-001A",
  "successor_work_unit": "E10-DEMO-001B-REVERIFY",
  "manifest_path": "work/lots/E10-DEMO-001B-REVERIFY/manifest.json",
  "handoff_path": "work/lots/E10-DEMO-001B-REVERIFY/HANDOFF.json"
}
`)
	writeHandoff := func(digest string) {
		writeFile("work/lots/E10-DEMO-001B-REVERIFY/HANDOFF.json", `{
  "schema_version": 2,
  "handoff_kind": "runtime-tree-reverification",
  "work_unit": "E10-DEMO-001B-REVERIFY",
  "predecessor_work_unit": "E10-DEMO-001A",
  "runtime_boundary": "demo-mod-runtime",
  "runtime_root": "product-runtime/demo-mod/**",
  "result": "IN_FLIGHT",
  "attestation_state": "in_flight",
  "attested_commit": "",
  "attested_tree_sha": "",
  "runtime_tree_digest": "`+digest+`",
  "pull_request": 0,
  "evidence": {
    "workflow_name": "engineering-kernel-full",
    "push_run": 0,
    "pull_request_run": 0,
    "trigger_event": "pull_request",
    "conclusion": "in_flight_local_verified",
    "commands_executed": ["go test -count=1 ./..."],
    "test_results": {
      "passed": 1,
      "failed": 0,
      "skipped": 0,
      "runtime_global_coverage_percent": 92.0,
      "sast_findings": 0,
      "sca_actionable_findings": 0
    },
    "artifacts": ["local:test"]
  },
  "invariants": ["tree digest matches"],
  "product_spec_mutated": false,
  "next_unlocked": []
}
`)
	}

	// 3. Mismatched runtime_tree_digest fails closed.
	writeHandoff("sha256:" + strings.Repeat("0", 64))
	mustRunGit("add", ".")
	mustRunGit("commit", "-m", "bad digest")
	badHead := mustRunGit("rev-parse", "HEAD")
	if err := validateRuntimeSuccessorReverificationProof(root, badHead, "product-runtime/demo-mod", "E10-DEMO-001A"); err == nil {
		t.Fatal("expected rejection for mismatched runtime_tree_digest")
	}

	// 4. Matching runtime_tree_digest + passing fresh go test & go vet SUCCEEDS.
	writeHandoff(v2Digest)
	mustRunGit("add", ".")
	mustRunGit("commit", "-m", "valid in_flight successor")
	goodHead := mustRunGit("rev-parse", "HEAD")
	if err := validateRuntimeSuccessorReverificationProof(root, goodHead, "product-runtime/demo-mod", "E10-DEMO-001A"); err != nil {
		t.Fatalf("expected valid successor reverification to pass, got %v", err)
	}

	// 5. Dirty uncommitted runtime change fails closed immediately.
	writeFile("product-runtime/demo-mod/demo.go", "package demomod\n\nfunc Value() int { return 3 }\n")
	if err := validateRuntimeSuccessorReverificationProof(root, goodHead, "product-runtime/demo-mod", "E10-DEMO-001A"); err == nil {
		t.Fatal("expected rejection when runtime directory has uncommitted changes")
	}
}
