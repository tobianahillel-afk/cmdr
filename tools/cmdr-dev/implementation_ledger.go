package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
)

const implementationLedgerPath = "engineering/implementation/ledger.json"

type ImplementationLedgerEntry struct {
	Capability      string `json:"capability"`
	WorkUnit        string `json:"work_unit"`
	ManifestPath    string `json:"manifest_path"`
	HandoffPath     string `json:"handoff_path"`
	RuntimeBoundary string `json:"runtime_boundary"`
	RuntimeRoot     string `json:"runtime_root"`
}

type ImplementationLedger struct {
	SchemaVersion       int                         `json:"schema_version"`
	LedgerKind          string                      `json:"ledger_kind"`
	ProductSpecBaseline string                      `json:"product_spec_baseline"`
	Entries             []ImplementationLedgerEntry `json:"entries"`
}

type RuntimeImplementationHandoff struct {
	SchemaVersion        int    `json:"schema_version"`
	WorkUnit             string `json:"work_unit"`
	Result               string `json:"result"`
	ImplementationCommit string `json:"implementation_commit"`
	FinalValidatedHead   string `json:"final_validated_head"`
	RuntimeTreeDigest    string `json:"runtime_tree_digest,omitempty"`
	PullRequest          int    `json:"pull_request"`
	Evidence             struct {
		PushRun               int     `json:"push_run"`
		PullRequestRun        int     `json:"pull_request_run"`
		Contract              string  `json:"contract"`
		Fixtures              int     `json:"fixtures"`
		NegativeFixtures      int     `json:"negative_fixtures"`
		RuntimeFiles          int     `json:"runtime_files"`
		RuntimeDependencies   int     `json:"runtime_dependencies"`
		CrossBoundaryEdges    int     `json:"cross_boundary_edges"`
		GlobalCoveragePercent float64 `json:"global_coverage_percent"`
		SASTFindings          int     `json:"sast_findings"`
		SCAActionableFindings int     `json:"sca_actionable_findings"`
	} `json:"evidence"`
	Invariants         []string `json:"invariants"`
	ProductSpecMutated bool     `json:"product_spec_mutated"`
	NextUnlocked       []string `json:"next_unlocked"`
}

type ImplementationLedgerClaim struct {
	Capability             string  `json:"capability"`
	WorkUnit               string  `json:"work_unit"`
	RuntimeBoundary        string  `json:"runtime_boundary"`
	RuntimeRoot            string  `json:"runtime_root"`
	ImplementationCommit   string  `json:"implementation_commit"`
	FinalValidatedHead     string  `json:"final_validated_head"`
	RuntimeTreeDigest      string  `json:"runtime_tree_digest,omitempty"`
	SuccessorWorkUnit      string  `json:"successor_work_unit,omitempty"`
	SuccessorValidatedHead string  `json:"successor_validated_head,omitempty"`
	CoveragePercent        float64 `json:"coverage_percent"`
	SASTFindings           int     `json:"sast_findings"`
	SCAActionable          int     `json:"sca_actionable_findings"`
}

type ImplementationLedgerAuditSummary struct {
	Entries             int                         `json:"entries"`
	VerifiedClaims      int                         `json:"verified_claims"`
	Capabilities        int                         `json:"capabilities"`
	RuntimeBoundaries   int                         `json:"runtime_boundaries"`
	ProductSpecBaseline string                      `json:"product_spec_baseline"`
	SpecTreeDigest      string                      `json:"spec_tree_digest"`
	Claims              []ImplementationLedgerClaim `json:"claims"`
	Status              string                      `json:"status"`
}

func runImplementationLedgerAudit(root string, state CurrentState, graph WorkGraph) (ImplementationLedgerAuditSummary, error) {
	var ledger ImplementationLedger
	if err := decodeStrict(root, implementationLedgerPath, &ledger); err != nil {
		return ImplementationLedgerAuditSummary{}, err
	}
	if err := validateImplementationLedgerShape(ledger, state); err != nil {
		return ImplementationLedgerAuditSummary{}, err
	}

	obligations, err := buildCurrentObligationSet(root, state)
	if err != nil {
		return ImplementationLedgerAuditSummary{}, err
	}
	activeCapabilities := map[string]bool{}
	for _, obligation := range obligations.Obligations {
		if obligation.Family == "capability" {
			activeCapabilities[obligation.SubjectID] = true
		}
	}

	var registry ArchitectureRegistry
	if err := decodeStrict(root, architectureRegistryPath, &registry); err != nil {
		return ImplementationLedgerAuditSummary{}, err
	}
	if err := validateArchitectureRegistry(registry); err != nil {
		return ImplementationLedgerAuditSummary{}, err
	}
	boundaries := map[string]ArchitectureBoundary{}
	for _, boundary := range registry.Boundaries {
		boundaries[boundary.ID] = boundary
	}

	nodes := map[string]WorkNode{}
	for _, node := range graph.Nodes {
		nodes[node.ID] = node
	}

	summary := ImplementationLedgerAuditSummary{
		Entries:             len(ledger.Entries),
		ProductSpecBaseline: ledger.ProductSpecBaseline,
		SpecTreeDigest:      obligations.SpecTreeDigest,
		Status:              "PASS",
	}
	capabilities := map[string]bool{}
	runtimeBoundaries := map[string]bool{}

	for _, entry := range ledger.Entries {
		if !activeCapabilities[entry.Capability] {
			return summary, fmt.Errorf("implementation claim capability %s is not an active capability obligation", entry.Capability)
		}
		node, ok := nodes[entry.WorkUnit]
		if !ok || (node.Status != "VERIFIED" && node.Status != "ACCEPTED") {
			return summary, fmt.Errorf("implementation claim %s work unit %s is not VERIFIED or ACCEPTED", entry.Capability, entry.WorkUnit)
		}
		manifest, err := decodeWorkManifestV2(root, entry.ManifestPath)
		if err != nil {
			return summary, err
		}
		if manifest.ID != entry.WorkUnit || !containsString(manifest.ProductRefs.Capabilities, entry.Capability) {
			return summary, fmt.Errorf("implementation claim %s is not owned by manifest %s", entry.Capability, entry.ManifestPath)
		}

		var handoff RuntimeImplementationHandoff
		if err := decodeStrict(root, entry.HandoffPath, &handoff); err != nil {
			return summary, err
		}
		if handoff.WorkUnit != entry.WorkUnit || (handoff.Result != "VERIFIED" && handoff.Result != "ACCEPTED") || handoff.ProductSpecMutated {
			return summary, fmt.Errorf("implementation handoff %s is not valid VERIFIED evidence", entry.HandoffPath)
		}
		implementationCommit, err := validateFullCommitID(handoff.ImplementationCommit)
		if err != nil || implementationCommit != handoff.ImplementationCommit {
			return summary, fmt.Errorf("implementation handoff %s has invalid implementation commit", entry.HandoffPath)
		}
		finalHead, err := validateFullCommitID(handoff.FinalValidatedHead)
		if err != nil || finalHead != handoff.FinalValidatedHead {
			return summary, fmt.Errorf("implementation handoff %s has invalid final validated head", entry.HandoffPath)
		}
		successorWorkUnit, successorHead, successorHandoff, err := resolveRuntimeSuccessorEvidence(root, graph, entry, manifest, finalHead)
		if err != nil {
			return summary, fmt.Errorf("implementation handoff %s successor evidence: %w", entry.HandoffPath, err)
		}
		validatedRootHead := finalHead
		if successorHead != "" {
			if handoff.RuntimeTreeDigest != "" {
				return summary, fmt.Errorf("implementation handoff %s cannot combine runtime_tree_digest with successor handoff evidence", entry.HandoffPath)
			}
			validatedRootHead = successorHead
		}
		if err := verifyLedgerRuntimeEvidenceWithBoundaryDigest(root, implementationCommit, finalHead, validatedRootHead, entry.RuntimeRoot, entry.RuntimeBoundary, handoff.RuntimeTreeDigest); err != nil {
			return summary, fmt.Errorf("implementation handoff %s has stale or invalid Git evidence: %w", entry.HandoffPath, err)
		}
		if handoff.Evidence.PushRun < 1 || handoff.Evidence.PullRequestRun < 1 ||
			handoff.Evidence.RuntimeFiles < 1 || handoff.Evidence.Fixtures < 1 ||
			handoff.Evidence.NegativeFixtures < 1 ||
			handoff.Evidence.RuntimeDependencies != 0 ||
			handoff.Evidence.CrossBoundaryEdges != 0 ||
			handoff.Evidence.GlobalCoveragePercent < 80 ||
			handoff.Evidence.SASTFindings != 0 ||
			handoff.Evidence.SCAActionableFindings != 0 {
			return summary, fmt.Errorf("implementation handoff %s does not meet verified runtime evidence floors", entry.HandoffPath)
		}

		boundary, ok := boundaries[entry.RuntimeBoundary]
		if !ok || (boundary.Kind != "product-runtime" && boundary.Kind != "product-module") || !boundary.MutableByImplementation {
			return summary, fmt.Errorf("implementation claim %s runtime boundary %s is not an implementation-owned product-runtime boundary", entry.Capability, entry.RuntimeBoundary)
		}
		if len(boundary.Roots) != 1 || boundary.Roots[0] != entry.RuntimeRoot {
			return summary, fmt.Errorf("implementation claim %s runtime root mismatch for boundary %s", entry.Capability, entry.RuntimeBoundary)
		}
		baseRoot := strings.TrimSuffix(entry.RuntimeRoot, "/**")
		info, err := statRepoPath(root, filepath.FromSlash(baseRoot))
		if err != nil || !info.IsDir() {
			return summary, fmt.Errorf("implementation claim %s runtime root %s does not exist", entry.Capability, baseRoot)
		}

		capabilities[entry.Capability] = true
		runtimeBoundaries[entry.RuntimeBoundary] = true
		summary.Claims = append(summary.Claims, ImplementationLedgerClaim{
			Capability: entry.Capability, WorkUnit: entry.WorkUnit,
			RuntimeBoundary: entry.RuntimeBoundary, RuntimeRoot: entry.RuntimeRoot,
			ImplementationCommit:   handoff.ImplementationCommit,
			FinalValidatedHead:     handoff.FinalValidatedHead,
			RuntimeTreeDigest:      handoff.RuntimeTreeDigest,
			SuccessorWorkUnit:      successorWorkUnit,
			SuccessorValidatedHead: successorHead,
			CoveragePercent:        effectiveLedgerCoverage(handoff.Evidence.GlobalCoveragePercent, successorHandoff),
			SASTFindings:           handoff.Evidence.SASTFindings,
			SCAActionable:          handoff.Evidence.SCAActionableFindings,
		})
	}
	sort.Slice(summary.Claims, func(i, j int) bool { return summary.Claims[i].Capability < summary.Claims[j].Capability })
	summary.VerifiedClaims = len(summary.Claims)
	summary.Capabilities = len(capabilities)
	summary.RuntimeBoundaries = len(runtimeBoundaries)
	if summary.VerifiedClaims != summary.Entries {
		return summary, fmt.Errorf("implementation ledger verification accounting mismatch")
	}
	return summary, nil
}

// verifyLedgerRuntimeEvidence preserves the original implementation-to-validation
// order even if a later successor has its own, separately reviewed validation.
func verifyLedgerRuntimeEvidence(root, implementationCommit, originalValidatedHead, latestValidatedHead, runtimeRoot string) error {
	return verifyLedgerRuntimeEvidenceWithDigest(root, implementationCommit, originalValidatedHead, latestValidatedHead, runtimeRoot, "")
}

func verifyLedgerRuntimeEvidenceWithDigest(root, implementationCommit, originalValidatedHead, latestValidatedHead, runtimeRoot, runtimeTreeDigest string) error {
	return verifyLedgerRuntimeEvidenceWithBoundaryDigest(root, implementationCommit, originalValidatedHead, latestValidatedHead, runtimeRoot, "", runtimeTreeDigest)
}

func verifyLedgerRuntimeEvidenceWithBoundaryDigest(root, implementationCommit, originalValidatedHead, latestValidatedHead, runtimeRoot, runtimeBoundary, runtimeTreeDigest string) error {
	if runtimeTreeDigest != "" && originalValidatedHead != latestValidatedHead {
		return fmt.Errorf("runtime_tree_digest cannot be combined with successor validated head")
	}
	if err := ensureGitAncestor(root, implementationCommit, originalValidatedHead); err != nil {
		return fmt.Errorf("implementation to original validation ancestry: %w", err)
	}
	return verifyRuntimeClaimGitEvidenceWithBoundaryDigest(root, implementationCommit, latestValidatedHead, runtimeRoot, runtimeBoundary, runtimeTreeDigest)
}

func effectiveLedgerCoverage(original float64, successor *RuntimeSuccessorHandoff) float64 {
	if successor == nil {
		return original
	}
	return successor.Evidence.RuntimeGlobalCoveragePercent
}

// verifyRuntimeClaimGitEvidence rejects syntactically plausible SHA claims
// unless both commits exist, are on the current ancestry, and the recorded
// product-runtime boundary has not changed since the final validated head.
// An old successful run is not evidence for newly added runtime files.
func verifyRuntimeClaimGitEvidence(root, implementationCommit, finalValidatedHead, runtimeRoot string) error {
	return verifyRuntimeClaimGitEvidenceWithDigest(root, implementationCommit, finalValidatedHead, runtimeRoot, "")
}

// verifyRuntimeClaimGitEvidenceWithDigest additionally supports squash-safe
// verification via runtime_tree_digest (sha256:<64-hex> of the sorted git
// ls-tree entries under baseRoot) while still requiring full ancestor reachability,
// a clean working tree under baseRoot, and co-verification against measured
// runtime-security-evidence.json watched_tree_digest whenever baseRoot differs
// from finalValidatedHead (pending post-squash SHA backfill).
func verifyRuntimeClaimGitEvidenceWithDigest(root, implementationCommit, finalValidatedHead, runtimeRoot, runtimeTreeDigest string) error {
	return verifyRuntimeClaimGitEvidenceWithBoundaryDigest(root, implementationCommit, finalValidatedHead, runtimeRoot, "", runtimeTreeDigest)
}

func verifyRuntimeClaimGitEvidenceWithBoundaryDigest(root, implementationCommit, finalValidatedHead, runtimeRoot, runtimeBoundary, runtimeTreeDigest string) error {
	baseRoot := strings.TrimSuffix(runtimeRoot, "/**")
	paths, err := normalizeChangedPaths([]string{baseRoot})
	if err != nil || len(paths) != 1 || paths[0] != baseRoot ||
		!strings.HasPrefix(baseRoot, "product-runtime/") || !strings.HasSuffix(runtimeRoot, "/**") {
		return fmt.Errorf("invalid runtime claim root %q", runtimeRoot)
	}
	if err := ensureGitAncestor(root, implementationCommit, finalValidatedHead); err != nil {
		return fmt.Errorf("implementation to validation ancestry: %w", err)
	}
	headOut, err := exec.Command("git", "-C", root, "rev-parse", "--verify", "HEAD").Output() // #nosec G204,G702 -- no shell, fixed Git command and repository root.
	if err != nil {
		return fmt.Errorf("resolve current Git HEAD: %w", err)
	}
	currentHead, err := validateFullCommitID(strings.TrimSpace(string(headOut)))
	if err != nil {
		return fmt.Errorf("current Git HEAD: %w", err)
	}
	if err := ensureGitAncestor(root, finalValidatedHead, currentHead); err != nil {
		return fmt.Errorf("validated head to current HEAD ancestry: %w", err)
	}
	if runtimeTreeDigest != "" {
		if !watchedTreeDigestPattern.MatchString(runtimeTreeDigest) {
			return fmt.Errorf("runtime_tree_digest must match sha256:<64-hex>")
		}
		statusOut, err := exec.Command("git", "--literal-pathspecs", "-C", root, "status", "--porcelain", "-z", "--untracked-files=all", "--ignore-submodules=none", "--", filepath.ToSlash(baseRoot)).Output() // #nosec G204,G702 -- no shell, fixed Git flags and normalized product-runtime path.
		if err != nil {
			return fmt.Errorf("check working tree status for runtime root %s: %w", baseRoot, err)
		}
		if len(statusOut) > 0 {
			return fmt.Errorf("runtime root %s changed after validated head %s: uncommitted changes present", baseRoot, finalValidatedHead)
		}
		headDigest, err := computeRuntimeRootTreeDigest(root, currentHead, filepath.ToSlash(baseRoot))
		if err != nil {
			return fmt.Errorf("runtime root %s changed after validated head %s: %w", baseRoot, finalValidatedHead, err)
		}
		if headDigest != runtimeTreeDigest {
			return fmt.Errorf("runtime root %s changed after validated head %s (tree digest %s != recorded %s); fresh runtime evidence is required", baseRoot, finalValidatedHead, headDigest, runtimeTreeDigest)
		}
		validatedDigest, valErr := computeRuntimeRootTreeDigest(root, finalValidatedHead, filepath.ToSlash(baseRoot))
		if valErr == nil && validatedDigest == runtimeTreeDigest {
			return nil
		}
		// Base root differs from finalValidatedHead (in-flight squash-merge PR before the post-merge SHA exists).
		// Fail closed unless HEAD is also bound to measured runtime-security-evidence.json covering the full watched tree
		// (including product-runtime and tools/cmdr-dev/implementation_ledger.go), which required CI re-measures live.
		if err := verifyRuntimeSecurityEvidenceBinding(root, currentHead, runtimeBoundary); err != nil {
			return fmt.Errorf("runtime root %s changed after validated head %s and lacks bound measured security evidence: %w; fresh runtime evidence is required", baseRoot, finalValidatedHead, err)
		}
		return nil
	}
	cmd := exec.Command("git", "-C", root, "diff", "--no-ext-diff", "--no-renames", "--quiet",
		finalValidatedHead, currentHead, "--", filepath.ToSlash(baseRoot)) // #nosec G204,G702 -- fixed Git flags; both SHAs were validated through ensureGitAncestor and root is repository-confined.
	if err := cmd.Run(); err != nil {
		if exitErr, ok := err.(*exec.ExitError); ok && exitErr.ExitCode() == 1 {
			if baseRoot == eventInspectionRuntimeDirectory {
				if err := validateEventInspectionPivotFollowupProof(root, finalValidatedHead, currentHead); err == nil {
					return nil
				}
			}
			if _, err := reverifyPinnedGoToolchainTransition(root, finalValidatedHead, currentHead, baseRoot); err == nil {
				return nil
			}
			return fmt.Errorf("runtime root %s changed after validated head %s; fresh runtime evidence is required", baseRoot, finalValidatedHead)
		}
		return fmt.Errorf("compare validated runtime root: %w", err)
	}
	return nil
}

func computeRuntimeRootTreeDigest(root, commit, baseRoot string) (string, error) {
	normalized, err := validateFullCommitID(commit)
	if err != nil {
		return "", fmt.Errorf("invalid commit for runtime tree digest: %w", err)
	}
	slashRoot := filepath.ToSlash(baseRoot)
	cmd := exec.Command("git", "--literal-pathspecs", "-C", root, "ls-tree", "-r", "-z", "--full-tree", normalized, "--", slashRoot) // #nosec G204,G702 -- fixed git ls-tree with validated full-hex commit and normalized product-runtime root.
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("compute runtime tree digest for %s at %s: %w (%s)", slashRoot, normalized, err, strings.TrimSpace(stderr.String()))
	}
	rawRecords := bytes.Split(stdout.Bytes(), []byte{0})
	var records []string
	prefix := slashRoot + "/"
	for _, rec := range rawRecords {
		if len(rec) == 0 {
			continue
		}
		line := string(rec)
		meta, entryPath, ok := strings.Cut(line, "\t")
		if !ok {
			return "", fmt.Errorf("compute runtime tree digest for %s at %s: malformed ls-tree record", slashRoot, normalized)
		}
		fields := strings.Fields(meta)
		if len(fields) != 3 || fields[1] != "blob" || (fields[0] != "100644" && fields[0] != "100755") {
			return "", fmt.Errorf("runtime root %s at %s contains non-regular Git entry %q (only ordinary file blobs are permitted)", slashRoot, normalized, entryPath)
		}
		if entryPath != slashRoot && !strings.HasPrefix(entryPath, prefix) {
			return "", fmt.Errorf("runtime root %s at %s returned out-of-scope tree entry %q", slashRoot, normalized, entryPath)
		}
		records = append(records, line)
	}
	if len(records) == 0 {
		return "", fmt.Errorf("runtime root %s changed after validated head %s: no tree entries found; fresh runtime evidence is required", slashRoot, normalized)
	}
	sort.Strings(records)
	h := sha256.New()
	h.Write([]byte("runtime-root:"))
	h.Write([]byte(slashRoot))
	h.Write([]byte{0})
	h.Write([]byte("entries"))
	h.Write([]byte{0})
	for _, rec := range records {
		h.Write([]byte(rec))
		h.Write([]byte{0})
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil)), nil
}

func verifyRuntimeSecurityEvidenceBinding(root, currentHead, runtimeBoundary string) error {
	dirty, err := runtimeSecurityWatchedPathsDirty(root)
	if err != nil {
		return fmt.Errorf("check watched runtime security paths: %w", err)
	}
	if dirty {
		return fmt.Errorf("watched runtime or security-policy paths have uncommitted changes")
	}
	var evidence RuntimeSecurityEvidence
	if err := decodeStrict(root, runtimeSecurityEvidencePath, &evidence); err != nil {
		return fmt.Errorf("load %s: %w", runtimeSecurityEvidencePath, err)
	}
	if evidence.Status != "measured" && evidence.Status != "mixed" {
		return fmt.Errorf("evidence status %q is not measured", evidence.Status)
	}
	if err := ensureGitAncestor(root, evidence.SourceCommit, currentHead); err != nil {
		return fmt.Errorf("evidence source_commit ancestry: %w", err)
	}
	if !watchedTreeDigestPattern.MatchString(evidence.WatchedTreeDigest) {
		return fmt.Errorf("evidence watched_tree_digest must match sha256:<64-hex>")
	}
	if evidence.GlobalCoveragePercent == nil || *evidence.GlobalCoveragePercent < 80 {
		return fmt.Errorf("evidence global_coverage_percent missing or below 80.00 floor")
	}
	watchedDigest, err := computeWatchedTreeDigest(root, currentHead)
	if err != nil {
		return err
	}
	if evidence.WatchedTreeDigest != watchedDigest {
		return fmt.Errorf("evidence watched_tree_digest %s does not match HEAD %s (%s)", evidence.WatchedTreeDigest, currentHead, watchedDigest)
	}
	if runtimeBoundary != "" {
		found := false
		for _, scope := range evidence.Scopes {
			if scope.BoundaryID != runtimeBoundary {
				continue
			}
			found = true
			if scope.ImplementationState != "implemented" {
				return fmt.Errorf("evidence scope %s state %q is not implemented", runtimeBoundary, scope.ImplementationState)
			}
			if scope.AuthorizationNegativePassed == nil || !*scope.AuthorizationNegativePassed {
				return fmt.Errorf("evidence scope %s missing passing authorization negative test", runtimeBoundary)
			}
			if scope.TenantIsolationNegativePassed == nil || !*scope.TenantIsolationNegativePassed {
				return fmt.Errorf("evidence scope %s missing passing tenant isolation negative test", runtimeBoundary)
			}
			break
		}
		if !found {
			return fmt.Errorf("evidence missing scope entry for boundary %s", runtimeBoundary)
		}
	}
	return nil
}

// RuntimeSuccessorEvidence is an explicit additive proof beside the FROZEN
// original handoff. An old validated SHA is NEVER silently moved or waived.
type RuntimeSuccessorEvidence struct {
	SchemaVersion       int      `json:"schema_version"`
	PredecessorWorkUnit string   `json:"predecessor_work_unit"`
	SuccessorWorkUnit   string   `json:"successor_work_unit"`
	ManifestPath        string   `json:"manifest_path"`
	HandoffPath         string   `json:"handoff_path"`
	AddedRuntimePaths   []string `json:"added_runtime_paths"`
}

type RuntimeSuccessorHandoff struct {
	SchemaVersion      int    `json:"schema_version"`
	WorkUnit           string `json:"work_unit"`
	Result             string `json:"result"`
	FinalValidatedHead string `json:"final_validated_head"`
	PullRequest        int    `json:"pull_request"`
	Evidence           struct {
		PushRun                      int     `json:"push_run"`
		PullRequestRun               int     `json:"pull_request_run"`
		PushP95MS                    float64 `json:"push_p95_ms"`
		PullRequestP95MS             float64 `json:"pull_request_p95_ms"`
		AbsoluteBudgetMS             float64 `json:"absolute_budget_ms"`
		RuntimeGlobalCoveragePercent float64 `json:"runtime_global_coverage_percent"`
		SASTFindings                 int     `json:"sast_findings"`
		SCAActionableFindings        int     `json:"sca_actionable_findings"`
		CacheRecords                 int     `json:"cache_records"`
	} `json:"evidence"`
	Rules              []string `json:"rules"`
	ProductSpecMutated bool     `json:"product_spec_mutated"`
	NextUnlocked       []string `json:"next_unlocked"`
}

func resolveRuntimeSuccessorEvidence(root string, graph WorkGraph, entry ImplementationLedgerEntry, original WorkManifestV2, validatedHead string) (string, string, *RuntimeSuccessorHandoff, error) {
	sidecar := filepath.ToSlash(filepath.Join(filepath.Dir(entry.ManifestPath), "RUNTIME-EVIDENCE-SUCCESSOR.json"))
	if _, err := statRepoPath(root, filepath.FromSlash(sidecar)); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", "", nil, nil
		}
		return "", "", nil, fmt.Errorf("inspect successor sidecar: %w", err)
	}
	var proof RuntimeSuccessorEvidence
	if err := decodeStrict(root, sidecar, &proof); err != nil {
		return "", "", nil, err
	}
	if proof.SchemaVersion != 1 || proof.PredecessorWorkUnit != entry.WorkUnit ||
		proof.SuccessorWorkUnit == "" || proof.SuccessorWorkUnit == entry.WorkUnit {
		return "", "", nil, fmt.Errorf("invalid predecessor/successor for %s", sidecar)
	}
	for _, p := range []string{proof.ManifestPath, proof.HandoffPath} {
		norm, err := normalizeChangedPaths([]string{p})
		if err != nil || len(norm) != 1 || norm[0] != p || !strings.HasPrefix(p, "work/lots/"+proof.SuccessorWorkUnit+"/") {
			return "", "", nil, fmt.Errorf("invalid successor evidence path %q", p)
		}
	}
	nodes := map[string]WorkNode{}
	for _, node := range graph.Nodes {
		nodes[node.ID] = node
	}
	node, ok := nodes[proof.SuccessorWorkUnit]
	if !ok || (node.Status != "VERIFIED" && node.Status != "ACCEPTED") {
		return "", "", nil, fmt.Errorf("successor %s is not VERIFIED or ACCEPTED", proof.SuccessorWorkUnit)
	}
	stack := append([]string(nil), node.DependsOn...)
	visited := map[string]bool{}
	found := false
	for len(stack) > 0 {
		i := len(stack) - 1
		id := stack[i]
		stack = stack[:i]
		if id == entry.WorkUnit {
			found = true
			break
		}
		if visited[id] {
			continue
		}
		visited[id] = true
		dep, ok := nodes[id]
		if !ok {
			return "", "", nil, fmt.Errorf("unknown successor dependency %s", id)
		}
		stack = append(stack, dep.DependsOn...)
	}
	if !found {
		return "", "", nil, fmt.Errorf("successor lacks recorded runtime dependency")
	}
	manifest, err := decodeWorkManifestV2(root, proof.ManifestPath)
	if err != nil {
		return "", "", nil, err
	}
	if manifest.ID != proof.SuccessorWorkUnit || manifest.Parent != original.Parent ||
		!containsString(manifest.ProductRefs.Capabilities, entry.Capability) ||
		!containsString(manifest.AllowedPaths, entry.RuntimeRoot) {
		return "", "", nil, fmt.Errorf("successor capability, parent or runtime ownership mismatch")
	}
	var handoff RuntimeSuccessorHandoff
	if err := decodeStrict(root, proof.HandoffPath, &handoff); err != nil {
		return "", "", nil, err
	}
	head, err := validateFullCommitID(handoff.FinalValidatedHead)
	if err != nil || head != handoff.FinalValidatedHead || handoff.SchemaVersion != 1 ||
		handoff.WorkUnit != proof.SuccessorWorkUnit || (handoff.Result != "VERIFIED" && handoff.Result != "ACCEPTED") ||
		handoff.ProductSpecMutated || handoff.PullRequest < 1 ||
		handoff.Evidence.PushRun < 1 || handoff.Evidence.PullRequestRun < 1 ||
		handoff.Evidence.RuntimeGlobalCoveragePercent < 80 ||
		handoff.Evidence.AbsoluteBudgetMS <= 0 ||
		handoff.Evidence.PushP95MS <= 0 || handoff.Evidence.PushP95MS > handoff.Evidence.AbsoluteBudgetMS ||
		handoff.Evidence.PullRequestP95MS <= 0 || handoff.Evidence.PullRequestP95MS > handoff.Evidence.AbsoluteBudgetMS ||
		handoff.Evidence.SASTFindings != 0 || handoff.Evidence.SCAActionableFindings != 0 {
		return "", "", nil, fmt.Errorf("successor handoff has insufficient verified run evidence")
	}
	if err := ensureGitAncestor(root, validatedHead, head); err != nil {
		return "", "", nil, fmt.Errorf("successor is not a descendant of original validation: %w", err)
	}
	if err := verifyOnlyRecordedRuntimeAdditions(root, validatedHead, head, entry.RuntimeRoot, proof.AddedRuntimePaths); err != nil {
		return "", "", nil, err
	}
	return proof.SuccessorWorkUnit, head, &handoff, nil
}

// No changed/deleted original runtime file can be excused by this proof.
// Only precisely listed new paths may be observed between the two Git trees.
func verifyOnlyRecordedRuntimeAdditions(root, before, after, runtimeRoot string, paths []string) error {
	base := strings.TrimSuffix(runtimeRoot, "/**")
	if len(paths) == 0 || !strings.HasPrefix(base, "product-runtime/") {
		return fmt.Errorf("successor additions missing or unbounded")
	}
	expected := map[string]bool{}
	for _, p := range paths {
		norm, err := normalizeChangedPaths([]string{p})
		if err != nil || len(norm) != 1 || norm[0] != p || !strings.HasPrefix(p, base+"/") || expected[p] {
			return fmt.Errorf("invalid or duplicate successor path %q", p)
		}
		expected[p] = true
	}
	out, err := exec.Command("git", "-C", root, "diff", "--no-ext-diff", "--no-renames",
		"--name-status", before, after, "--", filepath.ToSlash(base)).Output() // #nosec G204,G702 -- no shell, bounded Git SHAs and root.
	if err != nil {
		return fmt.Errorf("inspect successor Git diff: %w", err)
	}
	actual := map[string]bool{}
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, "\t", 2)
		if len(parts) != 2 || parts[0] != "A" || !expected[parts[1]] || actual[parts[1]] {
			return fmt.Errorf("successor mutated or added an unrecorded runtime path: %q", line)
		}
		actual[parts[1]] = true
	}
	if len(actual) != len(expected) {
		return fmt.Errorf("successor added %d paths; proof listed %d", len(actual), len(expected))
	}
	for path := range expected {
		if err := verifySuccessorRegularBlob(root, after, path); err != nil {
			return err
		}
	}
	return nil
}

// Git name-status alone does not differentiate a file from an added symlink
// (120000) or submodule/gitlink (160000). Bind every claimed addition to a
// single regular blob in the exact successor tree.
func verifySuccessorRegularBlob(root, commit, path string) error {
	out, err := exec.Command("git", "-C", root, "ls-tree", "-z", "--full-tree", commit, "--", path).Output() // #nosec G204,G702 -- fixed Git argv, validated successor commit, normalized repository-relative path.
	if err != nil {
		return fmt.Errorf("inspect successor Git tree mode for %s: %w", path, err)
	}
	records := strings.Split(string(out), "\x00")
	if len(records) != 2 || records[1] != "" {
		return fmt.Errorf("successor path %s is not a unique tracked file", path)
	}
	entry := strings.SplitN(records[0], "\t", 2)
	if len(entry) != 2 || entry[1] != path {
		return fmt.Errorf("successor path %s does not resolve to an exact Git entry", path)
	}
	fields := strings.Fields(entry[0])
	if len(fields) != 3 || fields[1] != "blob" || (fields[0] != "100644" && fields[0] != "100755") {
		return fmt.Errorf("successor path %s is not an ordinary Git file blob", path)
	}
	return nil
}

func buildCurrentObligationSet(root string, state CurrentState) (ObligationSet, error) {
	inventory, err := buildSpecInventory(root, state.ProductSpec.CanonicalPath)
	if err != nil {
		return ObligationSet{}, err
	}
	screens, err := loadActiveScreenIDs(root, state.ProductSpec.CanonicalPath)
	if err != nil {
		return ObligationSet{}, err
	}
	productGraph, err := buildProductGraph(inventory, screens)
	if err != nil {
		return ObligationSet{}, err
	}
	capabilities, err := loadActiveCapabilityIDs(root, state.ProductSpec.CanonicalPath)
	if err != nil {
		return ObligationSet{}, err
	}
	requirements, err := loadActiveRequirementIDs(root, state.ProductSpec.CanonicalPath)
	if err != nil {
		return ObligationSet{}, err
	}
	permissions, err := loadActivePermissionIDs(root, state.ProductSpec.CanonicalPath)
	if err != nil {
		return ObligationSet{}, err
	}
	return buildObligationSet(productGraph, capabilities, requirements, screens, permissions)
}

func validateImplementationLedgerShape(ledger ImplementationLedger, state CurrentState) error {
	if ledger.SchemaVersion != 1 {
		return fmt.Errorf("unsupported implementation ledger schema_version %d", ledger.SchemaVersion)
	}
	if ledger.LedgerKind != "verified-runtime-implementation-evidence" {
		return fmt.Errorf("unexpected implementation ledger kind %q", ledger.LedgerKind)
	}
	if ledger.ProductSpecBaseline != state.ProductSpec.BaselineCommit {
		return fmt.Errorf("implementation ledger Product Spec baseline mismatch")
	}
	if len(ledger.Entries) == 0 {
		return fmt.Errorf("implementation ledger must contain at least one verified claim")
	}
	seenCapabilities := map[string]bool{}
	seenWorkUnits := map[string]bool{}
	for i, entry := range ledger.Entries {
		if !capabilityIDPattern.MatchString(entry.Capability) {
			return fmt.Errorf("implementation ledger entry %d has invalid capability %q", i, entry.Capability)
		}
		if strings.TrimSpace(entry.WorkUnit) == "" || strings.TrimSpace(entry.RuntimeBoundary) == "" {
			return fmt.Errorf("implementation ledger entry %d requires work unit and runtime boundary", i)
		}
		if seenCapabilities[entry.Capability] {
			return fmt.Errorf("duplicate implementation capability %s", entry.Capability)
		}
		if seenWorkUnits[entry.WorkUnit] {
			return fmt.Errorf("duplicate implementation work unit %s", entry.WorkUnit)
		}
		seenCapabilities[entry.Capability] = true
		seenWorkUnits[entry.WorkUnit] = true
		for label, path := range map[string]string{"manifest": entry.ManifestPath, "handoff": entry.HandoffPath} {
			normalized, err := normalizeChangedPaths([]string{path})
			if err != nil || len(normalized) != 1 || normalized[0] != path || !strings.HasPrefix(path, "work/lots/") {
				return fmt.Errorf("implementation ledger entry %d has invalid %s path %q", i, label, path)
			}
		}
		if !strings.HasPrefix(entry.RuntimeRoot, "product-runtime/") || !strings.HasSuffix(entry.RuntimeRoot, "/**") {
			return fmt.Errorf("implementation ledger entry %d has invalid runtime root %q", i, entry.RuntimeRoot)
		}
	}
	return nil
}
