package studiocatalog

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
)

const auditRedactedSentinel = "__CMDR_REDACTED__"

var auditSecretKVPattern = regexp.MustCompile(`(?i)([A-Za-z0-9_.-]*(?:password|passwd|passphrase|secret|token|api[_-]?key|access[_-]?key|private[_-]?key|auth[_-]?header|authorization))(["']?\s*[:=]\s*)(\[REDACTED\]|"[^"]*"|'[^']*'|[^\s,;}\]]+)`)

// scrubAuditText redacts inline secret-like tokens/credentials (auth headers, Bearer/Basic,
// credential URLs, JWTs, known API/cloud prefixes, quoted/unquoted/prefixed KV pairs including
// passwd and auth_header) and control characters before storing text in immutable audit trail
// entries (AUDIT-D).
func scrubAuditText(raw string) string {
	cleaned := strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, raw)
	cleaned = inlineAuthHeaderPattern.ReplaceAllString(cleaned, "${1}"+auditRedactedSentinel)
	cleaned = inlineBearerPattern.ReplaceAllString(cleaned, "Bearer "+auditRedactedSentinel)
	cleaned = inlineCredURLPattern.ReplaceAllString(cleaned, "${1}"+auditRedactedSentinel+"@")
	cleaned = inlineTokenPattern.ReplaceAllString(cleaned, "${1}"+auditRedactedSentinel)
	cleaned = auditSecretKVPattern.ReplaceAllString(cleaned, "${1}${2}"+auditRedactedSentinel)
	cleaned = strings.ReplaceAll(cleaned, auditRedactedSentinel, "[REDACTED]")
	return strings.TrimSpace(cleaned)
}

func sanitizeAuditCorrelationID(raw string) string {
	if cleaned := scrubAuditText(raw); cleaned != "" {
		return cleaned
	}
	return GenerateCorrelationID()
}

func sanitizeAuditActor(principalID string) string {
	// AUDIT-D: Strip control characters/secrets and never fabricate an authenticated role persona.
	if cleaned := scrubAuditText(principalID); cleaned != "" {
		return cleaned
	}
	return "unknown"
}

func equalStringSlicesIgnoreNil(a, b []string) bool {
	if len(a) == 0 && len(b) == 0 {
		return true
	}
	return reflect.DeepEqual(a, b)
}

// buildDraftMetadataAuditDiff computes exact lossless structured JSON pre-mutation vs post-mutation diffs
// for every changed draft metadata field (§71 / R-03).
func buildDraftMetadataAuditDiff(before, after *Asset) (string, string, error) {
	return buildStructuredMetadataAuditDiff(before, after)
}

// MetadataService defines the Class 0 metadata inspection and Class 2 draft metadata management operations (CAP-STD-002).
type MetadataService interface {
	ValidateMetadata(ctx context.Context, auth AuthContext, req ValidateMetadataRequest) (*ValidateMetadataResponse, error)
	SuggestClassificationAndTags(ctx context.Context, auth AuthContext, req SuggestTagsRequest) (*SuggestTagsResponse, error)
	AssignOwner(ctx context.Context, auth AuthContext, req AssignOwnerRequest) (*AssignOwnerResponse, error)
	UpdateDraftMetadata(ctx context.Context, auth AuthContext, req UpdateDraftMetadataRequest) (*UpdateDraftMetadataResponse, error)
	RecordSupersession(ctx context.Context, auth AuthContext, req RecordSupersessionRequest) (*RecordSupersessionResponse, error)
	GetSupersessionHistory(ctx context.Context, auth AuthContext, req SupersessionHistoryRequest) (*SupersessionHistoryResponse, error)
}

// ValidationSeverity defines severity levels for metadata validation findings.
type ValidationSeverity string

const (
	SeverityError   ValidationSeverity = "error"
	SeverityWarning ValidationSeverity = "warning"
	SeverityInfo    ValidationSeverity = "info"
)

// ValidationIssue represents a single validation finding on an asset.
type ValidationIssue struct {
	Field    string             `json:"field"`
	Message  string             `json:"message"`
	Severity ValidationSeverity `json:"severity"`
	Code     string             `json:"code"`
}

// MetadataValidationResult details the validation evaluation of an asset's metadata.
type MetadataValidationResult struct {
	Valid                 bool              `json:"valid"`
	State                 FunctionalState   `json:"state"`
	Issues                []ValidationIssue `json:"issues"`
	MissingRequiredFields []string          `json:"missing_required_fields"`
	ValidatedAt           time.Time         `json:"validated_at"`
}

// TagSuggestionResult provides deterministic tag and risk classification suggestions without requiring AI (REQ-PROD-016).
type TagSuggestionResult struct {
	SuggestedTags         []string           `json:"suggested_tags"`
	SuggestedRisk         RiskClassification `json:"suggested_risk"`
	SuggestedDeliveryMode DeliveryMode       `json:"suggested_delivery_mode"`
	Rationale             []string           `json:"rationale"`
	IsAIPowered           bool               `json:"is_ai_powered"` // Strictly false per REQ-PROD-016
}

// SupersessionHistoryNode represents a single linked node in an asset's supersession lineage.
type SupersessionHistoryNode struct {
	AssetID        string         `json:"asset_id"`
	Version        string         `json:"version"`
	LifecycleState LifecycleState `json:"lifecycle_state"`
	IsCurrent      bool           `json:"is_current"`
	IsActive       bool           `json:"is_active"`
	Supersedes     string         `json:"supersedes,omitempty"`
	SupersededBy   string         `json:"superseded_by,omitempty"`
	CreatedAt      time.Time      `json:"created_at"`
	UpdatedAt      time.Time      `json:"updated_at"`
	Owner          Owner          `json:"owner"`
	Summary        AssetSummary   `json:"summary"`
}

// ValidateMetadataRequest defines parameters for metadata validation inspection.
type ValidateMetadataRequest struct {
	TenantRef         string   `json:"tenant_ref"`
	AuthorizedTenants []string `json:"authorized_tenants,omitempty"`
	AssetID           string   `json:"asset_id"`
	CorrelationID     string   `json:"correlation_id,omitempty"`
}

// ValidateMetadataResponse returns validation results.
type ValidateMetadataResponse struct {
	AssetID    string                   `json:"asset_id"`
	Validation MetadataValidationResult `json:"validation"`
}

// SuggestTagsRequest defines parameters for deterministic tag and classification suggestion.
type SuggestTagsRequest struct {
	TenantRef         string   `json:"tenant_ref"`
	AuthorizedTenants []string `json:"authorized_tenants,omitempty"`
	AssetID           string   `json:"asset_id"`
	CorrelationID     string   `json:"correlation_id,omitempty"`
}

// SuggestTagsResponse returns deterministic tag suggestions.
type SuggestTagsResponse struct {
	AssetID     string              `json:"asset_id"`
	Suggestions TagSuggestionResult `json:"suggestions"`
}

// AssignOwnerRequest defines parameters for assigning or updating an asset's owner (Class 2).
type AssignOwnerRequest struct {
	TenantRef         string   `json:"tenant_ref"`
	AuthorizedTenants []string `json:"authorized_tenants,omitempty"`
	AssetID           string   `json:"asset_id"`
	ExpectedRevision  uint64   `json:"expected_revision,omitempty"`
	NewOwner          Owner    `json:"new_owner"`
	Actor             string   `json:"actor"`
	Reason            string   `json:"reason"`
	CorrelationID     string   `json:"correlation_id,omitempty"`
}

// AssignOwnerResponse returns the updated asset after owner assignment.
type AssignOwnerResponse struct {
	Asset         *Asset    `json:"asset"`
	PreviousOwner Owner     `json:"previous_owner"`
	AssignedAt    time.Time `json:"assigned_at"`
}

// UpdateDraftMetadataRequest defines parameters for updating draft metadata (Class 2).
type UpdateDraftMetadataRequest struct {
	TenantRef          string             `json:"tenant_ref"`
	AuthorizedTenants  []string           `json:"authorized_tenants,omitempty"`
	AssetID            string             `json:"asset_id"`
	ExpectedRevision   uint64             `json:"expected_revision,omitempty"`
	DisplayName        string             `json:"display_name,omitempty"`
	Description        string             `json:"description,omitempty"`
	Tags               []string           `json:"tags,omitempty"`
	RiskClassification RiskClassification `json:"risk_classification,omitempty"`
	DeliveryMode       DeliveryMode       `json:"delivery_mode,omitempty"`
	ExecutionClass     string             `json:"execution_class,omitempty"`
	IsAIPowered        *bool              `json:"is_ai_powered,omitempty"`
	HasNonAIFallback   *bool              `json:"has_non_ai_fallback,omitempty"`
	Actor              string             `json:"actor"`
	Reason             string             `json:"reason"`
	CorrelationID      string             `json:"correlation_id,omitempty"`
}

// UpdateDraftMetadataResponse returns updated asset and validation status.
type UpdateDraftMetadataResponse struct {
	Asset      *Asset                   `json:"asset"`
	Validation MetadataValidationResult `json:"validation"`
	UpdatedAt  time.Time                `json:"updated_at"`
}

// RecordSupersessionRequest defines parameters to link an older asset to a newer superseding asset (Class 2).
type RecordSupersessionRequest struct {
	TenantRef         string   `json:"tenant_ref"`
	AuthorizedTenants []string `json:"authorized_tenants,omitempty"`
	OlderAssetID      string   `json:"older_asset_id"`
	NewerAssetID      string   `json:"newer_asset_id"`
	Actor             string   `json:"actor"`
	Reason            string   `json:"reason"`
	CorrelationID     string   `json:"correlation_id,omitempty"`
}

// RecordSupersessionResponse returns updated asset summaries after supersession.
type RecordSupersessionResponse struct {
	OlderAsset AssetSummary `json:"older_asset"`
	NewerAsset AssetSummary `json:"newer_asset"`
	RecordedAt time.Time    `json:"recorded_at"`
}

// SupersessionHistoryRequest defines parameters to navigate historical supersession lineage.
type SupersessionHistoryRequest struct {
	TenantRef         string   `json:"tenant_ref"`
	AuthorizedTenants []string `json:"authorized_tenants,omitempty"`
	AssetID           string   `json:"asset_id"`
	CorrelationID     string   `json:"correlation_id,omitempty"`
}

// SupersessionHistoryResponse returns complete ordered lineage from root ancestor to latest active.
type SupersessionHistoryResponse struct {
	RootAssetID        string                    `json:"root_asset_id"`
	LatestAssetID      string                    `json:"latest_asset_id"`
	CurrentAssetID     string                    `json:"current_asset_id"`
	Chain              []SupersessionHistoryNode `json:"chain"`
	HasRestrictedLinks bool                      `json:"has_restricted_links,omitempty"`
}

// ValidateAssetMetadata performs deterministic validation of asset metadata without requiring AI (REQ-PROD-016).
// It verifies required fields, checks owner normalization, validates classifications, and determines functional state.
func ValidateAssetMetadata(asset *Asset) MetadataValidationResult {
	now := time.Now().UTC()
	if asset == nil {
		return MetadataValidationResult{
			Valid:                 false,
			State:                 FunctionalStateDraft,
			Issues:                []ValidationIssue{{Field: "asset", Message: "Asset is nil", Severity: SeverityError, Code: "nil_asset"}},
			MissingRequiredFields: []string{"asset"},
			ValidatedAt:           now,
		}
	}

	var issues []ValidationIssue
	var missingRequired []string

	// 1. Identity validation
	if strings.TrimSpace(asset.ID) == "" {
		issues = append(issues, ValidationIssue{
			Field:    "id",
			Message:  "Asset identifier is required and cannot be empty",
			Severity: SeverityError,
			Code:     "missing_id",
		})
		missingRequired = append(missingRequired, "id")
	}

	// 2. Tenant validation
	if strings.TrimSpace(asset.TenantID) == "" {
		issues = append(issues, ValidationIssue{
			Field:    "tenant_id",
			Message:  "Tenant identifier is required and cannot be empty",
			Severity: SeverityError,
			Code:     "missing_tenant_id",
		})
		missingRequired = append(missingRequired, "tenant_id")
	}

	// 3. Type validation
	if !IsValidAssetKind(asset.Type) {
		issues = append(issues, ValidationIssue{
			Field:    "type",
			Message:  fmt.Sprintf("Invalid or unassigned asset kind %q", asset.Type),
			Severity: SeverityError,
			Code:     "invalid_type",
		})
		missingRequired = append(missingRequired, "type")
	}

	// 4. Name validation
	if strings.TrimSpace(asset.Name) == "" {
		issues = append(issues, ValidationIssue{
			Field:    "name",
			Message:  "Asset name is required and cannot be empty",
			Severity: SeverityError,
			Code:     "missing_name",
		})
		missingRequired = append(missingRequired, "name")
	}

	// 5. Version validation
	if strings.TrimSpace(asset.Version.SemVer) == "" {
		issues = append(issues, ValidationIssue{
			Field:    "version.semver",
			Message:  "Semantic version is required and cannot be empty",
			Severity: SeverityError,
			Code:     "missing_semver",
		})
		missingRequired = append(missingRequired, "version.semver")
	}

	// 6. Owner validation (REQ-OBJ-009)
	// Missing or unrecognized owner must normalize to explicit "owner unknown" without fabrication.
	if asset.Owner.IsUnknown || strings.TrimSpace(asset.Owner.OwnerID) == "" || strings.TrimSpace(asset.Owner.OwnerName) == "" {
		issues = append(issues, ValidationIssue{
			Field:    "owner",
			Message:  "Asset owner is unknown or absent; normalized to explicit 'owner unknown' per REQ-OBJ-009",
			Severity: SeverityInfo,
			Code:     "owner_unknown",
		})
	}

	// 7. Risk classification check
	if strings.TrimSpace(string(asset.RiskClassification)) == "" {
		issues = append(issues, ValidationIssue{
			Field:    "risk_classification",
			Message:  "Risk classification is not specified; defaulting to partial state",
			Severity: SeverityWarning,
			Code:     "missing_risk_classification",
		})
	}

	// 8. Delivery mode check
	if strings.TrimSpace(string(asset.DeliveryMode)) == "" {
		issues = append(issues, ValidationIssue{
			Field:    "delivery_mode",
			Message:  "Delivery mode is not specified",
			Severity: SeverityInfo,
			Code:     "missing_delivery_mode",
		})
	}

	// 9. Functional state resolution
	var resolvedState FunctionalState
	hasErrors := false
	for _, issue := range issues {
		if issue.Severity == SeverityError {
			hasErrors = true
			break
		}
	}

	if hasErrors {
		resolvedState = FunctionalStateDraft
	} else if asset.LifecycleState == LifecycleStateSuperseded || asset.Supersession.IsSuperseded {
		resolvedState = FunctionalStateSuperseded
	} else if asset.LifecycleState == LifecycleStateDeprecated {
		resolvedState = FunctionalStateDeprecated
	} else if len(issues) > 0 {
		// Contains warnings or info (e.g. missing risk classification or owner unknown)
		resolvedState = FunctionalStatePartial
	} else {
		resolvedState = FunctionalStateComplete
	}

	return MetadataValidationResult{
		Valid:                 !hasErrors,
		State:                 resolvedState,
		Issues:                issues,
		MissingRequiredFields: missingRequired,
		ValidatedAt:           now,
	}
}

// SuggestAssetTagsAndClassification generates deterministic tag and risk classification suggestions without calling AI (REQ-PROD-016).
func SuggestAssetTagsAndClassification(asset *Asset) TagSuggestionResult {
	if asset == nil {
		return TagSuggestionResult{
			SuggestedTags:         nil,
			SuggestedRisk:         RiskClassificationLow,
			SuggestedDeliveryMode: DeliveryModePlanned,
			Rationale:             []string{"Asset is nil; default low risk applied"},
			IsAIPowered:           false,
		}
	}

	tagSet := make(map[string]bool)
	var rationale []string

	// Tag by asset kind
	tagSet[string(asset.Type)] = true
	rationale = append(rationale, fmt.Sprintf("Added tag %q from asset kind", asset.Type))

	// Keyword-based deterministic tag discovery
	textCorpus := strings.ToLower(fmt.Sprintf("%s %s %s", asset.Name, asset.DisplayName, asset.Description))

	securityKeywords := map[string]string{
		"detect":      "detection",
		"alert":       "alerting",
		"threat":      "threat-intel",
		"incident":    "incident-response",
		"siem":        "siem",
		"edr":         "edr",
		"wazuh":       "wazuh-agent",
		"forensic":    "forensics",
		"report":      "reporting",
		"audit":       "compliance",
		"remediate":   "remediation",
		"containment": "containment",
		"isolate":     "containment",
		"secret":      "credentials",
	}

	for kw, tag := range securityKeywords {
		if strings.Contains(textCorpus, kw) {
			tagSet[tag] = true
			rationale = append(rationale, fmt.Sprintf("Added tag %q from keyword match %q", tag, kw))
		}
	}

	// Preserve existing tags
	for _, t := range asset.Tags {
		trimmed := strings.ToLower(strings.TrimSpace(t))
		if trimmed != "" {
			tagSet[trimmed] = true
		}
	}

	var suggestedTags []string
	for t := range tagSet {
		suggestedTags = append(suggestedTags, t)
	}

	// Risk classification rules (deterministic)
	suggestedRisk := RiskClassificationLow
	hasCriticalActions := strings.Contains(textCorpus, "terminate") ||
		strings.Contains(textCorpus, "isolate") ||
		strings.Contains(textCorpus, "delete") ||
		strings.Contains(textCorpus, "containment")

	hasSecretDeps := false
	for _, dep := range asset.Dependencies {
		if dep.Kind == "secret_reference" {
			hasSecretDeps = true
			break
		}
	}

	if hasCriticalActions {
		suggestedRisk = RiskClassificationCritical
		rationale = append(rationale, "Critical risk suggested due to containment, isolation, or destructive capabilities")
	} else if hasSecretDeps || asset.Type == AssetKindAutomationAgent || asset.Type == AssetKindAgentTeam {
		suggestedRisk = RiskClassificationHigh
		rationale = append(rationale, "High risk suggested due to credential dependencies or autonomous agent execution")
	} else if asset.Type == AssetKindWorkflow || len(asset.Parameters) > 3 {
		suggestedRisk = RiskClassificationMedium
		rationale = append(rationale, "Medium risk suggested due to complex multi-step workflow structure")
	} else {
		suggestedRisk = RiskClassificationLow
		rationale = append(rationale, "Low risk assigned for baseline read-only or inspection capability")
	}

	// Delivery mode suggestion
	suggestedDelivery := DeliveryModePlanned
	if asset.LifecycleState == LifecycleStatePublished {
		suggestedDelivery = DeliveryModeDelivered
	} else if asset.LifecycleState == LifecycleStateReview || asset.LifecycleState == LifecycleStateApproved {
		suggestedDelivery = DeliveryModePreview
	} else if asset.LifecycleState == LifecycleStateDeprecated || asset.LifecycleState == LifecycleStateSuperseded {
		suggestedDelivery = DeliveryModeDeprecated
	}

	return TagSuggestionResult{
		SuggestedTags:         suggestedTags,
		SuggestedRisk:         suggestedRisk,
		SuggestedDeliveryMode: suggestedDelivery,
		Rationale:             rationale,
		IsAIPowered:           false,
	}
}

// ValidateMetadata implements Class 0 metadata inspection validation.
func (s *DefaultCatalogService) ValidateMetadata(ctx context.Context, auth AuthContext, req ValidateMetadataRequest) (*ValidateMetadataResponse, error) {
	corrID := req.CorrelationID
	if corrID == "" {
		corrID = GenerateCorrelationID()
	}

	// 1. Tenant validation
	if errEnv := ValidateTenantScope(auth, req.TenantRef, corrID); errEnv != nil {
		return nil, errEnv
	}

	// 2. Base library permission check
	if !auth.HasPermission(PermStudioLibraryRead) {
		return nil, NewPermissionDeniedError(PermStudioLibraryRead, corrID)
	}

	// 3. Asset ID check
	if strings.TrimSpace(req.AssetID) == "" {
		return nil, NewError(ErrorCodeMissingAssetID, "Asset ID is required", corrID, 400, false)
	}

	// 4. Retrieve asset from store within validated tenant and caller environment scope
	asset, err := s.getScopedAsset(ctx, auth, req.TenantRef, req.AssetID)
	if err != nil {
		return nil, NewError(ErrorCodeInternalError, fmt.Sprintf("Failed to retrieve asset: %v", err), corrID, 500, false)
	}

	if asset == nil {
		return nil, NewAssetNotFoundError(req.AssetID, req.TenantRef, corrID)
	}

	// Re-evaluate asset-specific read permission
	if !auth.CanReadAssetKind(asset.Type) {
		return nil, NewPermissionDeniedError(fmt.Sprintf("read permission for %s", asset.Type), corrID)
	}

	// 5. Evaluate deterministic validation
	valResult := ValidateAssetMetadata(asset)

	return &ValidateMetadataResponse{
		AssetID:    asset.ID,
		Validation: valResult,
	}, nil
}

// SuggestClassificationAndTags implements deterministic tag and classification suggestion without AI.
func (s *DefaultCatalogService) SuggestClassificationAndTags(ctx context.Context, auth AuthContext, req SuggestTagsRequest) (*SuggestTagsResponse, error) {
	corrID := req.CorrelationID
	if corrID == "" {
		corrID = GenerateCorrelationID()
	}

	// 1. Tenant validation
	if errEnv := ValidateTenantScope(auth, req.TenantRef, corrID); errEnv != nil {
		return nil, errEnv
	}

	// 2. Base library permission check
	if !auth.HasPermission(PermStudioLibraryRead) {
		return nil, NewPermissionDeniedError(PermStudioLibraryRead, corrID)
	}

	// 3. Asset ID check
	if strings.TrimSpace(req.AssetID) == "" {
		return nil, NewError(ErrorCodeMissingAssetID, "Asset ID is required", corrID, 400, false)
	}

	// 4. Retrieve asset within validated tenant and caller environment scope
	asset, err := s.getScopedAsset(ctx, auth, req.TenantRef, req.AssetID)
	if err != nil {
		return nil, NewError(ErrorCodeInternalError, fmt.Sprintf("Failed to retrieve asset: %v", err), corrID, 500, false)
	}

	if asset == nil {
		return nil, NewAssetNotFoundError(req.AssetID, req.TenantRef, corrID)
	}

	// Re-evaluate asset-specific read permission
	if !auth.CanReadAssetKind(asset.Type) {
		return nil, NewPermissionDeniedError(fmt.Sprintf("read permission for %s", asset.Type), corrID)
	}

	// 5. Compute suggestions
	suggestions := SuggestAssetTagsAndClassification(asset)

	return &SuggestTagsResponse{
		AssetID:     asset.ID,
		Suggestions: suggestions,
	}, nil
}

// AssignOwner implements Class 2 assignment of owner reference with explicit unknown fallback (REQ-OBJ-009).
func (s *DefaultCatalogService) AssignOwner(ctx context.Context, auth AuthContext, req AssignOwnerRequest) (*AssignOwnerResponse, error) {
	corrID := sanitizeAuditCorrelationID(req.CorrelationID)

	// 1. Tenant validation & active-tenant mutation guard (forbids cross-tenant mutation even under MSSP ATS)
	if errEnv := ValidateTenantScope(auth, req.TenantRef, corrID); errEnv != nil {
		return nil, errEnv
	}
	if errEnv := RequireActiveTenantMutation(auth, req.TenantRef, corrID); errEnv != nil {
		return nil, errEnv
	}

	// 2. Base library permission check
	if !auth.HasPermission(PermStudioLibraryRead) {
		return nil, NewPermissionDeniedError(PermStudioLibraryRead, corrID)
	}

	// 3. Asset ID check
	if strings.TrimSpace(req.AssetID) == "" {
		return nil, NewError(ErrorCodeMissingAssetID, "Asset ID is required", corrID, 400, false)
	}

	// 4. Atomic owner update when backed by AtomicAssetStore (eliminating concurrent Get+Put lost updates)
	actor := sanitizeAuditActor(auth.PrincipalID)
	reason := scrubAuditText(strings.TrimSpace(req.Reason))
	if reason == "" {
		reason = "Asset owner reference assignment"
	}
	newOwner := req.NewOwner
	newOwner.Normalize()
	now := time.Now().UTC()

	if atomicStore, ok := s.store.(AtomicAssetStore); ok {
		var prevOwner Owner
		updated, err := atomicStore.Update(ctx, strings.TrimSpace(req.TenantRef), strings.TrimSpace(req.AssetID), req.ExpectedRevision, true, func(asset *Asset) error {
			if strings.TrimSpace(asset.TenantID) != strings.TrimSpace(req.TenantRef) || !EnvironmentVisibleToCaller(auth, asset.EnvironmentID) {
				return NewAssetNotFoundError(req.AssetID, req.TenantRef, corrID)
			}
			if !auth.CanManageAssetKind(asset.Type) {
				return NewPermissionDeniedError(fmt.Sprintf("manage permission for %s", asset.Type), corrID)
			}
			prevOwner = asset.Owner
			prevOwner.Normalize()
			oldOwnerJSON, encErr := encodeOwnerAuditObject(prevOwner)
			if encErr != nil {
				return NewError(ErrorCodeInternalError, fmt.Sprintf("Failed to serialize owner audit diff: %v", encErr), corrID, 500, false)
			}
			newOwnerJSON, encErr := encodeOwnerAuditObject(newOwner)
			if encErr != nil {
				return NewError(ErrorCodeInternalError, fmt.Sprintf("Failed to serialize owner audit diff: %v", encErr), corrID, 500, false)
			}
			auditEntry := AuditRecord{
				Timestamp:     now,
				Actor:         actor,
				Reason:        reason,
				OldMetadata:   oldOwnerJSON,
				NewMetadata:   newOwnerJSON,
				Version:       asset.Version.SemVer,
				TenantID:      asset.TenantID,
				EnvironmentID: asset.EnvironmentID,
				CorrelationID: corrID,
				Action:        "assign_owner",
			}
			asset.Owner = newOwner
			asset.UpdatedAt = now
			asset.Provenance.UpdatedBy = actor
			asset.Provenance.UpdatedAt = now
			asset.AuditTrail = append(asset.AuditTrail, auditEntry)
			return nil
		})
		if err != nil {
			if env, isEnv := err.(*ErrorEnvelope); isEnv {
				return nil, env
			}
			if errors.Is(err, ErrAssetNotFound) || errors.Is(err, ErrInvalidIdentifier) {
				return nil, NewAssetNotFoundError(req.AssetID, req.TenantRef, corrID)
			}
			if errors.Is(err, ErrConcurrencyConflict) {
				return nil, NewConcurrencyConflictError(req.AssetID, corrID)
			}
			return nil, NewError(ErrorCodeInternalError, fmt.Sprintf("Failed to persist asset owner: %v", err), corrID, 500, false)
		}
		return &AssignOwnerResponse{
			Asset:         updated,
			PreviousOwner: prevOwner,
			AssignedAt:    now,
		}, nil
	}

	// Fallback path for legacy non-AtomicAssetStore wrappers
	asset, err := s.getScopedAsset(ctx, auth, req.TenantRef, req.AssetID)
	if err != nil {
		return nil, NewError(ErrorCodeInternalError, fmt.Sprintf("Failed to retrieve asset: %v", err), corrID, 500, false)
	}
	if asset == nil {
		return nil, NewAssetNotFoundError(req.AssetID, req.TenantRef, corrID)
	}
	if !auth.CanManageAssetKind(asset.Type) {
		return nil, NewPermissionDeniedError(fmt.Sprintf("manage permission for %s", asset.Type), corrID)
	}
	if req.ExpectedRevision > 0 && asset.Revision != req.ExpectedRevision {
		return nil, NewConcurrencyConflictError(req.AssetID, corrID)
	}
	prevOwner := asset.Owner
	prevOwner.Normalize()
	oldOwnerJSON, encErr := encodeOwnerAuditObject(prevOwner)
	if encErr != nil {
		return nil, NewError(ErrorCodeInternalError, fmt.Sprintf("Failed to serialize owner audit diff: %v", encErr), corrID, 500, false)
	}
	newOwnerJSON, encErr := encodeOwnerAuditObject(newOwner)
	if encErr != nil {
		return nil, NewError(ErrorCodeInternalError, fmt.Sprintf("Failed to serialize owner audit diff: %v", encErr), corrID, 500, false)
	}
	auditEntry := AuditRecord{
		Timestamp:     now,
		Actor:         actor,
		Reason:        reason,
		OldMetadata:   oldOwnerJSON,
		NewMetadata:   newOwnerJSON,
		Version:       asset.Version.SemVer,
		TenantID:      asset.TenantID,
		EnvironmentID: asset.EnvironmentID,
		CorrelationID: corrID,
		Action:        "assign_owner",
	}
	asset.Owner = newOwner
	asset.UpdatedAt = now
	asset.Provenance.UpdatedBy = actor
	asset.Provenance.UpdatedAt = now
	asset.AuditTrail = append(asset.AuditTrail, auditEntry)
	asset.Revision = asset.Revision + 1
	if err := s.store.Put(ctx, asset); err != nil {
		return nil, NewError(ErrorCodeInternalError, fmt.Sprintf("Failed to persist asset owner: %v", err), corrID, 500, false)
	}
	if persisted, gErr := s.store.Get(ctx, strings.TrimSpace(req.TenantRef), strings.TrimSpace(req.AssetID)); gErr == nil && persisted != nil {
		asset = persisted
	}
	return &AssignOwnerResponse{
		Asset:         asset.Clone(),
		PreviousOwner: prevOwner,
		AssignedAt:    now,
	}, nil
}

// UpdateDraftMetadata implements Class 2 editing of draft metadata.
func (s *DefaultCatalogService) UpdateDraftMetadata(ctx context.Context, auth AuthContext, req UpdateDraftMetadataRequest) (*UpdateDraftMetadataResponse, error) {
	corrID := sanitizeAuditCorrelationID(req.CorrelationID)

	// 1. Tenant validation & active-tenant mutation guard
	if errEnv := ValidateTenantScope(auth, req.TenantRef, corrID); errEnv != nil {
		return nil, errEnv
	}
	if errEnv := RequireActiveTenantMutation(auth, req.TenantRef, corrID); errEnv != nil {
		return nil, errEnv
	}

	// 2. Base library permission check
	if !auth.HasPermission(PermStudioLibraryRead) {
		return nil, NewPermissionDeniedError(PermStudioLibraryRead, corrID)
	}

	// 3. Asset ID check
	if strings.TrimSpace(req.AssetID) == "" {
		return nil, NewError(ErrorCodeMissingAssetID, "Asset ID is required", corrID, 400, false)
	}

	actor := sanitizeAuditActor(auth.PrincipalID)
	reason := scrubAuditText(strings.TrimSpace(req.Reason))
	if reason == "" {
		reason = "Draft metadata update"
	}
	now := time.Now().UTC()

	applyDraftUpdate := func(asset *Asset) (MetadataValidationResult, *ErrorEnvelope) {
		if strings.TrimSpace(asset.TenantID) != strings.TrimSpace(req.TenantRef) || !EnvironmentVisibleToCaller(auth, asset.EnvironmentID) {
			return MetadataValidationResult{}, NewAssetNotFoundError(req.AssetID, req.TenantRef, corrID)
		}
		if !auth.CanManageAssetKind(asset.Type) {
			return MetadataValidationResult{}, NewPermissionDeniedError(fmt.Sprintf("manage permission for %s", asset.Type), corrID)
		}
		if asset.LifecycleState != LifecycleStateDraft || asset.Version.IsImmutable {
			return MetadataValidationResult{}, NewImmutableAssetMutationError(asset.ID, string(asset.LifecycleState), corrID)
		}
		// Capture exact pre-mutation snapshot before applying any field edits (AUDIT-D).
		beforeSnapshot := asset.Clone()
		if strings.TrimSpace(req.DisplayName) != "" {
			asset.DisplayName = req.DisplayName
		}
		if strings.TrimSpace(req.Description) != "" {
			asset.Description = req.Description
		}
		if req.Tags != nil {
			asset.Tags = cloneStrings(req.Tags)
		}
		if strings.TrimSpace(string(req.RiskClassification)) != "" {
			asset.RiskClassification = req.RiskClassification
		}
		if strings.TrimSpace(string(req.DeliveryMode)) != "" {
			asset.DeliveryMode = req.DeliveryMode
		}
		if strings.TrimSpace(req.ExecutionClass) != "" {
			asset.ExecutionClass = req.ExecutionClass
		}
		if req.IsAIPowered != nil {
			asset.IsAIPowered = *req.IsAIPowered
		}
		if req.HasNonAIFallback != nil {
			asset.HasNonAIFallback = *req.HasNonAIFallback
		}
		valResult := ValidateAssetMetadata(asset)
		asset.FunctionalState = valResult.State
		oldDiff, newDiff, diffErr := buildDraftMetadataAuditDiff(beforeSnapshot, asset)
		if diffErr != nil {
			return MetadataValidationResult{}, NewError(ErrorCodeInternalError, fmt.Sprintf("Failed to serialize draft metadata audit diff: %v", diffErr), corrID, 500, false)
		}
		auditEntry := AuditRecord{
			Timestamp:     now,
			Actor:         actor,
			Reason:        reason,
			OldMetadata:   oldDiff,
			NewMetadata:   newDiff,
			Version:       asset.Version.SemVer,
			TenantID:      asset.TenantID,
			EnvironmentID: asset.EnvironmentID,
			CorrelationID: corrID,
			Action:        "update_draft",
		}
		asset.UpdatedAt = now
		asset.Provenance.UpdatedBy = actor
		asset.Provenance.UpdatedAt = now
		asset.AuditTrail = append(asset.AuditTrail, auditEntry)
		return valResult, nil
	}

	if atomicStore, ok := s.store.(AtomicAssetStore); ok {
		// Allow callback to run uniform scope/permission/state checks before immutability rejection
		// so cross-env callers still receive uniform 404 and unauthorized callers receive 403.
		var valResult MetadataValidationResult
		updated, err := atomicStore.Update(ctx, strings.TrimSpace(req.TenantRef), strings.TrimSpace(req.AssetID), req.ExpectedRevision, true, func(asset *Asset) error {
			vr, errEnv := applyDraftUpdate(asset)
			if errEnv != nil {
				return errEnv
			}
			valResult = vr
			return nil
		})
		if err != nil {
			if env, isEnv := err.(*ErrorEnvelope); isEnv {
				return nil, env
			}
			if errors.Is(err, ErrAssetNotFound) || errors.Is(err, ErrInvalidIdentifier) {
				return nil, NewAssetNotFoundError(req.AssetID, req.TenantRef, corrID)
			}
			if errors.Is(err, ErrConcurrencyConflict) {
				return nil, NewConcurrencyConflictError(req.AssetID, corrID)
			}
			if errors.Is(err, ErrImmutableAssetMutation) {
				return nil, NewImmutableAssetMutationError(req.AssetID, "immutable", corrID)
			}
			return nil, NewError(ErrorCodeInternalError, fmt.Sprintf("Failed to persist updated asset: %v", err), corrID, 500, false)
		}
		return &UpdateDraftMetadataResponse{
			Asset:      updated,
			Validation: valResult,
			UpdatedAt:  now,
		}, nil
	}

	// Fallback for legacy non-AtomicAssetStore wrappers
	asset, err := s.getScopedAsset(ctx, auth, req.TenantRef, req.AssetID)
	if err != nil {
		return nil, NewError(ErrorCodeInternalError, fmt.Sprintf("Failed to retrieve asset: %v", err), corrID, 500, false)
	}
	if asset == nil {
		return nil, NewAssetNotFoundError(req.AssetID, req.TenantRef, corrID)
	}
	priorRev := asset.Revision
	valResult, errEnv := applyDraftUpdate(asset)
	if errEnv != nil {
		return nil, errEnv
	}
	// Enforce CAS revision AFTER scope, permission, and draft-immutability checks (L2 P1).
	if req.ExpectedRevision > 0 && priorRev != req.ExpectedRevision {
		return nil, NewConcurrencyConflictError(req.AssetID, corrID)
	}
	asset.Revision = priorRev + 1
	if err := s.store.Put(ctx, asset); err != nil {
		return nil, NewError(ErrorCodeInternalError, fmt.Sprintf("Failed to persist updated asset: %v", err), corrID, 500, false)
	}
	if persisted, gErr := s.store.Get(ctx, strings.TrimSpace(req.TenantRef), strings.TrimSpace(req.AssetID)); gErr == nil && persisted != nil {
		asset = persisted
	}
	return &UpdateDraftMetadataResponse{
		Asset:      asset.Clone(),
		Validation: valResult,
		UpdatedAt:  now,
	}, nil
}

type parsedSemVer struct {
	major      int
	minor      int
	patch      int
	prerelease string
}

func isValidSemVerIdentifiers(suffix string, rejectLeadingZeroNumeric bool) bool {
	if suffix == "" {
		return false
	}
	parts := strings.Split(suffix, ".")
	for _, part := range parts {
		if part == "" {
			return false
		}
		allDigits := true
		for i := 0; i < len(part); i++ {
			c := part[i]
			isDigit := c >= '0' && c <= '9'
			isAlpha := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
			if !isDigit && !isAlpha && c != '-' {
				return false
			}
			if !isDigit {
				allDigits = false
			}
		}
		if rejectLeadingZeroNumeric && allDigits && len(part) > 1 && part[0] == '0' {
			return false
		}
	}
	return true
}

func parseStrictSemVer(raw string) (parsedSemVer, error) {
	s := strings.TrimSpace(raw)
	if s == "" || s != raw {
		return parsedSemVer{}, fmt.Errorf("semver %q is blank or contains surrounding whitespace", raw)
	}
	// Strip and strictly validate optional RFC SemVer 2.0.0 build metadata (+[0-9A-Za-z-]+(.[0-9A-Za-z-]+)*)
	if plusIdx := strings.IndexByte(s, '+'); plusIdx >= 0 {
		build := s[plusIdx+1:]
		if !isValidSemVerIdentifiers(build, false) {
			return parsedSemVer{}, fmt.Errorf("semver %q has invalid build metadata %q", raw, build)
		}
		s = s[:plusIdx]
	}
	prerelease := ""
	if dashIdx := strings.IndexByte(s, '-'); dashIdx >= 0 {
		prerelease = s[dashIdx+1:]
		if !isValidSemVerIdentifiers(prerelease, true) {
			return parsedSemVer{}, fmt.Errorf("semver %q has invalid prerelease suffix %q", raw, prerelease)
		}
		s = s[:dashIdx]
	}
	parts := strings.Split(s, ".")
	if len(parts) != 3 {
		return parsedSemVer{}, fmt.Errorf("semver %q must have major.minor.patch", raw)
	}
	nums := make([]int, 3)
	for i, part := range parts {
		if part == "" || (len(part) > 1 && part[0] == '0') {
			return parsedSemVer{}, fmt.Errorf("semver %q has invalid numeric component %q", raw, part)
		}
		n, err := strconv.Atoi(part)
		if err != nil || n < 0 {
			return parsedSemVer{}, fmt.Errorf("semver %q has non-numeric component %q", raw, part)
		}
		nums[i] = n
	}
	return parsedSemVer{major: nums[0], minor: nums[1], patch: nums[2], prerelease: prerelease}, nil
}

func compareSemVer(a, b parsedSemVer) int {
	if a.major != b.major {
		if a.major < b.major {
			return -1
		}
		return 1
	}
	if a.minor != b.minor {
		if a.minor < b.minor {
			return -1
		}
		return 1
	}
	if a.patch != b.patch {
		if a.patch < b.patch {
			return -1
		}
		return 1
	}
	// Release > prerelease per SemVer 2.0.0 §11.3
	if a.prerelease == "" && b.prerelease != "" {
		return 1
	}
	if a.prerelease != "" && b.prerelease == "" {
		return -1
	}
	if a.prerelease == b.prerelease {
		return 0
	}
	return compareSemVerPrerelease(a.prerelease, b.prerelease)
}

// compareSemVerPrerelease implements SemVer 2.0.0 §11.4 dot-separated identifier precedence.
func compareSemVerPrerelease(a, b string) int {
	pa := strings.Split(a, ".")
	pb := strings.Split(b, ".")
	minLen := len(pa)
	if len(pb) < minLen {
		minLen = len(pb)
	}
	for i := 0; i < minLen; i++ {
		if pa[i] == pb[i] {
			continue
		}
		na, errA := strconv.Atoi(pa[i])
		nb, errB := strconv.Atoi(pb[i])
		aIsNum := errA == nil && pa[i] != "" && na >= 0
		bIsNum := errB == nil && pb[i] != "" && nb >= 0
		switch {
		case aIsNum && bIsNum:
			if na < nb {
				return -1
			}
			return 1
		case aIsNum && !bIsNum:
			return -1 // numeric identifiers always have lower precedence than non-numeric
		case !aIsNum && bIsNum:
			return 1
		default:
			return strings.Compare(pa[i], pb[i])
		}
	}
	if len(pa) < len(pb) {
		return -1
	}
	if len(pa) > len(pb) {
		return 1
	}
	return 0
}

// wouldCreateSupersessionCycle inspects the complete tenant supersession graph (both
// forward SupersededBy edges and reverse Supersedes edges) to determine whether adding
// directed edge olderID -> newerID creates a self, 2-node, 3-node, or arbitrary N-node cycle.
func wouldCreateSupersessionCycle(allTenantAssets []*Asset, olderID, newerID string) bool {
	if olderID == newerID {
		return true
	}
	forwardAdj := make(map[string]map[string]struct{}, len(allTenantAssets))
	addEdge := func(from, to string) {
		if from == "" || to == "" {
			return
		}
		if forwardAdj[from] == nil {
			forwardAdj[from] = make(map[string]struct{})
		}
		forwardAdj[from][to] = struct{}{}
	}
	for _, a := range allTenantAssets {
		if a == nil {
			continue
		}
		if a.Supersession.SupersededBy != "" {
			addEdge(a.ID, a.Supersession.SupersededBy)
		}
		if a.Supersession.Supersedes != "" {
			addEdge(a.Supersession.Supersedes, a.ID)
		}
	}
	// BFS from newerID following forward supersession edges; if olderID is reachable,
	// adding olderID -> newerID closes a cycle.
	visited := map[string]bool{newerID: true}
	queue := []string{newerID}
	for len(queue) > 0 {
		curr := queue[0]
		queue = queue[1:]
		for next := range forwardAdj[curr] {
			if next == olderID {
				return true
			}
			if !visited[next] {
				visited[next] = true
				queue = append(queue, next)
			}
		}
	}
	return false
}

// RecordSupersession implements Class 2 linking of prior version to newer version (CAP-STD-002 Section 11, 12, 16)
// with full-graph transitive cycle rejection, kind/version compatibility, universal kind RBAC, and atomic dual commit.
func (s *DefaultCatalogService) RecordSupersession(ctx context.Context, auth AuthContext, req RecordSupersessionRequest) (*RecordSupersessionResponse, error) {
	corrID := sanitizeAuditCorrelationID(req.CorrelationID)

	// 1. Tenant validation & active-tenant mutation guard
	if errEnv := ValidateTenantScope(auth, req.TenantRef, corrID); errEnv != nil {
		return nil, errEnv
	}
	if errEnv := RequireActiveTenantMutation(auth, req.TenantRef, corrID); errEnv != nil {
		return nil, errEnv
	}

	// 2. Permission check: requires version manage or specific asset manage permissions; NEVER library.read alone
	if !auth.HasPermission(PermCmdrStudioVersionManage) &&
		!auth.HasPermission(PermStudioSkillManage) &&
		!auth.HasPermission(PermStudioWorkflowManage) &&
		!auth.HasPermission(PermStudioAutomationAgentManage) &&
		!auth.HasPermission(PermStudioAgentTeamManage) &&
		!auth.HasPermission(PermStudioArtifactManage) {
		return nil, NewPermissionDeniedError(PermCmdrStudioVersionManage, corrID)
	}

	// 3. ID checks
	olderID := strings.TrimSpace(req.OlderAssetID)
	newerID := strings.TrimSpace(req.NewerAssetID)
	if olderID == "" || newerID == "" {
		return nil, NewError(ErrorCodeMissingAssetID, "Both older_asset_id and newer_asset_id are required", corrID, 400, false)
	}
	if validateStoreIdentifier(olderID, "older_asset_id") != nil {
		return nil, NewAssetNotFoundError(olderID, req.TenantRef, corrID)
	}
	if validateStoreIdentifier(newerID, "newer_asset_id") != nil {
		return nil, NewAssetNotFoundError(newerID, req.TenantRef, corrID)
	}
	if olderID == newerID {
		return nil, NewError(ErrorCodeInvalidMetadata, "An asset cannot supersede itself", corrID, 400, false)
	}

	now := time.Now().UTC()
	actor := sanitizeAuditActor(auth.PrincipalID)
	reason := scrubAuditText(strings.TrimSpace(req.Reason))
	if reason == "" {
		reason = fmt.Sprintf("Asset %s superseded by %s", olderID, newerID)
	}

	tenantRef := strings.TrimSpace(req.TenantRef)

	validateAndMutatePair := func(olderAsset, newerAsset *Asset, allTenantAssets []*Asset) error {
		// Scope & visibility checks (uniform 404 anti-oracle)
		if olderAsset == nil || strings.TrimSpace(olderAsset.TenantID) != tenantRef || !EnvironmentVisibleToCaller(auth, olderAsset.EnvironmentID) {
			return NewAssetNotFoundError(olderID, req.TenantRef, corrID)
		}
		if newerAsset == nil || strings.TrimSpace(newerAsset.TenantID) != tenantRef || !EnvironmentVisibleToCaller(auth, newerAsset.EnvironmentID) {
			return NewAssetNotFoundError(newerID, req.TenantRef, corrID)
		}
		if strings.TrimSpace(olderAsset.EnvironmentID) != strings.TrimSpace(newerAsset.EnvironmentID) {
			return NewError(ErrorCodeCrossScopeBlocked, "Supersession across different environment scopes is strictly forbidden (cross-scope-blocked)", corrID, 403, false)
		}

		// Re-evaluate manage permissions for BOTH involved asset kinds unconditionally (AUDIT-C)
		if !auth.CanManageAssetKind(olderAsset.Type) {
			return NewPermissionDeniedError(fmt.Sprintf("manage permission for older asset kind %s", olderAsset.Type), corrID)
		}
		if !auth.CanManageAssetKind(newerAsset.Type) {
			return NewPermissionDeniedError(fmt.Sprintf("manage permission for newer asset kind %s", newerAsset.Type), corrID)
		}

		// Kind compatibility check (AUDIT-C)
		if olderAsset.Type != newerAsset.Type {
			return NewError(
				ErrorCodeInvalidMetadata,
				fmt.Sprintf("Cannot supersede asset kind %q with incompatible kind %q", olderAsset.Type, newerAsset.Type),
				corrID,
				400,
				false,
			)
		}

		// Full-graph transitive cycle check (2-node, 3-node, N-node) BEFORE SemVer downgrade
		// and conflict checks so closing any versioned chain loop (e.g. 1.0.0 -> 2.0.0 -> 3.0.0 -> 1.0.0)
		// deterministically returns ErrorCodeCircularSupersession (L2 P2-1).
		if wouldCreateSupersessionCycle(allTenantAssets, olderID, newerID) {
			return NewCircularSupersessionError(olderID, corrID)
		}

		// SemVer compatibility check (AUDIT-C): reject malformed SemVer and version downgrades
		if olderAsset.Version.SemVer != "" || newerAsset.Version.SemVer != "" {
			oldSV, errOld := parseStrictSemVer(olderAsset.Version.SemVer)
			if errOld != nil {
				return NewError(ErrorCodeInvalidMetadata, fmt.Sprintf("Older asset %q has invalid semver: %v", olderID, errOld), corrID, 400, false)
			}
			newSV, errNew := parseStrictSemVer(newerAsset.Version.SemVer)
			if errNew != nil {
				return NewError(ErrorCodeInvalidMetadata, fmt.Sprintf("Newer asset %q has invalid semver: %v", newerID, errNew), corrID, 400, false)
			}
			if compareSemVer(newSV, oldSV) < 0 {
				return NewError(
					ErrorCodeInvalidMetadata,
					fmt.Sprintf("Newer asset version %q cannot downgrade older asset version %q", newerAsset.Version.SemVer, olderAsset.Version.SemVer),
					corrID,
					400,
					false,
				)
			}
		}

		// Prevent silent replacement of existing successor on olderAsset
		if (olderAsset.Supersession.IsSuperseded || olderAsset.Supersession.SupersededBy != "") && olderAsset.Supersession.SupersededBy != newerID {
			return NewError(
				ErrorCodeInvalidMetadata,
				fmt.Sprintf("Asset %q is already superseded by %q", olderID, olderAsset.Supersession.SupersededBy),
				corrID,
				400,
				false,
			)
		}
		if olderAsset.Supersession.IsSuperseded && olderAsset.Supersession.SupersededBy == newerID {
			return NewError(
				ErrorCodeInvalidMetadata,
				fmt.Sprintf("Asset %q is already superseded by %q", olderID, newerID),
				corrID,
				400,
				false,
			)
		}

		// Prevent silent replacement of existing predecessor on newerAsset (AUDIT-C)
		if newerAsset.Supersession.Supersedes != "" && newerAsset.Supersession.Supersedes != olderID {
			return NewError(
				ErrorCodeInvalidMetadata,
				fmt.Sprintf("Newer asset %q already supersedes %q; silent predecessor overwrite is forbidden", newerID, newerAsset.Supersession.Supersedes),
				corrID,
				400,
				false,
			)
		}

		// Capture exact pre-mutation snapshots BEFORE mutating olderAsset and newerAsset (AUDIT-D)
		prevOlderIsSuperseded := olderAsset.Supersession.IsSuperseded
		prevOlderSupersededBy := olderAsset.Supersession.SupersededBy
		prevOlderLifecycle := olderAsset.LifecycleState
		prevOlderFunctional := olderAsset.FunctionalState
		prevNewerSupersedes := newerAsset.Supersession.Supersedes

		// Mutate both assets consistently
		olderAsset.Supersession.IsSuperseded = true
		olderAsset.Supersession.SupersededBy = newerID
		olderAsset.LifecycleState = LifecycleStateSuperseded
		olderAsset.FunctionalState = FunctionalStateSuperseded
		olderAsset.UpdatedAt = now
		olderAsset.Provenance.UpdatedBy = actor
		olderAsset.Provenance.UpdatedAt = now
		olderOldJSON, encErr := encodeCanonicalAuditJSON(map[string]any{
			"is_superseded": prevOlderIsSuperseded,
			"superseded_by": scrubAuditValue(prevOlderSupersededBy),
			"lifecycle":     string(prevOlderLifecycle),
			"functional":    string(prevOlderFunctional),
		})
		if encErr != nil {
			return NewError(ErrorCodeInternalError, fmt.Sprintf("Failed to serialize supersession audit diff: %v", encErr), corrID, 500, false)
		}
		olderNewJSON, encErr := encodeCanonicalAuditJSON(map[string]any{
			"is_superseded": true,
			"superseded_by": scrubAuditValue(newerID),
			"lifecycle":     string(olderAsset.LifecycleState),
			"functional":    string(olderAsset.FunctionalState),
		})
		if encErr != nil {
			return NewError(ErrorCodeInternalError, fmt.Sprintf("Failed to serialize supersession audit diff: %v", encErr), corrID, 500, false)
		}
		olderAsset.AuditTrail = append(olderAsset.AuditTrail, AuditRecord{
			Timestamp:       now,
			Actor:           actor,
			Reason:          reason,
			OldMetadata:     olderOldJSON,
			NewMetadata:     olderNewJSON,
			Version:         olderAsset.Version.SemVer,
			TenantID:        olderAsset.TenantID,
			EnvironmentID:   olderAsset.EnvironmentID,
			CorrelationID:   corrID,
			Action:          "superseded",
			SupersessionRef: newerID,
		})

		newerAsset.Supersession.Supersedes = olderID
		newerAsset.UpdatedAt = now
		newerAsset.Provenance.UpdatedBy = actor
		newerAsset.Provenance.UpdatedAt = now
		newerOldJSON, encErr := encodeCanonicalAuditJSON(map[string]any{"supersedes": scrubAuditValue(prevNewerSupersedes)})
		if encErr != nil {
			return NewError(ErrorCodeInternalError, fmt.Sprintf("Failed to serialize supersession audit diff: %v", encErr), corrID, 500, false)
		}
		newerNewJSON, encErr := encodeCanonicalAuditJSON(map[string]any{"supersedes": scrubAuditValue(olderID)})
		if encErr != nil {
			return NewError(ErrorCodeInternalError, fmt.Sprintf("Failed to serialize supersession audit diff: %v", encErr), corrID, 500, false)
		}
		newerAsset.AuditTrail = append(newerAsset.AuditTrail, AuditRecord{
			Timestamp:       now,
			Actor:           actor,
			Reason:          reason,
			OldMetadata:     newerOldJSON,
			NewMetadata:     newerNewJSON,
			Version:         newerAsset.Version.SemVer,
			TenantID:        newerAsset.TenantID,
			EnvironmentID:   newerAsset.EnvironmentID,
			CorrelationID:   corrID,
			Action:          "supersedes",
			SupersessionRef: olderID,
		})
		return nil
	}

	// Atomic single-lock path (primary path on InMemoryStore / AtomicAssetStore)
	if atomicStore, ok := s.store.(AtomicAssetStore); ok {
		olderAfter, newerAfter, err := atomicStore.RecordSupersessionAtomic(ctx, tenantRef, olderID, newerID, validateAndMutatePair)
		if err != nil {
			if env, isEnv := err.(*ErrorEnvelope); isEnv {
				return nil, env
			}
			if errors.Is(err, ErrAssetNotFound) || errors.Is(err, ErrInvalidIdentifier) {
				// Return uniform 404 identifying the missing asset
				existingOlder, _ := s.getScopedAsset(ctx, auth, req.TenantRef, olderID)
				if existingOlder == nil {
					return nil, NewAssetNotFoundError(olderID, req.TenantRef, corrID)
				}
				return nil, NewAssetNotFoundError(newerID, req.TenantRef, corrID)
			}
			return nil, NewError(ErrorCodeInternalError, fmt.Sprintf("Failed to record supersession atomically: %v", err), corrID, 500, false)
		}
		return &RecordSupersessionResponse{
			OlderAsset: olderAfter.ToSummary(),
			NewerAsset: newerAfter.ToSummary(),
			RecordedAt: now,
		}, nil
	}

	// Serialized fallback for custom non-AtomicAssetStore wrappers (e.g., fault-injection Store wrappers)
	s.supersessionMu.Lock()
	defer s.supersessionMu.Unlock()

	olderAsset, err := s.getScopedAsset(ctx, auth, req.TenantRef, olderID)
	if err != nil {
		return nil, NewError(ErrorCodeInternalError, fmt.Sprintf("Failed to retrieve older asset: %v", err), corrID, 500, false)
	}
	if olderAsset == nil {
		return nil, NewAssetNotFoundError(olderID, req.TenantRef, corrID)
	}
	newerAsset, err := s.getScopedAsset(ctx, auth, req.TenantRef, newerID)
	if err != nil {
		return nil, NewError(ErrorCodeInternalError, fmt.Sprintf("Failed to retrieve newer asset: %v", err), corrID, 500, false)
	}
	if newerAsset == nil {
		return nil, NewAssetNotFoundError(newerID, req.TenantRef, corrID)
	}
	allTenantAssets, err := s.store.List(ctx, tenantRef)
	if err != nil {
		return nil, NewError(ErrorCodeInternalError, fmt.Sprintf("Failed to inspect tenant supersession graph: %v", err), corrID, 500, false)
	}

	originalNewer := newerAsset.Clone()
	if err := validateAndMutatePair(olderAsset, newerAsset, allTenantAssets); err != nil {
		if env, isEnv := err.(*ErrorEnvelope); isEnv {
			return nil, env
		}
		return nil, NewError(ErrorCodeInternalError, fmt.Sprintf("Supersession validation failed: %v", err), corrID, 500, false)
	}

	// Write newerAsset first so if the second write (olderAsset -> Superseded) fails,
	// olderAsset is never transitioned and newerAsset can be cleanly rolled back.
	if err := s.store.Put(ctx, newerAsset); err != nil {
		return nil, NewError(ErrorCodeInternalError, fmt.Sprintf("Failed to update newer asset: %v", err), corrID, 500, false)
	}
	if err := s.store.Put(ctx, olderAsset); err != nil {
		rbErr := s.store.Put(ctx, originalNewer)
		if rbErr != nil && errors.Is(rbErr, ErrImmutableAssetMutation) {
			// Append-only compensating rollback for immutable published assets on legacy 5-method Store wrappers.
			compensating := newerAsset.Clone()
			compensating.Supersession.Supersedes = originalNewer.Supersession.Supersedes
			rollbackAt := time.Now().UTC()
			if rollbackAt.Before(compensating.Provenance.UpdatedAt) {
				rollbackAt = compensating.Provenance.UpdatedAt
			}
			compensating.UpdatedAt = rollbackAt
			compensating.Provenance.UpdatedBy = actor
			compensating.Provenance.UpdatedAt = rollbackAt
			rbOldJSON, encOldErr := encodeCanonicalAuditJSON(map[string]any{"supersedes": scrubAuditValue(olderID)})
			rbNewJSON, encNewErr := encodeCanonicalAuditJSON(map[string]any{"supersedes": scrubAuditValue(originalNewer.Supersession.Supersedes)})
			if encOldErr != nil || encNewErr != nil {
				return nil, NewError(ErrorCodeInternalError, fmt.Sprintf("Failed to update older asset (%v) and failed to serialize rollback audit diff: %v / %v", err, encOldErr, encNewErr), corrID, 500, false)
			}
			compensating.AuditTrail = append(compensating.AuditTrail, AuditRecord{
				Timestamp:       rollbackAt,
				Actor:           actor,
				Reason:          "Compensating rollback after failed older-asset supersession write",
				OldMetadata:     rbOldJSON,
				NewMetadata:     rbNewJSON,
				Version:         compensating.Version.SemVer,
				TenantID:        compensating.TenantID,
				EnvironmentID:   compensating.EnvironmentID,
				CorrelationID:   corrID,
				Action:          "supersedes_rollback",
				SupersessionRef: olderID,
			})
			rbErr = s.store.Put(ctx, compensating)
		}
		if rbErr != nil {
			return nil, NewError(ErrorCodeInternalError, fmt.Sprintf("Failed to update older asset (%v) and rollback of newer asset failed: %v", err, rbErr), corrID, 500, false)
		}
		return nil, NewError(ErrorCodeInternalError, fmt.Sprintf("Failed to update older asset: %v (newer asset rolled back)", err), corrID, 500, false)
	}

	return &RecordSupersessionResponse{
		OlderAsset: olderAsset.ToSummary(),
		NewerAsset: newerAsset.ToSummary(),
		RecordedAt: now,
	}, nil
}

// GetSupersessionHistory implements historical lineage navigation (CAP-STD-002 Section 11, 16, 25).
func (s *DefaultCatalogService) GetSupersessionHistory(ctx context.Context, auth AuthContext, req SupersessionHistoryRequest) (*SupersessionHistoryResponse, error) {
	corrID := sanitizeAuditCorrelationID(req.CorrelationID)

	// 1. Tenant validation
	if errEnv := ValidateTenantScope(auth, req.TenantRef, corrID); errEnv != nil {
		return nil, errEnv
	}

	// 2. Base library permission check
	if !auth.HasPermission(PermStudioLibraryRead) {
		return nil, NewPermissionDeniedError(PermStudioLibraryRead, corrID)
	}

	// 3. Asset ID check
	if strings.TrimSpace(req.AssetID) == "" {
		return nil, NewError(ErrorCodeMissingAssetID, "Asset ID is required", corrID, 400, false)
	}

	// 4. Retrieve target asset within tenant and caller environment scope
	targetAsset, err := s.getScopedAsset(ctx, auth, req.TenantRef, req.AssetID)
	if err != nil {
		return nil, NewError(ErrorCodeInternalError, fmt.Sprintf("Failed to retrieve asset: %v", err), corrID, 500, false)
	}
	if targetAsset == nil {
		return nil, NewAssetNotFoundError(req.AssetID, req.TenantRef, corrID)
	}

	// 5. Read permission check for asset kind
	if !auth.CanReadAssetKind(targetAsset.Type) {
		return nil, NewPermissionDeniedError(fmt.Sprintf("read permission for %s", targetAsset.Type), corrID)
	}

	// 6. Trace backward (ancestors via Supersedes)
	var ancestors []*Asset
	visitedBack := make(map[string]bool)
	visitedBack[targetAsset.ID] = true

	currentOlderID := targetAsset.Supersession.Supersedes
	for currentOlderID != "" {
		if visitedBack[currentOlderID] {
			return nil, NewCircularSupersessionError(currentOlderID, corrID)
		}
		visitedBack[currentOlderID] = true

		ancestor, err := s.getScopedAsset(ctx, auth, req.TenantRef, currentOlderID)
		if err != nil || ancestor == nil {
			// Ancestor not in current store; stop tracing back
			break
		}
		ancestors = append([]*Asset{ancestor}, ancestors...) // Prepend so oldest is first
		currentOlderID = ancestor.Supersession.Supersedes
	}

	// 7. Trace forward (descendants via SupersededBy)
	var descendants []*Asset
	visitedFwd := make(map[string]bool)
	visitedFwd[targetAsset.ID] = true

	currentNewerID := targetAsset.Supersession.SupersededBy
	for currentNewerID != "" {
		if visitedFwd[currentNewerID] || visitedBack[currentNewerID] {
			return nil, NewCircularSupersessionError(currentNewerID, corrID)
		}
		visitedFwd[currentNewerID] = true

		descendant, err := s.getScopedAsset(ctx, auth, req.TenantRef, currentNewerID)
		if err != nil || descendant == nil {
			// Descendant not in current store; stop tracing forward
			break
		}
		descendants = append(descendants, descendant)
		currentNewerID = descendant.Supersession.SupersededBy
	}

	// 8. Assemble full ordered chain
	var fullChain []*Asset
	fullChain = append(fullChain, ancestors...)
	fullChain = append(fullChain, targetAsset)
	fullChain = append(fullChain, descendants...)

	// Filter chain nodes: only assets where caller has read permission and environment scope
	visibleAssets := make([]*Asset, 0, len(fullChain))
	visibleIDs := make(map[string]bool, len(fullChain))
	hasRestricted := false
	for _, a := range fullChain {
		if !auth.CanReadAssetKind(a.Type) || !EnvironmentVisibleToCaller(auth, a.EnvironmentID) {
			hasRestricted = true
			continue // Exclude unauthorized or out-of-scope assets in the chain
		}
		visibleAssets = append(visibleAssets, a)
		visibleIDs[a.ID] = true
	}

	chainNodes := make([]SupersessionHistoryNode, 0, len(visibleAssets))
	for _, a := range visibleAssets {
		isActive := !a.Supersession.IsSuperseded && a.LifecycleState != LifecycleStateRetired && a.LifecycleState != LifecycleStateArchived
		supersedesRef := a.Supersession.Supersedes
		if supersedesRef != "" && !visibleIDs[supersedesRef] {
			supersedesRef = ""
			hasRestricted = true
		}
		supersededByRef := a.Supersession.SupersededBy
		if supersededByRef != "" && !visibleIDs[supersededByRef] {
			supersededByRef = ""
			hasRestricted = true
		}
		chainNodes = append(chainNodes, SupersessionHistoryNode{
			AssetID:        a.ID,
			Version:        a.Version.SemVer,
			LifecycleState: a.LifecycleState,
			IsCurrent:      a.ID == targetAsset.ID,
			IsActive:       isActive,
			Supersedes:     supersedesRef,
			SupersededBy:   supersededByRef,
			CreatedAt:      a.CreatedAt,
			UpdatedAt:      a.UpdatedAt,
			Owner:          a.Owner,
			Summary:        a.ToSummary(),
		})
	}

	rootID := ""
	latestID := ""
	if len(chainNodes) > 0 {
		rootID = chainNodes[0].AssetID
		latestID = chainNodes[len(chainNodes)-1].AssetID
	}

	return &SupersessionHistoryResponse{
		RootAssetID:        rootID,
		LatestAssetID:      latestID,
		CurrentAssetID:     targetAsset.ID,
		Chain:              chainNodes,
		HasRestrictedLinks: hasRestricted,
	}, nil
}
