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
	"reflect"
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
	PermCommandRead             = "perm.command.read"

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
	ErrUnverifiedToolCall     = errors.New("unverified-tool-call")
)

// Machine-readable CAP-STD-005 error codes conforming to error-contract.md.
const (
	ErrorCodeMissingCorrelation     ErrorCode = "missing-correlation-id"
	ErrorCodeInvalidOutputContract  ErrorCode = "invalid-output-contract"
	ErrorCodeInvalidExecutionState  ErrorCode = "invalid-execution-state"
	ErrorCodeAutoPromotionForbidden ErrorCode = "auto-promotion-forbidden"
	ErrorCodeToolVersionMismatch    ErrorCode = "tool-version-mismatch"
	ErrorCodeOutputDigestMismatch   ErrorCode = "output-digest-mismatch"
	ErrorCodeUnverifiedToolCall     ErrorCode = "unverified-tool-call"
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
	inlineAuthHeaderPattern = regexp.MustCompile(`(?i)(authorization\s*[:=]\s*)(bearer|basic|token|apikey|digest)\s+("[^"]*"|'[^']*'|[^\s,;]+)`)
	inlineBearerPattern     = regexp.MustCompile(`(?i)\bBearer\s+[A-Za-z0-9._~+/=-]{4,}`)
	inlineCredURLPattern    = regexp.MustCompile(`(?i)\b([a-z][a-z0-9+.-]{1,15}://)([^/\s:@]+):([^/\s@]+)@`)
	inlineTokenPattern      = regexp.MustCompile(`(^|[^A-Za-z0-9])(?:gh[pousr]_[A-Za-z0-9_]{8,}|sk-[A-Za-z0-9_-]{8,}|sk_(?:live|test)_[A-Za-z0-9]{8,}|AKIA[0-9A-Z]{16}|eyJ[A-Za-z0-9_-]{4,}\.[A-Za-z0-9_-]{4,}\.[A-Za-z0-9_-]{4,})`)
	inlineSecretKVPattern   = regexp.MustCompile(`(?i)([A-Za-z0-9_.-]*(?:password|passphrase|secret|token|api[_-]?key|access[_-]?key|private[_-]?key|authorization))(["']?\s*[:=]\s*)("[^"]*"|'[^']*'|[^\s,;}\]]+)`)
	outputDigestPattern     = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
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

// ToolCallProvenance carries mandatory call attribution and pinned Tool version (CAP-STD-005 §8, §20; STD-01; STD-08).
type ToolCallProvenance struct {
	ToolID            string    `json:"tool_id"`
	ToolVersion       string    `json:"tool_version"`
	CallID            string    `json:"call_id"`
	RunID             string    `json:"run_id,omitempty"`
	ReceiptID         string    `json:"receipt_id,omitempty"`
	CorrelationID     string    `json:"correlation_id"`
	CallerPrincipalID string    `json:"caller_principal_id"`
	TenantID          string    `json:"tenant_id"`
	EnvironmentID     string    `json:"environment_id,omitempty"`
	RuntimeSource     string    `json:"runtime_source"`
	InputRefs         []string  `json:"input_refs,omitempty"`
	OutputDigest      string    `json:"output_digest"`
	StartedAt         time.Time `json:"started_at,omitempty"`
	ObservedAt        time.Time `json:"observed_at,omitempty"`
	CompletedAt       time.Time `json:"completed_at,omitempty"`
	ExpiresAt         time.Time `json:"expires_at,omitempty"`
	ProjectionVersion uint64    `json:"projection_version,omitempty"`
	FreshnessStatus   string    `json:"freshness_status"`
}

// Clone returns a deep copy of ToolCallProvenance with UTC timestamps.
func (p ToolCallProvenance) Clone() ToolCallProvenance {
	cp := p
	cp.InputRefs = cloneStrings(p.InputRefs)
	if !cp.StartedAt.IsZero() {
		cp.StartedAt = cp.StartedAt.UTC()
	}
	if !cp.ObservedAt.IsZero() {
		cp.ObservedAt = cp.ObservedAt.UTC()
	}
	if !cp.CompletedAt.IsZero() {
		cp.CompletedAt = cp.CompletedAt.UTC()
	}
	if !cp.ExpiresAt.IsZero() {
		cp.ExpiresAt = cp.ExpiresAt.UTC()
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
// Standalone validation always runs as explicit non-authoritative caller-draft/draft-preview (AUDIT-F).
type OutputContractValidationResult struct {
	Valid             bool                    `json:"valid"`
	DeterministicOnly bool                    `json:"deterministic_only"`
	AIIndependent     bool                    `json:"ai_independent"`
	ContractAuthority ContractAuthority       `json:"contract_authority"`
	ValidationMode    ValidationMode          `json:"validation_mode"`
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
	ContractAuthority             ContractAuthority       `json:"contract_authority"`
	ValidationMode                ValidationMode          `json:"validation_mode"`
	ProvenanceVerified            bool                    `json:"provenance_verified"`
	ResultAttested                bool                    `json:"result_attested"`
	ReceiptID                     string                  `json:"receipt_id,omitempty"`
	RunID                         string                  `json:"run_id,omitempty"`
	TraceRef                      string                  `json:"trace_ref,omitempty"`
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
	declaredRestricted            map[string]bool
	restrictedAllowed             bool
	contractAuthority             ContractAuthority
	validationMode                ValidationMode
	canonicalState                ToolExecutionState
	evaluatedStamp                evaluatedOutcomeStamp
}

type evaluatedOutcomeStamp struct {
	sealed             bool
	provenanceVerified bool
	resultAttested     bool
	receiptID          string
	runID              string
	traceRef           string
	payloadDigest      string
	toolID             string
	toolVersion        string
	tenantID           string
	environmentID      string
	callID             string
	correlationID      string
	callerPrincipalID  string
	runtimeSource      string
	inputRefs          []string
	outputDigest       string
	startedAt          time.Time
	observedAt         time.Time
	completedAt        time.Time
	expiresAt          time.Time
	projectionVersion  uint64
	freshnessStatus    string
	state              ToolExecutionState
	valid              bool
	stale              bool
	partialPreserved   bool
}

func (o ToolExecutionOutcome) matchesEvaluatedSeal() bool {
	s := o.evaluatedStamp
	if !s.sealed || s.payloadDigest == "" {
		return false
	}
	if o.ToolID != s.toolID ||
		o.ToolVersion != s.toolVersion ||
		o.TenantID != s.tenantID ||
		o.EnvironmentID != s.environmentID ||
		o.State != s.state ||
		o.Valid != s.valid ||
		o.Stale != s.stale ||
		o.PartialPreserved != s.partialPreserved ||
		o.ProvenanceVerified != s.provenanceVerified ||
		o.ResultAttested != s.resultAttested ||
		o.ReceiptID != s.receiptID ||
		o.RunID != s.runID ||
		o.TraceRef != s.traceRef ||
		o.Provenance.ToolID != s.toolID ||
		o.Provenance.ToolVersion != s.toolVersion ||
		o.Provenance.TenantID != s.tenantID ||
		o.Provenance.EnvironmentID != s.environmentID ||
		o.Provenance.CallID != s.callID ||
		o.Provenance.RunID != s.runID ||
		o.Provenance.ReceiptID != s.receiptID ||
		o.Provenance.CorrelationID != s.correlationID ||
		o.Provenance.CallerPrincipalID != s.callerPrincipalID ||
		o.Provenance.RuntimeSource != s.runtimeSource ||
		o.Provenance.OutputDigest != s.outputDigest ||
		o.Provenance.FreshnessStatus != s.freshnessStatus ||
		o.Provenance.ProjectionVersion != s.projectionVersion ||
		!equalStringSlicesIgnoreNil(o.Provenance.InputRefs, s.inputRefs) ||
		!o.Provenance.StartedAt.Equal(s.startedAt) ||
		!o.Provenance.ObservedAt.Equal(s.observedAt) ||
		!o.Provenance.CompletedAt.Equal(s.completedAt) ||
		!o.Provenance.ExpiresAt.Equal(s.expiresAt) {
		return false
	}
	recomputed, err := computeSealedOutcomeDigest(o)
	return err == nil && recomputed == s.payloadDigest
}

func (o ToolExecutionOutcome) effectiveAuthority() (ContractAuthority, ValidationMode) {
	if o.contractAuthority == ContractAuthorityCanonicalStore {
		return ContractAuthorityCanonicalStore, ValidationModeAuthoritative
	}
	return ContractAuthorityCallerDraft, ValidationModeDraftPreview
}

func (o ToolExecutionOutcome) clampedState() ToolExecutionState {
	if o.canonicalState.IsValid() {
		return o.canonicalState
	}
	if o.State.IsValid() {
		return o.State
	}
	return ToolExecStateFailed
}

func (o ToolExecutionOutcome) sanitizedForEmit() ToolExecutionOutcome {
	cp := o
	cp.ContractAuthority, cp.ValidationMode = o.effectiveAuthority()
	cp.State = o.clampedState()
	cp.QualificationStatus = TechnicalQualificationUnqualified
	cp.AutoPromoted = false
	cp.BusinessOutcomeClaimed = false
	cp.ConsumerQualificationRequired = true
	cp.DeterministicOnly = true
	cp.AIIndependent = true
	cp.HumanSummary = redactOutputText(o.HumanSummary, nil)
	cp.Provenance = redactProvenance(o.Provenance, nil)
	sealIntact := o.matchesEvaluatedSeal()
	if sealIntact {
		cp.ProvenanceVerified = o.evaluatedStamp.provenanceVerified
		cp.ResultAttested = o.evaluatedStamp.resultAttested
		cp.ReceiptID = redactOutputText(o.evaluatedStamp.receiptID, nil)
		cp.RunID = redactOutputText(o.evaluatedStamp.runID, nil)
		cp.TraceRef = redactOutputText(o.evaluatedStamp.traceRef, nil)
	} else {
		// Fail closed on post-evaluation mutation (P2-1): never emit provenance_verified=true, result_attested=true, or sealed identifiers for tampered outcomes.
		cp.ProvenanceVerified = false
		cp.ResultAttested = false
		cp.ReceiptID = ""
		cp.RunID = ""
		cp.TraceRef = ""
		cp.Provenance.ReceiptID = ""
		cp.Provenance.RunID = ""
	}
	if o.evaluatedStamp.sealed {
		cp.ToolID = o.evaluatedStamp.toolID
		cp.ToolVersion = o.evaluatedStamp.toolVersion
		cp.TenantID = o.evaluatedStamp.tenantID
		cp.EnvironmentID = o.evaluatedStamp.environmentID
		cp.State = o.evaluatedStamp.state
		cp.Provenance.ToolID = o.evaluatedStamp.toolID
		cp.Provenance.ToolVersion = o.evaluatedStamp.toolVersion
		cp.Provenance.TenantID = o.evaluatedStamp.tenantID
		cp.Provenance.EnvironmentID = o.evaluatedStamp.environmentID
		cp.Provenance.CallID = o.evaluatedStamp.callID
		cp.Provenance.CorrelationID = o.evaluatedStamp.correlationID
		cp.Provenance.CallerPrincipalID = redactOutputText(o.evaluatedStamp.callerPrincipalID, nil)
		cp.Provenance.RuntimeSource = redactOutputText(o.evaluatedStamp.runtimeSource, nil)
		cp.Provenance.InputRefs = redactStringSlice(cloneStrings(o.evaluatedStamp.inputRefs), nil)
		cp.Provenance.OutputDigest = o.evaluatedStamp.outputDigest
		cp.Provenance.StartedAt = o.evaluatedStamp.startedAt
		cp.Provenance.ObservedAt = o.evaluatedStamp.observedAt
		cp.Provenance.CompletedAt = o.evaluatedStamp.completedAt
		cp.Provenance.ExpiresAt = o.evaluatedStamp.expiresAt
		cp.Provenance.ProjectionVersion = o.evaluatedStamp.projectionVersion
		cp.Provenance.FreshnessStatus = o.evaluatedStamp.freshnessStatus
		if sealIntact {
			cp.Provenance.ReceiptID = redactOutputText(o.evaluatedStamp.receiptID, nil)
			cp.Provenance.RunID = redactOutputText(o.evaluatedStamp.runID, nil)
		}
	}
	if o.StructuredOutput != nil {
		sensitive := make(map[string]bool, len(o.MaskedFields)+len(o.declaredSensitive))
		for _, f := range o.MaskedFields {
			sensitive[strings.ToLower(strings.TrimSpace(f))] = true
		}
		for f := range o.declaredSensitive {
			sensitive[f] = true
		}
		var restricted map[string]bool
		if !o.restrictedAllowed {
			restricted = make(map[string]bool, len(o.RestrictedFields)+len(o.declaredRestricted))
			for _, f := range o.RestrictedFields {
				restricted[strings.ToLower(strings.TrimSpace(f))] = true
			}
			for f := range o.declaredRestricted {
				restricted[f] = true
			}
		}
		w := newOutputSanitizer(sensitive, restricted, o.restrictedAllowed, nil)
		cp.StructuredOutput = w.sanitizeMap(o.StructuredOutput, 0)
	}
	if o.ArtifactRefs != nil {
		cp.ArtifactRefs = make([]OutputArtifactRef, len(o.ArtifactRefs))
		for i, a := range o.ArtifactRefs {
			a.RefID = redactOutputText(a.RefID, nil)
			a.Kind = redactOutputText(a.Kind, nil)
			a.Owner = redactOutputText(a.Owner, nil)
			a.SHA256 = redactOutputText(a.SHA256, nil)
			a.ReadOnly = true
			cp.ArtifactRefs[i] = a
		}
	}
	if o.Warnings != nil {
		cp.Warnings = make([]TechnicalWarning, len(o.Warnings))
		for i, w := range o.Warnings {
			w.Code = redactOutputText(w.Code, nil)
			w.Field = redactOutputText(w.Field, nil)
			w.Message = redactOutputText(w.Message, nil)
			cp.Warnings[i] = w
		}
	}
	if o.Error != nil {
		e := *o.Error
		e.Code = redactOutputText(e.Code, nil)
		e.Category = redactOutputText(e.Category, nil)
		e.Message = redactOutputText(e.Message, nil)
		cp.Error = &e
	}
	if o.ValidationIssues != nil {
		cp.ValidationIssues = make([]OutputValidationIssue, len(o.ValidationIssues))
		for i, iss := range o.ValidationIssues {
			iss.Field = redactOutputText(iss.Field, nil)
			iss.Code = redactOutputText(iss.Code, nil)
			iss.Message = redactOutputText(iss.Message, nil)
			cp.ValidationIssues[i] = iss
		}
	}
	cp.MaskedFields = redactStringSlice(o.MaskedFields, nil)
	cp.RestrictedFields = redactStringSlice(o.RestrictedFields, nil)
	return cp
}

// MarshalJSON uses a value receiver to guarantee authority, state, non-promotion flags, and redaction in serialized output.
func (o ToolExecutionOutcome) MarshalJSON() ([]byte, error) {
	type alias ToolExecutionOutcome
	return json.Marshal(alias(o.sanitizedForEmit()))
}

// String renders a header-only safe summary without leaking field payloads or secret content.
func (o ToolExecutionOutcome) String() string {
	auth, _ := o.effectiveAuthority()
	toolID, toolVer, tenantID, corr := o.ToolID, o.ToolVersion, o.TenantID, o.Provenance.CorrelationID
	if o.evaluatedStamp.sealed {
		toolID, toolVer, tenantID, corr = o.evaluatedStamp.toolID, o.evaluatedStamp.toolVersion, o.evaluatedStamp.tenantID, o.evaluatedStamp.correlationID
	}
	return fmt.Sprintf("ToolExecutionOutcome{tool=%s@%s tenant=%s authority=%s state=%s valid=%t qualification=%s auto_promoted=false corr=%s}",
		toolID, toolVer, tenantID, auth, o.clampedState(), o.Valid, TechnicalQualificationUnqualified, corr)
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
	cp.ErrorCode = redactOutputText(e.ErrorCode, nil)
	cp.Category = redactOutputText(e.Category, nil)
	cp.Summary = redactOutputText(e.Summary, nil)
	cp.SuggestedNextStep = redactOutputText(e.SuggestedNextStep, nil)
	cp.DeterministicOnly = true
	cp.AIIndependent = true
	cp.QualificationStatus = TechnicalQualificationUnqualified
	cp.AutoPromoted = false
	return json.Marshal(alias(cp))
}

// String returns a redacted deterministic header summary of ErrorExplanation.
func (e ErrorExplanation) String() string {
	return fmt.Sprintf("ErrorExplanation{tool=%s@%s state=%s code=%s retryable=%t corr=%s}",
		e.ToolID, e.ToolVersion, e.State, redactOutputText(e.ErrorCode, nil), e.Retryable, e.CorrelationID)
}

// GoString matches String to avoid exposing raw text via %#v formatting.
func (e ErrorExplanation) GoString() string {
	return e.String()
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
	TraceRef                   string             `json:"trace_ref,omitempty"`
	TenantID                   string             `json:"tenant_id"`
	EnvironmentID              string             `json:"environment_id,omitempty"`
	State                      ToolExecutionState `json:"state"`
	OutputDigest               string             `json:"output_digest"`
	TargetProduct              string             `json:"target_product"`
	TargetObjectRef            string             `json:"target_object_ref"`
	CreatedAt                  time.Time          `json:"created_at"`
}

// MarshalJSON clamps immutable read-only non-promotion semantics on ConsumerOutputLinkRef.
func (r ConsumerOutputLinkRef) MarshalJSON() ([]byte, error) {
	type alias ConsumerOutputLinkRef
	cp := r
	cp.ActionClass = ActionClass2Preparation
	cp.ReadOnly = true
	cp.Requalified = false
	cp.AutoPromoted = false
	cp.QualificationStatus = TechnicalQualificationUnqualified
	return json.Marshal(alias(cp))
}

// String renders a safe compact description of ConsumerOutputLinkRef.
func (r ConsumerOutputLinkRef) String() string {
	return fmt.Sprintf("ConsumerOutputLinkRef{id=%s tool=%s@%s target=%s:%s read_only=true auto_promoted=false corr=%s}",
		r.LinkID, r.ToolID, r.ToolVersion, r.TargetProduct, r.TargetObjectRef, r.CorrelationID)
}

// GoString matches String for %#v formatting safety.
func (r ConsumerOutputLinkRef) GoString() string {
	return r.String()
}

// ToolOutputContractStore persists Studio ToolOutputContract records in-memory with tenant-scoped keys.
type ToolOutputContractStore interface {
	Put(ctx context.Context, contract ToolOutputContract) error
	Get(ctx context.Context, tenantID, toolID string) (*ToolOutputContract, error)
}

// VersionedToolOutputContractStore extends ToolOutputContractStore with explicit historical
// version resolution so old Tool Calls are never re-interpreted against newer contracts (AUDIT-G).
type VersionedToolOutputContractStore interface {
	ToolOutputContractStore
	GetByVersion(ctx context.Context, tenantID, toolID, toolVersion string) (*ToolOutputContract, error)
	ListVersions(ctx context.Context, tenantID, toolID string) ([]*ToolOutputContract, error)
}

// ToolCallVerificationRequest carries canonical Tool Call provenance & result digest fields
// to the CAP-STD-008/009 Tool Call owner for server-side verification (AUDIT-K / STD-01 / STD-08).
type ToolCallVerificationRequest struct {
	TenantID          string             `json:"tenant_id"`
	EnvironmentID     string             `json:"environment_id,omitempty"`
	ToolID            string             `json:"tool_id"`
	ToolVersion       string             `json:"tool_version"`
	CallID            string             `json:"call_id"`
	RunID             string             `json:"run_id,omitempty"`
	ReceiptID         string             `json:"receipt_id,omitempty"`
	CorrelationID     string             `json:"correlation_id"`
	CallerPrincipalID string             `json:"caller_principal_id"`
	RuntimeSource     string             `json:"runtime_source"`
	InputRefs         []string           `json:"input_refs,omitempty"`
	ProducedRefs      []string           `json:"produced_refs,omitempty"`
	HasStructuredData bool               `json:"has_structured_data,omitempty"`
	OutputDigest      string             `json:"output_digest"`
	ExecutionState    ToolExecutionState `json:"execution_state,omitempty"`
	StartedAt         time.Time          `json:"started_at,omitempty"`
	ObservedAt        time.Time          `json:"observed_at,omitempty"`
	CompletedAt       time.Time          `json:"completed_at,omitempty"`
}

// ToolCallVerificationResult carries the authoritative verification verdict, authority-issued
// receipt proof, and canonical attributes returned by a CAP-STD-008/009 Tool Call owner (AUDIT-K / STD-01 / STD-08).
type ToolCallVerificationResult struct {
	Verified             bool      `json:"verified"`
	CallExists           bool      `json:"call_exists"`
	PreRuntimeRefusal    bool      `json:"pre_runtime_refusal,omitempty"`
	ResultAttested       bool      `json:"result_attested"`
	AttestedOutputDigest string    `json:"attested_output_digest,omitempty"`
	AttestedProducedRefs []string  `json:"attested_produced_refs,omitempty"`
	ReceiptID            string    `json:"receipt_id,omitempty"`
	RunID                string    `json:"run_id,omitempty"`
	CallID               string    `json:"call_id,omitempty"`
	ToolID               string    `json:"tool_id"`
	ToolVersion          string    `json:"tool_version"`
	TenantID             string    `json:"tenant_id"`
	EnvironmentID        string    `json:"environment_id,omitempty"`
	CallerPrincipalID    string    `json:"caller_principal_id"`
	RuntimeSource        string    `json:"runtime_source"`
	CorrelationID        string    `json:"correlation_id"`
	InputRefs            []string  `json:"input_refs,omitempty"`
	TraceRef             string    `json:"trace_ref,omitempty"`
	ObservedAt           time.Time `json:"observed_at,omitempty"`
	ExpiresAt            time.Time `json:"expires_at,omitempty"`
	ProjectionVersion    uint64    `json:"projection_version,omitempty"`
	Reason               string    `json:"reason,omitempty"`
}

// ToolCallProvenanceVerifier is the fail-closed owner-service port verifying that a canonical
// Tool Call actually existed and matches its pinned Tool version, inputs, caller, runtime,
// correlation, and scope before Studio emits an authoritative ToolExecutionOutcome (AUDIT-K).
type ToolCallProvenanceVerifier interface {
	VerifyToolCall(ctx context.Context, req ToolCallVerificationRequest) (ToolCallVerificationResult, error)
}

type toolOutputStoreKey struct {
	tenantID string
	toolID   string
}

type toolOutputVersionKey struct {
	tenantID    string
	toolID      string
	toolVersion string
}

// InMemoryToolOutputContractStore is a thread-safe tenant-isolated store guaranteeing
// permanent immutability per (tenantID, toolID, toolVersion) tuple (preventing A -> B -> A' overwrites).
type InMemoryToolOutputContractStore struct {
	mu       sync.RWMutex
	latest   map[toolOutputStoreKey]string
	versions map[toolOutputVersionKey]ToolOutputContract
}

// NewInMemoryToolOutputContractStore initializes an empty InMemoryToolOutputContractStore.
func NewInMemoryToolOutputContractStore() *InMemoryToolOutputContractStore {
	return &InMemoryToolOutputContractStore{
		latest:   make(map[toolOutputStoreKey]string),
		versions: make(map[toolOutputVersionKey]ToolOutputContract),
	}
}

func normalizeOutputContract(contract ToolOutputContract) ToolOutputContract {
	cp := contract.Clone()
	cp.TenantID = strings.TrimSpace(cp.TenantID)
	cp.ToolID = strings.TrimSpace(cp.ToolID)
	cp.ToolVersion = strings.TrimSpace(cp.ToolVersion)
	if !hasControlRune(cp.EnvironmentID) {
		cp.EnvironmentID = strings.TrimSpace(cp.EnvironmentID)
	}
	return cp
}

// Put atomically inserts a deep-cloned ToolOutputContract, permanently rejecting blank/wildcard/unpinned
// keys or re-registering any previously recorded (tenantID, toolID, toolVersion).
func (s *InMemoryToolOutputContractStore) Put(_ context.Context, contract ToolOutputContract) error {
	if s == nil {
		return ErrInvalidOutputContract
	}
	cp := normalizeOutputContract(contract)
	if cp.TenantID == "" || cp.ToolID == "" || !isPinnedToolVersion(cp.ToolVersion) ||
		isWildcardScopeSelector(cp.TenantID) || isWildcardScopeSelector(cp.ToolID) {
		return ErrInvalidOutputContract
	}
	vKey := toolOutputVersionKey{tenantID: cp.TenantID, toolID: cp.ToolID, toolVersion: cp.ToolVersion}
	lKey := toolOutputStoreKey{tenantID: cp.TenantID, toolID: cp.ToolID}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.versions == nil {
		s.versions = make(map[toolOutputVersionKey]ToolOutputContract)
		s.latest = make(map[toolOutputStoreKey]string)
	}
	if _, exists := s.versions[vKey]; exists {
		return ErrImmutableAssetMutation
	}
	// Reject ANY environment rebinding across versions of the same (tenantID, toolID), including "" <-> "env-*".
	latestVer, hasLatest := s.latest[lKey]
	if hasLatest {
		if existing, ok := s.versions[toolOutputVersionKey{tenantID: cp.TenantID, toolID: cp.ToolID, toolVersion: latestVer}]; ok {
			if cp.EnvironmentID != existing.EnvironmentID {
				return ErrInvalidOutputContract
			}
		}
	}
	s.versions[vKey] = cp
	if !hasLatest || shouldAdvanceLatestVersion(latestVer, cp.ToolVersion) {
		s.latest[lKey] = cp.ToolVersion
	}
	return nil
}

// Get returns a deep copy of the latest registered contract strictly matched to (tenantID, toolID).
func (s *InMemoryToolOutputContractStore) Get(_ context.Context, tenantID, toolID string) (*ToolOutputContract, error) {
	if s == nil {
		return nil, ErrOutputContractNotFound
	}
	t := strings.TrimSpace(tenantID)
	id := strings.TrimSpace(toolID)
	if t == "" || id == "" {
		return nil, ErrOutputContractNotFound
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	ver, ok := s.latest[toolOutputStoreKey{tenantID: t, toolID: id}]
	if !ok {
		return nil, ErrOutputContractNotFound
	}
	c, ok := s.versions[toolOutputVersionKey{tenantID: t, toolID: id, toolVersion: ver}]
	if !ok || c.TenantID != t || c.ToolID != id {
		return nil, ErrOutputContractNotFound
	}
	cp := c.Clone()
	return &cp, nil
}

// GetByVersion returns a deep copy of the exact historical or current contract matching (tenantID, toolID, toolVersion) (AUDIT-G).
func (s *InMemoryToolOutputContractStore) GetByVersion(_ context.Context, tenantID, toolID, toolVersion string) (*ToolOutputContract, error) {
	if s == nil {
		return nil, ErrOutputContractNotFound
	}
	t := strings.TrimSpace(tenantID)
	id := strings.TrimSpace(toolID)
	ver := strings.TrimSpace(toolVersion)
	if t == "" || id == "" || !isPinnedToolVersion(ver) {
		return nil, ErrOutputContractNotFound
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	c, ok := s.versions[toolOutputVersionKey{tenantID: t, toolID: id, toolVersion: ver}]
	if !ok || c.TenantID != t || c.ToolID != id || c.ToolVersion != ver {
		return nil, ErrOutputContractNotFound
	}
	cp := c.Clone()
	return &cp, nil
}

// ListVersions returns all registered versions for (tenantID, toolID) in deterministic sorted order (AUDIT-G).
func (s *InMemoryToolOutputContractStore) ListVersions(_ context.Context, tenantID, toolID string) ([]*ToolOutputContract, error) {
	if s == nil {
		return nil, ErrOutputContractNotFound
	}
	t := strings.TrimSpace(tenantID)
	id := strings.TrimSpace(toolID)
	if t == "" || id == "" {
		return nil, ErrOutputContractNotFound
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	var list []*ToolOutputContract
	for k, c := range s.versions {
		if k.tenantID == t && k.toolID == id && c.TenantID == t && c.ToolID == id {
			cp := c.Clone()
			list = append(list, &cp)
		}
	}
	sort.Slice(list, func(i, j int) bool {
		return compareVersionStrings(list[i].ToolVersion, list[j].ToolVersion) < 0
	})
	return list, nil
}

// DefaultToolOutputService exposes bounded CAP-STD-005 operations without executing any Tool.
type DefaultToolOutputService struct {
	contracts    ToolOutputContractStore
	tools        ToolStore
	callVerifier ToolCallProvenanceVerifier
	now          func() time.Time
}

// NewDefaultToolOutputService constructs a DefaultToolOutputService.
// Authoritative store-backed operations require both a non-nil ToolOutputContractStore and a
// canonical ToolStore (AUDIT-F), and authoritative outcome evaluation additionally requires a
// wired ToolCallProvenanceVerifier (AUDIT-K). Standalone local validation and caller-draft
// previews remain explicitly separated as caller-draft/draft-preview.
func NewDefaultToolOutputService(contracts ToolOutputContractStore, tools ToolStore) *DefaultToolOutputService {
	if isNilLiteral(contracts) {
		contracts = nil
	}
	if isNilLiteral(tools) {
		tools = nil
	}
	return &DefaultToolOutputService{contracts: contracts, tools: tools, now: time.Now}
}

// WithToolCallProvenanceVerifier attaches a CAP-STD-008/009 Tool Call provenance verifier (AUDIT-K).
func (s *DefaultToolOutputService) WithToolCallProvenanceVerifier(verifier ToolCallProvenanceVerifier) *DefaultToolOutputService {
	if isNilLiteral(verifier) {
		verifier = nil
	}
	s.callVerifier = verifier
	return s
}

func (s *DefaultToolOutputService) lookupCanonicalToolVersion(ctx context.Context, tenantID, toolID, toolVersion string) (*ToolDefinition, error) {
	if s.tools == nil {
		return nil, nil
	}
	if vs, ok := s.tools.(VersionedToolStore); ok {
		return vs.GetByVersion(ctx, tenantID, toolID, toolVersion)
	}
	tool, err := s.tools.Get(ctx, tenantID, toolID)
	if err != nil || tool == nil {
		return nil, err
	}
	if strings.TrimSpace(tool.Version.SemVer) != strings.TrimSpace(toolVersion) {
		return nil, nil
	}
	return tool, nil
}

// DeterministicValidateToolOutputContract validates contract integrity purely deterministically without AI.
func DeterministicValidateToolOutputContract(contract *ToolOutputContract, correlationID string) OutputContractValidationResult {
	corr := ensureOutputCorrID(correlationID)
	res := OutputContractValidationResult{
		DeterministicOnly: true,
		AIIndependent:     true,
		ContractAuthority: ContractAuthorityCallerDraft,
		ValidationMode:    ValidationModeDraftPreview,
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
	if !isPinnedToolVersion(toolVersion) {
		addErr("tool_version", ErrorCodeInvalidOutputContract, "Contract requires an exact pinned tool_version (no wildcards, moving aliases, or version ranges)")
	}
	if tenantID == "" || hasControlRune(tenantID) || isWildcardScopeSelector(tenantID) {
		addErr("tenant_id", ErrorCodeCrossScopeBlocked, "Contract requires a valid non-wildcard tenant_id")
	}
	if hasControlRune(contract.EnvironmentID) || (envID != "" && isWildcardScopeSelector(envID)) {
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
	if s.tools == nil {
		return nil, NewError(ErrorCodeInvalidOutputContract, "Canonical ToolStore is required to register an authoritative ToolOutputContract (AUDIT-F)", corr, 500, false)
	}
	normalized := normalizeOutputContract(contract)
	if !contractMatchesCallerEnv(ac, normalized.EnvironmentID) {
		return nil, NewError(ErrorCodeCrossScopeBlocked, "Contract environment violates caller authorized scope (cross-scope-blocked)", corr, 403, false)
	}
	val := DeterministicValidateToolOutputContract(&normalized, corr)
	if !val.Valid {
		return nil, NewError(ErrorCode(val.Issues[0].Code), val.Issues[0].Message, corr, 400, false)
	}
	// AUDIT-F & AUDIT-G: Mandatory parent Tool verification at the exact pinned version, tenant, and environment.
	tool, err := s.lookupCanonicalToolVersion(ctx, tenantID, normalized.ToolID, normalized.ToolVersion)
	if err != nil {
		return nil, NewAssetNotFoundError(normalized.ToolID, tenantID, corr)
	}
	if tool == nil {
		// Anti-oracle ordering: distinguish visible tool at different version (400 mismatch) vs absent/foreign tool (uniform 404).
		latest, lErr := s.tools.Get(ctx, tenantID, normalized.ToolID)
		if lErr != nil || latest == nil || strings.TrimSpace(latest.TenantID) != tenantID ||
			!EnvironmentVisibleToCaller(ac, strings.TrimSpace(latest.EnvironmentID)) {
			return nil, NewAssetNotFoundError(normalized.ToolID, tenantID, corr)
		}
		if toolEnv := strings.TrimSpace(latest.EnvironmentID); toolEnv != normalized.EnvironmentID {
			return nil, NewError(ErrorCodeCrossScopeBlocked, "Contract environment does not match canonical Tool environment", corr, 400, false)
		}
		return nil, NewError(ErrorCodeToolVersionMismatch, "Contract tool_version must match a canonical pinned Tool version", corr, 400, false)
	}
	if strings.TrimSpace(tool.TenantID) != tenantID || !EnvironmentVisibleToCaller(ac, strings.TrimSpace(tool.EnvironmentID)) {
		return nil, NewAssetNotFoundError(normalized.ToolID, tenantID, corr)
	}
	if toolEnv := strings.TrimSpace(tool.EnvironmentID); toolEnv != normalized.EnvironmentID {
		return nil, NewError(ErrorCodeCrossScopeBlocked, "Contract environment does not match canonical Tool environment", corr, 400, false)
	}
	if strings.TrimSpace(tool.Version.SemVer) != normalized.ToolVersion {
		return nil, NewError(ErrorCodeToolVersionMismatch, "Contract tool_version must match the canonical pinned Tool version", corr, 400, false)
	}
	if err := s.contracts.Put(ctx, normalized); err != nil {
		if errors.Is(err, ErrImmutableAssetMutation) {
			return nil, NewError(ErrorCodeImmutableAssetMutation, "Output contract version is already registered and immutable", corr, 409, false)
		}
		return nil, NewError(ErrorCodeInvalidOutputContract, "Failed to register tool output contract", corr, 400, false)
	}
	// Return the exact normalized deep clone committed to Put (no post-Put read TOCTOU).
	ret := normalized.Clone()
	return &ret, nil
}

// InspectToolOutputContract returns a deep copy of the latest canonical ToolOutputContract with
// mandatory parent ToolStore verification and uniform 404 anti-oracle protection (Class 0, AUDIT-F).
func (s *DefaultToolOutputService) InspectToolOutputContract(ctx context.Context, auth *AuthContext, tenantRef TenantRef, toolID, correlationID string) (*ToolOutputContract, *ErrorEnvelope) {
	return s.inspectToolOutputContract(ctx, auth, tenantRef, toolID, "", false, correlationID)
}

// InspectToolOutputContractVersion returns a deep copy of a specific pinned historical or current
// canonical ToolOutputContract without falling back to latest (Class 0, AUDIT-F, AUDIT-G).
func (s *DefaultToolOutputService) InspectToolOutputContractVersion(ctx context.Context, auth *AuthContext, tenantRef TenantRef, toolID, toolVersion, correlationID string) (*ToolOutputContract, *ErrorEnvelope) {
	return s.inspectToolOutputContract(ctx, auth, tenantRef, toolID, toolVersion, true, correlationID)
}

func (s *DefaultToolOutputService) inspectToolOutputContract(ctx context.Context, auth *AuthContext, tenantRef TenantRef, toolID, toolVersion string, requireVersion bool, correlationID string) (*ToolOutputContract, *ErrorEnvelope) {
	corr := ensureOutputCorrID(correlationID)
	ac, tenantID, envErr := authorizeOutputCaller(auth, string(tenantRef), corr, false)
	if envErr != nil {
		return nil, envErr
	}
	if requireVersion {
		ver := strings.TrimSpace(toolVersion)
		if hasControlRune(toolVersion) || !isPinnedToolVersion(ver) {
			return nil, NewError(ErrorCodeToolVersionMismatch, "Explicit pinned tool_version is required to inspect a historical output contract", corr, 400, false)
		}
		toolVersion = ver
	}
	if s.contracts == nil {
		return nil, NewAssetNotFoundError(strings.TrimSpace(toolID), tenantID, corr)
	}
	if s.tools == nil {
		return nil, NewError(ErrorCodeInvalidOutputContract, "Canonical ToolStore is required for authoritative ToolOutputContract inspection (AUDIT-F)", corr, 500, false)
	}
	id := strings.TrimSpace(toolID)
	if id == "" {
		return nil, NewAssetNotFoundError(id, tenantID, corr)
	}
	var contract *ToolOutputContract
	var err error
	if toolVersion != "" {
		if vs, ok := s.contracts.(VersionedToolOutputContractStore); ok {
			contract, err = vs.GetByVersion(ctx, tenantID, id, toolVersion)
		} else {
			contract, err = s.contracts.Get(ctx, tenantID, id)
			if err == nil && contract != nil && strings.TrimSpace(contract.ToolVersion) != toolVersion {
				contract = nil
			}
		}
	} else {
		contract, err = s.contracts.Get(ctx, tenantID, id)
	}
	if err != nil || contract == nil || strings.TrimSpace(contract.TenantID) != tenantID ||
		strings.TrimSpace(contract.ToolID) != id ||
		!contractMatchesCallerEnv(ac, strings.TrimSpace(contract.EnvironmentID)) {
		return nil, NewAssetNotFoundError(id, tenantID, corr)
	}
	// AUDIT-F & AUDIT-G: Mandatory parent Tool verification at the exact contract version, tenant, and environment.
	// Latest-contract inspection (toolVersion == "") verifies alignment with the latest canonical Tool,
	// whereas explicit version inspection resolves the exact historical parent Tool version.
	var tool *ToolDefinition
	var tErr error
	if toolVersion != "" {
		tool, tErr = s.lookupCanonicalToolVersion(ctx, tenantID, id, strings.TrimSpace(contract.ToolVersion))
	} else {
		tool, tErr = s.tools.Get(ctx, tenantID, id)
	}
	if tErr != nil || tool == nil || strings.TrimSpace(tool.TenantID) != tenantID ||
		strings.TrimSpace(tool.ID) != id ||
		strings.TrimSpace(tool.Version.SemVer) != strings.TrimSpace(contract.ToolVersion) ||
		strings.TrimSpace(tool.EnvironmentID) != strings.TrimSpace(contract.EnvironmentID) ||
		!contractMatchesCallerEnv(ac, strings.TrimSpace(tool.EnvironmentID)) {
		return nil, NewAssetNotFoundError(id, tenantID, corr)
	}
	return contract, nil
}

// ListToolOutputContractVersions lists all authorized canonical output contract versions backed by
// existing parent Tool versions in the caller's scope (Class 0, AUDIT-F, AUDIT-G).
func (s *DefaultToolOutputService) ListToolOutputContractVersions(ctx context.Context, auth *AuthContext, tenantRef TenantRef, toolID, correlationID string) ([]*ToolOutputContract, *ErrorEnvelope) {
	corr := ensureOutputCorrID(correlationID)
	ac, tenantID, envErr := authorizeOutputCaller(auth, string(tenantRef), corr, false)
	if envErr != nil {
		return nil, envErr
	}
	if s.contracts == nil {
		return nil, NewAssetNotFoundError(strings.TrimSpace(toolID), tenantID, corr)
	}
	if s.tools == nil {
		return nil, NewError(ErrorCodeInvalidOutputContract, "Canonical ToolStore is required to list authoritative ToolOutputContract versions (AUDIT-F)", corr, 500, false)
	}
	id := strings.TrimSpace(toolID)
	if id == "" {
		return nil, NewAssetNotFoundError(id, tenantID, corr)
	}
	var raw []*ToolOutputContract
	var err error
	if vs, ok := s.contracts.(VersionedToolOutputContractStore); ok {
		raw, err = vs.ListVersions(ctx, tenantID, id)
	} else {
		var single *ToolOutputContract
		single, err = s.contracts.Get(ctx, tenantID, id)
		if err == nil && single != nil {
			raw = []*ToolOutputContract{single}
		}
	}
	if err != nil {
		return nil, NewAssetNotFoundError(id, tenantID, corr)
	}
	visible := make([]*ToolOutputContract, 0, len(raw))
	for _, c := range raw {
		if c == nil || strings.TrimSpace(c.TenantID) != tenantID || strings.TrimSpace(c.ToolID) != id || !contractMatchesCallerEnv(ac, strings.TrimSpace(c.EnvironmentID)) {
			continue
		}
		tool, tErr := s.lookupCanonicalToolVersion(ctx, tenantID, id, strings.TrimSpace(c.ToolVersion))
		if tErr != nil || tool == nil || strings.TrimSpace(tool.TenantID) != tenantID ||
			strings.TrimSpace(tool.ID) != id ||
			strings.TrimSpace(tool.Version.SemVer) != strings.TrimSpace(c.ToolVersion) ||
			strings.TrimSpace(tool.EnvironmentID) != strings.TrimSpace(c.EnvironmentID) ||
			!contractMatchesCallerEnv(ac, strings.TrimSpace(tool.EnvironmentID)) {
			continue
		}
		visible = append(visible, c)
	}
	if len(visible) == 0 {
		return nil, NewAssetNotFoundError(id, tenantID, corr)
	}
	return visible, nil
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
// Store-backed calls (inlineContract == nil) run as canonical-store/authoritative. Caller-supplied inline contracts
// run strictly as caller-draft/draft-preview and cannot be passed to PrepareConsumerOutputLink.
func (s *DefaultToolOutputService) EvaluateTechnicalOutcome(
	ctx context.Context,
	auth *AuthContext,
	tenantRef TenantRef,
	toolID string,
	raw RawTechnicalOutputInput,
	inlineContract *ToolOutputContract,
) (*ToolExecutionOutcome, *ErrorEnvelope) {
	rawCorrUntrimmed := raw.Provenance.CorrelationID
	rawCorr := strings.TrimSpace(rawCorrUntrimmed)
	ac, tenantID, envErr := authorizeOutputCaller(auth, string(tenantRef), ensureOutputCorrID(rawCorrUntrimmed), false)
	if envErr != nil {
		return nil, envErr
	}
	if rawCorr == "" || hasControlRune(rawCorrUntrimmed) {
		return nil, NewError(ErrorCodeMissingCorrelation, "Tool call provenance correlation_id is mandatory; unattributed technical output cannot be projected (CAP-STD-005 §8)", GenerateCorrelationID(), 400, false)
	}
	corr := rawCorr
	if raw.RequestAutoPromotion || !isAllowedTechnicalOutcomeClaim(raw.ClaimedOutcomeType) {
		return nil, NewError(ErrorCodeAutoPromotionForbidden, "Technical tool output cannot be automatically promoted to Govern Result, Investigate Evidence/Finding, or Command Incident (CAP-STD-005 §4, §25)", corr, 400, false)
	}
	if !raw.State.IsValid() {
		return nil, NewError(ErrorCodeInvalidExecutionState, fmt.Sprintf("Unsupported execution state %q; must be one of the 8 canonical CAP-STD-005 states", raw.State), corr, 400, false)
	}

	var contract *ToolOutputContract
	authority := ContractAuthorityCanonicalStore
	mode := ValidationModeAuthoritative
	trimmedToolID := strings.TrimSpace(toolID)
	if inlineContract != nil {
		if trimmedToolID == "" || trimmedToolID != strings.TrimSpace(inlineContract.ToolID) {
			return nil, NewError(ErrorCodeInvalidOutputContract, "Inline contract requires a non-empty tool_id matching contract.tool_id", corr, 400, false)
		}
		cp := normalizeOutputContract(*inlineContract)
		contract = &cp
		authority = ContractAuthorityCallerDraft
		mode = ValidationModeDraftPreview
	} else {
		// AUDIT-F & AUDIT-K: Authoritative store-backed evaluation fails closed unless both canonical
		// ToolStore and CAP-STD-008/009 ToolCallProvenanceVerifier are wired.
		if s.tools == nil {
			return nil, NewError(ErrorCodeInvalidOutputContract, "Canonical ToolStore is required for authoritative technical outcome evaluation (AUDIT-F)", corr, 500, false)
		}
		if s.callVerifier == nil {
			return nil, NewError(ErrorCodeUnverifiedToolCall, "Authoritative technical outcome evaluation requires a wired CAP-STD-008/009 ToolCallProvenanceVerifier (AUDIT-K)", corr, 403, false)
		}
		provVer := strings.TrimSpace(raw.Provenance.ToolVersion)
		if hasControlRune(raw.Provenance.ToolVersion) || !isPinnedToolVersion(provVer) {
			return nil, NewError(ErrorCodeToolVersionMismatch, "Provenance tool_version must be an exact pinned version", corr, 400, false)
		}
		// AUDIT-G: Resolve exact historical/current contract by pinned Provenance.ToolVersion (never re-interpret old calls with latest).
		inspected, iErr := s.InspectToolOutputContractVersion(ctx, auth, tenantRef, trimmedToolID, provVer, corr)
		if iErr != nil {
			// Anti-oracle: if exact version wasn't found, return 400 tool-version-mismatch ONLY when
			// a contract for this tool is already visible in caller's authorized scope; otherwise preserve uniform 404.
			if iErr.HTTPStatus == 404 {
				if existingVers, lErr := s.ListToolOutputContractVersions(ctx, auth, tenantRef, trimmedToolID, corr); lErr == nil && len(existingVers) > 0 {
					return nil, NewError(ErrorCodeToolVersionMismatch, "Provenance tool_version does not match any registered canonical output contract version", corr, 400, false)
				}
			}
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

	sortedSecrets := sortSecretsDesc(raw.RawSecrets)
	effectiveEnv, rawProv, pErr := validateAndNormalizeProvenance(ac, tenantID, contract, raw.State, raw.Provenance, corr)
	if pErr != nil {
		return nil, pErr
	}
	if hasForbiddenPromotionReflect(reflect.ValueOf(raw.StructuredData), make(map[deepCopyVisitKey]bool), 0) {
		return nil, NewError(ErrorCodeAutoPromotionForbidden, "Technical output payload contains a forbidden automatic promotion directive or exceeds safe nesting depth (CAP-STD-005 §4, §25)", corr, 400, false)
	}

	computedDigest, dErr := computeCanonicalOutputDigest(raw.State, raw.StructuredData, raw.HumanSummary, raw.ArtifactRefs, raw.Warnings, raw.Error)
	if dErr != nil {
		return nil, NewError(ErrorCodeInvalidInput, "Failed to compute canonical digest for technical output", corr, 400, false)
	}
	// STD-01: Never treat a caller-omitted or self-computed digest as independently verified;
	// reject untrimmed, malformed, or mismatched caller digests and require authority-issued receipt verification below.
	if raw.Provenance.OutputDigest != strings.TrimSpace(raw.Provenance.OutputDigest) {
		return nil, NewError(ErrorCodeOutputDigestMismatch, "Provenance output_digest must not contain leading or trailing whitespace", corr, 400, false)
	}
	if rawProv.OutputDigest != "" && (!outputDigestPattern.MatchString(rawProv.OutputDigest) || rawProv.OutputDigest != computedDigest) {
		return nil, NewError(ErrorCodeOutputDigestMismatch, "Provenance output_digest does not match canonical technical output digest", corr, 400, false)
	}
	if rawProv.OutputDigest == "" {
		rawProv.OutputDigest = computedDigest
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
	canReadInvestigateArtifact := canReadRestricted && ac.HasPermission(PermInvestigateArtifactRead)
	hasGovernResultRead := ac.HasPermission(PermGovernResultRead)
	sanitizer := newOutputSanitizer(sensitiveFields, restrictedFields, canReadRestricted, sortedSecrets)
	sanitizedMap := sanitizer.sanitizeMap(raw.StructuredData, 0)

	artifacts, resolvedArtEnv, aErr := sanitizeArtifactRefs(raw.ArtifactRefs, tenantID, effectiveEnv, ac, contract.SupportsArtifacts, canReadRestricted, canReadInvestigateArtifact, hasGovernResultRead, sortedSecrets, corr)
	if aErr != nil {
		return nil, aErr
	}
	if effectiveEnv == "" && resolvedArtEnv != "" {
		if !contractMatchesCallerEnv(ac, resolvedArtEnv) {
			return nil, NewError(ErrorCodeCrossScopeBlocked, "Artifact reference environment is not authorized for caller scope (cross-scope-blocked)", corr, 403, false)
		}
		effectiveEnv = resolvedArtEnv
		rawProv.EnvironmentID = resolvedArtEnv
	}

	// AUDIT-K + STD-01 + STD-08: Verify canonical unredacted Tool Call existence, authority-issued
	// immutable execution receipt digest & produced_refs, exact version, inputs, caller, runtime,
	// correlation, timestamps, and finalized scope with the wired CAP-STD-008/009 owner.
	producedRefs := make([]string, 0, len(raw.ArtifactRefs))
	for _, a := range raw.ArtifactRefs {
		if id := strings.TrimSpace(a.RefID); id != "" {
			producedRefs = append(producedRefs, id)
		}
	}
	provenanceVerified := false
	resultAttested := false
	receiptID := ""
	runID := ""
	traceRef := ""
	if authority == ContractAuthorityCanonicalStore {
		verRes, verErr := s.callVerifier.VerifyToolCall(ctx, ToolCallVerificationRequest{
			TenantID:          tenantID,
			EnvironmentID:     effectiveEnv,
			ToolID:            strings.TrimSpace(contract.ToolID),
			ToolVersion:       strings.TrimSpace(contract.ToolVersion),
			CallID:            rawProv.CallID,
			RunID:             rawProv.RunID,
			ReceiptID:         rawProv.ReceiptID,
			CorrelationID:     corr,
			CallerPrincipalID: rawProv.CallerPrincipalID,
			RuntimeSource:     rawProv.RuntimeSource,
			InputRefs:         cloneStrings(rawProv.InputRefs),
			ProducedRefs:      producedRefs,
			HasStructuredData: len(raw.StructuredData) > 0,
			OutputDigest:      computedDigest,
			ExecutionState:    raw.State,
			StartedAt:         rawProv.StartedAt,
			ObservedAt:        rawProv.ObservedAt,
			CompletedAt:       rawProv.CompletedAt,
		})
		if verErr != nil || !verRes.Verified || !verRes.CallExists {
			reason := "Tool call provenance verifier rejected nonexistent or unverified tool call (AUDIT-K / STD-01)"
			if scrubbed := redactOutputText(scrubAuditText(verRes.Reason), sortedSecrets); strings.TrimSpace(scrubbed) != "" {
				reason = scrubbed
			}
			return nil, NewError(ErrorCodeUnverifiedToolCall, reason, corr, 403, false)
		}
		// P1-1 / STD-01: Pre-runtime refusals are unexecuted projections (ResultAttested=false, zero structured output/artifacts);
		// all other canonical outcomes strictly require ResultAttested=true with exact authority-issued digest.
		if verRes.PreRuntimeRefusal {
			if raw.State != ToolExecStatePermissionBlocked && raw.State != ToolExecStateRuntimeUnavailable && raw.State != ToolExecStateUnsupported {
				return nil, NewError(ErrorCodeUnverifiedToolCall, "Pre-runtime refusal verdict is incompatible with executed outcome state (STD-01/STD-08)", corr, 403, false)
			}
			if len(raw.StructuredData) > 0 || len(raw.ArtifactRefs) > 0 {
				return nil, NewError(ErrorCodeUnverifiedToolCall, "Pre-runtime refusal cannot carry fabricated structured_data or artifact_refs (STD-01/STD-08)", corr, 403, false)
			}
		} else if !verRes.ResultAttested || strings.TrimSpace(verRes.AttestedOutputDigest) != computedDigest {
			return nil, NewError(ErrorCodeUnverifiedToolCall, "Tool call result digest is not independently attested by an execution authority receipt (STD-01)", corr, 403, false)
		}
		if strings.TrimSpace(verRes.CallID) != rawProv.CallID ||
			strings.TrimSpace(verRes.ToolID) != strings.TrimSpace(contract.ToolID) ||
			strings.TrimSpace(verRes.ToolVersion) != strings.TrimSpace(contract.ToolVersion) ||
			strings.TrimSpace(verRes.TenantID) != tenantID ||
			strings.TrimSpace(verRes.EnvironmentID) != effectiveEnv ||
			strings.TrimSpace(verRes.CallerPrincipalID) != rawProv.CallerPrincipalID ||
			strings.TrimSpace(verRes.RuntimeSource) != rawProv.RuntimeSource ||
			strings.TrimSpace(verRes.CorrelationID) != corr {
			return nil, NewError(ErrorCodeUnverifiedToolCall, "Canonical tool call attributes returned by owner do not match submitted provenance (AUDIT-K)", corr, 403, false)
		}
		if !equalStringSlicesIgnoreNil(verRes.InputRefs, rawProv.InputRefs) {
			return nil, NewError(ErrorCodeUnverifiedToolCall, "Canonical tool call input_refs returned by owner do not match submitted provenance (AUDIT-K)", corr, 403, false)
		}
		if hasControlRune(verRes.TraceRef) || hasControlRune(verRes.ReceiptID) || hasControlRune(verRes.RunID) {
			return nil, NewError(ErrorCodeUnverifiedToolCall, "Canonical tool call trace/receipt attributes contain forbidden control characters (AUDIT-K)", corr, 403, false)
		}
		// P1-2: Reject caller-supplied RunID or ReceiptID that does not match canonical verifier response.
		verifiedRunID := strings.TrimSpace(verRes.RunID)
		if rawProv.RunID != "" && rawProv.RunID != verifiedRunID {
			return nil, NewError(ErrorCodeUnverifiedToolCall, "Submitted provenance run_id does not match canonical tool call run_id (STD-01)", corr, 403, false)
		}
		runID = verifiedRunID
		rawProv.RunID = runID

		verifiedReceiptID := strings.TrimSpace(verRes.ReceiptID)
		if rawProv.ReceiptID != "" && rawProv.ReceiptID != verifiedReceiptID {
			return nil, NewError(ErrorCodeUnverifiedToolCall, "Submitted provenance receipt_id does not match authority execution receipt (STD-01)", corr, 403, false)
		}
		receiptID = redactOutputText(verifiedReceiptID, sortedSecrets)
		rawProv.ReceiptID = receiptID
		if !verRes.ObservedAt.IsZero() && rawProv.ObservedAt.IsZero() {
			rawProv.ObservedAt = verRes.ObservedAt.UTC()
		}
		if !verRes.ExpiresAt.IsZero() {
			rawProv.ExpiresAt = verRes.ExpiresAt.UTC()
		}
		if verRes.ProjectionVersion > 0 {
			rawProv.ProjectionVersion = verRes.ProjectionVersion
		}
		traceRef = redactOutputText(strings.TrimSpace(verRes.TraceRef), sortedSecrets)
		provenanceVerified = true
		resultAttested = verRes.ResultAttested && !verRes.PreRuntimeRefusal
	} else {
		runID = rawProv.RunID
		receiptID = rawProv.ReceiptID
	}
	// Apply display redaction ONLY to the emitted outcome provenance after owner verification completes.
	prov := redactProvenance(rawProv, sortedSecrets)
	runID = prov.RunID
	receiptID = prov.ReceiptID

	warnings := make([]TechnicalWarning, 0, len(raw.Warnings))
	stale := raw.Stale || prov.FreshnessStatus == "stale"
	hasStaleWarningCode := false
	for _, w := range raw.Warnings {
		code := redactOutputText(strings.TrimSpace(w.Code), sortedSecrets)
		if code == "technical-output-stale" {
			hasStaleWarningCode = true
			stale = true
		}
		if w.Stale {
			stale = true
		}
		warnings = append(warnings, TechnicalWarning{
			Code:    code,
			Message: redactOutputText(w.Message, sortedSecrets),
			Field:   redactOutputText(strings.TrimSpace(w.Field), sortedSecrets),
			Stale:   w.Stale,
		})
	}
	if stale {
		prov.FreshnessStatus = "stale"
		if !hasStaleWarningCode {
			warnings = append(warnings, TechnicalWarning{
				Code:    "technical-output-stale",
				Message: "Technical output is marked stale and must not be treated as fresh operational truth",
				Stale:   true,
			})
		}
	}

	catalogByCode := make(map[string]ErrorContractDefinition, len(contract.ErrorCatalog))
	for _, ec := range contract.ErrorCatalog {
		catalogByCode[strings.TrimSpace(ec.Code)] = ec
	}
	var projErr *ExecutionError
	if raw.Error != nil {
		rawCode := strings.TrimSpace(raw.Error.Code)
		eCopy := ExecutionError{
			Code:      redactOutputText(rawCode, sortedSecrets),
			Message:   redactOutputText(raw.Error.Message, sortedSecrets),
			Category:  redactOutputText(strings.TrimSpace(raw.Error.Category), sortedSecrets),
			State:     raw.Error.State,
			Retryable: raw.Error.Retryable,
		}
		if !eCopy.State.IsValid() {
			eCopy.State = raw.State
		}
		if rawCode != "" {
			if cat, ok := catalogByCode[rawCode]; ok {
				eCopy.CatalogMatched = true
				if eCopy.Category == "" {
					eCopy.Category = redactOutputText(strings.TrimSpace(cat.Category), sortedSecrets)
				}
				eCopy.Retryable = cat.Retryable
				if raw.Error.State == "" && cat.DefaultState.IsValid() {
					eCopy.State = cat.DefaultState
				}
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
		if !ok || isNilLiteral(val) {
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
			if !raw.ParseFailed {
				issues = append(issues, OutputValidationIssue{
					Code:     "downgraded-to-failed",
					Message:  "Technical output downgraded from complete to failed due to attached execution error",
					Severity: "error",
				})
			}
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

	sanitizedSummary := redactOutputText(raw.HumanSummary, sortedSecrets)
	outcome := &ToolExecutionOutcome{
		Valid:                         !hasErrIssue,
		ToolID:                        strings.TrimSpace(contract.ToolID),
		ToolVersion:                   strings.TrimSpace(contract.ToolVersion),
		TenantID:                      tenantID,
		EnvironmentID:                 effectiveEnv,
		ContractAuthority:             authority,
		ValidationMode:                mode,
		ProvenanceVerified:            provenanceVerified,
		ResultAttested:                resultAttested,
		ReceiptID:                     receiptID,
		RunID:                         runID,
		TraceRef:                      traceRef,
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
		HumanSummary:                  sanitizedSummary,
		ArtifactRefs:                  artifacts,
		Warnings:                      warnings,
		Error:                         projErr,
		MaskedFields:                  sortedKeys(sanitizer.masked),
		RestrictedFields:              redactStringSlice(sortedKeys(sanitizer.restrictedSeen), sortedSecrets),
		ValidationIssues:              issues,
		Provenance:                    prov,
		declaredSensitive:             sensitiveFields,
		declaredRestricted:            restrictedFields,
		restrictedAllowed:             canReadRestricted,
		contractAuthority:             authority,
		validationMode:                mode,
		canonicalState:                finalState,
	}
	payloadDigest, pdErr := computeSealedOutcomeDigest(*outcome)
	if pdErr != nil {
		return nil, NewError(ErrorCodeInvalidInput, "Failed to seal canonical sanitized technical output digest", corr, 400, false)
	}
	outcome.evaluatedStamp = evaluatedOutcomeStamp{
		sealed:             true,
		provenanceVerified: provenanceVerified,
		resultAttested:     resultAttested,
		receiptID:          receiptID,
		runID:              runID,
		traceRef:           traceRef,
		payloadDigest:      payloadDigest,
		toolID:             outcome.ToolID,
		toolVersion:        outcome.ToolVersion,
		tenantID:           outcome.TenantID,
		environmentID:      outcome.EnvironmentID,
		callID:             prov.CallID,
		correlationID:      prov.CorrelationID,
		callerPrincipalID:  prov.CallerPrincipalID,
		runtimeSource:      prov.RuntimeSource,
		inputRefs:          cloneStrings(prov.InputRefs),
		outputDigest:       prov.OutputDigest,
		startedAt:          prov.StartedAt,
		observedAt:         prov.ObservedAt,
		completedAt:        prov.CompletedAt,
		expiresAt:          prov.ExpiresAt,
		projectionVersion:  prov.ProjectionVersion,
		freshnessStatus:    prov.FreshnessStatus,
		state:              finalState,
		valid:              outcome.Valid,
		stale:              outcome.Stale,
		partialPreserved:   outcome.PartialPreserved,
	}
	return outcome, nil
}

// ExplainToolError yields a deterministic, AI-free explanation of a technical outcome state/error without secret echoes (Class 1).
func (s *DefaultToolOutputService) ExplainToolError(_ context.Context, auth *AuthContext, tenantRef TenantRef, outcome *ToolExecutionOutcome, contract *ToolOutputContract) (*ErrorExplanation, *ErrorEnvelope) {
	rawCorrUntrimmed := ""
	if outcome != nil {
		rawCorrUntrimmed = outcome.Provenance.CorrelationID
	}
	rawCorr := strings.TrimSpace(rawCorrUntrimmed)
	ac, tenantID, envErr := authorizeOutputCaller(auth, string(tenantRef), ensureOutputCorrID(rawCorrUntrimmed), false)
	if envErr != nil {
		return nil, envErr
	}
	if outcome == nil || rawCorr == "" || hasControlRune(rawCorrUntrimmed) {
		return nil, NewError(ErrorCodeMissingCorrelation, "Attributed ToolExecutionOutcome with valid correlation_id is required", GenerateCorrelationID(), 400, false)
	}
	outEnv := strings.TrimSpace(outcome.EnvironmentID)
	if strings.TrimSpace(outcome.TenantID) != tenantID || strings.TrimSpace(outcome.Provenance.TenantID) != tenantID ||
		strings.TrimSpace(outcome.Provenance.EnvironmentID) != outEnv || !contractMatchesCallerEnv(ac, outEnv) {
		return nil, NewError(ErrorCodeCrossScopeBlocked, "Outcome violates caller tenant or environment scope (cross-scope-blocked)", rawCorr, 403, false)
	}
	if !outcome.State.IsValid() {
		return nil, NewError(ErrorCodeInvalidExecutionState, "Outcome carries an invalid execution state", rawCorr, 400, false)
	}

	exp := &ErrorExplanation{
		ToolID:              strings.TrimSpace(outcome.ToolID),
		ToolVersion:         strings.TrimSpace(outcome.ToolVersion),
		CorrelationID:       rawCorr,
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
			exp.ErrorCode = redactOutputText(code, nil)
		}
		if cat := strings.TrimSpace(outcome.Error.Category); cat != "" {
			exp.Category = redactOutputText(cat, nil)
		}
		exp.Retryable = outcome.Error.Retryable
		exp.CatalogMatched = outcome.Error.CatalogMatched
		exp.Summary = redactOutputText(outcome.Error.Message, nil)
		if code != "" && contract != nil &&
			strings.TrimSpace(contract.TenantID) == tenantID &&
			strings.TrimSpace(contract.EnvironmentID) == outEnv &&
			strings.TrimSpace(contract.ToolID) == exp.ToolID &&
			strings.TrimSpace(contract.ToolVersion) == exp.ToolVersion &&
			contractMatchesCallerEnv(ac, strings.TrimSpace(contract.EnvironmentID)) {
			for _, ec := range contract.ErrorCatalog {
				if ecCode := strings.TrimSpace(ec.Code); ecCode != "" && ecCode == code {
					exp.CatalogMatched = true
					exp.Retryable = ec.Retryable
					if strings.TrimSpace(ec.Category) != "" {
						exp.Category = redactOutputText(strings.TrimSpace(ec.Category), nil)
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
		exp.Summary = fmt.Sprintf("Tool %s@%s ended in deterministic technical state %q (technical-only, not a qualified business outcome)", exp.ToolID, exp.ToolVersion, outcome.State)
	}
	return exp, nil
}

// PrepareConsumerOutputLink emits a Class 2 reversible read-only link reference to a consuming product without requalification (CAP-STD-005 §12, §17).
// Only authoritative canonical-store outcomes may be linked to consuming products.
func (s *DefaultToolOutputService) PrepareConsumerOutputLink(_ context.Context, auth *AuthContext, req ConsumerOutputLinkRequest) (*ConsumerOutputLinkRef, *ErrorEnvelope) {
	reqCorrUntrimmed := req.CorrelationID
	reqCorr := strings.TrimSpace(reqCorrUntrimmed)
	ac, tenantID, envErr := authorizeOutputCaller(auth, string(req.TenantRef), ensureOutputCorrID(reqCorrUntrimmed), false)
	if envErr != nil {
		return nil, envErr
	}
	if req.Outcome == nil {
		return nil, NewError(ErrorCodeInvalidInput, "Attributed ToolExecutionOutcome is required", ensureOutputCorrID(reqCorrUntrimmed), 400, false)
	}
	provCorrUntrimmed := req.Outcome.Provenance.CorrelationID
	provCorr := strings.TrimSpace(provCorrUntrimmed)
	if provCorr == "" || hasControlRune(provCorrUntrimmed) {
		return nil, NewError(ErrorCodeMissingCorrelation, "Outcome provenance correlation_id is required to prepare a consumer output link", GenerateCorrelationID(), 400, false)
	}
	if hasControlRune(reqCorrUntrimmed) || (reqCorr != "" && reqCorr != provCorr) {
		return nil, NewError(ErrorCodeInvalidInput, "Request correlation_id must match outcome provenance correlation_id", provCorr, 400, false)
	}
	corr := provCorr
	if req.AutoCreateObject || strings.TrimSpace(req.RequalifyAs) != "" {
		return nil, NewError(ErrorCodeAutoPromotionForbidden, "Consumer output links are strictly read-only references and cannot requalify or auto-create business objects (CAP-STD-005 §12)", corr, 400, false)
	}
	if authority, _ := req.Outcome.effectiveAuthority(); authority != ContractAuthorityCanonicalStore {
		return nil, NewError(ErrorCodeInvalidOutputContract, "Only canonical-store authoritative technical outcomes can be linked to consuming products (caller-draft previews cannot be linked)", corr, 400, false)
	}
	stamp := req.Outcome.evaluatedStamp
	if !stamp.sealed || !stamp.provenanceVerified || !stamp.resultAttested {
		return nil, NewError(ErrorCodeInvalidOutputContract, "Only intact provenance-verified and result-attested outcomes produced by EvaluateTechnicalOutcome under canonical-store authority can be linked", corr, 400, false)
	}
	toolID := strings.TrimSpace(req.Outcome.ToolID)
	toolVer := strings.TrimSpace(req.Outcome.ToolVersion)
	callID := strings.TrimSpace(req.Outcome.Provenance.CallID)
	digest := strings.TrimSpace(req.Outcome.Provenance.OutputDigest)
	targetEnv := strings.TrimSpace(req.EnvironmentRef)
	outEnv := strings.TrimSpace(req.Outcome.EnvironmentID)
	provEnv := strings.TrimSpace(req.Outcome.Provenance.EnvironmentID)
	if stamp.tenantID != tenantID || strings.TrimSpace(req.Outcome.TenantID) != tenantID || strings.TrimSpace(req.Outcome.Provenance.TenantID) != tenantID {
		return nil, NewError(ErrorCodeCrossScopeBlocked, "Cannot link technical output across tenants (cross-scope-blocked)", corr, 403, false)
	}
	if isWildcardScopeSelector(targetEnv) || hasControlRune(req.EnvironmentRef) || hasControlRune(targetEnv) || stamp.environmentID != outEnv || provEnv != outEnv ||
		!contractMatchesCallerEnv(ac, targetEnv) || !contractMatchesCallerEnv(ac, outEnv) ||
		(outEnv != "" && targetEnv != "" && outEnv != targetEnv) ||
		(outEnv != "" && targetEnv == "" && strings.TrimSpace(ac.EnvironmentID) != outEnv) ||
		(targetEnv != "" && outEnv == "") {
		return nil, NewError(ErrorCodeCrossScopeBlocked, "Cannot link technical output across environments (cross-scope-blocked)", corr, 403, false)
	}
	if !req.Outcome.State.IsValid() ||
		toolID == "" || hasControlRune(toolID) || isWildcardScopeSelector(toolID) ||
		!isPinnedToolVersion(toolVer) ||
		callID == "" || hasControlRune(callID) || isWildcardScopeSelector(callID) ||
		strings.TrimSpace(req.Outcome.Provenance.ToolID) != toolID ||
		strings.TrimSpace(req.Outcome.Provenance.ToolVersion) != toolVer ||
		!outputDigestPattern.MatchString(digest) {
		return nil, NewError(ErrorCodeInvalidInput, "Attributed ToolExecutionOutcome with valid pinned tool/version, call_id, canonical state, and sha256 output_digest is required", corr, 400, false)
	}
	if stamp.toolID != toolID || stamp.toolVersion != toolVer ||
		stamp.callID != callID || stamp.correlationID != corr ||
		stamp.outputDigest != digest || stamp.state != req.Outcome.State {
		return nil, NewError(ErrorCodeInvalidOutputContract, "Outcome identity, provenance, or canonical state does not match its immutable evaluated snapshot (CAP-STD-005 §20)", corr, 400, false)
	}
	if !req.Outcome.matchesEvaluatedSeal() {
		return nil, NewError(ErrorCodeOutputDigestMismatch, "Outcome payload or provenance was modified after authoritative evaluation (CAP-STD-005 §20)", corr, 400, false)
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
	nowFn := s.now
	if nowFn == nil {
		nowFn = time.Now
	}
	sum := sha256.Sum256([]byte(strings.Join([]string{tenantID, effectiveEnv, toolID, toolVer, callID, product, targetObj, digest}, "\x00")))
	return &ConsumerOutputLinkRef{
		LinkID:                     "outlink-" + hex.EncodeToString(sum[:12]),
		ActionClass:                ActionClass2Preparation,
		ReadOnly:                   true,
		Requalified:                false,
		AutoPromoted:               false,
		QualificationStatus:        TechnicalQualificationUnqualified,
		ConsumerQualificationOwner: owner,
		ToolID:                     toolID,
		ToolVersion:                toolVer,
		CallID:                     callID,
		CorrelationID:              corr,
		TraceRef:                   stamp.traceRef,
		TenantID:                   tenantID,
		EnvironmentID:              effectiveEnv,
		State:                      req.Outcome.clampedState(),
		OutputDigest:               digest,
		TargetProduct:              product,
		TargetObjectRef:            targetObj,
		CreatedAt:                  nowFn().UTC(),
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
	if ValidateEnvironmentContext(ac, "output-env") != nil {
		return false
	}
	return EnvironmentVisibleToCaller(ac, targetEnv)
}

func isPinnedToolVersion(raw string) bool {
	if hasControlRune(raw) {
		return false
	}
	v := strings.TrimSpace(raw)
	if v == "" || len(v) > maxStoreIdentifierLen || hasControlRune(v) || isWildcardScopeSelector(v) {
		return false
	}
	if strings.Contains(v, "/") || strings.Contains(v, "\\") || strings.Contains(v, "..") {
		return false
	}
	switch strings.ToLower(v) {
	case "latest", "any", "next", "head", "current", "default":
		return false
	}
	for _, r := range v {
		if unicode.IsSpace(r) || strings.ContainsRune("*%^~><=,|", r) {
			return false
		}
	}
	return true
}

// compareVersionStrings defines a strict total ordering across both SemVer and opaque
// pinned identifiers: non-SemVer opaque identifiers sort deterministically before strict
// SemVer identifiers (which are ordered semantically, tie-broken lexicographically for
// build metadata), preventing non-transitive cycles in sort.Slice across mixed formats.
func compareVersionStrings(a, b string) int {
	as := strings.TrimSpace(a)
	bs := strings.TrimSpace(b)
	svA, errA := parseStrictSemVer(as)
	svB, errB := parseStrictSemVer(bs)
	if errA == nil && errB == nil {
		if cmp := compareSemVer(svA, svB); cmp != 0 {
			return cmp
		}
		return strings.Compare(as, bs)
	}
	if errA != nil && errB == nil {
		return -1
	}
	if errA == nil && errB != nil {
		return 1
	}
	return strings.Compare(as, bs)
}

// shouldAdvanceLatestVersion returns true when candidateVer should advance the latest pointer
// over existingVer. When both parse as strict SemVer, registering an older historical version
// (candidate < existing) preserves the newer latest pointer without regression (AUDIT-G).
func shouldAdvanceLatestVersion(existingVer, candidateVer string) bool {
	existing := strings.TrimSpace(existingVer)
	candidate := strings.TrimSpace(candidateVer)
	if existing == "" {
		return true
	}
	if svE, errE := parseStrictSemVer(existing); errE == nil {
		if svC, errC := parseStrictSemVer(candidate); errC == nil {
			return compareSemVer(svC, svE) >= 0
		}
	}
	return true
}

func validateAndNormalizeProvenance(ac AuthContext, tenantID string, contract *ToolOutputContract, execState ToolExecutionState, raw ToolCallProvenance, corr string) (string, ToolCallProvenance, *ErrorEnvelope) {
	// Reject control characters on raw untrimmed strings before TrimSpace can silently strip edge runes.
	if hasControlRune(raw.ToolID) || hasControlRune(raw.ToolVersion) ||
		hasControlRune(raw.CallID) || hasControlRune(raw.RunID) || hasControlRune(raw.ReceiptID) ||
		hasControlRune(raw.CorrelationID) || hasControlRune(raw.CallerPrincipalID) ||
		hasControlRune(raw.TenantID) || hasControlRune(raw.EnvironmentID) ||
		hasControlRune(raw.RuntimeSource) || hasControlRune(raw.OutputDigest) ||
		hasControlRune(raw.FreshnessStatus) {
		return "", ToolCallProvenance{}, NewError(ErrorCodeInvalidInput, "Provenance fields must not contain control characters", corr, 400, false)
	}
	for _, ref := range raw.InputRefs {
		if hasControlRune(ref) {
			return "", ToolCallProvenance{}, NewError(ErrorCodeInvalidInput, "Provenance input_refs must not contain control characters", corr, 400, false)
		}
	}
	prov := raw.Clone()
	prov.ToolID = strings.TrimSpace(prov.ToolID)
	prov.ToolVersion = strings.TrimSpace(prov.ToolVersion)
	prov.CallID = strings.TrimSpace(prov.CallID)
	prov.RunID = strings.TrimSpace(prov.RunID)
	prov.ReceiptID = strings.TrimSpace(prov.ReceiptID)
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
	// STD-08: Per-state timestamp semantics (Partial uses ObservedAt and forbids CompletedAt;
	// terminal states require StartedAt + CompletedAt >= StartedAt; pre-runtime refusals use ObservedAt and forbid CompletedAt).
	switch execState {
	case ToolExecStatePartial:
		if prov.StartedAt.IsZero() || prov.ObservedAt.IsZero() || prov.ObservedAt.Before(prov.StartedAt) {
			return "", ToolCallProvenance{}, NewError(ErrorCodeInvalidInput, "Non-terminal partial provenance requires non-zero UTC started_at and observed_at with observed_at >= started_at (STD-08)", corr, 400, false)
		}
		if !prov.CompletedAt.IsZero() {
			return "", ToolCallProvenance{}, NewError(ErrorCodeInvalidInput, "Non-terminal partial provenance must leave completed_at zero (STD-08)", corr, 400, false)
		}
	case ToolExecStateWarning:
		if prov.StartedAt.IsZero() {
			return "", ToolCallProvenance{}, NewError(ErrorCodeInvalidInput, "Warning provenance requires non-zero UTC started_at", corr, 400, false)
		}
		if !prov.CompletedAt.IsZero() {
			if prov.CompletedAt.Before(prov.StartedAt) {
				return "", ToolCallProvenance{}, NewError(ErrorCodeInvalidInput, "Provenance completed_at cannot predate started_at", corr, 400, false)
			}
		} else if prov.ObservedAt.IsZero() || prov.ObservedAt.Before(prov.StartedAt) {
			return "", ToolCallProvenance{}, NewError(ErrorCodeInvalidInput, "Non-terminal warning provenance requires observed_at >= started_at when completed_at is zero (STD-08)", corr, 400, false)
		}
	case ToolExecStatePermissionBlocked:
		if !prov.CompletedAt.IsZero() || !prov.StartedAt.IsZero() {
			return "", ToolCallProvenance{}, NewError(ErrorCodeInvalidInput, "Pre-runtime permission-blocked provenance must not fabricate started_at or completed_at (STD-08)", corr, 400, false)
		}
		if prov.ObservedAt.IsZero() {
			return "", ToolCallProvenance{}, NewError(ErrorCodeInvalidInput, "Pre-runtime refusal provenance requires non-zero UTC observed_at (STD-08)", corr, 400, false)
		}
	case ToolExecStateRuntimeUnavailable, ToolExecStateUnsupported:
		if prov.CompletedAt.IsZero() {
			// Pre-runtime refusal semantics: zero started_at & completed_at, non-zero observed_at.
			if !prov.StartedAt.IsZero() {
				return "", ToolCallProvenance{}, NewError(ErrorCodeInvalidInput, "Pre-runtime blocked/unavailable/unsupported provenance must not fabricate started_at (STD-08)", corr, 400, false)
			}
			if prov.ObservedAt.IsZero() {
				return "", ToolCallProvenance{}, NewError(ErrorCodeInvalidInput, "Pre-runtime refusal provenance requires non-zero UTC observed_at (STD-08)", corr, 400, false)
			}
		} else {
			// Post-handoff terminal refusal semantics: completed_at >= started_at (if started_at non-zero).
			if !prov.StartedAt.IsZero() && prov.CompletedAt.Before(prov.StartedAt) {
				return "", ToolCallProvenance{}, NewError(ErrorCodeInvalidInput, "Provenance completed_at cannot predate started_at", corr, 400, false)
			}
		}
	default:
		if prov.StartedAt.IsZero() || prov.CompletedAt.IsZero() || prov.CompletedAt.Before(prov.StartedAt) {
			return "", ToolCallProvenance{}, NewError(ErrorCodeInvalidInput, "Provenance requires valid non-zero UTC started_at and completed_at with completed_at >= started_at", corr, 400, false)
		}
	}
	switch prov.FreshnessStatus {
	case "":
		prov.FreshnessStatus = "unknown"
	case "fresh", "stale", "unknown":
	default:
		return "", ToolCallProvenance{}, NewError(ErrorCodeInvalidInput, fmt.Sprintf("Invalid provenance freshness_status %q", raw.FreshnessStatus), corr, 400, false)
	}

	effectiveEnv := strings.TrimSpace(ac.EnvironmentID)
	if effectiveEnv == "" {
		effectiveEnv = strings.TrimSpace(contract.EnvironmentID)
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
	return effectiveEnv, prov, nil
}

func redactProvenance(p ToolCallProvenance, sortedSecrets []string) ToolCallProvenance {
	cp := p.Clone()
	cp.CallID = redactOutputText(cp.CallID, sortedSecrets)
	cp.RunID = redactOutputText(cp.RunID, sortedSecrets)
	cp.ReceiptID = redactOutputText(cp.ReceiptID, sortedSecrets)
	cp.CallerPrincipalID = redactOutputText(cp.CallerPrincipalID, sortedSecrets)
	cp.RuntimeSource = redactOutputText(cp.RuntimeSource, sortedSecrets)
	for i, ref := range cp.InputRefs {
		cp.InputRefs[i] = redactOutputText(ref, sortedSecrets)
	}
	return cp
}

func sanitizeArtifactRefs(refs []OutputArtifactRef, tenantID, effectiveEnv string, ac AuthContext, supportsArtifacts, canReadRestricted, canReadInvestigateArtifact, hasGovernResultRead bool, sortedSecrets []string, corr string) ([]OutputArtifactRef, string, *ErrorEnvelope) {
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
		owner := strings.TrimSpace(a.Owner)
		sha := strings.TrimSpace(a.SHA256)
		if refID == "" || kind == "" || hasControlRune(refID) || hasControlRune(kind) || hasControlRune(a.EnvironmentID) || hasControlRune(owner) || hasControlRune(sha) || isWildcardScopeSelector(refID) {
			return nil, "", NewError(ErrorCodeInvalidInput, "Artifact reference contains invalid, empty, wildcard, or control-character fields", corr, 400, false)
		}
		isGovernResultRef := isReadOnlyGovernResultRef(kind, owner, a.ReadOnly)
		if isForbiddenArtifactKind(kind) && !isGovernResultRef {
			return nil, "", NewError(ErrorCodeAutoPromotionForbidden, "Artifact reference kind cannot claim automatic promotion to a business object (CAP-STD-005)", corr, 400, false)
		}
		if aTenant != tenantID || isWildcardScopeSelector(aEnv) {
			return nil, "", NewError(ErrorCodeCrossScopeBlocked, "Artifact reference violates tenant or environment isolation (cross-scope-blocked)", corr, 403, false)
		}
		if (observedEnv != "" && aEnv != observedEnv) || (aEnv != "" && sawEmptyEnv) {
			return nil, "", NewError(ErrorCodeCrossScopeBlocked, "Artifact reference environment does not match call environment (cross-scope-blocked)", corr, 403, false)
		}
		if aEnv != "" {
			if !contractMatchesCallerEnv(ac, aEnv) {
				return nil, "", NewError(ErrorCodeCrossScopeBlocked, "Artifact reference environment is not authorized (cross-scope-blocked)", corr, 403, false)
			}
			observedEnv = aEnv
		} else {
			sawEmptyEnv = true
			if len(ac.AuthorizedEnvironments) > 0 {
				return nil, "", NewError(ErrorCodeCrossScopeBlocked, "Artifact reference environment is not authorized (cross-scope-blocked)", corr, 403, false)
			}
		}
		if isGovernResultRef && !hasGovernResultRead {
			return nil, "", NewPermissionDeniedError(PermGovernResultRead, corr)
		}
		if owner == "" {
			owner = "unknown"
		}
		unmaskAllowed := canReadRestricted
		if strings.EqualFold(owner, "investigate") {
			unmaskAllowed = canReadInvestigateArtifact
		} else if strings.EqualFold(owner, "govern") {
			unmaskAllowed = canReadRestricted && hasGovernResultRead
		}
		if a.Restricted && !unmaskAllowed {
			refID = outputRestrictedMarker
			sha = ""
		} else {
			refID = redactOutputText(refID, sortedSecrets)
			sha = redactOutputText(sha, sortedSecrets)
		}
		out = append(out, OutputArtifactRef{
			RefID:         refID,
			Kind:          redactOutputText(kind, sortedSecrets),
			TenantID:      aTenant,
			EnvironmentID: aEnv,
			Owner:         redactOutputText(owner, sortedSecrets),
			SHA256:        sha,
			Restricted:    a.Restricted,
			ReadOnly:      true,
		})
	}
	return out, observedEnv, nil
}

type outputSanitizer struct {
	sensitive         map[string]bool
	restricted        map[string]bool
	canReadRestricted bool
	sortedSecrets     []string
	masked            map[string]bool
	restrictedSeen    map[string]bool
	visiting          map[deepCopyVisitKey]bool
}

func newOutputSanitizer(sensitive, restricted map[string]bool, canReadRestricted bool, sortedSecrets []string) *outputSanitizer {
	return &outputSanitizer{
		sensitive:         sensitive,
		restricted:        restricted,
		canReadRestricted: canReadRestricted,
		sortedSecrets:     sortedSecrets,
		masked:            make(map[string]bool),
		restrictedSeen:    make(map[string]bool),
		visiting:          make(map[deepCopyVisitKey]bool),
	}
}

func (w *outputSanitizer) sanitizeKey(rawKey string) (string, bool) {
	safe := redactOutputText(rawKey, w.sortedSecrets)
	return safe, safe != rawKey
}

func assignSanitizedKey(out map[string]any, baseKey string, val any) {
	if _, exists := out[baseKey]; !exists {
		out[baseKey] = val
		return
	}
	for n := 2; ; n++ {
		cand := fmt.Sprintf("%s#%d", baseKey, n)
		if _, exists := out[cand]; !exists {
			out[cand] = val
			return
		}
	}
}

func redactStringSlice(values, sortedSecrets []string) []string {
	if values == nil {
		return nil
	}
	seen := make(map[string]bool, len(values))
	out := make([]string, 0, len(values))
	for _, v := range values {
		safe := redactOutputText(v, sortedSecrets)
		if !seen[safe] {
			seen[safe] = true
			out = append(out, safe)
		}
	}
	return out
}

func (w *outputSanitizer) classifyKey(rawKey, safeKey string, keyRedacted bool) (redact, restrict bool) {
	trimmed := strings.TrimSpace(rawKey)
	safeTrimmed := strings.TrimSpace(safeKey)
	lower := strings.ToLower(trimmed)
	if w.sensitive[lower] || looksLikeSensitiveParamName(trimmed) {
		w.masked[safeTrimmed] = true
		return true, false
	}
	if keyRedacted {
		w.masked[safeTrimmed] = true
	}
	if w.restricted[lower] && !w.canReadRestricted {
		w.restrictedSeen[safeTrimmed] = true
		return false, true
	}
	return false, false
}

func (w *outputSanitizer) sanitizeMap(in map[string]any, depth int) map[string]any {
	if in == nil {
		return nil
	}
	if depth >= maxOutputRecursionDepth {
		return map[string]any{"_truncated": "max-depth-exceeded"}
	}
	keys := make([]string, 0, len(in))
	for k := range in {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make(map[string]any, len(in))
	for _, k := range keys {
		safeKey, keyRedacted := w.sanitizeKey(k)
		if redact, restrict := w.classifyKey(k, safeKey, keyRedacted); redact {
			assignSanitizedKey(out, safeKey, outputRedactedMarker)
		} else if restrict {
			assignSanitizedKey(out, safeKey, outputRestrictedMarker)
		} else {
			assignSanitizedKey(out, safeKey, w.sanitizeAny(in[k], depth+1))
		}
	}
	return out
}

func (w *outputSanitizer) sanitizeAny(v any, depth int) any {
	if v == nil {
		return nil
	}
	if depth >= maxOutputRecursionDepth {
		return "[MAX_DEPTH]"
	}
	switch tv := v.(type) {
	case string:
		return redactOutputText(tv, w.sortedSecrets)
	case []byte:
		if tv == nil {
			return nil
		}
		return redactOutputText(string(tv), w.sortedSecrets)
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
	case time.Time:
		return tv
	}
	return w.sanitizeReflect(reflect.ValueOf(v), depth)
}

func (w *outputSanitizer) sanitizeReflect(rv reflect.Value, depth int) any {
	if !rv.IsValid() {
		return nil
	}
	if depth >= maxOutputRecursionDepth {
		return "[MAX_DEPTH]"
	}
	switch rv.Kind() {
	case reflect.Interface, reflect.Pointer:
		if rv.IsNil() {
			return nil
		}
		if rv.Kind() == reflect.Pointer {
			key := deepCopyVisitKey{ptr: rv.Pointer(), typ: rv.Type()}
			if w.visiting[key] {
				return "[CYCLE]"
			}
			w.visiting[key] = true
			defer delete(w.visiting, key)
		}
		return w.sanitizeAny(rv.Elem().Interface(), depth+1)
	case reflect.String:
		return redactOutputText(rv.String(), w.sortedSecrets)
	case reflect.Map:
		if rv.IsNil() {
			return nil
		}
		key := deepCopyVisitKey{ptr: rv.Pointer(), typ: rv.Type()}
		if w.visiting[key] {
			return "[CYCLE]"
		}
		w.visiting[key] = true
		defer delete(w.visiting, key)
		type reflectMapEntry struct {
			key string
			val reflect.Value
		}
		entries := make([]reflectMapEntry, 0, rv.Len())
		iter := rv.MapRange()
		for iter.Next() {
			entries = append(entries, reflectMapEntry{key: fmt.Sprint(iter.Key().Interface()), val: iter.Value()})
		}
		sort.Slice(entries, func(i, j int) bool { return entries[i].key < entries[j].key })
		out := make(map[string]any, len(entries))
		for _, entry := range entries {
			safeKey, keyRedacted := w.sanitizeKey(entry.key)
			if redact, restrict := w.classifyKey(entry.key, safeKey, keyRedacted); redact {
				assignSanitizedKey(out, safeKey, outputRedactedMarker)
			} else if restrict {
				assignSanitizedKey(out, safeKey, outputRestrictedMarker)
			} else {
				assignSanitizedKey(out, safeKey, w.sanitizeAny(entry.val.Interface(), depth+1))
			}
		}
		return out
	case reflect.Slice, reflect.Array:
		if rv.Kind() == reflect.Slice {
			if rv.IsNil() {
				return nil
			}
			key := deepCopyVisitKey{ptr: rv.Pointer(), typ: rv.Type(), length: rv.Len()}
			if w.visiting[key] {
				return "[CYCLE]"
			}
			w.visiting[key] = true
			defer delete(w.visiting, key)
		}
		out := make([]any, rv.Len())
		for i := 0; i < rv.Len(); i++ {
			out[i] = w.sanitizeAny(rv.Index(i).Interface(), depth+1)
		}
		return out
	case reflect.Struct:
		rt := rv.Type()
		out := make(map[string]any, rt.NumField())
		for i := 0; i < rt.NumField(); i++ {
			sf := rt.Field(i)
			if !sf.IsExported() {
				continue
			}
			fieldName := structFieldJSONName(sf)
			if fieldName == "-" {
				continue
			}
			safeField, fieldRedacted := w.sanitizeKey(fieldName)
			if r1, x1 := w.classifyKey(sf.Name, safeField, fieldRedacted); r1 {
				assignSanitizedKey(out, safeField, outputRedactedMarker)
				continue
			} else if x1 {
				assignSanitizedKey(out, safeField, outputRestrictedMarker)
				continue
			}
			if r2, x2 := w.classifyKey(fieldName, safeField, fieldRedacted); r2 {
				assignSanitizedKey(out, safeField, outputRedactedMarker)
				continue
			} else if x2 {
				assignSanitizedKey(out, safeField, outputRestrictedMarker)
				continue
			}
			assignSanitizedKey(out, safeField, w.sanitizeAny(rv.Field(i).Interface(), depth+1))
		}
		return out
	default:
		return deepCopyValue(rv.Interface())
	}
}

func structFieldJSONName(sf reflect.StructField) string {
	tag := sf.Tag.Get("json")
	if tag == "-" {
		return "-"
	}
	if name, _, _ := strings.Cut(tag, ","); strings.TrimSpace(name) != "" {
		return strings.TrimSpace(name)
	}
	return sf.Name
}

func sortSecretsDesc(rawSecrets []string) []string {
	if len(rawSecrets) == 0 {
		return nil
	}
	cp := make([]string, 0, len(rawSecrets))
	for _, s := range rawSecrets {
		if s != "" {
			cp = append(cp, s)
		}
	}
	sort.Slice(cp, func(i, j int) bool { return len(cp[i]) > len(cp[j]) })
	return cp
}

func redactOutputText(text string, sortedSecrets []string) string {
	out := text
	for _, sec := range sortedSecrets {
		if sec != "" {
			out = strings.ReplaceAll(out, sec, outputRedactedMarker)
		}
	}
	out = inlineAuthHeaderPattern.ReplaceAllString(out, "${1}${2} "+outputRedactedMarker)
	out = inlineBearerPattern.ReplaceAllString(out, "Bearer "+outputRedactedMarker)
	out = inlineCredURLPattern.ReplaceAllString(out, "${1}${2}:"+outputRedactedMarker+"@")
	out = inlineTokenPattern.ReplaceAllString(out, "${1}"+outputRedactedMarker)
	out = inlineSecretKVPattern.ReplaceAllString(out, "${1}${2}"+outputRedactedMarker)
	return out
}

func computeSealedOutcomeDigest(o ToolExecutionOutcome) (string, error) {
	envelope := struct {
		Valid              bool                    `json:"valid"`
		ToolID             string                  `json:"tool_id"`
		ToolVersion        string                  `json:"tool_version"`
		TenantID           string                  `json:"tenant_id"`
		EnvironmentID      string                  `json:"environment_id,omitempty"`
		ProvenanceVerified bool                    `json:"provenance_verified"`
		TraceRef           string                  `json:"trace_ref,omitempty"`
		State              ToolExecutionState      `json:"state"`
		Stale              bool                    `json:"stale"`
		PartialPreserved   bool                    `json:"partial_preserved"`
		StructuredOutput   map[string]any          `json:"structured_output,omitempty"`
		HumanSummary       string                  `json:"human_summary,omitempty"`
		ArtifactRefs       []OutputArtifactRef     `json:"artifact_refs,omitempty"`
		Warnings           []TechnicalWarning      `json:"warnings,omitempty"`
		Error              *ExecutionError         `json:"error,omitempty"`
		MaskedFields       []string                `json:"masked_fields,omitempty"`
		RestrictedFields   []string                `json:"restricted_fields,omitempty"`
		ValidationIssues   []OutputValidationIssue `json:"validation_issues,omitempty"`
		Provenance         ToolCallProvenance      `json:"provenance"`
	}{
		Valid:              o.Valid,
		ToolID:             o.ToolID,
		ToolVersion:        o.ToolVersion,
		TenantID:           o.TenantID,
		EnvironmentID:      o.EnvironmentID,
		ProvenanceVerified: o.ProvenanceVerified,
		TraceRef:           o.TraceRef,
		State:              o.State,
		Stale:              o.Stale,
		PartialPreserved:   o.PartialPreserved,
		StructuredOutput:   o.StructuredOutput,
		HumanSummary:       o.HumanSummary,
		ArtifactRefs:       o.ArtifactRefs,
		Warnings:           o.Warnings,
		Error:              o.Error,
		MaskedFields:       o.MaskedFields,
		RestrictedFields:   o.RestrictedFields,
		ValidationIssues:   o.ValidationIssues,
		Provenance:         o.Provenance,
	}
	raw, err := json.Marshal(envelope)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return "sha256:" + hex.EncodeToString(sum[:]), nil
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
	for _, split := range []bool{false, true} {
		norm := strings.Trim(normalizeAgentScanField(key, split), "_")
		switch norm {
		case "auto_promote", "auto_promote_to", "auto_promoted",
			"allow_auto_promotion", "auto_promotion_target",
			"create_result", "create_govern_result", "promote_to_result", "auto_create_result",
			"create_evidence", "promote_to_evidence", "auto_create_evidence",
			"create_finding", "promote_to_finding", "auto_create_finding",
			"create_incident", "promote_to_incident", "auto_create_incident",
			"requalify_as", "business_outcome_claimed":
			return true
		}
	}
	return false
}

func isAllowedTechnicalOutcomeClaim(claim string) bool {
	norm := strings.ReplaceAll(strings.ToLower(strings.TrimSpace(claim)), "-", "_")
	switch norm {
	case "", "technical_only", "technical_output", "technical_only_unqualified":
		return true
	default:
		return false
	}
}

// isReadOnlyGovernResultRef permits reading a distinct related Govern Result reference per CAP-STD-005 §9.
// Mutable, non-Govern, or promotion-directive kinds remain strictly rejected.
func isReadOnlyGovernResultRef(kind, owner string, readOnly bool) bool {
	norm := strings.ReplaceAll(strings.ToLower(strings.TrimSpace(kind)), "-", "_")
	return readOnly && strings.EqualFold(strings.TrimSpace(owner), "govern") && (norm == "result" || norm == "govern_result")
}

func isForbiddenArtifactKind(kind string) bool {
	norm := strings.ReplaceAll(strings.ToLower(strings.TrimSpace(kind)), "-", "_")
	for _, kw := range []string{"result", "evidence", "finding", "incident", "govern", "verdict"} {
		if strings.Contains(norm, kw) {
			return true
		}
	}
	return false
}

// hasForbiddenPromotionReflect fails CLOSED (returns true) on promotion keys, cycles, or depth overflow.
func hasForbiddenPromotionReflect(rv reflect.Value, visiting map[deepCopyVisitKey]bool, depth int) bool {
	if !rv.IsValid() {
		return false
	}
	if depth >= maxOutputRecursionDepth {
		return true
	}
	switch rv.Kind() {
	case reflect.Interface, reflect.Pointer:
		if rv.IsNil() {
			return false
		}
		if rv.Kind() == reflect.Pointer {
			key := deepCopyVisitKey{ptr: rv.Pointer(), typ: rv.Type()}
			if visiting[key] {
				return true
			}
			visiting[key] = true
			defer delete(visiting, key)
		}
		return hasForbiddenPromotionReflect(rv.Elem(), visiting, depth+1)
	case reflect.Map:
		if rv.IsNil() {
			return false
		}
		key := deepCopyVisitKey{ptr: rv.Pointer(), typ: rv.Type()}
		if visiting[key] {
			return true
		}
		visiting[key] = true
		defer delete(visiting, key)
		iter := rv.MapRange()
		for iter.Next() {
			mk := fmt.Sprint(iter.Key().Interface())
			val := iter.Value()
			if isForbiddenPromotionKey(mk) && isTruthyClaimReflect(val) {
				return true
			}
			if hasForbiddenPromotionReflect(val, visiting, depth+1) {
				return true
			}
		}
	case reflect.Slice, reflect.Array:
		if rv.Kind() == reflect.Slice {
			if rv.IsNil() {
				return false
			}
			key := deepCopyVisitKey{ptr: rv.Pointer(), typ: rv.Type(), length: rv.Len()}
			if visiting[key] {
				return true
			}
			visiting[key] = true
			defer delete(visiting, key)
		}
		for i := 0; i < rv.Len(); i++ {
			if hasForbiddenPromotionReflect(rv.Index(i), visiting, depth+1) {
				return true
			}
		}
	case reflect.Struct:
		rt := rv.Type()
		for i := 0; i < rt.NumField(); i++ {
			sf := rt.Field(i)
			if !sf.IsExported() {
				continue
			}
			fv := rv.Field(i)
			jName := structFieldJSONName(sf)
			if (isForbiddenPromotionKey(sf.Name) || (jName != "-" && isForbiddenPromotionKey(jName))) && isTruthyClaimReflect(fv) {
				return true
			}
			if hasForbiddenPromotionReflect(fv, visiting, depth+1) {
				return true
			}
		}
	}
	return false
}

func isTruthyClaimReflect(rv reflect.Value) bool {
	if !rv.IsValid() {
		return false
	}
	seen := make(map[deepCopyVisitKey]bool)
	for steps := 0; rv.Kind() == reflect.Interface || rv.Kind() == reflect.Pointer; steps++ {
		if steps >= maxOutputRecursionDepth {
			return true
		}
		if rv.IsNil() {
			return false
		}
		if rv.Kind() == reflect.Pointer {
			key := deepCopyVisitKey{ptr: rv.Pointer(), typ: rv.Type()}
			if seen[key] {
				return true
			}
			seen[key] = true
		}
		rv = rv.Elem()
	}
	switch rv.Kind() {
	case reflect.Bool:
		return rv.Bool()
	case reflect.String:
		s := strings.TrimSpace(rv.String())
		return s != "" && !strings.EqualFold(s, "false") && !strings.EqualFold(s, "none")
	default:
		return !rv.IsZero()
	}
}

func consumerProductContract(product string) (owner, requiredPerm string, ok bool) {
	switch product {
	case "investigate":
		return "Investigate", PermInvestigateArtifactRead, true
	case "govern":
		return "Govern", PermGovernResultRead, true
	case "command":
		return "Command", PermCommandRead, true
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
	if !hasControlRune(corrID) {
		if c := strings.TrimSpace(corrID); c != "" {
			return c
		}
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
