package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func certMatrixRepoRoot(t *testing.T) string {
	t.Helper()
	root, err := resolveRoot("../..")
	if err != nil {
		t.Fatalf("resolve repo root: %v", err)
	}
	return root
}

func copyFileForMatrixTest(t *testing.T, src, dst string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(dst), 0o750); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(dst), err)
	}
	b, err := os.ReadFile(src)
	if err != nil {
		t.Fatalf("read %s: %v", src, err)
	}
	if err := os.WriteFile(dst, b, 0o600); err != nil {
		t.Fatalf("write %s: %v", dst, err)
	}
}

func stageCertificationMatrixFixture(t *testing.T) string {
	t.Helper()
	repoRoot := certMatrixRepoRoot(t)
	tmp := t.TempDir()

	// Copy only certification matrix dataset & markdown (do NOT couple unit tests to live
	// mutable ledger.json / runtime-security-evidence.json / work/graph.json, which E2E
	// single-dimension fault tests mutate independently while expecting code unit tests to stay PASS).
	for _, rel := range []string{
		certificationObligationsJSONPath,
		certificationMatrixMarkdownPath,
	} {
		copyFileForMatrixTest(t,
			filepath.Join(repoRoot, filepath.FromSlash(rel)),
			filepath.Join(tmp, filepath.FromSlash(rel)),
		)
	}

	raw, err := os.ReadFile(filepath.Join(repoRoot, filepath.FromSlash(certificationObligationsJSONPath)))
	if err != nil {
		t.Fatalf("read dataset: %v", err)
	}
	var doc CertificationObligationsDataset
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("unmarshal dataset: %v", err)
	}

	writeJSON := func(rel string, v any) {
		dst := filepath.Join(tmp, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(dst), 0o750); err != nil {
			t.Fatalf("mkdir %s: %v", dst, err)
		}
		b, err := json.MarshalIndent(v, "", "  ")
		if err != nil {
			t.Fatalf("marshal %s: %v", rel, err)
		}
		if err := os.WriteFile(dst, append(b, '\n'), 0o600); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
	}

	// Synthesize isolated fixture ledger.json matching the dataset's ledgered capabilities
	var ledgerEntries []ImplementationLedgerEntry
	for _, row := range doc.CapabilityDashboard {
		if row.Ledgered {
			ledgerEntries = append(ledgerEntries, ImplementationLedgerEntry{
				Capability:      row.Capability,
				WorkUnit:        "U-" + row.Capability,
				ManifestPath:    "work/lots/U-" + row.Capability + "/manifest.json",
				HandoffPath:     "work/lots/U-" + row.Capability + "/HANDOFF.json",
				RuntimeBoundary: "fixture-boundary",
				RuntimeRoot:     "product-runtime/fixture/**",
			})
		}
	}
	writeJSON(implementationLedgerPath, ImplementationLedger{
		SchemaVersion:       1,
		LedgerKind:          "verified-runtime-implementation-evidence",
		ProductSpecBaseline: doc.ProductSpecBaseline,
		Entries:             ledgerEntries,
	})

	// Synthesize isolated fixture runtime-security-evidence.json matching dataset coverage
	cov := doc.ProductProgress.GlobalRuntimeCoveragePercent
	writeJSON(runtimeSecurityEvidencePath, RuntimeSecurityEvidence{
		SchemaVersion:         1,
		Status:                "measured",
		Reason:                "isolated fixture evidence",
		SourceCommit:          doc.ReconciledMainCommit,
		GlobalCoveragePercent: &cov,
	})

	// Synthesize isolated fixture work/graph.json matching dataset total/accepted unit counts
	nodes := make([]WorkNode, 0, doc.ProductProgress.WorkGraphTotalUnits)
	for i := 0; i < doc.ProductProgress.WorkGraphTotalUnits; i++ {
		status := "IN_PROGRESS"
		if i < doc.ProductProgress.WorkGraphAcceptedUnits {
			status = "ACCEPTED"
		}
		nodes = append(nodes, WorkNode{
			ID:     fmt.Sprintf("NODE-%03d", i+1),
			Title:  "Fixture Node",
			Type:   "task",
			Status: status,
		})
	}
	writeJSON(graphPath, WorkGraph{
		SchemaVersion: 1,
		GraphKind:     "engineering-work-graph",
		Nodes:         nodes,
	})

	// Materialize minimal canonical spec files referenced by the dataset
	seen := map[string]bool{}
	for _, r := range append(append([]CertificationObligationRow{}, doc.EngagedObligations...), doc.BoundedPreparations...) {
		if seen[r.SpecPath] {
			continue
		}
		seen[r.SpecPath] = true
		target := filepath.Join(tmp, filepath.FromSlash(r.SpecPath))
		if err := os.MkdirAll(filepath.Dir(target), 0o750); err != nil {
			t.Fatalf("mkdir spec: %v", err)
		}
		if err := os.WriteFile(target, []byte("# spec\n"), 0o600); err != nil {
			t.Fatalf("write spec: %v", err)
		}
	}
	// Create a non-spec file inside repo root to test traversal escape rejection
	if err := os.WriteFile(filepath.Join(tmp, "README.md"), []byte("# readme\n"), 0o600); err != nil {
		t.Fatalf("write README: %v", err)
	}
	return tmp
}

func TestCertificationMatrixAudit_LiveRepositoryPasses(t *testing.T) {
	// Verify full cross-file audit against the self-contained fixture (keeps code unit tests
	// decoupled from live ledger.json / runtime-security-evidence.json during E2E fault injection),
	// AND verify live dataset + Markdown + canonical spec paths directly on disk.
	tmp := stageCertificationMatrixFixture(t)
	summary, err := runCertificationMatrixAudit(tmp)
	if err != nil {
		t.Fatalf("expected staged full certification matrix audit to pass, got: %v", err)
	}
	if summary.Status != "PASS" {
		t.Fatalf("expected status PASS, got %s", summary.Status)
	}
	if summary.EngagedCapabilities != 35 || summary.EngagedObligations != 324 {
		t.Fatalf("expected 35 CAPs / 324 obligations, got %d / %d", summary.EngagedCapabilities, summary.EngagedObligations)
	}
	if summary.BoundedPrepCapabilities != 2 || summary.BoundedPrepObligations != 17 {
		t.Fatalf("expected 2 bounded preps / 17 obligations, got %d / %d", summary.BoundedPrepCapabilities, summary.BoundedPrepObligations)
	}
	if summary.VerifiedSpecPaths < 37 {
		t.Fatalf("expected at least 37 verified canonical spec files, got %d", summary.VerifiedSpecPaths)
	}

	// Verify live repository dataset, Markdown parity, and canonical spec paths exist on disk
	root := certMatrixRepoRoot(t)
	liveSummary, err := runCertificationMatrixAuditWithOptions(root, certificationMatrixAuditOptions{
		checkLedger:           false,
		checkSecurityEvidence: false,
		checkWorkGraph:        false,
	})
	if err != nil {
		t.Fatalf("expected live repository certification matrix + canonical spec audit to pass, got: %v", err)
	}
	if liveSummary.Status != "PASS" || liveSummary.VerifiedSpecPaths < 37 {
		t.Fatalf("unexpected live summary: %+v", liveSummary)
	}
}

func TestCertificationMatrixAudit_TamperRejection(t *testing.T) {
	mutateJSON := func(t *testing.T, fn func(*CertificationObligationsDataset)) string {
		t.Helper()
		tmp := stageCertificationMatrixFixture(t)
		p := filepath.Join(tmp, filepath.FromSlash(certificationObligationsJSONPath))
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatalf("read json: %v", err)
		}
		var doc CertificationObligationsDataset
		if err := json.Unmarshal(b, &doc); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		fn(&doc)
		out, err := json.MarshalIndent(doc, "", "  ")
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		if err := os.WriteFile(p, append(out, '\n'), 0o600); err != nil {
			t.Fatalf("write json: %v", err)
		}
		return tmp
	}

	mutateMD := func(t *testing.T, fn func(string) string) string {
		t.Helper()
		tmp := stageCertificationMatrixFixture(t)
		mp := filepath.Join(tmp, filepath.FromSlash(certificationMatrixMarkdownPath))
		b, err := os.ReadFile(mp)
		if err != nil {
			t.Fatalf("read md: %v", err)
		}
		orig := string(b)
		mutated := fn(orig)
		if mutated == orig {
			t.Fatalf("test setup error: mutateMD produced no change")
		}
		if err := os.WriteFile(mp, []byte(mutated), 0o600); err != nil {
			t.Fatalf("write md: %v", err)
		}
		return tmp
	}

	t.Run("rejects_dropping_external_blocked_from_strict_denominator", func(t *testing.T) {
		tmp := mutateJSON(t, func(doc *CertificationObligationsDataset) {
			doc.CapabilityDashboard[0].StrictCompletenessPercent = doc.CapabilityDashboard[0].ActionableCompletenessPercent
		})
		if _, err := runCertificationMatrixAudit(tmp); err == nil || !strings.Contains(err.Error(), "strict_completeness_percent") {
			t.Fatalf("expected strict_completeness_percent failure, got: %v", err)
		}
	})

	t.Run("rejects_unrounded_float_tolerance_p3_1", func(t *testing.T) {
		tmp := mutateJSON(t, func(doc *CertificationObligationsDataset) {
			doc.EngagedSummary.StrictCompletenessPercent += 0.0049
		})
		if _, err := runCertificationMatrixAudit(tmp); err == nil || !strings.Contains(err.Error(), "strict_completeness_percent") {
			t.Fatalf("expected strict 2-decimal precision rejection, got: %v", err)
		}
	})

	t.Run("rejects_duplicate_obligation_id", func(t *testing.T) {
		tmp := mutateJSON(t, func(doc *CertificationObligationsDataset) {
			doc.EngagedObligations[1].ID = doc.EngagedObligations[0].ID
		})
		if _, err := runCertificationMatrixAudit(tmp); err == nil || !strings.Contains(err.Error(), "duplicate obligation id") {
			t.Fatalf("expected duplicate obligation id failure, got: %v", err)
		}
	})

	t.Run("rejects_nonexistent_spec_path_regression", func(t *testing.T) {
		tmp := mutateJSON(t, func(doc *CertificationObligationsDataset) {
			doc.EngagedObligations[0].SpecPath = "cmdr-product-spec/07-investigate/modules/nonexistent-dir/event-search.md"
			doc.EngagedObligations[0].SpecRef = doc.EngagedObligations[0].SpecPath + "#§1"
		})
		if _, err := runCertificationMatrixAudit(tmp); err == nil || !strings.Contains(err.Error(), "non-existent canonical spec file") {
			t.Fatalf("expected non-existent canonical spec file failure, got: %v", err)
		}
	})

	t.Run("rejects_spec_path_dotdot_traversal_escape_p2_1", func(t *testing.T) {
		tmp := mutateJSON(t, func(doc *CertificationObligationsDataset) {
			doc.EngagedObligations[0].SpecPath = "cmdr-product-spec/../README.md"
			doc.EngagedObligations[0].SpecRef = "cmdr-product-spec/../README.md#§1"
		})
		if _, err := runCertificationMatrixAudit(tmp); err == nil || !strings.Contains(err.Error(), "clean canonical path") {
			t.Fatalf("expected spec_path traversal rejection, got: %v", err)
		}
	})

	t.Run("rejects_whitespace_padded_cap_inv_112_smuggling_p2_1", func(t *testing.T) {
		tmp := mutateJSON(t, func(doc *CertificationObligationsDataset) {
			smuggled := doc.BoundedPreparations[0]
			smuggled.Cap = " CAP-INV-112 "
			doc.EngagedObligations = append(doc.EngagedObligations, smuggled)
			doc.BoundedPreparations = doc.BoundedPreparations[1:]
		})
		if _, err := runCertificationMatrixAudit(tmp); err == nil || !strings.Contains(err.Error(), "invalid cap") {
			t.Fatalf("expected whitespace-padded cap rejection, got: %v", err)
		}
	})

	t.Run("rejects_inflating_bounded_prep_into_engaged", func(t *testing.T) {
		tmp := mutateJSON(t, func(doc *CertificationObligationsDataset) {
			doc.EngagedObligations = append(doc.EngagedObligations, doc.BoundedPreparations[0])
			doc.BoundedPreparations = doc.BoundedPreparations[1:]
		})
		if _, err := runCertificationMatrixAudit(tmp); err == nil || !strings.Contains(err.Error(), "must not be counted inside engaged_obligations") {
			t.Fatalf("expected bounded prep inflation rejection, got: %v", err)
		}
	})

	t.Run("rejects_tampered_engaged_actionable_pct_and_extra_verdict_p1_1", func(t *testing.T) {
		tmp := mutateJSON(t, func(doc *CertificationObligationsDataset) {
			doc.EngagedSummary.ActionableCompletenessPercent = 99.99
		})
		if _, err := runCertificationMatrixAudit(tmp); err == nil || !strings.Contains(err.Error(), "actionable_completeness_percent") {
			t.Fatalf("expected engaged actionable pct rejection, got: %v", err)
		}

		tmp2 := mutateJSON(t, func(doc *CertificationObligationsDataset) {
			doc.EngagedSummary.Verdicts["FULLY_VERIFIED_UNBOUNDED"] = 35
		})
		if _, err := runCertificationMatrixAudit(tmp2); err == nil || !strings.Contains(err.Error(), "verdicts map has") {
			t.Fatalf("expected extra verdict key rejection, got: %v", err)
		}
	})

	t.Run("rejects_tampered_domain_actionable_and_duplicate_domain_p1_1", func(t *testing.T) {
		tmp := mutateJSON(t, func(doc *CertificationObligationsDataset) {
			doc.Domains[0].ActionableCompletenessPercent = 99.50
		})
		if _, err := runCertificationMatrixAudit(tmp); err == nil || !strings.Contains(err.Error(), "actionable_completeness_percent") {
			t.Fatalf("expected domain actionable pct rejection, got: %v", err)
		}

		tmp2 := mutateJSON(t, func(doc *CertificationObligationsDataset) {
			doc.Domains[1] = doc.Domains[0]
		})
		if _, err := runCertificationMatrixAudit(tmp2); err == nil || !strings.Contains(err.Error(), "duplicate domain rollup") {
			t.Fatalf("expected duplicate domain rejection, got: %v", err)
		}
	})

	t.Run("rejects_unknown_cap_verdict_and_forged_gap_ids_p1_1", func(t *testing.T) {
		tmp := mutateJSON(t, func(doc *CertificationObligationsDataset) {
			doc.CapabilityDashboard[0].Verdict = "FULLY_VERIFIED_UNBOUNDED"
		})
		if _, err := runCertificationMatrixAudit(tmp); err == nil || !strings.Contains(err.Error(), "invalid verdict") {
			t.Fatalf("expected invalid verdict rejection, got: %v", err)
		}

		tmp2 := mutateJSON(t, func(doc *CertificationObligationsDataset) {
			doc.CapabilityDashboard[0].ResidualNonExternalGaps = []string{"OBL-STD-001-01"}
		})
		if _, err := runCertificationMatrixAudit(tmp2); err == nil || !strings.Contains(err.Error(), "residual_non_external_gaps") {
			t.Fatalf("expected forged gap id rejection, got: %v", err)
		}
	})

	t.Run("rejects_tampered_bounded_prep_summary_and_dup_prep_dashboard_p1_1", func(t *testing.T) {
		tmp := mutateJSON(t, func(doc *CertificationObligationsDataset) {
			doc.BoundedPreparationsSummary.StrictCompletenessPercent = 99.00
		})
		if _, err := runCertificationMatrixAudit(tmp); err == nil || !strings.Contains(err.Error(), "bounded_preparations_summary strict_completeness_percent") {
			t.Fatalf("expected prep summary strict pct rejection, got: %v", err)
		}

		tmp2 := mutateJSON(t, func(doc *CertificationObligationsDataset) {
			doc.BoundedPreparationsDashboard[1] = doc.BoundedPreparationsDashboard[0]
		})
		if _, err := runCertificationMatrixAudit(tmp2); err == nil || !strings.Contains(err.Error(), "duplicate capability") {
			t.Fatalf("expected duplicate prep dashboard rejection, got: %v", err)
		}
	})

	t.Run("rejects_tampered_product_progress_counters_p1_1", func(t *testing.T) {
		tmp := mutateJSON(t, func(doc *CertificationObligationsDataset) {
			doc.ProductProgress.CapabilitiesFullyVerifiedUnbounded = 1
		})
		if _, err := runCertificationMatrixAudit(tmp); err == nil || !strings.Contains(err.Error(), "capabilities_fully_verified_unbounded") {
			t.Fatalf("expected unbounded counter rejection, got: %v", err)
		}

		tmp2 := mutateJSON(t, func(doc *CertificationObligationsDataset) {
			doc.ProductProgress.WorkGraphAcceptedUnits += 1
		})
		if _, err := runCertificationMatrixAudit(tmp2); err == nil || !strings.Contains(err.Error(), "work_graph_accepted_units") {
			t.Fatalf("expected work_graph_accepted_units rejection, got: %v", err)
		}

		tmp3 := mutateJSON(t, func(doc *CertificationObligationsDataset) {
			doc.ProductProgress.GlobalRuntimeCoveragePercent = 99.50
		})
		if _, err := runCertificationMatrixAudit(tmp3); err == nil || !strings.Contains(err.Error(), "global_runtime_coverage_percent") {
			t.Fatalf("expected global_runtime_coverage_percent rejection, got: %v", err)
		}
	})

	t.Run("rejects_forbidden_overclaim_variants_in_markdown_p1_2", func(t *testing.T) {
		for _, forbidden := range []string{"100.0%", "100.00%", "100%", "WCAG 2.2 AA Certified", "search-and-hunting"} {
			tmp := mutateMD(t, func(s string) string {
				return s + "\nFake claim: " + forbidden + "\n"
			})
			if _, err := runCertificationMatrixAudit(tmp); err == nil || !strings.Contains(err.Error(), "forbidden overclaim") {
				t.Fatalf("expected forbidden overclaim rejection for %q, got: %v", forbidden, err)
			}
		}
	})

	t.Run("rejects_tampered_markdown_obligation_status_and_dashboard_row_p1_2", func(t *testing.T) {
		// Read current staged dataset so tamper assertions adapt cleanly as capabilities progress while remaining strict.
		baseTmp := stageCertificationMatrixFixture(t)
		rawJSON, err := os.ReadFile(filepath.Join(baseTmp, filepath.FromSlash(certificationObligationsJSONPath)))
		if err != nil {
			t.Fatalf("read staged dataset: %v", err)
		}
		var doc CertificationObligationsDataset
		if err := json.Unmarshal(rawJSON, &doc); err != nil {
			t.Fatalf("unmarshal staged dataset: %v", err)
		}

		// Mutating OBL-INV-104-06 status in Markdown must fail closed!
		var obl10406 CertificationObligationRow
		for _, ob := range doc.EngagedObligations {
			if ob.ID == "OBL-INV-104-06" {
				obl10406 = ob
				break
			}
		}
		flippedStatus := "COMPLETE"
		if obl10406.Status == "COMPLETE" {
			flippedStatus = "PARTIAL"
		}
		oldOblPrefix := fmt.Sprintf("| `%s` | `%s` | `%s` | %s | `%s` |", obl10406.ID, obl10406.Cap, obl10406.SpecRef, obl10406.Summary, obl10406.Status)
		newOblPrefix := fmt.Sprintf("| `%s` | `%s` | `%s` | %s | `%s` |", obl10406.ID, obl10406.Cap, obl10406.SpecRef, obl10406.Summary, flippedStatus)
		tmp := mutateMD(t, func(s string) string {
			return strings.Replace(s, oldOblPrefix, newOblPrefix, 1)
		})
		if _, err := runCertificationMatrixAudit(tmp); err == nil || !strings.Contains(err.Error(), "atomic obligation row") {
			t.Fatalf("expected tampered Markdown obligation status rejection, got: %v", err)
		}

		// Mutating CAP-INV-104 verdict in Markdown dashboard must fail closed!
		var cap104 CertificationCapabilityRow
		for _, row := range doc.CapabilityDashboard {
			if row.Capability == "CAP-INV-104" {
				cap104 = row
				break
			}
		}
		flippedVerdict := "VERIFIED_BOUNDED"
		if cap104.Verdict == "VERIFIED_BOUNDED" {
			flippedVerdict = "PARTIAL_BOUNDED"
		}
		oldDashFrag := fmt.Sprintf("| `%s` | %s |", cap104.Verdict, cap104.NextAction)
		newDashFrag := fmt.Sprintf("| `%s` | %s |", flippedVerdict, cap104.NextAction)
		tmp2 := mutateMD(t, func(s string) string {
			return strings.Replace(s, oldDashFrag, newDashFrag, 1)
		})
		if _, err := runCertificationMatrixAudit(tmp2); err == nil || !strings.Contains(err.Error(), "capability dashboard row") {
			t.Fatalf("expected tampered Markdown capability dashboard rejection, got: %v", err)
		}

		// Mutating actionable column of TOTAL ENGAGED row in Markdown must fail closed!
		es := doc.EngagedSummary
		oldTotal := fmt.Sprintf("**%d/%d (%.2f%%)**", es.Complete, es.ActionableObligations, es.ActionableCompletenessPercent)
		if es.ActionableObligations > 0 && es.Complete == es.ActionableObligations {
			oldTotal = fmt.Sprintf("**%d/%d (all actionable)**", es.Complete, es.ActionableObligations)
		}
		tmp3 := mutateMD(t, func(s string) string {
			return strings.Replace(s, oldTotal, "**999/999 (99.99%)**", 1)
		})
		if _, err := runCertificationMatrixAudit(tmp3); err == nil || !strings.Contains(err.Error(), "total engaged summary row") {
			t.Fatalf("expected tampered Markdown total row rejection, got: %v", err)
		}
	})

	t.Run("traceability_mode_isolates_security_dimension_while_full_cli_fails_closed", func(t *testing.T) {
		tmp := stageCertificationMatrixFixture(t)
		evPath := filepath.Join(tmp, filepath.FromSlash(runtimeSecurityEvidencePath))
		if err := os.WriteFile(evPath, []byte("{corrupt json\n"), 0o600); err != nil {
			t.Fatalf("corrupt security evidence: %v", err)
		}
		if _, err := runCertificationMatrixAudit(tmp); err == nil || !strings.Contains(err.Error(), "runtime security evidence") {
			t.Fatalf("expected full CLI audit to fail closed on corrupt runtime-security-evidence.json, got: %v", err)
		}
		traceSummary, err := runCertificationMatrixAuditForTraceability(tmp)
		if err != nil || traceSummary.Status != "PASS" {
			t.Fatalf("expected traceability-scoped audit to remain isolated from security-owned evidence, got summary=%+v err=%v", traceSummary, err)
		}
	})
}
