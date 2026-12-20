package main

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

const canonicalPermissionCatalogPath = "cmdr-product-spec/14-security-permissions-and-trust/permission-catalog.md"

var (
	permissionTokenPattern = regexp.MustCompile(`\bperm\.[a-z0-9-]+(?:\.[a-z0-9-]+)+\b`)
	jsStringLiteralPattern = regexp.MustCompile(`"([^"\\\n]|\\.)*"|'([^'\\\n]|\\.)*'|\x60([^\x60\\]|\\.)*\x60`)
)

// PermissionCatalogViolation records a non-catalog permission identifier literal in production runtime code.
type PermissionCatalogViolation struct {
	Permission string `json:"permission"`
	File       string `json:"file"`
	Line       int    `json:"line"`
}

// PermissionCatalogAuditSummary reports the result of verifying all product-runtime perm.* string literals
// against the canonical permission catalog.
type PermissionCatalogAuditSummary struct {
	CatalogPath          string                       `json:"catalog_path"`
	CanonicalPermissions int                          `json:"canonical_permissions"`
	ScannedFiles         int                          `json:"scanned_files"`
	ObservedPermissions  int                          `json:"observed_permissions"`
	Violations           []PermissionCatalogViolation `json:"violations,omitempty"`
	Status               string                       `json:"status"`
}

func loadCanonicalPermissionCatalog(root string) (map[string]bool, error) {
	data, err := readRepoFile(root, canonicalPermissionCatalogPath)
	if err != nil {
		return nil, fmt.Errorf("read canonical permission catalog %s: %w", canonicalPermissionCatalogPath, err)
	}
	matches := permissionTokenPattern.FindAllString(string(data), -1)
	catalog := make(map[string]bool, len(matches))
	for _, perm := range matches {
		catalog[perm] = true
	}
	if len(catalog) == 0 {
		return nil, fmt.Errorf("canonical permission catalog %s contains 0 permission identifiers", canonicalPermissionCatalogPath)
	}
	return catalog, nil
}

func extractGoPermissionLiterals(relPath string, src []byte) ([]PermissionCatalogViolation, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, relPath, src, 0)
	if err != nil {
		return nil, fmt.Errorf("parse Go file %s: %w", relPath, err)
	}
	var out []PermissionCatalogViolation
	ast.Inspect(file, func(n ast.Node) bool {
		lit, ok := n.(*ast.BasicLit)
		if !ok || lit.Kind != token.STRING {
			return true
		}
		unquoted, err := strconv.Unquote(lit.Value)
		if err != nil {
			return true
		}
		line := fset.Position(lit.Pos()).Line
		for _, perm := range permissionTokenPattern.FindAllString(unquoted, -1) {
			out = append(out, PermissionCatalogViolation{
				Permission: perm,
				File:       relPath,
				Line:       line,
			})
		}
		return true
	})
	return out, nil
}

func stripJSCommentsPreserveLines(src string) string {
	var b strings.Builder
	b.Grow(len(src))
	inSingle := false
	inDouble := false
	inTemplate := false
	inLineComment := false
	inBlockComment := false
	escaped := false
	for i := 0; i < len(src); i++ {
		ch := src[i]
		next := byte(0)
		if i+1 < len(src) {
			next = src[i+1]
		}
		if inLineComment {
			if ch == '\n' {
				inLineComment = false
				b.WriteByte('\n')
			}
			continue
		}
		if inBlockComment {
			if ch == '*' && next == '/' {
				inBlockComment = false
				i++
				continue
			}
			if ch == '\n' {
				b.WriteByte('\n')
			}
			continue
		}
		if inSingle || inDouble || inTemplate {
			b.WriteByte(ch)
			if escaped {
				escaped = false
				continue
			}
			if ch == '\\' {
				escaped = true
				continue
			}
			if inSingle && ch == '\'' {
				inSingle = false
			} else if inDouble && ch == '"' {
				inDouble = false
			} else if inTemplate && ch == '`' {
				inTemplate = false
			}
			continue
		}
		if ch == '/' && next == '/' {
			inLineComment = true
			i++
			continue
		}
		if ch == '/' && next == '*' {
			inBlockComment = true
			i++
			continue
		}
		if ch == '\'' {
			inSingle = true
		} else if ch == '"' {
			inDouble = true
		} else if ch == '`' {
			inTemplate = true
		}
		b.WriteByte(ch)
	}
	return b.String()
}

func extractJSPermissionLiterals(relPath string, src []byte) []PermissionCatalogViolation {
	cleaned := stripJSCommentsPreserveLines(string(src))
	var out []PermissionCatalogViolation
	lines := strings.Split(cleaned, "\n")
	for idx, lineText := range lines {
		for _, lit := range jsStringLiteralPattern.FindAllString(lineText, -1) {
			for _, perm := range permissionTokenPattern.FindAllString(lit, -1) {
				out = append(out, PermissionCatalogViolation{
					Permission: perm,
					File:       relPath,
					Line:       idx + 1,
				})
			}
		}
	}
	return out
}

func isProductionRuntimePermissionSource(relPath string) (string, bool) {
	base := filepath.Base(relPath)
	ext := strings.ToLower(filepath.Ext(base))
	switch ext {
	case ".go":
		if strings.HasSuffix(base, "_test.go") {
			return "", false
		}
		return "go", true
	case ".mjs", ".js", ".cjs":
		if strings.Contains(base, ".test.") || strings.HasSuffix(base, "_test"+ext) {
			return "", false
		}
		return "js", true
	default:
		return "", false
	}
}

// runPermissionCatalogAudit enforces SET-04 / NEW-01 / NEW-02: every perm.* string literal
// in non-test executable source files under product-runtime/ MUST exist verbatim in
// cmdr-product-spec/14-security-permissions-and-trust/permission-catalog.md.
func runPermissionCatalogAudit(root string) (PermissionCatalogAuditSummary, error) {
	catalog, err := loadCanonicalPermissionCatalog(root)
	if err != nil {
		return PermissionCatalogAuditSummary{
			CatalogPath: canonicalPermissionCatalogPath,
			Status:      "FAIL",
		}, err
	}
	prDir, err := resolveRepoPath(root, "product-runtime", false)
	if err != nil {
		return PermissionCatalogAuditSummary{
			CatalogPath:          canonicalPermissionCatalogPath,
			CanonicalPermissions: len(catalog),
			Status:               "FAIL",
		}, err
	}
	var scanned int
	observed := map[string]bool{}
	var violations []PermissionCatalogViolation
	// #nosec G703 -- prDir is repository-confined by resolveRepoPath; symlink entries are rejected below.
	err = filepath.WalkDir(prDir, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.Type()&os.ModeSymlink != 0 {
			return fmt.Errorf("product-runtime entry %s must not be a symlink", path)
		}
		if entry.IsDir() {
			if entry.Name() == "node_modules" || entry.Name() == ".git" {
				return filepath.SkipDir
			}
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		kind, ok := isProductionRuntimePermissionSource(rel)
		if !ok {
			return nil
		}
		src, err := readRepoFile(root, rel)
		if err != nil {
			return err
		}
		scanned++
		var found []PermissionCatalogViolation
		if kind == "go" {
			found, err = extractGoPermissionLiterals(rel, src)
			if err != nil {
				return err
			}
		} else {
			found = extractJSPermissionLiterals(rel, src)
		}
		for _, item := range found {
			observed[item.Permission] = true
			if !catalog[item.Permission] {
				violations = append(violations, item)
			}
		}
		return nil
	})
	if err != nil {
		return PermissionCatalogAuditSummary{
			CatalogPath:          canonicalPermissionCatalogPath,
			CanonicalPermissions: len(catalog),
			ScannedFiles:         scanned,
			Status:               "FAIL",
		}, err
	}
	sort.Slice(violations, func(i, j int) bool {
		if violations[i].File != violations[j].File {
			return violations[i].File < violations[j].File
		}
		if violations[i].Line != violations[j].Line {
			return violations[i].Line < violations[j].Line
		}
		return violations[i].Permission < violations[j].Permission
	})
	summary := PermissionCatalogAuditSummary{
		CatalogPath:          canonicalPermissionCatalogPath,
		CanonicalPermissions: len(catalog),
		ScannedFiles:         scanned,
		ObservedPermissions:  len(observed),
		Violations:           violations,
		Status:               "PASS",
	}
	if len(violations) > 0 {
		summary.Status = "FAIL"
		first := violations[0]
		return summary, fmt.Errorf(
			"permission catalog audit detected %d non-catalog perm.* literal(s) in product-runtime (first: %s at %s:%d)",
			len(violations), first.Permission, first.File, first.Line,
		)
	}
	return summary, nil
}
