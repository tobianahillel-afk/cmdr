// Package studiocatalog implements the runtime contract for CMDR Studio Tool Inputs,
// Parameters, Bindings, and Deterministic Validation conforming to CAP-STD-004,
// REQ-PROD-006, REQ-PROD-016, REQ-OBJ-009, and REQ-SEC-001.
package studiocatalog

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// -------------------------------------------------------------------------
// Functional Types and Constants (CAP-STD-004 §8, §11)
// -------------------------------------------------------------------------

// FunctionalType defines the recognized functional types for tool parameters.
type FunctionalType string

const (
	FunctionalTypeString        FunctionalType = "string"
	FunctionalTypeInteger       FunctionalType = "integer"
	FunctionalTypeBoolean       FunctionalType = "boolean"
	FunctionalTypeNumber        FunctionalType = "number"
	FunctionalTypeArray         FunctionalType = "array"
	FunctionalTypeObject        FunctionalType = "object"
	FunctionalTypeSecretRef     FunctionalType = "secret-ref"
	FunctionalTypeEntityRef     FunctionalType = "entity-ref"
	FunctionalTypeQueryAssetRef FunctionalType = "query-asset-ref"
	FunctionalTypeEnum          FunctionalType = "enum"
)

// IsValid checks if the functional type is among the canonical recognized types.
func (f FunctionalType) IsValid() bool {
	switch f {
	case FunctionalTypeString,
		FunctionalTypeInteger,
		FunctionalTypeBoolean,
		FunctionalTypeNumber,
		FunctionalTypeArray,
		FunctionalTypeObject,
		FunctionalTypeSecretRef,
		FunctionalTypeEntityRef,
		FunctionalTypeQueryAssetRef,
		FunctionalTypeEnum:
		return true
	default:
		return false
	}
}

// NormalizeFunctionalType handles common variations into canonical types.
func NormalizeFunctionalType(raw string) FunctionalType {
	normalized := strings.TrimSpace(strings.ToLower(raw))
	switch normalized {
	case "string", "str", "text":
		return FunctionalTypeString
	case "int", "integer":
		return FunctionalTypeInteger
	case "bool", "boolean":
		return FunctionalTypeBoolean
	case "number", "float", "double":
		return FunctionalTypeNumber
	case "array", "list", "slice":
		return FunctionalTypeArray
	case "object", "map", "dict", "struct":
		return FunctionalTypeObject
	case "secret-ref", "secret_ref", "secret_reference", "secretref":
		return FunctionalTypeSecretRef
	case "entity-ref", "entity_ref", "entityref", "ref":
		return FunctionalTypeEntityRef
	case "query-asset-ref", "query_asset_ref", "asset-ref", "asset_ref":
		return FunctionalTypeQueryAssetRef
	case "enum", "enumeration":
		return FunctionalTypeEnum
	default:
		return FunctionalType(raw)
	}
}

// -------------------------------------------------------------------------
// Validation State Machine (CAP-STD-004 §14)
// -------------------------------------------------------------------------

// ValidationState represents the 6 canonical functional states.
type ValidationState string

const (
	ValidationStateUnvalidated       ValidationState = "unvalidated"
	ValidationStateValid             ValidationState = "valid"
	ValidationStateInvalid           ValidationState = "invalid"
	ValidationStateMissingInput      ValidationState = "missing-input"
	ValidationStateRestrictedInput   ValidationState = "restricted-input"
	ValidationStateCrossScopeBlocked ValidationState = "cross-scope-blocked"
)

// IsValid checks if the validation state is valid.
func (s ValidationState) IsValid() bool {
	switch s {
	case ValidationStateUnvalidated,
		ValidationStateValid,
		ValidationStateInvalid,
		ValidationStateMissingInput,
		ValidationStateRestrictedInput,
		ValidationStateCrossScopeBlocked:
		return true
	default:
		return false
	}
}

// -------------------------------------------------------------------------
// Binding Source Types
// -------------------------------------------------------------------------

// BindingSourceType specifies the origin of an input binding.
type BindingSourceType string

const (
	BindingSourceLiteral   BindingSourceType = "literal"
	BindingSourceSecretRef BindingSourceType = "secret-ref"
	BindingSourceEntityRef BindingSourceType = "entity-ref"
	BindingSourceAssetRef  BindingSourceType = "asset-ref"
)

// -------------------------------------------------------------------------
// References & Policy Structures (REQ-OBJ-009, REQ-SEC-001)
// -------------------------------------------------------------------------

// SecretReference represents an opaque reference to a Platform Settings secret (CAP-SET-009).
// In CMDR Studio, raw secret values are never accepted, stored, or revealed.
type SecretReference struct {
	RefID         string `json:"ref_id"`
	Owner         string `json:"owner"` // Strictly "Settings" (CAP-SET-009)
	TenantID      string `json:"tenant_id"`
	EnvironmentID string `json:"environment_id,omitempty"`
	SecretType    string `json:"secret_type,omitempty"`
	IsMasked      bool   `json:"is_masked"`    // Always true
	MaskedValue   string `json:"masked_value"` // Always "***"
	IsStale       bool   `json:"is_stale,omitempty"`
}

// String implements fmt.Stringer to ensure SecretReference never leaks unmasked fields in logs.
func (s SecretReference) String() string {
	return fmt.Sprintf("SecretReference{RefID:%q, Owner:%q, TenantID:%q, EnvironmentID:%q, SecretType:%q, IsMasked:true, MaskedValue:\"***\", IsStale:%v}",
		s.RefID, "Settings", s.TenantID, s.EnvironmentID, s.SecretType, s.IsStale)
}

// GoString implements fmt.GoStringer without exposing unmasked values.
func (s SecretReference) GoString() string {
	return s.String()
}

// MarshalJSON uses a value receiver so serializing SecretReference by value or pointer
// always enforces canonical Settings ownership and redacted output.
func (s SecretReference) MarshalJSON() ([]byte, error) {
	type Alias SecretReference
	cp := Alias(s)
	cp.Owner = "Settings"
	cp.IsMasked = true
	cp.MaskedValue = "***"
	return json.Marshal(cp)
}

// Mask ensures secret reference properties conform strictly to masking requirements.
func (s *SecretReference) Mask() {
	if s == nil {
		return
	}
	s.Owner = "Settings"
	s.IsMasked = true
	s.MaskedValue = "***"
}

// NewSecretReference creates a properly masked SecretReference.
func NewSecretReference(refID, tenantID, envID, secretType string) *SecretReference {
	return &SecretReference{
		RefID:         refID,
		Owner:         "Settings",
		TenantID:      tenantID,
		EnvironmentID: envID,
		SecretType:    secretType,
		IsMasked:      true,
		MaskedValue:   "***",
		IsStale:       false,
	}
}

// SecretRefPolicy defines policy constraints on secret references.
type SecretRefPolicy struct {
	AllowedSecretTypes []string `json:"allowed_secret_types,omitempty"`
	RequiredScope      string   `json:"required_scope,omitempty"`
	AllowPlaintext     bool     `json:"allow_plaintext"` // ALWAYS false; true triggers validation rejection
}

// EntityReference represents a reference to a platform entity (e.g. case, host, alert).
type EntityReference struct {
	RefID         string `json:"ref_id"`
	Kind          string `json:"kind"`
	TenantID      string `json:"tenant_id"`
	EnvironmentID string `json:"environment_id,omitempty"`
}

// QueryAssetReference represents a reference to a saved query asset.
type QueryAssetReference struct {
	AssetID       string `json:"asset_id"`
	TenantID      string `json:"tenant_id"`
	EnvironmentID string `json:"environment_id,omitempty"`
}

// EntityScope enforces tenant, environment, and kind isolation for references.
type EntityScope struct {
	ExpectedTenant      string `json:"expected_tenant,omitempty"`
	ExpectedEnvironment string `json:"expected_environment,omitempty"`
	TargetKind          string `json:"target_kind,omitempty"`
}

// InputConstraint defines detailed validation constraints.
type InputConstraint struct {
	MinLength        *int     `json:"min_length,omitempty"`
	MaxLength        *int     `json:"max_length,omitempty"`
	Pattern          string   `json:"pattern,omitempty"`
	Minimum          *float64 `json:"minimum,omitempty"`
	Maximum          *float64 `json:"maximum,omitempty"`
	ExclusiveMinimum *float64 `json:"exclusive_minimum,omitempty"`
	ExclusiveMaximum *float64 `json:"exclusive_maximum,omitempty"`
	MinItems         *int     `json:"min_items,omitempty"`
	MaxItems         *int     `json:"max_items,omitempty"`
	AllowedValues    []any    `json:"allowed_values,omitempty"`
}

// InputParameterDefinition defines a parameter specification under CAP-STD-004.
type InputParameterDefinition struct {
	Name            string           `json:"name"`
	FunctionalType  FunctionalType   `json:"functional_type"`
	Description     string           `json:"description,omitempty"`
	Required        bool             `json:"required"`
	AllowedValues   []any            `json:"allowed_values,omitempty"`
	EntityScope     *EntityScope     `json:"entity_scope,omitempty"`
	SecretRefPolicy *SecretRefPolicy `json:"secret_ref_policy,omitempty"`
	DefaultValue    any              `json:"default_value,omitempty"` // Explicit default; nil if none
	Constraints     *InputConstraint `json:"constraints,omitempty"`
	IsSensitive     bool             `json:"is_sensitive,omitempty"`
	MinLength       *int             `json:"min_length,omitempty"`
	MaxLength       *int             `json:"max_length,omitempty"`
	Minimum         *float64         `json:"minimum,omitempty"`
	Maximum         *float64         `json:"maximum,omitempty"`
	Pattern         string           `json:"pattern,omitempty"`
}

type deepCopyVisitKey struct {
	ptr    uintptr
	typ    reflect.Type
	length int
}

// deepCopyValue performs a cycle-safe deep copy of arbitrary values, supporting pointers,
// slices, maps, arrays, and structs while preserving typed nil pointers and explicit nil map entries.
func deepCopyValue(v any) any {
	if v == nil {
		return nil
	}
	return deepCopyValueVisited(v, make(map[deepCopyVisitKey]reflect.Value))
}

func deepCopyValueVisited(v any, visited map[deepCopyVisitKey]reflect.Value) any {
	if v == nil {
		return nil
	}
	rv := reflect.ValueOf(v)
	copied := deepCopyReflect(rv, visited)
	if !copied.IsValid() {
		return nil
	}
	return copied.Interface()
}

func deepCopyReflect(rv reflect.Value, visited map[deepCopyVisitKey]reflect.Value) reflect.Value {
	if !rv.IsValid() {
		return rv
	}
	switch rv.Kind() {
	case reflect.Interface:
		if rv.IsNil() {
			return reflect.Zero(rv.Type())
		}
		inner := deepCopyReflect(rv.Elem(), visited)
		out := reflect.New(rv.Type()).Elem()
		if inner.IsValid() {
			out.Set(inner)
		}
		return out
	case reflect.Pointer:
		if rv.IsNil() {
			return reflect.Zero(rv.Type())
		}
		key := deepCopyVisitKey{ptr: rv.Pointer(), typ: rv.Type()}
		if existing, ok := visited[key]; ok {
			return existing
		}
		newPtr := reflect.New(rv.Elem().Type())
		visited[key] = newPtr
		elemCopy := deepCopyReflect(rv.Elem(), visited)
		if elemCopy.IsValid() {
			newPtr.Elem().Set(elemCopy)
		}
		return newPtr
	case reflect.Slice:
		if rv.IsNil() {
			return reflect.Zero(rv.Type())
		}
		if rv.Len() > 0 {
			key := deepCopyVisitKey{ptr: rv.Pointer(), typ: rv.Type(), length: rv.Len()}
			if existing, ok := visited[key]; ok {
				return existing
			}
			newSlice := reflect.MakeSlice(rv.Type(), rv.Len(), rv.Len())
			visited[key] = newSlice
			for i := 0; i < rv.Len(); i++ {
				elemCopy := deepCopyReflect(rv.Index(i), visited)
				if elemCopy.IsValid() {
					newSlice.Index(i).Set(elemCopy)
				}
			}
			return newSlice
		}
		return reflect.MakeSlice(rv.Type(), 0, 0)
	case reflect.Array:
		newArr := reflect.New(rv.Type()).Elem()
		for i := 0; i < rv.Len(); i++ {
			elemCopy := deepCopyReflect(rv.Index(i), visited)
			if elemCopy.IsValid() {
				newArr.Index(i).Set(elemCopy)
			}
		}
		return newArr
	case reflect.Map:
		if rv.IsNil() {
			return reflect.Zero(rv.Type())
		}
		key := deepCopyVisitKey{ptr: rv.Pointer(), typ: rv.Type()}
		if existing, ok := visited[key]; ok {
			return existing
		}
		newMap := reflect.MakeMapWithSize(rv.Type(), rv.Len())
		visited[key] = newMap
		iter := rv.MapRange()
		for iter.Next() {
			kCopy := deepCopyReflect(iter.Key(), visited)
			vCopy := deepCopyReflect(iter.Value(), visited)
			if !vCopy.IsValid() {
				newMap.SetMapIndex(kCopy, reflect.Zero(rv.Type().Elem()))
			} else {
				newMap.SetMapIndex(kCopy, vCopy)
			}
		}
		return newMap
	case reflect.Struct:
		newStruct := reflect.New(rv.Type()).Elem()
		// Preserve unexported fields (such as time.Time internals) by shallow copy first.
		newStruct.Set(rv)
		for i := 0; i < rv.NumField(); i++ {
			dst := newStruct.Field(i)
			if !dst.CanSet() {
				continue
			}
			fieldCopy := deepCopyReflect(rv.Field(i), visited)
			if fieldCopy.IsValid() {
				dst.Set(fieldCopy)
			}
		}
		return newStruct
	default:
		return rv
	}
}

// Clone creates a deep copy of InputConstraint.
func (c *InputConstraint) Clone() *InputConstraint {
	if c == nil {
		return nil
	}
	cp := *c
	if c.MinLength != nil {
		v := *c.MinLength
		cp.MinLength = &v
	}
	if c.MaxLength != nil {
		v := *c.MaxLength
		cp.MaxLength = &v
	}
	if c.Minimum != nil {
		v := *c.Minimum
		cp.Minimum = &v
	}
	if c.Maximum != nil {
		v := *c.Maximum
		cp.Maximum = &v
	}
	if c.ExclusiveMinimum != nil {
		v := *c.ExclusiveMinimum
		cp.ExclusiveMinimum = &v
	}
	if c.ExclusiveMaximum != nil {
		v := *c.ExclusiveMaximum
		cp.ExclusiveMaximum = &v
	}
	if c.MinItems != nil {
		v := *c.MinItems
		cp.MinItems = &v
	}
	if c.MaxItems != nil {
		v := *c.MaxItems
		cp.MaxItems = &v
	}
	if c.AllowedValues != nil {
		cp.AllowedValues = make([]any, len(c.AllowedValues))
		for i, av := range c.AllowedValues {
			cp.AllowedValues[i] = deepCopyValue(av)
		}
	}
	return &cp
}

// Clone creates a deep copy of InputParameterDefinition.
func (p *InputParameterDefinition) Clone() InputParameterDefinition {
	cp := *p
	if p.AllowedValues != nil {
		cp.AllowedValues = make([]any, len(p.AllowedValues))
		for i, av := range p.AllowedValues {
			cp.AllowedValues[i] = deepCopyValue(av)
		}
	}
	if p.EntityScope != nil {
		es := *p.EntityScope
		cp.EntityScope = &es
	}
	if p.SecretRefPolicy != nil {
		srp := *p.SecretRefPolicy
		if p.SecretRefPolicy.AllowedSecretTypes != nil {
			srp.AllowedSecretTypes = make([]string, len(p.SecretRefPolicy.AllowedSecretTypes))
			copy(srp.AllowedSecretTypes, p.SecretRefPolicy.AllowedSecretTypes)
		}
		cp.SecretRefPolicy = &srp
	}
	if p.Constraints != nil {
		cp.Constraints = p.Constraints.Clone()
	}
	if p.MinLength != nil {
		v := *p.MinLength
		cp.MinLength = &v
	}
	if p.MaxLength != nil {
		v := *p.MaxLength
		cp.MaxLength = &v
	}
	if p.Minimum != nil {
		v := *p.Minimum
		cp.Minimum = &v
	}
	if p.Maximum != nil {
		v := *p.Maximum
		cp.Maximum = &v
	}
	if p.DefaultValue != nil {
		cp.DefaultValue = deepCopyValue(p.DefaultValue)
	}
	return cp
}

// InputBinding represents an argument bound to a parameter by the caller.
type InputBinding struct {
	ParameterName   string               `json:"parameter_name"`
	SourceType      BindingSourceType    `json:"source_type"`
	Value           any                  `json:"value,omitempty"`
	SecretRef       *SecretReference     `json:"secret_ref,omitempty"`
	EntityRef       *EntityReference     `json:"entity_ref,omitempty"`
	QueryAssetRef   *QueryAssetReference `json:"query_asset_ref,omitempty"`
	ValidationState ValidationState      `json:"validation_state"`
	TenantID        string               `json:"tenant_id,omitempty"`
	EnvironmentID   string               `json:"environment_id,omitempty"`
	IsSensitive     bool                 `json:"is_sensitive,omitempty"`
}

func looksLikeSensitiveParamName(name string) bool {
	lower := strings.ReplaceAll(strings.ToLower(strings.TrimSpace(name)), "-", "_")
	if lower == "" {
		return false
	}
	for _, kw := range []string{"secret", "token", "password", "passphrase", "api_key", "apikey", "access_key", "credential", "private_key", "bearer", "jwt"} {
		if strings.Contains(lower, kw) {
			return true
		}
	}
	return false
}

func sanitizeBindingCopy(b InputBinding, maskedMap map[string]bool) InputBinding {
	cp := b.Clone()
	name := strings.TrimSpace(cp.ParameterName)
	if maskedMap[name] || cp.IsSensitive || cp.SourceType == BindingSourceSecretRef || cp.SecretRef != nil || looksLikeSensitiveParamName(name) {
		if cp.Value != nil {
			cp.Value = "***"
		}
		if cp.SecretRef != nil {
			cp.SecretRef.Mask()
		}
	}
	return cp
}

// Clone creates a deep copy of an InputBinding.
func (b *InputBinding) Clone() InputBinding {
	cp := *b
	cp.Value = deepCopyValue(b.Value)
	if b.SecretRef != nil {
		s := *b.SecretRef
		cp.SecretRef = &s
	}
	if b.EntityRef != nil {
		e := *b.EntityRef
		cp.EntityRef = &e
	}
	if b.QueryAssetRef != nil {
		q := *b.QueryAssetRef
		cp.QueryAssetRef = &q
	}
	return cp
}

// String implements fmt.Stringer to prevent leaking raw secrets in logs or format strings.
func (b InputBinding) String() string {
	val := b.Value
	if b.SourceType == BindingSourceSecretRef || b.SecretRef != nil || b.IsSensitive || looksLikeSensitiveParamName(b.ParameterName) {
		val = "***"
	}
	var secStr string
	if b.SecretRef != nil {
		secStr = b.SecretRef.String()
	} else {
		secStr = "<nil>"
	}
	return fmt.Sprintf("InputBinding{ParameterName:%q, SourceType:%q, Value:%v, SecretRef:%s, EntityRef:%+v, QueryAssetRef:%+v, ValidationState:%q, TenantID:%q, EnvironmentID:%q}",
		b.ParameterName, b.SourceType, val, secStr, b.EntityRef, b.QueryAssetRef, b.ValidationState, b.TenantID, b.EnvironmentID)
}

// GoString implements fmt.GoStringer for detailed debug logging without secret leakage.
func (b InputBinding) GoString() string {
	return b.String()
}

// ContractAuthority identifies whether validation ran against a canonical store contract or a caller-supplied draft contract.
type ContractAuthority string

const (
	ContractAuthorityCanonicalStore ContractAuthority = "canonical-store"
	ContractAuthorityCallerDraft    ContractAuthority = "caller-draft"
)

// ValidationMode distinguishes authoritative invocation-eligibility validation from local preparatory draft preview.
type ValidationMode string

const (
	ValidationModeAuthoritative ValidationMode = "authoritative"
	ValidationModeDraftPreview  ValidationMode = "draft-preview"
)

// ToolInputContract specifies the collection of input parameters for a Tool or Operation.
type ToolInputContract struct {
	ToolID        string                     `json:"tool_id"`
	ToolVersion   string                     `json:"tool_version"`
	TenantID      string                     `json:"tenant_id"`
	EnvironmentID string                     `json:"environment_id,omitempty"`
	OperationID   string                     `json:"operation_id,omitempty"`
	Parameters    []InputParameterDefinition `json:"parameters"`
}

// Clone creates a deep copy of ToolInputContract.
func (c *ToolInputContract) Clone() *ToolInputContract {
	if c == nil {
		return nil
	}
	cp := *c
	if c.Parameters != nil {
		cp.Parameters = make([]InputParameterDefinition, len(c.Parameters))
		for i, p := range c.Parameters {
			cp.Parameters[i] = p.Clone()
		}
	}
	return &cp
}

// -------------------------------------------------------------------------
// Validation Outcome & Issues
// -------------------------------------------------------------------------

// InputValidationIssue describes a specific validation problem detected on a parameter.
type InputValidationIssue struct {
	ParameterName string          `json:"parameter_name"`
	Code          string          `json:"code"`
	Message       string          `json:"message"`
	Severity      string          `json:"severity"` // "error", "warning", "info"
	State         ValidationState `json:"state"`
}

// ValidatedBinding represents a safe, validated, and normalized parameter binding.
type ValidatedBinding struct {
	ParameterName   string            `json:"parameter_name"`
	FunctionalType  FunctionalType    `json:"functional_type"`
	SourceType      BindingSourceType `json:"source_type"`
	MaskedValue     any               `json:"masked_value"`
	RefID           string            `json:"ref_id,omitempty"`
	Owner           string            `json:"owner,omitempty"` // Strictly "Settings" for secret-ref (CAP-SET-009, §25 AC-2)
	TenantID        string            `json:"tenant_id,omitempty"`
	EnvironmentID   string            `json:"environment_id,omitempty"`
	SecretType      string            `json:"secret_type,omitempty"`
	RequiredScope   string            `json:"required_scope,omitempty"`
	SecretVersion   uint64            `json:"secret_version,omitempty"`
	SecretExpiresAt time.Time         `json:"secret_expires_at,omitempty"`
	ValidationState ValidationState   `json:"validation_state"`
	IsMasked        bool              `json:"is_masked"`
}

// InputValidationOutcome contains the complete deterministic assessment result.
type InputValidationOutcome struct {
	State                   ValidationState        `json:"state"`
	Valid                   bool                   `json:"valid"`
	ToolID                  string                 `json:"tool_id"`
	ToolVersion             string                 `json:"tool_version"`
	CallerTenantID          string                 `json:"caller_tenant_id"`
	CallerEnvironmentID     string                 `json:"caller_environment_id,omitempty"`
	ContractAuthority       ContractAuthority      `json:"contract_authority"`
	ValidationMode          ValidationMode         `json:"validation_mode"`
	InvocationReady         bool                   `json:"invocation_ready"`
	SecretAuthorityVerified bool                   `json:"secret_authority_verified"`
	Issues                  []InputValidationIssue `json:"issues"`
	ValidatedBindings       []ValidatedBinding     `json:"validated_bindings"`
	MaskedParameters        []string               `json:"masked_parameters"`
	DeterministicValidated  bool                   `json:"deterministic_validated"` // Always true
	CorrelationID           string                 `json:"correlation_id"`
	ValidatedAt             time.Time              `json:"validated_at"`
}

// CallerScopeContext provides caller tenant/environment identity and authorized scope sets.
type CallerScopeContext struct {
	PrincipalID                    string   `json:"principal_id"`
	TenantID                       string   `json:"tenant_id"`
	EnvironmentID                  string   `json:"environment_id,omitempty"`
	AuthorizedTenants              []string `json:"authorized_tenants,omitempty"`
	AuthorizedEnvironments         []string `json:"authorized_environments,omitempty"`
	ExplicitAuthorizedTenants      bool     `json:"explicit_authorized_tenants,omitempty"`
	ExplicitAuthorizedEnvironments bool     `json:"explicit_authorized_environments,omitempty"`
}

// ScopeFromAuth builds CallerScopeContext from an AuthContext, propagating both tenant and environment scope.
func ScopeFromAuth(auth *AuthContext) CallerScopeContext {
	if auth == nil {
		return CallerScopeContext{}
	}
	envID := auth.EnvironmentID
	if !hasControlRune(envID) {
		envID = strings.TrimSpace(envID)
	}
	return CallerScopeContext{
		PrincipalID:                    strings.TrimSpace(auth.PrincipalID),
		TenantID:                       strings.TrimSpace(auth.TenantID),
		EnvironmentID:                  envID,
		AuthorizedTenants:              cloneStringsPreserveEmpty(auth.AuthorizedTenantSet),
		AuthorizedEnvironments:         cloneStringsPreserveEmpty(auth.AuthorizedEnvironments),
		ExplicitAuthorizedTenants:      auth.ExplicitAuthorizedTenants || auth.AuthorizedTenantSet != nil,
		ExplicitAuthorizedEnvironments: auth.ExplicitAuthorizedEnvironments || auth.AuthorizedEnvironments != nil,
	}
}

func validateEnvironmentScope(paramName, subject, refID, refEnv, callerEnv string, requireWhenCallerScoped bool) *InputValidationIssue {
	if hasControlRune(refEnv) || hasControlRune(callerEnv) {
		return &InputValidationIssue{
			ParameterName: paramName,
			Code:          string(ErrorCodeCrossScopeBlocked),
			Message:       fmt.Sprintf("%s %q declares forbidden control characters in environment selector (cross-scope-blocked)", subject, refID),
			Severity:      "error",
			State:         ValidationStateCrossScopeBlocked,
		}
	}
	trimmedRef := strings.TrimSpace(refEnv)
	trimmedCaller := strings.TrimSpace(callerEnv)
	if isWildcardScopeSelector(trimmedRef) {
		return &InputValidationIssue{
			ParameterName: paramName,
			Code:          string(ErrorCodeCrossScopeBlocked),
			Message:       fmt.Sprintf("%s %q declares forbidden wildcard environment selector (cross-scope-blocked)", subject, refID),
			Severity:      "error",
			State:         ValidationStateCrossScopeBlocked,
		}
	}
	if trimmedCaller == "" {
		return nil
	}
	if trimmedRef == "" {
		if requireWhenCallerScoped {
			return &InputValidationIssue{
				ParameterName: paramName,
				Code:          string(ErrorCodeCrossScopeBlocked),
				Message:       fmt.Sprintf("%s %q is missing environment_id required by caller environment %q (cross-scope-blocked)", subject, refID, trimmedCaller),
				Severity:      "error",
				State:         ValidationStateCrossScopeBlocked,
			}
		}
		return nil
	}
	if trimmedRef != trimmedCaller {
		return &InputValidationIssue{
			ParameterName: paramName,
			Code:          string(ErrorCodeCrossScopeBlocked),
			Message:       fmt.Sprintf("%s %q belongs to environment %q, violating caller environment %q (cross-scope-blocked)", subject, refID, trimmedRef, trimmedCaller),
			Severity:      "error",
			State:         ValidationStateCrossScopeBlocked,
		}
	}
	return nil
}

func hasErrorValidationIssue(issues []InputValidationIssue) bool {
	for _, iss := range issues {
		if iss.Severity == "" || iss.Severity == "error" {
			return true
		}
	}
	return false
}

// -------------------------------------------------------------------------
// Deterministic Validation Engine (CAP-STD-004 §11, §13, §25)
// -------------------------------------------------------------------------

// DeterministicValidateInputBindings executes 100% local, fail-closed deterministic validation.
// It never relies on AI models and strictly obeys the invariant:
// NEVER fabricate or invent default values for missing required inputs.
func DeterministicValidateInputBindings(
	contract *ToolInputContract,
	bindings []InputBinding,
	scope CallerScopeContext,
	correlationID string,
) *InputValidationOutcome {
	if correlationID == "" {
		correlationID = GenerateCorrelationID()
	}

	outcome := &InputValidationOutcome{
		State:                   ValidationStateUnvalidated,
		Valid:                   false,
		ContractAuthority:       ContractAuthorityCallerDraft,
		ValidationMode:          ValidationModeDraftPreview,
		InvocationReady:         false,
		SecretAuthorityVerified: false,
		Issues:                  []InputValidationIssue{},
		ValidatedBindings:       []ValidatedBinding{},
		MaskedParameters:        []string{},
		DeterministicValidated:  true,
		CorrelationID:           correlationID,
		ValidatedAt:             time.Now().UTC(),
	}

	if contract != nil {
		outcome.ToolID = contract.ToolID
		outcome.ToolVersion = contract.ToolVersion
	}
	trimmedCallerTenant := strings.TrimSpace(scope.TenantID)
	trimmedCallerEnv := strings.TrimSpace(scope.EnvironmentID)
	outcome.CallerTenantID = trimmedCallerTenant
	outcome.CallerEnvironmentID = trimmedCallerEnv

	// 1. Caller Tenant & Environment Scope Check
	if trimmedCallerTenant == "" {
		outcome.State = ValidationStateInvalid
		outcome.Issues = append(outcome.Issues, InputValidationIssue{
			Code:     string(ErrorCodeMissingTenant),
			Message:  "Tenant identifier is required for input validation",
			Severity: "error",
			State:    ValidationStateInvalid,
		})
		return outcome
	}
	if isWildcardScopeSelector(trimmedCallerTenant) {
		outcome.State = ValidationStateInvalid
		outcome.Issues = append(outcome.Issues, InputValidationIssue{
			Code:     string(ErrorCodeWildcardTenant),
			Message:  "Wildcard tenant selectors are strictly forbidden in input validation",
			Severity: "error",
			State:    ValidationStateInvalid,
		})
		return outcome
	}
	if len(scope.AuthorizedTenants) > 0 && !containsTenant(scope.AuthorizedTenants, trimmedCallerTenant) {
		outcome.State = ValidationStateCrossScopeBlocked
		outcome.Issues = append(outcome.Issues, InputValidationIssue{
			Code:     string(ErrorCodeUnauthorizedTenantInSet),
			Message:  fmt.Sprintf("Active caller tenant %q is not present in authorized tenant set", trimmedCallerTenant),
			Severity: "error",
			State:    ValidationStateCrossScopeBlocked,
		})
		return outcome
	}
	if isWildcardScopeSelector(trimmedCallerEnv) {
		outcome.State = ValidationStateInvalid
		outcome.Issues = append(outcome.Issues, InputValidationIssue{
			Code:     string(ErrorCodeInvalidInput),
			Message:  "Wildcard environment selectors are strictly forbidden in input validation",
			Severity: "error",
			State:    ValidationStateInvalid,
		})
		return outcome
	}
	if envErr := ValidateEnvironmentContext(AuthContext{
		EnvironmentID:          scope.EnvironmentID,
		AuthorizedEnvironments: scope.AuthorizedEnvironments,
	}, correlationID); envErr != nil {
		outcome.State = ValidationStateCrossScopeBlocked
		outcome.Issues = append(outcome.Issues, InputValidationIssue{
			Code:     string(ErrorCodeCrossScopeBlocked),
			Message:  envErr.Message,
			Severity: "error",
			State:    ValidationStateCrossScopeBlocked,
		})
		return outcome
	}

	// 2. Contract Presence & Identity Check
	if contract == nil {
		outcome.State = ValidationStateInvalid
		outcome.Issues = append(outcome.Issues, InputValidationIssue{
			Code:     "nil-contract",
			Message:  "Tool input contract cannot be nil",
			Severity: "error",
			State:    ValidationStateInvalid,
		})
		return outcome
	}
	if strings.TrimSpace(contract.ToolID) == "" {
		outcome.Issues = append(outcome.Issues, InputValidationIssue{
			Code:     string(ErrorCodeInvalidInput),
			Message:  "Tool input contract must declare a non-empty tool_id",
			Severity: "error",
			State:    ValidationStateInvalid,
		})
	}
	if strings.TrimSpace(contract.ToolVersion) == "" {
		outcome.Issues = append(outcome.Issues, InputValidationIssue{
			Code:     string(ErrorCodeInvalidInput),
			Message:  "Tool input contract must declare a pinned non-empty tool_version",
			Severity: "error",
			State:    ValidationStateInvalid,
		})
	}

	// 3. Contract Tenant & Environment Isolation Check
	trimmedContractTenant := strings.TrimSpace(contract.TenantID)
	if isWildcardScopeSelector(trimmedContractTenant) {
		outcome.State = ValidationStateCrossScopeBlocked
		outcome.Issues = append(outcome.Issues, InputValidationIssue{
			Code:     string(ErrorCodeCrossScopeBlocked),
			Message:  "Tool contract declares forbidden wildcard tenant selector (cross-scope-blocked)",
			Severity: "error",
			State:    ValidationStateCrossScopeBlocked,
		})
		return outcome
	}
	if trimmedContractTenant != "" && trimmedContractTenant != trimmedCallerTenant {
		if !containsTenant(scope.AuthorizedTenants, trimmedContractTenant) {
			outcome.State = ValidationStateCrossScopeBlocked
			outcome.Issues = append(outcome.Issues, InputValidationIssue{
				Code:     string(ErrorCodeCrossScopeBlocked),
				Message:  fmt.Sprintf("Tool contract tenant %q does not match caller tenant %q", trimmedContractTenant, trimmedCallerTenant),
				Severity: "error",
				State:    ValidationStateCrossScopeBlocked,
			})
			return outcome
		}
	}
	if envIssue := validateEnvironmentScope("", "Tool contract", contract.ToolID, contract.EnvironmentID, trimmedCallerEnv, false); envIssue != nil {
		outcome.State = ValidationStateCrossScopeBlocked
		outcome.Issues = append(outcome.Issues, *envIssue)
		return outcome
	}
	// If the caller omitted EnvironmentID but the contract itself is environment-scoped, verify
	// authorization against the unified Studio environment visibility policy (no implicit wildcard default)
	// before binding downstream checks to the contract environment.
	if trimmedCallerEnv == "" && strings.TrimSpace(contract.EnvironmentID) != "" {
		candidateEnv := strings.TrimSpace(contract.EnvironmentID)
		if !EnvironmentVisibleToCaller(AuthContext{EnvironmentID: trimmedCallerEnv, AuthorizedEnvironments: scope.AuthorizedEnvironments}, candidateEnv) {
			outcome.State = ValidationStateCrossScopeBlocked
			outcome.Issues = append(outcome.Issues, InputValidationIssue{
				Code:     string(ErrorCodeCrossScopeBlocked),
				Message:  fmt.Sprintf("Tool contract environment %q is not authorized for caller scope (cross-scope-blocked)", candidateEnv),
				Severity: "error",
				State:    ValidationStateCrossScopeBlocked,
			})
			return outcome
		}
		trimmedCallerEnv = candidateEnv
	}

	// Build declared parameter set, rejecting blank or duplicate contract parameter definitions.
	declaredParams := make(map[string]bool, len(contract.Parameters))
	for i, param := range contract.Parameters {
		pName := strings.TrimSpace(param.Name)
		if pName == "" {
			outcome.Issues = append(outcome.Issues, InputValidationIssue{
				Code:     string(ErrorCodeInvalidInput),
				Message:  fmt.Sprintf("Contract parameter definition at index %d has blank name", i),
				Severity: "error",
				State:    ValidationStateInvalid,
			})
			continue
		}
		if declaredParams[pName] {
			outcome.Issues = append(outcome.Issues, InputValidationIssue{
				ParameterName: pName,
				Code:          string(ErrorCodeInvalidInput),
				Message:       fmt.Sprintf("Duplicate parameter declaration %q in tool input contract", pName),
				Severity:      "error",
				State:         ValidationStateInvalid,
			})
			continue
		}
		declaredParams[pName] = true
	}

	// Track masked parameters (including sensitive unknown/duplicate entries).
	maskedSet := make(map[string]bool)

	// Index caller bindings strictly (deep copy, rejecting blank, duplicate, and unknown bindings — never last-write-wins).
	bindingMap := make(map[string]InputBinding, len(bindings))
	duplicateParams := make(map[string]bool)
	for i, b := range bindings {
		name := strings.TrimSpace(b.ParameterName)
		if name != "" && (b.IsSensitive || b.SourceType == BindingSourceSecretRef || b.SecretRef != nil) {
			maskedSet[name] = true
		}
		if name == "" {
			outcome.Issues = append(outcome.Issues, InputValidationIssue{
				Code:     string(ErrorCodeInvalidInput),
				Message:  fmt.Sprintf("Input binding at index %d has blank parameter_name", i),
				Severity: "error",
				State:    ValidationStateInvalid,
			})
			continue
		}
		if _, exists := bindingMap[name]; exists {
			if !duplicateParams[name] {
				duplicateParams[name] = true
				outcome.Issues = append(outcome.Issues, InputValidationIssue{
					ParameterName: name,
					Code:          string(ErrorCodeInvalidInput),
					Message:       fmt.Sprintf("Duplicate input binding supplied for parameter %q; each parameter may be bound at most once", name),
					Severity:      "error",
					State:         ValidationStateInvalid,
				})
			}
			continue
		}
		if !declaredParams[name] {
			outcome.Issues = append(outcome.Issues, InputValidationIssue{
				ParameterName: name,
				Code:          string(ErrorCodeInvalidInput),
				Message:       fmt.Sprintf("Unknown input binding %q is not declared in pinned tool contract", name),
				Severity:      "error",
				State:         ValidationStateInvalid,
			})
			continue
		}
		bindingMap[name] = b.Clone()
	}

	// When neither caller nor contract pins an environment, enforce AuthorizedEnvironments and reject mixed environments across inputs/defaults.
	if trimmedCallerEnv == "" {
		inferredEnv, envIssues := inferAndCheckUnscopedEnvironment(contract, bindingMap, scope.AuthorizedEnvironments)
		if len(envIssues) > 0 {
			outcome.Issues = append(outcome.Issues, envIssues...)
		}
		if inferredEnv != "" {
			trimmedCallerEnv = inferredEnv
		}
	}

	// Evaluate every unique non-blank parameter in the pinned contract.
	evaluatedParams := make(map[string]bool, len(contract.Parameters))
	for _, param := range contract.Parameters {
		paramName := strings.TrimSpace(param.Name)
		if paramName == "" || evaluatedParams[paramName] {
			continue
		}
		evaluatedParams[paramName] = true
		normType := NormalizeFunctionalType(string(param.FunctionalType))

		// Check functional type validity
		if !normType.IsValid() {
			outcome.Issues = append(outcome.Issues, InputValidationIssue{
				ParameterName: paramName,
				Code:          string(ErrorCodeUnsupportedFunctionalType),
				Message:       fmt.Sprintf("Functional type %q is unsupported under CAP-STD-004", param.FunctionalType),
				Severity:      "error",
				State:         ValidationStateInvalid,
			})
			continue
		}

		// Security check: SecretRefPolicy cannot allow plaintext
		if param.SecretRefPolicy != nil && param.SecretRefPolicy.AllowPlaintext {
			outcome.Issues = append(outcome.Issues, InputValidationIssue{
				ParameterName: paramName,
				Code:          string(ErrorCodeInvalidInput),
				Message:       fmt.Sprintf("Parameter %q policy cannot permit plaintext secrets under REQ-SEC-001", paramName),
				Severity:      "error",
				State:         ValidationStateInvalid,
			})
			continue
		}

		binding, exists := bindingMap[paramName]

		// -------------------------------------------------------------
		// CASE A: Binding missing or empty
		// -------------------------------------------------------------
		if !exists || isBindingEmpty(binding) {
			var emptyScopeIssues []InputValidationIssue
			if exists {
				emptyScopeIssues = validateEmptyBindingScope(paramName, binding, trimmedCallerTenant, trimmedCallerEnv, scope.AuthorizedTenants, scope.AuthorizedEnvironments)
				if len(emptyScopeIssues) > 0 {
					outcome.Issues = append(outcome.Issues, emptyScopeIssues...)
				}
			}
			if param.Required {
				// FAIL CLOSED: Required inputs must ALWAYS fail with missing-input when omitted.
				// NEVER inject or fall back to DefaultValue for required parameters! (CAP-STD-004 §2, §25 AC-1)
				outcome.Issues = append(outcome.Issues, InputValidationIssue{
					ParameterName: paramName,
					Code:          string(ErrorCodeMissingInput),
					Message:       fmt.Sprintf("Required parameter %q is missing (CAP-STD-004 §25)", paramName),
					Severity:      "error",
					State:         ValidationStateMissingInput,
				})
			} else if param.DefaultValue != nil {
				// Optional parameter with explicit default: validate DefaultValue rigorously
				// against types, constraints, allowed-values, and tenant scope (CAP-STD-004 §2, Remark 3)
				defaultBinding := InputBinding{
					ParameterName: paramName,
					TenantID:      trimmedCallerTenant,
					EnvironmentID: trimmedCallerEnv,
				}
				if sec, ok := param.DefaultValue.(*SecretReference); ok {
					defaultBinding.SourceType = BindingSourceSecretRef
					defaultBinding.SecretRef = sec
				} else if secVal, ok := param.DefaultValue.(SecretReference); ok {
					defaultBinding.SourceType = BindingSourceSecretRef
					defaultBinding.SecretRef = &secVal
				} else if ent, ok := param.DefaultValue.(*EntityReference); ok {
					defaultBinding.SourceType = BindingSourceEntityRef
					defaultBinding.EntityRef = ent
				} else if entVal, ok := param.DefaultValue.(EntityReference); ok {
					defaultBinding.SourceType = BindingSourceEntityRef
					defaultBinding.EntityRef = &entVal
				} else if qRef, ok := param.DefaultValue.(*QueryAssetReference); ok {
					defaultBinding.SourceType = BindingSourceAssetRef
					defaultBinding.QueryAssetRef = qRef
				} else if qVal, ok := param.DefaultValue.(QueryAssetReference); ok {
					defaultBinding.SourceType = BindingSourceAssetRef
					defaultBinding.QueryAssetRef = &qVal
				} else {
					defaultBinding.SourceType = BindingSourceLiteral
					defaultBinding.Value = param.DefaultValue
				}

				defaultIssues := validateBindingAgainstParameter(param, normType, defaultBinding, trimmedCallerTenant, trimmedCallerEnv, scope.AuthorizedTenants)
				paramState := ValidationStateValid
				if len(defaultIssues) > 0 {
					paramState = determineWorstState(defaultIssues)
					outcome.Issues = append(outcome.Issues, defaultIssues...)
				}
				if len(emptyScopeIssues) > 0 {
					paramState = mergeValidationState(paramState, determineWorstState(emptyScopeIssues))
				}

				isMasked := param.IsSensitive || normType == FunctionalTypeSecretRef || looksLikeSensitiveParamName(paramName)
				vb := projectValidatedBinding(paramName, normType, defaultBinding, trimmedCallerTenant, trimmedCallerEnv, isMasked, paramState, deepCopyValue(param.DefaultValue))
				if isMasked {
					maskedSet[paramName] = true
				}
				outcome.ValidatedBindings = append(outcome.ValidatedBindings, vb)
			}
			continue
		}

		// -------------------------------------------------------------
		// CASE B: Binding is present -> Validate types, references, constraints
		// -------------------------------------------------------------
		paramIssues := validateBindingAgainstParameter(param, normType, binding, trimmedCallerTenant, trimmedCallerEnv, scope.AuthorizedTenants)
		paramState := ValidationStateValid

		if len(paramIssues) > 0 {
			paramState = determineWorstState(paramIssues)
			outcome.Issues = append(outcome.Issues, paramIssues...)
		}
		if duplicateParams[paramName] {
			paramState = mergeValidationState(paramState, ValidationStateInvalid)
		}

		isMasked := normType == FunctionalTypeSecretRef || param.IsSensitive || binding.IsSensitive || looksLikeSensitiveParamName(paramName)
		if isMasked {
			maskedSet[paramName] = true
		}
		valBinding := projectValidatedBinding(paramName, normType, binding, trimmedCallerTenant, trimmedCallerEnv, isMasked, paramState, deepCopyValue(binding.Value))
		outcome.ValidatedBindings = append(outcome.ValidatedBindings, valBinding)
	}

	// Populate masked parameters list with deterministic sort order
	outcome.MaskedParameters = make([]string, 0, len(maskedSet))
	for p := range maskedSet {
		outcome.MaskedParameters = append(outcome.MaskedParameters, p)
	}
	sort.Strings(outcome.MaskedParameters)

	// 4. Overall Outcome State Calculation
	if !hasErrorValidationIssue(outcome.Issues) {
		outcome.State = ValidationStateValid
		outcome.Valid = true
	} else {
		outcome.Valid = false
		outcome.State = determineOverallOutcomeState(outcome.Issues)
	}

	return outcome
}

func inferAndCheckUnscopedEnvironment(
	contract *ToolInputContract,
	bindingMap map[string]InputBinding,
	authorizedEnvs []string,
) (string, []InputValidationIssue) {
	var issues []InputValidationIssue
	var distinctEnv string
	conflictReported := false

	observe := func(paramName, subject, rawEnv string, requireIfAuthList bool) {
		env := strings.TrimSpace(rawEnv)
		if isWildcardScopeSelector(env) {
			return // Caught as cross-scope-blocked by per-binding validator.
		}
		if hasControlRune(rawEnv) {
			issues = append(issues, InputValidationIssue{
				ParameterName: paramName,
				Code:          string(ErrorCodeCrossScopeBlocked),
				Message:       fmt.Sprintf("%s for parameter %q declares forbidden control characters in environment_id (cross-scope-blocked)", subject, paramName),
				Severity:      "error",
				State:         ValidationStateCrossScopeBlocked,
			})
			return
		}
		if env == "" {
			if requireIfAuthList && len(authorizedEnvs) > 0 {
				issues = append(issues, InputValidationIssue{
					ParameterName: paramName,
					Code:          string(ErrorCodeCrossScopeBlocked),
					Message:       fmt.Sprintf("%s for parameter %q is missing environment_id required by caller authorized_environments (cross-scope-blocked)", subject, paramName),
					Severity:      "error",
					State:         ValidationStateCrossScopeBlocked,
				})
			}
			return
		}
		if !EnvironmentVisibleToCaller(AuthContext{AuthorizedEnvironments: authorizedEnvs}, env) {
			issues = append(issues, InputValidationIssue{
				ParameterName: paramName,
				Code:          string(ErrorCodeCrossScopeBlocked),
				Message:       fmt.Sprintf("%s environment %q is not authorized for caller scope (cross-scope-blocked)", subject, env),
				Severity:      "error",
				State:         ValidationStateCrossScopeBlocked,
			})
			return
		}
		if distinctEnv == "" {
			distinctEnv = env
		} else if distinctEnv != env && !conflictReported {
			conflictReported = true
			issues = append(issues, InputValidationIssue{
				ParameterName: paramName,
				Code:          string(ErrorCodeCrossScopeBlocked),
				Message:       "Conflicting environments supplied across bindings or references in a single input validation call (cross-scope-blocked)",
				Severity:      "error",
				State:         ValidationStateCrossScopeBlocked,
			})
		}
	}

	seen := make(map[string]bool, len(contract.Parameters))
	for _, param := range contract.Parameters {
		pName := strings.TrimSpace(param.Name)
		if pName == "" || seen[pName] {
			continue
		}
		seen[pName] = true
		if param.EntityScope != nil && strings.TrimSpace(param.EntityScope.ExpectedEnvironment) != "" {
			observe(pName, "Entity scope", param.EntityScope.ExpectedEnvironment, false)
		}
		b, exists := bindingMap[pName]
		if exists && !isBindingEmpty(b) {
			observe(pName, "Binding", b.EnvironmentID, false)
			if b.SecretRef != nil {
				observe(pName, "Secret reference", b.SecretRef.EnvironmentID, true)
			}
			if b.EntityRef != nil {
				observe(pName, "Entity reference", b.EntityRef.EnvironmentID, true)
			}
			if b.QueryAssetRef != nil {
				observe(pName, "Query asset reference", b.QueryAssetRef.EnvironmentID, true)
			}
			continue
		}
		if !param.Required && param.DefaultValue != nil {
			switch dv := param.DefaultValue.(type) {
			case *SecretReference:
				if dv != nil {
					observe(pName, "Secret reference default", dv.EnvironmentID, true)
				}
			case SecretReference:
				observe(pName, "Secret reference default", dv.EnvironmentID, true)
			case *EntityReference:
				if dv != nil {
					observe(pName, "Entity reference default", dv.EnvironmentID, true)
				}
			case EntityReference:
				observe(pName, "Entity reference default", dv.EnvironmentID, true)
			case *QueryAssetReference:
				if dv != nil {
					observe(pName, "Query asset reference default", dv.EnvironmentID, true)
				}
			case QueryAssetReference:
				observe(pName, "Query asset reference default", dv.EnvironmentID, true)
			}
		}
	}
	return distinctEnv, issues
}

func validateEmptyBindingScope(paramName string, binding InputBinding, callerTenant, callerEnv string, authorizedTenants, authorizedEnvs []string) []InputValidationIssue {
	var issues []InputValidationIssue
	checkTenant := func(subject, rawTenant string) {
		t := strings.TrimSpace(rawTenant)
		if isWildcardScopeSelector(t) || (t != "" && t != callerTenant && !containsTenant(authorizedTenants, t)) {
			issues = append(issues, InputValidationIssue{
				ParameterName: paramName,
				Code:          string(ErrorCodeCrossScopeBlocked),
				Message:       fmt.Sprintf("Empty %s for parameter %q carries unauthorized tenant scope (cross-scope-blocked)", subject, paramName),
				Severity:      "error",
				State:         ValidationStateCrossScopeBlocked,
			})
		}
	}
	checkEnv := func(subject, rawEnv string) {
		if envIssue := validateEnvironmentScope(paramName, subject, paramName, rawEnv, callerEnv, false); envIssue != nil {
			issues = append(issues, *envIssue)
			return
		}
		env := strings.TrimSpace(rawEnv)
		if env != "" && !EnvironmentVisibleToCaller(AuthContext{EnvironmentID: callerEnv, AuthorizedEnvironments: authorizedEnvs}, env) {
			issues = append(issues, InputValidationIssue{
				ParameterName: paramName,
				Code:          string(ErrorCodeCrossScopeBlocked),
				Message:       fmt.Sprintf("%s for parameter %q carries unauthorized environment scope (cross-scope-blocked)", subject, paramName),
				Severity:      "error",
				State:         ValidationStateCrossScopeBlocked,
			})
		}
	}
	checkTenant("binding", binding.TenantID)
	checkEnv("Empty binding", binding.EnvironmentID)
	if binding.SecretRef != nil {
		checkTenant("secret reference", binding.SecretRef.TenantID)
		checkEnv("Empty secret reference", binding.SecretRef.EnvironmentID)
		if binding.SecretRef.IsStale {
			issues = append(issues, InputValidationIssue{
				ParameterName: paramName,
				Code:          string(ErrorCodeStaleReference),
				Message:       fmt.Sprintf("Empty secret reference for parameter %q is marked stale", paramName),
				Severity:      "error",
				State:         ValidationStateRestrictedInput,
			})
		}
	}
	if binding.EntityRef != nil {
		checkTenant("entity reference", binding.EntityRef.TenantID)
		checkEnv("Empty entity reference", binding.EntityRef.EnvironmentID)
	}
	if binding.QueryAssetRef != nil {
		checkTenant("query asset reference", binding.QueryAssetRef.TenantID)
		checkEnv("Empty query asset reference", binding.QueryAssetRef.EnvironmentID)
	}
	return issues
}

// projectValidatedBinding extracts strictly the payload corresponding to normType so extraneous
// unvalidated struct fields can never smuggle values into ValidatedBinding (confused-deputy guard).
func projectValidatedBinding(
	paramName string,
	normType FunctionalType,
	binding InputBinding,
	callerTenant string,
	effectiveEnv string,
	isMasked bool,
	paramState ValidationState,
	literalCopy any,
) ValidatedBinding {
	vb := ValidatedBinding{
		ParameterName:   paramName,
		FunctionalType:  normType,
		SourceType:      binding.SourceType,
		TenantID:        callerTenant,
		EnvironmentID:   effectiveEnv,
		ValidationState: paramState,
		IsMasked:        isMasked,
	}
	switch normType {
	case FunctionalTypeSecretRef:
		vb.IsMasked = true
		vb.MaskedValue = "***"
		vb.Owner = "Settings"
		if binding.SecretRef != nil {
			vb.RefID = binding.SecretRef.RefID
			if t := strings.TrimSpace(binding.SecretRef.TenantID); t != "" {
				vb.TenantID = t
			}
			if vb.EnvironmentID == "" {
				vb.EnvironmentID = strings.TrimSpace(binding.SecretRef.EnvironmentID)
			}
		}
	case FunctionalTypeEntityRef:
		if binding.EntityRef != nil {
			vb.RefID = binding.EntityRef.RefID
			if t := strings.TrimSpace(binding.EntityRef.TenantID); t != "" {
				vb.TenantID = t
			}
			if vb.EnvironmentID == "" {
				vb.EnvironmentID = strings.TrimSpace(binding.EntityRef.EnvironmentID)
			}
		}
		if isMasked {
			vb.MaskedValue = "***"
		} else {
			vb.MaskedValue = vb.RefID
		}
	case FunctionalTypeQueryAssetRef:
		if binding.QueryAssetRef != nil && binding.EntityRef == nil {
			vb.RefID = binding.QueryAssetRef.AssetID
			if t := strings.TrimSpace(binding.QueryAssetRef.TenantID); t != "" {
				vb.TenantID = t
			}
			if vb.EnvironmentID == "" {
				vb.EnvironmentID = strings.TrimSpace(binding.QueryAssetRef.EnvironmentID)
			}
		} else if binding.EntityRef != nil && binding.QueryAssetRef == nil {
			vb.RefID = binding.EntityRef.RefID
			if t := strings.TrimSpace(binding.EntityRef.TenantID); t != "" {
				vb.TenantID = t
			}
			if vb.EnvironmentID == "" {
				vb.EnvironmentID = strings.TrimSpace(binding.EntityRef.EnvironmentID)
			}
		}
		if isMasked {
			vb.MaskedValue = "***"
		} else {
			vb.MaskedValue = vb.RefID
		}
	default:
		if vb.EnvironmentID == "" {
			vb.EnvironmentID = strings.TrimSpace(binding.EnvironmentID)
		}
		if isMasked {
			vb.MaskedValue = "***"
		} else {
			vb.MaskedValue = literalCopy
		}
	}
	return vb
}

// validateBindingAgainstParameter evaluates a single parameter binding against its definition.
func validateBindingAgainstParameter(
	param InputParameterDefinition,
	normType FunctionalType,
	binding InputBinding,
	callerTenant string,
	callerEnv string,
	authorizedTenants []string,
) []InputValidationIssue {
	var issues []InputValidationIssue
	paramName := param.Name
	isSensitive := param.IsSensitive || binding.IsSensitive || normType == FunctionalTypeSecretRef || looksLikeSensitiveParamName(paramName)

	// 0. Binding-level tenant and environment isolation check (fail closed, never echo binding.Value)
	trimmedBindingTenant := strings.TrimSpace(binding.TenantID)
	if isWildcardScopeSelector(trimmedBindingTenant) {
		issues = append(issues, InputValidationIssue{
			ParameterName: paramName,
			Code:          string(ErrorCodeCrossScopeBlocked),
			Message:       fmt.Sprintf("Binding for parameter %q declares forbidden wildcard tenant selector (cross-scope-blocked)", paramName),
			Severity:      "error",
			State:         ValidationStateCrossScopeBlocked,
		})
	} else if trimmedBindingTenant != "" && trimmedBindingTenant != callerTenant && !containsTenant(authorizedTenants, trimmedBindingTenant) {
		issues = append(issues, InputValidationIssue{
			ParameterName: paramName,
			Code:          string(ErrorCodeCrossScopeBlocked),
			Message:       fmt.Sprintf("Binding for parameter %q belongs to tenant %q, violating caller tenant %q (cross-scope-blocked)", paramName, trimmedBindingTenant, callerTenant),
			Severity:      "error",
			State:         ValidationStateCrossScopeBlocked,
		})
	}
	if envIssue := validateEnvironmentScope(paramName, "Binding", paramName, binding.EnvironmentID, callerEnv, false); envIssue != nil {
		issues = append(issues, *envIssue)
	}

	// 1. Secret Reference Handling (REQ-OBJ-009, REQ-SEC-001, CAP-SET-009)
	if normType == FunctionalTypeSecretRef {
		// Single-payload exclusivity: disallow smuggled entity or query-asset references on secret-ref parameters.
		if binding.EntityRef != nil || binding.QueryAssetRef != nil {
			issues = append(issues, InputValidationIssue{
				ParameterName: paramName,
				Code:          string(ErrorCodeInvalidInput),
				Message:       fmt.Sprintf("Parameter %q expects only a secret_ref payload; extraneous reference fields are forbidden", paramName),
				Severity:      "error",
				State:         ValidationStateInvalid,
			})
			return issues
		}
		// Strict check: Literal or plaintext values are strictly forbidden!
		if binding.SourceType == BindingSourceLiteral || (binding.Value != nil && !isNilLiteral(binding.Value)) {
			issues = append(issues, InputValidationIssue{
				ParameterName: paramName,
				Code:          string(ErrorCodeInvalidInput),
				Message:       fmt.Sprintf("Parameter %q requires an opaque Secret Reference from Platform Settings (CAP-SET-009); raw or literal secrets are strictly forbidden", paramName),
				Severity:      "error",
				State:         ValidationStateInvalid,
			})
			return issues
		}

		if binding.SecretRef == nil || strings.TrimSpace(binding.SecretRef.RefID) == "" {
			issues = append(issues, InputValidationIssue{
				ParameterName: paramName,
				Code:          string(ErrorCodeMissingInput),
				Message:       fmt.Sprintf("Parameter %q requires a valid Secret Reference ID", paramName),
				Severity:      "error",
				State:         ValidationStateMissingInput,
			})
			return issues
		}

		sec := binding.SecretRef
		// Note: Under CAP-STD-004 §10 ("no caller mutation"), sec is never modified in-place.
		// Settings ownership and masking are projected strictly onto the derived ValidatedBinding.

		// Staleness check
		if sec.IsStale {
			issues = append(issues, InputValidationIssue{
				ParameterName: paramName,
				Code:          string(ErrorCodeStaleReference),
				Message:       fmt.Sprintf("Secret reference %q is stale or expired in Platform Settings", sec.RefID),
				Severity:      "error",
				State:         ValidationStateRestrictedInput,
			})
		}

		// Tenant & environment scope check for secret reference
		secTenant := strings.TrimSpace(sec.TenantID)
		if isWildcardScopeSelector(secTenant) {
			issues = append(issues, InputValidationIssue{
				ParameterName: paramName,
				Code:          string(ErrorCodeCrossScopeBlocked),
				Message:       fmt.Sprintf("Secret reference %q declares forbidden wildcard tenant selector (cross-scope-blocked)", sec.RefID),
				Severity:      "error",
				State:         ValidationStateCrossScopeBlocked,
			})
		} else if secTenant != "" && secTenant != callerTenant {
			if !containsTenant(authorizedTenants, secTenant) {
				issues = append(issues, InputValidationIssue{
					ParameterName: paramName,
					Code:          string(ErrorCodeCrossScopeBlocked),
					Message:       fmt.Sprintf("Secret reference %q belongs to tenant %q, violating caller tenant %q (cross-scope-blocked)", sec.RefID, secTenant, callerTenant),
					Severity:      "error",
					State:         ValidationStateCrossScopeBlocked,
				})
			}
		}
		if envIssue := validateEnvironmentScope(paramName, "Secret reference", sec.RefID, sec.EnvironmentID, callerEnv, true); envIssue != nil {
			issues = append(issues, *envIssue)
		}

		// Allowed secret types policy check (fail closed when policy restricts types and secret_type is blank)
		if param.SecretRefPolicy != nil && len(param.SecretRefPolicy.AllowedSecretTypes) > 0 {
			secType := strings.TrimSpace(sec.SecretType)
			allowed := false
			if secType != "" {
				for _, t := range param.SecretRefPolicy.AllowedSecretTypes {
					if strings.EqualFold(strings.TrimSpace(t), secType) {
						allowed = true
						break
					}
				}
			}
			if !allowed {
				issues = append(issues, InputValidationIssue{
					ParameterName: paramName,
					Code:          string(ErrorCodeRestrictedInput),
					Message:       fmt.Sprintf("Secret type %q is not permitted by policy for parameter %q", sec.SecretType, paramName),
					Severity:      "error",
					State:         ValidationStateRestrictedInput,
				})
			}
		}

		return issues
	}

	// 2. Entity Reference Handling (`entity-ref`)
	if normType == FunctionalTypeEntityRef {
		if binding.SecretRef != nil || binding.QueryAssetRef != nil || (binding.Value != nil && !isNilLiteral(binding.Value)) {
			issues = append(issues, InputValidationIssue{
				ParameterName: paramName,
				Code:          string(ErrorCodeInvalidInput),
				Message:       fmt.Sprintf("Parameter %q expects only an entity_ref payload; extraneous reference or literal fields are forbidden", paramName),
				Severity:      "error",
				State:         ValidationStateInvalid,
			})
			return issues
		}
		if binding.EntityRef == nil || strings.TrimSpace(binding.EntityRef.RefID) == "" {
			issues = append(issues, InputValidationIssue{
				ParameterName: paramName,
				Code:          string(ErrorCodeInvalidInput),
				Message:       fmt.Sprintf("Parameter %q expects an entity-ref reference", paramName),
				Severity:      "error",
				State:         ValidationStateInvalid,
			})
			return issues
		}

		ref := binding.EntityRef
		refTenant := strings.TrimSpace(ref.TenantID)
		// Tenant & environment isolation check
		if isWildcardScopeSelector(refTenant) {
			issues = append(issues, InputValidationIssue{
				ParameterName: paramName,
				Code:          string(ErrorCodeCrossScopeBlocked),
				Message:       fmt.Sprintf("Entity reference %q declares forbidden wildcard tenant selector (cross-scope-blocked)", ref.RefID),
				Severity:      "error",
				State:         ValidationStateCrossScopeBlocked,
			})
		} else if refTenant != "" && refTenant != callerTenant {
			if !containsTenant(authorizedTenants, refTenant) {
				issues = append(issues, InputValidationIssue{
					ParameterName: paramName,
					Code:          string(ErrorCodeCrossScopeBlocked),
					Message:       fmt.Sprintf("Entity reference %q belongs to tenant %q, violating caller tenant %q (cross-scope-blocked)", ref.RefID, refTenant, callerTenant),
					Severity:      "error",
					State:         ValidationStateCrossScopeBlocked,
				})
			}
		}
		if envIssue := validateEnvironmentScope(paramName, "Entity reference", ref.RefID, ref.EnvironmentID, callerEnv, true); envIssue != nil {
			issues = append(issues, *envIssue)
		}

		if param.EntityScope != nil {
			expTenant := strings.TrimSpace(param.EntityScope.ExpectedTenant)
			if expTenant != "" && (refTenant == "" || expTenant != refTenant || isWildcardScopeSelector(expTenant)) {
				issues = append(issues, InputValidationIssue{
					ParameterName: paramName,
					Code:          string(ErrorCodeCrossScopeBlocked),
					Message:       fmt.Sprintf("Entity reference tenant %q does not match expected entity scope %q", ref.TenantID, param.EntityScope.ExpectedTenant),
					Severity:      "error",
					State:         ValidationStateCrossScopeBlocked,
				})
			}
			expEnv := strings.TrimSpace(param.EntityScope.ExpectedEnvironment)
			refEnv := strings.TrimSpace(ref.EnvironmentID)
			if expEnv != "" && (refEnv == "" || expEnv != refEnv || isWildcardScopeSelector(expEnv)) {
				issues = append(issues, InputValidationIssue{
					ParameterName: paramName,
					Code:          string(ErrorCodeCrossScopeBlocked),
					Message:       fmt.Sprintf("Entity reference environment %q does not match expected entity scope %q", ref.EnvironmentID, param.EntityScope.ExpectedEnvironment),
					Severity:      "error",
					State:         ValidationStateCrossScopeBlocked,
				})
			}
			if strings.TrimSpace(param.EntityScope.TargetKind) != "" && (strings.TrimSpace(ref.Kind) == "" || !strings.EqualFold(strings.TrimSpace(param.EntityScope.TargetKind), strings.TrimSpace(ref.Kind))) {
				issues = append(issues, InputValidationIssue{
					ParameterName: paramName,
					Code:          string(ErrorCodeInvalidInput),
					Message:       fmt.Sprintf("Entity reference kind %q does not match expected kind %q", ref.Kind, param.EntityScope.TargetKind),
					Severity:      "error",
					State:         ValidationStateInvalid,
				})
			}
		}
		return issues
	}

	// 3. Query Asset Reference Handling (`query-asset-ref`)
	if normType == FunctionalTypeQueryAssetRef {
		if binding.SecretRef != nil || (binding.Value != nil && !isNilLiteral(binding.Value)) || (binding.QueryAssetRef != nil && binding.EntityRef != nil) {
			issues = append(issues, InputValidationIssue{
				ParameterName: paramName,
				Code:          string(ErrorCodeInvalidInput),
				Message:       fmt.Sprintf("Parameter %q expects a single query_asset_ref or entity_ref payload; ambiguous or extraneous fields are forbidden", paramName),
				Severity:      "error",
				State:         ValidationStateInvalid,
			})
			return issues
		}
		var assetID, assetTenant, assetEnv, assetKind string
		hasEntityKind := false
		if binding.QueryAssetRef != nil && strings.TrimSpace(binding.QueryAssetRef.AssetID) != "" {
			assetID = binding.QueryAssetRef.AssetID
			assetTenant = strings.TrimSpace(binding.QueryAssetRef.TenantID)
			assetEnv = binding.QueryAssetRef.EnvironmentID
		} else if binding.EntityRef != nil && strings.TrimSpace(binding.EntityRef.RefID) != "" {
			assetID = binding.EntityRef.RefID
			assetTenant = strings.TrimSpace(binding.EntityRef.TenantID)
			assetEnv = binding.EntityRef.EnvironmentID
			assetKind = strings.TrimSpace(binding.EntityRef.Kind)
			hasEntityKind = true
		} else {
			issues = append(issues, InputValidationIssue{
				ParameterName: paramName,
				Code:          string(ErrorCodeInvalidInput),
				Message:       fmt.Sprintf("Parameter %q expects a query-asset-ref reference", paramName),
				Severity:      "error",
				State:         ValidationStateInvalid,
			})
			return issues
		}

		if isWildcardScopeSelector(assetTenant) {
			issues = append(issues, InputValidationIssue{
				ParameterName: paramName,
				Code:          string(ErrorCodeCrossScopeBlocked),
				Message:       fmt.Sprintf("Query asset reference %q declares forbidden wildcard tenant selector (cross-scope-blocked)", assetID),
				Severity:      "error",
				State:         ValidationStateCrossScopeBlocked,
			})
		} else if assetTenant != "" && assetTenant != callerTenant {
			if !containsTenant(authorizedTenants, assetTenant) {
				issues = append(issues, InputValidationIssue{
					ParameterName: paramName,
					Code:          string(ErrorCodeCrossScopeBlocked),
					Message:       fmt.Sprintf("Query asset reference %q belongs to tenant %q, violating caller tenant %q (cross-scope-blocked)", assetID, assetTenant, callerTenant),
					Severity:      "error",
					State:         ValidationStateCrossScopeBlocked,
				})
			}
		}
		if envIssue := validateEnvironmentScope(paramName, "Query asset reference", assetID, assetEnv, callerEnv, true); envIssue != nil {
			issues = append(issues, *envIssue)
		}
		if param.EntityScope != nil {
			expTenant := strings.TrimSpace(param.EntityScope.ExpectedTenant)
			if expTenant != "" && (assetTenant == "" || expTenant != assetTenant || isWildcardScopeSelector(expTenant)) {
				issues = append(issues, InputValidationIssue{
					ParameterName: paramName,
					Code:          string(ErrorCodeCrossScopeBlocked),
					Message:       fmt.Sprintf("Query asset reference tenant does not match expected entity scope %q", param.EntityScope.ExpectedTenant),
					Severity:      "error",
					State:         ValidationStateCrossScopeBlocked,
				})
			}
			expEnv := strings.TrimSpace(param.EntityScope.ExpectedEnvironment)
			trimmedAssetEnv := strings.TrimSpace(assetEnv)
			if expEnv != "" && (trimmedAssetEnv == "" || expEnv != trimmedAssetEnv || isWildcardScopeSelector(expEnv)) {
				issues = append(issues, InputValidationIssue{
					ParameterName: paramName,
					Code:          string(ErrorCodeCrossScopeBlocked),
					Message:       fmt.Sprintf("Query asset reference environment does not match expected entity scope %q", param.EntityScope.ExpectedEnvironment),
					Severity:      "error",
					State:         ValidationStateCrossScopeBlocked,
				})
			}
			if hasEntityKind && strings.TrimSpace(param.EntityScope.TargetKind) != "" && (assetKind == "" || !strings.EqualFold(strings.TrimSpace(param.EntityScope.TargetKind), assetKind)) {
				issues = append(issues, InputValidationIssue{
					ParameterName: paramName,
					Code:          string(ErrorCodeInvalidInput),
					Message:       fmt.Sprintf("Query asset reference kind %q does not match expected kind %q", assetKind, param.EntityScope.TargetKind),
					Severity:      "error",
					State:         ValidationStateInvalid,
				})
			}
		}
		return issues
	}

	// 4. Literal Value Type Checking & Constraints
	val := binding.Value

	// Single-payload exclusivity: disallow any reference payload on literal parameters.
	if binding.SecretRef != nil || binding.EntityRef != nil || binding.QueryAssetRef != nil {
		issues = append(issues, InputValidationIssue{
			ParameterName: paramName,
			Code:          string(ErrorCodeInvalidInput),
			Message:       fmt.Sprintf("Parameter %q expects literal type %q; reference fields are forbidden", paramName, normType),
			Severity:      "error",
			State:         ValidationStateInvalid,
		})
		return issues
	}

	switch normType {
	case FunctionalTypeString:
		strVal, ok := val.(string)
		if !ok {
			issues = append(issues, InputValidationIssue{
				ParameterName: paramName,
				Code:          string(ErrorCodeInvalidInput),
				Message:       fmt.Sprintf("Parameter %q expected string, got %T", paramName, val),
				Severity:      "error",
				State:         ValidationStateInvalid,
			})
			return issues
		}

		// Length checks
		minL := param.MinLength
		if minL == nil && param.Constraints != nil {
			minL = param.Constraints.MinLength
		}
		if minL != nil && len(strVal) < *minL {
			issues = append(issues, InputValidationIssue{
				ParameterName: paramName,
				Code:          string(ErrorCodeInvalidInput),
				Message:       fmt.Sprintf("Parameter %q length %d is less than minimum %d", paramName, len(strVal), *minL),
				Severity:      "error",
				State:         ValidationStateInvalid,
			})
		}

		maxL := param.MaxLength
		if maxL == nil && param.Constraints != nil {
			maxL = param.Constraints.MaxLength
		}
		if maxL != nil && len(strVal) > *maxL {
			issues = append(issues, InputValidationIssue{
				ParameterName: paramName,
				Code:          string(ErrorCodeInvalidInput),
				Message:       fmt.Sprintf("Parameter %q length %d exceeds maximum %d", paramName, len(strVal), *maxL),
				Severity:      "error",
				State:         ValidationStateInvalid,
			})
		}

		// Pattern check
		pat := param.Pattern
		if pat == "" && param.Constraints != nil {
			pat = param.Constraints.Pattern
		}
		if pat != "" {
			matched, err := regexp.MatchString(pat, strVal)
			if err != nil || !matched {
				issues = append(issues, InputValidationIssue{
					ParameterName: paramName,
					Code:          string(ErrorCodeInvalidInput),
					Message:       fmt.Sprintf("Parameter %q does not match required regex pattern %s", paramName, pat),
					Severity:      "error",
					State:         ValidationStateInvalid,
				})
			}
		}

		// Allowed values
		allowedVals := param.AllowedValues
		if len(allowedVals) == 0 && param.Constraints != nil {
			allowedVals = param.Constraints.AllowedValues
		}
		if len(allowedVals) > 0 {
			match := false
			for _, av := range allowedVals {
				if fmt.Sprintf("%v", av) == strVal {
					match = true
					break
				}
			}
			if !match {
				msg := fmt.Sprintf("Parameter %q value %q is not in allowed values", paramName, strVal)
				if isSensitive {
					msg = fmt.Sprintf("Parameter %q value is not in allowed values", paramName)
				}
				issues = append(issues, InputValidationIssue{
					ParameterName: paramName,
					Code:          string(ErrorCodeInvalidInput),
					Message:       msg,
					Severity:      "error",
					State:         ValidationStateInvalid,
				})
			}
		}

	case FunctionalTypeInteger:
		intVal, ok := toInt64(val)
		if !ok {
			msg := fmt.Sprintf("Parameter %q expected integer, got %T (%v)", paramName, val, val)
			if isSensitive {
				msg = fmt.Sprintf("Parameter %q expected integer, got %T", paramName, val)
			}
			issues = append(issues, InputValidationIssue{
				ParameterName: paramName,
				Code:          string(ErrorCodeInvalidInput),
				Message:       msg,
				Severity:      "error",
				State:         ValidationStateInvalid,
			})
			return issues
		}

		minV := param.Minimum
		if minV == nil && param.Constraints != nil {
			minV = param.Constraints.Minimum
		}
		if minV != nil && float64(intVal) < *minV {
			msg := fmt.Sprintf("Parameter %q value %d is less than minimum %v", paramName, intVal, *minV)
			if isSensitive {
				msg = fmt.Sprintf("Parameter %q value is less than minimum %v", paramName, *minV)
			}
			issues = append(issues, InputValidationIssue{
				ParameterName: paramName,
				Code:          string(ErrorCodeInvalidInput),
				Message:       msg,
				Severity:      "error",
				State:         ValidationStateInvalid,
			})
		}

		maxV := param.Maximum
		if maxV == nil && param.Constraints != nil {
			maxV = param.Constraints.Maximum
		}
		if maxV != nil && float64(intVal) > *maxV {
			msg := fmt.Sprintf("Parameter %q value %d exceeds maximum %v", paramName, intVal, *maxV)
			if isSensitive {
				msg = fmt.Sprintf("Parameter %q value exceeds maximum %v", paramName, *maxV)
			}
			issues = append(issues, InputValidationIssue{
				ParameterName: paramName,
				Code:          string(ErrorCodeInvalidInput),
				Message:       msg,
				Severity:      "error",
				State:         ValidationStateInvalid,
			})
		}

		if param.Constraints != nil && param.Constraints.ExclusiveMinimum != nil && float64(intVal) <= *param.Constraints.ExclusiveMinimum {
			msg := fmt.Sprintf("Parameter %q value %d must be strictly greater than exclusive minimum %v", paramName, intVal, *param.Constraints.ExclusiveMinimum)
			if isSensitive {
				msg = fmt.Sprintf("Parameter %q value must be strictly greater than exclusive minimum %v", paramName, *param.Constraints.ExclusiveMinimum)
			}
			issues = append(issues, InputValidationIssue{
				ParameterName: paramName,
				Code:          string(ErrorCodeInvalidInput),
				Message:       msg,
				Severity:      "error",
				State:         ValidationStateInvalid,
			})
		}
		if param.Constraints != nil && param.Constraints.ExclusiveMaximum != nil && float64(intVal) >= *param.Constraints.ExclusiveMaximum {
			msg := fmt.Sprintf("Parameter %q value %d must be strictly less than exclusive maximum %v", paramName, intVal, *param.Constraints.ExclusiveMaximum)
			if isSensitive {
				msg = fmt.Sprintf("Parameter %q value must be strictly less than exclusive maximum %v", paramName, *param.Constraints.ExclusiveMaximum)
			}
			issues = append(issues, InputValidationIssue{
				ParameterName: paramName,
				Code:          string(ErrorCodeInvalidInput),
				Message:       msg,
				Severity:      "error",
				State:         ValidationStateInvalid,
			})
		}

	case FunctionalTypeNumber:
		numVal, ok := toFloat64(val)
		if !ok {
			msg := fmt.Sprintf("Parameter %q expected number, got %T (%v)", paramName, val, val)
			if isSensitive {
				msg = fmt.Sprintf("Parameter %q expected number, got %T", paramName, val)
			}
			issues = append(issues, InputValidationIssue{
				ParameterName: paramName,
				Code:          string(ErrorCodeInvalidInput),
				Message:       msg,
				Severity:      "error",
				State:         ValidationStateInvalid,
			})
			return issues
		}

		minV := param.Minimum
		if minV == nil && param.Constraints != nil {
			minV = param.Constraints.Minimum
		}
		if minV != nil && numVal < *minV {
			msg := fmt.Sprintf("Parameter %q value %v is less than minimum %v", paramName, numVal, *minV)
			if isSensitive {
				msg = fmt.Sprintf("Parameter %q value is less than minimum %v", paramName, *minV)
			}
			issues = append(issues, InputValidationIssue{
				ParameterName: paramName,
				Code:          string(ErrorCodeInvalidInput),
				Message:       msg,
				Severity:      "error",
				State:         ValidationStateInvalid,
			})
		}

		maxV := param.Maximum
		if maxV == nil && param.Constraints != nil {
			maxV = param.Constraints.Maximum
		}
		if maxV != nil && numVal > *maxV {
			msg := fmt.Sprintf("Parameter %q value %v exceeds maximum %v", paramName, numVal, *maxV)
			if isSensitive {
				msg = fmt.Sprintf("Parameter %q value exceeds maximum %v", paramName, *maxV)
			}
			issues = append(issues, InputValidationIssue{
				ParameterName: paramName,
				Code:          string(ErrorCodeInvalidInput),
				Message:       msg,
				Severity:      "error",
				State:         ValidationStateInvalid,
			})
		}

		if param.Constraints != nil && param.Constraints.ExclusiveMinimum != nil && numVal <= *param.Constraints.ExclusiveMinimum {
			msg := fmt.Sprintf("Parameter %q value %v must be strictly greater than exclusive minimum %v", paramName, numVal, *param.Constraints.ExclusiveMinimum)
			if isSensitive {
				msg = fmt.Sprintf("Parameter %q value must be strictly greater than exclusive minimum %v", paramName, *param.Constraints.ExclusiveMinimum)
			}
			issues = append(issues, InputValidationIssue{
				ParameterName: paramName,
				Code:          string(ErrorCodeInvalidInput),
				Message:       msg,
				Severity:      "error",
				State:         ValidationStateInvalid,
			})
		}
		if param.Constraints != nil && param.Constraints.ExclusiveMaximum != nil && numVal >= *param.Constraints.ExclusiveMaximum {
			msg := fmt.Sprintf("Parameter %q value %v must be strictly less than exclusive maximum %v", paramName, numVal, *param.Constraints.ExclusiveMaximum)
			if isSensitive {
				msg = fmt.Sprintf("Parameter %q value must be strictly less than exclusive maximum %v", paramName, *param.Constraints.ExclusiveMaximum)
			}
			issues = append(issues, InputValidationIssue{
				ParameterName: paramName,
				Code:          string(ErrorCodeInvalidInput),
				Message:       msg,
				Severity:      "error",
				State:         ValidationStateInvalid,
			})
		}

	case FunctionalTypeBoolean:
		_, ok := val.(bool)
		if !ok {
			msg := fmt.Sprintf("Parameter %q expected boolean, got %T (%v)", paramName, val, val)
			if isSensitive {
				msg = fmt.Sprintf("Parameter %q expected boolean, got %T", paramName, val)
			}
			issues = append(issues, InputValidationIssue{
				ParameterName: paramName,
				Code:          string(ErrorCodeInvalidInput),
				Message:       msg,
				Severity:      "error",
				State:         ValidationStateInvalid,
			})
		}

	case FunctionalTypeArray:
		rv := reflect.ValueOf(val)
		if !rv.IsValid() || (rv.Kind() != reflect.Slice && rv.Kind() != reflect.Array) {
			issues = append(issues, InputValidationIssue{
				ParameterName: paramName,
				Code:          string(ErrorCodeInvalidInput),
				Message:       fmt.Sprintf("Parameter %q expected array/slice, got %T", paramName, val),
				Severity:      "error",
				State:         ValidationStateInvalid,
			})
			return issues
		}
		if param.Constraints != nil {
			if param.Constraints.MinItems != nil && rv.Len() < *param.Constraints.MinItems {
				issues = append(issues, InputValidationIssue{
					ParameterName: paramName,
					Code:          string(ErrorCodeInvalidInput),
					Message:       fmt.Sprintf("Parameter %q items count %d is less than min_items %d", paramName, rv.Len(), *param.Constraints.MinItems),
					Severity:      "error",
					State:         ValidationStateInvalid,
				})
			}
			if param.Constraints.MaxItems != nil && rv.Len() > *param.Constraints.MaxItems {
				issues = append(issues, InputValidationIssue{
					ParameterName: paramName,
					Code:          string(ErrorCodeInvalidInput),
					Message:       fmt.Sprintf("Parameter %q items count %d exceeds max_items %d", paramName, rv.Len(), *param.Constraints.MaxItems),
					Severity:      "error",
					State:         ValidationStateInvalid,
				})
			}
		}

	case FunctionalTypeObject:
		rv := reflect.ValueOf(val)
		if rv.IsValid() && rv.Kind() == reflect.Pointer && !rv.IsNil() {
			rv = rv.Elem()
		}
		if !rv.IsValid() || (rv.Kind() != reflect.Map && rv.Kind() != reflect.Struct) {
			issues = append(issues, InputValidationIssue{
				ParameterName: paramName,
				Code:          string(ErrorCodeInvalidInput),
				Message:       fmt.Sprintf("Parameter %q expected object/map, got %T", paramName, val),
				Severity:      "error",
				State:         ValidationStateInvalid,
			})
		}

	case FunctionalTypeEnum:
		allowedVals := param.AllowedValues
		if len(allowedVals) == 0 && param.Constraints != nil {
			allowedVals = param.Constraints.AllowedValues
		}
		valStr := fmt.Sprintf("%v", val)
		match := false
		for _, av := range allowedVals {
			if fmt.Sprintf("%v", av) == valStr {
				match = true
				break
			}
		}
		if !match {
			msg := fmt.Sprintf("Parameter %q value %v is not an allowed enum member", paramName, val)
			if isSensitive {
				msg = fmt.Sprintf("Parameter %q value is not an allowed enum member", paramName)
			}
			issues = append(issues, InputValidationIssue{
				ParameterName: paramName,
				Code:          string(ErrorCodeInvalidInput),
				Message:       msg,
				Severity:      "error",
				State:         ValidationStateInvalid,
			})
		}
	}

	return issues
}

// -------------------------------------------------------------------------
// Helper Functions for Validation
// -------------------------------------------------------------------------

func isBindingEmpty(b InputBinding) bool {
	if b.SecretRef != nil && strings.TrimSpace(b.SecretRef.RefID) != "" {
		return false
	}
	if b.EntityRef != nil && strings.TrimSpace(b.EntityRef.RefID) != "" {
		return false
	}
	if b.QueryAssetRef != nil && strings.TrimSpace(b.QueryAssetRef.AssetID) != "" {
		return false
	}
	return isNilLiteral(b.Value)
}

func isNilLiteral(v any) bool {
	if v == nil {
		return true
	}
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		return rv.IsNil()
	default:
		return false
	}
}

func containsTenant(set []string, target string) bool {
	tTarget := strings.TrimSpace(target)
	for _, item := range set {
		if strings.TrimSpace(item) == tTarget {
			return true
		}
	}
	return false
}

func validationStateRank(state ValidationState) int {
	switch state {
	case ValidationStateCrossScopeBlocked:
		return 4
	case ValidationStateRestrictedInput:
		return 3
	case ValidationStateMissingInput:
		return 2
	case ValidationStateInvalid:
		return 1
	default:
		return 0
	}
}

func mergeValidationState(current, candidate ValidationState) ValidationState {
	if validationStateRank(candidate) > validationStateRank(current) {
		return candidate
	}
	return current
}

func determineWorstState(issues []InputValidationIssue) ValidationState {
	worst := ValidationStateInvalid
	for _, issue := range issues {
		if issue.Severity != "" && issue.Severity != "error" {
			continue
		}
		worst = mergeValidationState(worst, issue.State)
	}
	return worst
}

func determineOverallOutcomeState(issues []InputValidationIssue) ValidationState {
	return determineWorstState(issues)
}

func toInt64(val any) (int64, bool) {
	if val == nil {
		return 0, false
	}
	switch v := val.(type) {
	case int:
		return int64(v), true
	case int8:
		return int64(v), true
	case int16:
		return int64(v), true
	case int32:
		return int64(v), true
	case int64:
		return v, true
	case uint:
		if uint64(v) > math.MaxInt64 {
			return 0, false
		}
		return int64(v), true
	case uint8:
		return int64(v), true
	case uint16:
		return int64(v), true
	case uint32:
		return int64(v), true
	case uint64:
		if v > math.MaxInt64 {
			return 0, false
		}
		return int64(v), true
	case float32:
		f := float64(v)
		if math.IsNaN(f) || math.IsInf(f, 0) || f < math.MinInt64 || f >= 9223372036854775808.0 {
			return 0, false
		}
		if float32(int64(v)) == v {
			return int64(v), true
		}
		return 0, false
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) || v < math.MinInt64 || v >= 9223372036854775808.0 {
			return 0, false
		}
		if math.Floor(v) == v {
			return int64(v), true
		}
		return 0, false
	case json.Number:
		i, err := v.Int64()
		return i, err == nil
	default:
		return 0, false
	}
}

func toFloat64(val any) (float64, bool) {
	if val == nil {
		return 0, false
	}
	switch v := val.(type) {
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return 0, false
		}
		return v, true
	case float32:
		f := float64(v)
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return 0, false
		}
		return f, true
	case int:
		return float64(v), true
	case int8:
		return float64(v), true
	case int16:
		return float64(v), true
	case int32:
		return float64(v), true
	case int64:
		return float64(v), true
	case uint:
		return float64(v), true
	case uint8:
		return float64(v), true
	case uint16:
		return float64(v), true
	case uint32:
		return float64(v), true
	case uint64:
		return float64(v), true
	case json.Number:
		f, err := v.Float64()
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			return 0, false
		}
		return f, true
	default:
		return 0, false
	}
}

// -------------------------------------------------------------------------
// Service Contracts & DefaultToolInputService (Class 0, 1, 2 & Permanent Execution Blocking)
// -------------------------------------------------------------------------

// ValidateInputBindingsRequest carries input bindings for deterministic validation.
type ValidateInputBindingsRequest struct {
	TenantRef            TenantRef          `json:"tenant_ref"`
	EnvironmentID        string             `json:"environment_id,omitempty"`
	ToolID               string             `json:"tool_id"`
	ToolVersion          string             `json:"tool_version,omitempty"`
	Contract             *ToolInputContract `json:"contract,omitempty"`
	RequireAuthoritative bool               `json:"require_authoritative,omitempty"`
	Bindings             []InputBinding     `json:"bindings"`
	CorrelationID        string             `json:"correlation_id,omitempty"`
}

// PrepareCorrectedBindingsRequest carries base bindings and draft corrections.
type PrepareCorrectedBindingsRequest struct {
	TenantRef     TenantRef          `json:"tenant_ref"`
	EnvironmentID string             `json:"environment_id,omitempty"`
	ToolID        string             `json:"tool_id"`
	ToolVersion   string             `json:"tool_version,omitempty"`
	Contract      *ToolInputContract `json:"contract,omitempty"`
	BaseBindings  []InputBinding     `json:"base_bindings"`
	Corrections   []InputBinding     `json:"corrections"`
	CorrelationID string             `json:"correlation_id,omitempty"`
}

// PrepareCorrectedBindingsResponse is the result of Class 2 draft authoring.
type PrepareCorrectedBindingsResponse struct {
	DraftBindings []InputBinding          `json:"draft_bindings"`
	Outcome       *InputValidationOutcome `json:"outcome"`
	CorrelationID string                  `json:"correlation_id"`
	IsDraft       bool                    `json:"is_draft"`   // Always true
	Reversible    bool                    `json:"reversible"` // Always true
}

// MarshalJSON uses a value receiver so sensitive draft bindings are always masked
// whether serialized by value or by pointer.
func (r PrepareCorrectedBindingsResponse) MarshalJSON() ([]byte, error) {
	type Alias PrepareCorrectedBindingsResponse
	maskedMap := make(map[string]bool)
	if r.Outcome != nil {
		for _, p := range r.Outcome.MaskedParameters {
			maskedMap[p] = true
		}
		for _, vb := range r.Outcome.ValidatedBindings {
			if vb.IsMasked {
				maskedMap[strings.TrimSpace(vb.ParameterName)] = true
			}
		}
	}
	sanitized := make([]InputBinding, len(r.DraftBindings))
	for i, b := range r.DraftBindings {
		sanitized[i] = sanitizeBindingCopy(b, maskedMap)
	}
	alias := struct {
		DraftBindings []InputBinding `json:"draft_bindings"`
		Alias
	}{
		DraftBindings: sanitized,
		Alias:         Alias(r),
	}
	return json.Marshal(alias)
}

// String uses a value receiver so raw secrets are redacted whether formatted by value or by pointer.
func (r PrepareCorrectedBindingsResponse) String() string {
	maskedMap := make(map[string]bool)
	if r.Outcome != nil {
		for _, p := range r.Outcome.MaskedParameters {
			maskedMap[p] = true
		}
		for _, vb := range r.Outcome.ValidatedBindings {
			if vb.IsMasked {
				maskedMap[strings.TrimSpace(vb.ParameterName)] = true
			}
		}
	}
	sanitized := make([]InputBinding, len(r.DraftBindings))
	for i, b := range r.DraftBindings {
		sanitized[i] = sanitizeBindingCopy(b, maskedMap)
	}
	return fmt.Sprintf("PrepareCorrectedBindingsResponse{DraftBindings:%+v, Outcome:%+v, CorrelationID:%q, IsDraft:%v, Reversible:%v}",
		sanitized, r.Outcome, r.CorrelationID, r.IsDraft, r.Reversible)
}

// GoString implements fmt.GoStringer using a value receiver.
func (r PrepareCorrectedBindingsResponse) GoString() string {
	return r.String()
}

// SuggestInputMappingRequest requests deterministic mapping suggestions.
type SuggestInputMappingRequest struct {
	TenantRef       TenantRef          `json:"tenant_ref"`
	ToolID          string             `json:"tool_id"`
	ToolVersion     string             `json:"tool_version,omitempty"`
	Contract        *ToolInputContract `json:"contract,omitempty"`
	AvailableFields []string           `json:"available_fields"`
	CorrelationID   string             `json:"correlation_id,omitempty"`
}

// SuggestedMapping represents a suggested parameter association.
type SuggestedMapping struct {
	ParameterName  string         `json:"parameter_name"`
	SuggestedField string         `json:"suggested_field"`
	FunctionalType FunctionalType `json:"functional_type"`
	Confidence     float64        `json:"confidence"`
	Reason         string         `json:"reason"`
}

// SuggestInputMappingResponse returns mapping suggestions with deterministic fallback.
type SuggestInputMappingResponse struct {
	Suggestions         []SuggestedMapping `json:"suggestions"`
	DeterministicMethod string             `json:"deterministic_method"`
	IsDeterministic     bool               `json:"is_deterministic"` // Always true
	CorrelationID       string             `json:"correlation_id"`
}

// ToolInputService defines the canonical operations for CAP-STD-004.
type ToolInputService interface {
	// Class 0: Inspect Tool Input Contract
	InspectToolInputContract(ctx context.Context, auth *AuthContext, tenantRef TenantRef, toolID string) (*ToolInputContract, error)

	// Class 1: Deterministic validation of input bindings
	ValidateInputBindings(ctx context.Context, auth *AuthContext, req *ValidateInputBindingsRequest) (*InputValidationOutcome, error)

	// Class 2: Prepare corrected bindings (draft authoring, reversible, no execution)
	PrepareCorrectedBindings(ctx context.Context, auth *AuthContext, req *PrepareCorrectedBindingsRequest) (*PrepareCorrectedBindingsResponse, error)

	// SuggestInputMapping provides deterministic mapping suggestions (AI-optional, manual/deterministic alternative)
	SuggestInputMapping(ctx context.Context, auth *AuthContext, req *SuggestInputMappingRequest) (*SuggestInputMappingResponse, error)

	// REQ-PROD-006: Permanent Execution Blocking (all 5 verbs return 400 execution-blocked)
	Invoke(ctx context.Context, auth *AuthContext, toolID string, payload any) error
	Execute(ctx context.Context, auth *AuthContext, toolID string, payload any) error
	Run(ctx context.Context, auth *AuthContext, toolID string, payload any) error
	Call(ctx context.Context, auth *AuthContext, toolID string, payload any) error
	Trigger(ctx context.Context, auth *AuthContext, toolID string, payload any) error
}

// SecretReferenceCheckRequest is sent to the owning Platform Settings authority (CAP-SET-009)
// to verify existence, caller permission, freshness/revocation, secret type, and tenant/environment scope.
// No raw secret value is ever requested or transmitted across this boundary.
type SecretReferenceCheckRequest struct {
	RefID                          string   `json:"ref_id"`
	Owner                          string   `json:"owner"`
	SecretType                     string   `json:"secret_type,omitempty"`
	RequiredScope                  string   `json:"required_scope,omitempty"`
	ExpectedVersion                uint64   `json:"expected_version,omitempty"`
	TenantID                       string   `json:"tenant_id"`
	EnvironmentID                  string   `json:"environment_id,omitempty"`
	CallerPrincipalID              string   `json:"caller_principal_id"`
	CallerTenantID                 string   `json:"caller_tenant_id"`
	CallerEnvironmentID            string   `json:"caller_environment_id,omitempty"`
	CallerAuthorizedTenants        []string `json:"caller_authorized_tenants,omitempty"`
	CallerAuthorizedEnvironments   []string `json:"caller_authorized_environments,omitempty"`
	ExplicitAuthorizedTenants      bool     `json:"explicit_authorized_tenants,omitempty"`
	ExplicitAuthorizedEnvironments bool     `json:"explicit_authorized_environments,omitempty"`
}

// SecretReferenceCheckResult carries the authoritative non-secret verification outcome from Platform Settings.
type SecretReferenceCheckResult struct {
	Exists        bool      `json:"exists"`
	Authorized    bool      `json:"authorized"`
	Revoked       bool      `json:"revoked"`
	Expired       bool      `json:"expired"`
	TenantID      string    `json:"tenant_id"`
	EnvironmentID string    `json:"environment_id,omitempty"`
	SecretType    string    `json:"secret_type,omitempty"`
	Version       uint64    `json:"version,omitempty"`
	ExpiresAt     time.Time `json:"expires_at,omitempty"`
	Reason        string    `json:"reason,omitempty"`
}

// SecretReferenceAuthorizer defines the integration port to Platform Settings (CAP-SET-009).
// Studio Catalog does NOT ship an embedded Settings secret store; when nil, authoritative
// validation of secret-bearing contracts fails closed with restricted-input.
type SecretReferenceAuthorizer interface {
	VerifySecretReference(ctx context.Context, req SecretReferenceCheckRequest) (SecretReferenceCheckResult, error)
}

// DefaultToolInputService implements ToolInputService.
type DefaultToolInputService struct {
	mu               sync.RWMutex
	store            ToolStore
	secretAuthorizer SecretReferenceAuthorizer
}

func (s *DefaultToolInputService) secretReferenceAuthorizer() SecretReferenceAuthorizer {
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

// NewDefaultToolInputService constructs a DefaultToolInputService without an external Platform Settings authorizer.
// Secret-bearing authoritative validations fail closed until an authorizer is supplied via NewDefaultToolInputServiceWithAuthorizer.
func NewDefaultToolInputService(store ToolStore) *DefaultToolInputService {
	return &DefaultToolInputService{
		store: store,
	}
}

// NewDefaultToolInputServiceWithAuthorizer constructs a DefaultToolInputService backed by an authoritative Platform Settings port.
func NewDefaultToolInputServiceWithAuthorizer(store ToolStore, authorizer SecretReferenceAuthorizer) *DefaultToolInputService {
	return &DefaultToolInputService{
		store:            store,
		secretAuthorizer: authorizer,
	}
}

// InspectToolInputContract provides Class 0 read-only inspection of tool parameter schemas.
func (s *DefaultToolInputService) InspectToolInputContract(
	ctx context.Context,
	auth *AuthContext,
	tenantRef TenantRef,
	toolID string,
) (*ToolInputContract, error) {
	corrID := GenerateCorrelationID()
	ac := ensureAuth(auth)

	// 1. Scoping enforcement (uniform 404 anti-oracle)
	if err := ValidateTenantScope(ac, string(tenantRef), corrID); err != nil {
		return nil, err
	}

	// 2. Permission check: dual namespace coexistence (perm.studio.library.read / perm.cmdr-studio.library.read)
	if !ac.HasPermission(PermStudioLibraryRead) {
		return nil, NewPermissionDeniedError(PermStudioLibraryRead, corrID)
	}

	// 3. Fetch tool from store (trimming identifiers and checking tenant/environment anti-oracle isolation)
	trimmedTenant := strings.TrimSpace(tenantRef)
	trimmedToolID := strings.TrimSpace(toolID)
	if isWildcardScopeSelector(ac.EnvironmentID) {
		return nil, NewError(ErrorCodeCrossScopeBlocked, "Wildcard environment selector is strictly forbidden", corrID, 403, false)
	}
	if strings.TrimSpace(ac.EnvironmentID) != "" && len(ac.AuthorizedEnvironments) > 0 && !containsTenant(ac.AuthorizedEnvironments, ac.EnvironmentID) {
		return nil, NewError(ErrorCodeCrossScopeBlocked, "Active environment is not authorized for caller", corrID, 403, false)
	}
	if s.store == nil {
		return nil, NewAssetNotFoundError(trimmedToolID, trimmedTenant, corrID)
	}
	tool, err := s.store.Get(ctx, trimmedTenant, trimmedToolID)
	if err != nil {
		return nil, err
	}
	if tool == nil || strings.TrimSpace(tool.TenantID) != trimmedTenant {
		return nil, NewAssetNotFoundError(trimmedToolID, trimmedTenant, corrID)
	}

	// 4. Extract or project input contract and verify consistent tool/contract environment against caller scope.
	contract := projectToolInputContract(tool)
	if !toolMatchesCallerEnvironment(strings.TrimSpace(ac.EnvironmentID), ac.AuthorizedEnvironments, tool, contract) {
		return nil, NewAssetNotFoundError(trimmedToolID, trimmedTenant, corrID)
	}

	// 5. Mask sensitive defaults using normalized functional types (REQ-OBJ-009, REQ-SEC-001)
	for i := range contract.Parameters {
		p := &contract.Parameters[i]
		if NormalizeFunctionalType(string(p.FunctionalType)) == FunctionalTypeSecretRef || p.IsSensitive || looksLikeSensitiveParamName(p.Name) {
			if p.DefaultValue != nil {
				p.DefaultValue = "***"
			}
		}
	}

	return contract, nil
}

func toolMatchesCallerEnvironment(callerEnv string, authorizedEnvs []string, tool *ToolDefinition, contract *ToolInputContract) bool {
	toolEnv := strings.TrimSpace(tool.EnvironmentID)
	contractEnv := strings.TrimSpace(contract.EnvironmentID)
	if isWildcardScopeSelector(callerEnv) || isWildcardScopeSelector(toolEnv) || isWildcardScopeSelector(contractEnv) {
		return false
	}
	// Reject drift between parent ToolDefinition.EnvironmentID and embedded InputContract.EnvironmentID when both are declared.
	if toolEnv != "" && contractEnv != "" && toolEnv != contractEnv {
		return false
	}
	effectiveToolEnv := toolEnv
	if effectiveToolEnv == "" {
		effectiveToolEnv = contractEnv
	}
	ac := AuthContext{
		EnvironmentID:                  strings.TrimSpace(callerEnv),
		AuthorizedEnvironments:         authorizedEnvs,
		ExplicitAuthorizedEnvironments: authorizedEnvs != nil,
	}
	if ValidateEnvironmentContext(ac, "env-match") != nil {
		return false
	}
	return EnvironmentVisibleToCaller(ac, effectiveToolEnv)
}

func projectToolInputContract(tool *ToolDefinition) *ToolInputContract {
	if tool.InputContract != nil {
		contract := tool.InputContract.Clone()
		if strings.TrimSpace(contract.EnvironmentID) == "" {
			contract.EnvironmentID = strings.TrimSpace(tool.EnvironmentID)
		}
		return contract
	}
	contract := &ToolInputContract{
		ToolID:        tool.ID,
		ToolVersion:   tool.Version.SemVer,
		TenantID:      tool.TenantID,
		EnvironmentID: strings.TrimSpace(tool.EnvironmentID),
		Parameters:    make([]InputParameterDefinition, 0, len(tool.Parameters)),
	}
	for _, p := range tool.Parameters {
		contract.Parameters = append(contract.Parameters, InputParameterDefinition{
			Name:           p.Name,
			FunctionalType: NormalizeFunctionalType(p.Type),
			Required:       p.Required,
			Description:    p.Description,
			DefaultValue:   deepCopyValue(p.DefaultValue),
		})
	}
	return contract
}

func resolveActiveSecretRef(param InputParameterDefinition, bindings []InputBinding) (*SecretReference, bool) {
	paramName := strings.TrimSpace(param.Name)
	for _, b := range bindings {
		if strings.TrimSpace(b.ParameterName) == paramName {
			if isBindingEmpty(b) {
				break
			}
			return b.SecretRef, true
		}
	}
	if !param.Required && param.DefaultValue != nil {
		if sec, ok := param.DefaultValue.(*SecretReference); ok {
			return sec, true
		}
		if secVal, ok := param.DefaultValue.(SecretReference); ok {
			return &secVal, true
		}
		return nil, true
	}
	return nil, false
}

func (s *DefaultToolInputService) verifySecretAuthority(
	ctx context.Context,
	contract *ToolInputContract,
	bindings []InputBinding,
	scope CallerScopeContext,
	mode ValidationMode,
	outcome *InputValidationOutcome,
) bool {
	hasSecretParam := false
	allVerified := true
	paramIssues := make(map[string]ValidationState)
	recordIssue := func(paramName, code, msg, severity string, state ValidationState) {
		outcome.Issues = append(outcome.Issues, InputValidationIssue{
			ParameterName: paramName,
			Code:          code,
			Message:       msg,
			Severity:      severity,
			State:         state,
		})
		if severity == "error" {
			allVerified = false
			paramIssues[paramName] = mergeValidationState(paramIssues[paramName], state)
		}
	}

	// Derive contract-scoped effective environment defensively (STD-004-A / STD-004-D).
	effectiveEnv := strings.TrimSpace(scope.EnvironmentID)
	if effectiveEnv == "" {
		effectiveEnv = strings.TrimSpace(contract.EnvironmentID)
	}

	// Detect contract-level and per-parameter deterministic errors so we never send outbound probes
	// to Platform Settings on failed cross-scope/wildcard/literal inputs (oracle prevention).
	contractScopeFailed := false
	failedParams := make(map[string]bool)
	for _, iss := range outcome.Issues {
		if iss.Severity != "" && iss.Severity != "error" {
			continue
		}
		if strings.TrimSpace(iss.ParameterName) == "" && iss.State == ValidationStateCrossScopeBlocked {
			contractScopeFailed = true
		} else if p := strings.TrimSpace(iss.ParameterName); p != "" {
			failedParams[p] = true
		}
	}

	s.mu.RLock()
	authorizer := s.secretAuthorizer
	s.mu.RUnlock()
	if isNilLiteral(authorizer) {
		authorizer = nil
	}

	// Track authoritative environment convergence across all verified secret lookups and reference bindings.
	observedResEnv := effectiveEnv
	if observedResEnv == "" {
		for _, vb := range outcome.ValidatedBindings {
			if vb.FunctionalType == FunctionalTypeEntityRef || vb.FunctionalType == FunctionalTypeQueryAssetRef {
				if env := strings.TrimSpace(vb.EnvironmentID); env != "" && !isWildcardScopeSelector(env) {
					observedResEnv = env
					break
				}
			}
		}
	}
	sawEmptyResEnv := false
	verifiedSecretEnvs := make(map[string]string)
	type verifiedSecretMeta struct {
		envID         string
		secretType    string
		requiredScope string
		version       uint64
		expiresAt     time.Time
	}
	verifiedSecrets := make(map[string]verifiedSecretMeta)

	seen := make(map[string]bool, len(contract.Parameters))
	for _, param := range contract.Parameters {
		pName := strings.TrimSpace(param.Name)
		if pName == "" || seen[pName] {
			continue
		}
		seen[pName] = true
		if NormalizeFunctionalType(string(param.FunctionalType)) != FunctionalTypeSecretRef {
			continue
		}
		sec, active := resolveActiveSecretRef(param, bindings)
		if !active {
			if param.Required {
				hasSecretParam = true
				allVerified = false
			}
			continue
		}
		hasSecretParam = true
		if sec == nil || strings.TrimSpace(sec.RefID) == "" {
			allVerified = false
			continue
		}
		if authorizer == nil {
			if mode == ValidationModeAuthoritative {
				recordIssue(pName, string(ErrorCodeRestrictedInput),
					fmt.Sprintf("Secret reference %q for parameter %q cannot be authoritatively verified: no Platform Settings SecretReferenceAuthorizer is configured (CAP-SET-009)", sec.RefID, pName),
					"error", ValidationStateRestrictedInput)
			} else {
				allVerified = false
				recordIssue(pName, "secret-authority-unverified",
					fmt.Sprintf("Secret reference %q for parameter %q checked structurally in draft-preview mode only; Platform Settings authority not configured", sec.RefID, pName),
					"info", ValidationStateUnvalidated)
			}
			continue
		}
		// Never issue outbound Settings probes for caller-supplied draft previews or inputs that already failed deterministic validation.
		if mode != ValidationModeAuthoritative || contractScopeFailed || failedParams[pName] {
			allVerified = false
			if mode != ValidationModeAuthoritative {
				recordIssue(pName, "secret-authority-unverified",
					fmt.Sprintf("Secret reference %q for parameter %q is not queried against Platform Settings in draft-preview mode", sec.RefID, pName),
					"info", ValidationStateUnvalidated)
			}
			continue
		}

		// Reject any secret reference bound to a tenant other than the active authoritative tenant
		// before issuing an outbound probe so projection TenantID and verified TenantID cannot diverge.
		secTenant := strings.TrimSpace(sec.TenantID)
		if secTenant != "" && secTenant != scope.TenantID {
			recordIssue(pName, string(ErrorCodeCrossScopeBlocked),
				fmt.Sprintf("Secret reference for parameter %q violates authorized tenant or environment scope (cross-scope-blocked)", pName),
				"error", ValidationStateCrossScopeBlocked)
			continue
		}

		secEnv := strings.TrimSpace(sec.EnvironmentID)
		reqEnv := effectiveEnv
		if reqEnv == "" {
			reqEnv = secEnv
		}
		callerEnvAuth := AuthContext{
			EnvironmentID:                  effectiveEnv,
			AuthorizedEnvironments:         scope.AuthorizedEnvironments,
			ExplicitAuthorizedEnvironments: scope.ExplicitAuthorizedEnvironments || scope.AuthorizedEnvironments != nil,
		}
		if hasControlRune(sec.EnvironmentID) || (reqEnv != "" && !EnvironmentVisibleToCaller(callerEnvAuth, reqEnv)) {
			recordIssue(pName, string(ErrorCodeCrossScopeBlocked),
				fmt.Sprintf("Secret reference for parameter %q violates authorized tenant or environment scope (cross-scope-blocked)", pName),
				"error", ValidationStateCrossScopeBlocked)
			continue
		}
		var requiredScope string
		if param.SecretRefPolicy != nil {
			requiredScope = strings.TrimSpace(param.SecretRefPolicy.RequiredScope)
		}
		res, err := authorizer.VerifySecretReference(ctx, SecretReferenceCheckRequest{
			RefID:                          strings.TrimSpace(sec.RefID),
			Owner:                          "Settings",
			SecretType:                     strings.TrimSpace(sec.SecretType),
			RequiredScope:                  requiredScope,
			TenantID:                       scope.TenantID, // Strictly pin outbound lookup to the active validated tenant.
			EnvironmentID:                  reqEnv,
			CallerPrincipalID:              scope.PrincipalID,
			CallerTenantID:                 scope.TenantID,
			CallerEnvironmentID:            effectiveEnv,
			CallerAuthorizedTenants:        cloneStringsPreserveEmpty(scope.AuthorizedTenants),
			CallerAuthorizedEnvironments:   cloneStringsPreserveEmpty(scope.AuthorizedEnvironments),
			ExplicitAuthorizedTenants:      scope.ExplicitAuthorizedTenants || scope.AuthorizedTenants != nil,
			ExplicitAuthorizedEnvironments: scope.ExplicitAuthorizedEnvironments || scope.AuthorizedEnvironments != nil,
		})
		if err != nil {
			recordIssue(pName, string(ErrorCodeRestrictedInput),
				fmt.Sprintf("Platform Settings verification failed for secret reference on parameter %q", pName),
				"error", ValidationStateRestrictedInput)
			continue
		}
		// 1. Normalize unsuccessful existence and authorization denials FIRST into a single uniform diagnostic
		// so empty nonexistent results and metadata-bearing unauthorized results are completely indistinguishable.
		if !res.Exists || !res.Authorized {
			recordIssue(pName, string(ErrorCodeRestrictedInput),
				fmt.Sprintf("Secret reference for parameter %q is unavailable or unauthorized in Platform Settings", pName),
				"error", ValidationStateRestrictedInput)
			continue
		}
		// 2. Validate authoritative tenant and environment for successful lookups with a uniform diagnostic (never echo res.EnvironmentID).
		resTenant := strings.TrimSpace(res.TenantID)
		resEnv := strings.TrimSpace(res.EnvironmentID)
		scopeMismatch := resTenant == "" || isWildcardScopeSelector(resTenant) || resTenant != scope.TenantID || (secTenant != "" && resTenant != secTenant) || isWildcardScopeSelector(resEnv)
		if !scopeMismatch && effectiveEnv != "" && (resEnv == "" || resEnv != effectiveEnv) {
			scopeMismatch = true
		}
		if !scopeMismatch && secEnv != "" && (resEnv == "" || resEnv != secEnv) {
			scopeMismatch = true
		}
		if !scopeMismatch && (hasControlRune(res.EnvironmentID) || (resEnv != "" && !EnvironmentVisibleToCaller(callerEnvAuth, resEnv))) {
			scopeMismatch = true
		}
		if !scopeMismatch && ((resEnv != "" && (sawEmptyResEnv || (observedResEnv != "" && observedResEnv != resEnv))) || (resEnv == "" && observedResEnv != "")) {
			scopeMismatch = true
		}
		if scopeMismatch {
			recordIssue(pName, string(ErrorCodeCrossScopeBlocked),
				fmt.Sprintf("Secret reference for parameter %q violates authorized tenant or environment scope (cross-scope-blocked)", pName),
				"error", ValidationStateCrossScopeBlocked)
			continue
		}
		// Latch verified authoritative environment & non-secret binding metadata only after scope, existence, and authorization succeed (STD-06).
		if resEnv != "" {
			observedResEnv = resEnv
			verifiedSecretEnvs[pName] = resEnv
		} else {
			sawEmptyResEnv = true
		}
		metaSecretType := strings.TrimSpace(res.SecretType)
		if metaSecretType == "" {
			metaSecretType = strings.TrimSpace(sec.SecretType)
		}
		verifiedSecrets[pName] = verifiedSecretMeta{
			envID:         resEnv,
			secretType:    metaSecretType,
			requiredScope: requiredScope,
			version:       res.Version,
			expiresAt:     res.ExpiresAt,
		}
		// 3. Only after scope, existence, and authorization pass, check lifecycle freshness and policy secret type.
		if res.Revoked || res.Expired {
			recordIssue(pName, string(ErrorCodeStaleReference),
				fmt.Sprintf("Secret reference for parameter %q is revoked or expired in Platform Settings", pName),
				"error", ValidationStateRestrictedInput)
		}
		if param.SecretRefPolicy != nil && len(param.SecretRefPolicy.AllowedSecretTypes) > 0 {
			resType := strings.TrimSpace(res.SecretType)
			allowed := false
			for _, t := range param.SecretRefPolicy.AllowedSecretTypes {
				if resType != "" && strings.EqualFold(strings.TrimSpace(t), resType) {
					allowed = true
					break
				}
			}
			if !allowed {
				recordIssue(pName, string(ErrorCodeRestrictedInput),
					fmt.Sprintf("Authoritative secret type for parameter %q is not permitted by policy", pName),
					"error", ValidationStateRestrictedInput)
			}
		}
	}

	for i := range outcome.ValidatedBindings {
		name := strings.TrimSpace(outcome.ValidatedBindings[i].ParameterName)
		if outcome.ValidatedBindings[i].FunctionalType == FunctionalTypeSecretRef {
			if meta, ok := verifiedSecrets[name]; ok {
				if strings.TrimSpace(outcome.ValidatedBindings[i].EnvironmentID) == "" && meta.envID != "" {
					outcome.ValidatedBindings[i].EnvironmentID = meta.envID
				}
				outcome.ValidatedBindings[i].SecretType = meta.secretType
				outcome.ValidatedBindings[i].RequiredScope = meta.requiredScope
				outcome.ValidatedBindings[i].SecretVersion = meta.version
				outcome.ValidatedBindings[i].SecretExpiresAt = meta.expiresAt
			}
		}
	}
	if observedResEnv != "" {
		for i := range outcome.ValidatedBindings {
			name := strings.TrimSpace(outcome.ValidatedBindings[i].ParameterName)
			switch outcome.ValidatedBindings[i].FunctionalType {
			case FunctionalTypeSecretRef:
				if env, ok := verifiedSecretEnvs[name]; ok && strings.TrimSpace(outcome.ValidatedBindings[i].EnvironmentID) == "" {
					outcome.ValidatedBindings[i].EnvironmentID = env
				}
			case FunctionalTypeEntityRef, FunctionalTypeQueryAssetRef:
				vbEnv := strings.TrimSpace(outcome.ValidatedBindings[i].EnvironmentID)
				if vbEnv == "" || vbEnv != observedResEnv {
					recordIssue(name, string(ErrorCodeCrossScopeBlocked),
						fmt.Sprintf("Reference for parameter %q violates authorized tenant or environment scope (cross-scope-blocked)", name),
						"error", ValidationStateCrossScopeBlocked)
				}
			}
		}
	}

	if len(paramIssues) > 0 {
		for i := range outcome.ValidatedBindings {
			name := strings.TrimSpace(outcome.ValidatedBindings[i].ParameterName)
			if st, failed := paramIssues[name]; failed {
				outcome.ValidatedBindings[i].ValidationState = mergeValidationState(outcome.ValidatedBindings[i].ValidationState, st)
			}
		}
	}
	outcome.SecretAuthorityVerified = hasSecretParam && allVerified && !hasErrorValidationIssue(outcome.Issues)
	if hasErrorValidationIssue(outcome.Issues) {
		outcome.Valid = false
		outcome.State = determineOverallOutcomeState(outcome.Issues)
	}
	return hasSecretParam
}

// ValidateInputBindings performs Class 1 deterministic validation.
// Canonical store-backed calls (req.Contract == nil) run in 'authoritative' mode and strictly require
// exact non-empty tool_id and tool_version pinning. Caller-supplied inline contracts (req.Contract != nil)
// run strictly in 'draft-preview' mode and always report InvocationReady=false.
func (s *DefaultToolInputService) ValidateInputBindings(
	ctx context.Context,
	auth *AuthContext,
	req *ValidateInputBindingsRequest,
) (*InputValidationOutcome, error) {
	outcome, _, err := s.validateInputBindingsWithContract(ctx, auth, req)
	return outcome, err
}

func (s *DefaultToolInputService) validateInputBindingsWithContract(
	ctx context.Context,
	auth *AuthContext,
	req *ValidateInputBindingsRequest,
) (*InputValidationOutcome, *ToolInputContract, error) {
	corrID := GenerateCorrelationID()
	if req != nil && req.CorrelationID != "" {
		corrID = req.CorrelationID
	}
	ac := ensureAuth(auth)

	if req == nil {
		return nil, nil, NewInvalidInputError("request", "request payload cannot be nil", corrID)
	}

	tenantRef := strings.TrimSpace(string(req.TenantRef))
	if err := ValidateTenantScope(ac, tenantRef, corrID); err != nil {
		return nil, nil, err
	}

	if !ac.HasPermission(PermStudioLibraryRead) {
		return nil, nil, NewPermissionDeniedError(PermStudioLibraryRead, corrID)
	}

	scope := ScopeFromAuth(&ac)
	reqEnv := strings.TrimSpace(req.EnvironmentID)
	if isWildcardScopeSelector(scope.EnvironmentID) || isWildcardScopeSelector(reqEnv) || hasControlRune(req.EnvironmentID) {
		return nil, nil, NewError(ErrorCodeCrossScopeBlocked, "Wildcard or invalid environment selectors are strictly forbidden", corrID, 403, false)
	}
	if reqEnv != "" && !EnvironmentVisibleToCaller(ac, reqEnv) {
		return nil, nil, NewError(ErrorCodeCrossScopeBlocked,
			fmt.Sprintf("Requested environment %q is not authorized for caller scope", reqEnv),
			corrID, 403, false)
	}
	if scope.EnvironmentID == "" && reqEnv != "" {
		scope.EnvironmentID = reqEnv
	}
	if scope.EnvironmentID != "" && len(scope.AuthorizedEnvironments) > 0 && !containsTenant(scope.AuthorizedEnvironments, scope.EnvironmentID) {
		return nil, nil, NewError(ErrorCodeCrossScopeBlocked,
			fmt.Sprintf("Active environment %q is not authorized for caller", scope.EnvironmentID),
			corrID, 403, false)
	}
	scope.TenantID = tenantRef

	reqToolID := strings.TrimSpace(req.ToolID)
	reqVer := strings.TrimSpace(req.ToolVersion)
	var contract *ToolInputContract
	var authority ContractAuthority
	var mode ValidationMode
	toolReadyForInvocation := false

	if req.Contract == nil {
		authority = ContractAuthorityCanonicalStore
		mode = ValidationModeAuthoritative
		if reqToolID == "" {
			return nil, nil, NewInvalidInputError("tool_id", "tool_id is required for authoritative input validation", corrID)
		}
		if !isPinnedToolVersion(reqVer) {
			return nil, nil, NewInvalidInputError("tool_version", "pinned tool_version is required for authoritative input validation", corrID)
		}
		if s.store == nil {
			return nil, nil, NewAssetNotFoundError(reqToolID, tenantRef, corrID)
		}
		var tool *ToolDefinition
		var err error
		if vs, ok := s.store.(VersionedToolStore); ok {
			tool, err = vs.GetByVersion(ctx, tenantRef, reqToolID, reqVer)
			if err != nil {
				return nil, nil, err
			}
			// Preserve anti-oracle ordering: if exact version is absent, distinguish between
			// "tool exists in caller's authorized scope at a different version" (400 mismatch)
			// vs "tool absent or foreign tenant/env" (uniform 404).
			if tool == nil {
				latest, lErr := s.store.Get(ctx, tenantRef, reqToolID)
				if lErr != nil {
					return nil, nil, lErr
				}
				if latest == nil || strings.TrimSpace(latest.TenantID) != tenantRef {
					return nil, nil, NewAssetNotFoundError(reqToolID, tenantRef, corrID)
				}
				latestContract := projectToolInputContract(latest)
				if !toolMatchesCallerEnvironment(scope.EnvironmentID, scope.AuthorizedEnvironments, latest, latestContract) {
					return nil, nil, NewAssetNotFoundError(reqToolID, tenantRef, corrID)
				}
				return nil, nil, NewInvalidInputError("tool_version", fmt.Sprintf("requested tool_version %q does not match any canonical tool version", reqVer), corrID)
			}
		} else {
			tool, err = s.store.Get(ctx, tenantRef, reqToolID)
			if err != nil {
				return nil, nil, err
			}
		}
		if tool == nil || strings.TrimSpace(tool.TenantID) != tenantRef {
			return nil, nil, NewAssetNotFoundError(reqToolID, tenantRef, corrID)
		}
		contract = projectToolInputContract(tool)
		// Gate cross-environment or env-drifted canonical tools with uniform 404 BEFORE version matching (anti-oracle).
		if !toolMatchesCallerEnvironment(scope.EnvironmentID, scope.AuthorizedEnvironments, tool, contract) {
			return nil, nil, NewAssetNotFoundError(reqToolID, tenantRef, corrID)
		}
		if cTenant := strings.TrimSpace(contract.TenantID); cTenant != "" && cTenant != tenantRef {
			return nil, nil, NewAssetNotFoundError(reqToolID, tenantRef, corrID)
		}
		if strings.TrimSpace(tool.ID) != reqToolID || strings.TrimSpace(contract.ToolID) != reqToolID {
			return nil, nil, NewInvalidInputError("tool_id", fmt.Sprintf("requested tool_id %q does not match canonical tool contract", reqToolID), corrID)
		}
		if strings.TrimSpace(tool.Version.SemVer) != reqVer || strings.TrimSpace(contract.ToolVersion) != reqVer {
			return nil, nil, NewInvalidInputError("tool_version", fmt.Sprintf("requested tool_version %q does not match canonical tool version", reqVer), corrID)
		}
		if scope.EnvironmentID == "" && strings.TrimSpace(contract.EnvironmentID) != "" {
			scope.EnvironmentID = strings.TrimSpace(contract.EnvironmentID)
		}
		toolReadyForInvocation = tool.FunctionalState == ToolStateAvailableReference
	} else {
		if req.RequireAuthoritative {
			return nil, nil, NewInvalidInputError("contract", "authoritative validation cannot use a caller-supplied inline contract; omit contract to validate against the canonical store", corrID)
		}
		authority = ContractAuthorityCallerDraft
		mode = ValidationModeDraftPreview
		contract = req.Contract.Clone()
		if reqToolID != "" {
			if strings.TrimSpace(contract.ToolID) != "" && reqToolID != strings.TrimSpace(contract.ToolID) {
				return nil, nil, NewInvalidInputError("tool_id", fmt.Sprintf("requested tool_id %q does not match contract tool_id %q", req.ToolID, contract.ToolID), corrID)
			}
			if strings.TrimSpace(contract.ToolID) == "" {
				contract.ToolID = reqToolID
			}
		} else if strings.TrimSpace(contract.ToolID) == "" {
			return nil, nil, NewInvalidInputError("tool_id", "tool_id is required for input validation", corrID)
		}
		if reqVer != "" {
			if strings.TrimSpace(contract.ToolVersion) != "" && reqVer != strings.TrimSpace(contract.ToolVersion) {
				return nil, nil, NewInvalidInputError("tool_version", fmt.Sprintf("requested tool_version %q does not match contract tool_version %q", req.ToolVersion, contract.ToolVersion), corrID)
			}
			if strings.TrimSpace(contract.ToolVersion) == "" {
				contract.ToolVersion = reqVer
			}
		} else if strings.TrimSpace(contract.ToolVersion) == "" {
			return nil, nil, NewInvalidInputError("tool_version", "pinned tool_version is required for input validation", corrID)
		}
	}

	outcome := DeterministicValidateInputBindings(contract, req.Bindings, scope, corrID)
	outcome.ContractAuthority = authority
	outcome.ValidationMode = mode
	// Attach server-verified Platform Settings consumer context derived strictly from validated AuthContext ac (SET-06 / P1-1).
	consumerCtx := attachVerifiedStudioConsumerContext(ctx, ac, scope.EnvironmentID)
	hasSecretParam := s.verifySecretAuthority(consumerCtx, contract, req.Bindings, scope, mode, outcome)
	outcome.InvocationReady = outcome.Valid && mode == ValidationModeAuthoritative && toolReadyForInvocation && (!hasSecretParam || outcome.SecretAuthorityVerified)
	return outcome, contract, nil
}

// PrepareCorrectedBindings performs Class 2 reversible draft binding updates.
func (s *DefaultToolInputService) PrepareCorrectedBindings(
	ctx context.Context,
	auth *AuthContext,
	req *PrepareCorrectedBindingsRequest,
) (*PrepareCorrectedBindingsResponse, error) {
	corrID := GenerateCorrelationID()
	if req != nil && req.CorrelationID != "" {
		corrID = req.CorrelationID
	}
	ac := ensureAuth(auth)

	if req == nil {
		return nil, NewInvalidInputError("request", "request payload cannot be nil", corrID)
	}

	tenantRef := strings.TrimSpace(string(req.TenantRef))
	if err := ValidateTenantScope(ac, tenantRef, corrID); err != nil {
		return nil, err
	}
	if err := RequireActiveTenantMutation(ac, tenantRef, corrID); err != nil {
		return nil, err
	}

	if !ac.HasPermission(PermStudioLibraryRead) {
		return nil, NewPermissionDeniedError(PermStudioLibraryRead, corrID)
	}

	// Merge corrections onto base bindings, rejecting blank names and duplicates within either slice.
	bindingMap := make(map[string]InputBinding)
	seenBase := make(map[string]bool, len(req.BaseBindings))
	seenCorr := make(map[string]bool, len(req.Corrections))
	var order []string

	for _, b := range req.BaseBindings {
		name := strings.TrimSpace(b.ParameterName)
		if name == "" {
			return nil, NewInvalidInputError("base_bindings", "binding parameter_name cannot be blank", corrID)
		}
		if seenBase[name] {
			return nil, NewInvalidInputError(name, fmt.Sprintf("duplicate parameter %q in base_bindings", name), corrID)
		}
		seenBase[name] = true
		bindingMap[name] = b.Clone()
		order = append(order, name)
	}

	for _, c := range req.Corrections {
		name := strings.TrimSpace(c.ParameterName)
		if name == "" {
			return nil, NewInvalidInputError("corrections", "correction parameter_name cannot be blank", corrID)
		}
		if seenCorr[name] {
			return nil, NewInvalidInputError(name, fmt.Sprintf("duplicate parameter %q in corrections", name), corrID)
		}
		seenCorr[name] = true
		if _, exists := bindingMap[name]; !exists {
			order = append(order, name)
		}
		bindingMap[name] = c.Clone()
	}

	mergedBindings := make([]InputBinding, 0, len(order))
	for _, name := range order {
		mergedBindings = append(mergedBindings, bindingMap[name])
	}

	// Validate the draft bindings
	vReq := &ValidateInputBindingsRequest{
		TenantRef:     tenantRef,
		EnvironmentID: req.EnvironmentID,
		ToolID:        req.ToolID,
		ToolVersion:   req.ToolVersion,
		Contract:      req.Contract,
		Bindings:      mergedBindings,
		CorrelationID: corrID,
	}

	outcome, resolvedContract, err := s.validateInputBindingsWithContract(ctx, auth, vReq)
	if err != nil {
		return nil, err
	}
	if outcome != nil {
		outcome.InvocationReady = false
	}

	// Sanitize DraftBindings using the exact contract snapshot validated above (no second store.Get / TOCTOU).
	maskedMap := make(map[string]bool)
	if outcome != nil {
		for _, p := range outcome.MaskedParameters {
			maskedMap[p] = true
		}
		for _, vb := range outcome.ValidatedBindings {
			if vb.IsMasked {
				maskedMap[strings.TrimSpace(vb.ParameterName)] = true
			}
		}
	}
	if resolvedContract != nil {
		for _, p := range resolvedContract.Parameters {
			if p.IsSensitive || NormalizeFunctionalType(string(p.FunctionalType)) == FunctionalTypeSecretRef || looksLikeSensitiveParamName(p.Name) {
				maskedMap[strings.TrimSpace(p.Name)] = true
			}
		}
	}

	sanitizedDrafts := make([]InputBinding, len(mergedBindings))
	for i, b := range mergedBindings {
		sanitizedDrafts[i] = sanitizeBindingCopy(b, maskedMap)
	}

	return &PrepareCorrectedBindingsResponse{
		DraftBindings: sanitizedDrafts,
		Outcome:       outcome,
		CorrelationID: corrID,
		IsDraft:       true,
		Reversible:    true,
	}, nil
}

// SuggestInputMapping provides deterministic parameter mapping suggestions with manual fallback.
func (s *DefaultToolInputService) SuggestInputMapping(
	ctx context.Context,
	auth *AuthContext,
	req *SuggestInputMappingRequest,
) (*SuggestInputMappingResponse, error) {
	corrID := GenerateCorrelationID()
	if req != nil && req.CorrelationID != "" {
		corrID = req.CorrelationID
	}
	ac := ensureAuth(auth)

	if req == nil {
		return nil, NewInvalidInputError("request", "request payload cannot be nil", corrID)
	}

	if err := ValidateTenantScope(ac, string(req.TenantRef), corrID); err != nil {
		return nil, err
	}

	if !ac.HasPermission(PermStudioLibraryRead) {
		return nil, NewPermissionDeniedError(PermStudioLibraryRead, corrID)
	}

	trimmedTenant := strings.TrimSpace(string(req.TenantRef))
	trimmedToolID := strings.TrimSpace(req.ToolID)
	var params []InputParameterDefinition
	if req.Contract != nil {
		cTenant := strings.TrimSpace(req.Contract.TenantID)
		if cTenant != "" && cTenant != trimmedTenant {
			return nil, NewError(ErrorCodeCrossScopeBlocked, "Inline contract tenant does not match requested tenant_ref (cross-scope-blocked)", corrID, 403, false)
		}
		if !EnvironmentVisibleToCaller(ac, req.Contract.EnvironmentID) {
			return nil, NewError(ErrorCodeCrossScopeBlocked, "Inline contract environment violates caller authorized scope (cross-scope-blocked)", corrID, 403, false)
		}
		params = req.Contract.Parameters
	} else if trimmedToolID != "" && s.store != nil {
		var tool *ToolDefinition
		var err error
		reqVer := strings.TrimSpace(req.ToolVersion)
		if reqVer != "" {
			if vs, ok := s.store.(VersionedToolStore); ok {
				tool, err = vs.GetByVersion(ctx, trimmedTenant, trimmedToolID, reqVer)
			} else {
				tool, err = s.store.Get(ctx, trimmedTenant, trimmedToolID)
				if err == nil && tool != nil && strings.TrimSpace(tool.Version.SemVer) != reqVer {
					tool = nil
				}
			}
		} else {
			tool, err = s.store.Get(ctx, trimmedTenant, trimmedToolID)
		}
		if err == nil && tool != nil && strings.TrimSpace(tool.TenantID) == trimmedTenant {
			projected := projectToolInputContract(tool)
			cTenant := strings.TrimSpace(projected.TenantID)
			if (cTenant == "" || cTenant == trimmedTenant) && toolMatchesCallerEnvironment(strings.TrimSpace(ac.EnvironmentID), ac.AuthorizedEnvironments, tool, projected) {
				params = projected.Parameters
			}
		}
	}

	var suggestions []SuggestedMapping
	cleanStr := func(s string) string {
		s = strings.ToLower(s)
		s = strings.ReplaceAll(s, "_", "")
		s = strings.ReplaceAll(s, "-", "")
		return s
	}

	for _, p := range params {
		pClean := cleanStr(p.Name)
		for _, f := range req.AvailableFields {
			fClean := cleanStr(f)
			if strings.EqualFold(p.Name, f) {
				suggestions = append(suggestions, SuggestedMapping{
					ParameterName:  p.Name,
					SuggestedField: f,
					FunctionalType: p.FunctionalType,
					Confidence:     1.0,
					Reason:         "Exact name match",
				})
				break
			} else if pClean == fClean {
				suggestions = append(suggestions, SuggestedMapping{
					ParameterName:  p.Name,
					SuggestedField: f,
					FunctionalType: p.FunctionalType,
					Confidence:     0.85,
					Reason:         "Normalized name match",
				})
				break
			}
		}
	}

	return &SuggestInputMappingResponse{
		Suggestions:         suggestions,
		DeterministicMethod: "normalized-name-matching",
		IsDeterministic:     true,
		CorrelationID:       corrID,
	}, nil
}

// -------------------------------------------------------------------------
// REQ-PROD-006: Permanent Execution Blocking (all return 400 execution-blocked)
// -------------------------------------------------------------------------

// Invoke is permanently blocked under REQ-PROD-006.
func (s *DefaultToolInputService) Invoke(ctx context.Context, auth *AuthContext, toolID string, payload any) error {
	return NewExecutionBlockedError("Invoke", GenerateCorrelationID())
}

// Execute is permanently blocked under REQ-PROD-006.
func (s *DefaultToolInputService) Execute(ctx context.Context, auth *AuthContext, toolID string, payload any) error {
	return NewExecutionBlockedError("Execute", GenerateCorrelationID())
}

// Run is permanently blocked under REQ-PROD-006.
func (s *DefaultToolInputService) Run(ctx context.Context, auth *AuthContext, toolID string, payload any) error {
	return NewExecutionBlockedError("Run", GenerateCorrelationID())
}

// Call is permanently blocked under REQ-PROD-006.
func (s *DefaultToolInputService) Call(ctx context.Context, auth *AuthContext, toolID string, payload any) error {
	return NewExecutionBlockedError("Call", GenerateCorrelationID())
}

// Trigger is permanently blocked under REQ-PROD-006.
func (s *DefaultToolInputService) Trigger(ctx context.Context, auth *AuthContext, toolID string, payload any) error {
	return NewExecutionBlockedError("Trigger", GenerateCorrelationID())
}
