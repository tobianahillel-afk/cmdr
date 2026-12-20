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
	// Strict canonical catalog parser for cmdr-product-spec/14-security-permissions-and-trust/permission-catalog.md.
	canonicalCatalogPermissionPattern = regexp.MustCompile(`\bperm\.[a-z0-9-]+(?:\.[a-z0-9-]+)+\b`)
	// Broad runtime detector catches non-catalog perm.* tokens including uppercase, underscores,
	// 2-segment invented identifiers ("perm.fake"), and printf format-verb templates ("perm.studio.%s.read") (SET-04 / P2-4).
	runtimePermissionTokenPattern = regexp.MustCompile(`(?i)\bperm\.[A-Za-z0-9_.*%-]+`)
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
	matches := canonicalCatalogPermissionPattern.FindAllString(string(data), -1)
	catalog := make(map[string]bool, len(matches))
	for _, perm := range matches {
		catalog[perm] = true
	}
	if len(catalog) == 0 {
		return nil, fmt.Errorf("canonical permission catalog %s contains 0 permission identifiers", canonicalPermissionCatalogPath)
	}
	return catalog, nil
}

func foldGoStringExpr(expr ast.Expr) (string, bool) {
	switch e := expr.(type) {
	case *ast.BasicLit:
		if e.Kind != token.STRING {
			return "", false
		}
		v, err := strconv.Unquote(e.Value)
		if err != nil {
			return "", false
		}
		return v, true
	case *ast.ParenExpr:
		return foldGoStringExpr(e.X)
	case *ast.BinaryExpr:
		if e.Op != token.ADD {
			return "", false
		}
		left, okL := foldGoStringExpr(e.X)
		right, okR := foldGoStringExpr(e.Y)
		if !okL || !okR {
			return "", false
		}
		return left + right, true
	default:
		return "", false
	}
}

func normalizeExtractedPermissionToken(raw string) string {
	trimmed := strings.TrimRight(raw, ".")
	if strings.EqualFold(trimmed, "perm") || !strings.HasPrefix(strings.ToLower(trimmed), "perm.") {
		return ""
	}
	return trimmed
}

func appendRuntimePermissionTokens(out []PermissionCatalogViolation, relPath string, baseLine int, text string) []PermissionCatalogViolation {
	idxMatches := runtimePermissionTokenPattern.FindAllStringIndex(text, -1)
	for _, loc := range idxMatches {
		tok := normalizeExtractedPermissionToken(text[loc[0]:loc[1]])
		if tok == "" {
			continue
		}
		// Exclude benign wildcards in prose/comments that only describe the namespace prefix "perm.*"
		// when matched in non-code? Wait: in production string literals even "perm.*" is suspicious;
		// allow only exact canonical catalog entries.
		lineOffset := strings.Count(text[:loc[0]], "\n")
		out = append(out, PermissionCatalogViolation{
			Permission: tok,
			File:       relPath,
			Line:       baseLine + lineOffset,
		})
	}
	return out
}

func extractGoPermissionLiterals(relPath string, src []byte) ([]PermissionCatalogViolation, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, relPath, src, 0)
	if err != nil {
		return nil, fmt.Errorf("parse Go file %s: %w", relPath, err)
	}
	var out []PermissionCatalogViolation
	// Inspect folded constant string concatenations first so `"perm.studio." + "fake.action"`
	// is evaluated as a single string without visiting its constituent parts separately.
	ast.Inspect(file, func(n ast.Node) bool {
		if n == nil {
			return false
		}
		switch node := n.(type) {
		case *ast.BinaryExpr:
			if node.Op == token.ADD {
				if folded, ok := foldGoStringExpr(node); ok {
					line := fset.Position(node.Pos()).Line
					out = appendRuntimePermissionTokens(out, relPath, line, folded)
					return false
				}
			}
			return true
		case *ast.BasicLit:
			if node.Kind != token.STRING {
				return true
			}
			unquoted, err := strconv.Unquote(node.Value)
			if err != nil {
				return true
			}
			line := fset.Position(node.Pos()).Line
			out = appendRuntimePermissionTokens(out, relPath, line, unquoted)
			return false
		default:
			return true
		}
	})
	return out, nil
}

// jsPrevTokenAllowsRegex returns true when a '/' following prevSigRune/prevIdent starts a JS regex literal
// rather than a division operator (SET-04 / P2-4).
func jsPrevTokenAllowsRegex(prevSig byte, prevWord string) bool {
	if prevSig == 0 {
		return true
	}
	switch prevWord {
	case "return", "case", "throw", "typeof", "void", "delete", "in", "instanceof", "new", "of", "yield", "await", "else", "do":
		return true
	}
	switch prevSig {
	case '(', '[', '{', ',', ';', ':', '?', '=', '!', '&', '|', '^', '~', '+', '-', '*', '%', '<', '>':
		return true
	default:
		return false
	}
}

func isJSIdentRune(ch byte) bool {
	return (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9') || ch == '_' || ch == '$'
}

// extractJSPermissionLiterals lexes JS/MJS/CJS source across full file boundaries, tracking
// line comments, block comments, regex literals (with character classes), single/double-quoted
// strings, and multiline template literals (including nested `${...}` expressions) (SET-04 / P2-4).
func extractJSPermissionLiterals(relPath string, src []byte) []PermissionCatalogViolation {
	text := string(src)
	var out []PermissionCatalogViolation

	line := 1
	var prevSig byte
	var prevWord string

	// Track nested template literal brace depths for `${ ... }`.
	var templateBraceDepths []int
	braceDepth := 0

	scanTemplateSegment := func(startIdx int, startLine int) (int, int) {
		var seg strings.Builder
		segStartLine := startLine
		i := startIdx
		curLine := startLine
		for i < len(text) {
			ch := text[i]
			if ch == '\\' {
				if i+1 < len(text) {
					seg.WriteByte(ch)
					if text[i+1] == '\n' {
						curLine++
					}
					seg.WriteByte(text[i+1])
					i += 2
					continue
				}
				i++
				continue
			}
			if ch == '`' {
				out = appendRuntimePermissionTokens(out, relPath, segStartLine, seg.String())
				prevSig = '`'
				prevWord = ""
				return i + 1, curLine
			}
			if ch == '$' && i+1 < len(text) && text[i+1] == '{' {
				// Record any literal text before `${` and also flag dynamic template `perm.foo.${x}`!
				rawSeg := seg.String()
				if strings.Contains(strings.ToLower(rawSeg), "perm.") {
					out = appendRuntimePermissionTokens(out, relPath, segStartLine, rawSeg+"%s")
				}
				braceDepth++
				templateBraceDepths = append(templateBraceDepths, braceDepth)
				prevSig = '{'
				prevWord = ""
				return i + 2, curLine
			}
			if ch == '\n' {
				curLine++
			}
			seg.WriteByte(ch)
			i++
		}
		out = appendRuntimePermissionTokens(out, relPath, segStartLine, seg.String())
		return i, curLine
	}

	for i := 0; i < len(text); {
		ch := text[i]
		next := byte(0)
		if i+1 < len(text) {
			next = text[i+1]
		}

		if ch == '\n' {
			line++
			i++
			continue
		}
		if ch == ' ' || ch == '\t' || ch == '\r' || ch == '\f' || ch == '\v' {
			i++
			continue
		}

		// Line comment
		if ch == '/' && next == '/' {
			i += 2
			for i < len(text) && text[i] != '\n' {
				i++
			}
			continue
		}
		// Block comment
		if ch == '/' && next == '*' {
			i += 2
			for i < len(text) {
				if text[i] == '\n' {
					line++
				}
				if text[i] == '*' && i+1 < len(text) && text[i+1] == '/' {
					i += 2
					break
				}
				i++
			}
			continue
		}
		// Regex literal
		if ch == '/' && jsPrevTokenAllowsRegex(prevSig, prevWord) {
			i++
			inClass := false
			for i < len(text) {
				rc := text[i]
				if rc == '\n' {
					line++
					i++
					break
				}
				if rc == '\\' && i+1 < len(text) {
					i += 2
					continue
				}
				if rc == '[' {
					inClass = true
				} else if rc == ']' {
					inClass = false
				} else if rc == '/' && !inClass {
					i++
					for i < len(text) && isJSIdentRune(text[i]) {
						i++
					}
					break
				}
				i++
			}
			prevSig = '/'
			prevWord = ""
			continue
		}
		// Single or double quoted string
		if ch == '\'' || ch == '"' {
			quote := ch
			startLine := line
			i++
			var lit strings.Builder
			for i < len(text) {
				sc := text[i]
				if sc == '\\' && i+1 < len(text) {
					if text[i+1] == '\n' {
						line++
					}
					lit.WriteByte(sc)
					lit.WriteByte(text[i+1])
					i += 2
					continue
				}
				if sc == quote {
					i++
					break
				}
				if sc == '\n' {
					line++
					i++
					break
				}
				lit.WriteByte(sc)
				i++
			}
			out = appendRuntimePermissionTokens(out, relPath, startLine, lit.String())
			prevSig = quote
			prevWord = ""
			continue
		}
		// Template literal
		if ch == '`' {
			i, line = scanTemplateSegment(i+1, line)
			continue
		}
		// Track braces for template literal `${ ... }` resumption
		if ch == '{' {
			braceDepth++
			prevSig = '{'
			prevWord = ""
			i++
			continue
		}
		if ch == '}' {
			if len(templateBraceDepths) > 0 && templateBraceDepths[len(templateBraceDepths)-1] == braceDepth {
				templateBraceDepths = templateBraceDepths[:len(templateBraceDepths)-1]
				braceDepth--
				i, line = scanTemplateSegment(i+1, line)
				continue
			}
			if braceDepth > 0 {
				braceDepth--
			}
			prevSig = '}'
			prevWord = ""
			i++
			continue
		}
		// Identifier / keyword
		if isJSIdentRune(ch) {
			start := i
			for i < len(text) && isJSIdentRune(text[i]) {
				i++
			}
			prevWord = text[start:i]
			prevSig = 'a'
			continue
		}
		prevSig = ch
		prevWord = ""
		i++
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
