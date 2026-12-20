package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPermissionCatalogAuditRejectsInventedGoAndJSLiterals(t *testing.T) {
	root := t.TempDir()
	writeFile := func(rel, content string) {
		t.Helper()
		full := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	writeFile(canonicalPermissionCatalogPath, "# Catalog\n- `perm.platform-settings.secret-reference.read`\n- `perm.studio.library.read`\n")
	writeFile("product-runtime/sample/service.go", "package sample\n// comment perm.fake.in.comment ignored\nconst P = \"perm.studio.library.read\"\n")
	writeFile("product-runtime/sample/service_test.go", "package sample\nconst TestOnlyFake = \"perm.unheld.test.only\"\n")
	writeFile("product-runtime/frontend/app.mjs", "// perm.fake.js.comment ignored\nexport const p = 'perm.platform-settings.secret-reference.read';\n")
	writeFile("product-runtime/frontend/app.test.mjs", "const x = 'perm.test.only.fake';\n")

	summary, err := runPermissionCatalogAudit(root)
	if err != nil {
		t.Fatalf("expected clean runtime with canonical permissions to pass, got: %v", err)
	}
	if summary.Status != "PASS" || summary.CanonicalPermissions != 2 || summary.ObservedPermissions != 2 || len(summary.Violations) != 0 {
		t.Fatalf("unexpected clean permission catalog summary: %+v", summary)
	}

	// Inject invented perm.* literal in production Go code -> MUST fail closed.
	writeFile("product-runtime/sample/invented.go", "package sample\nconst Bad = \"perm.platform-settings.dependency.manage\"\n")
	badSummary, err := runPermissionCatalogAudit(root)
	if err == nil || badSummary.Status != "FAIL" || len(badSummary.Violations) != 1 {
		t.Fatalf("expected invented Go permission literal to fail closed, got summary=%+v err=%v", badSummary, err)
	}
	if badSummary.Violations[0].Permission != "perm.platform-settings.dependency.manage" {
		t.Fatalf("unexpected Go violation: %+v", badSummary.Violations[0])
	}
	_ = os.Remove(filepath.Join(root, "product-runtime", "sample", "invented.go"))

	// Inject invented perm.* literal in production JS/MJS code -> MUST fail closed.
	writeFile("product-runtime/frontend/invented.mjs", "export const bad = \"perm.studio.tool.invoke\";\n")
	badJS, err := runPermissionCatalogAudit(root)
	if err == nil || badJS.Status != "FAIL" || len(badJS.Violations) != 1 || !strings.Contains(err.Error(), "perm.studio.tool.invoke") {
		t.Fatalf("expected invented JS permission literal to fail closed, got summary=%+v err=%v", badJS, err)
	}
	_ = os.Remove(filepath.Join(root, "product-runtime", "frontend", "invented.mjs"))

	// P2-4 Regression 1: Multiline JS template literal with invented perm.* MUST fail closed.
	writeFile("product-runtime/frontend/multiline.mjs", "export const bad = `\n  perm.invented.multiline.template\n`;\n")
	if s, err := runPermissionCatalogAudit(root); err == nil || s.Status != "FAIL" || len(s.Violations) != 1 || s.Violations[0].Permission != "perm.invented.multiline.template" {
		t.Fatalf("P2-4: multiline JS template literal must fail closed, got summary=%+v err=%v", s, err)
	}
	_ = os.Remove(filepath.Join(root, "product-runtime", "frontend", "multiline.mjs"))

	// P2-4 Regression 2: JS regex literal containing quote MUST NOT desync subsequent string scanning.
	writeFile("product-runtime/frontend/regex.mjs", "export const re = /['\"]/; export const bad = 'perm.after.regex.fake';\n")
	if s, err := runPermissionCatalogAudit(root); err == nil || s.Status != "FAIL" || len(s.Violations) != 1 || s.Violations[0].Permission != "perm.after.regex.fake" {
		t.Fatalf("P2-4: JS string after regex literal containing quotes must be scanned, got summary=%+v err=%v", s, err)
	}
	_ = os.Remove(filepath.Join(root, "product-runtime", "frontend", "regex.mjs"))

	// P2-4 Regression 3: Go constant string concatenation + fmt.Sprintf dynamic perm.* + uppercase/underscore/2-segment tokens MUST fail closed.
	writeFile("product-runtime/sample/evasions.go", `package sample
import "fmt"
const Concat = "perm.studio." + "fake.concat"
const Upper = "perm.studio.Tool.Invoke"
const Underscore = "perm.studio.tool_call.read"
const TwoSeg = "perm.fake"
func Dyn(k string) string { return fmt.Sprintf("perm.studio.%s.read", k) }
`)
	evSummary, err := runPermissionCatalogAudit(root)
	if err == nil || evSummary.Status != "FAIL" || len(evSummary.Violations) != 5 {
		t.Fatalf("P2-4: expected 5 Go evasion violations (concat, upper, underscore, 2-seg, sprintf), got summary=%+v err=%v", evSummary, err)
	}
}
