// Package studiocatalog implements CAP-STD-012 — Skill Input, Output and Parameter Contract
// conforming strictly to cmdr-product-spec/09-cmdr-studio/capabilities/cap-std-012-skill-input-output-and-parameter-contract.md,
// OBJ-SKILL (cmdr-product-spec/05-domain-model/objects/skill.md), STD-SKL-001,
// REQ-PROD-006, REQ-PROD-016, REQ-OBJ-009, and REQ-SEC-001.
//
// Core invariants:
//   - Functional I/O contract only: no final JSON Schema, runtime serializer, or automatic Workflow binding (§4, §24, §26).
//   - Missing required Skill inputs fail explicitly with zero invented default values (§14, §25 Given 1).
//   - Secret Reference bindings expose opaque ref and Settings owner ONLY (*** masked); raw secrets are never displayed, logged, or persisted (§4, §15, §20, §25 Given 2).
//   - Deterministic AI-off validation and manual mapping suggestion remain fully functional (§13, §25 Given 3, REQ-PROD-016).
//   - Tool input mappings NEVER inherit Tool invocation permissions; consumer output mappings NEVER auto-promote outputs (§4, §16).
//   - All 5 REQ-PROD-006 execution verbs remain permanently blocked with HTTP 400 execution-blocked.
package studiocatalog

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	maxInMemorySkillIOAudit = 2048
	maxSkillIOMappings      = 64
)

// -------------------------------------------------------------------------
// CAP-STD-012 §14: Canonical 6 Functional States
// -------------------------------------------------------------------------

// SkillIOState enumerates the exact 6 canonical CAP-STD-012 §14 functional states.
type SkillIOState string

const (
	SkillIOStateUnvalidated        SkillIOState = "unvalidated"
	SkillIOStateValid              SkillIOState = "valid"
	SkillIOStateInvalid            SkillIOState = "invalid"
	SkillIOStateMissingInput       SkillIOState = "missing-input"
	SkillIOStateRestrictedInput    SkillIOState = "restricted-input"
	SkillIOStateIncompatibleOutput SkillIOState = "incompatible-output"
)

// IsValid reports whether s is one of the 6 canonical CAP-STD-012 §14 functional states.
func (s SkillIOState) IsValid() bool {
	switch s {
	case SkillIOStateUnvalidated, SkillIOStateValid, SkillIOStateInvalid,
		SkillIOStateMissingInput, SkillIOStateRestrictedInput, SkillIOStateIncompatibleOutput:
		return true
	default:
		return false
	}
}

func skillIOStateRank(s SkillIOState) int {
	switch s {
	case SkillIOStateRestrictedInput:
		return 5
	case SkillIOStateMissingInput:
		return 4
	case SkillIOStateIncompatibleOutput:
		return 3
	case SkillIOStateInvalid:
		return 2
	case SkillIOStateUnvalidated:
		return 1
	case SkillIOStateValid:
		return 0
	default:
		return 2
	}
}

func mergeSkillIOState(cur, cand SkillIOState) SkillIOState {
	if skillIOStateRank(cand) > skillIOStateRank(cur) {
		return cand
	}
	return cur
}

// -------------------------------------------------------------------------
// CAP-STD-012 §1, §10, §11, §16: Functional Tool Input & Consumer Output Mappings
// -------------------------------------------------------------------------

// SkillIOMappingSourceKind identifies how a Skill input mapping feeds a referenced Tool parameter.
type SkillIOMappingSourceKind string

const (
	SkillIOMappingSourceSkillInput SkillIOMappingSourceKind = "skill-input"
	SkillIOMappingSourceSecretRef  SkillIOMappingSourceKind = "secret-ref"
	SkillIOMappingSourceEntityRef  SkillIOMappingSourceKind = "entity-ref"
	SkillIOMappingSourceAssetRef   SkillIOMappingSourceKind = "asset-ref"
	SkillIOMappingSourceLiteral    SkillIOMappingSourceKind = "literal"
)

// IsValid reports whether k is a canonical SkillIOMappingSourceKind.
func (k SkillIOMappingSourceKind) IsValid() bool {
	switch k {
	case SkillIOMappingSourceSkillInput, SkillIOMappingSourceSecretRef,
		SkillIOMappingSourceEntityRef, SkillIOMappingSourceAssetRef, SkillIOMappingSourceLiteral:
		return true
	default:
		return false
	}
}

// SkillToolInputMapping maps a conceptual Skill input or opaque reference to a pinned Tool input parameter.
// Referencing a Tool parameter NEVER inherits Tool invocation permissions and NEVER accepts raw secrets.
type SkillToolInputMapping struct {
	ToolID              string                   `json:"tool_id"`
	ToolVersion         string                   `json:"tool_version"`
	TargetParameter     string                   `json:"target_parameter"`
	SourceKind          SkillIOMappingSourceKind `json:"source_kind"`
	SkillInputName      string                   `json:"skill_input_name,omitempty"`
	LiteralValue        any                      `json:"literal_value,omitempty"`
	SecretRef           *SecretReference         `json:"secret_ref,omitempty"`
	EntityRef           *EntityReference         `json:"entity_ref,omitempty"`
	QueryAssetRef       *QueryAssetReference     `json:"query_asset_ref,omitempty"`
	Required            bool                     `json:"required"`
	IsSensitive         bool                     `json:"is_sensitive,omitempty"`
	Description         string                   `json:"description,omitempty"`
	ToolInvokeInherited bool                     `json:"tool_invoke_inherited"` // Always false
}

// Clone returns a deep, sanitized copy of SkillToolInputMapping.
func (m SkillToolInputMapping) Clone() SkillToolInputMapping {
	cp := m
	cp.LiteralValue = deepCopyValue(m.LiteralValue)
	if m.SecretRef != nil {
		sr := *m.SecretRef
		sr.Mask()
		cp.SecretRef = &sr
	}
	if m.EntityRef != nil {
		er := *m.EntityRef
		cp.EntityRef = &er
	}
	if m.QueryAssetRef != nil {
		qr := *m.QueryAssetRef
		cp.QueryAssetRef = &qr
	}
	sanitizeSkillToolInputMapping(&cp)
	return cp
}

func sanitizeSkillToolInputMapping(m *SkillToolInputMapping) {
	if m == nil {
		return
	}
	m.ToolInvokeInherited = false
	m.Description = redactOutputText(m.Description, nil)
	sensitive := m.IsSensitive ||
		m.SourceKind == SkillIOMappingSourceSecretRef ||
		m.SecretRef != nil ||
		looksLikeSensitiveParamName(m.TargetParameter) ||
		looksLikeSensitiveParamName(m.SkillInputName)
	if sensitive {
		m.IsSensitive = true
		if m.LiteralValue != nil {
			m.LiteralValue = "***"
		}
		if m.SecretRef != nil {
			m.SecretRef.Mask()
		}
	}
}

func cloneSkillToolInputMappings(in []SkillToolInputMapping) []SkillToolInputMapping {
	if in == nil {
		return nil
	}
	out := make([]SkillToolInputMapping, len(in))
	for i, m := range in {
		out[i] = m.Clone()
	}
	return out
}

func sanitizeSkillToolInputMappingsInPlace(in []SkillToolInputMapping) {
	for i := range in {
		sanitizeSkillToolInputMapping(&in[i])
	}
}

// MarshalJSON enforces Settings-owner opaque masking and non-inheritance on every JSON emission.
func (m SkillToolInputMapping) MarshalJSON() ([]byte, error) {
	type alias SkillToolInputMapping
	cp := m.Clone()
	return json.Marshal(alias(cp))
}

// String prevents raw secret values from ever leaking into logs.
func (m SkillToolInputMapping) String() string {
	cp := m.Clone()
	val := cp.LiteralValue
	if cp.IsSensitive {
		val = "***"
	}
	return fmt.Sprintf("SkillToolInputMapping{Tool:%s@%s, Target:%q, Source:%q, SkillInput:%q, Value:%v, SecretRef:%v, ToolInvokeInherited:false}",
		cp.ToolID, cp.ToolVersion, cp.TargetParameter, cp.SourceKind, cp.SkillInputName, val, cp.SecretRef)
}

// GoString prevents raw secret values from leaking via %#v.
func (m SkillToolInputMapping) GoString() string {
	return m.String()
}

// SkillConsumerOutputMapping maps a conceptual Skill output to a consumer product field while
// preserving Skill semantics and forbidding automatic promotion to Incidents, Findings, or Results.
type SkillConsumerOutputMapping struct {
	SkillOutputName       string `json:"skill_output_name"`
	ConsumerProduct       string `json:"consumer_product"`
	ConsumerField         string `json:"consumer_field"`
	FunctionalType        string `json:"functional_type,omitempty"`
	SourceToolID          string `json:"source_tool_id,omitempty"`
	SourceToolVersion     string `json:"source_tool_version,omitempty"`
	SourceToolOutputField string `json:"source_tool_output_field,omitempty"`
	Required              bool   `json:"required"`
	IsSensitive           bool   `json:"is_sensitive,omitempty"`
	Description           string `json:"description,omitempty"`
	AutoPromoted          bool   `json:"auto_promoted"` // Always false
}

// Clone returns a sanitized copy of SkillConsumerOutputMapping.
func (m SkillConsumerOutputMapping) Clone() SkillConsumerOutputMapping {
	cp := m
	sanitizeSkillConsumerOutputMapping(&cp)
	return cp
}

func sanitizeSkillConsumerOutputMapping(m *SkillConsumerOutputMapping) {
	if m == nil {
		return
	}
	m.AutoPromoted = false
	m.Description = redactOutputText(m.Description, nil)
	if m.IsSensitive ||
		looksLikeSensitiveParamName(m.SkillOutputName) ||
		looksLikeSensitiveParamName(m.ConsumerField) ||
		looksLikeSensitiveParamName(m.SourceToolOutputField) {
		m.IsSensitive = true
	}
}

func cloneSkillConsumerOutputMappings(in []SkillConsumerOutputMapping) []SkillConsumerOutputMapping {
	if in == nil {
		return nil
	}
	out := make([]SkillConsumerOutputMapping, len(in))
	for i, m := range in {
		out[i] = m.Clone()
	}
	return out
}

func sanitizeSkillConsumerOutputMappingsInPlace(in []SkillConsumerOutputMapping) {
	for i := range in {
		sanitizeSkillConsumerOutputMapping(&in[i])
	}
}

// MarshalJSON clamps AutoPromoted=false and scrubs descriptions on every serialization.
func (m SkillConsumerOutputMapping) MarshalJSON() ([]byte, error) {
	type alias SkillConsumerOutputMapping
	cp := m.Clone()
	return json.Marshal(alias(cp))
}

// -------------------------------------------------------------------------
// CAP-STD-012 Projections, Requests & Responses
// -------------------------------------------------------------------------

// SkillIOParameterView projects a conceptual Skill input or output parameter for Class 0 inspection.
type SkillIOParameterView struct {
	Name            string         `json:"name"`
	FunctionalType  FunctionalType `json:"functional_type"`
	Required        bool           `json:"required"`
	IsSensitive     bool           `json:"is_sensitive"`
	SecretOwner     string         `json:"secret_owner,omitempty"` // "Settings" for secret-ref
	Description     string         `json:"description,omitempty"`
	MaskedDefault   any            `json:"masked_default,omitempty"`
	MappedToTools   []string       `json:"mapped_to_tools,omitempty"`
	MappedConsumers []string       `json:"mapped_consumers,omitempty"`
}

// SkillIOSecretRefView exposes ONLY opaque Secret Reference metadata and Settings ownership (§25 Given 2).
type SkillIOSecretRefView struct {
	ParameterName string    `json:"parameter_name"`
	MappingTarget string    `json:"mapping_target,omitempty"`
	RefID         string    `json:"ref_id"`
	Owner         string    `json:"owner"` // Always "Settings"
	TenantID      string    `json:"tenant_id"`
	EnvironmentID string    `json:"environment_id,omitempty"`
	SecretType    string    `json:"secret_type,omitempty"`
	IsMasked      bool      `json:"is_masked"`    // Always true
	MaskedValue   string    `json:"masked_value"` // Always "***"
	AuthStatus    string    `json:"auth_status"`  // "authorized", "restricted", "revoked-or-expired", "unverified"
	SecretVersion uint64    `json:"secret_version,omitempty"`
	ExpiresAt     time.Time `json:"expires_at,omitempty"`
}

// MarshalJSON locks Settings ownership and opaque masking on SkillIOSecretRefView.
func (v SkillIOSecretRefView) MarshalJSON() ([]byte, error) {
	type alias SkillIOSecretRefView
	cp := alias(v)
	cp.Owner = "Settings"
	cp.IsMasked = true
	cp.MaskedValue = "***"
	return json.Marshal(cp)
}

// SkillIOIssue identifies the exact field or mapping issue without exposing any raw secret value (§15, §22).
type SkillIOIssue struct {
	Field      string       `json:"field"`
	MappingRef string       `json:"mapping_ref,omitempty"`
	Code       string       `json:"code"`
	Severity   string       `json:"severity"` // "error", "warning"
	State      SkillIOState `json:"state"`
	Message    string       `json:"message"`
}

// MarshalJSON scrubs any accidental secret-like patterns from diagnostic messages.
func (i SkillIOIssue) MarshalJSON() ([]byte, error) {
	type alias SkillIOIssue
	cp := alias(i)
	cp.Message = redactOutputText(cp.Message, nil)
	return json.Marshal(cp)
}

// SkillIOContractView is the Class 0 read-only CAP-STD-012 I/O contract projection.
type SkillIOContractView struct {
	SkillID                        string                       `json:"skill_id"`
	SkillVersion                   string                       `json:"skill_version"`
	DisplayName                    string                       `json:"display_name"`
	TenantID                       string                       `json:"tenant_id"`
	EnvironmentID                  string                       `json:"environment_id,omitempty"`
	SkillFunctionalState           SkillFunctionalState         `json:"skill_functional_state"`
	State                          SkillIOState                 `json:"state"`
	UIState                        string                       `json:"ui_state"` // "ready", "partial", "error"
	Inputs                         []SkillIOParameterView       `json:"inputs"`
	Outputs                        []SkillIOParameterView       `json:"outputs"`
	ToolInputMappings              []SkillToolInputMapping      `json:"tool_input_mappings"`
	ConsumerOutputMappings         []SkillConsumerOutputMapping `json:"consumer_output_mappings"`
	SecretReferences               []SkillIOSecretRefView       `json:"secret_references"`
	Issues                         []SkillIOIssue               `json:"issues,omitempty"`
	FunctionalContractOnly         bool                         `json:"functional_contract_only"`          // Always true
	TechnicalFormatDeferred        bool                         `json:"technical_format_deferred"`         // Always true
	ToolInvokePermissionsInherited bool                         `json:"tool_invoke_permissions_inherited"` // Always false
	InheritedToolInvokePermissions []string                     `json:"inherited_tool_invoke_permissions"` // Always []
	AutoPromotionForbidden         bool                         `json:"auto_promotion_forbidden"`          // Always true
	WorkflowBindingAutomatic       bool                         `json:"workflow_binding_automatic"`        // Always false
	RawSecretsAllowed              bool                         `json:"raw_secrets_allowed"`               // Always false
	DeterministicEvaluated         bool                         `json:"deterministic_evaluated"`           // Always true
	AIRequired                     bool                         `json:"ai_required"`                       // Always false
	IsExecutable                   bool                         `json:"is_executable"`                     // Always false
	DeploymentDeferredSTD4         bool                         `json:"deployment_deferred_std4"`          // Always true
	CorrelationID                  string                       `json:"correlation_id"`
	EvaluatedAt                    time.Time                    `json:"evaluated_at"`
}

// MarshalJSON locks all CAP-STD-012 non-execution, non-secret, and functional-only invariants.
func (v SkillIOContractView) MarshalJSON() ([]byte, error) {
	type alias SkillIOContractView
	safe := alias(v)
	safe.ToolInputMappings = cloneSkillToolInputMappings(v.ToolInputMappings)
	safe.ConsumerOutputMappings = cloneSkillConsumerOutputMappings(v.ConsumerOutputMappings)
	safe.FunctionalContractOnly = true
	safe.TechnicalFormatDeferred = true
	safe.ToolInvokePermissionsInherited = false
	safe.InheritedToolInvokePermissions = []string{}
	safe.AutoPromotionForbidden = true
	safe.WorkflowBindingAutomatic = false
	safe.RawSecretsAllowed = false
	safe.DeterministicEvaluated = true
	safe.AIRequired = false
	safe.IsExecutable = false
	safe.DeploymentDeferredSTD4 = true
	return json.Marshal(safe)
}

// InspectSkillIOContractRequest requests Class 0 Skill I/O contract inspection.
type InspectSkillIOContractRequest struct {
	TenantRef     string `json:"tenant_ref"`
	EnvironmentID string `json:"environment_id,omitempty"`
	SkillID       string `json:"skill_id"`
	Version       string `json:"version,omitempty"`
	CorrelationID string `json:"correlation_id,omitempty"`
	SkipAudit     bool   `json:"-"` // Internal-only for passive GET hydration
}

// ValidateSkillIOBindingsRequest executes Class 1 deterministic AI-off Skill I/O binding validation.
type ValidateSkillIOBindingsRequest struct {
	TenantRef         string         `json:"tenant_ref"`
	EnvironmentID     string         `json:"environment_id,omitempty"`
	SkillID           string         `json:"skill_id"`
	Version           string         `json:"version,omitempty"`
	ConsumerProduct   string         `json:"consumer_product,omitempty"`
	ConsumerObjectRef string         `json:"consumer_object_ref,omitempty"`
	Bindings          []InputBinding `json:"bindings,omitempty"`
	AIEnabled         bool           `json:"ai_enabled,omitempty"`
	CorrelationID     string         `json:"correlation_id,omitempty"`
	SkipAudit         bool           `json:"-"` // Internal-only
}

// SkillValidatedToolMapping represents a validated, non-inheriting Tool input mapping ref (§16, §17).
type SkillValidatedToolMapping struct {
	ToolID              string                   `json:"tool_id"`
	ToolVersion         string                   `json:"tool_version"`
	TargetParameter     string                   `json:"target_parameter"`
	SourceKind          SkillIOMappingSourceKind `json:"source_kind"`
	SkillInputName      string                   `json:"skill_input_name,omitempty"`
	RefID               string                   `json:"ref_id,omitempty"`
	Owner               string                   `json:"owner,omitempty"` // "Settings" for secret-ref
	MaskedValue         any                      `json:"masked_value,omitempty"`
	IsMasked            bool                     `json:"is_masked"`
	Valid               bool                     `json:"valid"`
	State               SkillIOState             `json:"state"`
	ToolInvokeInherited bool                     `json:"tool_invoke_inherited"` // Always false
}

// MarshalJSON locks non-inheritance and Settings masking on validated Tool mappings.
func (m SkillValidatedToolMapping) MarshalJSON() ([]byte, error) {
	type alias SkillValidatedToolMapping
	cp := alias(m)
	cp.ToolInvokeInherited = false
	if cp.SourceKind == SkillIOMappingSourceSecretRef || cp.IsMasked || looksLikeSensitiveParamName(cp.TargetParameter) || looksLikeSensitiveParamName(cp.SkillInputName) {
		cp.IsMasked = true
		if cp.MaskedValue != nil {
			cp.MaskedValue = "***"
		}
		if cp.SourceKind == SkillIOMappingSourceSecretRef {
			cp.Owner = "Settings"
		}
	}
	return json.Marshal(cp)
}

// SkillIOValidationResult returns the complete Class 1 deterministic CAP-STD-012 validation verdict.
type SkillIOValidationResult struct {
	SkillID                        string                       `json:"skill_id"`
	SkillVersion                   string                       `json:"skill_version"`
	TenantID                       string                       `json:"tenant_id"`
	EnvironmentID                  string                       `json:"environment_id,omitempty"`
	ConsumerProduct                string                       `json:"consumer_product,omitempty"`
	ConsumerObjectRef              string                       `json:"consumer_object_ref,omitempty"`
	Valid                          bool                         `json:"valid"`
	State                          SkillIOState                 `json:"state"`
	UIState                        string                       `json:"ui_state"` // "ready", "partial", "error"
	ValidatedBindings              []ValidatedBinding           `json:"validated_bindings"`
	ValidatedToolMappings          []SkillValidatedToolMapping  `json:"validated_tool_mappings"`
	OutputMappings                 []SkillConsumerOutputMapping `json:"output_mappings"`
	SecretReferences               []SkillIOSecretRefView       `json:"secret_references"`
	MaskedParameters               []string                     `json:"masked_parameters"`
	MissingInputs                  []string                     `json:"missing_inputs,omitempty"`
	RestrictedInputs               []string                     `json:"restricted_inputs,omitempty"`
	IncompatibleOutputs            []string                     `json:"incompatible_outputs,omitempty"`
	Issues                         []SkillIOIssue               `json:"issues,omitempty"`
	DefaultInvented                bool                         `json:"default_invented"`                  // Always false (§25 Given 1)
	SecretAuthorityVerified        bool                         `json:"secret_authority_verified"`         // True when all active secret refs verified live
	FunctionalContractOnly         bool                         `json:"functional_contract_only"`          // Always true
	TechnicalFormatDeferred        bool                         `json:"technical_format_deferred"`         // Always true
	DeterministicValidationUsed    bool                         `json:"deterministic_validation_used"`     // Always true
	AIUsed                         bool                         `json:"ai_used"`                           // Always false
	CorePathFunctionalWithAIOff    bool                         `json:"core_path_functional_with_ai_off"`  // Always true
	ToolInvokePermissionsInherited bool                         `json:"tool_invoke_permissions_inherited"` // Always false
	InheritedToolInvokePermissions []string                     `json:"inherited_tool_invoke_permissions"` // Always []
	AutoPromotionForbidden         bool                         `json:"auto_promotion_forbidden"`          // Always true
	WorkflowBindingAutomatic       bool                         `json:"workflow_binding_automatic"`        // Always false
	RawSecretsAllowed              bool                         `json:"raw_secrets_allowed"`               // Always false
	IsExecutable                   bool                         `json:"is_executable"`                     // Always false
	CorrelationID                  string                       `json:"correlation_id"`
	ValidatedAt                    time.Time                    `json:"validated_at"`
}

// MarshalJSON locks all CAP-STD-012 invariants on validation responses.
func (r SkillIOValidationResult) MarshalJSON() ([]byte, error) {
	type alias SkillIOValidationResult
	safe := alias(r)
	safe.OutputMappings = cloneSkillConsumerOutputMappings(r.OutputMappings)
	safe.DefaultInvented = false
	safe.FunctionalContractOnly = true
	safe.TechnicalFormatDeferred = true
	safe.DeterministicValidationUsed = true
	safe.AIUsed = false
	safe.CorePathFunctionalWithAIOff = true
	safe.ToolInvokePermissionsInherited = false
	safe.InheritedToolInvokePermissions = []string{}
	safe.AutoPromotionForbidden = true
	safe.WorkflowBindingAutomatic = false
	safe.RawSecretsAllowed = false
	safe.IsExecutable = false
	return json.Marshal(safe)
}

// SuggestSkillIOMappingsRequest requests Class 1 deterministic AI-off mapping suggestions (§13, §25 Given 3).
type SuggestSkillIOMappingsRequest struct {
	TenantRef       string   `json:"tenant_ref"`
	EnvironmentID   string   `json:"environment_id,omitempty"`
	SkillID         string   `json:"skill_id"`
	Version         string   `json:"version,omitempty"`
	ConsumerProduct string   `json:"consumer_product,omitempty"`
	AvailableFields []string `json:"available_fields,omitempty"`
	AIEnabled       bool     `json:"ai_enabled,omitempty"`
	CorrelationID   string   `json:"correlation_id,omitempty"`
	SkipAudit       bool     `json:"-"` // Internal-only
}

// SkillIOMappingSuggestion describes one deterministic mapping candidate without automatic binding.
type SkillIOMappingSuggestion struct {
	Direction         string         `json:"direction"` // "consumer-to-skill-input", "skill-input-to-tool-input", "tool-output-to-skill-output", "skill-output-to-consumer"
	SourceRef         string         `json:"source_ref"`
	TargetRef         string         `json:"target_ref"`
	FunctionalType    FunctionalType `json:"functional_type"`
	RequiresSecretRef bool           `json:"requires_secret_ref,omitempty"`
	SecretOwner       string         `json:"secret_owner,omitempty"` // "Settings" when RequiresSecretRef
	Confidence        float64        `json:"confidence"`
	Reason            string         `json:"reason"`
	Applied           bool           `json:"applied"` // Always false (manual designer opt-in required)
}

// SkillIOMappingSuggestionResult returns deterministic AI-free mapping suggestions (§13, §25 Given 3).
type SkillIOMappingSuggestionResult struct {
	SkillID                     string                     `json:"skill_id"`
	SkillVersion                string                     `json:"skill_version"`
	ConsumerProduct             string                     `json:"consumer_product,omitempty"`
	Suggestions                 []SkillIOMappingSuggestion `json:"suggestions"`
	DeterministicMethod         string                     `json:"deterministic_method"`
	DeterministicOnly           bool                       `json:"deterministic_only"`               // Always true
	AIUsed                      bool                       `json:"ai_used"`                          // Always false
	CorePathFunctionalWithAIOff bool                       `json:"core_path_functional_with_ai_off"` // Always true
	ManualMappingSupported      bool                       `json:"manual_mapping_supported"`         // Always true
	WorkflowBindingAutomatic    bool                       `json:"workflow_binding_automatic"`       // Always false
	AutoPromotionForbidden      bool                       `json:"auto_promotion_forbidden"`         // Always true
	IsExecutable                bool                       `json:"is_executable"`                    // Always false
	CorrelationID               string                     `json:"correlation_id"`
	GeneratedAt                 time.Time                  `json:"generated_at"`
}

// MarshalJSON locks deterministic, AI-off, non-automatic invariants on suggestions.
func (r SkillIOMappingSuggestionResult) MarshalJSON() ([]byte, error) {
	type alias SkillIOMappingSuggestionResult
	safe := alias(r)
	safe.DeterministicOnly = true
	safe.AIUsed = false
	safe.CorePathFunctionalWithAIOff = true
	safe.ManualMappingSupported = true
	safe.WorkflowBindingAutomatic = false
	safe.AutoPromotionForbidden = true
	safe.IsExecutable = false
	return json.Marshal(safe)
}

// UpdateSkillIOMappingsDraftRequest performs Class 2 draft Skill I/O contract & mapping edits with CAS.
// Forbidden §4 fields (JSONSchema, RuntimeSerializer, AutoBindWorkflow, AllowAutoPromotion, RawSecret)
// are recognized SOLELY to reject technical-format/auto-binding/raw-secret violations fail-closed!
type UpdateSkillIOMappingsDraftRequest struct {
	TenantRef                   string                       `json:"tenant_ref"`
	EnvironmentID               string                       `json:"environment_id,omitempty"`
	SkillID                     string                       `json:"skill_id"`
	ExpectedRevision            uint64                       `json:"expected_revision"`
	InputSchema                 []Parameter                  `json:"input_schema,omitempty"`
	ClearInputSchema            bool                         `json:"clear_input_schema,omitempty"`
	OutputSchema                []Parameter                  `json:"output_schema,omitempty"`
	ClearOutputSchema           bool                         `json:"clear_output_schema,omitempty"`
	ToolInputMappings           []SkillToolInputMapping      `json:"tool_input_mappings,omitempty"`
	ClearToolInputMappings      bool                         `json:"clear_tool_input_mappings,omitempty"`
	ConsumerOutputMappings      []SkillConsumerOutputMapping `json:"consumer_output_mappings,omitempty"`
	ClearConsumerOutputMappings bool                         `json:"clear_consumer_output_mappings,omitempty"`
	Reason                      string                       `json:"reason"`
	CorrelationID               string                       `json:"correlation_id,omitempty"`

	// Forbidden CAP-STD-012 §4 payload fields — non-empty/true values ALWAYS fail closed with 400!
	JSONSchema         any    `json:"json_schema,omitempty"`
	RuntimeSerializer  string `json:"runtime_serializer,omitempty"`
	AutoBindWorkflow   bool   `json:"auto_bind_workflow,omitempty"`
	AllowAutoPromotion bool   `json:"allow_auto_promotion,omitempty"`
	RawSecret          string `json:"raw_secret,omitempty"`
}

// SkillIOChangeDelta captures exact added, removed, and changed I/O mapping refs for §20 audit provenance.
type SkillIOChangeDelta struct {
	AddedRefs   []string `json:"added_refs,omitempty"`
	RemovedRefs []string `json:"removed_refs,omitempty"`
	ChangedRefs []string `json:"changed_refs,omitempty"`
}

// UpdateSkillIOMappingsDraftResult returns the updated Skill, exact §20 delta, and post-edit I/O contract view.
type UpdateSkillIOMappingsDraftResult struct {
	Skill                   *SkillDefinition     `json:"skill"`
	Delta                   SkillIOChangeDelta   `json:"delta"`
	Contract                *SkillIOContractView `json:"contract"`
	FunctionalContractOnly  bool                 `json:"functional_contract_only"`
	TechnicalFormatDeferred bool                 `json:"technical_format_deferred"`
	RawSecretsAllowed       bool                 `json:"raw_secrets_allowed"`
	IsExecutable            bool                 `json:"is_executable"`
	CorrelationID           string               `json:"correlation_id"`
	UpdatedAt               time.Time            `json:"updated_at"`
}

// SkillIOAuditRecord captures CAP-STD-012 §20 provenance without ever recording raw sensitive values.
type SkillIOAuditRecord struct {
	EventID          string    `json:"event_id"`
	Action           string    `json:"action"` // "inspect-skill-io", "validate-skill-io", "suggest-skill-io", "update-skill-io"
	TenantID         string    `json:"tenant_id"`
	EnvironmentID    string    `json:"environment_id,omitempty"`
	SkillID          string    `json:"skill_id"`
	SkillVersion     string    `json:"skill_version"`
	ConsumerProduct  string    `json:"consumer_product,omitempty"`
	ActorPrincipalID string    `json:"actor_principal_id"`
	Reason           string    `json:"reason"`
	MappingRefs      []string  `json:"mapping_refs,omitempty"`
	AddedRefs        []string  `json:"added_refs,omitempty"`
	RemovedRefs      []string  `json:"removed_refs,omitempty"`
	ChangedRefs      []string  `json:"changed_refs,omitempty"`
	ValidationState  string    `json:"validation_state"`
	CorrelationID    string    `json:"correlation_id"`
	Timestamp        time.Time `json:"timestamp"`
}

// -------------------------------------------------------------------------
// CAP-STD-012 SkillIOService
// -------------------------------------------------------------------------

// SkillIOService implements CAP-STD-012 (Skill Input, Output and Parameter Contract)
// over durable SkillStore, ToolStore, ToolOutputContractStore, and live Platform Settings SecretReferenceAuthorizer.
type SkillIOService struct {
	skillStore       SkillStore
	toolStore        ToolStore
	outputContracts  ToolOutputContractStore
	secretAuthorizer SecretReferenceAuthorizer
	now              func() time.Time

	mu    sync.RWMutex
	seq   uint64
	audit []SkillIOAuditRecord
}

// NewSkillIOService constructs a CAP-STD-012 SkillIOService.
func NewSkillIOService(
	skillStore SkillStore,
	toolStore ToolStore,
	outputContracts ToolOutputContractStore,
	secretAuthorizer SecretReferenceAuthorizer,
) *SkillIOService {
	return &SkillIOService{
		skillStore:       skillStore,
		toolStore:        toolStore,
		outputContracts:  outputContracts,
		secretAuthorizer: secretAuthorizer,
		now:              func() time.Time { return time.Now().UTC() },
	}
}

// WithClock overrides the service clock for deterministic testing.
func (s *SkillIOService) WithClock(fn func() time.Time) *SkillIOService {
	if s != nil && fn != nil {
		s.now = fn
	}
	return s
}

func (s *SkillIOService) nowUTC() time.Time {
	if s != nil && s.now != nil {
		return s.now().UTC()
	}
	return time.Now().UTC()
}

func (s *SkillIOService) nextID(prefix string) string {
	if s == nil {
		return fmt.Sprintf("%s-%s-0", prefix, GenerateCorrelationID())
	}
	s.mu.Lock()
	s.seq++
	n := s.seq
	s.mu.Unlock()
	return fmt.Sprintf("%s-%s-%d", prefix, GenerateCorrelationID(), n)
}

func (s *SkillIOService) resolveCorr(raw string) (string, *ErrorEnvelope) {
	c := strings.TrimSpace(raw)
	if c == "" {
		return s.nextID("corr-std012"), nil
	}
	if hasControlRune(raw) || containsPotentialSecretLiteral(c) || len(c) > 128 || validateStoreIdentifier(c, "correlation_id") != nil {
		return "", NewError(ErrorCodeInvalidInput, "invalid correlation_id", GenerateCorrelationID(), 400, false)
	}
	return c, nil
}

func (s *SkillIOService) activeSecretAuthorizer() SecretReferenceAuthorizer {
	if s == nil {
		return nil
	}
	s.mu.RLock()
	a := s.secretAuthorizer
	s.mu.RUnlock()
	if isNilLiteral(a) {
		return nil
	}
	return a
}

func (s *SkillIOService) appendAudit(rec SkillIOAuditRecord) {
	if s == nil {
		return
	}
	rec.ActorPrincipalID = sanitizeAuditActor(rec.ActorPrincipalID)
	if containsPotentialSecretLiteral(rec.Reason) || hasControlRune(rec.Reason) {
		rec.Reason = "[REDACTED]"
	}
	rec.Reason = redactOutputText(rec.Reason, nil)
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.audit) >= maxInMemorySkillIOAudit {
		copy(s.audit, s.audit[1:])
		s.audit[len(s.audit)-1] = rec
		return
	}
	s.audit = append(s.audit, rec)
}

// Permanent REQ-PROD-006 nil-safe execution guards across all 5 verbs.
func (s *SkillIOService) Invoke(_ context.Context, _ AuthContext, _ any) error {
	return NewError(ErrorCodeExecutionBlocked, "Skill I/O contract service cannot invoke or execute tools or skills (REQ-PROD-006)", s.nextID("corr-std012"), 400, false)
}
func (s *SkillIOService) Execute(_ context.Context, _ AuthContext, _ any) error {
	return NewError(ErrorCodeExecutionBlocked, "Skill I/O contract service cannot invoke or execute tools or skills (REQ-PROD-006)", s.nextID("corr-std012"), 400, false)
}
func (s *SkillIOService) Run(_ context.Context, _ AuthContext, _ any) error {
	return NewError(ErrorCodeExecutionBlocked, "Skill I/O contract service cannot invoke or execute tools or skills (REQ-PROD-006)", s.nextID("corr-std012"), 400, false)
}
func (s *SkillIOService) Call(_ context.Context, _ AuthContext, _ any) error {
	return NewError(ErrorCodeExecutionBlocked, "Skill I/O contract service cannot invoke or execute tools or skills (REQ-PROD-006)", s.nextID("corr-std012"), 400, false)
}
func (s *SkillIOService) Trigger(_ context.Context, _ AuthContext, _ any) error {
	return NewError(ErrorCodeExecutionBlocked, "Skill I/O contract service cannot invoke or execute tools or skills (REQ-PROD-006)", s.nextID("corr-std012"), 400, false)
}

func (s *SkillIOService) resolveSkill(
	ctx context.Context,
	auth AuthContext,
	tenantID, skillID, version, reqEnv, corrID string,
) (*SkillDefinition, string, *ErrorEnvelope) {
	if s == nil || s.skillStore == nil {
		return nil, "", NewError(ErrorCodeInternalError, "skill I/O service is unavailable", corrID, 500, false)
	}
	if err := validateStoreIdentifier(skillID, "skill_id"); err != nil {
		return nil, "", NewError(ErrorCodeInvalidInput, "invalid skill_id", corrID, 400, false)
	}
	var sk *SkillDefinition
	var err error
	v := strings.TrimSpace(version)
	if v != "" {
		if !isStrictPinnedSkillSemVer(v) {
			return nil, "", NewError(ErrorCodeInvalidInput, "pinned skill version is required (floating tags forbidden)", corrID, 400, false)
		}
		sk, err = s.skillStore.GetByVersion(ctx, tenantID, skillID, v)
	} else {
		sk, err = s.skillStore.Get(ctx, tenantID, skillID)
	}
	if err != nil {
		if errors.Is(err, ErrSkillNotFound) {
			return nil, "", NewAssetNotFoundError(skillID, tenantID, corrID)
		}
		return nil, "", NewError(ErrorCodeInternalError, "failed to load skill", corrID, 500, true)
	}
	if sk == nil || strings.TrimSpace(sk.TenantID) != tenantID || !EnvironmentVisibleToCaller(auth, sk.EnvironmentID) {
		return nil, "", NewAssetNotFoundError(skillID, tenantID, corrID)
	}
	if reqEnv != "" && sk.EnvironmentID != "" && sk.EnvironmentID != reqEnv {
		return nil, "", NewAssetNotFoundError(skillID, tenantID, corrID)
	}
	effEnv := strings.TrimSpace(sk.EnvironmentID)
	if effEnv == "" {
		effEnv = reqEnv
	}
	if effEnv == "" {
		effEnv = strings.TrimSpace(auth.EnvironmentID)
	}
	return sk, effEnv, nil
}

func (s *SkillIOService) lookupPinnedTool(ctx context.Context, tenantID, toolID, toolVersion string) (*ToolDefinition, error) {
	if s == nil || s.toolStore == nil {
		return nil, ErrAssetNotFound
	}
	if vs, ok := s.toolStore.(VersionedToolStore); ok {
		return vs.GetByVersion(ctx, tenantID, toolID, toolVersion)
	}
	tl, err := s.toolStore.Get(ctx, tenantID, toolID)
	if err != nil || tl == nil {
		return nil, err
	}
	if canonicalToolVersionKey(tl) != strings.TrimSpace(toolVersion) {
		return nil, nil
	}
	return tl, nil
}

func (s *SkillIOService) lookupPinnedToolOutputContract(ctx context.Context, tenantID, toolID, toolVersion string) (*ToolOutputContract, error) {
	if s == nil || s.outputContracts == nil {
		return nil, ErrOutputContractNotFound
	}
	if vs, ok := s.outputContracts.(VersionedToolOutputContractStore); ok {
		return vs.GetByVersion(ctx, tenantID, toolID, toolVersion)
	}
	oc, err := s.outputContracts.Get(ctx, tenantID, toolID)
	if err != nil || oc == nil {
		return nil, err
	}
	if strings.TrimSpace(oc.ToolVersion) != strings.TrimSpace(toolVersion) {
		return nil, ErrOutputContractNotFound
	}
	return oc, nil
}

func isForbiddenAutoPromotionField(field string) bool {
	low := strings.ReplaceAll(strings.ToLower(strings.TrimSpace(field)), "-", "_")
	if low == "" {
		return false
	}
	for _, kw := range []string{
		"auto_promote", "auto_create_incident", "auto_create_finding", "auto_create_evidence",
		"auto_qualify", "promote_to_incident", "promote_to_finding", "promote_to_evidence",
		"promote_to_result", "govern_result_verdict", "incident_auto_creation",
	} {
		if strings.Contains(low, kw) {
			return true
		}
	}
	return false
}

func ioTypesCompatible(src, dst FunctionalType) bool {
	s := NormalizeFunctionalType(string(src))
	d := NormalizeFunctionalType(string(dst))
	if s == d {
		return true
	}
	// Secret references may ONLY connect to secret-ref (never downgraded to string or literal types).
	if s == FunctionalTypeSecretRef || d == FunctionalTypeSecretRef {
		return false
	}
	// Entity/query-asset references must stay strongly typed.
	if s == FunctionalTypeEntityRef || d == FunctionalTypeEntityRef ||
		s == FunctionalTypeQueryAssetRef || d == FunctionalTypeQueryAssetRef {
		return false
	}
	// Safe widening: integer -> number, enum -> string.
	if s == FunctionalTypeInteger && d == FunctionalTypeNumber {
		return true
	}
	if s == FunctionalTypeEnum && d == FunctionalTypeString {
		return true
	}
	return false
}

func (s *SkillIOService) verifySecretRefLive(
	ctx context.Context,
	auth AuthContext,
	tenantID, effEnv, paramName, mappingTarget string,
	sec *SecretReference,
	policy *SecretRefPolicy,
) (SkillIOSecretRefView, *SkillIOIssue) {
	refID := ""
	secType := ""
	secTenant := ""
	secEnv := ""
	if sec != nil {
		refID = strings.TrimSpace(sec.RefID)
		secType = strings.TrimSpace(sec.SecretType)
		secTenant = strings.TrimSpace(sec.TenantID)
		secEnv = strings.TrimSpace(sec.EnvironmentID)
	}
	view := SkillIOSecretRefView{
		ParameterName: paramName,
		MappingTarget: mappingTarget,
		RefID:         refID,
		Owner:         "Settings",
		TenantID:      tenantID,
		EnvironmentID: effEnv,
		SecretType:    secType,
		IsMasked:      true,
		MaskedValue:   "***",
		AuthStatus:    "restricted",
	}
	if sec == nil || refID == "" || validateStoreIdentifier(refID, "secret_ref_id") != nil || isWildcardScopeSelector(refID) {
		return view, &SkillIOIssue{
			Field:      paramName,
			MappingRef: mappingTarget,
			Code:       string(ErrorCodeRestrictedInput),
			Severity:   "error",
			State:      SkillIOStateRestrictedInput,
			Message:    fmt.Sprintf("Secret reference for %q requires a valid opaque Platform Settings ref_id", paramName),
		}
	}
	if sec.IsStale {
		return view, &SkillIOIssue{
			Field:      paramName,
			MappingRef: mappingTarget,
			Code:       string(ErrorCodeStaleReference),
			Severity:   "error",
			State:      SkillIOStateRestrictedInput,
			Message:    fmt.Sprintf("Secret reference %q for %q is stale and must be re-selected from Platform Settings", refID, paramName),
		}
	}
	if owner := strings.TrimSpace(sec.Owner); owner != "" && !strings.EqualFold(owner, "Settings") {
		return view, &SkillIOIssue{
			Field:      paramName,
			MappingRef: mappingTarget,
			Code:       string(ErrorCodeRestrictedInput),
			Severity:   "error",
			State:      SkillIOStateRestrictedInput,
			Message:    fmt.Sprintf("Secret reference for %q must be owned by Platform Settings (owner=Settings)", paramName),
		}
	}
	if secTenant != "" && (isWildcardScopeSelector(secTenant) || secTenant != tenantID) {
		return view, &SkillIOIssue{
			Field:      paramName,
			MappingRef: mappingTarget,
			Code:       string(ErrorCodeCrossScopeBlocked),
			Severity:   "error",
			State:      SkillIOStateRestrictedInput,
			Message:    fmt.Sprintf("Secret reference for %q violates authorized tenant scope (cross-scope-blocked)", paramName),
		}
	}
	if hasControlRune(sec.EnvironmentID) || isWildcardScopeSelector(secEnv) ||
		(effEnv != "" && secEnv != "" && secEnv != effEnv) ||
		(secEnv != "" && !EnvironmentVisibleToCaller(auth, secEnv)) {
		return view, &SkillIOIssue{
			Field:      paramName,
			MappingRef: mappingTarget,
			Code:       string(ErrorCodeCrossScopeBlocked),
			Severity:   "error",
			State:      SkillIOStateRestrictedInput,
			Message:    fmt.Sprintf("Secret reference for %q violates authorized environment scope (cross-scope-blocked)", paramName),
		}
	}
	authorizer := s.activeSecretAuthorizer()
	if authorizer == nil {
		view.AuthStatus = "unverified"
		return view, &SkillIOIssue{
			Field:      paramName,
			MappingRef: mappingTarget,
			Code:       string(ErrorCodeRestrictedInput),
			Severity:   "error",
			State:      SkillIOStateRestrictedInput,
			Message:    fmt.Sprintf("Secret reference %q for %q cannot be verified: Platform Settings SecretReferenceAuthorizer unavailable (fail-closed)", refID, paramName),
		}
	}
	reqEnv := effEnv
	if reqEnv == "" {
		reqEnv = secEnv
	}
	var reqScope string
	if policy != nil {
		reqScope = strings.TrimSpace(policy.RequiredScope)
	}
	scope := ScopeFromAuth(&auth)
	res, err := authorizer.VerifySecretReference(ctx, SecretReferenceCheckRequest{
		RefID:                          refID,
		Owner:                          "Settings",
		SecretType:                     secType,
		RequiredScope:                  reqScope,
		TenantID:                       tenantID,
		EnvironmentID:                  reqEnv,
		CallerPrincipalID:              scope.PrincipalID,
		CallerTenantID:                 tenantID,
		CallerEnvironmentID:            effEnv,
		CallerAuthorizedTenants:        cloneStringsPreserveEmpty(scope.AuthorizedTenants),
		CallerAuthorizedEnvironments:   cloneStringsPreserveEmpty(scope.AuthorizedEnvironments),
		ExplicitAuthorizedTenants:      scope.ExplicitAuthorizedTenants,
		ExplicitAuthorizedEnvironments: scope.ExplicitAuthorizedEnvironments,
	})
	if err != nil {
		return view, &SkillIOIssue{
			Field:      paramName,
			MappingRef: mappingTarget,
			Code:       string(ErrorCodeRestrictedInput),
			Severity:   "error",
			State:      SkillIOStateRestrictedInput,
			Message:    fmt.Sprintf("Platform Settings verification failed for secret reference on %q", paramName),
		}
	}
	if !res.Exists || !res.Authorized {
		return view, &SkillIOIssue{
			Field:      paramName,
			MappingRef: mappingTarget,
			Code:       string(ErrorCodeRestrictedInput),
			Severity:   "error",
			State:      SkillIOStateRestrictedInput,
			Message:    fmt.Sprintf("Secret reference for %q is unavailable or unauthorized in Platform Settings", paramName),
		}
	}
	resTenant := strings.TrimSpace(res.TenantID)
	resEnv := strings.TrimSpace(res.EnvironmentID)
	if resTenant == "" || isWildcardScopeSelector(resTenant) || resTenant != tenantID ||
		isWildcardScopeSelector(resEnv) || hasControlRune(res.EnvironmentID) ||
		(effEnv != "" && (resEnv == "" || resEnv != effEnv)) ||
		(secEnv != "" && (resEnv == "" || resEnv != secEnv)) ||
		(resEnv != "" && !EnvironmentVisibleToCaller(auth, resEnv)) {
		return view, &SkillIOIssue{
			Field:      paramName,
			MappingRef: mappingTarget,
			Code:       string(ErrorCodeCrossScopeBlocked),
			Severity:   "error",
			State:      SkillIOStateRestrictedInput,
			Message:    fmt.Sprintf("Secret reference for %q violates authorized tenant or environment scope (cross-scope-blocked)", paramName),
		}
	}
	if strings.TrimSpace(res.SecretType) != "" {
		view.SecretType = strings.TrimSpace(res.SecretType)
	}
	if resEnv != "" {
		view.EnvironmentID = resEnv
	}
	view.SecretVersion = res.Version
	view.ExpiresAt = res.ExpiresAt
	if res.Revoked || res.Expired {
		view.AuthStatus = "revoked-or-expired"
		return view, &SkillIOIssue{
			Field:      paramName,
			MappingRef: mappingTarget,
			Code:       string(ErrorCodeStaleReference),
			Severity:   "error",
			State:      SkillIOStateRestrictedInput,
			Message:    fmt.Sprintf("Secret reference for %q is revoked or expired in Platform Settings", paramName),
		}
	}
	if policy != nil && len(policy.AllowedSecretTypes) > 0 {
		allowed := false
		for _, t := range policy.AllowedSecretTypes {
			if view.SecretType != "" && strings.EqualFold(strings.TrimSpace(t), view.SecretType) {
				allowed = true
				break
			}
		}
		if !allowed {
			return view, &SkillIOIssue{
				Field:      paramName,
				MappingRef: mappingTarget,
				Code:       string(ErrorCodeRestrictedInput),
				Severity:   "error",
				State:      SkillIOStateRestrictedInput,
				Message:    fmt.Sprintf("Authoritative secret type for %q is not permitted by Tool secret policy", paramName),
			}
		}
	}
	view.AuthStatus = "authorized"
	return view, nil
}

// evaluateMappingsAndOutputs validates stored Skill.ToolInputMappings and Skill.ConsumerOutputMappings
// against live pinned Tool input/output contracts and Platform Settings SecretReferenceAuthorizer.
func (s *SkillIOService) evaluateMappingsAndOutputs(
	ctx context.Context,
	auth AuthContext,
	skill *SkillDefinition,
	tenantID, effEnv string,
	boundInputs map[string]bool,
	bindingByName map[string]InputBinding,
	failedInputs map[string]SkillIOState,
	verifiedSecrets map[string]SkillIOSecretRefView,
	checkConsumerBindings bool,
) ([]SkillValidatedToolMapping, []SkillIOSecretRefView, []SkillIOIssue, []string, []string, []string, bool) {
	inByName := make(map[string]Parameter, len(skill.InputSchema))
	for _, p := range skill.InputSchema {
		inByName[strings.TrimSpace(p.Name)] = p
	}
	outByName := make(map[string]Parameter, len(skill.OutputSchema))
	for _, p := range skill.OutputSchema {
		outByName[strings.TrimSpace(p.Name)] = p
	}

	var validatedMaps []SkillValidatedToolMapping
	var secViews []SkillIOSecretRefView
	var issues []SkillIOIssue
	var missingInputs []string
	var restrictedInputs []string
	var incompatOutputs []string
	allSecretsVerified := true

	mappedParamsByTool := make(map[string]map[string]bool)
	resolvedToolContracts := make(map[string]*ToolInputContract)

	for _, m := range skill.ToolInputMappings {
		tID := strings.TrimSpace(m.ToolID)
		tVer := strings.TrimSpace(m.ToolVersion)
		targetParam := strings.TrimSpace(m.TargetParameter)
		mapRef := fmt.Sprintf("tool:%s@%s.%s", tID, tVer, targetParam)
		vm := SkillValidatedToolMapping{
			ToolID:              tID,
			ToolVersion:         tVer,
			TargetParameter:     targetParam,
			SourceKind:          m.SourceKind,
			SkillInputName:      strings.TrimSpace(m.SkillInputName),
			Valid:               false,
			State:               SkillIOStateInvalid,
			ToolInvokeInherited: false,
		}
		if m.SourceKind == SkillIOMappingSourceSecretRef || m.SecretRef != nil || m.IsSensitive || looksLikeSensitiveParamName(targetParam) {
			vm.IsMasked = true
			if m.SourceKind == SkillIOMappingSourceSecretRef {
				vm.Owner = "Settings"
				vm.MaskedValue = "***"
			}
		}

		if validateStoreIdentifier(tID, "tool_id") != nil || !isPinnedToolVersion(tVer) || targetParam == "" {
			issues = append(issues, SkillIOIssue{
				Field: targetParam, MappingRef: mapRef, Code: "invalid-tool-mapping",
				Severity: "error", State: SkillIOStateInvalid,
				Message: fmt.Sprintf("Tool input mapping %q requires valid tool_id, pinned tool_version, and target_parameter", mapRef),
			})
			validatedMaps = append(validatedMaps, vm)
			continue
		}

		toolKey := tID + "@" + tVer
		toolDef, _ := s.lookupPinnedTool(ctx, tenantID, tID, tVer)
		if toolDef == nil {
			issues = append(issues, SkillIOIssue{
				Field: targetParam, MappingRef: mapRef, Code: "missing-mapped-tool",
				Severity: "error", State: SkillIOStateInvalid,
				Message: fmt.Sprintf("Pinned Tool %q referenced by input mapping %q was not found (no silent substitution)", toolKey, mapRef),
			})
			validatedMaps = append(validatedMaps, vm)
			continue
		}
		if !EnvironmentVisibleToCaller(auth, toolDef.EnvironmentID) {
			restrictedInputs = append(restrictedInputs, mapRef)
			vm.State = SkillIOStateRestrictedInput
			issues = append(issues, SkillIOIssue{
				Field: targetParam, MappingRef: mapRef, Code: string(ErrorCodeRestrictedInput),
				Severity: "error", State: SkillIOStateRestrictedInput,
				Message: fmt.Sprintf("Referenced Tool in mapping %q is restricted in caller environment scope", mapRef),
			})
			validatedMaps = append(validatedMaps, vm)
			continue
		}
		if !dependencyEnvCompatible(skill.EnvironmentID, toolDef.EnvironmentID) || (effEnv != "" && !dependencyEnvCompatible(effEnv, toolDef.EnvironmentID)) {
			restrictedInputs = append(restrictedInputs, mapRef)
			vm.State = SkillIOStateRestrictedInput
			issues = append(issues, SkillIOIssue{
				Field: targetParam, MappingRef: mapRef, Code: string(ErrorCodeCrossScopeBlocked),
				Severity: "error", State: SkillIOStateRestrictedInput,
				Message: fmt.Sprintf("Referenced Tool %q in mapping %q violates Skill environment scope (cross-scope-blocked)", toolKey, mapRef),
			})
			validatedMaps = append(validatedMaps, vm)
			continue
		}
		tc := projectToolInputContract(toolDef)
		resolvedToolContracts[toolKey] = tc
		if mappedParamsByTool[toolKey] == nil {
			mappedParamsByTool[toolKey] = make(map[string]bool)
		}
		mappedParamsByTool[toolKey][targetParam] = true

		var targetDef *InputParameterDefinition
		for i := range tc.Parameters {
			if strings.TrimSpace(tc.Parameters[i].Name) == targetParam {
				pCopy := tc.Parameters[i].Clone()
				targetDef = &pCopy
				break
			}
		}
		if targetDef == nil {
			issues = append(issues, SkillIOIssue{
				Field: targetParam, MappingRef: mapRef, Code: "unknown-tool-parameter",
				Severity: "error", State: SkillIOStateInvalid,
				Message: fmt.Sprintf("Tool %q does not declare input parameter %q", toolKey, targetParam),
			})
			validatedMaps = append(validatedMaps, vm)
			continue
		}
		targetNormType := NormalizeFunctionalType(string(targetDef.FunctionalType))
		targetSensitive := targetNormType == FunctionalTypeSecretRef || targetDef.IsSensitive || targetDef.SecretRefPolicy != nil || looksLikeSensitiveParamName(targetParam)
		if targetSensitive {
			vm.IsMasked = true
		}

		switch m.SourceKind {
		case SkillIOMappingSourceSkillInput:
			srcName := strings.TrimSpace(m.SkillInputName)
			skParam, ok := inByName[srcName]
			if !ok {
				issues = append(issues, SkillIOIssue{
					Field: srcName, MappingRef: mapRef, Code: "unknown-skill-input",
					Severity: "error", State: SkillIOStateInvalid,
					Message: fmt.Sprintf("Tool input mapping %q references undeclared Skill input %q", mapRef, srcName),
				})
				validatedMaps = append(validatedMaps, vm)
				continue
			}
			srcType := NormalizeFunctionalType(skParam.Type)
			if !ioTypesCompatible(srcType, targetNormType) {
				st := SkillIOStateInvalid
				if srcType == FunctionalTypeSecretRef || targetNormType == FunctionalTypeSecretRef {
					st = SkillIOStateRestrictedInput
					restrictedInputs = append(restrictedInputs, mapRef)
				}
				vm.State = st
				issues = append(issues, SkillIOIssue{
					Field: srcName, MappingRef: mapRef, Code: "incompatible-input-mapping-type",
					Severity: "error", State: st,
					Message: fmt.Sprintf("Skill input %q (%s) is incompatible with Tool parameter %q (%s)", srcName, srcType, targetParam, targetNormType),
				})
				validatedMaps = append(validatedMaps, vm)
				continue
			}
			if checkConsumerBindings && (targetDef.Required || m.Required) && !boundInputs[srcName] {
				missingInputs = append(missingInputs, srcName)
				vm.State = SkillIOStateMissingInput
				issues = append(issues, SkillIOIssue{
					Field: srcName, MappingRef: mapRef, Code: "missing-mapped-required-input",
					Severity: "error", State: SkillIOStateMissingInput,
					Message: fmt.Sprintf("Required Tool parameter %q depends on Skill input %q which was not provided; no default invented", mapRef, srcName),
				})
				validatedMaps = append(validatedMaps, vm)
				continue
			}
			if checkConsumerBindings {
				if failState, failed := failedInputs[srcName]; failed {
					vm.Valid = false
					vm.State = failState
					if sv, ok := verifiedSecrets[srcName]; ok {
						vm.RefID = sv.RefID
						vm.Owner = "Settings"
						vm.MaskedValue = "***"
						vm.IsMasked = true
					}
					validatedMaps = append(validatedMaps, vm)
					continue
				}
				if rawBind, ok := bindingByName[srcName]; ok && targetNormType != FunctionalTypeSecretRef {
					mappedBind := rawBind.Clone()
					mappedBind.ParameterName = targetParam
					if mappedBind.TenantID == "" {
						mappedBind.TenantID = tenantID
					}
					if mappedBind.EnvironmentID == "" {
						mappedBind.EnvironmentID = effEnv
					}
					mapScope := ScopeFromAuth(&auth)
					mapScope.TenantID = tenantID
					mapScope.EnvironmentID = effEnv
					singleContract := &ToolInputContract{
						ToolID:        tID,
						ToolVersion:   tVer,
						TenantID:      tenantID,
						EnvironmentID: effEnv,
						Parameters:    []InputParameterDefinition{targetDef.Clone()},
					}
					targetOutcome := DeterministicValidateInputBindings(singleContract, []InputBinding{mappedBind}, mapScope, "")
					if !targetOutcome.Valid {
						st := SkillIOStateInvalid
						switch targetOutcome.State {
						case ValidationStateMissingInput:
							st = SkillIOStateMissingInput
							missingInputs = append(missingInputs, srcName)
						case ValidationStateRestrictedInput, ValidationStateCrossScopeBlocked:
							st = SkillIOStateRestrictedInput
							restrictedInputs = append(restrictedInputs, mapRef)
						}
						vm.State = st
						if targetSensitive {
							vm.MaskedValue = "***"
							vm.IsMasked = true
						}
						msg := fmt.Sprintf("Bound Skill input %q failed target Tool parameter %q constraints", srcName, mapRef)
						code := "invalid-mapped-input-constraint"
						if len(targetOutcome.Issues) > 0 {
							msg = redactOutputText(targetOutcome.Issues[0].Message, nil)
							if strings.TrimSpace(targetOutcome.Issues[0].Code) != "" {
								code = targetOutcome.Issues[0].Code
							}
						}
						issues = append(issues, SkillIOIssue{
							Field: srcName, MappingRef: mapRef, Code: code,
							Severity: "error", State: st, Message: msg,
						})
						validatedMaps = append(validatedMaps, vm)
						continue
					}
				}
			}
			if targetSensitive {
				vm.MaskedValue = "***"
				if targetNormType == FunctionalTypeSecretRef {
					vm.Owner = "Settings"
					if sv, ok := verifiedSecrets[srcName]; ok {
						vm.RefID = sv.RefID
					}
				}
			}
			vm.Valid = true
			vm.State = SkillIOStateValid

		case SkillIOMappingSourceSecretRef:
			if m.LiteralValue != nil && fmt.Sprintf("%v", m.LiteralValue) != "***" {
				allSecretsVerified = false
				restrictedInputs = append(restrictedInputs, mapRef)
				vm.State = SkillIOStateRestrictedInput
				issues = append(issues, SkillIOIssue{
					Field: targetParam, MappingRef: mapRef, Code: string(ErrorCodeRestrictedInput),
					Severity: "error", State: SkillIOStateRestrictedInput,
					Message: fmt.Sprintf("Tool input mapping %q forbids raw literal values on secret-ref mapping", mapRef),
				})
				validatedMaps = append(validatedMaps, vm)
				continue
			}
			if targetNormType != FunctionalTypeSecretRef && !targetSensitive {
				allSecretsVerified = false
				restrictedInputs = append(restrictedInputs, mapRef)
				vm.State = SkillIOStateRestrictedInput
				issues = append(issues, SkillIOIssue{
					Field: targetParam, MappingRef: mapRef, Code: string(ErrorCodeRestrictedInput),
					Severity: "error", State: SkillIOStateRestrictedInput,
					Message: fmt.Sprintf("Secret reference cannot be mapped into non-secret Tool parameter %q (%s)", targetParam, targetNormType),
				})
				validatedMaps = append(validatedMaps, vm)
				continue
			}
			sv, sIss := s.verifySecretRefLive(ctx, auth, tenantID, effEnv, targetParam, mapRef, m.SecretRef, targetDef.SecretRefPolicy)
			secViews = append(secViews, sv)
			vm.RefID = sv.RefID
			vm.Owner = "Settings"
			vm.MaskedValue = "***"
			vm.IsMasked = true
			if sIss != nil {
				allSecretsVerified = false
				restrictedInputs = append(restrictedInputs, mapRef)
				vm.State = sIss.State
				issues = append(issues, *sIss)
			} else {
				vm.Valid = true
				vm.State = SkillIOStateValid
			}

		case SkillIOMappingSourceEntityRef:
			if targetNormType != FunctionalTypeEntityRef {
				issues = append(issues, SkillIOIssue{
					Field: targetParam, MappingRef: mapRef, Code: "incompatible-input-mapping-type",
					Severity: "error", State: SkillIOStateInvalid,
					Message: fmt.Sprintf("entity-ref mapping %q targets non-entity Tool parameter (%s)", mapRef, targetNormType),
				})
				validatedMaps = append(validatedMaps, vm)
				continue
			}
			if m.EntityRef == nil || strings.TrimSpace(m.EntityRef.RefID) == "" {
				issues = append(issues, SkillIOIssue{
					Field: targetParam, MappingRef: mapRef, Code: "invalid-entity-ref",
					Severity: "error", State: SkillIOStateInvalid,
					Message: fmt.Sprintf("entity-ref mapping %q requires entity_ref.ref_id", mapRef),
				})
				validatedMaps = append(validatedMaps, vm)
				continue
			}
			erTenant := strings.TrimSpace(m.EntityRef.TenantID)
			erEnv := strings.TrimSpace(m.EntityRef.EnvironmentID)
			if (erTenant != "" && (isWildcardScopeSelector(erTenant) || erTenant != tenantID)) ||
				isWildcardScopeSelector(erEnv) || hasControlRune(m.EntityRef.EnvironmentID) ||
				(effEnv != "" && erEnv != "" && erEnv != effEnv) ||
				(erEnv != "" && !EnvironmentVisibleToCaller(auth, erEnv)) {
				restrictedInputs = append(restrictedInputs, mapRef)
				vm.State = SkillIOStateRestrictedInput
				issues = append(issues, SkillIOIssue{
					Field: targetParam, MappingRef: mapRef, Code: string(ErrorCodeCrossScopeBlocked),
					Severity: "error", State: SkillIOStateRestrictedInput,
					Message: fmt.Sprintf("Entity reference in mapping %q violates authorized tenant/environment scope", mapRef),
				})
				validatedMaps = append(validatedMaps, vm)
				continue
			}
			if targetDef.EntityScope != nil {
				expTenant := strings.TrimSpace(targetDef.EntityScope.ExpectedTenant)
				expEnv := strings.TrimSpace(targetDef.EntityScope.ExpectedEnvironment)
				expKind := strings.TrimSpace(targetDef.EntityScope.TargetKind)
				if expTenant != "" && (erTenant == "" || erTenant != expTenant || isWildcardScopeSelector(expTenant)) {
					restrictedInputs = append(restrictedInputs, mapRef)
					vm.State = SkillIOStateRestrictedInput
					issues = append(issues, SkillIOIssue{
						Field: targetParam, MappingRef: mapRef, Code: string(ErrorCodeCrossScopeBlocked),
						Severity: "error", State: SkillIOStateRestrictedInput,
						Message: fmt.Sprintf("Entity reference in mapping %q tenant does not match target Tool entity_scope %q", mapRef, expTenant),
					})
					validatedMaps = append(validatedMaps, vm)
					continue
				}
				if expEnv != "" && (erEnv == "" || erEnv != expEnv || isWildcardScopeSelector(expEnv)) {
					restrictedInputs = append(restrictedInputs, mapRef)
					vm.State = SkillIOStateRestrictedInput
					issues = append(issues, SkillIOIssue{
						Field: targetParam, MappingRef: mapRef, Code: string(ErrorCodeCrossScopeBlocked),
						Severity: "error", State: SkillIOStateRestrictedInput,
						Message: fmt.Sprintf("Entity reference in mapping %q environment does not match target Tool entity_scope %q", mapRef, expEnv),
					})
					validatedMaps = append(validatedMaps, vm)
					continue
				}
				if expKind != "" && (strings.TrimSpace(m.EntityRef.Kind) == "" || !strings.EqualFold(expKind, strings.TrimSpace(m.EntityRef.Kind))) {
					vm.State = SkillIOStateInvalid
					issues = append(issues, SkillIOIssue{
						Field: targetParam, MappingRef: mapRef, Code: string(ErrorCodeInvalidInput),
						Severity: "error", State: SkillIOStateInvalid,
						Message: fmt.Sprintf("Entity reference kind %q in mapping %q does not match expected target_kind %q", m.EntityRef.Kind, mapRef, expKind),
					})
					validatedMaps = append(validatedMaps, vm)
					continue
				}
			}
			vm.RefID = strings.TrimSpace(m.EntityRef.RefID)
			vm.Valid = true
			vm.State = SkillIOStateValid

		case SkillIOMappingSourceAssetRef:
			if targetNormType != FunctionalTypeQueryAssetRef {
				issues = append(issues, SkillIOIssue{
					Field: targetParam, MappingRef: mapRef, Code: "incompatible-input-mapping-type",
					Severity: "error", State: SkillIOStateInvalid,
					Message: fmt.Sprintf("asset-ref mapping %q targets non-query-asset Tool parameter (%s)", mapRef, targetNormType),
				})
				validatedMaps = append(validatedMaps, vm)
				continue
			}
			if m.QueryAssetRef == nil || strings.TrimSpace(m.QueryAssetRef.AssetID) == "" {
				issues = append(issues, SkillIOIssue{
					Field: targetParam, MappingRef: mapRef, Code: "invalid-asset-ref",
					Severity: "error", State: SkillIOStateInvalid,
					Message: fmt.Sprintf("asset-ref mapping %q requires query_asset_ref.asset_id", mapRef),
				})
				validatedMaps = append(validatedMaps, vm)
				continue
			}
			arTenant := strings.TrimSpace(m.QueryAssetRef.TenantID)
			arEnv := strings.TrimSpace(m.QueryAssetRef.EnvironmentID)
			if (arTenant != "" && (isWildcardScopeSelector(arTenant) || arTenant != tenantID)) ||
				isWildcardScopeSelector(arEnv) || hasControlRune(m.QueryAssetRef.EnvironmentID) ||
				(effEnv != "" && arEnv != "" && arEnv != effEnv) ||
				(arEnv != "" && !EnvironmentVisibleToCaller(auth, arEnv)) {
				restrictedInputs = append(restrictedInputs, mapRef)
				vm.State = SkillIOStateRestrictedInput
				issues = append(issues, SkillIOIssue{
					Field: targetParam, MappingRef: mapRef, Code: string(ErrorCodeCrossScopeBlocked),
					Severity: "error", State: SkillIOStateRestrictedInput,
					Message: fmt.Sprintf("Query asset reference in mapping %q violates authorized tenant/environment scope", mapRef),
				})
				validatedMaps = append(validatedMaps, vm)
				continue
			}
			if targetDef.EntityScope != nil {
				expTenant := strings.TrimSpace(targetDef.EntityScope.ExpectedTenant)
				expEnv := strings.TrimSpace(targetDef.EntityScope.ExpectedEnvironment)
				if expTenant != "" && (arTenant == "" || arTenant != expTenant || isWildcardScopeSelector(expTenant)) {
					restrictedInputs = append(restrictedInputs, mapRef)
					vm.State = SkillIOStateRestrictedInput
					issues = append(issues, SkillIOIssue{
						Field: targetParam, MappingRef: mapRef, Code: string(ErrorCodeCrossScopeBlocked),
						Severity: "error", State: SkillIOStateRestrictedInput,
						Message: fmt.Sprintf("Query asset reference in mapping %q tenant does not match target Tool entity_scope %q", mapRef, expTenant),
					})
					validatedMaps = append(validatedMaps, vm)
					continue
				}
				if expEnv != "" && (arEnv == "" || arEnv != expEnv || isWildcardScopeSelector(expEnv)) {
					restrictedInputs = append(restrictedInputs, mapRef)
					vm.State = SkillIOStateRestrictedInput
					issues = append(issues, SkillIOIssue{
						Field: targetParam, MappingRef: mapRef, Code: string(ErrorCodeCrossScopeBlocked),
						Severity: "error", State: SkillIOStateRestrictedInput,
						Message: fmt.Sprintf("Query asset reference in mapping %q environment does not match target Tool entity_scope %q", mapRef, expEnv),
					})
					validatedMaps = append(validatedMaps, vm)
					continue
				}
			}
			vm.RefID = strings.TrimSpace(m.QueryAssetRef.AssetID)
			vm.Valid = true
			vm.State = SkillIOStateValid

		case SkillIOMappingSourceLiteral:
			if targetSensitive || containsSecretInAny(m.LiteralValue) {
				restrictedInputs = append(restrictedInputs, mapRef)
				vm.State = SkillIOStateRestrictedInput
				issues = append(issues, SkillIOIssue{
					Field: targetParam, MappingRef: mapRef, Code: string(ErrorCodeRestrictedInput),
					Severity: "error", State: SkillIOStateRestrictedInput,
					Message: fmt.Sprintf("Plaintext literal values are strictly forbidden on sensitive/secret Tool parameter %q", mapRef),
				})
				validatedMaps = append(validatedMaps, vm)
				continue
			}
			litBinding := InputBinding{
				ParameterName: targetParam,
				SourceType:    BindingSourceLiteral,
				Value:         deepCopyValue(m.LiteralValue),
				TenantID:      tenantID,
				EnvironmentID: effEnv,
			}
			litScope := ScopeFromAuth(&auth)
			litScope.TenantID = tenantID
			litScope.EnvironmentID = effEnv
			singleContract := &ToolInputContract{
				ToolID:        tID,
				ToolVersion:   tVer,
				TenantID:      tenantID,
				EnvironmentID: effEnv,
				Parameters:    []InputParameterDefinition{targetDef.Clone()},
			}
			litOutcome := DeterministicValidateInputBindings(singleContract, []InputBinding{litBinding}, litScope, "")
			if !litOutcome.Valid {
				st := SkillIOStateInvalid
				if litOutcome.State == ValidationStateMissingInput {
					st = SkillIOStateMissingInput
					missingInputs = append(missingInputs, mapRef)
				} else if litOutcome.State == ValidationStateRestrictedInput || litOutcome.State == ValidationStateCrossScopeBlocked {
					st = SkillIOStateRestrictedInput
					restrictedInputs = append(restrictedInputs, mapRef)
				}
				vm.State = st
				msg := fmt.Sprintf("Literal value for Tool input mapping %q failed deterministic validation", mapRef)
				if len(litOutcome.Issues) > 0 {
					msg = redactOutputText(litOutcome.Issues[0].Message, nil)
				}
				issues = append(issues, SkillIOIssue{
					Field: targetParam, MappingRef: mapRef, Code: "invalid-literal-mapping",
					Severity: "error", State: st, Message: msg,
				})
			} else {
				vm.MaskedValue = deepCopyValue(m.LiteralValue)
				vm.Valid = true
				vm.State = SkillIOStateValid
			}

		default:
			issues = append(issues, SkillIOIssue{
				Field: targetParam, MappingRef: mapRef, Code: "invalid-mapping-source-kind",
				Severity: "error", State: SkillIOStateInvalid,
				Message: fmt.Sprintf("Unsupported source_kind %q on Tool input mapping %q", m.SourceKind, mapRef),
			})
		}

		validatedMaps = append(validatedMaps, vm)
	}

	// Check for unmapped required parameters on every mapped Tool (zero silent default invention).
	mappedToolsSorted := make([]string, 0, len(resolvedToolContracts))
	for tk := range resolvedToolContracts {
		mappedToolsSorted = append(mappedToolsSorted, tk)
	}
	sort.Strings(mappedToolsSorted)
	for _, tk := range mappedToolsSorted {
		tc := resolvedToolContracts[tk]
		mappedSet := mappedParamsByTool[tk]
		for _, tp := range tc.Parameters {
			pName := strings.TrimSpace(tp.Name)
			if tp.Required && !mappedSet[pName] {
				ref := fmt.Sprintf("tool:%s.%s", tk, pName)
				missingInputs = append(missingInputs, ref)
				issues = append(issues, SkillIOIssue{
					Field: pName, MappingRef: ref, Code: "unmapped-required-tool-parameter",
					Severity: "error", State: SkillIOStateMissingInput,
					Message: fmt.Sprintf("Mapped Tool %q requires parameter %q which has no Skill input mapping (zero defaults invented)", tk, pName),
				})
			}
		}
	}

	// Validate ConsumerOutputMappings against Skill.OutputSchema and pinned Tool output contracts.
	for _, om := range skill.ConsumerOutputMappings {
		outName := strings.TrimSpace(om.SkillOutputName)
		consProd := strings.TrimSpace(om.ConsumerProduct)
		consField := strings.TrimSpace(om.ConsumerField)
		mapRef := fmt.Sprintf("output:%s->%s.%s", outName, consProd, consField)

		if isForbiddenAutoPromotionField(consField) || isForbiddenAutoPromotionField(outName) {
			incompatOutputs = append(incompatOutputs, mapRef)
			issues = append(issues, SkillIOIssue{
				Field: consField, MappingRef: mapRef, Code: string(ErrorCodeAutoPromotionForbidden),
				Severity: "error", State: SkillIOStateIncompatibleOutput,
				Message: fmt.Sprintf("Consumer output mapping %q attempts forbidden automatic promotion (CAP-STD-005 / CAP-STD-012 §4)", mapRef),
			})
			continue
		}
		skOut, exists := outByName[outName]
		if !exists {
			incompatOutputs = append(incompatOutputs, mapRef)
			issues = append(issues, SkillIOIssue{
				Field: outName, MappingRef: mapRef, Code: "unknown-skill-output",
				Severity: "error", State: SkillIOStateIncompatibleOutput,
				Message: fmt.Sprintf("Consumer output mapping %q references undeclared Skill output %q", mapRef, outName),
			})
			continue
		}
		skOutType := NormalizeFunctionalType(skOut.Type)
		if strings.TrimSpace(om.FunctionalType) != "" {
			mappedType := NormalizeFunctionalType(om.FunctionalType)
			if !ioTypesCompatible(skOutType, mappedType) {
				incompatOutputs = append(incompatOutputs, mapRef)
				issues = append(issues, SkillIOIssue{
					Field: consField, MappingRef: mapRef, Code: "incompatible-consumer-output-type",
					Severity: "error", State: SkillIOStateIncompatibleOutput,
					Message: fmt.Sprintf("Skill output %q (%s) is incompatible with consumer field %q (%s)", outName, skOutType, consField, mappedType),
				})
				continue
			}
		}
		if srcToolID := strings.TrimSpace(om.SourceToolID); srcToolID != "" {
			srcVer := strings.TrimSpace(om.SourceToolVersion)
			srcField := strings.TrimSpace(om.SourceToolOutputField)
			if validateStoreIdentifier(srcToolID, "tool_id") != nil || !isPinnedToolVersion(srcVer) || srcField == "" {
				incompatOutputs = append(incompatOutputs, mapRef)
				issues = append(issues, SkillIOIssue{
					Field: outName, MappingRef: mapRef, Code: "invalid-source-tool-output-ref",
					Severity: "error", State: SkillIOStateIncompatibleOutput,
					Message: fmt.Sprintf("Output mapping %q requires valid source_tool_id, pinned source_tool_version, and source_tool_output_field", mapRef),
				})
				continue
			}
			// Resolve authoritative ToolOutputContract first, falling back to pinned ToolDefinition.OutputParameters.
			var fieldType FunctionalType
			var foundField bool
			var sourceEnv string
			var hasSource bool

			if oc, oErr := s.lookupPinnedToolOutputContract(ctx, tenantID, srcToolID, srcVer); oErr == nil && oc != nil {
				hasSource = true
				sourceEnv = oc.EnvironmentID
				if !EnvironmentVisibleToCaller(auth, oc.EnvironmentID) {
					restrictedInputs = append(restrictedInputs, mapRef)
					issues = append(issues, SkillIOIssue{
						Field: outName, MappingRef: mapRef, Code: string(ErrorCodeRestrictedInput),
						Severity: "error", State: SkillIOStateRestrictedInput,
						Message: fmt.Sprintf("Source Tool output contract for %q is restricted in caller scope", mapRef),
					})
					continue
				}
				if !dependencyEnvCompatible(skill.EnvironmentID, oc.EnvironmentID) || (effEnv != "" && !dependencyEnvCompatible(effEnv, oc.EnvironmentID)) {
					restrictedInputs = append(restrictedInputs, mapRef)
					issues = append(issues, SkillIOIssue{
						Field: outName, MappingRef: mapRef, Code: string(ErrorCodeCrossScopeBlocked),
						Severity: "error", State: SkillIOStateRestrictedInput,
						Message: fmt.Sprintf("Source Tool output contract for %q violates Skill environment scope (cross-scope-blocked)", mapRef),
					})
					continue
				}
				for _, f := range oc.Fields {
					if strings.TrimSpace(f.Name) == srcField {
						fieldType = NormalizeFunctionalType(f.FunctionalType)
						foundField = true
						break
					}
				}
			}
			if !hasSource {
				if td, _ := s.lookupPinnedTool(ctx, tenantID, srcToolID, srcVer); td != nil {
					hasSource = true
					sourceEnv = td.EnvironmentID
					if !EnvironmentVisibleToCaller(auth, td.EnvironmentID) {
						restrictedInputs = append(restrictedInputs, mapRef)
						issues = append(issues, SkillIOIssue{
							Field: outName, MappingRef: mapRef, Code: string(ErrorCodeRestrictedInput),
							Severity: "error", State: SkillIOStateRestrictedInput,
							Message: fmt.Sprintf("Source Tool for output mapping %q is restricted in caller scope", mapRef),
						})
						continue
					}
					if !dependencyEnvCompatible(skill.EnvironmentID, td.EnvironmentID) || (effEnv != "" && !dependencyEnvCompatible(effEnv, td.EnvironmentID)) {
						restrictedInputs = append(restrictedInputs, mapRef)
						issues = append(issues, SkillIOIssue{
							Field: outName, MappingRef: mapRef, Code: string(ErrorCodeCrossScopeBlocked),
							Severity: "error", State: SkillIOStateRestrictedInput,
							Message: fmt.Sprintf("Source Tool for output mapping %q violates Skill environment scope (cross-scope-blocked)", mapRef),
						})
						continue
					}
					for _, op := range td.OutputParameters {
						if strings.TrimSpace(op.Name) == srcField {
							fieldType = NormalizeFunctionalType(op.Type)
							foundField = true
							break
						}
					}
				}
			}
			_ = sourceEnv
			if !hasSource {
				incompatOutputs = append(incompatOutputs, mapRef)
				issues = append(issues, SkillIOIssue{
					Field: outName, MappingRef: mapRef, Code: "missing-source-tool-output-contract",
					Severity: "error", State: SkillIOStateIncompatibleOutput,
					Message: fmt.Sprintf("Pinned Tool %s@%s output contract referenced by %q was not found", srcToolID, srcVer, mapRef),
				})
				continue
			}
			if !foundField {
				incompatOutputs = append(incompatOutputs, mapRef)
				issues = append(issues, SkillIOIssue{
					Field: outName, MappingRef: mapRef, Code: "missing-tool-output-field",
					Severity: "error", State: SkillIOStateIncompatibleOutput,
					Message: fmt.Sprintf("Tool %s@%s does not declare output field %q mapped to Skill output %q", srcToolID, srcVer, srcField, outName),
				})
				continue
			}
			if !ioTypesCompatible(fieldType, skOutType) {
				incompatOutputs = append(incompatOutputs, mapRef)
				issues = append(issues, SkillIOIssue{
					Field: outName, MappingRef: mapRef, Code: "incompatible-tool-output-type",
					Severity: "error", State: SkillIOStateIncompatibleOutput,
					Message: fmt.Sprintf("Tool %s@%s output %q (%s) is incompatible with Skill output %q (%s)", srcToolID, srcVer, srcField, fieldType, outName, skOutType),
				})
				continue
			}
		}
	}

	return validatedMaps, secViews, issues, missingInputs, restrictedInputs, incompatOutputs, allSecretsVerified
}

func buildSkillIOParameterViews(skill *SkillDefinition, mappedSensitive map[string]bool) ([]SkillIOParameterView, []SkillIOParameterView) {
	toolMapByInput := make(map[string][]string)
	for _, tm := range skill.ToolInputMappings {
		if tm.SourceKind == SkillIOMappingSourceSkillInput && strings.TrimSpace(tm.SkillInputName) != "" {
			ref := fmt.Sprintf("%s@%s.%s", strings.TrimSpace(tm.ToolID), strings.TrimSpace(tm.ToolVersion), strings.TrimSpace(tm.TargetParameter))
			toolMapByInput[strings.TrimSpace(tm.SkillInputName)] = append(toolMapByInput[strings.TrimSpace(tm.SkillInputName)], ref)
		}
	}
	consMapByOutput := make(map[string][]string)
	for _, om := range skill.ConsumerOutputMappings {
		if strings.TrimSpace(om.SkillOutputName) != "" {
			ref := fmt.Sprintf("%s.%s", strings.TrimSpace(om.ConsumerProduct), strings.TrimSpace(om.ConsumerField))
			consMapByOutput[strings.TrimSpace(om.SkillOutputName)] = append(consMapByOutput[strings.TrimSpace(om.SkillOutputName)], ref)
		}
	}

	inputs := make([]SkillIOParameterView, 0, len(skill.InputSchema))
	for _, p := range skill.InputSchema {
		pName := strings.TrimSpace(p.Name)
		ft := NormalizeFunctionalType(p.Type)
		sens := ft == FunctionalTypeSecretRef || looksLikeSensitiveParamName(pName) || mappedSensitive[pName] || containsSecretInAny(p.DefaultValue)
		defVal := deepCopyValue(p.DefaultValue)
		if sens && defVal != nil {
			defVal = "***"
		}
		secOwner := ""
		if ft == FunctionalTypeSecretRef {
			secOwner = "Settings"
		}
		mapped := cloneStrings(toolMapByInput[strings.TrimSpace(p.Name)])
		sort.Strings(mapped)
		inputs = append(inputs, SkillIOParameterView{
			Name:           strings.TrimSpace(p.Name),
			FunctionalType: ft,
			Required:       p.Required,
			IsSensitive:    sens,
			SecretOwner:    secOwner,
			Description:    redactOutputText(p.Description, nil),
			MaskedDefault:  defVal,
			MappedToTools:  mapped,
		})
	}
	outputs := make([]SkillIOParameterView, 0, len(skill.OutputSchema))
	for _, p := range skill.OutputSchema {
		ft := NormalizeFunctionalType(p.Type)
		sens := ft == FunctionalTypeSecretRef || looksLikeSensitiveParamName(p.Name)
		defVal := deepCopyValue(p.DefaultValue)
		if sens && defVal != nil {
			defVal = "***"
		}
		mapped := cloneStrings(consMapByOutput[strings.TrimSpace(p.Name)])
		sort.Strings(mapped)
		outputs = append(outputs, SkillIOParameterView{
			Name:            strings.TrimSpace(p.Name),
			FunctionalType:  ft,
			Required:        p.Required,
			IsSensitive:     sens,
			Description:     redactOutputText(p.Description, nil),
			MaskedDefault:   defVal,
			MappedConsumers: mapped,
		})
	}
	return inputs, outputs
}

func summarizeSkillIOMappingRefs(skill *SkillDefinition) []string {
	if skill == nil {
		return nil
	}
	refs := make([]string, 0, len(skill.ToolInputMappings)+len(skill.ConsumerOutputMappings))
	for _, m := range skill.ToolInputMappings {
		src := string(m.SourceKind)
		switch m.SourceKind {
		case SkillIOMappingSourceSkillInput:
			src = "input:" + strings.TrimSpace(m.SkillInputName)
		case SkillIOMappingSourceSecretRef:
			if m.SecretRef != nil {
				src = "secret-ref:" + strings.TrimSpace(m.SecretRef.RefID)
			}
		case SkillIOMappingSourceEntityRef:
			if m.EntityRef != nil {
				src = "entity-ref:" + strings.TrimSpace(m.EntityRef.RefID)
			}
		case SkillIOMappingSourceAssetRef:
			if m.QueryAssetRef != nil {
				src = "asset-ref:" + strings.TrimSpace(m.QueryAssetRef.AssetID)
			}
		case SkillIOMappingSourceLiteral:
			src = "literal"
		}
		refs = append(refs, fmt.Sprintf("tool:%s@%s.%s<-%s", strings.TrimSpace(m.ToolID), strings.TrimSpace(m.ToolVersion), strings.TrimSpace(m.TargetParameter), src))
	}
	for _, om := range skill.ConsumerOutputMappings {
		refs = append(refs, fmt.Sprintf("out:%s->%s.%s", strings.TrimSpace(om.SkillOutputName), strings.TrimSpace(om.ConsumerProduct), strings.TrimSpace(om.ConsumerField)))
	}
	sort.Strings(refs)
	return refs
}

// -------------------------------------------------------------------------
// Class 0 — Inspect Skill I/O & Parameter Contract (CAP-STD-012 §11, §12, §15)
// -------------------------------------------------------------------------

// InspectSkillIOContract returns the Class 0 read-only CAP-STD-012 functional I/O contract projection
// with opaque Settings-owned Secret References and deterministic structural health assessment.
func (s *SkillIOService) InspectSkillIOContract(
	ctx context.Context,
	auth AuthContext,
	req InspectSkillIOContractRequest,
) (*SkillIOContractView, *ErrorEnvelope) {
	corr, corrErr := s.resolveCorr(req.CorrelationID)
	if corrErr != nil {
		return nil, corrErr
	}
	if s == nil || s.skillStore == nil {
		return nil, NewError(ErrorCodeInternalError, "skill I/O service is unavailable", corr, 500, false)
	}
	if errEnv := checkSkillReadAuth(auth, req.TenantRef, corr); errEnv != nil {
		return nil, errEnv
	}
	reqEnv, envErr := validateCompositionReqEnv(auth, req.EnvironmentID, corr)
	if envErr != nil {
		return nil, envErr
	}
	tenantID := strings.TrimSpace(req.TenantRef)
	skill, effEnv, errEnv := s.resolveSkill(ctx, auth, tenantID, req.SkillID, req.Version, reqEnv, corr)
	if errEnv != nil {
		return nil, errEnv
	}

	now := s.nowUTC()
	view := s.buildContractView(ctx, auth, skill, tenantID, effEnv, corr, now)
	if !req.SkipAudit {
		s.appendAudit(SkillIOAuditRecord{
			EventID:          s.nextID("aud-std012"),
			Action:           "inspect-skill-io",
			TenantID:         tenantID,
			EnvironmentID:    effEnv,
			SkillID:          skill.ID,
			SkillVersion:     skill.Version.SemVer,
			ActorPrincipalID: auth.PrincipalID,
			Reason:           "inspect-skill-io-contract",
			MappingRefs:      summarizeSkillIOMappingRefs(skill),
			ValidationState:  string(view.State),
			CorrelationID:    corr,
			Timestamp:        now,
		})
	}
	return view, nil
}

func (s *SkillIOService) buildContractView(
	ctx context.Context,
	auth AuthContext,
	skill *SkillDefinition,
	tenantID, effEnv, corr string,
	now time.Time,
) *SkillIOContractView {
	_, mappedSensitive := s.collectMappedTargetMetadata(ctx, auth, skill, tenantID, effEnv)
	inputs, outputs := buildSkillIOParameterViews(skill, mappedSensitive)
	valMaps, secViews, issues, _, _, _, _ := s.evaluateMappingsAndOutputs(ctx, auth, skill, tenantID, effEnv, nil, nil, nil, nil, false)
	if secViews == nil {
		secViews = []SkillIOSecretRefView{}
	}

	projectedToolMaps := cloneSkillToolInputMappings(skill.ToolInputMappings)
	for i := range projectedToolMaps {
		isSens := projectedToolMaps[i].IsSensitive || containsSecretInAny(projectedToolMaps[i].LiteralValue)
		if i < len(valMaps) && valMaps[i].IsMasked {
			isSens = true
		}
		if isSens {
			projectedToolMaps[i].IsSensitive = true
			if projectedToolMaps[i].SourceKind == SkillIOMappingSourceLiteral && projectedToolMaps[i].LiteralValue != nil {
				projectedToolMaps[i].LiteralValue = "***"
			}
			sanitizeSkillToolInputMapping(&projectedToolMaps[i])
		}
	}

	state := SkillIOStateUnvalidated
	hasError := false
	for _, iss := range issues {
		if iss.Severity == "" || iss.Severity == "error" {
			hasError = true
			state = mergeSkillIOState(state, iss.State)
		}
	}
	uiState := "ready"
	if hasError {
		uiState = "partial"
		if state == SkillIOStateRestrictedInput || state == SkillIOStateIncompatibleOutput {
			uiState = "error"
		}
	}

	return &SkillIOContractView{
		SkillID:                        skill.ID,
		SkillVersion:                   skill.Version.SemVer,
		DisplayName:                    skill.DisplayName,
		TenantID:                       skill.TenantID,
		EnvironmentID:                  effEnv,
		SkillFunctionalState:           skill.FunctionalState,
		State:                          state,
		UIState:                        uiState,
		Inputs:                         inputs,
		Outputs:                        outputs,
		ToolInputMappings:              projectedToolMaps,
		ConsumerOutputMappings:         cloneSkillConsumerOutputMappings(skill.ConsumerOutputMappings),
		SecretReferences:               secViews,
		Issues:                         issues,
		FunctionalContractOnly:         true,
		TechnicalFormatDeferred:        true,
		ToolInvokePermissionsInherited: false,
		InheritedToolInvokePermissions: []string{},
		AutoPromotionForbidden:         true,
		WorkflowBindingAutomatic:       false,
		RawSecretsAllowed:              false,
		DeterministicEvaluated:         true,
		AIRequired:                     false,
		IsExecutable:                   false,
		DeploymentDeferredSTD4:         true,
		CorrelationID:                  corr,
		EvaluatedAt:                    now,
	}
}

// -------------------------------------------------------------------------
// Class 1 — Deterministic AI-Free Skill I/O Binding & Mapping Validation (CAP-STD-012 §12, §14, §25)
// -------------------------------------------------------------------------

// ValidateSkillIOBindings deterministically validates consumer input bindings against Skill.InputSchema,
// live Platform Settings Secret References, pinned Tool input mappings, and consumer output mappings
// with zero AI dependency and zero invented default values.
func (s *SkillIOService) ValidateSkillIOBindings(
	ctx context.Context,
	auth AuthContext,
	req ValidateSkillIOBindingsRequest,
) (*SkillIOValidationResult, *ErrorEnvelope) {
	corr, corrErr := s.resolveCorr(req.CorrelationID)
	if corrErr != nil {
		return nil, corrErr
	}
	if s == nil || s.skillStore == nil {
		return nil, NewError(ErrorCodeInternalError, "skill I/O service is unavailable", corr, 500, false)
	}
	if errEnv := checkSkillReadAuth(auth, req.TenantRef, corr); errEnv != nil {
		return nil, errEnv
	}
	reqEnv, envErr := validateCompositionReqEnv(auth, req.EnvironmentID, corr)
	if envErr != nil {
		return nil, envErr
	}
	if hasControlRune(req.ConsumerProduct) || containsPotentialSecretLiteral(req.ConsumerProduct) ||
		hasControlRune(req.ConsumerObjectRef) || containsPotentialSecretLiteral(req.ConsumerObjectRef) {
		return nil, NewError(ErrorCodeInvalidInput, "consumer_product or consumer_object_ref contains forbidden characters or secrets", corr, 400, false)
	}
	tenantID := strings.TrimSpace(req.TenantRef)
	skill, effEnv, errEnv := s.resolveSkill(ctx, auth, tenantID, req.SkillID, req.Version, reqEnv, corr)
	if errEnv != nil {
		return nil, errEnv
	}

	now := s.nowUTC()
	var issues []SkillIOIssue
	var validatedBindings []ValidatedBinding
	var secViews []SkillIOSecretRefView
	maskedSet := make(map[string]bool)
	missingSet := make(map[string]bool)
	restrictedSet := make(map[string]bool)
	incompatSet := make(map[string]bool)

	addMissing := func(name string) {
		if !missingSet[name] {
			missingSet[name] = true
		}
	}
	addRestricted := func(name string) {
		if !restrictedSet[name] {
			restrictedSet[name] = true
		}
	}
	addIncompat := func(name string) {
		if !incompatSet[name] {
			incompatSet[name] = true
		}
	}

	// 1. Collect target Tool secret policies & sensitivity BEFORE building Skill input contract so
	// misdeclared Skill inputs feeding sensitive/secret-ref Tool parameters are ALWAYS masked.
	mappedSecretPolicies, mappedSensitiveInputs := s.collectMappedTargetMetadata(ctx, auth, skill, tenantID, effEnv)

	// Build Skill input parameter contract (strictly NO invented defaults for required inputs!)
	paramByName := make(map[string]Parameter, len(skill.InputSchema))
	contractParams := make([]InputParameterDefinition, 0, len(skill.InputSchema))
	for _, p := range skill.InputSchema {
		pName := strings.TrimSpace(p.Name)
		if pName == "" {
			continue
		}
		paramByName[pName] = p
		ft := NormalizeFunctionalType(p.Type)
		isSens := ft == FunctionalTypeSecretRef || looksLikeSensitiveParamName(pName) || mappedSensitiveInputs[pName]
		if isSens {
			maskedSet[pName] = true
		}
		var defVal any
		if !p.Required && p.DefaultValue != nil {
			defVal = deepCopyValue(p.DefaultValue)
		}
		var secPolicy *SecretRefPolicy
		if ft == FunctionalTypeSecretRef {
			secPolicy = &SecretRefPolicy{AllowPlaintext: false}
		}
		contractParams = append(contractParams, InputParameterDefinition{
			Name:            pName,
			FunctionalType:  ft,
			Description:     p.Description,
			Required:        p.Required,
			DefaultValue:    defVal,
			IsSensitive:     isSens,
			SecretRefPolicy: secPolicy,
		})
	}

	// Index consumer-supplied bindings (reject duplicates & unknown parameters once, without duplicate issues)
	bindingByName := make(map[string]InputBinding, len(req.Bindings))
	boundInputs := make(map[string]bool, len(req.Bindings))
	cleanBindings := make([]InputBinding, 0, len(req.Bindings))
	for _, rawB := range req.Bindings {
		bName := strings.TrimSpace(rawB.ParameterName)
		if bName == "" {
			issues = append(issues, SkillIOIssue{
				Field: "", Code: "invalid-binding-name", Severity: "error",
				State: SkillIOStateInvalid, Message: "Input binding requires a non-empty parameter_name",
			})
			continue
		}
		if _, dup := bindingByName[bName]; dup {
			issues = append(issues, SkillIOIssue{
				Field: bName, Code: "duplicate-input-binding", Severity: "error",
				State: SkillIOStateInvalid, Message: fmt.Sprintf("Duplicate input binding for parameter %q", bName),
			})
			continue
		}
		if _, known := paramByName[bName]; !known {
			issues = append(issues, SkillIOIssue{
				Field: bName, Code: "unknown-skill-input", Severity: "error",
				State: SkillIOStateInvalid, Message: fmt.Sprintf("Binding provided for undeclared Skill input %q", bName),
			})
			continue
		}
		clonedB := rawB.Clone()
		bindingByName[bName] = clonedB
		cleanBindings = append(cleanBindings, clonedB)
		if !isBindingEmpty(clonedB) {
			boundInputs[bName] = true
		}
	}

	// Run CAP-STD-004 deterministic binding validation over the Skill input contract.
	skillInputContract := &ToolInputContract{
		ToolID:        skill.ID,
		ToolVersion:   skill.Version.SemVer,
		TenantID:      tenantID,
		EnvironmentID: effEnv,
		Parameters:    contractParams,
	}
	scope := ScopeFromAuth(&auth)
	scope.TenantID = tenantID
	scope.EnvironmentID = effEnv

	detOutcome := DeterministicValidateInputBindings(skillInputContract, cleanBindings, scope, corr)
	for _, p := range detOutcome.MaskedParameters {
		maskedSet[strings.TrimSpace(p)] = true
	}
	for _, iss := range detOutcome.Issues {
		if iss.Severity != "" && iss.Severity != "error" {
			continue
		}
		st := SkillIOStateInvalid
		switch iss.State {
		case ValidationStateMissingInput:
			st = SkillIOStateMissingInput
			addMissing(strings.TrimSpace(iss.ParameterName))
		case ValidationStateRestrictedInput, ValidationStateCrossScopeBlocked:
			st = SkillIOStateRestrictedInput
			addRestricted(strings.TrimSpace(iss.ParameterName))
		default:
			st = SkillIOStateInvalid
		}
		issues = append(issues, SkillIOIssue{
			Field:    strings.TrimSpace(iss.ParameterName),
			Code:     iss.Code,
			Severity: "error",
			State:    st,
			Message:  redactOutputText(iss.Message, nil),
		})
	}

	// Extra plaintext secret & live Platform Settings SecretReferenceAuthorizer checks on every bound input!
	hasAnySecret := false
	allSecretsVerified := true
	verifiedSecretMeta := make(map[string]SkillIOSecretRefView)

	for _, pDef := range contractParams {
		pName := pDef.Name
		b, provided := bindingByName[pName]
		if !provided || isBindingEmpty(b) {
			if pDef.Required {
				addMissing(pName)
			}
			continue
		}
		if pDef.FunctionalType == FunctionalTypeSecretRef {
			hasAnySecret = true
			maskedSet[pName] = true
			if b.Value != nil && !isNilLiteral(b.Value) {
				allSecretsVerified = false
				addRestricted(pName)
				issues = append(issues, SkillIOIssue{
					Field: pName, Code: string(ErrorCodeRestrictedInput), Severity: "error",
					State:   SkillIOStateRestrictedInput,
					Message: fmt.Sprintf("Plaintext values are strictly forbidden for secret-ref Skill input %q; use an opaque Platform Settings ref", pName),
				})
				continue
			}
			policies := mappedSecretPolicies[pName]
			if len(policies) == 0 {
				policies = []*SecretRefPolicy{pDef.SecretRefPolicy}
			}
			var lastView SkillIOSecretRefView
			paramFailed := false
			for _, pol := range policies {
				sv, sIss := s.verifySecretRefLive(ctx, auth, tenantID, effEnv, pName, "skill-input:"+pName, b.SecretRef, pol)
				lastView = sv
				if sIss != nil {
					paramFailed = true
					allSecretsVerified = false
					addRestricted(pName)
					issues = append(issues, *sIss)
				}
			}
			if paramFailed && lastView.AuthStatus == "authorized" {
				lastView.AuthStatus = "restricted"
			}
			secViews = append(secViews, lastView)
			verifiedSecretMeta[pName] = lastView
		} else {
			if b.SourceType != "" && !bindingSourceTypeAllowedForFunctionalType(b.SourceType, pDef.FunctionalType) {
				st := SkillIOStateInvalid
				if b.SourceType == BindingSourceSecretRef || (!isNilLiteral(b.Value) && containsSecretInAny(b.Value)) {
					st = SkillIOStateRestrictedInput
					maskedSet[pName] = true
					addRestricted(pName)
				}
				issues = append(issues, SkillIOIssue{
					Field: pName, Code: string(ErrorCodeInvalidInput), Severity: "error",
					State:   st,
					Message: fmt.Sprintf("Input binding source_type %q is not valid for Skill input %q (%s)", b.SourceType, pName, pDef.FunctionalType),
				})
			}
			if !isNilLiteral(b.Value) && containsSecretInAny(b.Value) {
				maskedSet[pName] = true
				addRestricted(pName)
				issues = append(issues, SkillIOIssue{
					Field: pName, Code: string(ErrorCodeRestrictedInput), Severity: "error",
					State:   SkillIOStateRestrictedInput,
					Message: fmt.Sprintf("Raw secret literal detected in Skill input %q; secrets must pass as opaque Settings Secret References", pName),
				})
			}
			if (b.EntityRef != nil && (containsPotentialSecretLiteral(b.EntityRef.RefID) || containsPotentialSecretLiteral(b.EntityRef.Kind))) ||
				(b.QueryAssetRef != nil && containsPotentialSecretLiteral(b.QueryAssetRef.AssetID)) {
				maskedSet[pName] = true
				addRestricted(pName)
				issues = append(issues, SkillIOIssue{
					Field: pName, Code: string(ErrorCodeRestrictedInput), Severity: "error",
					State:   SkillIOStateRestrictedInput,
					Message: fmt.Sprintf("Raw secret literal detected in reference payload for Skill input %q", pName),
				})
			}
		}
	}

	// Build sanitized ValidatedBindings preserving masked *** and Settings owner.
	for _, vb := range detOutcome.ValidatedBindings {
		cp := vb
		pName := strings.TrimSpace(cp.ParameterName)
		if cp.FunctionalType == FunctionalTypeSecretRef {
			cp.Owner = "Settings"
			cp.IsMasked = true
			cp.MaskedValue = "***"
			if sv, ok := verifiedSecretMeta[pName]; ok {
				cp.RefID = sv.RefID
				cp.SecretType = sv.SecretType
				cp.SecretVersion = sv.SecretVersion
				cp.SecretExpiresAt = sv.ExpiresAt
				if sv.EnvironmentID != "" {
					cp.EnvironmentID = sv.EnvironmentID
				}
				if sv.AuthStatus != "authorized" {
					cp.ValidationState = ValidationStateRestrictedInput
				}
			}
		} else if maskedSet[pName] || cp.IsMasked {
			cp.IsMasked = true
			if cp.MaskedValue != nil {
				cp.MaskedValue = "***"
			}
		}
		validatedBindings = append(validatedBindings, cp)
	}
	if validatedBindings == nil {
		validatedBindings = []ValidatedBinding{}
	}

	// 2. Evaluate Tool input mappings & Consumer output mappings
	// Build effectiveBindings combining caller-supplied bindings with explicit optional Skill defaults
	// so mapped Tool constraints validate effective defaulted values too (while boundInputs stays
	// strictly caller-supplied so required Tool parameters never invent or fall back to defaults).
	effectiveBindings := make(map[string]InputBinding, len(contractParams))
	for name, b := range bindingByName {
		if boundInputs[name] {
			effectiveBindings[name] = b.Clone()
		}
	}
	for _, pDef := range contractParams {
		pName := pDef.Name
		if boundInputs[pName] || pDef.Required || pDef.DefaultValue == nil || isNilLiteral(pDef.DefaultValue) {
			continue
		}
		if pDef.IsSensitive || containsSecretInAny(pDef.DefaultValue) {
			maskedSet[pName] = true
			addRestricted(pName)
			issues = append(issues, SkillIOIssue{
				Field: pName, Code: string(ErrorCodeRestrictedInput), Severity: "error",
				State:   SkillIOStateRestrictedInput,
				Message: fmt.Sprintf("Plaintext default_value is forbidden on sensitive Skill input %q; use a Platform Settings secret-ref", pName),
			})
			continue
		}
		defBind := InputBinding{
			ParameterName: pName,
			TenantID:      tenantID,
			EnvironmentID: effEnv,
		}
		switch pDef.FunctionalType {
		case FunctionalTypeEntityRef:
			defBind.SourceType = BindingSourceEntityRef
			switch dv := pDef.DefaultValue.(type) {
			case *EntityReference:
				if dv != nil {
					cp := *dv
					defBind.EntityRef = &cp
				}
			case EntityReference:
				cp := dv
				defBind.EntityRef = &cp
			default:
				defBind.Value = deepCopyValue(pDef.DefaultValue)
			}
		case FunctionalTypeQueryAssetRef:
			defBind.SourceType = BindingSourceAssetRef
			switch dv := pDef.DefaultValue.(type) {
			case *QueryAssetReference:
				if dv != nil {
					cp := *dv
					defBind.QueryAssetRef = &cp
				}
			case QueryAssetReference:
				cp := dv
				defBind.QueryAssetRef = &cp
			default:
				defBind.Value = deepCopyValue(pDef.DefaultValue)
			}
		default:
			defBind.SourceType = BindingSourceLiteral
			defBind.Value = deepCopyValue(pDef.DefaultValue)
		}
		effectiveBindings[pName] = defBind
	}

	failedInputs := make(map[string]SkillIOState)
	for _, iss := range issues {
		if (iss.Severity == "" || iss.Severity == "error") && strings.TrimSpace(iss.Field) != "" {
			f := strings.TrimSpace(iss.Field)
			failedInputs[f] = mergeSkillIOState(failedInputs[f], iss.State)
		}
	}
	valToolMaps, mapSecViews, mapIssues, mapMissing, mapRestricted, mapIncompat, mapSecretsOK :=
		s.evaluateMappingsAndOutputs(ctx, auth, skill, tenantID, effEnv, boundInputs, effectiveBindings, failedInputs, verifiedSecretMeta, true)
	if len(mapSecViews) > 0 {
		hasAnySecret = true
		secViews = append(secViews, mapSecViews...)
	}
	if !mapSecretsOK {
		allSecretsVerified = false
	}
	issues = append(issues, mapIssues...)
	for _, m := range mapMissing {
		addMissing(m)
	}
	for _, r := range mapRestricted {
		addRestricted(r)
	}
	for _, ic := range mapIncompat {
		addIncompat(ic)
	}
	if valToolMaps == nil {
		valToolMaps = []SkillValidatedToolMapping{}
	}
	if secViews == nil {
		secViews = []SkillIOSecretRefView{}
	}

	// 3. Aggregate canonical CAP-STD-012 §14 state
	state := SkillIOStateValid
	for _, iss := range issues {
		if iss.Severity == "" || iss.Severity == "error" {
			state = mergeSkillIOState(state, iss.State)
		}
	}
	valid := state == SkillIOStateValid
	uiState := "ready"
	if !valid {
		uiState = "error"
		if state == SkillIOStateMissingInput && len(restrictedSet) == 0 && len(incompatSet) == 0 {
			uiState = "partial"
		}
	}

	toSorted := func(m map[string]bool) []string {
		if len(m) == 0 {
			return nil
		}
		out := make([]string, 0, len(m))
		for k := range m {
			if k != "" {
				out = append(out, k)
			}
		}
		sort.Strings(out)
		return out
	}
	maskedParams := toSorted(maskedSet)
	if maskedParams == nil {
		maskedParams = []string{}
	}

	res := &SkillIOValidationResult{
		SkillID:                        skill.ID,
		SkillVersion:                   skill.Version.SemVer,
		TenantID:                       tenantID,
		EnvironmentID:                  effEnv,
		ConsumerProduct:                strings.TrimSpace(req.ConsumerProduct),
		ConsumerObjectRef:              strings.TrimSpace(req.ConsumerObjectRef),
		Valid:                          valid,
		State:                          state,
		UIState:                        uiState,
		ValidatedBindings:              validatedBindings,
		ValidatedToolMappings:          valToolMaps,
		OutputMappings:                 cloneSkillConsumerOutputMappings(skill.ConsumerOutputMappings),
		SecretReferences:               secViews,
		MaskedParameters:               maskedParams,
		MissingInputs:                  toSorted(missingSet),
		RestrictedInputs:               toSorted(restrictedSet),
		IncompatibleOutputs:            toSorted(incompatSet),
		Issues:                         issues,
		DefaultInvented:                false,
		SecretAuthorityVerified:        hasAnySecret && allSecretsVerified && valid,
		FunctionalContractOnly:         true,
		TechnicalFormatDeferred:        true,
		DeterministicValidationUsed:    true,
		AIUsed:                         false,
		CorePathFunctionalWithAIOff:    true,
		ToolInvokePermissionsInherited: false,
		InheritedToolInvokePermissions: []string{},
		AutoPromotionForbidden:         true,
		WorkflowBindingAutomatic:       false,
		RawSecretsAllowed:              false,
		IsExecutable:                   false,
		CorrelationID:                  corr,
		ValidatedAt:                    now,
	}

	if !req.SkipAudit {
		s.appendAudit(SkillIOAuditRecord{
			EventID:          s.nextID("aud-std012"),
			Action:           "validate-skill-io",
			TenantID:         tenantID,
			EnvironmentID:    effEnv,
			SkillID:          skill.ID,
			SkillVersion:     skill.Version.SemVer,
			ConsumerProduct:  strings.TrimSpace(req.ConsumerProduct),
			ActorPrincipalID: auth.PrincipalID,
			Reason:           "validate-skill-io-bindings",
			MappingRefs:      summarizeSkillIOMappingRefs(skill),
			ValidationState:  string(state),
			CorrelationID:    corr,
			Timestamp:        now,
		})
	}
	return res, nil
}

// -------------------------------------------------------------------------
// Class 1 — Deterministic AI-Off Mapping Suggestion (CAP-STD-012 §13, §25 Given 3)
// -------------------------------------------------------------------------

func bindingSourceTypeAllowedForFunctionalType(st BindingSourceType, ft FunctionalType) bool {
	switch ft {
	case FunctionalTypeSecretRef:
		return st == BindingSourceSecretRef
	case FunctionalTypeEntityRef:
		return st == BindingSourceEntityRef
	case FunctionalTypeQueryAssetRef:
		return st == BindingSourceAssetRef || st == BindingSourceEntityRef
	default:
		return st == BindingSourceLiteral
	}
}

func (s *SkillIOService) collectMappedTargetMetadata(
	ctx context.Context,
	auth AuthContext,
	skill *SkillDefinition,
	tenantID, effEnv string,
) (map[string][]*SecretRefPolicy, map[string]bool) {
	policies := make(map[string][]*SecretRefPolicy)
	sensitiveInputs := make(map[string]bool)
	for _, m := range skill.ToolInputMappings {
		if m.SourceKind != SkillIOMappingSourceSkillInput {
			continue
		}
		inName := strings.TrimSpace(m.SkillInputName)
		tID := strings.TrimSpace(m.ToolID)
		tVer := strings.TrimSpace(m.ToolVersion)
		targetParam := strings.TrimSpace(m.TargetParameter)
		if inName == "" || validateStoreIdentifier(tID, "tool_id") != nil || !isPinnedToolVersion(tVer) || targetParam == "" {
			continue
		}
		if m.IsSensitive || looksLikeSensitiveParamName(targetParam) {
			sensitiveInputs[inName] = true
		}
		toolDef, _ := s.lookupPinnedTool(ctx, tenantID, tID, tVer)
		if toolDef == nil || !EnvironmentVisibleToCaller(auth, toolDef.EnvironmentID) ||
			!dependencyEnvCompatible(skill.EnvironmentID, toolDef.EnvironmentID) ||
			(effEnv != "" && !dependencyEnvCompatible(effEnv, toolDef.EnvironmentID)) {
			continue
		}
		tc := projectToolInputContract(toolDef)
		for _, tp := range tc.Parameters {
			if strings.TrimSpace(tp.Name) != targetParam {
				continue
			}
			tpType := NormalizeFunctionalType(string(tp.FunctionalType))
			if tpType == FunctionalTypeSecretRef || tp.IsSensitive || tp.SecretRefPolicy != nil || looksLikeSensitiveParamName(targetParam) {
				sensitiveInputs[inName] = true
			}
			if tp.SecretRefPolicy != nil {
				pol := *tp.SecretRefPolicy
				pol.AllowedSecretTypes = cloneStrings(tp.SecretRefPolicy.AllowedSecretTypes)
				policies[inName] = append(policies[inName], &pol)
			}
			break
		}
	}
	return policies, sensitiveInputs
}

func normalizeFieldToken(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	s = strings.ReplaceAll(s, "-", "_")
	s = strings.ReplaceAll(s, ".", "_")
	s = strings.ReplaceAll(s, " ", "_")
	return s
}

func parseAvailableFieldSpec(raw string) (string, FunctionalType) {
	tr := strings.TrimSpace(raw)
	if idx := strings.IndexByte(tr, ':'); idx > 0 && idx < len(tr)-1 {
		name := strings.TrimSpace(tr[:idx])
		typ := NormalizeFunctionalType(tr[idx+1:])
		if typ.IsValid() {
			return name, typ
		}
	}
	return tr, ""
}

func deterministicNameScore(a, b string) (float64, string) {
	na := normalizeFieldToken(a)
	nb := normalizeFieldToken(b)
	if na == "" || nb == "" {
		return 0, ""
	}
	if na == nb {
		return 1.0, "exact normalized name match"
	}
	if strings.HasSuffix(na, "_"+nb) || strings.HasSuffix(nb, "_"+na) {
		return 0.85, "canonical suffix token match"
	}
	if strings.Contains(na, nb) || strings.Contains(nb, na) {
		return 0.65, "normalized substring match"
	}
	return 0, ""
}

// SuggestSkillIOMappings produces deterministic AI-free mapping suggestions across consumer fields,
// Skill inputs/outputs, and pinned Tool dependency input/output contracts.
func (s *SkillIOService) SuggestSkillIOMappings(
	ctx context.Context,
	auth AuthContext,
	req SuggestSkillIOMappingsRequest,
) (*SkillIOMappingSuggestionResult, *ErrorEnvelope) {
	corr, corrErr := s.resolveCorr(req.CorrelationID)
	if corrErr != nil {
		return nil, corrErr
	}
	if s == nil || s.skillStore == nil {
		return nil, NewError(ErrorCodeInternalError, "skill I/O service is unavailable", corr, 500, false)
	}
	if errEnv := checkSkillReadAuth(auth, req.TenantRef, corr); errEnv != nil {
		return nil, errEnv
	}
	reqEnv, envErr := validateCompositionReqEnv(auth, req.EnvironmentID, corr)
	if envErr != nil {
		return nil, envErr
	}
	if hasControlRune(req.ConsumerProduct) || containsPotentialSecretLiteral(req.ConsumerProduct) {
		return nil, NewError(ErrorCodeInvalidInput, "invalid consumer_product", corr, 400, false)
	}
	for _, f := range req.AvailableFields {
		if hasControlRune(f) || containsPotentialSecretLiteral(f) {
			return nil, NewError(ErrorCodeRestrictedInput, "available_fields must not contain control characters or raw secret values", corr, 400, false)
		}
	}
	tenantID := strings.TrimSpace(req.TenantRef)
	skill, effEnv, errEnv := s.resolveSkill(ctx, auth, tenantID, req.SkillID, req.Version, reqEnv, corr)
	if errEnv != nil {
		return nil, errEnv
	}

	now := s.nowUTC()
	suggestions := make([]SkillIOMappingSuggestion, 0)

	type availField struct {
		name string
		typ  FunctionalType
	}
	avail := make([]availField, 0, len(req.AvailableFields))
	for _, raw := range req.AvailableFields {
		n, t := parseAvailableFieldSpec(raw)
		if n != "" {
			avail = append(avail, availField{name: n, typ: t})
		}
	}

	// 1. Consumer available_fields -> Skill.InputSchema
	for _, inp := range skill.InputSchema {
		inName := strings.TrimSpace(inp.Name)
		inType := NormalizeFunctionalType(inp.Type)
		isSec := inType == FunctionalTypeSecretRef || looksLikeSensitiveParamName(inName)
		for _, af := range avail {
			if af.typ != "" && !ioTypesCompatible(af.typ, inType) {
				continue
			}
			score, reason := deterministicNameScore(af.name, inName)
			if score == 0 {
				continue
			}
			secOwner := ""
			if isSec {
				secOwner = "Settings"
				reason += " (opaque Settings Secret Reference only; raw secret forbidden)"
			}
			suggestions = append(suggestions, SkillIOMappingSuggestion{
				Direction:         "consumer-to-skill-input",
				SourceRef:         af.name,
				TargetRef:         "skill.input:" + inName,
				FunctionalType:    inType,
				RequiresSecretRef: isSec,
				SecretOwner:       secOwner,
				Confidence:        score,
				Reason:            reason,
				Applied:           false,
			})
		}
	}

	// 2. Skill.InputSchema -> Pinned Tool dependency input parameters & Tool outputs -> Skill.OutputSchema
	for _, tdRef := range skill.ToolDependencies {
		tID := strings.TrimSpace(tdRef.ToolID)
		tVer := strings.TrimSpace(tdRef.PinnedVersion)
		toolDef, _ := s.lookupPinnedTool(ctx, tenantID, tID, tVer)
		if toolDef == nil || !EnvironmentVisibleToCaller(auth, toolDef.EnvironmentID) ||
			!dependencyEnvCompatible(skill.EnvironmentID, toolDef.EnvironmentID) ||
			(effEnv != "" && !dependencyEnvCompatible(effEnv, toolDef.EnvironmentID)) {
			continue
		}
		tc := projectToolInputContract(toolDef)
		for _, tp := range tc.Parameters {
			tpName := strings.TrimSpace(tp.Name)
			tpType := NormalizeFunctionalType(string(tp.FunctionalType))
			isSec := tpType == FunctionalTypeSecretRef || tp.IsSensitive || looksLikeSensitiveParamName(tpName)
			for _, inp := range skill.InputSchema {
				inName := strings.TrimSpace(inp.Name)
				inType := NormalizeFunctionalType(inp.Type)
				if !ioTypesCompatible(inType, tpType) {
					continue
				}
				score, reason := deterministicNameScore(inName, tpName)
				if score == 0 {
					continue
				}
				secOwner := ""
				if isSec {
					secOwner = "Settings"
				}
				suggestions = append(suggestions, SkillIOMappingSuggestion{
					Direction:         "skill-input-to-tool-input",
					SourceRef:         "skill.input:" + inName,
					TargetRef:         fmt.Sprintf("tool:%s@%s.%s", tID, tVer, tpName),
					FunctionalType:    tpType,
					RequiresSecretRef: isSec,
					SecretOwner:       secOwner,
					Confidence:        score,
					Reason:            reason,
					Applied:           false,
				})
			}
		}

		// Tool outputs -> Skill.OutputSchema
		type outCand struct {
			name string
			typ  FunctionalType
		}
		var toolOuts []outCand
		if oc, oErr := s.lookupPinnedToolOutputContract(ctx, tenantID, tID, tVer); oErr == nil && oc != nil &&
			EnvironmentVisibleToCaller(auth, oc.EnvironmentID) &&
			dependencyEnvCompatible(skill.EnvironmentID, oc.EnvironmentID) &&
			(effEnv == "" || dependencyEnvCompatible(effEnv, oc.EnvironmentID)) {
			for _, f := range oc.Fields {
				toolOuts = append(toolOuts, outCand{name: strings.TrimSpace(f.Name), typ: NormalizeFunctionalType(f.FunctionalType)})
			}
		} else {
			for _, op := range toolDef.OutputParameters {
				toolOuts = append(toolOuts, outCand{name: strings.TrimSpace(op.Name), typ: NormalizeFunctionalType(op.Type)})
			}
		}
		for _, to := range toolOuts {
			for _, so := range skill.OutputSchema {
				soName := strings.TrimSpace(so.Name)
				soType := NormalizeFunctionalType(so.Type)
				if !ioTypesCompatible(to.typ, soType) {
					continue
				}
				score, reason := deterministicNameScore(to.name, soName)
				if score == 0 {
					continue
				}
				suggestions = append(suggestions, SkillIOMappingSuggestion{
					Direction:      "tool-output-to-skill-output",
					SourceRef:      fmt.Sprintf("tool:%s@%s.output.%s", tID, tVer, to.name),
					TargetRef:      "skill.output:" + soName,
					FunctionalType: soType,
					Confidence:     score,
					Reason:         reason,
					Applied:        false,
				})
			}
		}
	}

	// 3. Skill.OutputSchema -> Consumer available_fields (excluding forbidden auto-promotion names)
	for _, so := range skill.OutputSchema {
		soName := strings.TrimSpace(so.Name)
		soType := NormalizeFunctionalType(so.Type)
		for _, af := range avail {
			if isForbiddenAutoPromotionField(af.name) {
				continue
			}
			if af.typ != "" && !ioTypesCompatible(soType, af.typ) {
				continue
			}
			score, reason := deterministicNameScore(soName, af.name)
			if score == 0 {
				continue
			}
			suggestions = append(suggestions, SkillIOMappingSuggestion{
				Direction:      "skill-output-to-consumer",
				SourceRef:      "skill.output:" + soName,
				TargetRef:      af.name,
				FunctionalType: soType,
				Confidence:     score,
				Reason:         reason + " (Skill output semantics preserved; AutoPromoted=false)",
				Applied:        false,
			})
		}
	}

	sort.Slice(suggestions, func(i, j int) bool {
		if suggestions[i].Direction != suggestions[j].Direction {
			return suggestions[i].Direction < suggestions[j].Direction
		}
		if suggestions[i].Confidence != suggestions[j].Confidence {
			return suggestions[i].Confidence > suggestions[j].Confidence
		}
		if suggestions[i].TargetRef != suggestions[j].TargetRef {
			return suggestions[i].TargetRef < suggestions[j].TargetRef
		}
		return suggestions[i].SourceRef < suggestions[j].SourceRef
	})

	if !req.SkipAudit {
		s.appendAudit(SkillIOAuditRecord{
			EventID:          s.nextID("aud-std012"),
			Action:           "suggest-skill-io",
			TenantID:         tenantID,
			EnvironmentID:    effEnv,
			SkillID:          skill.ID,
			SkillVersion:     skill.Version.SemVer,
			ConsumerProduct:  strings.TrimSpace(req.ConsumerProduct),
			ActorPrincipalID: auth.PrincipalID,
			Reason:           "suggest-skill-io-mappings-deterministic",
			ValidationState:  fmt.Sprintf("suggestions:%d", len(suggestions)),
			CorrelationID:    corr,
			Timestamp:        now,
		})
	}

	return &SkillIOMappingSuggestionResult{
		SkillID:                     skill.ID,
		SkillVersion:                skill.Version.SemVer,
		ConsumerProduct:             strings.TrimSpace(req.ConsumerProduct),
		Suggestions:                 suggestions,
		DeterministicMethod:         "normalized-token-and-functional-type-matcher-v1",
		DeterministicOnly:           true,
		AIUsed:                      false,
		CorePathFunctionalWithAIOff: true,
		ManualMappingSupported:      true,
		WorkflowBindingAutomatic:    false,
		AutoPromotionForbidden:      true,
		IsExecutable:                false,
		CorrelationID:               corr,
		GeneratedAt:                 now,
	}, nil
}

// -------------------------------------------------------------------------
// Class 2 — Edit Draft Skill I/O Mappings (CAP-STD-012 §10, §12, §20)
// -------------------------------------------------------------------------

func validateNoForbiddenIOContractFields(req UpdateSkillIOMappingsDraftRequest, corrID string) *ErrorEnvelope {
	if req.JSONSchema != nil || strings.TrimSpace(req.RuntimeSerializer) != "" ||
		req.AutoBindWorkflow || req.AllowAutoPromotion || strings.TrimSpace(req.RawSecret) != "" {
		return NewError(ErrorCodeInvalidContract,
			"Skill I/O contract forbids final JSON Schema, runtime serialization, automatic Workflow binding, auto-promotion, and raw secret payloads (CAP-STD-012 §4)",
			corrID, 400, false)
	}
	return nil
}

func validateMappingRefScope(auth AuthContext, tenantID, effEnv, refTenant, refEnv, mapKey, corrID string) *ErrorEnvelope {
	rt := strings.TrimSpace(refTenant)
	re := strings.TrimSpace(refEnv)
	if hasControlRune(refTenant) || isWildcardScopeSelector(rt) || (rt != "" && rt != tenantID) {
		return NewError(ErrorCodeCrossScopeBlocked, fmt.Sprintf("mapping %q references unauthorized tenant scope (cross-scope-blocked)", mapKey), corrID, 403, false)
	}
	if hasControlRune(refEnv) || isWildcardScopeSelector(re) ||
		(re != "" && !EnvironmentVisibleToCaller(auth, re)) ||
		(effEnv != "" && re != "" && re != effEnv) {
		return NewError(ErrorCodeCrossScopeBlocked, fmt.Sprintf("mapping %q references unauthorized environment scope (cross-scope-blocked)", mapKey), corrID, 403, false)
	}
	return nil
}

func validateAndNormalizeToolInputMappings(auth AuthContext, tenantID, effEnv string, in []SkillToolInputMapping, corrID string) ([]SkillToolInputMapping, *ErrorEnvelope) {
	if len(in) > maxSkillIOMappings {
		return nil, NewError(ErrorCodeInvalidInput, fmt.Sprintf("tool_input_mappings exceeds maximum %d entries", maxSkillIOMappings), corrID, 400, false)
	}
	out := make([]SkillToolInputMapping, 0, len(in))
	seen := make(map[string]bool, len(in))
	for _, raw := range in {
		tID := strings.TrimSpace(raw.ToolID)
		tVer := strings.TrimSpace(raw.ToolVersion)
		target := strings.TrimSpace(raw.TargetParameter)
		if validateStoreIdentifier(tID, "tool_id") != nil || isWildcardScopeSelector(tID) {
			return nil, NewError(ErrorCodeInvalidInput, fmt.Sprintf("invalid tool_id %q in tool_input_mappings", raw.ToolID), corrID, 400, false)
		}
		if !isStrictPinnedSkillSemVer(tVer) {
			return nil, NewError(ErrorCodeInvalidInput, fmt.Sprintf("tool_input_mappings for %q requires pinned SemVer (got %q)", tID, raw.ToolVersion), corrID, 400, false)
		}
		if target == "" || hasControlRune(raw.TargetParameter) || containsPotentialSecretLiteral(raw.TargetParameter) {
			return nil, NewError(ErrorCodeInvalidInput, "tool_input_mappings requires a clean non-empty target_parameter", corrID, 400, false)
		}
		if hasControlRune(raw.Description) || containsPotentialSecretLiteral(raw.Description) {
			return nil, NewError(ErrorCodeRestrictedInput, "tool_input_mappings description must not contain control characters or raw secret values", corrID, 400, false)
		}
		if !raw.SourceKind.IsValid() {
			return nil, NewError(ErrorCodeInvalidInput, fmt.Sprintf("invalid source_kind %q for mapping %s@%s.%s", raw.SourceKind, tID, tVer, target), corrID, 400, false)
		}
		key := fmt.Sprintf("%s@%s.%s", tID, tVer, target)
		if seen[key] {
			return nil, NewError(ErrorCodeInvalidInput, fmt.Sprintf("duplicate tool_input_mapping for %q", key), corrID, 400, false)
		}
		seen[key] = true

		norm := SkillToolInputMapping{
			ToolID:              tID,
			ToolVersion:         tVer,
			TargetParameter:     target,
			SourceKind:          raw.SourceKind,
			Required:            raw.Required,
			IsSensitive:         raw.IsSensitive,
			Description:         strings.TrimSpace(raw.Description),
			ToolInvokeInherited: false,
		}
		switch raw.SourceKind {
		case SkillIOMappingSourceSkillInput:
			if raw.LiteralValue != nil && !isNilLiteral(raw.LiteralValue) {
				if containsSecretInAny(raw.LiteralValue) {
					return nil, NewError(ErrorCodeRestrictedInput, fmt.Sprintf("skill-input mapping %q forbids raw literal_value", key), corrID, 400, false)
				}
				return nil, NewError(ErrorCodeInvalidInput, fmt.Sprintf("skill-input mapping %q forbids extraneous literal_value", key), corrID, 400, false)
			}
			inName := strings.TrimSpace(raw.SkillInputName)
			if inName == "" || hasControlRune(raw.SkillInputName) || containsPotentialSecretLiteral(raw.SkillInputName) {
				return nil, NewError(ErrorCodeInvalidInput, fmt.Sprintf("skill-input mapping %q requires clean skill_input_name", key), corrID, 400, false)
			}
			norm.SkillInputName = inName
		case SkillIOMappingSourceSecretRef:
			if raw.LiteralValue != nil && !isNilLiteral(raw.LiteralValue) {
				return nil, NewError(ErrorCodeRestrictedInput, fmt.Sprintf("secret-ref mapping %q forbids raw literal_value", key), corrID, 400, false)
			}
			if raw.SecretRef == nil || validateStoreIdentifier(strings.TrimSpace(raw.SecretRef.RefID), "secret_ref_id") != nil || isWildcardScopeSelector(raw.SecretRef.RefID) {
				return nil, NewError(ErrorCodeRestrictedInput, fmt.Sprintf("secret-ref mapping %q requires valid opaque secret_ref.ref_id", key), corrID, 400, false)
			}
			if owner := strings.TrimSpace(raw.SecretRef.Owner); owner != "" && !strings.EqualFold(owner, "Settings") {
				return nil, NewError(ErrorCodeRestrictedInput, fmt.Sprintf("secret-ref mapping %q must have owner Settings", key), corrID, 400, false)
			}
			if hasControlRune(raw.SecretRef.SecretType) {
				return nil, NewError(ErrorCodeInvalidInput, fmt.Sprintf("secret-ref mapping %q secret_type contains forbidden control characters", key), corrID, 400, false)
			}
			if containsPotentialSecretLiteral(raw.SecretRef.SecretType) {
				return nil, NewError(ErrorCodeRestrictedInput, fmt.Sprintf("secret-ref mapping %q secret_type must not contain raw secret values", key), corrID, 400, false)
			}
			sr := *raw.SecretRef
			if scopeErr := validateMappingRefScope(auth, tenantID, effEnv, sr.TenantID, sr.EnvironmentID, key, corrID); scopeErr != nil {
				return nil, scopeErr
			}
			sr.RefID = strings.TrimSpace(sr.RefID)
			sr.TenantID = strings.TrimSpace(sr.TenantID)
			sr.EnvironmentID = strings.TrimSpace(sr.EnvironmentID)
			sr.SecretType = strings.TrimSpace(sr.SecretType)
			sr.Mask()
			norm.SecretRef = &sr
			norm.IsSensitive = true
		case SkillIOMappingSourceEntityRef:
			if raw.LiteralValue != nil && !isNilLiteral(raw.LiteralValue) {
				if containsSecretInAny(raw.LiteralValue) {
					return nil, NewError(ErrorCodeRestrictedInput, fmt.Sprintf("entity-ref mapping %q forbids raw literal_value", key), corrID, 400, false)
				}
				return nil, NewError(ErrorCodeInvalidInput, fmt.Sprintf("entity-ref mapping %q forbids extraneous literal_value", key), corrID, 400, false)
			}
			if raw.EntityRef == nil || validateStoreIdentifier(strings.TrimSpace(raw.EntityRef.RefID), "entity_ref_id") != nil {
				return nil, NewError(ErrorCodeInvalidInput, fmt.Sprintf("entity-ref mapping %q requires valid entity_ref.ref_id", key), corrID, 400, false)
			}
			if hasControlRune(raw.EntityRef.Kind) {
				return nil, NewError(ErrorCodeInvalidInput, fmt.Sprintf("entity-ref mapping %q entity_ref.kind contains forbidden control characters", key), corrID, 400, false)
			}
			if containsPotentialSecretLiteral(raw.EntityRef.Kind) {
				return nil, NewError(ErrorCodeRestrictedInput, fmt.Sprintf("entity-ref mapping %q entity_ref.kind must not contain raw secret values", key), corrID, 400, false)
			}
			er := *raw.EntityRef
			if scopeErr := validateMappingRefScope(auth, tenantID, effEnv, er.TenantID, er.EnvironmentID, key, corrID); scopeErr != nil {
				return nil, scopeErr
			}
			er.RefID = strings.TrimSpace(er.RefID)
			er.Kind = strings.TrimSpace(er.Kind)
			er.TenantID = strings.TrimSpace(er.TenantID)
			er.EnvironmentID = strings.TrimSpace(er.EnvironmentID)
			norm.EntityRef = &er
		case SkillIOMappingSourceAssetRef:
			if raw.LiteralValue != nil && !isNilLiteral(raw.LiteralValue) {
				if containsSecretInAny(raw.LiteralValue) {
					return nil, NewError(ErrorCodeRestrictedInput, fmt.Sprintf("asset-ref mapping %q forbids raw literal_value", key), corrID, 400, false)
				}
				return nil, NewError(ErrorCodeInvalidInput, fmt.Sprintf("asset-ref mapping %q forbids extraneous literal_value", key), corrID, 400, false)
			}
			if raw.QueryAssetRef == nil || validateStoreIdentifier(strings.TrimSpace(raw.QueryAssetRef.AssetID), "asset_id") != nil {
				return nil, NewError(ErrorCodeInvalidInput, fmt.Sprintf("asset-ref mapping %q requires valid query_asset_ref.asset_id", key), corrID, 400, false)
			}
			qr := *raw.QueryAssetRef
			if scopeErr := validateMappingRefScope(auth, tenantID, effEnv, qr.TenantID, qr.EnvironmentID, key, corrID); scopeErr != nil {
				return nil, scopeErr
			}
			qr.AssetID = strings.TrimSpace(qr.AssetID)
			qr.TenantID = strings.TrimSpace(qr.TenantID)
			qr.EnvironmentID = strings.TrimSpace(qr.EnvironmentID)
			norm.QueryAssetRef = &qr
		case SkillIOMappingSourceLiteral:
			if isNilLiteral(raw.LiteralValue) {
				return nil, NewError(ErrorCodeInvalidInput, fmt.Sprintf("literal mapping %q requires non-empty literal_value", key), corrID, 400, false)
			}
			if raw.IsSensitive || looksLikeSensitiveParamName(target) || containsSecretInAny(raw.LiteralValue) {
				return nil, NewError(ErrorCodeRestrictedInput, fmt.Sprintf("literal mapping %q forbids sensitive or raw secret values", key), corrID, 400, false)
			}
			norm.LiteralValue = deepCopyValue(raw.LiteralValue)
		}
		sanitizeSkillToolInputMapping(&norm)
		out = append(out, norm)
	}
	return out, nil
}

func validateAndNormalizeConsumerOutputMappings(in []SkillConsumerOutputMapping, corrID string) ([]SkillConsumerOutputMapping, *ErrorEnvelope) {
	if len(in) > maxSkillIOMappings {
		return nil, NewError(ErrorCodeInvalidInput, fmt.Sprintf("consumer_output_mappings exceeds maximum %d entries", maxSkillIOMappings), corrID, 400, false)
	}
	out := make([]SkillConsumerOutputMapping, 0, len(in))
	seen := make(map[string]bool, len(in))
	for _, raw := range in {
		if raw.AutoPromoted {
			return nil, NewError(ErrorCodeAutoPromotionForbidden, "consumer_output_mappings forbids auto_promoted=true (CAP-STD-005 / CAP-STD-012 §4)", corrID, 400, false)
		}
		outName := strings.TrimSpace(raw.SkillOutputName)
		prod := strings.TrimSpace(raw.ConsumerProduct)
		field := strings.TrimSpace(raw.ConsumerField)
		if outName == "" || hasControlRune(raw.SkillOutputName) || containsPotentialSecretLiteral(raw.SkillOutputName) ||
			prod == "" || hasControlRune(raw.ConsumerProduct) || containsPotentialSecretLiteral(raw.ConsumerProduct) ||
			field == "" || hasControlRune(raw.ConsumerField) || containsPotentialSecretLiteral(raw.ConsumerField) {
			return nil, NewError(ErrorCodeInvalidInput, "consumer_output_mappings requires clean skill_output_name, consumer_product, and consumer_field", corrID, 400, false)
		}
		if isForbiddenAutoPromotionField(field) || isForbiddenAutoPromotionField(outName) {
			return nil, NewError(ErrorCodeAutoPromotionForbidden, fmt.Sprintf("consumer output field %q violates auto-promotion boundary (CAP-STD-005 / CAP-STD-012 §4)", field), corrID, 400, false)
		}
		if hasControlRune(raw.Description) || containsPotentialSecretLiteral(raw.Description) {
			return nil, NewError(ErrorCodeRestrictedInput, "consumer_output_mappings description must not contain control characters or raw secret values", corrID, 400, false)
		}
		funcType := strings.TrimSpace(raw.FunctionalType)
		if funcType != "" {
			nt := NormalizeFunctionalType(funcType)
			if !nt.IsValid() {
				return nil, NewError(ErrorCodeInvalidInput, fmt.Sprintf("invalid functional_type %q in consumer_output_mappings", raw.FunctionalType), corrID, 400, false)
			}
			funcType = string(nt)
		}
		srcToolID := strings.TrimSpace(raw.SourceToolID)
		srcToolVer := strings.TrimSpace(raw.SourceToolVersion)
		srcToolField := strings.TrimSpace(raw.SourceToolOutputField)
		if srcToolID != "" || srcToolVer != "" || srcToolField != "" {
			if validateStoreIdentifier(srcToolID, "tool_id") != nil || !isStrictPinnedSkillSemVer(srcToolVer) ||
				srcToolField == "" || hasControlRune(raw.SourceToolOutputField) || containsPotentialSecretLiteral(raw.SourceToolOutputField) {
				return nil, NewError(ErrorCodeInvalidInput, "consumer_output_mappings source tool reference requires valid source_tool_id, pinned source_tool_version, and source_tool_output_field", corrID, 400, false)
			}
		}
		key := fmt.Sprintf("%s->%s.%s", outName, strings.ToLower(prod), field)
		if seen[key] {
			return nil, NewError(ErrorCodeInvalidInput, fmt.Sprintf("duplicate consumer_output_mapping %q", key), corrID, 400, false)
		}
		seen[key] = true
		norm := SkillConsumerOutputMapping{
			SkillOutputName:       outName,
			ConsumerProduct:       prod,
			ConsumerField:         field,
			FunctionalType:        funcType,
			SourceToolID:          srcToolID,
			SourceToolVersion:     srcToolVer,
			SourceToolOutputField: srcToolField,
			Required:              raw.Required,
			IsSensitive:           raw.IsSensitive,
			Description:           strings.TrimSpace(raw.Description),
			AutoPromoted:          false,
		}
		sanitizeSkillConsumerOutputMapping(&norm)
		out = append(out, norm)
	}
	return out, nil
}

func computeSkillIOChangeDelta(before, after *SkillDefinition) SkillIOChangeDelta {
	toMap := func(sk *SkillDefinition) map[string]string {
		m := make(map[string]string)
		if sk == nil {
			return m
		}
		for _, tm := range sk.ToolInputMappings {
			k := fmt.Sprintf("tool:%s@%s.%s", strings.TrimSpace(tm.ToolID), strings.TrimSpace(tm.ToolVersion), strings.TrimSpace(tm.TargetParameter))
			sig := string(tm.SourceKind)
			switch tm.SourceKind {
			case SkillIOMappingSourceSkillInput:
				sig += ":" + strings.TrimSpace(tm.SkillInputName)
			case SkillIOMappingSourceSecretRef:
				if tm.SecretRef != nil {
					sig += ":" + strings.TrimSpace(tm.SecretRef.RefID)
				}
			case SkillIOMappingSourceEntityRef:
				if tm.EntityRef != nil {
					sig += ":" + strings.TrimSpace(tm.EntityRef.RefID)
				}
			case SkillIOMappingSourceAssetRef:
				if tm.QueryAssetRef != nil {
					sig += ":" + strings.TrimSpace(tm.QueryAssetRef.AssetID)
				}
			case SkillIOMappingSourceLiteral:
				sig += ":literal"
			}
			m[k] = fmt.Sprintf("%s(required=%t)", sig, tm.Required)
		}
		for _, om := range sk.ConsumerOutputMappings {
			k := fmt.Sprintf("out:%s->%s.%s", strings.TrimSpace(om.SkillOutputName), strings.TrimSpace(om.ConsumerProduct), strings.TrimSpace(om.ConsumerField))
			m[k] = fmt.Sprintf("%s@%s.%s(type=%s,required=%t)", strings.TrimSpace(om.SourceToolID), strings.TrimSpace(om.SourceToolVersion), strings.TrimSpace(om.SourceToolOutputField), strings.TrimSpace(om.FunctionalType), om.Required)
		}
		return m
	}
	bm := toMap(before)
	am := toMap(after)
	var delta SkillIOChangeDelta
	for k, av := range am {
		if bv, existed := bm[k]; !existed {
			delta.AddedRefs = append(delta.AddedRefs, fmt.Sprintf("%s=%s", k, av))
		} else if bv != av {
			delta.ChangedRefs = append(delta.ChangedRefs, fmt.Sprintf("%s(%s->%s)", k, bv, av))
		}
	}
	for k, bv := range bm {
		if _, exists := am[k]; !exists {
			delta.RemovedRefs = append(delta.RemovedRefs, fmt.Sprintf("%s=%s", k, bv))
		}
	}
	sort.Strings(delta.AddedRefs)
	sort.Strings(delta.RemovedRefs)
	sort.Strings(delta.ChangedRefs)
	return delta
}

// UpdateSkillIOMappingsDraft updates conceptual Skill input/output schemas and Tool/consumer mappings
// on a mutable draft/partial Skill with optimistic CAS, anti-secret/anti-§4 enforcement, durable
// FileSkillStore persistence, and §20 audit provenance.
func (s *SkillIOService) UpdateSkillIOMappingsDraft(
	ctx context.Context,
	auth AuthContext,
	req UpdateSkillIOMappingsDraftRequest,
) (*UpdateSkillIOMappingsDraftResult, *ErrorEnvelope) {
	corr, corrErr := s.resolveCorr(req.CorrelationID)
	if corrErr != nil {
		return nil, corrErr
	}
	if s == nil || s.skillStore == nil {
		return nil, NewError(ErrorCodeInternalError, "skill I/O service is unavailable", corr, 500, false)
	}
	if errEnv := checkSkillManageAuth(auth, req.TenantRef, corr); errEnv != nil {
		return nil, errEnv
	}
	reqEnv, envErr := validateCompositionReqEnv(auth, req.EnvironmentID, corr)
	if envErr != nil {
		return nil, envErr
	}
	if req.ExpectedRevision == 0 {
		return nil, NewError(ErrorCodeInvalidInput, "expected_revision > 0 is required for optimistic CAS I/O update", corr, 400, false)
	}
	if forbErr := validateNoForbiddenIOContractFields(req, corr); forbErr != nil {
		return nil, forbErr
	}
	reason := strings.TrimSpace(req.Reason)
	if reason == "" || hasControlRune(req.Reason) {
		return nil, NewError(ErrorCodeInvalidInput, "reason is required without control characters", corr, 400, false)
	}
	if containsPotentialSecretLiteral(req.Reason) {
		return nil, NewError(ErrorCodeRestrictedInput, "reason must not contain raw secret values", corr, 400, false)
	}

	tenantID := strings.TrimSpace(req.TenantRef)
	existing, effEnv, errEnv := s.resolveSkill(ctx, auth, tenantID, req.SkillID, "", reqEnv, corr)
	if errEnv != nil {
		return nil, errEnv
	}
	if existing.Revision != req.ExpectedRevision {
		return nil, NewError(ErrorCodeConcurrencyConflict, fmt.Sprintf("skill %q revision mismatch: expected %d, current %d", existing.ID, req.ExpectedRevision, existing.Revision), corr, 409, true)
	}
	if !existing.FunctionalState.IsMutable() || existing.Version.IsImmutable {
		return nil, NewError(ErrorCodeImmutableAssetMutation, fmt.Sprintf("skill %q version %q in state %q is immutable; create a new draft version to modify I/O contract", existing.ID, existing.Version.SemVer, existing.FunctionalState), corr, 400, false)
	}

	updated := existing.Clone()
	if req.ClearInputSchema {
		updated.InputSchema = nil
	} else if req.InputSchema != nil {
		if paramIssues := validateSkillParameters("input_schema", req.InputSchema); len(paramIssues) > 0 {
			return nil, NewError(ErrorCodeInvalidInput, paramIssues[0].Message, corr, 400, false)
		}
		updated.InputSchema = cloneParameters(req.InputSchema)
	}
	if req.ClearOutputSchema {
		updated.OutputSchema = nil
	} else if req.OutputSchema != nil {
		if paramIssues := validateSkillParameters("output_schema", req.OutputSchema); len(paramIssues) > 0 {
			return nil, NewError(ErrorCodeInvalidInput, paramIssues[0].Message, corr, 400, false)
		}
		updated.OutputSchema = cloneParameters(req.OutputSchema)
	}
	if req.ClearToolInputMappings {
		updated.ToolInputMappings = nil
	} else if req.ToolInputMappings != nil {
		normTools, tErr := validateAndNormalizeToolInputMappings(auth, tenantID, effEnv, req.ToolInputMappings, corr)
		if tErr != nil {
			return nil, tErr
		}
		// Fail closed BEFORE persisting if any literal mapping targets a resolved Tool's
		// secret-ref, sensitive, or SecretRefPolicy-bearing parameter (even if its name is non-heuristic).
		for _, tm := range normTools {
			if tm.SourceKind != SkillIOMappingSourceLiteral {
				continue
			}
			toolDef, _ := s.lookupPinnedTool(ctx, tenantID, tm.ToolID, tm.ToolVersion)
			if toolDef == nil || !EnvironmentVisibleToCaller(auth, toolDef.EnvironmentID) ||
				!dependencyEnvCompatible(updated.EnvironmentID, toolDef.EnvironmentID) ||
				(effEnv != "" && !dependencyEnvCompatible(effEnv, toolDef.EnvironmentID)) {
				continue
			}
			tc := projectToolInputContract(toolDef)
			for _, tp := range tc.Parameters {
				if strings.TrimSpace(tp.Name) != tm.TargetParameter {
					continue
				}
				tpType := NormalizeFunctionalType(string(tp.FunctionalType))
				if tpType == FunctionalTypeSecretRef || tp.IsSensitive || tp.SecretRefPolicy != nil {
					return nil, NewError(
						ErrorCodeRestrictedInput,
						fmt.Sprintf("literal mapping %q cannot target sensitive or secret-ref Tool parameter %q; use a Platform Settings secret-ref", tm.ToolID+"@"+tm.ToolVersion+"."+tm.TargetParameter, tm.TargetParameter),
						corr,
						400,
						false,
					)
				}
				break
			}
		}
		updated.ToolInputMappings = normTools
	}
	// Fail closed BEFORE persisting if ANY Skill input carrying a plaintext DefaultValue maps into a
	// sensitive or secret-ref Tool parameter (even when the Skill input has a non-sensitive name).
	_, updatedMappedSensitive := s.collectMappedTargetMetadata(ctx, auth, updated, tenantID, effEnv)
	for _, p := range updated.InputSchema {
		pName := strings.TrimSpace(p.Name)
		if p.DefaultValue != nil && !isNilLiteral(p.DefaultValue) &&
			(updatedMappedSensitive[pName] || containsSecretInAny(p.DefaultValue)) {
			return nil, NewError(
				ErrorCodeRestrictedInput,
				fmt.Sprintf("Skill input %q feeds a sensitive or secret-ref Tool parameter and forbids plaintext default_value; use a Platform Settings secret-ref", pName),
				corr,
				400,
				false,
			)
		}
	}
	if req.ClearConsumerOutputMappings {
		updated.ConsumerOutputMappings = nil
	} else if req.ConsumerOutputMappings != nil {
		normOuts, oErr := validateAndNormalizeConsumerOutputMappings(req.ConsumerOutputMappings, corr)
		if oErr != nil {
			return nil, oErr
		}
		updated.ConsumerOutputMappings = normOuts
	}

	now := s.nowUTC()
	contractView := s.buildContractView(ctx, auth, updated, tenantID, effEnv, corr, now)
	delta := computeSkillIOChangeDelta(existing, updated)
	actor := sanitizeAuditActor(auth.PrincipalID)

	updated.Revision = existing.Revision + 1
	updated.UpdatedAt = now
	updated.Provenance.UpdatedBy = actor
	updated.Provenance.UpdatedAt = now
	updated.AuditTrail = append(updated.AuditTrail, AuditRecord{
		Timestamp:     now,
		Actor:         actor,
		Reason:        reason,
		OldMetadata:   fmt.Sprintf("removed=%s", strings.Join(delta.RemovedRefs, ";")),
		NewMetadata:   fmt.Sprintf("state=%s|added=%s|changed=%s", contractView.State, strings.Join(delta.AddedRefs, ";"), strings.Join(delta.ChangedRefs, ";")),
		Version:       updated.Version.SemVer,
		TenantID:      tenantID,
		EnvironmentID: updated.EnvironmentID,
		CorrelationID: corr,
		Action:        "update-skill-io",
	})

	if err := s.skillStore.Update(ctx, updated, req.ExpectedRevision); err != nil {
		if errors.Is(err, ErrSkillImmutable) {
			return nil, NewError(ErrorCodeImmutableAssetMutation, "skill version is immutable", corr, 400, false)
		}
		if errors.Is(err, ErrConcurrencyConflict) {
			return nil, NewError(ErrorCodeConcurrencyConflict, "concurrent modification detected on skill I/O update", corr, 409, true)
		}
		return nil, NewError(ErrorCodeInternalError, "failed to persist skill I/O update", corr, 500, true)
	}
	reloaded, _ := s.skillStore.GetByVersion(ctx, tenantID, updated.ID, updated.Version.SemVer)
	if reloaded == nil {
		reloaded = updated
	}

	s.appendAudit(SkillIOAuditRecord{
		EventID:          s.nextID("aud-std012"),
		Action:           "update-skill-io",
		TenantID:         tenantID,
		EnvironmentID:    reloaded.EnvironmentID,
		SkillID:          reloaded.ID,
		SkillVersion:     reloaded.Version.SemVer,
		ActorPrincipalID: actor,
		Reason:           reason,
		MappingRefs:      summarizeSkillIOMappingRefs(reloaded),
		AddedRefs:        cloneStrings(delta.AddedRefs),
		RemovedRefs:      cloneStrings(delta.RemovedRefs),
		ChangedRefs:      cloneStrings(delta.ChangedRefs),
		ValidationState:  string(contractView.State),
		CorrelationID:    corr,
		Timestamp:        now,
	})

	return &UpdateSkillIOMappingsDraftResult{
		Skill:                   reloaded,
		Delta:                   delta,
		Contract:                contractView,
		FunctionalContractOnly:  true,
		TechnicalFormatDeferred: true,
		RawSecretsAllowed:       false,
		IsExecutable:            false,
		CorrelationID:           corr,
		UpdatedAt:               now,
	}, nil
}

// -------------------------------------------------------------------------
// §20 Provenance & Audit Query (Cold-Restart Durable + Bounded Volatile)
// -------------------------------------------------------------------------

// ListIOAudit returns tenant- and environment-filtered CAP-STD-012 §20 audit records,
// merging durable persisted update-skill-io records from SkillStore (surviving cold restarts)
// with bounded in-memory volatile inspect/validate/suggest records.
func (s *SkillIOService) ListIOAudit(
	ctx context.Context,
	auth AuthContext,
	tenantRef, skillID string,
) ([]SkillIOAuditRecord, *ErrorEnvelope) {
	corr := s.nextID("corr-std012")
	if s == nil {
		return nil, NewError(ErrorCodeInternalError, "skill I/O service is unavailable", corr, 500, false)
	}
	if errEnv := checkSkillReadAuth(auth, tenantRef, corr); errEnv != nil {
		return nil, errEnv
	}
	tenantID := strings.TrimSpace(tenantRef)
	out := make([]SkillIOAuditRecord, 0)
	seen := make(map[string]bool)
	dedupKey := func(action, skID, ver, cID string, ts time.Time) string {
		return fmt.Sprintf("%s|%s|%s|%s|%d", action, skID, ver, cID, ts.UTC().UnixNano())
	}

	s.mu.RLock()
	for _, rec := range s.audit {
		if rec.TenantID != tenantID {
			continue
		}
		if skillID != "" && rec.SkillID != skillID {
			continue
		}
		if rec.EnvironmentID != "" && !EnvironmentVisibleToCaller(auth, rec.EnvironmentID) {
			continue
		}
		cp := rec
		cp.MappingRefs = cloneStrings(rec.MappingRefs)
		cp.AddedRefs = cloneStrings(rec.AddedRefs)
		cp.RemovedRefs = cloneStrings(rec.RemovedRefs)
		cp.ChangedRefs = cloneStrings(rec.ChangedRefs)
		out = append(out, cp)
		seen[dedupKey(rec.Action, rec.SkillID, rec.SkillVersion, rec.CorrelationID, rec.Timestamp)] = true
	}
	s.mu.RUnlock()

	if s.skillStore != nil {
		var ids []string
		if skillID != "" {
			ids = []string{skillID}
		} else if all, lErr := s.skillStore.List(ctx, tenantID); lErr == nil {
			for _, sk := range all {
				if sk != nil {
					ids = append(ids, sk.ID)
				}
			}
		}
		for _, sid := range ids {
			versions, vErr := s.skillStore.ListVersions(ctx, tenantID, sid)
			if vErr != nil {
				continue
			}
			for _, sv := range versions {
				if sv == nil || strings.TrimSpace(sv.TenantID) != tenantID || !EnvironmentVisibleToCaller(auth, sv.EnvironmentID) {
					continue
				}
				for _, ar := range sv.AuditTrail {
					if ar.Action != "update-skill-io" {
						continue
					}
					k := dedupKey("update-skill-io", sv.ID, ar.Version, ar.CorrelationID, ar.Timestamp)
					if seen[k] {
						continue
					}
					seen[k] = true
					valState := ""
					var added, changed, removed []string
					if strings.HasPrefix(ar.OldMetadata, "removed=") {
						removed = splitAuditCSV(strings.TrimPrefix(ar.OldMetadata, "removed="))
					}
					for _, seg := range strings.Split(ar.NewMetadata, "|") {
						if v, ok := strings.CutPrefix(seg, "state="); ok {
							valState = strings.TrimSpace(v)
						} else if v, ok := strings.CutPrefix(seg, "added="); ok {
							added = splitAuditCSV(v)
						} else if v, ok := strings.CutPrefix(seg, "changed="); ok {
							changed = splitAuditCSV(v)
						}
					}
					out = append(out, SkillIOAuditRecord{
						EventID:          fmt.Sprintf("persisted-io-%s-%s-%d", sv.ID, ar.Version, ar.Timestamp.UTC().UnixNano()),
						Action:           "update-skill-io",
						TenantID:         tenantID,
						EnvironmentID:    sv.EnvironmentID,
						SkillID:          sv.ID,
						SkillVersion:     ar.Version,
						ActorPrincipalID: sanitizeAuditActor(ar.Actor),
						Reason:           ar.Reason,
						AddedRefs:        added,
						RemovedRefs:      removed,
						ChangedRefs:      changed,
						ValidationState:  valState,
						CorrelationID:    ar.CorrelationID,
						Timestamp:        ar.Timestamp,
					})
				}
			}
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		return out[i].Timestamp.Before(out[j].Timestamp)
	})
	return out, nil
}
