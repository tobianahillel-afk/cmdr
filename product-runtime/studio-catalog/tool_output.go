// Package studiocatalog implements the bounded CMDR Studio Tool Output, Result
// and Error Contract conforming to CAP-STD-005, REQ-PROD-002, REQ-PROD-005,
// REQ-PROD-016, REQ-PROD-006, and REQ-OBJ-009.
//
// Tool technical output is NEVER automatically promoted to a Govern Result,
// Investigate Evidence/Finding, or Command Incident. All 5 execution verbs
// remain permanently blocked with 400 execution-blocked.
package studiocatalog

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
)

// Canonical consumer read permissions referenced by E10-STD-005A-OUTPUT manifest.json.
const (
	PermGovernResultRead        = "perm.govern.result.read"
	PermInvestigateArtifactRead = "perm.investigate.artifact.read"

	// TechnicalQualificationUnqualified is the immutable semantic label on every
	// Studio technical output projection and link reference under CAP-STD-005.
	TechnicalQualificationUnqualified = "technical-only-unqualified"
	outputRedactedMarker              = "***"
	outputRestrictedMarker            = "[RESTRICTED]"
	maxOutputRecursionDepth           = 32
)

// Sentinel errors specific to CAP-STD-005.
var (
	ErrMissingCorrelation     = errors.New("missing-correlation-id")
	ErrOutputContractNotFound = errors.New("output-contract-not-found")
	ErrInvalidOutputContract  = errors.New("invalid-output-contract")
	ErrInvalidExecutionState  = errors.New("invalid-execution-state")
	ErrAutoPromotionForbidden = errors.New("auto-promotion-forbidden")
	ErrToolVersionMismatch    = errors.New("tool-version-mismatch")
	ErrOutputDigestMismatch   = errors.New("output-digest-mismatch")
)

// Machine-readable CAP-STD-005 error codes conforming to error-contract.md.
const (
	ErrorCodeMissingCorrelation     ErrorCode = "missing-correlation-id"
	ErrorCodeInvalidOutputContract  ErrorCode = "invalid-output-contract"
	ErrorCodeInvalidExecutionState  ErrorCode = "invalid-execution-state"
	ErrorCodeAutoPromotionForbidden ErrorCode = "auto-promotion-forbidden"
	ErrorCodeToolVersionMismatch    ErrorCode = "tool-version-mismatch"
	ErrorCodeOutputDigestMismatch   ErrorCode = "output-digest-mismatch"
)

// ToolExecutionState represents the 8 deterministic canonical states under CAP-STD-005 §14.
type ToolExecutionState string

const (
	ToolExecStateComplete           ToolExecutionState = "complete"
	ToolExecStatePartial            ToolExecutionState = "partial"
	ToolExecStateWarning            ToolExecutionState = "warning"
	ToolExecStateFailed             ToolExecutionState = "failed"
	ToolExecStateTimeout            ToolExecutionState = "timeout"
	ToolExecStateUnsupported        ToolExecutionState = "unsupported"
	ToolExecStatePermissionBlocked  ToolExecutionState = "permission-blocked"
	ToolExecStateRuntimeUnavailable ToolExecutionState = "runtime-unavailable"
)

// IsValid reports whether s is one of the 8 canonical CAP-STD-005 execution states.
func (s ToolExecutionState) IsValid() bool {
	switch s {
	case ToolExecStateComplete, ToolExecStatePartial, ToolExecStateWarning,
		ToolExecStateFailed, ToolExecStateTimeout, ToolExecStateUnsupported,
		ToolExecStatePermissionBlocked, ToolExecStateRuntimeUnavailable:
		return true
	default:
		return false
	}
}

var (
	inlineSecretKVPattern = regexp.MustCompile(`(?i)\b(password|passphrase|secret|token|api[_-]?key|access[_-]?key|private[_-]?key|authorization)\s*[:=]\s*("[^"]*"|'[^']*'|[^\s,;]+)`)
	inlineBearerPattern   = regexp.MustCompile(`(?i)\bBearer\s+[A-Za-z0-9._~+/=-]{4,}`)
	inlineTokenPattern    = regexp.MustCompile(`\b(?:gh[pousr]_[A-Za-z0-9]{8,}|sk-[A-Za-z0-9]{8,}|AKIA[0-9A-Z]{16}|eyJ[A-Za-z0-9_-]{4,}\.[A-Za-z0-9_-]{4,}\.[A-Za-z0-9_-]{4,})\b`)
	outputDigestPattern   = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
)

// OutputFieldDefinition describes a declared technical output field in a ToolOutputContract.
type OutputFieldDefinition struct {
	Name           string `json:"name"`
	FunctionalType string `json:"functional_type"`
	Description    string `json:"description,omitempty"`
	Required       bool   `json:"required"`
	IsSensitive    bool   `json:"is_sensitive,omitempty"`
	Restricted     bool   `json:"restricted,omitempty"`
}

// ErrorContractDefinition maps a deterministic technical error code to its semantics.
type ErrorContractDefinition struct {
	Code         string             `json:"code"`
	Category     string             `json:"category"`
	Description  string             `json:"description,omitempty"`
	Retryable    bool               `json:"retryable"`
	DefaultState ToolExecutionState `json:"default_state,omitempty"`
}

// ToolOutputContract is the Studio-owned technical output and error contract (CAP-STD-005 §5, §10).
type ToolOutputContract struct {
	ToolID              string                    `json:"tool_id"`
	ToolVersion         string                    `json:"tool_version"`
	TenantID            string                    `json:"tenant_id"`
	EnvironmentID       string                    `json:"environment_id,omitempty"`
	Description         string                    `json:"description,omitempty"`
	Fields              []OutputFieldDefinition   `json:"fields"`
	ErrorCatalog        []ErrorContractDefinition `json:"error_catalog,omitempty"`
	SupportsPartial     bool                      `json:"supports_partial"`
	SupportsArtifacts   bool                      `json:"supports_artifacts"`
	AllowAutoPromotion  bool                      `json:"allow_auto_promotion"`
	AutoPromotionTarget string                    `json:"auto_promotion_target,omitempty"`
}

// Clone returns a deep copy of ToolOutputContract preventing shared slice aliasing.
func (c ToolOutputContract) Clone() ToolOutputContract {
	cp := c
	if c.Fields != nil {
		cp.Fields = make([]OutputFieldDefinition, len(c.Fields))
		copy(cp.Fields, c.Fields)
	}
	if c.ErrorCatalog != nil {
		cp.ErrorCatalog = make([]ErrorContractDefinition, len(c.ErrorCatalog))
		copy(cp.ErrorCatalog, c.ErrorCatalog)
	}
	return cp
}

// OutputArtifactRef is a read-only external artifact reference attached to technical output (CAP-STD-005 §9, §11).
type OutputArtifactRef struct {
	RefID         string `json:"ref_id"`
	Kind          string `json:"kind"`
	TenantID      string `json:"tenant_id"`
	EnvironmentID string `json:"environment_id,omitempty"`
	Owner         string `json:"owner"`
	SHA256        string `json:"sha256,omitempty"`
	Restricted    bool   `json:"restricted,omitempty"`
	ReadOnly      bool   `json:"read_only"`
}

// ToolCallProvenance carries mandatory call attribution and pinned Tool version (CAP-STD-005 §8, §20).
type ToolCallProvenance struct {
	ToolID            string    `json:"tool_id"`
	ToolVersion       string    `json:"tool_version"`
	CallID            string    `json:"call_id"`
	CorrelationID     string    `json:"correlation_id"`
	CallerPrincipalID string    `json:"caller_principal_id"`
	TenantID          string    `json:"tenant_id"`
	EnvironmentID     string    `json:"environment_id,omitempty"`
	RuntimeSource     string    `json:"runtime_source"`
	InputRefs         []string  `json:"input_refs,omitempty"`
	OutputDigest      string    `json:"output_digest"`
	StartedAt         time.Time `json:"started_at"`
	CompletedAt       time.Time `json:"completed_at"`
	FreshnessStatus   string    `json:"freshness_status"`
}

// Clone returns a deep copy of ToolCallProvenance with UTC timestamps.
func (p ToolCallProvenance) Clone() ToolCallProvenance {
	cp := p
	cp.InputRefs = cloneStrings(p.InputRefs)
	if !cp.StartedAt.IsZero() {
		cp.StartedAt = cp.StartedAt.UTC()
	}
	if !cp.CompletedAt.IsZero() {
		cp.CompletedAt = cp.CompletedAt.UTC()
	}
	return cp
}

// TechnicalWarning preserves non-fatal technical caveats alongside partial/warning output.
type TechnicalWarning struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Field   string `json:"field,omitempty"`
	Stale   bool   `json:"stale,omitempty"`
}

// ExecutionError represents deterministic technical failure semantics.
type ExecutionError struct {
	Code           string             `json:"code"`
	Message        string             `json:"message"`
	Category       string             `json:"category,omitempty"`
	State          ToolExecutionState `json:"state"`
	Retryable      bool               `json:"retryable"`
	CatalogMatched bool               `json:"catalog_matched"`
}

// RawTechnicalOutputInput is the runtime-owner technical outcome passed to Studio for projection.
type RawTechnicalOutputInput struct {
	State                ToolExecutionState  `json:"state"`
	StructuredData       map[string]any      `json:"structured_data,omitempty"`
	HumanSummary         string              `json:"human_summary,omitempty"`
	ArtifactRefs         []OutputArtifactRef `json:"artifact_refs,omitempty"`
	Warnings             []TechnicalWarning  `json:"warnings,omitempty"`
	Error                *ExecutionError     `json:"error,omitempty"`
	Provenance           ToolCallProvenance  `json:"provenance"`
	RawSecrets           []string            `json:"-"` // Optional synthetic/envelope secrets guaranteed scrubbed
	ParseFailed          bool                `json:"parse_failed,omitempty"`
	Stale                bool                `json:"stale,omitempty"`
	PartialTruncated     bool                `json:"partial_truncated,omitempty"`
	IncludeRestricted    bool                `json:"include_restricted,omitempty"`
	RequestAutoPromotion bool                `json:"request_auto_promotion,omitempty"`
	ClaimedOutcomeType   string              `json:"claimed_outcome_type,omitempty"`
}

// OutputValidationIssue describes a deterministic validation issue on a contract or output projection.
type OutputValidationIssue struct {
	Field    string `json:"field,omitempty"`
	Code     string `json:"code"`
	Message  string `json:"message"`
	Severity string `json:"severity"` // "error" or "warning"
}

// OutputContractValidationResult reports Class 1 deterministic AI-free contract validation results.
type OutputContractValidationResult struct {
	Valid             bool                    `json:"valid"`
	DeterministicOnly bool                    `json:"deterministic_only"`
	AIIndependent     bool                    `json:"ai_independent"`
	ToolID            string                  `json:"tool_id"`
	ToolVersion       string                  `json:"tool_version"`
	CorrelationID     string                  `json:"correlation_id"`
	Issues            []OutputValidationIssue `json:"issues,omitempty"`
}

// ToolExecutionOutcome is the immutable technical outcome projection emitted under CAP-STD-005.
type ToolExecutionOutcome struct {
	Valid                         bool                    `json:"valid"`
	ToolID                        string                  `json:"tool_id"`
	ToolVersion                   string                  `json:"tool_version"`
	TenantID                      string                  `json:"tenant_id"`
	EnvironmentID                 string                  `json:"environment_id,omitempty"`
	State                         ToolExecutionState      `json:"state"`
	QualificationStatus           string                  `json:"qualification_status"`
	AutoPromoted                  bool                    `json:"auto_promoted"`
	BusinessOutcomeClaimed        bool                    `json:"business_outcome_claimed"`
	ConsumerQualificationRequired bool                    `json:"consumer_qualification_required"`
	DeterministicOnly             bool                    `json:"deterministic_only"`
	AIIndependent                 bool                    `json:"ai_independent"`
	Stale                         bool                    `json:"stale"`
	PartialPreserved              bool                    `json:"partial_preserved"`
	StructuredOutput              map[string]any          `json:"structured_output,omitempty"`
	HumanSummary                  string                  `json:"human_summary,omitempty"`
	ArtifactRefs                  []OutputArtifactRef     `json:"artifact_refs,omitempty"`
	Warnings                      []TechnicalWarning      `json:"warnings,omitempty"`
	Error                         *ExecutionError         `json:"error,omitempty"`
	MaskedFields                  []string                `json:"masked_fields,omitempty"`
	RestrictedFields              []string                `json:"restricted_fields,omitempty"`
	ValidationIssues              []OutputValidationIssue `json:"validation_issues,omitempty"`
	Provenance                    ToolCallProvenance      `json:"provenance"`
	declaredSensitive             map[string]bool
}

func (o ToolExecutionOutcome) sanitizedForEmit() ToolExecutionOutcome {
	cp := o
	cp.QualificationStatus = TechnicalQualificationUnqualified
	cp.AutoPromoted = false
	cp.BusinessOutcomeClaimed = false
	cp.ConsumerQualificationRequired = true
	cp.DeterministicOnly = true
	cp.AIIndependent = true
	cp.HumanSummary = redactOutputText(o.HumanSummary, nil)
	cp.Provenance = o.Provenance.Clone()
	for i, ref := range cp.Provenance.InputRefs {
		cp.Provenance.InputRefs[i] = redactOutputText(ref, nil)
	}
	if o.StructuredOutput != nil {
		sensitive := make(map[string]bool, len(o.MaskedFields)+len(o.declaredSensitive))
		for _, f := range o.MaskedFields {
			sensitive[strings.ToLower(strings.TrimSpace(f))] = true
		}
		for f := range o.declaredSensitive {
			sensitive[f] = true
		}
		sanitized, _, _ := sanitizeOutputMap(o.StructuredOutput, sensitive, nil, false, nil, 0)
		cp.StructuredOutput = sanitized
	}
	if o.ArtifactRefs != nil {
		cp.ArtifactRefs = make([]OutputArtifactRef, len(o.ArtifactRefs))
		for i, a := range o.ArtifactRefs {
			a.ReadOnly = true
			cp.ArtifactRefs[i] = a
		}
	}
	if o.Warnings != nil {
		cp.Warnings = make([]TechnicalWarning, len(o.Warnings))
		for i, w := range o.Warnings {
			w.Message = redactOutputText(w.Message, nil)
			cp.Warnings[i] = w
		}
	}
	if o.Error != nil {
		e := *o.Error
		e.Message = redactOutputText(e.Message, nil)
		cp.Error = &e
	}
	if o.ValidationIssues != nil {
		cp.ValidationIssues = make([]OutputValidationIssue, len(o.ValidationIssues))
		for i, iss := range o.ValidationIssues {
			iss.Message = redactOutputText(iss.Message, nil)
			cp.ValidationIssues[i] = iss
		}
	}
	cp.MaskedFields = cloneStrings(o.MaskedFields)
	cp.RestrictedFields = cloneStrings(o.RestrictedFields)
	return cp
}

// MarshalJSON uses a value receiver to guarantee non-promotion flags and redaction in every serialized form.
func (o ToolExecutionOutcome) MarshalJSON() ([]byte, error) {
	type alias ToolExecutionOutcome
	return json.Marshal(alias(o.sanitizedForEmit()))
}

// String renders a compact safe summary without leaking field payloads or secret content.
func (o ToolExecutionOutcome) String() string {
	s := o.sanitizedForEmit()
	return fmt.Sprintf("ToolExecutionOutcome{tool=%s@%s tenant=%s state=%s valid=%t qualification=%s auto_promoted=false corr=%s}",
		s.ToolID, s.ToolVersion, s.TenantID, s.State, s.Valid, s.QualificationStatus, s.Provenance.CorrelationID)
}

// GoString matches String to avoid leaking raw payloads via %#v formatting.
func (o ToolExecutionOutcome) GoString() string {
	return o.String()
}

// ErrorExplanation is a deterministic AI-free technical error summary (CAP-STD-005 §13, §25 AC-3).
type ErrorExplanation struct {
	ToolID              string             `json:"tool_id"`
	ToolVersion         string             `json:"tool_version"`
	CorrelationID       string             `json:"correlation_id"`
	State               ToolExecutionState `json:"state"`
	ErrorCode           string             `json:"error_code"`
	Category            string             `json:"category"`
	Retryable           bool               `json:"retryable"`
	CatalogMatched      bool               `json:"catalog_matched"`
	Summary             string             `json:"summary"`
	SuggestedNextStep   string             `json:"suggested_next_step"`
	DeterministicOnly   bool               `json:"deterministic_only"`
	AIIndependent       bool               `json:"ai_independent"`
	QualificationStatus string             `json:"qualification_status"`
	AutoPromoted        bool               `json:"auto_promoted"`
}

// MarshalJSON enforces non-promotion fields and text scrubbing for ErrorExplanation.
func (e ErrorExplanation) MarshalJSON() ([]byte, error) {
	type alias ErrorExplanation
	cp := e
	cp.Summary = redactOutputText(e.Summary, nil)
	cp.SuggestedNextStep = redactOutputText(e.SuggestedNextStep, nil)
	cp.DeterministicOnly = true
	cp.AIIndependent = true
	cp.QualificationStatus = TechnicalQualificationUnqualified
	cp.AutoPromoted = false
	return json.Marshal(alias(cp))
}

// String returns a redacted deterministic summary of ErrorExplanation.
func (e ErrorExplanation) String() string {
	return fmt.Sprintf("ErrorExplanation{tool=%s@%s state=%s code=%s retryable=%t corr=%s}",
		e.ToolID, e.ToolVersion, e.State, e.ErrorCode, e.Retryable, e.CorrelationID)
}

// ConsumerOutputLinkRequest prepares a Class 2 read-only reference link without semantic requalification.
type ConsumerOutputLinkRequest struct {
	TenantRef        TenantRef             `json:"tenant_ref"`
	EnvironmentRef   string                `json:"environment_ref,omitempty"`
	TargetProduct    string                `json:"target_product"`
	TargetObjectRef  string                `json:"target_object_ref"`
	Outcome          *ToolExecutionOutcome `json:"outcome"`
	RequalifyAs      string                `json:"requalify_as,omitempty"`
	AutoCreateObject bool                  `json:"auto_create_object,omitempty"`
	CorrelationID    string                `json:"correlation_id,omitempty"`
}

// ConsumerOutputLinkRef is a reversible Class 2 read-only link reference handed to a consuming product.
type ConsumerOutputLinkRef struct {
	LinkID                     string             `json:"link_id"`
	ActionClass                ActionClass        `json:"action_class"`
	ReadOnly                   bool               `json:"read_only"`
	Requalified                bool               `json:"requalified"`
	AutoPromoted               bool               `json:"auto_promoted"`
	QualificationStatus        string             `json:"qualification_status"`
	ConsumerQualificationOwner string             `json:"consumer_qualification_owner"`
	ToolID                     string             `json:"tool_id"`
	ToolVersion                string             `json:"tool_version"`
	CallID                     string             `json:"call_id"`
	CorrelationID              string             `json:"correlation_id"`
	TenantID                   string             `json:"tenant_id"`
	EnvironmentID              string             `json:"environment_id,omitempty"`
	State                      ToolExecutionState `json:"state"`
	OutputDigest               string             `json:"output_digest"`
	TargetProduct              string             `json:"target_product"`
	TargetObjectRef            string             `json:"target_object_ref"`
	CreatedAt                  time.Time          `json:"created_at"`
}

// ToolOutputContractStore persists Studio ToolOutputContract records in-memory with tenant-scoped keys.
type ToolOutputContractStore interface {
	Put(ctx context.Context, contract ToolOutputContract) error
	Get(ctx context.Context, tenantID, toolID string) (*ToolOutputContract, error)
}

type toolOutputStoreKey struct {
	tenantID string
	toolID   string
}

// InMemoryToolOutputContractStore is a thread-safe tenant-isolated contract store.
type InMemoryToolOutputContractStore struct {
	mu        sync.RWMutex
	contracts map[toolOutputStoreKey]ToolOutputContract
}

// NewInMemoryToolOutputContractStore initializes an empty InMemoryToolOutputContractStore.
func NewInMemoryToolOutputContractStore() *InMemoryToolOutputContractStore {
	return &InMemoryToolOutputContractStore{
		contracts: make(map[toolOutputStoreKey]ToolOutputContract),
	}
}

// Put atomically inserts a deep-cloned ToolOutputContract, rejecting blank/wildcard keys or overwriting an existing pinned version.
func (s *InMemoryToolOutputContractStore) Put(_ context.Context, contract ToolOutputContract) error {
	tenantID := strings.TrimSpace(contract.TenantID)
	toolID := strings.TrimSpace(contract.ToolID)
	version := strings.TrimSpace(contract.ToolVersion)
	if tenantID == "" || toolID == "" || version == "" || isWildcardScopeSelector(tenantID) || isWildcardScopeSelector(toolID) {
		return ErrInvalidOutputContract
	}
	cp := contract.Clone()
	cp.TenantID = tenantID
	cp.ToolID = toolID
	cp.ToolVersion = version
	cp.EnvironmentID = strings.TrimSpace(cp.EnvironmentID)

	key := toolOutputStoreKey{tenantID: tenantID, toolID: toolID}
	s.mu.Lock()
	defer s.mu.Unlock()
	if existing, exists := s.contracts[key]; exists && existing.ToolVersion == version {
		return ErrImmutableAssetMutation
	}
	s.contracts[key] = cp
	return nil
}

// Get returns a deep copy strictly matched to (tenantID, toolID).
func (s *InMemoryToolOutputContractStore) Get(_ context.Context, tenantID, toolID string) (*ToolOutputContract, error) {
	t := strings.TrimSpace(tenantID)
	id := strings.TrimSpace(toolID)
	if t == "" || id == "" {
		return nil, ErrOutputContractNotFound
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	c, ok := s.contracts[toolOutputStoreKey{tenantID: t, toolID: id}]
	if !ok || c.TenantID != t || c.ToolID != id {
		return nil, ErrOutputContractNotFound
	}
	cp := c.Clone()
	return &cp, nil
}

// DefaultToolOutputService exposes bounded CAP-STD-005 operations without executing any Tool.
type DefaultToolOutputService struct {
	contracts ToolOutputContractStore
	tools     ToolStore
	now       func() time.Time
}

// NewDefaultToolOutputService constructs a DefaultToolOutputService backed by optional ToolStore cross-checking.
func NewDefaultToolOutputService(contracts ToolOutputContractStore, tools ToolStore) *DefaultToolOutputService {
	if isNilLiteral(contracts) {
		contracts = nil
	}
	if isNilLiteral(tools) {
		tools = nil
	}
	return &DefaultToolOutputService{contracts: contracts, tools: tools, now: time.Now}
}

// DeterministicValidateToolOutputContract validates contract integrity purely deterministically without AI.
func DeterministicValidateToolOutputContract(contract *ToolOutputContract, correlationID string) OutputContractValidationResult {
	corr := strings.TrimSpace(correlationID)
	if corr == "" {
		corr = GenerateCorrelationID()
	}
	res := OutputContractValidationResult{
		DeterministicOnly: true,
		AIIndependent:     true,
		CorrelationID:     corr,
	}
	addErr := func(field string, code ErrorCode, msg string) {
		res.Issues = append(res.Issues, OutputValidationIssue{
			Field: field, Code: string(code), Message: msg, Severity: "error",
		})
	}
	if contract == nil {
		addErr("contract", ErrorCodeInvalidOutputContract, "Tool output contract is required")
		return res
	}
	toolID := strings.TrimSpace(contract.ToolID)
	toolVersion := strings.TrimSpace(contract.ToolVersion)
	tenantID := strings.TrimSpace(contract.TenantID)
	envID := strings.TrimSpace(contract.EnvironmentID)
	res.ToolID = toolID
	res.ToolVersion = toolVersion

	if toolID == "" || hasControlRune(toolID) || isWildcardScopeSelector(toolID) {
		addErr("tool_id", ErrorCodeInvalidOutputContract, "Contract requires a valid non-wildcard tool_id")
	}
	if toolVersion == "" || hasControlRune(toolVersion) {
		addErr("tool_version", ErrorCodeInvalidOutputContract, "Contract requires an exact pinned tool_version")
	}
	if tenantID == "" || hasControlRune(tenantID) || isWildcardScopeSelector(tenantID) {
		addErr("tenant_id", ErrorCodeCrossScopeBlocked, "Contract requires a valid non-wildcard tenant_id")
	}
	if envID != "" && (hasControlRune(envID) || isWildcardScopeSelector(envID)) {
		addErr("environment_id", ErrorCodeCrossScopeBlocked, "Contract environment_id must not be a wildcard or contain control characters")
	}
	if contract.AllowAutoPromotion || strings.TrimSpace(contract.AutoPromotionTarget) != "" {
		addErr("auto_promotion", ErrorCodeAutoPromotionForbidden, "Tool output contracts cannot enable automatic promotion to Govern Result, Investigate Evidence/Finding, or Command Incident (CAP-STD-005)")
	}

	seenFields := make(map[string]bool, len(contract.Fields))
	for _, f := range contract.Fields {
		name := strings.TrimSpace(f.Name)
		if name == "" || hasControlRune(name) {
			addErr("fields", ErrorCodeInvalidOutputContract, "Output field name must be non-empty and free of control characters")
			continue
		}
		lower := strings.ToLower(name)
		if seenFields[lower] {
			addErr(name, ErrorCodeInvalidOutputContract, fmt.Sprintf("Duplicate output field %q in contract", name))
			continue
		}
		seenFields[lower] = true
		if strings.TrimSpace(f.FunctionalType) == "" {
			addErr(name, ErrorCodeInvalidOutputContract, fmt.Sprintf("Output field %q requires a functional_type", name))
		}
		if isForbiddenPromotionKey(name) {
			addErr(name, ErrorCodeAutoPromotionForbidden, fmt.Sprintf("Output field %q cannot declare automatic business-outcome promotion (CAP-STD-005)", name))
		}
	}

	seenErrs := make(map[string]bool, len(contract.ErrorCatalog))
	for _, ec := range contract.ErrorCatalog {
		code := strings.TrimSpace(ec.Code)
		if code == "" || hasControlRune(code) {
			addErr("error_catalog", ErrorCodeInvalidOutputContract, "Error catalog entries require a non-empty code")
			continue
		}
		if seenErrs[code] {
			addErr(code, ErrorCodeInvalidOutputContract, fmt.Sprintf("Duplicate error catalog code %q", code))
			continue
		}
		seenErrs[code] = true
		if ec.DefaultState != "" && !ec.DefaultState.IsValid() {
			addErr(code, ErrorCodeInvalidExecutionState, fmt.Sprintf("Error catalog entry %q specifies invalid execution state %q", code, ec.DefaultState))
		}
	}

	res.Valid = len(res.Issues) == 0
	return res
}

// RegisterOutputContract stores a validated ToolOutputContract under strict tenant, environment, and manage permissions (Class 2).
func (s *DefaultToolOutputService) RegisterOutputContract(ctx context.Context, auth *AuthContext, contract ToolOutputContract, correlationID string) (*ToolOutputContract, *ErrorEnvelope) {
	corr := ensureOutputCorrID(correlationID)
	ac, tenantID, envErr := authorizeOutputCaller(auth, contract.TenantID, corr, true)
	if envErr != nil {
		return nil, envErr
	}
	if s.contracts == nil {
		return nil, NewError(ErrorCodeInvalidOutputContract, "Output contract store is not configured", corr, 500, false)
	}
	if !contractMatchesCallerEnv(ac, strings.TrimSpace(contract.EnvironmentID)) {
		return nil, NewError(ErrorCodeCrossScopeBlocked, "Contract environment violates caller authorized scope (cross-scope-blocked)", corr, 403, false)
	}
	val := DeterministicValidateToolOutputContract(&contract, corr)
	if !val.Valid {
		return nil, NewError(ErrorCode(val.Issues[0].Code), val.Issues[0].Message, corr, 400, false)
	}
	if s.tools != nil {
		tool, err := s.tools.Get(ctx, tenantID, strings.TrimSpace(contract.ToolID))
		if err != nil || tool == nil || strings.TrimSpace(tool.TenantID) != tenantID ||
			!contractMatchesCallerEnv(ac, strings.TrimSpace(tool.EnvironmentID)) {
			return nil, NewAssetNotFoundError(strings.TrimSpace(contract.ToolID), tenantID, corr)
		}
		toolEnv := strings.TrimSpace(tool.EnvironmentID)
		cEnv := strings.TrimSpace(contract.EnvironmentID)
		if toolEnv != "" && cEnv != toolEnv {
			return nil, NewError(ErrorCodeCrossScopeBlocked, "Contract environment does not match canonical Tool environment", corr, 400, false)
		}
		if strings.TrimSpace(tool.Version.SemVer) != strings.TrimSpace(contract.ToolVersion) {
			return nil, NewError(ErrorCodeToolVersionMismatch, "Contract tool_version must match the canonical pinned Tool version", corr, 400, false)
		}
	}
	if err := s.contracts.Put(ctx, contract); err != nil {
		if errors.Is(err, ErrImmutableAssetMutation) {
			return nil, NewError(ErrorCodeImmutableAssetMutation, "Output contract version is already registered and immutable", corr, 409, false)
		}
		return nil, NewError(ErrorCodeInvalidOutputContract, "Failed to register tool output contract", corr, 400, false)
	}
	stored, err := s.contracts.Get(ctx, tenantID, strings.TrimSpace(contract.ToolID))
	if err != nil {
		return nil, NewAssetNotFoundError(strings.TrimSpace(contract.ToolID), tenantID, corr)
	}
	return stored, nil
}

// InspectToolOutputContract returns a deep copy of the canonical ToolOutputContract with uniform 404 anti-oracle protection (Class 0).
func (s *DefaultToolOutputService) InspectToolOutputContract(ctx context.Context, auth *AuthContext, tenantRef TenantRef, toolID, correlationID string) (*ToolOutputContract, *ErrorEnvelope) {
	corr := ensureOutputCorrID(correlationID)
	ac, tenantID, envErr := authorizeOutputCaller(auth, string(tenantRef), corr, false)
	if envErr != nil {
		return nil, envErr
	}
	id := strings.TrimSpace(toolID)
	if s.contracts == nil || id == "" {
		return nil, NewAssetNotFoundError(id, tenantID, corr)
	}
	contract, err := s.contracts.Get(ctx, tenantID, id)
	if err != nil || contract == nil || strings.TrimSpace(contract.TenantID) != tenantID ||
		!contractMatchesCallerEnv(ac, strings.TrimSpace(contract.EnvironmentID)) {
		return nil, NewAssetNotFoundError(id, tenantID, corr)
	}
	if s.tools != nil {
		tool, tErr := s.tools.Get(ctx, tenantID, id)
		if tErr != nil || tool == nil || strings.TrimSpace(tool.TenantID) != tenantID ||
			strings.TrimSpace(tool.Version.SemVer) != strings.TrimSpace(contract.ToolVersion) ||
			!contractMatchesCallerEnv(ac, strings.TrimSpace(tool.EnvironmentID)) {
			return nil, NewAssetNotFoundError(id, tenantID, corr)
		}
	}
	return contract, nil
}

// ValidateToolOutputContract performs authorized Class 1 deterministic contract validation without AI.
func (s *DefaultToolOutputService) ValidateToolOutputContract(_ context.Context, auth *AuthContext, tenantRef TenantRef, contract *ToolOutputContract, correlationID string) (*OutputContractValidationResult, *ErrorEnvelope) {
	corr := ensureOutputCorrID(correlationID)
	ac, tenantID, envErr := authorizeOutputCaller(auth, string(tenantRef), corr, false)
	if envErr != nil {
		return nil, envErr
	}
	res := DeterministicValidateToolOutputContract(contract, corr)
	if contract != nil {
		cTenant := strings.TrimSpace(contract.TenantID)
		if cTenant != "" && cTenant != tenantID {
			res.Valid = false
			res.Issues = append(res.Issues, OutputValidationIssue{
				Field: "tenant_id", Code: string(ErrorCodeCrossScopeBlocked),
				Message: "Contract tenant_id does not match active caller tenant (cross-scope-blocked)", Severity: "error",
			})
		}
		if !contractMatchesCallerEnv(ac, strings.TrimSpace(contract.EnvironmentID)) {
			res.Valid = false
			res.Issues = append(res.Issues, OutputValidationIssue{
				Field: "environment_id", Code: string(ErrorCodeCrossScopeBlocked),
				Message: "Contract environment_id violates caller authorized environment scope (cross-scope-blocked)", Severity: "error",
			})
		}
	}
	return &res, nil
}

// EvaluateTechnicalOutcome derives a sanitized, attributed, non-promoted ToolExecutionOutcome (Class 1, deterministic, AI-free).
func (s *DefaultToolOutputService) EvaluateTechnicalOutcome(
	ctx context.Context,
	auth *AuthContext,
	tenantRef TenantRef,
	toolID string,
	raw RawTechnicalOutputInput,
	inlineContract *ToolOutputContract,
) (*ToolExecutionOutcome, *ErrorEnvelope) {
	corr := strings.TrimSpace(raw.Provenance.CorrelationID)
	if corr == "" || hasControlRune(corr) {
		return nil, NewError(ErrorCodeMissingCorrelation, "Tool call provenance correlation_id is mandatory; unattributed technical output cannot be projected (CAP-STD-005 §8)", GenerateCorrelationID(), 400, false)
	}
	ac, tenantID, envErr := authorizeOutputCaller(auth, string(tenantRef), corr, false)
	if envErr != nil {
		return nil, envErr
	}
	if raw.RequestAutoPromotion || isForbiddenPromotionClaim(raw.ClaimedOutcomeType) {
		return nil, NewError(ErrorCodeAutoPromotionForbidden, "Technical tool output cannot be automatically promoted to Govern Result, Investigate Evidence/Finding, or Command Incident (CAP-STD-005 §4, §25)", corr, 400, false)
	}
	if !raw.State.IsValid() {
		return nil, NewError(ErrorCodeInvalidExecutionState, fmt.Sprintf("Unsupported execution state %q; must be one of the 8 canonical CAP-STD-005 states", raw.State), corr, 400, false)
	}

	var contract *ToolOutputContract
	if inlineContract != nil {
		cp := inlineContract.Clone()
		if id := strings.TrimSpace(toolID); id != "" && id != strings.TrimSpace(cp.ToolID) {
			return nil, NewError(ErrorCodeInvalidOutputContract, "Inline contract tool_id does not match requested tool_id", corr, 400, false)
		}
		contract = &cp
	} else {
		inspected, iErr := s.InspectToolOutputContract(ctx, auth, tenantRef, toolID, corr)
		if iErr != nil {
			return nil, iErr
		}
		contract = inspected
	}
	cVal := DeterministicValidateToolOutputContract(contract, corr)
	if !cVal.Valid {
		return nil, NewError(ErrorCode(cVal.Issues[0].Code), cVal.Issues[0].Message, corr, 400, false)
	}
	if strings.TrimSpace(contract.TenantID) != tenantID || !contractMatchesCallerEnv(ac, strings.TrimSpace(contract.EnvironmentID)) {
		return nil, NewError(ErrorCodeCrossScopeBlocked, "Output contract violates active caller tenant or environment scope (cross-scope-blocked)", corr, 403, false)
	}

	effectiveEnv, prov, pErr := validateAndNormalizeProvenance(ac, tenantID, contract, raw.Provenance, raw.RawSecrets, corr)
	if pErr != nil {
		return nil, pErr
	}
	if hasForbiddenPromotionKey(raw.StructuredData, 0) {
		return nil, NewError(ErrorCodeAutoPromotionForbidden, "Technical output payload contains a forbidden automatic promotion directive (CAP-STD-005 §4, §25)", corr, 400, false)
	}

	computedDigest, dErr := computeCanonicalOutputDigest(raw.State, raw.StructuredData, raw.HumanSummary, raw.ArtifactRefs, raw.Warnings, raw.Error)
	if dErr != nil {
		return nil, NewError(ErrorCodeInvalidInput, "Failed to compute canonical digest for technical output", corr, 400, false)
	}
	if prov.OutputDigest == "" {
		prov.OutputDigest = computedDigest
	} else if !outputDigestPattern.MatchString(prov.OutputDigest) || prov.OutputDigest != computedDigest {
		return nil, NewError(ErrorCodeOutputDigestMismatch, "Provenance output_digest does not match canonical technical output digest", corr, 400, false)
	}

	sensitiveFields := make(map[string]bool)
	restrictedFields := make(map[string]bool)
	for _, f := range contract.Fields {
		lowerName := strings.ToLower(strings.TrimSpace(f.Name))
		if f.IsSensitive || looksLikeSensitiveParamName(lowerName) {
			sensitiveFields[lowerName] = true
		}
		if f.Restricted {
			restrictedFields[lowerName] = true
		}
	}
	canReadRestricted := raw.IncludeRestricted && ac.HasPermission(PermCmdrStudioVersionRead)
	sanitizedMap, maskedSet, restrictedSet := sanitizeOutputMap(raw.StructuredData, sensitiveFields, restrictedFields, canReadRestricted, raw.RawSecrets, 0)

	artifacts, resolvedArtEnv, aErr := sanitizeArtifactRefs(raw.ArtifactRefs, tenantID, effectiveEnv, ac.AuthorizedEnvironments, contract.SupportsArtifacts, canReadRestricted, corr)
	if aErr != nil {
		return nil, aErr
	}
	if effectiveEnv == "" && resolvedArtEnv != "" {
		effectiveEnv = resolvedArtEnv
		prov.EnvironmentID = resolvedArtEnv
	}

	warnings := make([]TechnicalWarning, 0, len(raw.Warnings))
	stale := raw.Stale || prov.FreshnessStatus == "stale"
	for _, w := range raw.Warnings {
		if w.Stale {
			stale = true
		}
		warnings = append(warnings, TechnicalWarning{
			Code:    strings.TrimSpace(w.Code),
			Message: redactOutputText(w.Message, raw.RawSecrets),
			Field:   strings.TrimSpace(w.Field),
			Stale:   w.Stale,
		})
	}
	if stale {
		prov.FreshnessStatus = "stale"
		warnings = append(warnings, TechnicalWarning{
			Code:    "technical-output-stale",
			Message: "Technical output is marked stale and must not be treated as fresh operational truth",
			Stale:   true,
		})
	}

	catalogByCode := make(map[string]ErrorContractDefinition, len(contract.ErrorCatalog))
	for _, ec := range contract.ErrorCatalog {
		catalogByCode[strings.TrimSpace(ec.Code)] = ec
	}
	var projErr *ExecutionError
	if raw.Error != nil {
		code := strings.TrimSpace(raw.Error.Code)
		eCopy := ExecutionError{
			Code:      code,
			Message:   redactOutputText(raw.Error.Message, raw.RawSecrets),
			Category:  strings.TrimSpace(raw.Error.Category),
			State:     raw.Error.State,
			Retryable: raw.Error.Retryable,
		}
		if !eCopy.State.IsValid() {
			eCopy.State = raw.State
		}
		if cat, ok := catalogByCode[code]; ok {
			eCopy.CatalogMatched = true
			if eCopy.Category == "" {
				eCopy.Category = strings.TrimSpace(cat.Category)
			}
			eCopy.Retryable = cat.Retryable
			if raw.Error.State == "" && cat.DefaultState.IsValid() {
				eCopy.State = cat.DefaultState
			}
		}
		projErr = &eCopy
	}

	var issues []OutputValidationIssue
	if raw.ParseFailed {
		issues = append(issues, OutputValidationIssue{
			Code: "output-parse-failed", Message: "Runtime technical output failed deterministic structural parsing", Severity: "error",
		})
	}
	missingRequired := false
	for _, f := range contract.Fields {
		if !f.Required {
			continue
		}
		name := strings.TrimSpace(f.Name)
		val, ok := raw.StructuredData[name]
		if !ok || val == nil {
			missingRequired = true
			sev := "warning"
			if raw.State == ToolExecStateComplete {
				sev = "error"
			}
			issues = append(issues, OutputValidationIssue{
				Field: name, Code: "missing-required-output-field",
				Message: fmt.Sprintf("Required technical output field %q is absent", name), Severity: sev,
			})
		}
	}

	// Never upgrade partial/warning/failure states to complete; only downgrade complete when caveats exist.
	finalState := raw.State
	if finalState == ToolExecStateComplete {
		switch {
		case raw.ParseFailed || projErr != nil:
			finalState = ToolExecStateFailed
		case raw.PartialTruncated || missingRequired:
			finalState = ToolExecStatePartial
			warnings = append(warnings, TechnicalWarning{
				Code:    "downgraded-to-partial",
				Message: "Technical output downgraded from complete to partial due to truncation or missing required fields",
			})
		case len(warnings) > 0:
			finalState = ToolExecStateWarning
		}
	}
	if finalState == ToolExecStatePartial && !contract.SupportsPartial {
		issues = append(issues, OutputValidationIssue{
			Code: "undeclared-partial-output", Message: "Runtime emitted partial output though contract.supports_partial is false; partial payload preserved explicitly", Severity: "warning",
		})
	}
	hasErrIssue := false
	for _, iss := range issues {
		if iss.Severity == "error" {
			hasErrIssue = true
			break
		}
	}
	partialPreserved := (finalState == ToolExecStatePartial || finalState == ToolExecStateWarning) &&
		(len(sanitizedMap) > 0 || strings.TrimSpace(raw.HumanSummary) != "" || len(artifacts) > 0)

	return &ToolExecutionOutcome{
		Valid:                         !hasErrIssue,
		ToolID:                        strings.TrimSpace(contract.ToolID),
		ToolVersion:                   strings.TrimSpace(contract.ToolVersion),
		TenantID:                      tenantID,
		EnvironmentID:                 effectiveEnv,
		State:                         finalState,
		QualificationStatus:           TechnicalQualificationUnqualified,
		AutoPromoted:                  false,
		BusinessOutcomeClaimed:        false,
		ConsumerQualificationRequired: true,
		DeterministicOnly:             true,
		AIIndependent:                 true,
		Stale:                         stale,
		PartialPreserved:              partialPreserved,
		StructuredOutput:              sanitizedMap,
		HumanSummary:                  redactOutputText(raw.HumanSummary, raw.RawSecrets),
		ArtifactRefs:                  artifacts,
		Warnings:                      warnings,
		Error:                         projErr,
		MaskedFields:                  sortedKeys(maskedSet),
		RestrictedFields:              sortedKeys(restrictedSet),
		ValidationIssues:              issues,
		Provenance:                    prov,
		declaredSensitive:             sensitiveFields,
	}, nil
}

// ExplainToolError yields a deterministic, AI-free explanation of a technical outcome state/error without secret echoes (Class 1).
func (s *DefaultToolOutputService) ExplainToolError(_ context.Context, auth *AuthContext, tenantRef TenantRef, outcome *ToolExecutionOutcome, contract *ToolOutputContract) (*ErrorExplanation, *ErrorEnvelope) {
	corr := GenerateCorrelationID()
	if outcome != nil && strings.TrimSpace(outcome.Provenance.CorrelationID) != "" {
		corr = strings.TrimSpace(outcome.Provenance.CorrelationID)
	}
	ac, tenantID, envErr := authorizeOutputCaller(auth, string(tenantRef), corr, false)
	if envErr != nil {
		return nil, envErr
	}
	if outcome == nil || strings.TrimSpace(outcome.Provenance.CorrelationID) == "" {
		return nil, NewError(ErrorCodeMissingCorrelation, "Attributed ToolExecutionOutcome with correlation_id is required", corr, 400, false)
	}
	if strings.TrimSpace(outcome.TenantID) != tenantID || !contractMatchesCallerEnv(ac, strings.TrimSpace(outcome.EnvironmentID)) {
		return nil, NewError(ErrorCodeCrossScopeBlocked, "Outcome violates caller tenant or environment scope (cross-scope-blocked)", corr, 403, false)
	}
	if !outcome.State.IsValid() {
		return nil, NewError(ErrorCodeInvalidExecutionState, "Outcome carries an invalid execution state", corr, 400, false)
	}

	exp := &ErrorExplanation{
		ToolID:              outcome.ToolID,
		ToolVersion:         outcome.ToolVersion,
		CorrelationID:       corr,
		State:               outcome.State,
		ErrorCode:           string(outcome.State),
		Category:            defaultCategoryForState(outcome.State),
		Retryable:           outcome.State == ToolExecStateTimeout || outcome.State == ToolExecStateRuntimeUnavailable,
		SuggestedNextStep:   defaultNextStepForState(outcome.State),
		DeterministicOnly:   true,
		AIIndependent:       true,
		QualificationStatus: TechnicalQualificationUnqualified,
		AutoPromoted:        false,
	}
	if outcome.Error != nil {
		code := strings.TrimSpace(outcome.Error.Code)
		if code != "" {
			exp.ErrorCode = code
		}
		if cat := strings.TrimSpace(outcome.Error.Category); cat != "" {
			exp.Category = cat
		}
		exp.Retryable = outcome.Error.Retryable
		exp.CatalogMatched = outcome.Error.CatalogMatched
		exp.Summary = redactOutputText(outcome.Error.Message, nil)
		if contract != nil && strings.TrimSpace(contract.TenantID) == tenantID && contractMatchesCallerEnv(ac, strings.TrimSpace(contract.EnvironmentID)) {
			for _, ec := range contract.ErrorCatalog {
				if strings.TrimSpace(ec.Code) == code {
					exp.CatalogMatched = true
					exp.Retryable = ec.Retryable
					if strings.TrimSpace(ec.Category) != "" {
						exp.Category = strings.TrimSpace(ec.Category)
					}
					if exp.Summary == "" {
						exp.Summary = redactOutputText(ec.Description, nil)
					}
					break
				}
			}
		}
	}
	if exp.Summary == "" {
		exp.Summary = fmt.Sprintf("Tool %s@%s ended in deterministic technical state %q (technical-only, not a qualified business outcome)", outcome.ToolID, outcome.ToolVersion, outcome.State)
	}
	return exp, nil
}

// PrepareConsumerOutputLink emits a Class 2 reversible read-only link reference to a consuming product without requalification (CAP-STD-005 §12, §17).
func (s *DefaultToolOutputService) PrepareConsumerOutputLink(_ context.Context, auth *AuthContext, req ConsumerOutputLinkRequest) (*ConsumerOutputLinkRef, *ErrorEnvelope) {
	corr := strings.TrimSpace(req.CorrelationID)
	if corr == "" && req.Outcome != nil {
		corr = strings.TrimSpace(req.Outcome.Provenance.CorrelationID)
	}
	if corr == "" || hasControlRune(corr) {
		return nil, NewError(ErrorCodeMissingCorrelation, "correlation_id is required to prepare a consumer output link", GenerateCorrelationID(), 400, false)
	}
	ac, tenantID, envErr := authorizeOutputCaller(auth, string(req.TenantRef), corr, false)
	if envErr != nil {
		return nil, envErr
	}
	if req.AutoCreateObject || strings.TrimSpace(req.RequalifyAs) != "" {
		return nil, NewError(ErrorCodeAutoPromotionForbidden, "Consumer output links are strictly read-only references and cannot requalify or auto-create business objects (CAP-STD-005 §12)", corr, 400, false)
	}
	if req.Outcome == nil || !req.Outcome.State.IsValid() ||
		strings.TrimSpace(req.Outcome.ToolID) == "" || strings.TrimSpace(req.Outcome.ToolVersion) == "" ||
		strings.TrimSpace(req.Outcome.Provenance.ToolID) != strings.TrimSpace(req.Outcome.ToolID) ||
		strings.TrimSpace(req.Outcome.Provenance.ToolVersion) != strings.TrimSpace(req.Outcome.ToolVersion) ||
		strings.TrimSpace(req.Outcome.Provenance.CallID) == "" ||
		!outputDigestPattern.MatchString(strings.TrimSpace(req.Outcome.Provenance.OutputDigest)) {
		return nil, NewError(ErrorCodeInvalidInput, "Attributed ToolExecutionOutcome with pinned tool/version, call_id, valid state, and sha256 output_digest is required", corr, 400, false)
	}
	if strings.TrimSpace(req.Outcome.TenantID) != tenantID || strings.TrimSpace(req.Outcome.Provenance.TenantID) != tenantID {
		return nil, NewError(ErrorCodeCrossScopeBlocked, "Cannot link technical output across tenants (cross-scope-blocked)", corr, 403, false)
	}
	targetEnv := strings.TrimSpace(req.EnvironmentRef)
	outEnv := strings.TrimSpace(req.Outcome.EnvironmentID)
	provEnv := strings.TrimSpace(req.Outcome.Provenance.EnvironmentID)
	if isWildcardScopeSelector(targetEnv) || provEnv != outEnv || !contractMatchesCallerEnv(ac, targetEnv) || !contractMatchesCallerEnv(ac, outEnv) ||
		(outEnv != "" && targetEnv != "" && outEnv != targetEnv) ||
		(outEnv != "" && targetEnv == "" && strings.TrimSpace(ac.EnvironmentID) != outEnv) ||
		(targetEnv != "" && outEnv == "") {
		return nil, NewError(ErrorCodeCrossScopeBlocked, "Cannot link technical output across environments (cross-scope-blocked)", corr, 403, false)
	}
	effectiveEnv := outEnv
	if effectiveEnv == "" {
		effectiveEnv = targetEnv
	}

	product := strings.ToLower(strings.TrimSpace(req.TargetProduct))
	owner, reqPerm, ok := consumerProductContract(product)
	if !ok {
		return nil, NewError(ErrorCodeInvalidInput, fmt.Sprintf("Unsupported consuming product %q", req.TargetProduct), corr, 400, false)
	}
	if reqPerm != "" && !ac.HasPermission(reqPerm) {
		return nil, NewPermissionDeniedError(reqPerm, corr)
	}
	targetObj := strings.TrimSpace(req.TargetObjectRef)
	if targetObj == "" || hasControlRune(targetObj) || isWildcardScopeSelector(targetObj) {
		return nil, NewError(ErrorCodeInvalidInput, "target_object_ref must be a non-empty non-wildcard identifier", corr, 400, false)
	}
	sum := sha256.Sum256([]byte(strings.Join([]string{tenantID, effectiveEnv, req.Outcome.ToolID, req.Outcome.ToolVersion, req.Outcome.Provenance.CallID, product, targetObj, req.Outcome.Provenance.OutputDigest}, "\x00")))
	return &ConsumerOutputLinkRef{
		LinkID:                     "outlink-" + hex.EncodeToString(sum[:12]),
		ActionClass:                ActionClass2Preparation,
		ReadOnly:                   true,
		Requalified:                false,
		AutoPromoted:               false,
		QualificationStatus:        TechnicalQualificationUnqualified,
		ConsumerQualificationOwner: owner,
		ToolID:                     req.Outcome.ToolID,
		ToolVersion:                req.Outcome.ToolVersion,
		CallID:                     req.Outcome.Provenance.CallID,
		CorrelationID:              corr,
		TenantID:                   tenantID,
		EnvironmentID:              effectiveEnv,
		State:                      req.Outcome.State,
		OutputDigest:               req.Outcome.Provenance.OutputDigest,
		TargetProduct:              product,
		TargetObjectRef:            targetObj,
		CreatedAt:                  s.now().UTC(),
	}, nil
}

// Execution verbs permanently blocked under REQ-PROD-006 (CAP-STD-005 defines contracts only, never runtime execution).
func (s *DefaultToolOutputService) Invoke(_ context.Context, _ *AuthContext, _, correlationID string) *ErrorEnvelope {
	return NewExecutionBlockedError("Invoke", ensureOutputCorrID(correlationID))
}

func (s *DefaultToolOutputService) Execute(_ context.Context, _ *AuthContext, _, correlationID string) *ErrorEnvelope {
	return NewExecutionBlockedError("Execute", ensureOutputCorrID(correlationID))
}

func (s *DefaultToolOutputService) Run(_ context.Context, _ *AuthContext, _, correlationID string) *ErrorEnvelope {
	return NewExecutionBlockedError("Run", ensureOutputCorrID(correlationID))
}

func (s *DefaultToolOutputService) Call(_ context.Context, _ *AuthContext, _, correlationID string) *ErrorEnvelope {
	return NewExecutionBlockedError("Call", ensureOutputCorrID(correlationID))
}

func (s *DefaultToolOutputService) Trigger(_ context.Context, _ *AuthContext, _, correlationID string) *ErrorEnvelope {
	return NewExecutionBlockedError("Trigger", ensureOutputCorrID(correlationID))
}

func authorizeOutputCaller(auth *AuthContext, tenantRef, corrID string, requireManage bool) (AuthContext, string, *ErrorEnvelope) {
	if auth == nil {
		return AuthContext{}, "", NewPermissionDeniedError(PermStudioLibraryRead, corrID)
	}
	ac := *auth
	if err := ValidateTenantScope(ac, tenantRef, corrID); err != nil {
		return AuthContext{}, "", err
	}
	trimmedTenant := strings.TrimSpace(tenantRef)
	if strings.TrimSpace(ac.TenantID) != trimmedTenant {
		return AuthContext{}, "", NewError(ErrorCodeCrossScopeBlocked, "Active caller tenant must match target tenant_ref for tool output operations (cross-scope-blocked)", corrID, 403, false)
	}
	if isWildcardScopeSelector(ac.EnvironmentID) {
		return AuthContext{}, "", NewError(ErrorCodeCrossScopeBlocked, "Wildcard caller environment_id is forbidden (cross-scope-blocked)", corrID, 403, false)
	}
	for _, ae := range ac.AuthorizedEnvironments {
		if isWildcardScopeSelector(ae) {
			return AuthContext{}, "", NewError(ErrorCodeCrossScopeBlocked, "Wildcard authorized_environments entry is forbidden (cross-scope-blocked)", corrID, 403, false)
		}
	}
	if requireManage {
		if !ac.CanManageAssetKind(AssetKindTool) {
			return AuthContext{}, "", NewPermissionDeniedError(PermStudioArtifactManage, corrID)
		}
	} else if !ac.HasPermission(PermStudioLibraryRead) {
		return AuthContext{}, "", NewPermissionDeniedError(PermStudioLibraryRead, corrID)
	}
	return ac, trimmedTenant, nil
}

func contractMatchesCallerEnv(ac AuthContext, targetEnv string) bool {
	callerEnv := strings.TrimSpace(ac.EnvironmentID)
	if isWildcardScopeSelector(targetEnv) {
		return false
	}
	if callerEnv != "" && targetEnv != callerEnv {
		return false
	}
	if len(ac.AuthorizedEnvironments) > 0 {
		if targetEnv == "" || !containsTenant(ac.AuthorizedEnvironments, targetEnv) {
			return false
		}
	}
	return true
}

func validateAndNormalizeProvenance(ac AuthContext, tenantID string, contract *ToolOutputContract, raw ToolCallProvenance, rawSecrets []string, corr string) (string, ToolCallProvenance, *ErrorEnvelope) {
	prov := raw.Clone()
	prov.ToolID = strings.TrimSpace(prov.ToolID)
	prov.ToolVersion = strings.TrimSpace(prov.ToolVersion)
	prov.CallID = strings.TrimSpace(prov.CallID)
	prov.CorrelationID = corr
	prov.CallerPrincipalID = strings.TrimSpace(prov.CallerPrincipalID)
	prov.TenantID = strings.TrimSpace(prov.TenantID)
	prov.EnvironmentID = strings.TrimSpace(prov.EnvironmentID)
	prov.RuntimeSource = strings.TrimSpace(prov.RuntimeSource)
	prov.OutputDigest = strings.TrimSpace(prov.OutputDigest)
	prov.FreshnessStatus = strings.ToLower(strings.TrimSpace(prov.FreshnessStatus))

	if prov.ToolID != strings.TrimSpace(contract.ToolID) || prov.ToolVersion != strings.TrimSpace(contract.ToolVersion) {
		return "", ToolCallProvenance{}, NewError(ErrorCodeToolVersionMismatch, "Provenance tool_id and tool_version must exactly match the pinned contract", corr, 400, false)
	}
	if prov.CallID == "" || prov.CallerPrincipalID == "" || prov.RuntimeSource == "" ||
		hasControlRune(prov.CallID) || hasControlRune(prov.CallerPrincipalID) || hasControlRune(prov.RuntimeSource) {
		return "", ToolCallProvenance{}, NewError(ErrorCodeInvalidInput, "Provenance requires valid call_id, caller_principal_id, and runtime_source", corr, 400, false)
	}
	if prov.TenantID != tenantID {
		return "", ToolCallProvenance{}, NewError(ErrorCodeCrossScopeBlocked, "Provenance tenant_id must match active caller tenant (cross-scope-blocked)", corr, 403, false)
	}
	if prov.StartedAt.IsZero() || prov.CompletedAt.IsZero() || prov.CompletedAt.Before(prov.StartedAt) {
		return "", ToolCallProvenance{}, NewError(ErrorCodeInvalidInput, "Provenance requires valid non-zero UTC started_at and completed_at with completed_at >= started_at", corr, 400, false)
	}
	switch prov.FreshnessStatus {
	case "":
		prov.FreshnessStatus = "unknown"
	case "fresh", "stale", "unknown":
	default:
		return "", ToolCallProvenance{}, NewError(ErrorCodeInvalidInput, fmt.Sprintf("Invalid provenance freshness_status %q", raw.FreshnessStatus), corr, 400, false)
	}

	effectiveEnv := strings.TrimSpace(ac.EnvironmentID)
	cEnv := strings.TrimSpace(contract.EnvironmentID)
	if effectiveEnv == "" {
		effectiveEnv = cEnv
	}
	if isWildcardScopeSelector(prov.EnvironmentID) || hasControlRune(prov.EnvironmentID) {
		return "", ToolCallProvenance{}, NewError(ErrorCodeCrossScopeBlocked, "Provenance environment_id is invalid (cross-scope-blocked)", corr, 403, false)
	}
	if effectiveEnv != "" && prov.EnvironmentID != effectiveEnv {
		return "", ToolCallProvenance{}, NewError(ErrorCodeCrossScopeBlocked, "Provenance environment_id violates active scope (cross-scope-blocked)", corr, 403, false)
	}
	if effectiveEnv == "" {
		effectiveEnv = prov.EnvironmentID
	}
	if !contractMatchesCallerEnv(ac, effectiveEnv) {
		return "", ToolCallProvenance{}, NewError(ErrorCodeCrossScopeBlocked, "Effective environment violates caller authorized scope (cross-scope-blocked)", corr, 403, false)
	}
	for i, ref := range prov.InputRefs {
		prov.InputRefs[i] = redactOutputText(ref, rawSecrets)
	}
	return effectiveEnv, prov, nil
}

func sanitizeArtifactRefs(refs []OutputArtifactRef, tenantID, effectiveEnv string, authorizedEnvs []string, supportsArtifacts, canReadRestricted bool, corr string) ([]OutputArtifactRef, string, *ErrorEnvelope) {
	if len(refs) == 0 {
		return nil, effectiveEnv, nil
	}
	if !supportsArtifacts {
		return nil, "", NewError(ErrorCodeInvalidInput, "Contract does not declare artifact reference outputs (supports_artifacts=false)", corr, 400, false)
	}
	out := make([]OutputArtifactRef, 0, len(refs))
	observedEnv := effectiveEnv
	sawEmptyEnv := false
	for _, a := range refs {
		refID := strings.TrimSpace(a.RefID)
		kind := strings.TrimSpace(a.Kind)
		aTenant := strings.TrimSpace(a.TenantID)
		aEnv := strings.TrimSpace(a.EnvironmentID)
		if refID == "" || kind == "" || hasControlRune(refID) || hasControlRune(kind) || isWildcardScopeSelector(refID) {
			return nil, "", NewError(ErrorCodeInvalidInput, "Artifact reference requires valid non-wildcard ref_id and kind", corr, 400, false)
		}
		if isForbiddenPromotionClaim(kind) {
			return nil, "", NewError(ErrorCodeAutoPromotionForbidden, "Artifact reference kind cannot claim automatic promotion to a business object (CAP-STD-005)", corr, 400, false)
		}
		if aTenant != tenantID || isWildcardScopeSelector(aEnv) {
			return nil, "", NewError(ErrorCodeCrossScopeBlocked, "Artifact reference violates tenant or environment isolation (cross-scope-blocked)", corr, 403, false)
		}
		if (observedEnv != "" && aEnv != observedEnv) || (aEnv != "" && sawEmptyEnv) {
			return nil, "", NewError(ErrorCodeCrossScopeBlocked, "Artifact reference environment does not match call environment (cross-scope-blocked)", corr, 403, false)
		}
		if aEnv != "" {
			observedEnv = aEnv
		} else {
			sawEmptyEnv = true
		}
		if len(authorizedEnvs) > 0 && (aEnv == "" || !containsTenant(authorizedEnvs, aEnv)) {
			return nil, "", NewError(ErrorCodeCrossScopeBlocked, "Artifact reference environment is not authorized (cross-scope-blocked)", corr, 403, false)
		}
		owner := strings.TrimSpace(a.Owner)
		if owner == "" {
			owner = "unknown"
		}
		sha := strings.TrimSpace(a.SHA256)
		if a.Restricted && !canReadRestricted {
			refID = outputRestrictedMarker
			sha = ""
		}
		out = append(out, OutputArtifactRef{
			RefID:         refID,
			Kind:          kind,
			TenantID:      aTenant,
			EnvironmentID: aEnv,
			Owner:         owner,
			SHA256:        sha,
			Restricted:    a.Restricted,
			ReadOnly:      true,
		})
	}
	return out, observedEnv, nil
}

func sanitizeOutputMap(in map[string]any, sensitiveFields, restrictedFields map[string]bool, canReadRestricted bool, rawSecrets []string, depth int) (map[string]any, map[string]bool, map[string]bool) {
	if in == nil {
		return nil, nil, nil
	}
	masked := make(map[string]bool)
	restricted := make(map[string]bool)
	if depth >= maxOutputRecursionDepth {
		return map[string]any{"_truncated": "max-depth-exceeded"}, masked, restricted
	}
	out := make(map[string]any, len(in))
	for k, v := range in {
		trimmed := strings.TrimSpace(k)
		lower := strings.ToLower(trimmed)
		if sensitiveFields[lower] || looksLikeSensitiveParamName(trimmed) {
			out[k] = outputRedactedMarker
			masked[trimmed] = true
			continue
		}
		if restrictedFields[lower] && !canReadRestricted {
			out[k] = outputRestrictedMarker
			restricted[trimmed] = true
			continue
		}
		out[k] = sanitizeOutputValue(v, rawSecrets, masked, depth+1)
	}
	return out, masked, restricted
}

func sanitizeOutputValue(v any, rawSecrets []string, masked map[string]bool, depth int) any {
	if depth >= maxOutputRecursionDepth {
		return "[MAX_DEPTH]"
	}
	switch tv := v.(type) {
	case nil:
		return nil
	case string:
		return redactOutputText(tv, rawSecrets)
	case SecretReference:
		tv.Mask()
		return tv
	case *SecretReference:
		if tv == nil {
			return nil
		}
		cp := *tv
		cp.Mask()
		return &cp
	case map[string]any:
		sub, subMasked, _ := sanitizeOutputMap(tv, nil, nil, true, rawSecrets, depth)
		for k := range subMasked {
			masked[k] = true
		}
		return sub
	case map[string]string:
		cp := make(map[string]string, len(tv))
		for k, val := range tv {
			if looksLikeSensitiveParamName(k) {
				cp[k] = outputRedactedMarker
				masked[strings.TrimSpace(k)] = true
			} else {
				cp[k] = redactOutputText(val, rawSecrets)
			}
		}
		return cp
	case []string:
		cp := make([]string, len(tv))
		for i, item := range tv {
			cp[i] = redactOutputText(item, rawSecrets)
		}
		return cp
	case []any:
		cp := make([]any, len(tv))
		for i, item := range tv {
			cp[i] = sanitizeOutputValue(item, rawSecrets, masked, depth+1)
		}
		return cp
	default:
		return deepCopyValue(v)
	}
}

func redactOutputText(text string, rawSecrets []string) string {
	out := text
	for _, sec := range rawSecrets {
		if sec != "" {
			out = strings.ReplaceAll(out, sec, outputRedactedMarker)
		}
	}
	out = inlineBearerPattern.ReplaceAllString(out, "Bearer "+outputRedactedMarker)
	out = inlineTokenPattern.ReplaceAllString(out, outputRedactedMarker)
	out = inlineSecretKVPattern.ReplaceAllString(out, "$1="+outputRedactedMarker)
	return out
}

func computeCanonicalOutputDigest(state ToolExecutionState, structured map[string]any, summary string, artifacts []OutputArtifactRef, warnings []TechnicalWarning, execErr *ExecutionError) (string, error) {
	envelope := struct {
		State          ToolExecutionState  `json:"state"`
		StructuredData map[string]any      `json:"structured_data,omitempty"`
		HumanSummary   string              `json:"human_summary,omitempty"`
		ArtifactRefs   []OutputArtifactRef `json:"artifact_refs,omitempty"`
		Warnings       []TechnicalWarning  `json:"warnings,omitempty"`
		Error          *ExecutionError     `json:"error,omitempty"`
	}{
		State:          state,
		StructuredData: structured,
		HumanSummary:   summary,
		ArtifactRefs:   artifacts,
		Warnings:       warnings,
		Error:          execErr,
	}
	raw, err := json.Marshal(envelope)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}

func isForbiddenPromotionKey(key string) bool {
	norm := strings.ReplaceAll(strings.ToLower(strings.TrimSpace(key)), "-", "_")
	switch norm {
	case "auto_promote", "auto_promote_to", "create_govern_result", "promote_to_result",
		"create_evidence", "promote_to_evidence", "create_finding", "promote_to_finding",
		"create_incident", "auto_create_incident":
		return true
	default:
		return false
	}
}

func isForbiddenPromotionClaim(claim string) bool {
	norm := strings.ReplaceAll(strings.ToLower(strings.TrimSpace(claim)), "-", "_")
	if norm == "" || norm == "technical_only" || norm == "technical_output" || norm == "technical_only_unqualified" {
		return false
	}
	for _, kw := range []string{"result", "evidence", "finding", "incident", "govern", "verdict"} {
		if strings.Contains(norm, kw) {
			return true
		}
	}
	return false
}

func hasForbiddenPromotionKey(v any, depth int) bool {
	if depth >= maxOutputRecursionDepth || v == nil {
		return false
	}
	switch tv := v.(type) {
	case map[string]any:
		for k, val := range tv {
			if isForbiddenPromotionKey(k) && isTruthyClaim(val) {
				return true
			}
			if hasForbiddenPromotionKey(val, depth+1) {
				return true
			}
		}
	case map[string]string:
		for k, val := range tv {
			if isForbiddenPromotionKey(k) && isTruthyClaim(val) {
				return true
			}
		}
	case []any:
		for _, item := range tv {
			if hasForbiddenPromotionKey(item, depth+1) {
				return true
			}
		}
	}
	return false
}

func isTruthyClaim(v any) bool {
	switch tv := v.(type) {
	case nil:
		return false
	case bool:
		return tv
	case string:
		s := strings.TrimSpace(tv)
		return s != "" && !strings.EqualFold(s, "false") && !strings.EqualFold(s, "none")
	default:
		return true
	}
}

func consumerProductContract(product string) (owner, requiredPerm string, ok bool) {
	switch product {
	case "investigate":
		return "Investigate", PermInvestigateArtifactRead, true
	case "govern":
		return "Govern", PermGovernResultRead, true
	case "command":
		return "Command", "", true
	case "studio":
		return "CMDR Studio", "", true
	default:
		return "", "", false
	}
}

func defaultCategoryForState(state ToolExecutionState) string {
	switch state {
	case ToolExecStateComplete:
		return "none"
	case ToolExecStatePartial:
		return "completeness"
	case ToolExecStateWarning:
		return "caveat"
	case ToolExecStateTimeout:
		return "timeout"
	case ToolExecStateUnsupported:
		return "capability"
	case ToolExecStatePermissionBlocked:
		return "authorization"
	case ToolExecStateRuntimeUnavailable:
		return "availability"
	default:
		return "execution"
	}
}

func defaultNextStepForState(state ToolExecutionState) string {
	switch state {
	case ToolExecStateComplete:
		return "Review attributed technical output; consuming owner must qualify separately if needed."
	case ToolExecStatePartial:
		return "Inspect preserved partial output and warnings; narrow query or scope before retrying."
	case ToolExecStateWarning:
		return "Inspect technical warnings and freshness markers prior to downstream consumption."
	case ToolExecStateTimeout:
		return "Retry with a narrower scope or verify owner-runtime latency using the correlation_id."
	case ToolExecStateUnsupported:
		return "Verify pinned tool version and declared runtime capability support."
	case ToolExecStatePermissionBlocked:
		return "Verify caller tenant, environment, and server-side resource authorization."
	case ToolExecStateRuntimeUnavailable:
		return "Check owner-runtime availability status and retry once restored."
	default:
		return "Inspect technical error code and call provenance correlation_id without retrying blindly."
	}
}

func hasControlRune(s string) bool {
	for _, r := range s {
		if unicode.IsControl(r) {
			return true
		}
	}
	return false
}

func ensureOutputCorrID(corrID string) string {
	if c := strings.TrimSpace(corrID); c != "" && !hasControlRune(c) {
		return c
	}
	return GenerateCorrelationID()
}

func sortedKeys(m map[string]bool) []string {
	if len(m) == 0 {
		return nil
	}
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
