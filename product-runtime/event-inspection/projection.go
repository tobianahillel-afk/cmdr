package eventinspection

import (
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Project builds a bounded read-only Event inspection projection while preserving
// compatibility with callers that omit AuthorizedEnvironments or Event.EnvironmentRef.
// Callers enforcing mandatory environment allowlisting and event-level environment
// attribution should call ProjectStrict.
func Project(in Input) Result {
	return projectEvent(in, false)
}

// ProjectStrict enforces Project plus mandatory non-empty AuthorizedEnvironments
// and mandatory Event.EnvironmentRef matching Input.EnvironmentRef.
func ProjectStrict(in Input) Result {
	in.RequireEventEnvironment = true
	return projectEvent(in, true)
}

func projectEvent(in Input, requireAuthorizedEnv bool) Result {
	result := Result{AuditRequired: true}
	reject := func(code ErrorCode) Result {
		result.ErrorCode = code
		return result
	}

	if strings.TrimSpace(in.MutationRequested) != "" {
		switch in.MutationRequested {
		case "case-link", "artifact-proposal", "evidence-candidate":
			return reject(ErrorMutationExcluded)
		default:
			return reject(ErrorUnsupportedMutation)
		}
	}
	if strings.TrimSpace(in.TenantRef) == "" {
		return reject(ErrorMissingTenant)
	}
	if isWildcardScope(in.TenantRef) || containsWildcardScope(in.AuthorizedTenants) {
		return reject(ErrorWildcardTenant)
	}
	if !contains(in.AuthorizedTenants, in.TenantRef) {
		return reject(ErrorCrossTenant)
	}
	if strings.TrimSpace(in.EnvironmentRef) == "" {
		return reject(ErrorMissingEnvironment)
	}
	if isWildcardScope(in.EnvironmentRef) {
		return reject(ErrorWildcardEnvironment)
	}
	if len(in.AuthorizedEnvironments) > 0 {
		if containsWildcardScope(in.AuthorizedEnvironments) {
			return reject(ErrorWildcardEnvironment)
		}
		if !contains(in.AuthorizedEnvironments, in.EnvironmentRef) {
			return reject(ErrorUnauthorizedEnvironment)
		}
	} else if requireAuthorizedEnv {
		return reject(ErrorUnauthorizedEnvironment)
	}
	if strings.TrimSpace(in.Event.Ref) == "" {
		return reject(ErrorMissingEventRef)
	}
	if strings.TrimSpace(in.Event.TenantRef) == "" || in.Event.TenantRef != in.TenantRef {
		return reject(ErrorEventTenantMismatch)
	}
	if in.Event.EnvironmentRef != "" {
		if strings.TrimSpace(in.Event.EnvironmentRef) == "" || isWildcardScope(in.Event.EnvironmentRef) || in.Event.EnvironmentRef != in.EnvironmentRef {
			return reject(ErrorEventEnvironmentMismatch)
		}
	} else if in.RequireEventEnvironment {
		return reject(ErrorEventEnvironmentMismatch)
	}
	// Validate and normalize optional UTC timestamps independently without rejecting
	// ingested < occurred, because legitimate endpoint telemetry exhibits clock skew.
	occurredAt, okOccurred := parseOptionalTimestamp(in.Event.OccurredAt)
	ingestedAt, okIngested := parseOptionalTimestamp(in.Event.IngestedAt)
	if !okOccurred || !okIngested {
		return reject(ErrorInvalidTimestamp)
	}
	if !contains(in.Permissions, PermissionTelemetryRead) {
		return reject(ErrorPermissionDenied)
	}
	if !validAccessDecision(in.RawAccessDecision) || !validAccessDecision(in.RenderedAccessDecision) {
		return reject(ErrorInvalidAccessDecision)
	}
	if in.RawAccessDecision == AccessDeny && in.RenderedAccessDecision == AccessDeny {
		return reject(ErrorProjectionDenied)
	}
	if !validOpaqueReference(in.CorrelationID) {
		return reject(ErrorInvalidCorrelationID)
	}
	if !validEventState(in.Event.State) {
		return reject(ErrorInvalidEventState)
	}

	redactionsActive := hasActiveRedactions(in.RedactedFields)
	enrichments := make([]ProjectionEnrichment, 0, len(in.Event.Enrichments))
	for _, enrichment := range in.Event.Enrichments {
		if strings.TrimSpace(enrichment.Producer) == "" ||
			strings.TrimSpace(enrichment.Version) == "" ||
			strings.TrimSpace(enrichment.Freshness) == "" {
			return reject(ErrorInvalidEnrichmentProvenance)
		}
		if enrichment.PresentedAsSource {
			return reject(ErrorDerivedAsSource)
		}
		enrichments = append(enrichments, ProjectionEnrichment{
			Producer: enrichment.Producer, Version: enrichment.Version, Freshness: enrichment.Freshness,
			Stale: strings.EqualFold(enrichment.Freshness, "stale"), Values: filterRedactedMap(enrichment.Values, in.RedactedFields),
		})
	}

	evState := in.Event.State
	if redactionsActive && evState == StateAvailable {
		evState = StateRestricted
	}
	projection := &Projection{
		TenantRef: in.TenantRef, EnvironmentRef: in.EnvironmentRef, EventRef: in.Event.Ref,
		OccurredAt: occurredAt, IngestedAt: ingestedAt,
		CorrelationID: in.CorrelationID, State: evState, Source: in.Event.Source, Parser: in.Event.Parser,
		SourceFields:     filterRedactedMap(in.Event.SourceFields, in.RedactedFields),
		NormalizedFields: filterRedactedMap(in.Event.NormalizedFields, in.RedactedFields),
		MissingFields:    filterRedactedSlice(in.Event.MissingFields, in.RedactedFields), Enrichments: enrichments,
	}
	if in.RawAccessDecision == AccessAllow {
		if !redactionsActive {
			projection.RawPayload = append([]byte(nil), in.Event.RawPayload...)
		}
		projection.RawDerivedSensitive = filterRedactedMap(in.Event.RawDerivedSensitive, in.RedactedFields)
	}
	if in.RenderedAccessDecision == AccessAllow && !redactionsActive {
		projection.RenderedPayload = append([]byte(nil), in.Event.RenderedPayload...)
	}
	result.Allowed = true
	result.Projection = projection
	return result
}

func parseOptionalTimestamp(raw string) (string, bool) {
	if raw == "" {
		return "", true
	}
	if !utf8.ValidString(raw) || strings.TrimSpace(raw) != raw {
		return "", false
	}
	for _, r := range raw {
		if unicode.IsControl(r) {
			return "", false
		}
	}
	parsed, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		return "", false
	}
	return parsed.UTC().Format(time.RFC3339Nano), true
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

func validAccessDecision(value AccessDecision) bool {
	return value == AccessAllow || value == AccessDeny
}

func validEventState(value EventState) bool {
	switch value {
	case StateAvailable, StateSourceUnavailable, StateTombstone, StatePartial, StateRestricted:
		return true
	default:
		return false
	}
}

func contains(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

func cloneStringMap(values map[string]string) map[string]string {
	if values == nil {
		return nil
	}
	out := make(map[string]string, len(values))
	for key, value := range values {
		out[key] = value
	}
	return out
}

func hasActiveRedactions(redacted map[string]bool) bool {
	for _, on := range redacted {
		if on {
			return true
		}
	}
	return false
}

func isRedactedField(redacted map[string]bool, field string) bool {
	if len(redacted) == 0 {
		return false
	}
	if redacted[field] {
		return true
	}
	lower := strings.ToLower(strings.TrimSpace(field))
	for k, on := range redacted {
		if on && strings.ToLower(strings.TrimSpace(k)) == lower {
			return true
		}
	}
	return false
}

func filterRedactedMap(values map[string]string, redacted map[string]bool) map[string]string {
	if values == nil {
		return nil
	}
	if !hasActiveRedactions(redacted) {
		return cloneStringMap(values)
	}
	out := make(map[string]string, len(values))
	for k, v := range values {
		if !isRedactedField(redacted, k) {
			out[k] = v
		}
	}
	return out
}

func filterRedactedSlice(values []string, redacted map[string]bool) []string {
	if values == nil {
		return nil
	}
	if !hasActiveRedactions(redacted) {
		return append([]string(nil), values...)
	}
	out := make([]string, 0, len(values))
	for _, f := range values {
		if !isRedactedField(redacted, f) {
			out = append(out, f)
		}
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
