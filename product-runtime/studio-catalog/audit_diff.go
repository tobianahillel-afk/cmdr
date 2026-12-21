package studiocatalog

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
)

// scrubAuditValue preserves lossless field values inside structured JSON audit records
// while replacing any secret-like content with an explicit structured masked marker (§71 / R-03 / P2-5).
func scrubAuditValue(s string) any {
	cleaned := stripAuditControlRunes(s)
	scrubbed := scrubAuditText(cleaned)
	if scrubbed != strings.TrimSpace(cleaned) {
		return map[string]any{
			"masked": true,
			"value":  scrubbed,
		}
	}
	if looksLikeRawSecret(s) || looksLikeRawSecret(cleaned) {
		return map[string]any{
			"masked": true,
			"value":  "[REDACTED]",
		}
	}
	return cleaned
}

func stripAuditControlRunes(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			b.WriteByte(' ')
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

func scrubAuditStringSlice(items []string) []any {
	out := make([]any, len(items))
	for i, item := range items {
		out[i] = scrubAuditValue(item)
	}
	return out
}

func encodeCanonicalAuditJSON(v any) (string, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return "", fmt.Errorf("encode structured audit diff: %w", err)
	}
	return strings.TrimSpace(buf.String()), nil
}

// encodeOwnerAuditObject encodes the full Owner identity (including OwnerType and DisplayName)
// as a lossless structured JSON object (§71 / R-03).
func encodeOwnerAuditObject(o Owner) (string, error) {
	o.Normalize()
	return encodeCanonicalAuditJSON(map[string]any{
		"owner_id":     scrubAuditValue(o.OwnerID),
		"owner_name":   scrubAuditValue(o.OwnerName),
		"owner_type":   scrubAuditValue(o.OwnerType),
		"display_name": scrubAuditValue(o.DisplayName),
		"is_unknown":   o.IsUnknown,
	})
}

func ownerAuditMap(o Owner) map[string]any {
	o.Normalize()
	return map[string]any{
		"owner_id":     scrubAuditValue(o.OwnerID),
		"owner_name":   scrubAuditValue(o.OwnerName),
		"owner_type":   scrubAuditValue(o.OwnerType),
		"display_name": scrubAuditValue(o.DisplayName),
		"is_unknown":   o.IsUnknown,
	}
}

func buildStructuredMetadataAuditDiff(before, after *Asset) (string, string, error) {
	if before == nil || after == nil {
		return "", "", nil
	}
	oldMap := make(map[string]any)
	newMap := make(map[string]any)
	addStr := func(field, oldVal, newVal string) {
		if oldVal != newVal {
			oldMap[field] = scrubAuditValue(oldVal)
			newMap[field] = scrubAuditValue(newVal)
		}
	}
	addStr("display_name", before.DisplayName, after.DisplayName)
	addStr("description", before.Description, after.Description)
	if !equalStringSlicesIgnoreNil(before.Tags, after.Tags) {
		oldMap["tags"] = scrubAuditStringSlice(before.Tags)
		newMap["tags"] = scrubAuditStringSlice(after.Tags)
	}
	addStr("risk_classification", string(before.RiskClassification), string(after.RiskClassification))
	addStr("delivery_mode", string(before.DeliveryMode), string(after.DeliveryMode))
	addStr("execution_class", before.ExecutionClass, after.ExecutionClass)
	if before.IsAIPowered != after.IsAIPowered {
		oldMap["is_ai_powered"] = before.IsAIPowered
		newMap["is_ai_powered"] = after.IsAIPowered
	}
	if before.HasNonAIFallback != after.HasNonAIFallback {
		oldMap["has_non_ai_fallback"] = before.HasNonAIFallback
		newMap["has_non_ai_fallback"] = after.HasNonAIFallback
	}
	addStr("functional_state", string(before.FunctionalState), string(after.FunctionalState))
	if len(oldMap) == 0 {
		return `{"changed":false}`, `{"changed":false}`, nil
	}
	oldJSON, err := encodeCanonicalAuditJSON(oldMap)
	if err != nil {
		return "", "", err
	}
	newJSON, err := encodeCanonicalAuditJSON(newMap)
	if err != nil {
		return "", "", err
	}
	return oldJSON, newJSON, nil
}

func sanitizeDependenciesForAudit(deps []Dependency) []map[string]any {
	out := make([]map[string]any, len(deps))
	for i, d := range deps {
		out[i] = map[string]any{
			"kind":               scrubAuditValue(d.Kind),
			"ref_id":             scrubAuditValue(d.RefID),
			"version_constraint": scrubAuditValue(d.VersionConstraint),
			"is_optional":        d.IsOptional,
			"health_status":      scrubAuditValue(d.HealthStatus),
			"purpose":            scrubAuditValue(d.Purpose),
			"is_masked":          d.IsMasked,
		}
	}
	return out
}

func sanitizeProviderRefsForAudit(refs []ProviderReference) []map[string]any {
	out := make([]map[string]any, len(refs))
	for i, r := range refs {
		out[i] = map[string]any{
			"provider_id":   scrubAuditValue(r.ProviderID),
			"provider_type": scrubAuditValue(r.ProviderType),
			"freshness":     scrubAuditValue(r.Freshness),
		}
	}
	return out
}

func sanitizeConsumersForAudit(consumers []Consumer) []map[string]any {
	out := make([]map[string]any, len(consumers))
	for i, c := range consumers {
		out[i] = map[string]any{
			"consumer_type": scrubAuditValue(c.ConsumerType),
			"consumer_ref":  scrubAuditValue(c.ConsumerRef),
		}
	}
	return out
}

func sanitizeParametersForStructuredAudit(params []Parameter) []map[string]any {
	san := newOutputSanitizer(nil, nil, false, nil)
	out := make([]map[string]any, len(params))
	for i, p := range params {
		var defVal any
		if p.DefaultValue != nil {
			if looksLikeSensitiveParamName(p.Name) || NormalizeFunctionalType(p.Type) == FunctionalTypeSecretRef {
				defVal = map[string]any{"masked": true, "value": "[REDACTED]"}
			} else if s, ok := p.DefaultValue.(string); ok {
				defVal = scrubAuditValue(s)
			} else {
				defVal = san.sanitizeAny(deepCopyValue(p.DefaultValue), 0)
			}
		}
		out[i] = map[string]any{
			"name":          scrubAuditValue(p.Name),
			"type":          scrubAuditValue(p.Type),
			"required":      p.Required,
			"description":   scrubAuditValue(p.Description),
			"default_value": defVal,
		}
	}
	return out
}

func sanitizeOperationsForStructuredAudit(ops []ToolOperation) []map[string]any {
	out := make([]map[string]any, len(ops))
	for i, op := range ops {
		out[i] = map[string]any{
			"operation_id":      scrubAuditValue(op.OperationID),
			"name":              scrubAuditValue(op.Name),
			"description":       scrubAuditValue(op.Description),
			"is_idempotent":     op.IsIdempotent,
			"parameters":        sanitizeParametersForStructuredAudit(op.Parameters),
			"output_parameters": sanitizeParametersForStructuredAudit(op.OutputParameters),
			"side_effect_context": map[string]any{
				"has_side_effects": op.SideEffectContext.HasSideEffects,
				"mutation_scope":   scrubAuditValue(op.SideEffectContext.MutationScope),
				"is_reversible":    op.SideEffectContext.IsReversible,
				"description":      scrubAuditValue(op.SideEffectContext.Description),
			},
		}
	}
	return out
}

func buildStructuredDraftToolAuditDiff(before, after *ToolDefinition) (string, string, error) {
	if before == nil || after == nil {
		return "", "", nil
	}
	oldMap := make(map[string]any)
	newMap := make(map[string]any)
	addStr := func(field, oldVal, newVal string) {
		if oldVal != newVal {
			oldMap[field] = scrubAuditValue(oldVal)
			newMap[field] = scrubAuditValue(newVal)
		}
	}
	if before.FunctionalState != after.FunctionalState {
		oldMap["functional_state"] = string(before.FunctionalState)
		newMap["functional_state"] = string(after.FunctionalState)
	}
	addStr("name", before.Name, after.Name)
	addStr("display_name", before.DisplayName, after.DisplayName)
	addStr("description", before.Description, after.Description)
	addStr("purpose", before.Purpose, after.Purpose)
	if before.Owner != after.Owner {
		oldMap["owner"] = ownerAuditMap(before.Owner)
		newMap["owner"] = ownerAuditMap(after.Owner)
	}
	addStr("execution_nature", string(before.ExecutionNature), string(after.ExecutionNature))
	if before.Boundary != after.Boundary {
		oldMap["boundary"] = before.Boundary
		newMap["boundary"] = after.Boundary
	}
	if before.ActionClass != after.ActionClass {
		oldMap["action_class"] = int(before.ActionClass)
		newMap["action_class"] = int(after.ActionClass)
	}
	addStr("risk_classification", string(before.RiskClassification), string(after.RiskClassification))
	if before.SideEffects != after.SideEffects {
		oldMap["side_effects"] = map[string]any{
			"has_side_effects": before.SideEffects.HasSideEffects,
			"mutation_scope":   scrubAuditValue(before.SideEffects.MutationScope),
			"is_reversible":    before.SideEffects.IsReversible,
			"description":      scrubAuditValue(before.SideEffects.Description),
		}
		newMap["side_effects"] = map[string]any{
			"has_side_effects": after.SideEffects.HasSideEffects,
			"mutation_scope":   scrubAuditValue(after.SideEffects.MutationScope),
			"is_reversible":    after.SideEffects.IsReversible,
			"description":      scrubAuditValue(after.SideEffects.Description),
		}
	}
	if !equalStringSlicesIgnoreNil(before.SupportedOperations, after.SupportedOperations) {
		oldMap["supported_operations"] = scrubAuditStringSlice(before.SupportedOperations)
		newMap["supported_operations"] = scrubAuditStringSlice(after.SupportedOperations)
	}
	if !equalSliceIgnoreNil(before.Operations, after.Operations) {
		oldMap["operations"] = sanitizeOperationsForStructuredAudit(before.Operations)
		newMap["operations"] = sanitizeOperationsForStructuredAudit(after.Operations)
	}
	if !equalSliceIgnoreNil(before.Parameters, after.Parameters) {
		oldMap["parameters"] = sanitizeParametersForStructuredAudit(before.Parameters)
		newMap["parameters"] = sanitizeParametersForStructuredAudit(after.Parameters)
	}
	if !equalSliceIgnoreNil(before.OutputParameters, after.OutputParameters) {
		oldMap["output_parameters"] = sanitizeParametersForStructuredAudit(before.OutputParameters)
		newMap["output_parameters"] = sanitizeParametersForStructuredAudit(after.OutputParameters)
	}
	if !equalSliceIgnoreNil(before.Dependencies, after.Dependencies) {
		oldMap["dependencies"] = sanitizeDependenciesForAudit(before.Dependencies)
		newMap["dependencies"] = sanitizeDependenciesForAudit(after.Dependencies)
	}
	if !equalSliceIgnoreNil(before.ProviderRefs, after.ProviderRefs) {
		oldMap["provider_refs"] = sanitizeProviderRefsForAudit(before.ProviderRefs)
		newMap["provider_refs"] = sanitizeProviderRefsForAudit(after.ProviderRefs)
	}
	if !equalSliceIgnoreNil(before.Consumers, after.Consumers) {
		oldMap["consumers"] = sanitizeConsumersForAudit(before.Consumers)
		newMap["consumers"] = sanitizeConsumersForAudit(after.Consumers)
	}
	if !equalStringSlicesIgnoreNil(before.Limitations, after.Limitations) {
		oldMap["limitations"] = scrubAuditStringSlice(before.Limitations)
		newMap["limitations"] = scrubAuditStringSlice(after.Limitations)
	}
	if len(oldMap) == 0 {
		return `{"changed":false}`, `{"changed":false}`, nil
	}
	oldJSON, err := encodeCanonicalAuditJSON(oldMap)
	if err != nil {
		return "", "", err
	}
	newJSON, err := encodeCanonicalAuditJSON(newMap)
	if err != nil {
		return "", "", err
	}
	return oldJSON, newJSON, nil
}

// computeToolDependenciesDigest returns a canonical SHA-256 digest over a ToolDefinition's
// normalized Dependencies and ProviderRefs so runtime health proofs cannot survive dependency changes (STD-09).
func computeToolDependenciesDigest(tool *ToolDefinition) string {
	if tool == nil {
		return ""
	}
	records := make([]string, 0, len(tool.Dependencies)+len(tool.ProviderRefs))
	for _, d := range tool.Dependencies {
		k := strings.ToLower(strings.TrimSpace(d.Kind))
		if mapped := mapToolDepKindToStudioKind(k); mapped != "" {
			k = string(mapped)
		}
		records = append(records, fmt.Sprintf("dep|%s|%s|%s|%t",
			k, strings.TrimSpace(d.RefID), strings.TrimSpace(d.VersionConstraint), d.IsOptional))
	}
	for _, p := range tool.ProviderRefs {
		k := strings.ToLower(strings.TrimSpace(p.ProviderType))
		if mapped := mapToolDepKindToStudioKind(k); mapped != "" {
			k = string(mapped)
		}
		records = append(records, fmt.Sprintf("prov|%s|%s",
			k, strings.TrimSpace(p.ProviderID)))
	}
	sort.Strings(records)
	h := sha256.New()
	h.Write([]byte("tool-deps-v1\x00"))
	for _, rec := range records {
		h.Write([]byte(rec))
		h.Write([]byte{0})
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil))
}
