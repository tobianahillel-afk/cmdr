package main

import (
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
	// Squash-pending ancestor head with matching orthogonal digest passes (security dimension independently binds watched_tree_digest including implementation_ledger.go).
	if err := verifyRuntimeClaimGitEvidenceWithDigest(root, baseCommit, baseCommit, runtimeRoot, digestV2); err != nil {
		t.Fatalf("expected matching runtime_tree_digest with reachable ancestor to pass: %v", err)
	}
	// Malformed digest fails closed.
	if err := verifyRuntimeClaimGitEvidenceWithDigest(root, baseCommit, baseCommit, runtimeRoot, "sha256:bad"); err == nil {
		t.Fatal("expected malformed runtime_tree_digest to fail")
	}
	// Uncommitted change under runtime root fails closed with expected substring.
	writeTestFile(t, root, "product-runtime/studio-catalog/dirty.go", "package studiocatalog\n")
	if err := verifyRuntimeClaimGitEvidenceWithDigest(root, baseCommit, baseCommit, runtimeRoot, digestV2); err == nil || !strings.Contains(err.Error(), "changed after validated head") {
		t.Fatalf("expected dirty runtime root to fail closed, got: %v", err)
	}
	// Committed drift invalidates previous digest.
	runTestGit(t, root, "add", ".")
	runTestGit(t, root, "commit", "-m", "v3 drift")
	if err := verifyRuntimeClaimGitEvidenceWithDigest(root, baseCommit, baseCommit, runtimeRoot, digestV2); err == nil || !strings.Contains(err.Error(), "changed after validated head") {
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
