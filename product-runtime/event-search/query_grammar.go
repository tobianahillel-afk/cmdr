package eventsearch

import (
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Unified dialect-neutral query grammar (INV-S04).
// Both ValidateQueryStructure and DeterministicQueryBackend.Execute use this single
// recursive-descent parser so malformed, ambiguous, or incomplete expressions are
// strictly rejected and can NEVER degrade into a free-text or wildcard match-all search.
//
// Grammar:
//   expr      := orExpr EOF
//   orExpr    := andExpr ( "OR" andExpr )*
//   andExpr   := primary ( "AND" primary )*
//   primary   := "(" orExpr ")" | predicate | term
//   predicate := field op value
//   op        := "=" | "!=" | "~" | ":"
//   field     := [A-Za-z0-9_.-]+ (non-keyword, non-wildcard)
//   value     := non-empty non-wildcard-only quoted literal OR unquoted scalar token
//                (templates may additionally contain {{param}} placeholders ONLY when
//                allowTemplatePlaceholders is true via ValidateQueryTemplateStructure)
//   term      := single non-empty, non-keyword, non-wildcard-only quoted literal or
//                unquoted word containing no operator/bracket/delimiter characters.

type queryTokenKind int

const (
	tokEOF queryTokenKind = iota
	tokLParen
	tokRParen
	tokAnd
	tokOr
	tokOp
	tokIdent
	tokQuoted
	tokTemplate
)

type queryToken struct {
	kind      queryTokenKind
	text      string // unquoted value for tokQuoted, raw text otherwise
	raw       string
	pos       int
	hadEscape bool
}

func lexQuery(input string, allowTemplates bool) ([]queryToken, error) {
	if !utf8.ValidString(input) || len(input) > maxQueryTextBytes {
		return nil, fmt.Errorf("%w: query invalid UTF-8 or exceeds max length", ErrInvalidPredicate)
	}
	// Reject disallowed control characters on raw untrimmed input (\v, \f, U+0085, NUL, etc.).
	for _, r := range input {
		if unicode.IsControl(r) && r != '\t' && r != '\n' && r != '\r' {
			return nil, fmt.Errorf("%w: disallowed control character in query", ErrInvalidPredicate)
		}
	}
	if strings.TrimSpace(input) == "" {
		return nil, fmt.Errorf("%w: empty query", ErrInvalidPredicate)
	}

	var tokens []queryToken
	n := len(input)
	i := 0
	for i < n {
		r, size := utf8.DecodeRuneInString(input[i:])
		if unicode.IsSpace(r) {
			i += size
			continue
		}
		switch r {
		case '(':
			tokens = append(tokens, queryToken{kind: tokLParen, text: "(", raw: "(", pos: i})
			i++
			continue
		case ')':
			tokens = append(tokens, queryToken{kind: tokRParen, text: ")", raw: ")", pos: i})
			i++
			continue
		case '[', ']', '}':
			return nil, fmt.Errorf("%w: unsupported unquoted bracket %q at %d", ErrInvalidPredicate, r, i)
		case '{':
			if allowTemplates && i+1 < n && input[i+1] == '{' {
				end := strings.Index(input[i+2:], "}}")
				if end <= 0 {
					return nil, fmt.Errorf("%w: malformed template placeholder at %d", ErrInvalidPredicate, i)
				}
				name := input[i+2 : i+2+end]
				if !isValidTemplateParamName(name) {
					return nil, fmt.Errorf("%w: invalid template placeholder name %q", ErrInvalidPredicate, name)
				}
				raw := input[i : i+2+end+2]
				tokens = append(tokens, queryToken{kind: tokTemplate, text: raw, raw: raw, pos: i})
				i += len(raw)
				continue
			}
			return nil, fmt.Errorf("%w: unsupported unquoted brace at %d", ErrInvalidPredicate, i)
		case '=':
			if i+1 < n && input[i+1] == '=' {
				return nil, fmt.Errorf("%w: unsupported operator '==' at %d", ErrInvalidPredicate, i)
			}
			tokens = append(tokens, queryToken{kind: tokOp, text: "=", raw: "=", pos: i})
			i++
			continue
		case '!':
			if i+1 < n && input[i+1] == '=' {
				tokens = append(tokens, queryToken{kind: tokOp, text: "!=", raw: "!=", pos: i})
				i += 2
				continue
			}
			return nil, fmt.Errorf("%w: unexpected '!' operator at %d", ErrInvalidPredicate, i)
		case '~':
			tokens = append(tokens, queryToken{kind: tokOp, text: "~", raw: "~", pos: i})
			i++
			continue
		case ':':
			tokens = append(tokens, queryToken{kind: tokOp, text: ":", raw: ":", pos: i})
			i++
			continue
		case '"', '\'':
			quote := r
			start := i
			i++
			var sb strings.Builder
			escaped := false
			hadEscape := false
			closed := false
			for i < n {
				cr, csize := utf8.DecodeRuneInString(input[i:])
				if escaped {
					sb.WriteRune(cr)
					escaped = false
					hadEscape = true
					i += csize
					continue
				}
				if cr == '\\' {
					escaped = true
					i += csize
					continue
				}
				if cr == quote {
					i += csize
					closed = true
					break
				}
				sb.WriteRune(cr)
				i += csize
			}
			if !closed || escaped {
				return nil, fmt.Errorf("%w: unterminated quoted literal at %d", ErrInvalidPredicate, start)
			}
			val := sb.String()
			if val == "" {
				return nil, fmt.Errorf("%w: empty quoted literal at %d", ErrInvalidPredicate, start)
			}
			if !hasSubstantiveQueryRune(val) && !hadEscape {
				return nil, fmt.Errorf("%w: wildcard-only quoted literal at %d", ErrInvalidPredicate, start)
			}
			tokens = append(tokens, queryToken{kind: tokQuoted, text: val, raw: input[start:i], pos: start, hadEscape: hadEscape})
			continue
		}

		// Unquoted identifier / scalar token.
		start := i
		for i < n {
			cr, csize := utf8.DecodeRuneInString(input[i:])
			if unicode.IsSpace(cr) || isQueryDelimiterRune(cr) {
				break
			}
			i += csize
		}
		word := input[start:i]
		if word == "" {
			return nil, fmt.Errorf("%w: unexpected character at %d", ErrInvalidPredicate, start)
		}
		upper := strings.ToUpper(word)
		switch upper {
		case "AND":
			tokens = append(tokens, queryToken{kind: tokAnd, text: "AND", raw: word, pos: start})
		case "OR":
			tokens = append(tokens, queryToken{kind: tokOr, text: "OR", raw: word, pos: start})
		case "NOT":
			return nil, fmt.Errorf("%w: unsupported unary NOT operator at %d", ErrInvalidPredicate, start)
		default:
			if !hasSubstantiveQueryRune(word) {
				return nil, fmt.Errorf("%w: wildcard-only token %q at %d", ErrInvalidPredicate, word, start)
			}
			tokens = append(tokens, queryToken{kind: tokIdent, text: word, raw: word, pos: start})
		}
	}

	tokens = append(tokens, queryToken{kind: tokEOF, pos: n})
	return tokens, nil
}

func isQueryDelimiterRune(r rune) bool {
	switch r {
	case '(', ')', '[', ']', '{', '}', '=', '!', '~', ':', '"', '\'':
		return true
	default:
		return false
	}
}

func isValidTemplateParamName(name string) bool {
	if name == "" || len(name) > 64 {
		return false
	}
	for _, r := range name {
		if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-' || r == '.') {
			return false
		}
	}
	return true
}

func isValidQueryFieldName(name string) bool {
	if name == "" || len(name) > 128 {
		return false
	}
	hasAlphaNum := false
	for _, r := range name {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9'):
			hasAlphaNum = true
		case r == '_' || r == '-' || r == '.':
		default:
			return false
		}
	}
	return hasAlphaNum
}

func hasSubstantiveQueryRune(s string) bool {
	for _, r := range s {
		if !isWildcardOrSpace(r) {
			return true
		}
	}
	return false
}

type queryParser struct {
	tokens         []queryToken
	pos            int
	allowTemplates bool
}

func (p *queryParser) peek() queryToken {
	if p.pos >= len(p.tokens) {
		return queryToken{kind: tokEOF}
	}
	return p.tokens[p.pos]
}

func (p *queryParser) peekAt(offset int) queryToken {
	idx := p.pos + offset
	if idx < 0 || idx >= len(p.tokens) {
		return queryToken{kind: tokEOF}
	}
	return p.tokens[idx]
}

func (p *queryParser) next() queryToken {
	tok := p.peek()
	if p.pos < len(p.tokens) {
		p.pos++
	}
	return tok
}

func (p *queryParser) parseOr(depth int) (queryExpr, error) {
	if depth > maxQueryNesting {
		return queryExpr{}, fmt.Errorf("%w: query nesting exceeds limit %d", ErrInvalidPredicate, maxQueryNesting)
	}
	left, err := p.parseAnd(depth)
	if err != nil {
		return queryExpr{}, err
	}
	if p.peek().kind != tokOr {
		return left, nil
	}
	children := []queryExpr{left}
	for p.peek().kind == tokOr {
		p.next()
		right, err := p.parseAnd(depth)
		if err != nil {
			return queryExpr{}, err
		}
		children = append(children, right)
	}
	return queryExpr{kind: exprKindOr, children: children}, nil
}

func (p *queryParser) parseAnd(depth int) (queryExpr, error) {
	left, err := p.parsePrimary(depth)
	if err != nil {
		return queryExpr{}, err
	}
	if p.peek().kind != tokAnd {
		return left, nil
	}
	children := []queryExpr{left}
	for p.peek().kind == tokAnd {
		p.next()
		right, err := p.parsePrimary(depth)
		if err != nil {
			return queryExpr{}, err
		}
		children = append(children, right)
	}
	return queryExpr{kind: exprKindAnd, children: children}, nil
}

func (p *queryParser) parsePrimary(depth int) (queryExpr, error) {
	tok := p.peek()
	switch tok.kind {
	case tokLParen:
		if depth+1 > maxQueryNesting {
			return queryExpr{}, fmt.Errorf("%w: query nesting exceeds limit %d", ErrInvalidPredicate, maxQueryNesting)
		}
		p.next()
		if p.peek().kind == tokRParen {
			return queryExpr{}, fmt.Errorf("%w: empty parenthesized expression at %d", ErrInvalidPredicate, tok.pos)
		}
		inner, err := p.parseOr(depth + 1)
		if err != nil {
			return queryExpr{}, err
		}
		if p.peek().kind != tokRParen {
			return queryExpr{}, fmt.Errorf("%w: missing closing ')' for '(' at %d", ErrInvalidPredicate, tok.pos)
		}
		p.next()
		return inner, nil

	case tokIdent:
		if p.peekAt(1).kind == tokOp {
			fieldTok := p.next()
			opTok := p.next()
			if !isValidQueryFieldName(fieldTok.text) {
				return queryExpr{}, fmt.Errorf("%w: invalid field name %q", ErrInvalidPredicate, fieldTok.text)
			}
			valTok := p.peek()
			switch valTok.kind {
			case tokIdent, tokQuoted:
				p.next()
				// Reject chained operators like "host=a=b" or "host=a:b" (unquoted).
				if p.peek().kind == tokOp {
					return queryExpr{}, fmt.Errorf("%w: unexpected chained operator %q after value %q", ErrInvalidPredicate, p.peek().text, valTok.raw)
				}
				return queryExpr{
					kind: exprKindPred,
					pred: simplePredicate{
						field: fieldTok.text,
						op:    opTok.text,
						value: valTok.text,
					},
				}, nil
			case tokTemplate:
				if !p.allowTemplates {
					return queryExpr{}, fmt.Errorf("%w: unresolved template placeholder %q", ErrInvalidPredicate, valTok.raw)
				}
				p.next()
				if p.peek().kind == tokOp {
					return queryExpr{}, fmt.Errorf("%w: unexpected chained operator %q after template %q", ErrInvalidPredicate, p.peek().text, valTok.raw)
				}
				return queryExpr{
					kind: exprKindPred,
					pred: simplePredicate{
						field: fieldTok.text,
						op:    opTok.text,
						value: valTok.text,
					},
				}, nil
			default:
				return queryExpr{}, fmt.Errorf("%w: missing operand after %q %q", ErrInvalidPredicate, fieldTok.text, opTok.text)
			}
		}
		termTok := p.next()
		if p.allowTemplates && strings.Contains(termTok.text, "{{") {
			return queryExpr{}, fmt.Errorf("%w: malformed template term %q", ErrInvalidPredicate, termTok.text)
		}
		return queryExpr{
			kind: exprKindPred,
			pred: simplePredicate{op: "text", value: termTok.text},
		}, nil

	case tokQuoted:
		// Quoted literal cannot be the LHS of a field operator (e.g. "host"=val is ambiguous/invalid).
		if p.peekAt(1).kind == tokOp {
			return queryExpr{}, fmt.Errorf("%w: quoted field name not supported before operator at %d", ErrInvalidPredicate, tok.pos)
		}
		if !hasSubstantiveQueryRune(tok.text) {
			return queryExpr{}, fmt.Errorf("%w: non-substantive standalone quoted literal at %d", ErrInvalidPredicate, tok.pos)
		}
		p.next()
		return queryExpr{
			kind: exprKindPred,
			pred: simplePredicate{op: "text", value: tok.text},
		}, nil

	case tokTemplate:
		if !p.allowTemplates {
			return queryExpr{}, fmt.Errorf("%w: unresolved template placeholder %q", ErrInvalidPredicate, tok.raw)
		}
		p.next()
		return queryExpr{
			kind: exprKindPred,
			pred: simplePredicate{op: "text", value: tok.text},
		}, nil

	default:
		return queryExpr{}, fmt.Errorf("%w: unexpected token %q at %d", ErrInvalidPredicate, tok.raw, tok.pos)
	}
}

func parseQueryInternal(queryText string, allowTemplates bool) (queryExpr, error) {
	tokens, err := lexQuery(queryText, allowTemplates)
	if err != nil {
		return queryExpr{}, err
	}
	parser := &queryParser{tokens: tokens, allowTemplates: allowTemplates}
	expr, err := parser.parseOr(0)
	if err != nil {
		return queryExpr{}, err
	}
	if parser.peek().kind != tokEOF {
		return queryExpr{}, fmt.Errorf("%w: unexpected trailing token %q at %d", ErrInvalidPredicate, parser.peek().raw, parser.peek().pos)
	}
	return expr, nil
}

// ParseQuery validates and parses queryText using the unified dialect-neutral grammar (INV-S04).
// Rejects missing operands, trailing/consecutive operators, unbalanced/empty parentheses,
// ambiguous adjacent terms, wildcard-only tokens, and unresolved template placeholders.
func ParseQuery(queryText string) (queryExpr, error) {
	return parseQueryInternal(queryText, false)
}

// ValidateQueryTemplateStructure validates a Saved Query template that may contain
// parameterized {{param_name}} placeholders in predicate value or term positions.
// Execution paths MUST still enforce ValidateQueryStructure after parameter binding.
func ValidateQueryTemplateStructure(queryText string) bool {
	_, err := parseQueryInternal(queryText, true)
	return err == nil
}
