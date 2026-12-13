package main

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
)

// Approved one-time toolchain transitions for Go 1.26.10 stdlib security fix.
// Identity is derived from immutable old/new Git blob hashes, not the branch
// name or a runtime assertion from the caller. Future toolchain changes must
// be reviewed separately.
var approvedGo12610ModuleBlobs = map[string]struct {
	before, after string
}{
	"product-runtime/event-inspection": {
		"a2b90dca906b971f167a9108b6436bf9580a82e7",
		"9f45d10c3e854581bb835f326a8d3a5572dcea1f",
	},
	"product-runtime/event-search": {
		"aa7adaad1e3d7b57fcc698c842fb965a23c30068",
		"c954ca9b250acb749cda2f3bd6d98983777bd136",
	},
	"product-runtime/hunt-management": {
		"e05aba665edb6051273695bae4f5464f40f93559",
		"29d4f0aa7b40cd0c0e859f70e4d04a2d777a4e31",
	},
	"product-runtime/saved-query-assets": {
		"6c1ebc18e40d413a998916d42194cc0230d33a1a",
		"ac9ab9259a841ce23b1e9fa230341f6bd7c8f104",
	},
	"product-runtime/case-queue": {
		"fc6e5cd9f9be05481cb3774e87b2fb111db168ff",
		"ac66e292a7863ff0b93aeea3b979a5f608320966",
	},
	"product-runtime/context-envelope": {
		"dee4dd95ad9fb62dff955c9254176f180b0bfca2",
		"034cf1e675188c653a1449cbaa01006886a1ec8a",
	},
	"product-runtime/studio-catalog": {
		"b7cea1f8ba4aabe940a965a236c0cd4425c64186",
		"b7cea1f8ba4aabe940a965a236c0cd4425c64186",
	},
}

var approvedGo12611ModuleBlobs = map[string]string{
	"product-runtime/event-inspection":   "56ab34efca2a09e52dcb881db78f504bc10e8288",
	"product-runtime/event-search":       "280e4e93c2a319030a52d35918ead2561162cbca",
	"product-runtime/hunt-management":    "36c31527df75d7b0812fc6dd49270a7267a2cda5",
	"product-runtime/saved-query-assets": "36429424e4cd06c36b55bfd88abfdfe2dd8e19c5",
	"product-runtime/case-queue":         "75b6ae41fa5464051c41e87b7543ce17e5a05f4e",
	"product-runtime/context-envelope":   "a2821cd0b59d7ccda5071273ad8d9067c9a0e005",
	"product-runtime/studio-catalog":     "f2f3db5e9ff54ceaa45f7d3441dbcab4ee0b8de0",
}

// Approved one-time toolchain transitions for Go 1.26.12 stdlib security fix
// (GO-2026-7052 / CVE-2026-97047). Pinned by exact Git blob SHA-1.
var approvedGo12612ModuleBlobs = map[string]string{
	"product-runtime/event-inspection":   "9104742385f48c38ff903c589071eaf45ec0cb53",
	"product-runtime/event-search":       "40fbf6b9196f950c508c85bf18582aa66d01efde",
	"product-runtime/hunt-management":    "2ba65af0ea36b59164a608270452bca60e2ce237",
	"product-runtime/saved-query-assets": "7392be13a7ada8586f66d1b2b5f75810c52fcb84",
	"product-runtime/case-queue":         "11d987363a6f9a6d712d744183d63a20889d36b1",
	"product-runtime/context-envelope":   "b5add9402cbb87b72fb3dc46c21f683eb1a4b77f",
	"product-runtime/studio-catalog":     "64f7f9eded6047aa27b52b9a2ff6f8befcd96670",
}

// checkPinnedGoToolchainDelta returns true ONLY for byte-identical historical
// sources. A false,nil result means exactly one reviewed go.mod file changed
// and requires a fresh execution proof; all other changes fail closed.
func checkPinnedGoToolchainDelta(root, evidenceHead, currentHead, runtimeDir string) (bool, error) {
	blobs, approved := approvedGo12610ModuleBlobs[runtimeDir]
	if !approved {
		return false, fmt.Errorf("unregistered Go toolchain evidence scope")
	}
	evidenceHead, err := validateFullCommitID(evidenceHead)
	if err != nil {
		return false, fmt.Errorf("invalid historical toolchain evidence: %w", err)
	}
	currentHead, err = validateFullCommitID(currentHead)
	if err != nil {
		return false, fmt.Errorf("invalid current toolchain revision: %w", err)
	}
	if err := ensureGitAncestor(root, evidenceHead, currentHead); err != nil {
		return false, fmt.Errorf("toolchain evidence ancestry: %w", err)
	}
	diff := exec.Command("git", "-C", root, "diff", "--name-only", evidenceHead, currentHead, "--", runtimeDir) // #nosec G204,G702 -- full validated SHA and fixed registered path.
	out, err := diff.Output()
	if err != nil {
		return false, fmt.Errorf("failed to inspect verified runtime source delta: %w", err)
	}
	deltas := strings.Fields(strings.TrimSpace(string(out)))
	if len(deltas) == 0 {
		return true, nil
	}
	expected := runtimeDir + "/go.mod"
	hasExpected := false
	for _, d := range deltas {
		if d == expected {
			hasExpected = true
			continue
		}
		if (runtimeDir == eventSearchRuntimeDirectory ||
			runtimeDir == caseQueueSecurityRuntimeRoot ||
			runtimeDir == pilotSecurityRuntimeRoot) && d == runtimeDir+"/cmd/perf-probe/main_test.go" {
			continue
		}
		return false, fmt.Errorf("verified runtime contains unreviewed executable or module changes; full runtime review required")
	}
	if !hasExpected {
		return false, fmt.Errorf("verified runtime delta missing expected module configuration")
	}
	cmdBefore := exec.Command("git", "-C", root, "rev-parse", "--verify", evidenceHead+":"+expected) // #nosec G204,G702 -- validated SHA and fixed registered module path.
	foundBefore, err := cmdBefore.Output()
	trimmedBefore := strings.TrimSpace(string(foundBefore))
	isOriginalBefore := err == nil && trimmedBefore == blobs.before
	isGo12611Before := err == nil && trimmedBefore == approvedGo12611ModuleBlobs[runtimeDir]
	if !isOriginalBefore && !isGo12611Before {
		return false, fmt.Errorf("runtime compiler declaration does not match byte-reviewed historical Go source")
	}

	cmdAfter := exec.Command("git", "-C", root, "rev-parse", "--verify", currentHead+":"+expected) // #nosec G204,G702 -- validated SHA and fixed registered module path.
	foundAfter, err := cmdAfter.Output()
	trimmedAfter := strings.TrimSpace(string(foundAfter))
	validAfter := false
	if err == nil {
		switch {
		case isGo12611Before:
			validAfter = trimmedAfter == approvedGo12612ModuleBlobs[runtimeDir]
		case isOriginalBefore:
			validAfter = trimmedAfter == blobs.after ||
				trimmedAfter == approvedGo12611ModuleBlobs[runtimeDir] ||
				trimmedAfter == approvedGo12612ModuleBlobs[runtimeDir]
		}
	}
	if !validAfter {
		return false, fmt.Errorf("runtime compiler declaration does not match byte-reviewed Go 1.26.10, 1.26.11, or 1.26.12 security transition")
	}
	return false, nil
}

func reverifyPinnedGoToolchainTransition(root, evidenceHead, currentHead, runtimeDir string) (bool, error) {
	unchanged, err := checkPinnedGoToolchainDelta(root, evidenceHead, currentHead, runtimeDir)
	if err != nil || unchanged {
		return unchanged, err
	}
	// Mandatory global CHK-SCA-GO is separately evaluated. This fresh module
	// proof supplements it; neither historical E2E nor SCA is waived.
	dir, err := resolveRepoPath(root, runtimeDir, false)
	if err != nil {
		return false, err
	}
	for _, args := range [][]string{
		{"test", "-count=1", "./..."},
		{"vet", "./..."},
	} {
		cmd := exec.Command("go", args...) // #nosec G204 -- fixed executable and literal argument alternatives.
		cmd.Dir = dir
		cmd.Env = withGoWorkOff(append(os.Environ(), "GOTOOLCHAIN=local"))
		if _, err := cmd.CombinedOutput(); err != nil {
			return false, fmt.Errorf("patched Go runtime failed fresh full module validation: %w", err)
		}
	}
	return false, nil // Do not assert that original VERIFIED source is unchanged.
}
