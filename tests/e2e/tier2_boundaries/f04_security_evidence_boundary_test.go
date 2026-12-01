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

// setupVerifiedMockSecurityRepo provisions an isolated git repository via harness.SetupMockSecurityRepo
// with source_commit synced to the mock repo HEAD, writes a clean baseline changes file, and verifies
// that security-test-audit passes (exit 0) BEFORE any boundary fault injection is applied.
func setupVerifiedMockSecurityRepo(t *testing.T, ctx context.Context) (string, string) {
	t.Helper()
	mockRoot := harness.SetupMockSecurityRepo(t, true)
	changesPath := filepath.Join(mockRoot, "changes.txt")
	if err := os.WriteFile(changesPath, []byte("engineering/testing/runtime-security-evidence.json\n"), 0644); err != nil {
		t.Fatalf("failed to write baseline changes file: %v", err)
	}
	baseRes := harness.RunCmdrDev(ctx, "security-test-audit", "--root", mockRoot, "--changes-file", changesPath)
	if baseRes.ExitCode != 0 {
		t.Fatalf("pre-mutation baseline security-test-audit failed (exit %d): %s\n%s",
			baseRes.ExitCode, baseRes.Stderr, baseRes.Stdout)
	}
	return mockRoot, changesPath
}

// T2.F4.1: Security test audit fails closed if scope count is 10 instead of 11.
func TestT2_F4_1_SecurityAuditFailsOnTenScopes(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	mockRoot, changesPath := setupVerifiedMockSecurityRepo(t, ctx)
	evidencePath := filepath.Join(mockRoot, "engineering", "testing", "runtime-security-evidence.json")

	data, err := os.ReadFile(evidencePath)
	if err != nil {
		t.Fatalf("failed to read mock evidence: %v", err)
	}

	var doc map[string]interface{}
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatalf("failed to unmarshal evidence: %v", err)
	}

	scopes, ok := doc["scopes"].([]interface{})
	if !ok || len(scopes) < 2 {
		t.Fatalf("unexpected scopes structure in evidence JSON")
	}

	// Truncate by 1 scope
	origLen := len(scopes)
	doc["scopes"] = scopes[:origLen-1]
	mutated, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		t.Fatalf("failed to marshal mutated evidence: %v", err)
	}
	if err := os.WriteFile(evidencePath, mutated, 0644); err != nil {
		t.Fatalf("failed to write mutated evidence: %v", err)
	}

	res := harness.RunCmdrDev(ctx, "security-test-audit", "--root", mockRoot, "--changes-file", changesPath)
	if res.ExitCode == 0 {
		t.Fatalf("T2.F4.1 FAIL: security-test-audit succeeded on %d scopes, expected failure", origLen-1)
	}

	combined := res.Stderr + " " + res.Stdout
	if !strings.Contains(combined, "scope count does not match") {
		t.Fatalf("T2.F4.1 FAIL: expected 'scope count does not match' error, got: %s", combined)
	}
	t.Logf("T2.F4.1 PASS: security test audit strictly fails closed when scope count is %d instead of %d", origLen-1, origLen)
}

// T2.F4.2: Security test audit fails closed if scope count is 12 instead of 11.
func TestT2_F4_2_SecurityAuditFailsOnTwelveScopes(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	mockRoot, changesPath := setupVerifiedMockSecurityRepo(t, ctx)
	evidencePath := filepath.Join(mockRoot, "engineering", "testing", "runtime-security-evidence.json")

	data, err := os.ReadFile(evidencePath)
	if err != nil {
		t.Fatalf("failed to read mock evidence: %v", err)
	}

	var doc map[string]interface{}
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatalf("failed to unmarshal evidence: %v", err)
	}

	scopes, ok := doc["scopes"].([]interface{})
	if !ok || len(scopes) == 0 {
		t.Fatalf("unexpected scopes in evidence JSON")
	}

	// Append an extra synthetic scope
	origLen := len(scopes)
	extraScope := map[string]interface{}{
		"boundary_id":          "product-runtime/extra-unregistered-boundary",
		"implementation_state": "implemented",
	}
	doc["scopes"] = append(scopes, extraScope)

	mutated, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		t.Fatalf("failed to marshal mutated evidence: %v", err)
	}
	if err := os.WriteFile(evidencePath, mutated, 0644); err != nil {
		t.Fatalf("failed to write mutated evidence: %v", err)
	}

	res := harness.RunCmdrDev(ctx, "security-test-audit", "--root", mockRoot, "--changes-file", changesPath)
	if res.ExitCode == 0 {
		t.Fatalf("T2.F4.2 FAIL: security-test-audit succeeded with %d scopes, expected failure", origLen+1)
	}

	combined := res.Stderr + " " + res.Stdout
	if !strings.Contains(combined, "unregistered scope") && !strings.Contains(combined, "scope count does not match") {
		t.Fatalf("T2.F4.2 FAIL: expected unregistered scope or count mismatch error, got: %s", combined)
	}
	t.Logf("T2.F4.2 PASS: security test audit strictly fails closed when scope count is %d instead of %d", origLen+1, origLen)
}

// T2.F4.3: Security test audit detects renamed or mismatched scope key.
func TestT2_F4_3_SecurityAuditDetectsRenamedScopeKey(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	mockRoot, changesPath := setupVerifiedMockSecurityRepo(t, ctx)
	evidencePath := filepath.Join(mockRoot, "engineering", "testing", "runtime-security-evidence.json")

	data, err := os.ReadFile(evidencePath)
	if err != nil {
		t.Fatalf("failed to read mock evidence: %v", err)
	}

	var doc map[string]interface{}
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatalf("failed to unmarshal evidence: %v", err)
	}

	scopes, ok := doc["scopes"].([]interface{})
	if !ok || len(scopes) == 0 {
		t.Fatalf("unexpected scopes structure")
	}

	// Mutate the first scope boundary ID to a mismatched key
	firstScope, ok := scopes[0].(map[string]interface{})
	if !ok {
		t.Fatalf("scope entry is not a map")
	}
	firstScope["boundary_id"] = "product-runtime/mismatched-renamed-key"

	mutated, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		t.Fatalf("failed to marshal mutated evidence: %v", err)
	}
	if err := os.WriteFile(evidencePath, mutated, 0644); err != nil {
		t.Fatalf("failed to write mutated evidence: %v", err)
	}

	res := harness.RunCmdrDev(ctx, "security-test-audit", "--root", mockRoot, "--changes-file", changesPath)
	if res.ExitCode == 0 {
		t.Fatalf("T2.F4.3 FAIL: security-test-audit succeeded despite renamed scope key")
	}

	combined := res.Stderr + " " + res.Stdout
	if !strings.Contains(combined, "references unregistered scope") && !strings.Contains(combined, "mismatched") {
		t.Fatalf("T2.F4.3 FAIL: expected unregistered scope error, got: %s", combined)
	}
	t.Log("T2.F4.3 PASS: security test audit successfully detected renamed or mismatched scope key")
}

// T2.F4.4: Security test audit detects missing test attestation hash / source_commit.
func TestT2_F4_4_SecurityAuditDetectsMissingAttestationHash(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	mockRoot, changesPath := setupVerifiedMockSecurityRepo(t, ctx)
	evidencePath := filepath.Join(mockRoot, "engineering", "testing", "runtime-security-evidence.json")

	data, err := os.ReadFile(evidencePath)
	if err != nil {
		t.Fatalf("failed to read mock evidence: %v", err)
	}

	var doc map[string]interface{}
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatalf("failed to unmarshal evidence: %v", err)
	}

	// Blank out source_commit attestation
	doc["source_commit"] = ""

	mutated, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		t.Fatalf("failed to marshal mutated evidence: %v", err)
	}
	if err := os.WriteFile(evidencePath, mutated, 0644); err != nil {
		t.Fatalf("failed to write mutated evidence: %v", err)
	}

	res := harness.RunCmdrDev(ctx, "security-test-audit", "--root", mockRoot, "--changes-file", changesPath)
	if res.ExitCode == 0 {
		t.Fatalf("T2.F4.4 FAIL: security-test-audit succeeded despite missing attestation hash")
	}

	combined := res.Stderr + " " + res.Stdout
	if !strings.Contains(combined, "source_commit") {
		t.Fatalf("T2.F4.4 FAIL: expected source_commit attestation error, got: %s", combined)
	}
	t.Log("T2.F4.4 PASS: security test audit successfully detected missing source_commit attestation hash")
}

// T2.F4.5: Security test audit rejects corrupted JSON in evidence file.
func TestT2_F4_5_SecurityAuditRejectsCorruptedJSON(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	mockRoot, changesPath := setupVerifiedMockSecurityRepo(t, ctx)
	evidencePath := filepath.Join(mockRoot, "engineering", "testing", "runtime-security-evidence.json")

	// Write syntactically corrupted JSON
	corrupted := []byte(`{ "schema_version": 1, "status": "measured", "scopes": [ { "boundary_id": "truncated... `)
	if err := os.WriteFile(evidencePath, corrupted, 0644); err != nil {
		t.Fatalf("failed to write corrupted JSON: %v", err)
	}

	res := harness.RunCmdrDev(ctx, "security-test-audit", "--root", mockRoot, "--changes-file", changesPath)
	if res.ExitCode == 0 {
		t.Fatalf("T2.F4.5 FAIL: security-test-audit succeeded on corrupted JSON")
	}

	combined := res.Stderr + " " + res.Stdout
	if !strings.Contains(combined, "JSON") && !strings.Contains(combined, "unexpected") && !strings.Contains(combined, "EOF") {
		t.Fatalf("T2.F4.5 FAIL: expected JSON syntax error, got: %s", combined)
	}
	t.Log("T2.F4.5 PASS: security test audit strictly rejects corrupted JSON evidence file")
}

// T2.F4.6: Security evidence equivalence passes on non-watched commits and fails closed on watched runtime mutations.
func TestT2_F4_6_SecurityEvidenceStaleWatchedPathFailsClosed(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	defer cancel()

	mockRoot := harness.CloneIsolatedRepo(t, "f4-stale-watched")
	headRes := harness.RunCmd(ctx, mockRoot, nil, "git", "rev-parse", "HEAD")
	if headRes.ExitCode != 0 {
		t.Fatalf("git rev-parse HEAD failed: %s", headRes.Stderr)
	}
	headSHA := strings.TrimSpace(headRes.Stdout)

	evidencePath := filepath.Join(mockRoot, "engineering", "testing", "runtime-security-evidence.json")
	rawEv, err := os.ReadFile(evidencePath)
	if err != nil {
		t.Fatalf("read evidence: %v", err)
	}
	var evDoc map[string]interface{}
	if err := json.Unmarshal(rawEv, &evDoc); err != nil {
		t.Fatalf("unmarshal evidence: %v", err)
	}
	evDoc["source_commit"] = headSHA
	synced, err := json.MarshalIndent(evDoc, "", "  ")
	if err != nil {
		t.Fatalf("marshal synced evidence: %v", err)
	}
	if err := os.WriteFile(evidencePath, append(synced, '\n'), 0644); err != nil {
		t.Fatalf("write synced evidence: %v", err)
	}
	if res := harness.RunCmd(ctx, mockRoot, nil, "git", "add", "engineering/testing/runtime-security-evidence.json"); res.ExitCode != 0 {
		t.Fatalf("git add synced evidence failed: %s", res.Stderr)
	}
	if res := harness.RunCmd(ctx, mockRoot, nil, "git", "commit", "-m", "sync runtime security evidence to clone HEAD"); res.ExitCode != 0 {
		t.Fatalf("git commit synced evidence failed: %s", res.Stderr)
	}

	type gateReport struct {
		Dimensions map[string]struct {
			Passed bool     `json:"passed"`
			Status string   `json:"status"`
			Errors []string `json:"errors"`
		} `json:"dimensions"`
	}

	// Case A: Commit touching a non-watched file preserves equivalence -> security remains PASS.
	nonWatchedPath := filepath.Join(mockRoot, "engineering", "testing", "non-watched-note.txt")
	if err := os.WriteFile(nonWatchedPath, []byte("non-watched equivalence check\n"), 0644); err != nil {
		t.Fatalf("write non-watched file: %v", err)
	}
	if res := harness.RunCmd(ctx, mockRoot, nil, "git", "add", "engineering/testing/non-watched-note.txt"); res.ExitCode != 0 {
		t.Fatalf("git add non-watched failed: %s", res.Stderr)
	}
	if res := harness.RunCmd(ctx, mockRoot, nil, "git", "commit", "-m", "non-watched update"); res.ExitCode != 0 {
		t.Fatalf("git commit non-watched failed: %s", res.Stderr)
	}

	resA := harness.RunCmdrDev(ctx, "mainline-health-gate", "--root", mockRoot, "--json")
	var repA gateReport
	if err := harness.ParseJSON(resA.Stdout, &repA); err != nil {
		t.Fatalf("parse gateReport A failed: %v\nStdout: %s\nStderr: %s", err, resA.Stdout, resA.Stderr)
	}
	if secA := repA.Dimensions["security"]; !secA.Passed || secA.Status != "PASS" {
		t.Fatalf("T2.F4.6 Case A FAIL: expected security PASS on non-watched commit, got %+v", secA)
	}

	// Case B: Commit touching watched runtime path without refreshing evidence -> security fails closed as stale.
	watchedStub := filepath.Join(mockRoot, "product-runtime", "case-search-workbench", "stub_stale.go")
	if err := os.WriteFile(watchedStub, []byte("package main\n"), 0644); err != nil {
		t.Fatalf("write watched stub: %v", err)
	}
	if res := harness.RunCmd(ctx, mockRoot, nil, "git", "add", "product-runtime/case-search-workbench/stub_stale.go"); res.ExitCode != 0 {
		t.Fatalf("git add watched stub failed: %s", res.Stderr)
	}
	if res := harness.RunCmd(ctx, mockRoot, nil, "git", "commit", "-m", "mutate watched runtime path"); res.ExitCode != 0 {
		t.Fatalf("git commit watched stub failed: %s", res.Stderr)
	}

	resB := harness.RunCmdrDev(ctx, "mainline-health-gate", "--root", mockRoot, "--json")
	var repB gateReport
	if err := harness.ParseJSON(resB.Stdout, &repB); err != nil {
		t.Fatalf("parse gateReport B failed: %v\nStdout: %s\nStderr: %s", err, resB.Stdout, resB.Stderr)
	}
	secB := repB.Dimensions["security"]
	if secB.Passed || secB.Status != "FAIL" {
		t.Fatalf("T2.F4.6 Case B FAIL: expected security FAIL on stale watched path, got %+v", secB)
	}
	joinedErrs := strings.Join(secB.Errors, " | ")
	if !strings.Contains(joinedErrs, "runtime security evidence audit failed") || !strings.Contains(joinedErrs, "stale") {
		t.Fatalf("T2.F4.6 Case B FAIL: expected stale runtime security evidence error, got: %s", joinedErrs)
	}
	for _, dimName := range []string{"git", "traceability", "operational_quality"} {
		if d := repB.Dimensions[dimName]; !d.Passed || d.Status != "PASS" {
			t.Fatalf("T2.F4.6 Case B FAIL: expected %q to remain PASS, got %+v", dimName, d)
		}
	}
	t.Log("T2.F4.6 PASS: non-watched commit preserved security PASS and watched runtime mutation failed closed as stale")
}
