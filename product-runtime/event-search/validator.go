// Package eventsearch validates the bounded Event Search execution envelope.
//
// It deliberately does not select or execute a final telemetry query dialect,
// select an index, choose a storage engine, or contact a provider. It enforces
// tenant/environment/time/source/permission/provenance invariants plus bounded,
// dialect-neutral structural syntax pre-validation when QueryText is supplied.
package eventsearch

import (
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

type ErrorCode string

const (
	ErrorNone                    ErrorCode = ""
	ErrorCaseLinkOpenDecision    ErrorCode = "case-link-open-decision"
	ErrorMissingTenant           ErrorCode = "missing-tenant"
	ErrorWildcardTenant          ErrorCode = "wildcard-tenant"
	ErrorCrossTenant             ErrorCode = "cross-tenant"
	ErrorMissingEnvironment      ErrorCode = "missing-environment"
	ErrorWildcardEnvironment     ErrorCode = "wildcard-environment"
	ErrorUnauthorizedEnvironment ErrorCode = "unauthorized-environment"
	ErrorInvalidTimeRange        ErrorCode = "invalid-time-range"
	ErrorEmptySources            ErrorCode = "empty-sources"
	ErrorUnauthorizedSource      ErrorCode = "unauthorized-source"
	ErrorInvalidQuery            ErrorCode = "invalid-query"
	ErrorPermissionDenied        ErrorCode = "permission-denied"
	ErrorInvalidCorrelationID    ErrorCode = "invalid-correlation-id"
	ErrorInvalidQueryVersion     ErrorCode = "invalid-query-version"
)

const (
	maxQueryTextBytes       = 16 * 1024
	maxQueryNesting         = 64
	PermissionSearchExecute = "perm.investigate.search.execute"
	PermissionQueryRead     = "perm.shared-capabilities.query.read"
	PermissionSearchManage  = "perm.shared-capabilities.search-job.manage"
	PermissionTelemetryRead = "perm.shared-capabilities.telemetry-event.read"
)

var requiredExecutionPermissions = [...]string{
	PermissionSearchExecute,
	PermissionQueryRead,
	PermissionSearchManage,
	PermissionTelemetryRead,
}

type Input struct {
	TenantRef              string
	AuthorizedTenants      []string
	EnvironmentRef         string
	AuthorizedEnvironments []string
	TimeStart              string
	TimeEnd                string
	Sources                []string
	AuthorizedSources      []string
	Permissions            []string
	QueryPresent           bool
	QueryValid             bool
	QueryText              string
	RequireQueryText       bool
	CorrelationID          string
	QueryVersion           string
	CaseLinkRequested      bool
}

type Envelope struct {
	TenantRef      string
	EnvironmentRef string
	TimeStart      time.Time
	TimeEnd        time.Time
	Sources        []string
	QueryText      string
	CorrelationID  string
	QueryVersion   string
}

type Result struct {
	Allowed              bool
	ErrorCode            ErrorCode
	ProtectedDataVisible bool
	AuditRequired        bool
	Envelope             Envelope
}

// Validate enforces the bounded Event Search execution envelope.
// Existing callers that omit AuthorizedEnvironments and QueryText remain compatible;
// callers requiring mandatory environment allowlisting and QueryText structural
// pre-validation should invoke ValidateStrict.
func Validate(in Input) Result {
	return validateEnvelope(in, false)
}

// ValidateStrict enforces Validate plus mandatory non-empty AuthorizedEnvironments
// and mandatory non-empty QueryText passing ValidateQueryStructure.
func ValidateStrict(in Input) Result {
	in.RequireQueryText = true
	return validateEnvelope(in, true)
}

func validateEnvelope(in Input, requireAuthorizedEnv bool) Result {
	result := Result{AuditRequired: true}
	reject := func(code ErrorCode) Result {
		result.ErrorCode = code
		return result
	}

	if in.CaseLinkRequested {
		return reject(ErrorCaseLinkOpenDecision)
	}

	tenant := in.TenantRef
	if strings.TrimSpace(tenant) == "" {
		return reject(ErrorMissingTenant)
	}
	if isWildcardScope(tenant) || containsWildcardScope(in.AuthorizedTenants) {
		return reject(ErrorWildcardTenant)
	}
	if !contains(in.AuthorizedTenants, tenant) {
		return reject(ErrorCrossTenant)
	}

	environment := in.EnvironmentRef
	if strings.TrimSpace(environment) == "" {
		return reject(ErrorMissingEnvironment)
	}
	if isWildcardScope(environment) {
		return reject(ErrorWildcardEnvironment)
	}
	if len(in.AuthorizedEnvironments) > 0 {
		if containsWildcardScope(in.AuthorizedEnvironments) {
			return reject(ErrorWildcardEnvironment)
		}
		if !contains(in.AuthorizedEnvironments, environment) {
			return reject(ErrorUnauthorizedEnvironment)
		}
	} else if requireAuthorizedEnv {
		return reject(ErrorUnauthorizedEnvironment)
	}

	start, errStart := time.Parse(time.RFC3339, in.TimeStart)
	end, errEnd := time.Parse(time.RFC3339, in.TimeEnd)
	if errStart != nil || errEnd != nil || !start.Before(end) {
		return reject(ErrorInvalidTimeRange)
	}

	if len(in.Sources) == 0 {
		return reject(ErrorEmptySources)
	}
	if containsWildcardScope(in.AuthorizedSources) {
		return reject(ErrorUnauthorizedSource)
	}
	authorizedSources := stringSet(in.AuthorizedSources)
	for _, source := range in.Sources {
		if strings.TrimSpace(source) == "" || isWildcardScope(source) || !authorizedSources[source] {
			return reject(ErrorUnauthorizedSource)
		}
	}

	if !in.QueryPresent || !in.QueryValid {
		return reject(ErrorInvalidQuery)
	}
	if (in.RequireQueryText || in.QueryText != "") && !ValidateQueryStructure(in.QueryText) {
		return reject(ErrorInvalidQuery)
	}

	permissions := stringSet(in.Permissions)
	for _, permission := range requiredExecutionPermissions {
		if !permissions[permission] {
			return reject(ErrorPermissionDenied)
		}
	}

	if !validOpaqueReference(in.CorrelationID) {
		return reject(ErrorInvalidCorrelationID)
	}
	if !validOpaqueReference(in.QueryVersion) {
		return reject(ErrorInvalidQueryVersion)
	}

	result.Allowed = true
	result.ProtectedDataVisible = true
	result.Envelope = Envelope{
		TenantRef:      tenant,
		EnvironmentRef: environment,
		TimeStart:      start,
		TimeEnd:        end,
		Sources:        append([]string(nil), in.Sources...),
		QueryText:      strings.TrimSpace(in.QueryText),
		CorrelationID:  in.CorrelationID,
		QueryVersion:   in.QueryVersion,
	}
	return result
}

// ValidateQueryStructure performs deterministic, dialect-neutral structural syntax
// pre-validation only (UTF-8, size bound, disallowed control characters, balanced
// quotes with backslash escape handling, properly nested delimiters up to depth 64,
// and rejection of wildcard-only expressions). Final telemetry DSL parsing and
// query execution remain unselected and out of scope (NON LIVRÉ).
func ValidateQueryStructure(queryText string) bool {
	if !utf8.ValidString(queryText) || len(queryText) > maxQueryTextBytes {
		return false
	}
	if strings.TrimSpace(queryText) == "" {
		return false
	}
	var quote rune
	escaped := false
	hasSubstantive := false
	stack := make([]rune, 0, 8)
	// Scan the untrimmed input so leading/trailing whitespace-control runes (\v, \f, U+0085) are rejected.
	for _, r := range queryText {
		if unicode.IsControl(r) && r != '\t' && r != '\n' && r != '\r' {
			return false
		}
		if quote != 0 {
			if escaped {
				escaped = false
				if !isWildcardOrSpace(r) {
					hasSubstantive = true
				}
				continue
			}
			if r == '\\' {
				escaped = true
				continue
			}
			if r == quote {
				quote = 0
				continue
			}
			if !isWildcardOrSpace(r) {
				hasSubstantive = true
			}
			continue
		}
		switch r {
		case '\'', '"':
			quote = r
		case '(':
			stack = append(stack, ')')
		case '[':
			stack = append(stack, ']')
		case '{':
			stack = append(stack, '}')
		case ')', ']', '}':
			if len(stack) == 0 || stack[len(stack)-1] != r {
				return false
			}
			stack = stack[:len(stack)-1]
		default:
			if !isWildcardOrSpace(r) {
				hasSubstantive = true
			}
		}
		if len(stack) > maxQueryNesting {
			return false
		}
	}
	return quote == 0 && !escaped && len(stack) == 0 && hasSubstantive
}

func isWildcardOrSpace(r rune) bool {
	return unicode.IsSpace(r) || r == '*' || r == '%' || r == '?'
}

func isWildcardScope(value string) bool {
	trimmed := strings.TrimSpace(value)
	return trimmed == "*" || trimmed == "%" || strings.EqualFold(trimmed, "all")
}

func containsWildcardScope(values []string) bool {
	for _, value := range values {
		if isWildcardScope(value) {
			return true
		}
	}
	return false
}

func contains(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

func stringSet(values []string) map[string]bool {
	out := make(map[string]bool, len(values))
	for _, value := range values {
		out[value] = true
	}
	return out
}

func validOpaqueReference(value string) bool {
	if value == "" || len(value) > 256 || !utf8.ValidString(value) || strings.TrimSpace(value) != value {
		return false
	}
	for _, r := range value {
		if !allowedReferenceRune(r) {
			return false
		}
	}
	return true
}

func allowedReferenceRune(r rune) bool {
	switch {
	case r >= 'a' && r <= 'z':
		return true
	case r >= 'A' && r <= 'Z':
		return true
	case r >= '0' && r <= '9':
		return true
	case r == '-', r == '_', r == '.', r == ':', r == '/':
		return true
	default:
		return false
	}
}
