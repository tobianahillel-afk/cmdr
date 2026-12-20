package main

import (
	"encoding/json"
	"fmt"
	"os/exec"
	"strings"
	"testing"
)

func TestValidateImplementationLedgerShape(t *testing.T) {
	state := CurrentState{}
	state.ProductSpec.BaselineCommit = "0123456789abcdef0123456789abcdef01234567"
	ledger := ImplementationLedger{
		SchemaVersion:       1,
		LedgerKind:          "verified-runtime-implementation-evidence",
		ProductSpecBaseline: state.ProductSpec.BaselineCommit,
		Entries: []ImplementationLedgerEntry{{
			Capability:      "CAP-SET-004",
			WorkUnit:        "E9-PILOT-001C-RUNTIME",
			ManifestPath:    "work/lots/E9-PILOT-001C-RUNTIME/manifest.json",
			HandoffPath:     "work/lots/E9-PILOT-001C-RUNTIME/HANDOFF.json",
			RuntimeBoundary: "pilot-context-envelope-runtime",
			RuntimeRoot:     "product-runtime/context-envelope/**",
		}},
	}
	if err := validateImplementationLedgerShape(ledger, state); err != nil {
		t.Fatal(err)
	}
}

func TestImplementationLedgerRejectsDuplicateCapability(t *testing.T) {
	state := CurrentState{}
	state.ProductSpec.BaselineCommit = "0123456789abcdef0123456789abcdef01234567"
	entry := ImplementationLedgerEntry{
		Capability:      "CAP-SET-004",
		WorkUnit:        "E9-PILOT-001C-RUNTIME",
		ManifestPath:    "work/lots/E9-PILOT-001C-RUNTIME/manifest.json",
		HandoffPath:     "work/lots/E9-PILOT-001C-RUNTIME/HANDOFF.json",
		RuntimeBoundary: "pilot-context-envelope-runtime",
		RuntimeRoot:     "product-runtime/context-envelope/**",
	}
	ledger := ImplementationLedger{
		SchemaVersion: 1, LedgerKind: "verified-runtime-implementation-evidence",
		ProductSpecBaseline: state.ProductSpec.BaselineCommit,
		Entries:             []ImplementationLedgerEntry{entry, entry},
	}
	if err := validateImplementationLedgerShape(ledger, state); err == nil {
		t.Fatal("expected duplicate capability rejection")
	}
}

func TestImplementationLedgerRejectsPathEscape(t *testing.T) {
	state := CurrentState{}
	state.ProductSpec.BaselineCommit = "0123456789abcdef0123456789abcdef01234567"
	ledger := ImplementationLedger{
		SchemaVersion: 1, LedgerKind: "verified-runtime-implementation-evidence",
		ProductSpecBaseline: state.ProductSpec.BaselineCommit,
		Entries: []ImplementationLedgerEntry{{
			Capability: "CAP-SET-004", WorkUnit: "E9-PILOT-001C-RUNTIME",
			ManifestPath:    "../outside.json",
			HandoffPath:     "work/lots/E9-PILOT-001C-RUNTIME/HANDOFF.json",
			RuntimeBoundary: "pilot-context-envelope-runtime",
			RuntimeRoot:     "product-runtime/context-envelope/**",
		}},
	}
	if err := validateImplementationLedgerShape(ledger, state); err == nil {
		t.Fatal("expected path escape rejection")
	}
}

func TestImplementationLedgerRejectsBaselineDrift(t *testing.T) {
	state := CurrentState{}
	state.ProductSpec.BaselineCommit = "0123456789abcdef0123456789abcdef01234567"
	ledger := ImplementationLedger{
		SchemaVersion: 1, LedgerKind: "verified-runtime-implementation-evidence",
		ProductSpecBaseline: "fedcba9876543210fedcba9876543210fedcba98",
		Entries: []ImplementationLedgerEntry{{
			Capability: "CAP-SET-004", WorkUnit: "E9-PILOT-001C-RUNTIME",
			ManifestPath:    "work/lots/E9-PILOT-001C-RUNTIME/manifest.json",
			HandoffPath:     "work/lots/E9-PILOT-001C-RUNTIME/HANDOFF.json",
			RuntimeBoundary: "pilot-context-envelope-runtime",
			RuntimeRoot:     "product-runtime/context-envelope/**",
		}},
	}
	if err := validateImplementationLedgerShape(ledger, state); err == nil {
		t.Fatal("expected baseline drift rejection")
	}
}

func TestImplementationLedgerRejectsDuplicateWorkUnit(t *testing.T) {
	state := CurrentState{}
	state.ProductSpec.BaselineCommit = "0123456789abcdef0123456789abcdef01234567"
	ledger := ImplementationLedger{
		SchemaVersion: 1, LedgerKind: "verified-runtime-implementation-evidence",
		ProductSpecBaseline: state.ProductSpec.BaselineCommit,
		Entries: []ImplementationLedgerEntry{
			{
				Capability: "CAP-SET-004", WorkUnit: "E9-PILOT-001C-RUNTIME",
				ManifestPath:    "work/lots/E9-PILOT-001C-RUNTIME/manifest.json",
				HandoffPath:     "work/lots/E9-PILOT-001C-RUNTIME/HANDOFF.json",
				RuntimeBoundary: "pilot-context-envelope-runtime",
				RuntimeRoot:     "product-runtime/context-envelope/**",
			},
			{
				Capability: "CAP-SET-005", WorkUnit: "E9-PILOT-001C-RUNTIME",
				ManifestPath:    "work/lots/E9-PILOT-001C-RUNTIME/manifest.json",
				HandoffPath:     "work/lots/E9-PILOT-001C-RUNTIME/HANDOFF.json",
				RuntimeBoundary: "another-runtime",
				RuntimeRoot:     "product-runtime/another/**",
			},
		},
	}
	if err := validateImplementationLedgerShape(ledger, state); err == nil {
		t.Fatal("expected duplicate work unit rejection")
	}
}

func TestImplementationLedgerAllowsSharedRuntimeBoundary(t *testing.T) {
	state := CurrentState{}
	state.ProductSpec.BaselineCommit = "0123456789abcdef0123456789abcdef01234567"
	ledger := ImplementationLedger{
		SchemaVersion: 1, LedgerKind: "verified-runtime-implementation-evidence",
		ProductSpecBaseline: state.ProductSpec.BaselineCommit,
		Entries: []ImplementationLedgerEntry{
			{
				Capability: "CAP-SET-004", WorkUnit: "E9-PILOT-001C-RUNTIME",
				ManifestPath:    "work/lots/E9-PILOT-001C-RUNTIME/manifest.json",
				HandoffPath:     "work/lots/E9-PILOT-001C-RUNTIME/HANDOFF.json",
				RuntimeBoundary: "pilot-context-envelope-runtime",
				RuntimeRoot:     "product-runtime/context-envelope/**",
			},
			{
				Capability: "CAP-SET-005", WorkUnit: "E9-PILOT-OTHER-RUNTIME",
				ManifestPath:    "work/lots/E9-PILOT-OTHER-RUNTIME/manifest.json",
				HandoffPath:     "work/lots/E9-PILOT-OTHER-RUNTIME/HANDOFF.json",
				RuntimeBoundary: "pilot-context-envelope-runtime",
				RuntimeRoot:     "product-runtime/context-envelope/**",
			},
		},
	}
	if err := validateImplementationLedgerShape(ledger, state); err != nil {
		t.Fatalf("expected shared runtime boundary to be allowed, got error: %v", err)
	}
}

func TestRuntimeLedgerGitProofRejectsUnverifiedRuntimeChange(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	root := t.TempDir()
	runTestGit(t, root, "init")
	runTestGit(t, root, "config", "user.name", "CMDR Test")
	runTestGit(t, root, "config", "user.email", "cmdr-test@example.invalid")
	writeTestFile(t, root, "product-runtime/context-envelope/envelope.go", "package envelope\n")
	runTestGit(t, root, "add", ".")
	runTestGit(t, root, "commit", "-m", "bounded runtime implementation")
	implementation := testGitOutput(t, root, "rev-parse", "HEAD")
	writeTestFile(t, root, "engineering/unrelated.md", "unchanged runtime\n")
	runTestGit(t, root, "add", ".")
	runTestGit(t, root, "commit", "-m", "validated runtime plus engineering metadata")
	validated := testGitOutput(t, root, "rev-parse", "HEAD")
	const runtimeRoot = "product-runtime/context-envelope/**"
	if err := verifyRuntimeClaimGitEvidence(root, implementation, validated, runtimeRoot); err != nil {
		t.Fatalf("unchanged runtime should be verified: %v", err)
	}
	writeTestFile(t, root, "engineering/another.md", "still unchanged runtime\n")
	runTestGit(t, root, "add", ".")
	runTestGit(t, root, "commit", "-m", "non-runtime change")
	if err := verifyRuntimeClaimGitEvidence(root, implementation, validated, runtimeRoot); err != nil {
		t.Fatalf("unrelated changes must not revoke runtime evidence: %v", err)
	}
	writeTestFile(t, root, "product-runtime/context-envelope/cmd/perf-probe/main.go", "package main\n")
	runTestGit(t, root, "add", ".")
	runTestGit(t, root, "commit", "-m", "new executable runtime after validation")
	if err := verifyRuntimeClaimGitEvidence(root, implementation, validated, runtimeRoot); err == nil || !strings.Contains(err.Error(), "fresh runtime evidence") {
		t.Fatalf("post-validation runtime addition must invalidate old proof: %v", err)
	}
	if err := verifyRuntimeClaimGitEvidence(root, strings.Repeat("0", 39)+"a", validated, runtimeRoot); err == nil {
		t.Fatal("fabricated existing-looking implementation SHA must fail")
	}
	if err := verifyRuntimeClaimGitEvidence(root, implementation, strings.Repeat("f", 40), runtimeRoot); err == nil {
		t.Fatal("nonexistent final validated head must fail")
	}
	if err := verifyRuntimeClaimGitEvidence(root, validated, implementation, runtimeRoot); err == nil {
		t.Fatal("reversed implementation/validation ancestry must fail")
	}
	if err := verifyRuntimeClaimGitEvidence(root, implementation, validated, "product-runtime/../escape/**"); err == nil {
		t.Fatal("runtime root path escape must fail")
	}
}

func TestRuntimeSuccessorAdditiveProofRejectsAnyOldRuntimeMutation(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git unavailable")
	}
	root := t.TempDir()
	runTestGit(t, root, "init")
	runTestGit(t, root, "config", "user.name", "CMDR Test")
	runTestGit(t, root, "config", "user.email", "cmdr-test@example.invalid")
	writeTestFile(t, root, "product-runtime/context-envelope/envelope.go", "package envelope\n")
	runTestGit(t, root, "add", ".")
	runTestGit(t, root, "commit", "-m", "validated runtime")
	before := testGitOutput(t, root, "rev-parse", "HEAD")
	paths := []string{"product-runtime/context-envelope/cmd/perf-probe/main.go",
		"product-runtime/context-envelope/cmd/perf-probe/main_test.go"}
	for _, p := range paths {
		writeTestFile(t, root, p, "package main\n")
	}
	runTestGit(t, root, "add", ".")
	runTestGit(t, root, "commit", "-m", "verified additive performance probe")
	successor := testGitOutput(t, root, "rev-parse", "HEAD")
	const runtime = "product-runtime/context-envelope/**"
	if err := verifyOnlyRecordedRuntimeAdditions(root, before, successor, runtime, paths); err != nil {
		t.Fatal(err)
	}
	if err := verifyRuntimeClaimGitEvidence(root, before, successor, runtime); err != nil {
		t.Fatal(err)
	}
	if err := verifyOnlyRecordedRuntimeAdditions(root, before, successor, runtime, paths[:1]); err == nil {
		t.Fatal("incomplete evidence passed")
	}
	if err := verifyOnlyRecordedRuntimeAdditions(root, before, successor, runtime, append(paths, paths[0])); err == nil {
		t.Fatal("duplicate path passed")
	}
	if err := verifyOnlyRecordedRuntimeAdditions(root, before, successor, runtime, []string{"product-runtime/other/main.go"}); err == nil {
		t.Fatal("external path passed")
	}
	writeTestFile(t, root, "product-runtime/context-envelope/envelope.go", "package envelope\n// tampered\n")
	runTestGit(t, root, "add", ".")
	runTestGit(t, root, "commit", "-m", "unverified root change")
	if err := verifyRuntimeClaimGitEvidence(root, before, successor, runtime); err == nil {
		t.Fatal("post-successor mutation passed")
	}
	if err := verifyOnlyRecordedRuntimeAdditions(root, before, testGitOutput(t, root, "rev-parse", "HEAD"), runtime, paths); err == nil {
		t.Fatal("original file mutation passed")
	}
}

func TestVerifyLedgerRuntimeEvidencePreservesOriginalAncestry(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git unavailable")
	}
	root := t.TempDir()
	runTestGit(t, root, "init")
	runTestGit(t, root, "config", "user.name", "CMDR Test")
	runTestGit(t, root, "config", "user.email", "cmdr-test@example.invalid")
	writeTestFile(t, root, "product-runtime/context-envelope/envelope.go", "package envelope\n")
	runTestGit(t, root, "add", ".")
	runTestGit(t, root, "commit", "-m", "implementation")
	implementation := testGitOutput(t, root, "rev-parse", "HEAD")
	writeTestFile(t, root, "engineering/validated.txt", "validated\n")
	runTestGit(t, root, "add", ".")
	runTestGit(t, root, "commit", "-m", "original validation")
	originalValidation := testGitOutput(t, root, "rev-parse", "HEAD")
	writeTestFile(t, root, "engineering/late-implementation.txt", "late\n")
	runTestGit(t, root, "add", ".")
	runTestGit(t, root, "commit", "-m", "later implementation")
	laterImplementation := testGitOutput(t, root, "rev-parse", "HEAD")
	writeTestFile(t, root, "engineering/successor.txt", "successor\n")
	runTestGit(t, root, "add", ".")
	runTestGit(t, root, "commit", "-m", "successor validation")
	successor := testGitOutput(t, root, "rev-parse", "HEAD")
	const runtimeRoot = "product-runtime/context-envelope/**"
	if err := verifyLedgerRuntimeEvidence(root, implementation, originalValidation, successor, runtimeRoot); err != nil {
		t.Fatalf("valid original chain should pass: %v", err)
	}
	if err := verifyLedgerRuntimeEvidence(root, laterImplementation, originalValidation, successor, runtimeRoot); err == nil || !strings.Contains(err.Error(), "original validation ancestry") {
		t.Fatalf("implementation after original validation must fail despite later successor: %v", err)
	}
}

func TestSuccessorGitAdditionsRejectSymlinksAndGitlinks(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git unavailable")
	}
	for _, mode := range []string{"120000", "160000"} {
		t.Run(mode, func(t *testing.T) {
			root := t.TempDir()
			runTestGit(t, root, "init")
			runTestGit(t, root, "config", "user.name", "CMDR Test")
			runTestGit(t, root, "config", "user.email", "cmdr-test@example.invalid")
			writeTestFile(t, root, "product-runtime/context-envelope/envelope.go", "package envelope\n")
			runTestGit(t, root, "add", ".")
			runTestGit(t, root, "commit", "-m", "original validated runtime")
			before := testGitOutput(t, root, "rev-parse", "HEAD")
			object := before
			if mode == "120000" {
				writeTestFile(t, root, "outside-reference.txt", "../../outside\n")
				object = testGitOutput(t, root, "hash-object", "-w", "outside-reference.txt")
			}
			path := "product-runtime/context-envelope/cmd/added"
			runTestGit(t, root, "update-index", "--add", "--cacheinfo", mode+","+object+","+path)
			runTestGit(t, root, "commit", "-m", "forged successor addition")
			after := testGitOutput(t, root, "rev-parse", "HEAD")
			if err := verifyOnlyRecordedRuntimeAdditions(root, before, after, "product-runtime/context-envelope/**", []string{path}); err == nil || !strings.Contains(err.Error(), "ordinary Git file blob") {
				t.Fatalf("successor must reject Git mode %s: %v", mode, err)
			}
		})
	}
}

func TestEffectiveLedgerCoverageFollowsValidatedSuccessor(t *testing.T) {
	if got := effectiveLedgerCoverage(95.24, nil); got != 95.24 {
		t.Fatalf("predecessor coverage changed without successor: %v", got)
	}
	successor := &RuntimeSuccessorHandoff{}
	successor.Evidence.RuntimeGlobalCoveragePercent = 90.35
	if got := effectiveLedgerCoverage(95.24, successor); got != 90.35 {
		t.Fatalf("successor coverage not used: %v", got)
	}
}

func TestVerifyRuntimeClaimGitEvidenceWithDigest(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git unavailable")
	}
	root := t.TempDir()
	runTestGit(t, root, "init")
	runTestGit(t, root, "config", "user.name", "CMDR Test")
	runTestGit(t, root, "config", "user.email", "cmdr-test@example.invalid")
	writeTestFile(t, root, "product-runtime/studio-catalog/tool.go", "package studiocatalog\n// v1\n")
	runTestGit(t, root, "add", ".")
	runTestGit(t, root, "commit", "-m", "v1")
	baseCommit := testGitOutput(t, root, "rev-parse", "HEAD")

	writeTestFile(t, root, "product-runtime/studio-catalog/tool.go", "package studiocatalog\n// v2\n")
	runTestGit(t, root, "add", ".")
	runTestGit(t, root, "commit", "-m", "v2")
	v2Commit := testGitOutput(t, root, "rev-parse", "HEAD")

	digestV2, err := computeRuntimeRootTreeDigest(root, v2Commit, "product-runtime/studio-catalog")
	if err != nil {
		t.Fatalf("computeRuntimeRootTreeDigest failed: %v", err)
	}
	if !watchedTreeDigestPattern.MatchString(digestV2) {
		t.Fatalf("unexpected digest format: %q", digestV2)
	}
	const runtimeRoot = "product-runtime/studio-catalog/**"
	// Settled post-merge head with matching digest passes.
	if err := verifyRuntimeClaimGitEvidenceWithDigest(root, baseCommit, v2Commit, runtimeRoot, digestV2); err != nil {
		t.Fatalf("expected settled head with matching runtime_tree_digest to pass: %v", err)
	}
	// Digest modified alone on an older validated head MUST fail closed (ENG-01: cannot reuse old attestation for a new tree).
	if err := verifyRuntimeClaimGitEvidenceWithDigest(root, baseCommit, baseCommit, runtimeRoot, digestV2); err == nil || !strings.Contains(err.Error(), "does not match validated head") {
		t.Fatalf("expected old head paired with new runtime_tree_digest to fail closed, got: %v", err)
	}
	// Malformed digest fails closed.
	if err := verifyRuntimeClaimGitEvidenceWithDigest(root, baseCommit, v2Commit, runtimeRoot, "sha256:bad"); err == nil {
		t.Fatal("expected malformed runtime_tree_digest to fail")
	}
	// Uncommitted change under runtime root fails closed with expected substring.
	writeTestFile(t, root, "product-runtime/studio-catalog/dirty.go", "package studiocatalog\n")
	if err := verifyRuntimeClaimGitEvidenceWithDigest(root, baseCommit, v2Commit, runtimeRoot, digestV2); err == nil || !strings.Contains(err.Error(), "changed after validated head") {
		t.Fatalf("expected dirty runtime root to fail closed, got: %v", err)
	}
	// Committed drift invalidates previous digest.
	runTestGit(t, root, "add", ".")
	runTestGit(t, root, "commit", "-m", "v3 drift")
	if err := verifyRuntimeClaimGitEvidenceWithDigest(root, baseCommit, v2Commit, runtimeRoot, digestV2); err == nil || !strings.Contains(err.Error(), "changed after validated head") {
		t.Fatalf("expected drifted runtime root to fail closed, got: %v", err)
	}
	// Non-ancestor validated head still fails closed even with matching digest.
	v3Commit := testGitOutput(t, root, "rev-parse", "HEAD")
	digestV3, err := computeRuntimeRootTreeDigest(root, v3Commit, "product-runtime/studio-catalog")
	if err != nil {
		t.Fatalf("computeRuntimeRootTreeDigest v3 failed: %v", err)
	}
	if err := verifyRuntimeClaimGitEvidenceWithDigest(root, baseCommit, strings.Repeat("a", 40), runtimeRoot, digestV3); err == nil {
		t.Fatal("expected nonexistent ancestor to fail closed even with matching digest")
	}
	// Combining runtime_tree_digest with a distinct successor validated head fails closed.
	if err := verifyLedgerRuntimeEvidenceWithDigest(root, baseCommit, baseCommit, v3Commit, runtimeRoot, digestV3); err == nil {
		t.Fatal("expected runtime_tree_digest combined with successor validated head to fail closed")
	}
	// Symlinks (120000) and gitlinks (160000) inside baseRoot fail closed.
	for _, mode := range []string{"120000", "160000"} {
		t.Run("reject_mode_"+mode, func(t *testing.T) {
			sRoot := t.TempDir()
			runTestGit(t, sRoot, "init")
			runTestGit(t, sRoot, "config", "user.name", "CMDR Test")
			runTestGit(t, sRoot, "config", "user.email", "cmdr-test@example.invalid")
			writeTestFile(t, sRoot, "product-runtime/studio-catalog/tool.go", "package studiocatalog\n")
			runTestGit(t, sRoot, "add", ".")
			runTestGit(t, sRoot, "commit", "-m", "base")
			obj := testGitOutput(t, sRoot, "rev-parse", "HEAD")
			if mode == "120000" {
				writeTestFile(t, sRoot, "outside.txt", "escape\n")
				obj = testGitOutput(t, sRoot, "hash-object", "-w", "outside.txt")
			}
			runTestGit(t, sRoot, "update-index", "--add", "--cacheinfo", mode+","+obj+",product-runtime/studio-catalog/escape")
			runTestGit(t, sRoot, "commit", "-m", "non-regular entry")
			head := testGitOutput(t, sRoot, "rev-parse", "HEAD")
			if _, err := computeRuntimeRootTreeDigest(sRoot, head, "product-runtime/studio-catalog"); err == nil || !strings.Contains(err.Error(), "non-regular Git entry") {
				t.Fatalf("expected mode %s to be rejected, got: %v", mode, err)
			}
		})
	}
}

func TestValidateLedgerRunIDUniqueness(t *testing.T) {
	headA := strings.Repeat("a", 40)
	headB := strings.Repeat("b", 40)
	// Same final_validated_head sharing CI run IDs (e.g. co-located Studio capabilities) is permitted.
	if err := validateLedgerRunIDUniqueness([]ledgerRunClaim{
		{workUnit: "E10-STD-003A-TOOL", finalHead: headA, pushRun: 100, pullRequestRun: 101},
		{workUnit: "E10-STD-004A-INPUT", finalHead: headA, pushRun: 100, pullRequestRun: 101},
		{workUnit: "E10-INV-002G", finalHead: headB, pushRun: 200, pullRequestRun: 201},
	}); err != nil {
		t.Fatalf("expected co-located same-head and distinct-head claims to pass, got: %v", err)
	}
	// Identical push_run and pull_request_run fails closed.
	if err := validateLedgerRunIDUniqueness([]ledgerRunClaim{
		{workUnit: "E10-STD-003A-TOOL", finalHead: headA, pushRun: 100, pullRequestRun: 100},
	}); err == nil {
		t.Fatal("expected identical push_run and pull_request_run to fail")
	}
	// Reused push_run across distinct validated heads fails closed.
	if err := validateLedgerRunIDUniqueness([]ledgerRunClaim{
		{workUnit: "E10-INV-002G", finalHead: headA, pushRun: 100, pullRequestRun: 101},
		{workUnit: "E10-STD-003A-TOOL", finalHead: headB, pushRun: 100, pullRequestRun: 201},
	}); err == nil {
		t.Fatal("expected reused push_run across distinct heads to fail")
	}
	// Reused pull_request_run across distinct validated heads fails closed.
	if err := validateLedgerRunIDUniqueness([]ledgerRunClaim{
		{workUnit: "E10-INV-002G", finalHead: headA, pushRun: 100, pullRequestRun: 101},
		{workUnit: "E10-STD-003A-TOOL", finalHead: headB, pushRun: 200, pullRequestRun: 101},
	}); err == nil {
		t.Fatal("expected reused pull_request_run across distinct heads to fail")
	}
	// Cross-role collision between push_run and pull_request_run fails closed in both directions and on same head.
	if err := validateLedgerRunIDUniqueness([]ledgerRunClaim{
		{workUnit: "E10-INV-002G", finalHead: headA, pushRun: 100, pullRequestRun: 101},
		{workUnit: "E10-STD-003A-TOOL", finalHead: headB, pushRun: 101, pullRequestRun: 202},
	}); err == nil {
		t.Fatal("expected push_run colliding with pull_request_run to fail")
	}
	if err := validateLedgerRunIDUniqueness([]ledgerRunClaim{
		{workUnit: "E10-INV-002G", finalHead: headA, pushRun: 100, pullRequestRun: 101},
		{workUnit: "E10-STD-003A-TOOL", finalHead: headB, pushRun: 200, pullRequestRun: 100},
	}); err == nil {
		t.Fatal("expected pull_request_run colliding with push_run to fail")
	}
	if err := validateLedgerRunIDUniqueness([]ledgerRunClaim{
		{workUnit: "E10-STD-003A-TOOL", finalHead: headA, pushRun: 100, pullRequestRun: 101},
		{workUnit: "E10-STD-004A-INPUT", finalHead: headA, pushRun: 101, pullRequestRun: 100},
	}); err == nil {
		t.Fatal("expected same-head swapped push_run/pull_request_run to fail")
	}
	// Shared anchor head with identical runtime_tree_digest passes, while differing runtime_tree_digest fails closed (P2 #1).
	digA := "sha256:" + strings.Repeat("1", 64)
	digB := "sha256:" + strings.Repeat("2", 64)
	if err := validateLedgerRunIDUniqueness([]ledgerRunClaim{
		{workUnit: "E10-STD-003A-TOOL", finalHead: headA, runtimeTreeDigest: digA, pushRun: 300, pullRequestRun: 301},
		{workUnit: "E10-STD-004A-INPUT", finalHead: headA, runtimeTreeDigest: digA, pushRun: 300, pullRequestRun: 301},
	}); err != nil {
		t.Fatalf("expected co-located same-head identical runtime_tree_digest to pass, got: %v", err)
	}
	for _, tc := range []struct {
		name string
		b    ledgerRunClaim
	}{
		{"settled_vs_digest_push", ledgerRunClaim{workUnit: "E10-INV-002G", finalHead: headA, runtimeTreeDigest: digA, pushRun: 100, pullRequestRun: 201}},
		{"settled_vs_digest_pr", ledgerRunClaim{workUnit: "E10-INV-002G", finalHead: headA, runtimeTreeDigest: digA, pushRun: 200, pullRequestRun: 101}},
		{"distinct_digests_same_head", ledgerRunClaim{workUnit: "E10-INV-002G", finalHead: headA, runtimeTreeDigest: digB, pushRun: 300, pullRequestRun: 301}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := ledgerRunClaim{workUnit: "E10-STD-003A-TOOL", finalHead: headA, pushRun: 100, pullRequestRun: 101}
			if tc.name == "distinct_digests_same_head" {
				base = ledgerRunClaim{workUnit: "E10-STD-003A-TOOL", finalHead: headA, runtimeTreeDigest: digA, pushRun: 300, pullRequestRun: 301}
			}
			if err := validateLedgerRunIDUniqueness([]ledgerRunClaim{base, tc.b}); err == nil {
				t.Fatalf("expected %s to fail closed", tc.name)
			}
		})
	}
	// Standalone guard against non-positive run IDs or empty finalHead.
	if err := validateLedgerRunIDUniqueness([]ledgerRunClaim{{workUnit: "X", finalHead: headA, pushRun: -1, pullRequestRun: 2}}); err == nil {
		t.Fatal("expected negative push_run to fail")
	}
	if err := validateLedgerRunIDUniqueness([]ledgerRunClaim{{workUnit: "X", finalHead: "", pushRun: 1, pullRequestRun: 2}}); err == nil {
		t.Fatal("expected empty finalHead to fail")
	}
}

func TestENG01_RuntimeReverificationHandoffBindings(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git unavailable")
	}
	root := t.TempDir()
	runTestGit(t, root, "init")
	runTestGit(t, root, "config", "user.name", "CMDR Test")
	runTestGit(t, root, "config", "user.email", "cmdr-test@example.invalid")

	writeTestFile(t, root, "product-runtime/event-search/engine.go", "package eventsearch\n// v1\n")
	runTestGit(t, root, "add", ".")
	runTestGit(t, root, "commit", "-m", "v1 original validated runtime")
	v1Commit := testGitOutput(t, root, "rev-parse", "HEAD")

	// Create a foreign side branch with a different tree.
	runTestGit(t, root, "checkout", "-b", "foreign-branch")
	writeTestFile(t, root, "product-runtime/event-search/engine.go", "package eventsearch\n// foreign\n")
	runTestGit(t, root, "add", ".")
	runTestGit(t, root, "commit", "-m", "foreign branch change")
	foreignCommit := testGitOutput(t, root, "rev-parse", "HEAD")
	foreignTree := testGitOutput(t, root, "rev-parse", foreignCommit+"^{tree}")
	foreignDigest, err := computeRuntimeRootTreeDigest(root, foreignCommit, "product-runtime/event-search")
	if err != nil {
		t.Fatal(err)
	}

	// Return to main history and commit v2 runtime change.
	runTestGit(t, root, "checkout", "-")
	writeTestFile(t, root, "product-runtime/event-search/engine.go", "package eventsearch\n// v2\n")
	runTestGit(t, root, "add", ".")
	runTestGit(t, root, "commit", "-m", "v2 verified runtime fix")
	v2Commit := testGitOutput(t, root, "rev-parse", "HEAD")
	v2Tree := testGitOutput(t, root, "rev-parse", v2Commit+"^{tree}")
	v2Digest, err := computeRuntimeRootTreeDigest(root, v2Commit, "product-runtime/event-search")
	if err != nil {
		t.Fatal(err)
	}
	v1Tree := testGitOutput(t, root, "rev-parse", v1Commit+"^{tree}")
	v1Digest, err := computeRuntimeRootTreeDigest(root, v1Commit, "product-runtime/event-search")
	if err != nil {
		t.Fatal(err)
	}

	entry := ImplementationLedgerEntry{
		Capability:      "CAP-INV-002",
		WorkUnit:        "E10-INV-002G",
		ManifestPath:    "work/lots/E10-INV-002G/manifest.json",
		HandoffPath:     "work/lots/E10-INV-002G/HANDOFF.json",
		RuntimeBoundary: "event-search-runtime",
		RuntimeRoot:     "product-runtime/event-search/**",
	}
	validSettled := func() RuntimeReverificationHandoff {
		return RuntimeReverificationHandoff{
			SchemaVersion:       2,
			HandoffKind:         "runtime-tree-reverification",
			WorkUnit:            "E10-INV-002H-REVERIFY",
			PredecessorWorkUnit: "E10-INV-002G",
			RuntimeBoundary:     "event-search-runtime",
			RuntimeRoot:         "product-runtime/event-search/**",
			Result:              "VERIFIED",
			AttestationState:    "settled",
			AttestedCommit:      v2Commit,
			AttestedTreeSHA:     v2Tree,
			RuntimeTreeDigest:   v2Digest,
			PullRequest:         256,
			Evidence: RuntimeReverificationEvidence{
				WorkflowName:     "engineering-kernel-full",
				PushRun:          50119154157,
				PullRequestRun:   50113598879,
				TriggerEvent:     "push",
				Conclusion:       "success",
				CommandsExecuted: []string{"go -C product-runtime/event-search test -count=1 ./..."},
				TestResults: RuntimeReverificationTestResults{
					Passed:                       26,
					Failed:                       0,
					Skipped:                      0,
					RuntimeGlobalCoveragePercent: 92.15,
					SASTFindings:                 0,
					SCAActionableFindings:        0,
				},
				Artifacts: []string{
					"https://github.com/tobianahillel-afk/cmdr/actions/runs/50119154157",
					"https://github.com/tobianahillel-afk/cmdr/actions/runs/50113598879",
				},
			},
			Invariants:         []string{"historical predecessor HANDOFF.json preserved untouched"},
			ProductSpecMutated: false,
		}
	}

	// 1. Valid settled attestation bound to exact commit/tree/digest passes.
	if head, err := validateRuntimeReverificationHandoff(root, entry, v1Commit, "E10-INV-002H-REVERIFY", validSettled()); err != nil || head != v2Commit {
		t.Fatalf("expected valid settled reverification to pass, got head=%s err=%v", head, err)
	}

	// 2. Old run associated with a new tree fails run-ID uniqueness.
	if err := validateLedgerRunIDUniqueness([]ledgerRunClaim{
		{workUnit: "E10-INV-002G", runtimeRoot: entry.RuntimeRoot, finalHead: v1Commit, pushRun: 40001, pullRequestRun: 40002},
		{workUnit: "E10-INV-002H-REVERIFY", runtimeRoot: entry.RuntimeRoot, finalHead: v2Commit, attestedTreeSHA: v2Tree, runtimeTreeDigest: v2Digest, pushRun: 40001, pullRequestRun: 50113598879},
	}); err == nil {
		t.Fatal("expected old push_run reused on new tree to fail closed")
	}

	// 3. Digest modified alone (mismatching attested commit tree) fails closed.
	badDigest := validSettled()
	badDigest.RuntimeTreeDigest = v1Digest
	if _, err := validateRuntimeReverificationHandoff(root, entry, v1Commit, "E10-INV-002H-REVERIFY", badDigest); err == nil {
		t.Fatal("expected digest mismatch against attested commit to fail closed")
	}

	// 4. Run from another branch or wrong tree SHA fails closed.
	fromForeignBranch := validSettled()
	fromForeignBranch.AttestedCommit = foreignCommit
	fromForeignBranch.AttestedTreeSHA = foreignTree
	fromForeignBranch.RuntimeTreeDigest = foreignDigest
	if _, err := validateRuntimeReverificationHandoff(root, entry, v1Commit, "E10-INV-002H-REVERIFY", fromForeignBranch); err == nil || !strings.Contains(err.Error(), "foreign branch") {
		t.Fatalf("expected foreign branch commit to fail closed, got: %v", err)
	}
	wrongTree := validSettled()
	wrongTree.AttestedTreeSHA = v1Tree
	if _, err := validateRuntimeReverificationHandoff(root, entry, v1Commit, "E10-INV-002H-REVERIFY", wrongTree); err == nil || !strings.Contains(err.Error(), "attested_tree_sha") {
		t.Fatalf("expected mismatched tree SHA to fail closed, got: %v", err)
	}

	// 5. Failed or skipped run presented as valid fails closed.
	failedConclusion := validSettled()
	failedConclusion.Evidence.Conclusion = "failure"
	if _, err := validateRuntimeReverificationHandoff(root, entry, v1Commit, "E10-INV-002H-REVERIFY", failedConclusion); err == nil {
		t.Fatal("expected failed conclusion to fail closed")
	}
	failedTests := validSettled()
	failedTests.Evidence.TestResults.Failed = 1
	if _, err := validateRuntimeReverificationHandoff(root, entry, v1Commit, "E10-INV-002H-REVERIFY", failedTests); err == nil {
		t.Fatal("expected non-zero failed tests to fail closed")
	}
	skippedTests := validSettled()
	skippedTests.Evidence.TestResults.Skipped = 1
	if _, err := validateRuntimeReverificationHandoff(root, entry, v1Commit, "E10-INV-002H-REVERIFY", skippedTests); err == nil {
		t.Fatal("expected skipped tests to fail closed")
	}

	// 6. Historical attestation remains preserved while subsequent commit mutates runtime -> settled fails closed until re-attested, and in_flight forbids borrowing old runs.
	writeTestFile(t, root, "product-runtime/event-search/engine.go", "package eventsearch\n// v3\n")
	runTestGit(t, root, "add", ".")
	runTestGit(t, root, "commit", "-m", "v3 new fix")
	v3Commit := testGitOutput(t, root, "rev-parse", "HEAD")
	v3Digest, err := computeRuntimeRootTreeDigest(root, v3Commit, "product-runtime/event-search")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := validateRuntimeReverificationHandoff(root, entry, v1Commit, "E10-INV-002H-REVERIFY", validSettled()); err == nil || !strings.Contains(err.Error(), "changed after validated head") {
		t.Fatalf("expected v3 drift after v2 settled attestation to fail closed, got: %v", err)
	}
	inFlight := RuntimeReverificationHandoff{
		SchemaVersion:       2,
		HandoffKind:         "runtime-tree-reverification",
		WorkUnit:            "E10-INV-002H-REVERIFY",
		PredecessorWorkUnit: "E10-INV-002G",
		RuntimeBoundary:     "event-search-runtime",
		RuntimeRoot:         "product-runtime/event-search/**",
		Result:              "IN_FLIGHT",
		AttestationState:    "in_flight",
		RuntimeTreeDigest:   v3Digest,
		Evidence: RuntimeReverificationEvidence{
			WorkflowName:     "engineering-kernel-full",
			TriggerEvent:     "pull_request",
			Conclusion:       "in_flight_local_verified",
			CommandsExecuted: []string{"go -C product-runtime/event-search test -count=1 ./..."},
			TestResults: RuntimeReverificationTestResults{
				Passed:                       26,
				RuntimeGlobalCoveragePercent: 92.15,
			},
			Artifacts: []string{"local-in-flight-pre-merge-verification"},
		},
		Invariants:         []string{"historical predecessor HANDOFF.json preserved untouched"},
		ProductSpecMutated: false,
	}
	if _, err := validateRuntimeReverificationHandoff(root, entry, v1Commit, "E10-INV-002H-REVERIFY", inFlight); err != nil {
		t.Fatalf("expected valid in_flight reverification without borrowed runs to pass, got: %v", err)
	}
	borrowedRun := inFlight
	borrowedRun.Evidence.PushRun = 50119154157
	if _, err := validateRuntimeReverificationHandoff(root, entry, v1Commit, "E10-INV-002H-REVERIFY", borrowedRun); err == nil {
		t.Fatal("expected in_flight borrowing an old run ID to fail closed")
	}

	// 7. P1-1: in_flight MUST reject a foreign/non-ancestor predecessorValidatedHead.
	runTestGit(t, root, "checkout", "-b", "foreign-predecessor-branch", v1Commit)
	writeTestFile(t, root, "product-runtime/event-search/engine.go", "package eventsearch\n// foreign\n")
	runTestGit(t, root, "add", ".")
	runTestGit(t, root, "commit", "-m", "foreign commit")
	foreignPredecessorCommit := testGitOutput(t, root, "rev-parse", "HEAD")
	runTestGit(t, root, "checkout", "-")
	if _, err := validateRuntimeReverificationHandoff(root, entry, foreignPredecessorCommit, "E10-INV-002H-REVERIFY", inFlight); err == nil || !strings.Contains(err.Error(), "ancestor") {
		t.Fatalf("expected in_flight with non-ancestor predecessor head to fail closed, got: %v", err)
	}

	// 8. P1-1: resolveRuntimeSuccessorEvidence MUST reject terminal VERIFIED/ACCEPTED status on in_flight successor.
	writeTestFile(t, root, "work/lots/E10-INV-002G/RUNTIME-EVIDENCE-SUCCESSOR.json", `{
  "schema_version": 2,
  "evidence_kind": "runtime-tree-reverification",
  "predecessor_work_unit": "E10-INV-002G",
  "successor_work_unit": "E10-INV-002H-REVERIFY",
  "manifest_path": "work/lots/E10-INV-002H-REVERIFY/manifest.json",
  "handoff_path": "work/lots/E10-INV-002H-REVERIFY/HANDOFF.json",
  "added_runtime_paths": []
}`)
	writeTestFile(t, root, "work/lots/E10-INV-002H-REVERIFY/manifest.json", `{
  "schema_version": 2,
  "id": "E10-INV-002H-REVERIFY",
  "title": "Reverify event-search",
  "type": "task",
  "parent": "E10-INV-002",
  "goal": "Reverify event-search runtime tree",
  "product_refs": {"capabilities": ["CAP-INV-002"], "requirements": [], "screens": [], "permissions": [], "open_decisions": [], "implementation_contracts": [], "canonical_objects": []},
  "depends_on": ["E10-INV-002G"],
  "allowed_paths": ["product-runtime/event-search/**", "work/lots/E10-INV-002H-REVERIFY/**"],
  "forbidden_paths": ["cmdr-product-spec/**"],
  "inputs": ["historical handoff"],
  "outputs": ["reverification handoff"],
  "invariants": ["historical untouched"],
  "security_properties": ["fail-closed"],
  "acceptance_tests": ["ledger audit"],
  "performance_budget": {"applicable": false, "rationale": "metadata only", "metrics": []},
  "migration": {"required": false, "rationale": "metadata only", "steps": []},
  "rollback": {"strategy": "revert", "verification": ["doctor"]},
  "required_checks": ["CHK-MANIFESTS"],
  "definition_of_ready": ["predecessor accepted"],
  "definition_of_done": ["reverified"],
  "complexity": {"primary_components": 1, "estimated_files_changed": 2, "estimated_net_loc": 50, "production_files": 0, "net_production_loc": 0, "bounded_contexts": 1, "independent_migrations": 0, "distinct_security_models": 1, "separately_testable_behaviors": 1}
}`)
	inFlightBytes, err := json.MarshalIndent(inFlight, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, root, "work/lots/E10-INV-002H-REVERIFY/HANDOFF.json", string(inFlightBytes)+"\n")
	origManifest := WorkManifestV2{ID: "E10-INV-002G", Parent: "E10-INV-002"}
	for _, badStatus := range []string{"VERIFIED", "ACCEPTED"} {
		badGraph := WorkGraph{Nodes: []WorkNode{
			{ID: "E10-INV-002G", Status: "ACCEPTED"},
			{ID: "E10-INV-002H-REVERIFY", Status: badStatus, DependsOn: []string{"E10-INV-002G"}},
		}}
		if _, err := resolveRuntimeSuccessorEvidence(root, badGraph, entry, origManifest, v1Commit); err == nil {
			t.Fatalf("expected in_flight successor with graph status %s to fail closed", badStatus)
		}
	}
	okGraph := WorkGraph{Nodes: []WorkNode{
		{ID: "E10-INV-002G", Status: "ACCEPTED"},
		{ID: "E10-INV-002H-REVERIFY", Status: "IN_PROGRESS", DependsOn: []string{"E10-INV-002G"}},
	}}
	resolved, err := resolveRuntimeSuccessorEvidence(root, okGraph, entry, origManifest, v1Commit)
	if err != nil || resolved == nil || resolved.attestationState != "in_flight" {
		t.Fatalf("expected valid IN_PROGRESS in_flight successor to resolve, got resolved=%+v err=%v", resolved, err)
	}
}

func TestENG01_RequireSettledRejectsInFlightAndPairwiseRunIDCollisions(t *testing.T) {
	// P2-1: Non-transitive 3-claim run ID reuse MUST fail closed even when Claim 1 has empty attestedTreeSHA on another root.
	claims := []ledgerRunClaim{
		{workUnit: "W1", runtimeRoot: "product-runtime/a/**", finalHead: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", attestedTreeSHA: "", runtimeTreeDigest: "", pushRun: 1001, pullRequestRun: 2001},
		{workUnit: "W2", runtimeRoot: "product-runtime/b/**", finalHead: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", attestedTreeSHA: "1111111111111111111111111111111111111111", runtimeTreeDigest: "sha256:0000000000000000000000000000000000000000000000000000000000000001", pushRun: 1001, pullRequestRun: 2001},
		{workUnit: "W3", runtimeRoot: "product-runtime/b/**", finalHead: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", attestedTreeSHA: "2222222222222222222222222222222222222222", runtimeTreeDigest: "sha256:0000000000000000000000000000000000000000000000000000000000000002", pushRun: 1001, pullRequestRun: 2001},
	}
	if err := validateLedgerRunIDUniqueness(claims); err == nil {
		t.Fatal("expected non-transitive 3-claim run ID collision between W2 and W3 to fail closed")
	}

	// P1-1: Verify an isolated git repo passes --require-settled when settled, and when an in_flight
	// successor is present passes default audit (InFlightAttestations==1) while failing --require-settled.
	tmpRoot := t.TempDir()
	runTestGit(t, tmpRoot, "init")
	runTestGit(t, tmpRoot, "config", "user.name", "CMDR Test")
	runTestGit(t, tmpRoot, "config", "user.email", "cmdr-test@example.invalid")
	writeTestFile(t, tmpRoot, "cmdr-product-spec/README.md", "# spec\n")
	writeTestFile(t, tmpRoot, "product-runtime/event-search/engine.go", "package eventsearch\n// v1\n")
	runTestGit(t, tmpRoot, "add", ".")
	runTestGit(t, tmpRoot, "commit", "-m", "v1 baseline")
	v1 := testGitOutput(t, tmpRoot, "rev-parse", "HEAD")

	tmpState := CurrentState{}
	tmpState.ProductSpec.BaselineCommit = v1
	settledGraph := WorkGraph{
		SchemaVersion: 1,
		Nodes: []WorkNode{
			{ID: "E10-INV-002", Status: "DECOMPOSED"},
			{ID: "E10-INV-002G", Status: "ACCEPTED", DependsOn: []string{"E10-INV-002"}},
		},
	}
	writeTestFile(t, tmpRoot, "engineering/architecture/boundaries.json", `{"schema_version":1,"default_policy":"deny-unregistered-path","boundaries":[{"id":"product-spec","kind":"product-documentation","roots":["cmdr-product-spec/**"],"mutable_by_implementation":false,"may_depend_on":[]},{"id":"event-search-runtime","kind":"product-runtime","roots":["product-runtime/event-search/**"],"mutable_by_implementation":true,"may_depend_on":[]},{"id":"work-governance","kind":"governance","roots":["work/**"],"mutable_by_implementation":true,"may_depend_on":[]}]}`)
	writeTestFile(t, tmpRoot, "engineering/implementation/ledger.json", fmt.Sprintf(`{"schema_version":1,"ledger_kind":"verified-runtime-implementation-evidence","product_spec_baseline":"%s","entries":[{"capability":"CAP-INV-002","work_unit":"E10-INV-002G","manifest_path":"work/lots/E10-INV-002G/manifest.json","handoff_path":"work/lots/E10-INV-002G/HANDOFF.json","runtime_boundary":"event-search-runtime","runtime_root":"product-runtime/event-search/**"}]}`, v1))
	manifestV2 := func(id, dep string) string {
		return fmt.Sprintf(`{"schema_version":2,"id":%q,"title":"Event search","type":"task","parent":"E10-INV-002","goal":"Event search","product_refs":{"capabilities":["CAP-INV-002"],"requirements":[],"screens":[],"permissions":[],"open_decisions":[],"implementation_contracts":[],"canonical_objects":[]},"depends_on":[%q],"allowed_paths":["product-runtime/event-search/**","work/lots/%s/**"],"forbidden_paths":["cmdr-product-spec/**"],"inputs":["spec"],"outputs":["runtime"],"invariants":["ok"],"security_properties":["ok"],"acceptance_tests":["ok"],"performance_budget":{"applicable":false,"rationale":"test","metrics":[]},"migration":{"required":false,"rationale":"test","steps":[]},"rollback":{"strategy":"revert","verification":["doctor"]},"required_checks":["CHK-MANIFESTS"],"definition_of_ready":["ready"],"definition_of_done":["done"],"complexity":{"primary_components":1,"estimated_files_changed":2,"estimated_net_loc":50,"production_files":0,"net_production_loc":0,"bounded_contexts":1,"independent_migrations":0,"distinct_security_models":1,"separately_testable_behaviors":1}}`, id, dep, id)
	}
	writeTestFile(t, tmpRoot, "work/lots/E10-INV-002G/manifest.json", manifestV2("E10-INV-002G", "E10-INV-002"))
	writeTestFile(t, tmpRoot, "work/lots/E10-INV-002G/HANDOFF.json", fmt.Sprintf(`{"schema_version":1,"work_unit":"E10-INV-002G","result":"VERIFIED","implementation_commit":"%s","final_validated_head":"%s","pull_request":10,"evidence":{"push_run":101,"pull_request_run":102,"contract":"EVENT-SEARCH-EXECUTABLE-CONTRACT-V1","fixtures":14,"negative_fixtures":11,"runtime_files":1,"runtime_dependencies":0,"cross_boundary_edges":0,"global_coverage_percent":92.0,"sast_findings":0,"sca_actionable_findings":0},"invariants":["ok"],"product_spec_mutated":false}`, v1, v1))

	mockObligations := ObligationSet{
		SpecTreeDigest: "sha256:0000000000000000000000000000000000000000000000000000000000000000",
		Obligations:    []ImplementationObligation{{Family: "capability", SubjectID: "CAP-INV-002"}},
	}
	settledSummary, err := runImplementationLedgerAuditForObligations(tmpRoot, tmpState, settledGraph, mockObligations, true)
	if err != nil {
		t.Fatalf("expected settled repo --require-settled audit to pass: %v", err)
	}
	if settledSummary.InFlightAttestations != 0 {
		t.Fatalf("expected 0 in-flight attestations on settled repo, got %d", settledSummary.InFlightAttestations)
	}

	writeTestFile(t, tmpRoot, "product-runtime/event-search/engine.go", "package eventsearch\n// v2\n")
	runTestGit(t, tmpRoot, "add", "product-runtime/event-search/engine.go")
	runTestGit(t, tmpRoot, "commit", "-m", "v2 runtime change")
	v2 := testGitOutput(t, tmpRoot, "rev-parse", "HEAD")
	v2Digest, err := computeRuntimeRootTreeDigest(tmpRoot, v2, "product-runtime/event-search")
	if err != nil {
		t.Fatal(err)
	}

	tmpGraph := WorkGraph{
		SchemaVersion: 1,
		Nodes: []WorkNode{
			{ID: "E10-INV-002", Status: "DECOMPOSED"},
			{ID: "E10-INV-002G", Status: "ACCEPTED", DependsOn: []string{"E10-INV-002"}},
			{ID: "E10-INV-002H-REVERIFY", Status: "IN_PROGRESS", DependsOn: []string{"E10-INV-002G"}},
		},
	}
	writeTestFile(t, tmpRoot, "work/lots/E10-INV-002G/RUNTIME-EVIDENCE-SUCCESSOR.json", `{"schema_version":2,"evidence_kind":"runtime-tree-reverification","predecessor_work_unit":"E10-INV-002G","successor_work_unit":"E10-INV-002H-REVERIFY","manifest_path":"work/lots/E10-INV-002H-REVERIFY/manifest.json","handoff_path":"work/lots/E10-INV-002H-REVERIFY/HANDOFF.json","added_runtime_paths":[]}`)
	writeTestFile(t, tmpRoot, "work/lots/E10-INV-002H-REVERIFY/manifest.json", manifestV2("E10-INV-002H-REVERIFY", "E10-INV-002G"))
	writeTestFile(t, tmpRoot, "work/lots/E10-INV-002H-REVERIFY/HANDOFF.json", fmt.Sprintf(`{"schema_version":2,"handoff_kind":"runtime-tree-reverification","work_unit":"E10-INV-002H-REVERIFY","predecessor_work_unit":"E10-INV-002G","runtime_boundary":"event-search-runtime","runtime_root":"product-runtime/event-search/**","result":"IN_FLIGHT","attestation_state":"in_flight","runtime_tree_digest":"%s","evidence":{"workflow_name":"engineering-kernel-full","trigger_event":"pull_request","conclusion":"in_flight_local_verified","commands_executed":["go test ./..."],"test_results":{"passed":10,"failed":0,"skipped":0,"runtime_global_coverage_percent":92.0},"artifacts":["local-pre-merge"]},"invariants":["historical untouched"],"product_spec_mutated":false}`, v2Digest))

	inFlightSummary, err := runImplementationLedgerAuditForObligations(tmpRoot, tmpState, tmpGraph, mockObligations, false)
	if err != nil {
		t.Fatalf("expected in-flight reverification to pass default audit: %v", err)
	}
	if inFlightSummary.InFlightAttestations != 1 {
		t.Fatalf("expected 1 in-flight attestation, got %d", inFlightSummary.InFlightAttestations)
	}
	if _, err := runImplementationLedgerAuditForObligations(tmpRoot, tmpState, tmpGraph, mockObligations, true); err == nil || !strings.Contains(err.Error(), "unsettled in-flight") {
		t.Fatalf("expected --require-settled audit to fail closed on in-flight attestation, got: %v", err)
	}
}
