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

	// Copy dataset & markdown
	copyFileForMatrixTest(t,
		filepath.Join(repoRoot, filepath.FromSlash(certificationObligationsJSONPath)),
		filepath.Join(tmp, filepath.FromSlash(certificationObligationsJSONPath)),
	)
	copyFileForMatrixTest(t,
		filepath.Join(repoRoot, filepath.FromSlash(certificationMatrixMarkdownPath)),
		filepath.Join(tmp, filepath.FromSlash(certificationMatrixMarkdownPath)),
	)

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

	t.Run("rejects_dropping_external_blocked_from_strict_denominator", func(t *testing.T) {
		tmp := mutateJSON(t, func(doc *CertificationObligationsDataset) {
			doc.CapabilityDashboard[0].StrictCompletenessPercent = doc.CapabilityDashboard[0].ActionableCompletenessPercent
		})
		if _, err := runCertificationMatrixAudit(tmp); err == nil || !strings.Contains(err.Error(), "strict_completeness_percent") {
			t.Fatalf("expected strict_completeness_percent failure, got: %v", err)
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
			doc.EngagedObligations[0].SpecPath = "cmdr-product-spec/07-investigate/modules/search-and-hunting/capabilities/event-search.md"
			doc.EngagedObligations[0].SpecRef = doc.EngagedObligations[0].SpecPath + "#§1"
		})
		if _, err := runCertificationMatrixAudit(tmp); err == nil || !strings.Contains(err.Error(), "non-existent canonical spec file") {
			t.Fatalf("expected non-existent canonical spec file failure, got: %v", err)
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

	t.Run("rejects_forbidden_overclaim_in_markdown", func(t *testing.T) {
		for _, forbidden := range []string{"100.0%", "WCAG 2.2 AA certified"} {
			tmp := stageCertificationMatrixFixture(t)
			mp := filepath.Join(tmp, filepath.FromSlash(certificationMatrixMarkdownPath))
			b, err := os.ReadFile(mp)
			if err != nil {
				t.Fatalf("read md: %v", err)
			}
			if err := os.WriteFile(mp, append(b, []byte("\nFake claim: "+forbidden+"\n")...), 0o600); err != nil {
				t.Fatalf("write md: %v", err)
			}
			if _, err := runCertificationMatrixAudit(tmp); err == nil || !strings.Contains(err.Error(), "forbidden overclaim") {
				t.Fatalf("expected forbidden overclaim rejection for %q, got: %v", forbidden, err)
			}
		}
	})

	t.Run("rejects_missing_obligation_row_in_markdown", func(t *testing.T) {
		tmp := stageCertificationMatrixFixture(t)
		mp := filepath.Join(tmp, filepath.FromSlash(certificationMatrixMarkdownPath))
		b, err := os.ReadFile(mp)
		if err != nil {
			t.Fatalf("read md: %v", err)
		}
		mutated := strings.ReplaceAll(string(b), "`OBL-STD-001-01`", "`OBL-DELETED`")
		if err := os.WriteFile(mp, []byte(mutated), 0o600); err != nil {
			t.Fatalf("write md: %v", err)
		}
		if _, err := runCertificationMatrixAudit(tmp); err == nil || !strings.Contains(err.Error(), "missing atomic obligation row") {
			t.Fatalf("expected missing obligation row failure, got: %v", err)
		}
	})

	t.Run("rejects_engaged_summary_drift", func(t *testing.T) {
		tmp := mutateJSON(t, func(doc *CertificationObligationsDataset) {
			doc.EngagedSummary.Complete++
		})
		if _, err := runCertificationMatrixAudit(tmp); err == nil || !strings.Contains(err.Error(), "engaged_summary counts do not match") {
			t.Fatalf("expected engaged_summary mismatch failure, got: %v", err)
		}
	})
}
