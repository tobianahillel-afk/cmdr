package main

import (
	"encoding/json"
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

	// Copy dataset, markdown, and cross-checked governance artifacts
	for _, rel := range []string{
		certificationObligationsJSONPath,
		certificationMatrixMarkdownPath,
		implementationLedgerPath,
		runtimeSecurityEvidencePath,
		graphPath,
	} {
		copyFileForMatrixTest(t,
			filepath.Join(repoRoot, filepath.FromSlash(rel)),
			filepath.Join(tmp, filepath.FromSlash(rel)),
		)
	}

	// Materialize minimal canonical spec files referenced by the dataset
	raw, err := os.ReadFile(filepath.Join(repoRoot, filepath.FromSlash(certificationObligationsJSONPath)))
	if err != nil {
		t.Fatalf("read dataset: %v", err)
	}
	var doc CertificationObligationsDataset
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("unmarshal dataset: %v", err)
	}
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
	root := certMatrixRepoRoot(t)
	summary, err := runCertificationMatrixAudit(root)
	if err != nil {
		t.Fatalf("expected live certification matrix audit to pass, got: %v", err)
	}
	if summary.Status != "PASS" {
		t.Fatalf("expected status PASS, got %s", summary.Status)
	}
	if summary.EngagedCapabilities != 35 {
		t.Fatalf("expected 35 engaged capabilities, got %d", summary.EngagedCapabilities)
	}
	if summary.EngagedObligations != 324 {
		t.Fatalf("expected 324 engaged obligations, got %d", summary.EngagedObligations)
	}
	if summary.BoundedPrepCapabilities != 2 || summary.BoundedPrepObligations != 17 {
		t.Fatalf("expected 2 bounded preps / 17 obligations, got %d / %d", summary.BoundedPrepCapabilities, summary.BoundedPrepObligations)
	}
	if summary.VerifiedSpecPaths < 37 {
		t.Fatalf("expected at least 37 verified canonical spec files, got %d", summary.VerifiedSpecPaths)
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
			doc.EngagedSummary.StrictCompletenessPercent = 70.9949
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
			doc.ProductProgress.WorkGraphAcceptedUnits = 245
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
		// Mutating OBL-INV-104-06 status ABSENT -> COMPLETE in Markdown must fail closed!
		tmp := mutateMD(t, func(s string) string {
			return strings.Replace(s, "| `OBL-INV-104-06` | `CAP-INV-104` | `cmdr-product-spec/07-investigate/modules/cases-and-evidence/capabilities/entity-and-relationship-management.md#§10,§12,§16,§25` | Versioned Case-scoped Entity annotations & Entity Pivot Query draft generation (IDs/aliases/time range to Event Search) | `ABSENT` |",
				"| `OBL-INV-104-06` | `CAP-INV-104` | `cmdr-product-spec/07-investigate/modules/cases-and-evidence/capabilities/entity-and-relationship-management.md#§10,§12,§16,§25` | Versioned Case-scoped Entity annotations & Entity Pivot Query draft generation (IDs/aliases/time range to Event Search) | `COMPLETE` |", 1)
		})
		if _, err := runCertificationMatrixAudit(tmp); err == nil || !strings.Contains(err.Error(), "atomic obligation row") {
			t.Fatalf("expected tampered Markdown obligation status rejection, got: %v", err)
		}

		// Mutating CAP-INV-104 verdict PARTIAL_BOUNDED -> VERIFIED_BOUNDED in Markdown dashboard must fail closed!
		tmp2 := mutateMD(t, func(s string) string {
			return strings.Replace(s, "| `OBL-INV-104-06`, `OBL-INV-104-07` | `PARTIAL_BOUNDED` |", "| `OBL-INV-104-06`, `OBL-INV-104-07` | `VERIFIED_BOUNDED` |", 1)
		})
		if _, err := runCertificationMatrixAudit(tmp2); err == nil || !strings.Contains(err.Error(), "capability dashboard row") {
			t.Fatalf("expected tampered Markdown capability dashboard rejection, got: %v", err)
		}

		// Mutating actionable column of TOTAL ENGAGED row in Markdown must fail closed!
		tmp3 := mutateMD(t, func(s string) string {
			return strings.Replace(s, "**230/262 (87.79%)**", "**262/262 (99.99%)**", 1)
		})
		if _, err := runCertificationMatrixAudit(tmp3); err == nil || !strings.Contains(err.Error(), "total engaged summary row") {
			t.Fatalf("expected tampered Markdown total row rejection, got: %v", err)
		}
	})
}
