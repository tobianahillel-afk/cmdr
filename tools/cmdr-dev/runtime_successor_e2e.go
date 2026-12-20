package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// validateRuntimeSuccessorReverificationProof verifies that the runtime directory
// at currentHead is cryptographically bound to a valid SchemaVersion 2
// RUNTIME-EVIDENCE-SUCCESSOR.json -> HANDOFF.json ("runtime-tree-reverification")
// for the capability's ledger entry (via resolveRuntimeSuccessorEvidence) AND
// executes fresh `go test -count=1 ./...` and `go vet ./...` on runtimeDir.
func validateRuntimeSuccessorReverificationProof(root, currentHead, runtimeDir, workUnit string) error {
	normalizedHead, err := validateFullCommitID(currentHead)
	if err != nil {
		return fmt.Errorf("invalid current head for successor reverification: %w", err)
	}
	var ledger ImplementationLedger
	if err := decodeStrict(root, implementationLedgerPath, &ledger); err != nil {
		return fmt.Errorf("load implementation ledger: %w", err)
	}
	var graph WorkGraph
	if err := decodeStrict(root, "work/graph.json", &graph); err != nil {
		return fmt.Errorf("load work graph: %w", err)
	}
	wantRoot := filepath.ToSlash(runtimeDir) + "/**"
	var matched *ImplementationLedgerEntry
	for i := range ledger.Entries {
		e := ledger.Entries[i]
		if e.WorkUnit == workUnit && e.RuntimeRoot == wantRoot {
			matched = &ledger.Entries[i]
			break
		}
	}
	if matched == nil {
		return fmt.Errorf("no implementation ledger entry for work unit %s and runtime root %s", workUnit, wantRoot)
	}
	var manifest WorkManifestV2
	if err := decodeStrict(root, matched.ManifestPath, &manifest); err != nil {
		return fmt.Errorf("load original manifest %s: %w", matched.ManifestPath, err)
	}
	var handoff RuntimeImplementationHandoff
	if err := decodeStrict(root, matched.HandoffPath, &handoff); err != nil {
		return fmt.Errorf("load original handoff %s: %w", matched.HandoffPath, err)
	}
	finalHead, err := validateFullCommitID(handoff.FinalValidatedHead)
	if err != nil || finalHead != handoff.FinalValidatedHead {
		return fmt.Errorf("original handoff %s has invalid final_validated_head", matched.HandoffPath)
	}
	resolved, err := resolveRuntimeSuccessorEvidence(root, graph, *matched, manifest, finalHead)
	if err != nil {
		return fmt.Errorf("successor reverification evidence rejected: %w", err)
	}
	if resolved == nil || resolved.reverification == nil {
		return fmt.Errorf("no schema_version=2 runtime-tree-reverification successor handoff registered for %s", workUnit)
	}
	headDigest, err := computeRuntimeRootTreeDigest(root, normalizedHead, filepath.ToSlash(runtimeDir))
	if err != nil {
		return fmt.Errorf("compute current runtime tree digest: %w", err)
	}
	if resolved.runtimeTreeDigest != headDigest {
		return fmt.Errorf("successor reverification digest %s does not match current HEAD %s digest %s", resolved.runtimeTreeDigest, normalizedHead, headDigest)
	}
	dir, err := resolveRepoPath(root, runtimeDir, false)
	if err != nil {
		return err
	}
	for _, args := range [][]string{
		{"test", "-count=1", "./..."},
		{"vet", "./..."},
	} {
		fresh := exec.Command("go", args...) // #nosec G204 -- fixed executable and static go command list.
		fresh.Dir = dir
		fresh.Env = withGoWorkOff(append(os.Environ(), "GOTOOLCHAIN=local"))
		if out, runErr := fresh.CombinedOutput(); runErr != nil {
			return fmt.Errorf("fresh %s validation failed (%s): %w (%s)", runtimeDir, strings.Join(args, " "), runErr, strings.TrimSpace(string(out)))
		}
	}
	return nil
}
