// Package contextenvelope implements the bounded PILOT-CONTEXT-ENVELOPE-V1
// projection semantics. It is intentionally pure and in-process: no persistence,
// network, authorization engine, or secret-bearing payload belongs here.
package contextenvelope

import (
	"net/url"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	maxReferenceBytes    = 128
	maxReturnOriginBytes = 1024
)

// AuthorizationOutcome is a fresh caller-supplied destination authorization result.
type AuthorizationOutcome string

const (
	AuthorizationAllow AuthorizationOutcome = "allow"
	AuthorizationDeny  AuthorizationOutcome = "deny"
)

// State is the functional projection state defined by the pilot contract.
type State string

const (
	StateContextValid        State = "context-valid"
	StateContextIncompatible State = "context-incompatible"
	StatePermissionDenied    State = "permission-denied"
	StateExpired             State = "expired"
	StateSourceMissing       State = "source-missing"
)

// ErrorCode is a contract-defined input-validation error.
type ErrorCode string

const (
	ErrorInvalidTenantRef   ErrorCode = "invalid-tenant-ref"
	ErrorUnsafeReturnOrigin ErrorCode = "unsafe-return-origin"
)

// Input contains only the references and caller-supplied facts needed to project
// navigation context. It deliberately has no payload, secret, token, or policy field.
type Input struct {
	SourceProduct                  string               `json:"source_product"`
	DestinationProduct             string               `json:"destination_product"`
	SourceTenantRef                string               `json:"source_tenant_ref"`
	DestinationTenantRef           string               `json:"destination_tenant_ref"`
	EnvironmentRef                 string               `json:"environment_ref"`
	EnvironmentTenantRef           string               `json:"environment_tenant_ref"`
	DestinationRequiresEnvironment bool                 `json:"destination_requires_environment"`
	EnvironmentCompatible          bool                 `json:"environment_compatible"`
	DestinationAuthorization       AuthorizationOutcome `json:"destination_authorization"`
	ContextFresh                   bool                 `json:"context_fresh"`
	ReturnOrigin                   string               `json:"return_origin"`
}

// Result is the deterministic projected context envelope.
type Result struct {
	State                     State            `json:"state"`
	TenantRef                 string           `json:"tenant_ref"`
	EnvironmentRef            string           `json:"environment_ref"`
	ReturnOrigin              string           `json:"return_origin"`
	EnvironmentChoiceRequired bool             `json:"environment_choice_required"`
	Cleared                   bool             `json:"cleared"`
	ClearedReason             string           `json:"cleared_reason"`
	ProtectedRefsVisible      bool             `json:"protected_refs_visible"`
	TraceMinimalOnly          bool             `json:"trace_minimal_only"`
	Error                     ErrorCode        `json:"error"`
	ServerAuthorized          bool             `json:"server_authorized,omitempty"`
	IssuedAt                  *time.Time       `json:"issued_at,omitempty"`
	ExpiresAt                 *time.Time       `json:"expires_at,omitempty"`
	ReturnSurfaceKind         RouteSurfaceKind `json:"return_surface_kind,omitempty"`
}

// Project applies PILOT-CONTEXT-ENVELOPE-V1 without performing authorization,
// persistence, network I/O, or implicit tenant/environment lookup.
func Project(in Input) Result {
	if !validReturnOrigin(in.ReturnOrigin) {
		return invalid(ErrorUnsafeReturnOrigin)
	}

	if in.SourceTenantRef == "" {
		return masked(StateSourceMissing, "source-missing")
	}
	if !validReference(in.SourceTenantRef) || !validReference(in.DestinationTenantRef) {
		return invalid(ErrorInvalidTenantRef)
	}

	if in.DestinationAuthorization != AuthorizationAllow {
		return masked(StatePermissionDenied, "permission-denied")
	}
	if !in.ContextFresh {
		return masked(StateExpired, "expired")
	}

	if in.SourceTenantRef != in.DestinationTenantRef {
		// AUDIT-L: never carry source tenant's return-origin across a tenant boundary.
		return visibleIncompatible(
			in.DestinationTenantRef,
			"",
			in.DestinationRequiresEnvironment,
			true,
			"tenant-changed",
		)
	}

	if in.EnvironmentRef == "" {
		if in.DestinationRequiresEnvironment {
			return visibleIncompatible(
				in.DestinationTenantRef,
				scrubObjectReturnOrigin(in.ReturnOrigin),
				true,
				false,
				"environment-required",
			)
		}
		return visibleValid(in.DestinationTenantRef, "", in.ReturnOrigin)
	}

	if !validReference(in.EnvironmentRef) ||
		!validReference(in.EnvironmentTenantRef) ||
		in.EnvironmentTenantRef != in.DestinationTenantRef {
		// AUDIT-L: environment belongs to another tenant or is malformed; scrub return-origin.
		return visibleIncompatible(
			in.DestinationTenantRef,
			"",
			in.DestinationRequiresEnvironment,
			true,
			"environment-tenant-mismatch",
		)
	}

	if !in.EnvironmentCompatible {
		return visibleIncompatible(
			in.DestinationTenantRef,
			scrubObjectReturnOrigin(in.ReturnOrigin),
			in.DestinationRequiresEnvironment,
			true,
			"environment-incompatible",
		)
	}

	return visibleValid(in.DestinationTenantRef, in.EnvironmentRef, in.ReturnOrigin)
}

func invalid(code ErrorCode) Result {
	return Result{
		ProtectedRefsVisible: false,
		TraceMinimalOnly:     true,
		Error:                code,
	}
}

func masked(state State, reason string) Result {
	return Result{
		State:                state,
		ReturnOrigin:         "",
		Cleared:              true,
		ClearedReason:        reason,
		ProtectedRefsVisible: false,
		TraceMinimalOnly:     true,
	}
}

func visibleValid(tenantRef, environmentRef, returnOrigin string) Result {
	return Result{
		State:                StateContextValid,
		TenantRef:            tenantRef,
		EnvironmentRef:       environmentRef,
		ReturnOrigin:         returnOrigin,
		ProtectedRefsVisible: true,
	}
}

func visibleIncompatible(tenantRef, returnOrigin string, choiceRequired, cleared bool, reason string) Result {
	return Result{
		State:                     StateContextIncompatible,
		TenantRef:                 tenantRef,
		ReturnOrigin:              returnOrigin,
		EnvironmentChoiceRequired: choiceRequired,
		Cleared:                   cleared,
		ClearedReason:             reason,
		ProtectedRefsVisible:      true,
	}
}

func validReference(value string) bool {
	if len(value) < 1 || len(value) > maxReferenceBytes || !utf8.ValidString(value) {
		return false
	}
	if strings.EqualFold(value, "all") {
		return false
	}
	for _, r := range value {
		if r == '*' || r == '%' || unicode.IsSpace(r) || unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return false
		}
	}
	return true
}

var canonicalRouteRoots = map[string]bool{
	"settings":    true,
	"command":     true,
	"investigate": true,
	"studio":      true,
	"govern":      true,
	"endpoint":    true,
	"respond":     true,
	"intel":       true,
	"collect":     true,
}

func validReturnOrigin(value string) bool {
	if value == "" {
		return true
	}
	if len(value) > maxReturnOriginBytes || !utf8.ValidString(value) ||
		!strings.HasPrefix(value, "/") || strings.HasPrefix(value, "//") ||
		strings.ContainsAny(value, "\\?%#") {
		return false
	}
	for _, r := range value {
		if unicode.IsControl(r) || unicode.IsSpace(r) || unicode.Is(unicode.Cf, r) {
			return false
		}
	}
	parsed, err := url.Parse(value)
	if err != nil {
		return false
	}
	if parsed.IsAbs() || parsed.Host != "" || parsed.Scheme != "" ||
		parsed.Opaque != "" || parsed.RawQuery != "" || parsed.Fragment != "" ||
		parsed.ForceQuery || parsed.Path != value {
		return false
	}
	segments := strings.Split(value[1:], "/")
	if len(segments) == 0 {
		return false
	}
	// /case-timeline is a real mounted same-origin HTTP route (query ?case_id=..., no path suffixes).
	if segments[0] == "case-timeline" {
		return len(segments) == 1
	}
	if !canonicalRouteRoots[segments[0]] {
		return false
	}
	for _, seg := range segments {
		if seg == "" || seg == "." || seg == ".." || !validRouteSegment(seg) {
			return false
		}
	}
	return true
}

func validRouteSegment(seg string) bool {
	for i := 0; i < len(seg); i++ {
		c := seg[i]
		isAlpha := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
		isDigit := c >= '0' && c <= '9'
		if !isAlpha && !isDigit && c != '.' && c != '_' && c != '-' {
			return false
		}
	}
	return true
}

// scrubObjectReturnOrigin retains only non-sensitive tenant-level collection routes
// (at most 2 canonical segments under /settings) when environment compatibility fails,
// scrubbing any deep object-bearing or environment-bound route to prevent leaking
// protected object identifiers across incompatible environments (AUDIT-L).
func scrubObjectReturnOrigin(origin string) string {
	if origin == "" || !validReturnOrigin(origin) {
		return ""
	}
	segments := strings.Split(origin[1:], "/")
	if segments[0] == "settings" && len(segments) <= 2 {
		return origin
	}
	return ""
}
