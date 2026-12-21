package studiocatalog

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	platformsettings "github.com/tobianahillel-afk/cmdr/product-runtime/platform-settings"
)

// StudioDependencyKind classifies CAP-STD-015 external Settings-owned references bound by Studio.
type StudioDependencyKind string

const (
	StudioDepKindProvider        StudioDependencyKind = "provider"
	StudioDepKindRuntime         StudioDependencyKind = "runtime"
	StudioDepKindIntegration     StudioDependencyKind = "integration"
	StudioDepKindSecretReference StudioDependencyKind = "secret-reference"
)

// IsValid reports whether k is one of the 4 CAP-STD-015 reference kinds.
func (k StudioDependencyKind) IsValid() bool {
	switch k {
	case StudioDepKindProvider, StudioDepKindRuntime, StudioDepKindIntegration, StudioDepKindSecretReference:
		return true
	default:
		return false
	}
}

// StudioDependencyState represents the exact 6 canonical states under CAP-STD-015 §14.
// These states describe Studio's read-only consumption projection and NEVER modify Settings lifecycle.
type StudioDependencyState string

const (
	StudioDepStateAvailable    StudioDependencyState = "available"
	StudioDepStateDegraded     StudioDependencyState = "degraded"
	StudioDepStateUnavailable  StudioDependencyState = "unavailable"
	StudioDepStateStale        StudioDependencyState = "stale"
	StudioDepStateUnauthorized StudioDependencyState = "unauthorized"
	StudioDepStateIncompatible StudioDependencyState = "incompatible"
)

// IsValid reports whether st is one of the 6 canonical CAP-STD-015 states.
func (st StudioDependencyState) IsValid() bool {
	switch st {
	case StudioDepStateAvailable, StudioDepStateDegraded, StudioDepStateUnavailable,
		StudioDepStateStale, StudioDepStateUnauthorized, StudioDepStateIncompatible:
		return true
	default:
		return false
	}
}

// DiscoveredDependency is a secret-safe discovery projection of a Platform Settings reference (CAP-STD-015 §11, §15).
type DiscoveredDependency struct {
	RefID                string                `json:"ref_id"`
	Kind                 StudioDependencyKind  `json:"kind"`
	SettingsOwner        string                `json:"settings_owner"` // Always "Settings"
	TenantID             string                `json:"tenant_id"`
	EnvironmentID        string                `json:"environment_id,omitempty"`
	DisplayName          string                `json:"display_name"`
	State                StudioDependencyState `json:"state"`
	CompatibleAssetKinds []string              `json:"compatible_asset_kinds,omitempty"`
	SecretType           string                `json:"secret_type,omitempty"`
	MaskedValue          string                `json:"masked_value,omitempty"` // Always "***" for secret-reference
	ValueExposed         bool                  `json:"value_exposed"`          // Always false
	CheckedAt            time.Time             `json:"checked_at,omitempty"`
	ExpiresAt            time.Time             `json:"expires_at,omitempty"`
	AuthoritativeSource  string                `json:"authoritative_source,omitempty"`
	EvidenceRef          string                `json:"evidence_ref,omitempty"`
	Message              string                `json:"message,omitempty"`
}

// DependencyAvailabilityResult is the Class 1 deterministic assessment under CAP-STD-015 §12, §16, §25.
// Invariant: availability NEVER implies permission, compatibility, or execution authorization.
type DependencyAvailabilityResult struct {
	RefID                        string                `json:"ref_id"`
	Kind                         StudioDependencyKind  `json:"kind"`
	TenantID                     string                `json:"tenant_id"`
	EnvironmentID                string                `json:"environment_id,omitempty"`
	SettingsOwner                string                `json:"settings_owner"`
	State                        StudioDependencyState `json:"state"`
	CompatibleWithAsset          bool                  `json:"compatible_with_asset"`
	GrantsPermission             bool                  `json:"grants_permission"`              // Always false
	GrantsExecutionAuthorization bool                  `json:"grants_execution_authorization"` // Always false
	GrantsEligibility            bool                  `json:"grants_eligibility"`             // Always false
	SettingsOwnershipRetained    bool                  `json:"settings_ownership_retained"`    // Always true
	ValueExposed                 bool                  `json:"value_exposed"`                  // Always false
	MaskedDisplay                string                `json:"masked_display,omitempty"`
	CheckedAt                    time.Time             `json:"checked_at,omitempty"`
	ExpiresAt                    time.Time             `json:"expires_at,omitempty"`
	AuthoritativeSource          string                `json:"authoritative_source,omitempty"`
	EvidenceRef                  string                `json:"evidence_ref,omitempty"`
	Reason                       string                `json:"reason,omitempty"`
	CorrelationID                string                `json:"correlation_id"`
	AssessedAt                   time.Time             `json:"assessed_at"`
}

// StudioDependencyBinding is the Studio-owned functional binding referencing a Settings object (CAP-STD-015 §10).
// It stores opaque references and read-only health snapshots only — never credentials or raw secrets.
type StudioDependencyBinding struct {
	BindingID                    string                `json:"binding_id"`
	AssetID                      string                `json:"asset_id"`
	AssetKind                    AssetKind             `json:"asset_kind"`
	AssetVersion                 string                `json:"asset_version"`
	TenantID                     string                `json:"tenant_id"`
	EnvironmentID                string                `json:"environment_id,omitempty"`
	RefID                        string                `json:"ref_id"`
	Kind                         StudioDependencyKind  `json:"kind"`
	Purpose                      string                `json:"purpose"`
	ExpectedSecretType           string                `json:"expected_secret_type,omitempty"`
	RequiredScope                string                `json:"required_scope,omitempty"`
	SettingsOwner                string                `json:"settings_owner"` // Always "Settings"
	MaskedDisplay                string                `json:"masked_display"` // Always "***" for secret-reference
	HealthState                  StudioDependencyState `json:"health_state"`
	CheckedAt                    time.Time             `json:"checked_at,omitempty"`
	ExpiresAt                    time.Time             `json:"expires_at,omitempty"`
	AuthoritativeSource          string                `json:"authoritative_source,omitempty"`
	EvidenceRef                  string                `json:"evidence_ref,omitempty"`
	BoundBy                      string                `json:"bound_by"`
	BoundAt                      time.Time             `json:"bound_at"`
	HealthRefreshedAt            time.Time             `json:"health_refreshed_at"`
	CorrelationID                string                `json:"correlation_id"`
	GrantsExecutionAuthorization bool                  `json:"grants_execution_authorization"` // Always false
}

// String implements fmt.Stringer without ever exposing secret values.
func (b StudioDependencyBinding) String() string {
	return fmt.Sprintf("StudioDependencyBinding{id=%q, asset=%q, ref=%q, kind=%q, owner=%q, state=%q, masked=%q}",
		b.BindingID, b.AssetID, b.RefID, b.Kind, b.SettingsOwner, b.HealthState, b.MaskedDisplay)
}

// Clone returns a deep copy of StudioDependencyBinding.
func (b *StudioDependencyBinding) Clone() *StudioDependencyBinding {
	if b == nil {
		return nil
	}
	cp := *b
	return &cp
}

// DependencyBindingAuditRecord records CAP-STD-015 §20 provenance (ref ID, actor, purpose, scope, health snapshot; never raw secret).
type DependencyBindingAuditRecord struct {
	EventID          string                `json:"event_id"`
	CorrelationID    string                `json:"correlation_id"`
	ActorPrincipalID string                `json:"actor_principal_id"`
	TenantID         string                `json:"tenant_id"`
	EnvironmentID    string                `json:"environment_id,omitempty"`
	AssetID          string                `json:"asset_id"`
	AssetKind        AssetKind             `json:"asset_kind,omitempty"`
	BindingID        string                `json:"binding_id,omitempty"`
	RefID            string                `json:"ref_id"`
	Kind             StudioDependencyKind  `json:"kind"`
	Purpose          string                `json:"purpose"`
	Action           string                `json:"action"` // "bind-dependency" | "refresh-health" | "bind-denied"
	HealthSnapshot   StudioDependencyState `json:"health_snapshot"`
	Outcome          string                `json:"outcome"`
	Reason           string                `json:"reason,omitempty"`
	Timestamp        time.Time             `json:"timestamp"`
}

// DiscoverDependenciesRequest queries CAP-STD-015 dependency discovery.
type DiscoverDependenciesRequest struct {
	TenantRef     string               `json:"tenant_ref"`
	EnvironmentID string               `json:"environment_id,omitempty"`
	Kind          StudioDependencyKind `json:"kind,omitempty"`
	CorrelationID string               `json:"correlation_id,omitempty"`
}

// ValidateDependencyRequest validates a Settings reference availability and compatibility (Class 1).
type ValidateDependencyRequest struct {
	TenantRef          string               `json:"tenant_ref"`
	EnvironmentID      string               `json:"environment_id,omitempty"`
	RefID              string               `json:"ref_id"`
	Kind               StudioDependencyKind `json:"kind"`
	TargetAssetKind    AssetKind            `json:"target_asset_kind"`
	ExpectedSecretType string               `json:"expected_secret_type,omitempty"`
	RequiredScope      string               `json:"required_scope,omitempty"`
	CorrelationID      string               `json:"correlation_id,omitempty"`
}

// BindDependencyRequest binds an authorized Platform Settings reference to a Studio asset (Class 2).
type BindDependencyRequest struct {
	TenantRef          string               `json:"tenant_ref"`
	EnvironmentID      string               `json:"environment_id,omitempty"`
	AssetID            string               `json:"asset_id"`
	AssetKind          AssetKind            `json:"asset_kind"`
	AssetVersion       string               `json:"asset_version"`
	RefID              string               `json:"ref_id"`
	Kind               StudioDependencyKind `json:"kind"`
	Purpose            string               `json:"purpose"`
	ExpectedSecretType string               `json:"expected_secret_type,omitempty"`
	RequiredScope      string               `json:"required_scope,omitempty"`
	CorrelationID      string               `json:"correlation_id,omitempty"`
}

// RefreshDependencyHealthRequest refreshes health/freshness on a bound reference without rebinding (CAP-STD-015 §17).
type RefreshDependencyHealthRequest struct {
	TenantRef     string `json:"tenant_ref"`
	EnvironmentID string `json:"environment_id,omitempty"`
	BindingID     string `json:"binding_id"`
	CorrelationID string `json:"correlation_id,omitempty"`
}

type depBindingKey struct {
	tenantID  string
	bindingID string
}

// DependencyBindingStore stores Studio-owned CAP-STD-015 functional bindings and provenance records.
type DependencyBindingStore struct {
	mu       sync.RWMutex
	bindings map[depBindingKey]*StudioDependencyBinding
	audit    []DependencyBindingAuditRecord
}

// NewDependencyBindingStore creates a thread-safe Studio dependency binding store.
func NewDependencyBindingStore() *DependencyBindingStore {
	return &DependencyBindingStore{
		bindings: make(map[depBindingKey]*StudioDependencyBinding),
	}
}

func (s *DependencyBindingStore) createWithAudit(b *StudioDependencyBinding, rec DependencyBindingAuditRecord) error {
	if b == nil || validateStoreIdentifier(b.TenantID, "tenant_id") != nil || validateStoreIdentifier(b.BindingID, "binding_id") != nil {
		return ErrInvalidIdentifier
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	k := depBindingKey{tenantID: b.TenantID, bindingID: b.BindingID}
	if _, exists := s.bindings[k]; exists {
		return fmt.Errorf("%w: duplicate binding_id %s", ErrStudioDuplicateID, b.BindingID)
	}
	for _, existing := range s.audit {
		if existing.EventID != "" && existing.EventID == rec.EventID {
			return fmt.Errorf("%w: duplicate binding audit event_id %s", ErrStudioDuplicateID, rec.EventID)
		}
	}
	s.bindings[k] = b.Clone()
	s.audit = append(s.audit, rec)
	return nil
}

func (s *DependencyBindingStore) updateWithAudit(b *StudioDependencyBinding, rec DependencyBindingAuditRecord) error {
	if b == nil || validateStoreIdentifier(b.TenantID, "tenant_id") != nil || validateStoreIdentifier(b.BindingID, "binding_id") != nil {
		return ErrInvalidIdentifier
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	k := depBindingKey{tenantID: b.TenantID, bindingID: b.BindingID}
	if _, exists := s.bindings[k]; !exists {
		return ErrAssetNotFound
	}
	for _, existing := range s.audit {
		if existing.EventID != "" && existing.EventID == rec.EventID {
			return fmt.Errorf("%w: duplicate binding audit event_id %s", ErrStudioDuplicateID, rec.EventID)
		}
	}
	s.bindings[k] = b.Clone()
	s.audit = append(s.audit, rec)
	return nil
}

func (s *DependencyBindingStore) get(tenantID, bindingID string) (*StudioDependencyBinding, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	b, ok := s.bindings[depBindingKey{tenantID: tenantID, bindingID: bindingID}]
	if !ok {
		return nil, false
	}
	return b.Clone(), true
}

func (s *DependencyBindingStore) list(tenantID, assetID string) []*StudioDependencyBinding {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]*StudioDependencyBinding, 0)
	for k, b := range s.bindings {
		if k.tenantID != tenantID {
			continue
		}
		if assetID != "" && b.AssetID != assetID {
			continue
		}
		out = append(out, b.Clone())
	}
	sort.Slice(out, func(i, j int) bool { return out[i].BindingID < out[j].BindingID })
	return out
}

func (s *DependencyBindingStore) appendAudit(rec DependencyBindingAuditRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, existing := range s.audit {
		if existing.EventID != "" && existing.EventID == rec.EventID {
			return fmt.Errorf("%w: duplicate binding audit event_id %s", ErrStudioDuplicateID, rec.EventID)
		}
	}
	s.audit = append(s.audit, rec)
	return nil
}

func (s *DependencyBindingStore) listAudit(tenantID, assetID string) []DependencyBindingAuditRecord {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]DependencyBindingAuditRecord, 0)
	for _, rec := range s.audit {
		if rec.TenantID != tenantID {
			continue
		}
		if assetID != "" && rec.AssetID != assetID {
			continue
		}
		out = append(out, rec)
	}
	return out
}

// DependencyBoundaryService implements CAP-STD-015 Provider, Runtime, Integration and
// Secret Reference Boundaries consumed by CMDR Studio from Platform Settings.
type DependencyBoundaryService struct {
	store        *DependencyBindingStore
	dependencies *platformsettings.DependencyProjectionService
	secrets      *platformsettings.SecretReferenceService
	catalog      Store
	tools        ToolStore
	now          func() time.Time
	seq          uint64
}

// NewDependencyBoundaryService wires CAP-STD-015 directly to real Platform Settings services.
func NewDependencyBoundaryService(
	store *DependencyBindingStore,
	dependencies *platformsettings.DependencyProjectionService,
	secrets *platformsettings.SecretReferenceService,
) *DependencyBoundaryService {
	if store == nil {
		store = NewDependencyBindingStore()
	}
	return &DependencyBoundaryService{
		store:        store,
		dependencies: dependencies,
		secrets:      secrets,
		now:          func() time.Time { return time.Now().UTC() },
	}
}

// WithAssetOwners wires canonical Studio Catalog and Tool stores so BindDependencyReference
// and RefreshDependencyHealth verify real asset existence, kind, pinned version, tenant, environment,
// lifecycle status, and asset-kind permissions (STD-05).
func (s *DependencyBoundaryService) WithAssetOwners(catalog Store, tools ToolStore) *DependencyBoundaryService {
	s.catalog = catalog
	s.tools = tools
	return s
}

// WithUnifiedStore wires canonical Studio catalog & tool owner views from a UnifiedStudioStore (STD-05).
func (s *DependencyBoundaryService) WithUnifiedStore(u *UnifiedStudioStore) *DependencyBoundaryService {
	if u != nil {
		s.catalog = u.CatalogStore()
		s.tools = u.ToolStore()
	}
	return s
}

func isBindableAssetStatus(lifecycle LifecycleState, functional FunctionalState) bool {
	// P2-2: Strict allowlist (fail closed on unknown/blank/stale/permission-filtered/deprecated/archived/retired/superseded states).
	switch lifecycle {
	case LifecycleStateDraft, LifecycleStateReview, LifecycleStateApproved, LifecycleStatePublished:
	default:
		return false
	}
	switch functional {
	case FunctionalStateDraft, FunctionalStateReady, FunctionalStateComplete, FunctionalStatePartial:
		return true
	default:
		return false
	}
}

func isBindableToolStatus(state ToolFunctionalState) bool {
	// P2-2: Strict allowlist (fail closed on disabled/superseded/deprecated/unknown states).
	switch state {
	case ToolStateDraft, ToolStateReviewReady, ToolStateAvailableReference:
		return true
	default:
		return false
	}
}

type verifiedBoundAsset struct {
	kind          AssetKind
	version       string
	environmentID string
}

// verifyCanonicalTargetAsset resolves and verifies the real canonical Studio Asset/Tool owner
// before binding or refreshing dependencies (STD-05 / P1-3 / P2-2). Fails closed when owner store is missing,
// asset does not exist, kind/version/tenant/environment mismatches, status is inactive, or actor lacks permissions.
func (s *DependencyBoundaryService) verifyCanonicalTargetAsset(
	ctx context.Context,
	auth AuthContext,
	tenantID, requestedEnv, assetID string,
	requestedKind AssetKind,
	assetVersion string,
	requireManage bool,
	corr string,
) (verifiedBoundAsset, *ErrorEnvelope) {
	if requestedKind == AssetKindTool {
		if s.tools == nil || isNilLiteral(s.tools) {
			return verifiedBoundAsset{}, NewError(ErrorCodeUnavailableRuntime, "canonical Studio ToolStore owner is not wired to verify target asset (STD-05)", corr, 503, false)
		}
		var td *ToolDefinition
		var err error
		if vts, ok := s.tools.(VersionedToolStore); ok {
			td, err = vts.GetByVersion(ctx, tenantID, assetID, assetVersion)
		} else {
			td, err = s.tools.Get(ctx, tenantID, assetID)
			if err == nil && td != nil && strings.TrimSpace(td.Version.SemVer) != assetVersion && strings.TrimSpace(td.Version.VersionID) != assetVersion {
				td = nil
			}
		}
		if err != nil {
			if errors.Is(err, ErrAssetNotFound) {
				return verifiedBoundAsset{}, NewError(ErrorCodeAssetNotFound, "target Studio tool version not found", corr, 404, false)
			}
			return verifiedBoundAsset{}, NewError(ErrorCodeInternalError, fmt.Sprintf("failed to resolve canonical Studio tool: %v", err), corr, 500, true)
		}
		if td == nil || strings.TrimSpace(td.TenantID) != tenantID {
			return verifiedBoundAsset{}, NewError(ErrorCodeAssetNotFound, "target Studio tool version not found", corr, 404, false)
		}
		if td.EnvironmentID != "" && !EnvironmentVisibleToCaller(auth, td.EnvironmentID) {
			return verifiedBoundAsset{}, NewError(ErrorCodeAssetNotFound, "target Studio tool version not found", corr, 404, false)
		}
		if !auth.CanReadAssetKind(AssetKindTool) {
			return verifiedBoundAsset{}, NewError(ErrorCodeAssetNotFound, "target Studio tool version not found", corr, 404, false)
		}
		if requestedEnv != "" && td.EnvironmentID != "" && requestedEnv != td.EnvironmentID {
			return verifiedBoundAsset{}, NewError(ErrorCodeCrossScopeBlocked, "binding environment does not match canonical Studio tool environment", corr, 403, false)
		}
		if requireManage && !auth.CanManageAssetKind(AssetKindTool) {
			return verifiedBoundAsset{}, NewError(ErrorCodePermissionDenied, "manage permission for target asset kind tool is required", corr, 403, false)
		}
		if !isBindableToolStatus(td.FunctionalState) {
			return verifiedBoundAsset{}, NewError(ErrorCodeIncompatibleDependency, fmt.Sprintf("cannot bind dependency to tool %q in status %q", assetID, td.FunctionalState), corr, 400, false)
		}
		canonVer := strings.TrimSpace(td.Version.SemVer)
		if canonVer == "" {
			canonVer = strings.TrimSpace(td.Version.VersionID)
		}
		return verifiedBoundAsset{kind: AssetKindTool, version: canonVer, environmentID: td.EnvironmentID}, nil
	}

	if s.catalog == nil || isNilLiteral(s.catalog) {
		return verifiedBoundAsset{}, NewError(ErrorCodeUnavailableRuntime, "canonical Studio Catalog Store owner is not wired to verify target asset (STD-05)", corr, 503, false)
	}
	var asset *Asset
	var err error
	if vas, ok := s.catalog.(VersionedAssetStore); ok {
		asset, err = vas.GetByVersion(ctx, tenantID, assetID, assetVersion)
	} else {
		asset, err = s.catalog.Get(ctx, tenantID, assetID)
		if err == nil && asset != nil && strings.TrimSpace(asset.Version.SemVer) != assetVersion && strings.TrimSpace(asset.Version.VersionID) != assetVersion {
			asset = nil
		}
	}
	if err != nil {
		if errors.Is(err, ErrAssetNotFound) {
			return verifiedBoundAsset{}, NewError(ErrorCodeAssetNotFound, "target Studio asset version not found", corr, 404, false)
		}
		return verifiedBoundAsset{}, NewError(ErrorCodeInternalError, fmt.Sprintf("failed to resolve canonical Studio asset: %v", err), corr, 500, true)
	}
	if asset == nil || strings.TrimSpace(asset.TenantID) != tenantID {
		return verifiedBoundAsset{}, NewError(ErrorCodeAssetNotFound, "target Studio asset version not found", corr, 404, false)
	}
	if asset.EnvironmentID != "" && !EnvironmentVisibleToCaller(auth, asset.EnvironmentID) {
		return verifiedBoundAsset{}, NewError(ErrorCodeAssetNotFound, "target Studio asset version not found", corr, 404, false)
	}
	// P2-2: Check caller's read permission for the REAL canonical asset kind BEFORE revealing environment or kind mismatch (eliminates cross-kind oracle).
	if !auth.CanReadAssetKind(asset.Type) {
		return verifiedBoundAsset{}, NewError(ErrorCodeAssetNotFound, "target Studio asset version not found", corr, 404, false)
	}
	if requestedEnv != "" && asset.EnvironmentID != "" && requestedEnv != asset.EnvironmentID {
		return verifiedBoundAsset{}, NewError(ErrorCodeCrossScopeBlocked, "binding environment does not match canonical Studio asset environment", corr, 403, false)
	}
	// Verify real asset kind matches caller declaration BEFORE authorizing/binding (STD-05).
	if asset.Type != requestedKind {
		return verifiedBoundAsset{}, NewError(ErrorCodeIncompatibleDependency, fmt.Sprintf("declared asset_kind %q does not match canonical asset kind %q", requestedKind, asset.Type), corr, 400, false)
	}
	if requireManage && !auth.CanManageAssetKind(asset.Type) {
		return verifiedBoundAsset{}, NewError(ErrorCodePermissionDenied, fmt.Sprintf("manage permission for target asset kind %s is required", asset.Type), corr, 403, false)
	}
	if !isBindableAssetStatus(asset.LifecycleState, asset.FunctionalState) {
		return verifiedBoundAsset{}, NewError(ErrorCodeIncompatibleDependency, fmt.Sprintf("cannot bind dependency to asset %q in lifecycle=%q functional=%q", assetID, asset.LifecycleState, asset.FunctionalState), corr, 400, false)
	}
	canonVer := strings.TrimSpace(asset.Version.SemVer)
	if canonVer == "" {
		canonVer = strings.TrimSpace(asset.Version.VersionID)
	}
	return verifiedBoundAsset{kind: asset.Type, version: canonVer, environmentID: asset.EnvironmentID}, nil
}

// listBindingsForAssetVersion returns active Studio bindings matching (tenantID, assetID, assetKind, canonical SemVer or VersionID, envID)
// for live EligibilityService evaluation (STD-05 / P1-3).
func (s *DependencyBoundaryService) listBindingsForAssetVersion(
	tenantID, assetID string,
	assetKind AssetKind,
	semVer, versionID, envID string,
) []*StudioDependencyBinding {
	if s == nil || s.store == nil {
		return nil
	}
	all := s.store.list(tenantID, assetID)
	out := make([]*StudioDependencyBinding, 0, len(all))
	sv := strings.TrimSpace(semVer)
	vid := strings.TrimSpace(versionID)
	for _, b := range all {
		if b.AssetKind != assetKind {
			continue
		}
		bv := strings.TrimSpace(b.AssetVersion)
		if (sv == "" || bv != sv) && (vid == "" || bv != vid) {
			continue
		}
		if b.EnvironmentID != "" && envID != "" && b.EnvironmentID != envID {
			continue
		}
		out = append(out, b.Clone())
	}
	return out
}

// WithClock overrides the clock for deterministic freshness tests.
func (s *DependencyBoundaryService) WithClock(fn func() time.Time) *DependencyBoundaryService {
	if fn != nil {
		s.now = fn
	}
	return s
}

func (s *DependencyBoundaryService) nextID(prefix string) string {
	return generateStudioUniqueID(prefix, &s.seq)
}

func (s *DependencyBoundaryService) resolveCorrelationID(raw string) (string, *ErrorEnvelope) {
	if raw == "" {
		return s.nextID("corr-std015"), nil
	}
	if hasControlRune(raw) || looksLikeRawSecret(raw) {
		return "", NewError(ErrorCodeInvalidInput, "correlation_id contains forbidden control runes or raw secret material", s.nextID("corr-std015"), 400, false)
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return s.nextID("corr-std015"), nil
	}
	if err := validateStoreIdentifier(trimmed, "correlation_id"); err != nil {
		return "", NewError(ErrorCodeInvalidInput, "correlation_id is invalid", s.nextID("corr-std015"), 400, false)
	}
	return trimmed, nil
}

func (s *DependencyBoundaryService) toSettingsAuth(auth AuthContext, validatedTenantRef string) platformsettings.AuthContext {
	perms := map[string]bool{}
	if auth.HasPermission(PermStudioLibraryRead) || auth.HasPermission(PermStudioArtifactManage) || auth.HasPermission(PermStudioSkillRead) {
		perms[platformsettings.PermSettingsHealthRead] = true
		perms[platformsettings.PermPlatformSettingsSecretRefRead] = true
	}
	tenant := strings.TrimSpace(validatedTenantRef)
	if tenant == "" {
		tenant = auth.TenantID
	}
	return platformsettings.AuthContext{
		PrincipalID:                    auth.PrincipalID,
		TenantID:                       tenant,
		EnvironmentID:                  auth.EnvironmentID,
		AuthorizedTenants:              cloneStringsPreserveEmpty(auth.AuthorizedTenantSet),
		AuthorizedEnvironments:         cloneStringsPreserveEmpty(auth.AuthorizedEnvironments),
		ExplicitAuthorizedTenants:      auth.ExplicitAuthorizedTenants || auth.AuthorizedTenantSet != nil,
		ExplicitAuthorizedEnvironments: auth.ExplicitAuthorizedEnvironments || auth.AuthorizedEnvironments != nil,
		Permissions:                    perms,
	}
}

func mapSettingsDepState(st platformsettings.DependencyHealthState) StudioDependencyState {
	switch st {
	case platformsettings.DependencyStateAvailable:
		return StudioDepStateAvailable
	case platformsettings.DependencyStateDegraded:
		return StudioDepStateDegraded
	case platformsettings.DependencyStateUnavailable:
		return StudioDepStateUnavailable
	case platformsettings.DependencyStateStale:
		return StudioDepStateStale
	case platformsettings.DependencyStateUnauthorized:
		return StudioDepStateUnauthorized
	case platformsettings.DependencyStateIncompatible:
		return StudioDepStateIncompatible
	default:
		return StudioDepStateUnavailable
	}
}

// DiscoverDependencies lists Settings-owned provider/runtime/integration projections and
// secret-safe opaque Secret Reference metadata visible in the caller's scope (Class 0).
// Restricted/unauthorized references redact protected metadata per CAP-STD-015 §15,
// and Secret References stay strictly single-active-tenant per CAP-SET-009 §22 (P2-2, P2-4).
func (s *DependencyBoundaryService) DiscoverDependencies(
	ctx context.Context,
	auth AuthContext,
	req DiscoverDependenciesRequest,
) ([]DiscoveredDependency, *ErrorEnvelope) {
	corr, corrErr := s.resolveCorrelationID(req.CorrelationID)
	if corrErr != nil {
		return nil, corrErr
	}
	if errEnv := ValidateTenantScope(auth, req.TenantRef, corr); errEnv != nil {
		return nil, errEnv
	}
	if !auth.HasPermission(PermStudioLibraryRead) {
		return nil, NewError(ErrorCodePermissionDenied, "perm.studio.library.read is required to discover dependencies", corr, 403, false)
	}
	if req.Kind != "" && !req.Kind.IsValid() {
		return nil, NewError(ErrorCodeInvalidInput, "invalid dependency kind", corr, 400, false)
	}
	if req.EnvironmentID != "" && !EnvironmentVisibleToCaller(auth, req.EnvironmentID) {
		return nil, NewError(ErrorCodeCrossScopeBlocked, "requested environment is outside caller scope", corr, 403, false)
	}

	settingsAuth := s.toSettingsAuth(auth, req.TenantRef)
	out := make([]DiscoveredDependency, 0)

	if req.Kind == "" || req.Kind != StudioDepKindSecretReference {
		if s.dependencies != nil {
			var settingsKind platformsettings.DependencyKind
			if req.Kind != "" {
				settingsKind = platformsettings.DependencyKind(req.Kind)
			}
			list, err := s.dependencies.ListProjections(ctx, settingsAuth, req.TenantRef, req.EnvironmentID, studioConsumerProduct, settingsKind)
			if err != nil {
				return nil, NewError(ErrorCodeUnavailableRuntime, "failed to read Platform Settings dependency projections", corr, 503, true)
			}
			for _, p := range list {
				if p.EnvironmentID != "" && !EnvironmentVisibleToCaller(auth, p.EnvironmentID) {
					continue
				}
				state := mapSettingsDepState(p.HealthState)
				item := DiscoveredDependency{
					RefID:               p.RefID,
					Kind:                StudioDependencyKind(p.Kind),
					SettingsOwner:       platformsettings.CanonicalOwnerSettings,
					TenantID:            p.TenantID,
					EnvironmentID:       p.EnvironmentID,
					DisplayName:         p.DisplayName,
					State:               state,
					ValueExposed:        false,
					CheckedAt:           p.CheckedAt,
					ExpiresAt:           p.ExpiresAt,
					AuthoritativeSource: p.AuthoritativeSource,
					EvidenceRef:         p.EvidenceRef,
					Message:             p.Message,
				}
				if state == StudioDepStateUnauthorized {
					// CAP-STD-015 §15 / SET-07 (P2-2): restricted refs expose only authorized metadata.
					item.DisplayName = "[RESTRICTED]"
					item.CompatibleAssetKinds = nil
					item.AuthoritativeSource = ""
					item.CheckedAt = time.Time{}
					item.ExpiresAt = time.Time{}
					item.EvidenceRef = ""
					item.Message = "dependency reference is unauthorized for Studio consumer"
				} else {
					item.CompatibleAssetKinds = append([]string(nil), p.CompatibleAssetKinds...)
				}
				out = append(out, item)
			}
		}
	}

	// CAP-SET-009 §22: Secret References are strictly single-active-tenant (never exposed across MSSP foreign tenants).
	if (req.Kind == "" || req.Kind == StudioDepKindSecretReference) && strings.TrimSpace(req.TenantRef) == strings.TrimSpace(auth.TenantID) {
		if s.secrets != nil {
			refs, err := s.secrets.ListSecretReferences(ctx, settingsAuth, req.TenantRef)
			if err != nil {
				return nil, NewError(ErrorCodeUnavailableRuntime, "failed to read Platform Settings secret reference metadata", corr, 503, true)
			}
			for _, r := range refs {
				if r.Reference.EnvironmentID != "" {
					if !EnvironmentVisibleToCaller(auth, r.Reference.EnvironmentID) {
						continue
					}
					if req.EnvironmentID != "" && req.EnvironmentID != r.Reference.EnvironmentID {
						continue
					}
				}
				state := mapSecretEffectiveStateToStudio(r.EffectiveState, r.Reference.AllowedConsumers)
				item := DiscoveredDependency{
					RefID:         r.Reference.RefID,
					Kind:          StudioDepKindSecretReference,
					SettingsOwner: platformsettings.CanonicalOwnerSettings,
					TenantID:      r.Reference.TenantID,
					EnvironmentID: r.Reference.EnvironmentID,
					State:         state,
					MaskedValue:   platformsettings.MaskedSecretMarker,
					ValueExposed:  false,
					CheckedAt:     r.InspectedAt,
					Message:       "opaque Settings secret reference (raw value never exposed)",
				}
				if state == StudioDepStateUnauthorized {
					// CAP-STD-015 §15 / P2-2: redact protected purpose, secret_type, and expiry for unauthorized consumer.
					item.DisplayName = "[RESTRICTED]"
				} else {
					item.DisplayName = r.Reference.Purpose
					item.SecretType = r.Reference.SecretType
					item.ExpiresAt = r.Reference.ExpiresAt
				}
				out = append(out, item)
			}
		}
	}

	sort.Slice(out, func(i, j int) bool {
		if out[i].Kind != out[j].Kind {
			return out[i].Kind < out[j].Kind
		}
		return out[i].RefID < out[j].RefID
	})
	return out, nil
}

func mapSecretEffectiveStateToStudio(st platformsettings.SecretReferenceState, allowedConsumers []string) StudioDependencyState {
	// SET-06: Empty AllowedConsumers fails closed as unauthorized (never implicit wildcard).
	if len(allowedConsumers) == 0 || !containsTrimmed(allowedConsumers, studioConsumerProduct) {
		return StudioDepStateUnauthorized
	}
	switch st {
	case platformsettings.SecretRefStateActive:
		return StudioDepStateAvailable
	case platformsettings.SecretRefStateRotating:
		return StudioDepStateDegraded
	case platformsettings.SecretRefStateExpired:
		return StudioDepStateStale
	case platformsettings.SecretRefStateRevoked, platformsettings.SecretRefStatePending:
		return StudioDepStateUnavailable
	default:
		return StudioDepStateUnavailable
	}
}

// ValidateDependencyAvailability performs Class 1 deterministic availability and compatibility
// validation without mutating Settings and without granting execution authorization (CAP-STD-015 §12, §25).
func (s *DependencyBoundaryService) ValidateDependencyAvailability(
	ctx context.Context,
	auth AuthContext,
	req ValidateDependencyRequest,
) (*DependencyAvailabilityResult, *ErrorEnvelope) {
	corr, corrErr := s.resolveCorrelationID(req.CorrelationID)
	if corrErr != nil {
		return nil, corrErr
	}
	now := s.now().UTC()
	if errEnv := ValidateTenantScope(auth, req.TenantRef, corr); errEnv != nil {
		return nil, errEnv
	}
	if !auth.HasPermission(PermStudioLibraryRead) {
		return nil, NewError(ErrorCodePermissionDenied, "perm.studio.library.read is required to validate dependencies", corr, 403, false)
	}
	if !req.Kind.IsValid() {
		return nil, NewError(ErrorCodeInvalidInput, "invalid dependency kind", corr, 400, false)
	}
	if err := validateStoreIdentifier(req.RefID, "ref_id"); err != nil || looksLikeRawSecret(req.RefID) {
		return nil, NewError(ErrorCodeInvalidInput, "invalid dependency ref_id", corr, 400, false)
	}
	if req.ExpectedSecretType != "" && (validateStoreIdentifier(req.ExpectedSecretType, "expected_secret_type") != nil || looksLikeRawSecret(req.ExpectedSecretType)) {
		return nil, NewError(ErrorCodeInvalidInput, "invalid expected_secret_type", corr, 400, false)
	}
	if req.RequiredScope != "" && (validateStoreIdentifier(req.RequiredScope, "required_scope") != nil || looksLikeRawSecret(req.RequiredScope)) {
		return nil, NewError(ErrorCodeInvalidInput, "invalid required_scope", corr, 400, false)
	}
	if req.EnvironmentID != "" && !EnvironmentVisibleToCaller(auth, req.EnvironmentID) {
		return nil, NewError(ErrorCodeCrossScopeBlocked, "requested environment is outside caller scope", corr, 403, false)
	}

	base := &DependencyAvailabilityResult{
		RefID:                        req.RefID,
		Kind:                         req.Kind,
		TenantID:                     req.TenantRef,
		EnvironmentID:                req.EnvironmentID,
		SettingsOwner:                platformsettings.CanonicalOwnerSettings,
		GrantsPermission:             false,
		GrantsExecutionAuthorization: false,
		GrantsEligibility:            false,
		SettingsOwnershipRetained:    true,
		ValueExposed:                 false,
		CorrelationID:                corr,
		AssessedAt:                   now,
	}

	if req.Kind == StudioDepKindSecretReference {
		base.MaskedDisplay = platformsettings.MaskedSecretMarker
		// CAP-SET-009 §22 / P2-4: cross-tenant secret reference validation fails closed as unauthorized.
		if strings.TrimSpace(req.TenantRef) != strings.TrimSpace(auth.TenantID) {
			base.State = StudioDepStateUnauthorized
			base.Reason = "cross-tenant secret reference access is forbidden"
			return base, nil
		}
		if s.secrets == nil {
			base.State = StudioDepStateUnavailable
			base.Reason = "Platform Settings CAP-SET-009 service unavailable"
			return base, nil
		}
		envForCheck := req.EnvironmentID
		if envForCheck == "" {
			envForCheck = auth.EnvironmentID
		}
		consumerCtx := platformsettings.WithAuthenticatedConsumerContext(ctx, platformsettings.AuthenticatedConsumerContext{
			PrincipalID:                    auth.PrincipalID,
			TenantID:                       auth.TenantID,
			EnvironmentID:                  auth.EnvironmentID,
			AuthorizedTenants:              cloneStringsPreserveEmpty(auth.AuthorizedTenantSet),
			AuthorizedEnvironments:         cloneStringsPreserveEmpty(auth.AuthorizedEnvironments),
			ExplicitAuthorizedTenants:      auth.ExplicitAuthorizedTenants || auth.AuthorizedTenantSet != nil,
			ExplicitAuthorizedEnvironments: auth.ExplicitAuthorizedEnvironments || auth.AuthorizedEnvironments != nil,
			ConsumerProduct:                studioConsumerProduct,
			Action:                         "validate-dependency",
		})
		check, err := s.secrets.ResolveSecretReferenceForConsumer(consumerCtx, platformsettings.ConsumerSecretCheckRequest{
			RefID:                        req.RefID,
			TenantID:                     req.TenantRef,
			EnvironmentID:                envForCheck,
			CallerPrincipalID:            auth.PrincipalID,
			CallerTenantID:               auth.TenantID,
			CallerEnvironmentID:          auth.EnvironmentID,
			CallerAuthorizedEnvironments: cloneStringsPreserveEmpty(auth.AuthorizedEnvironments),
			ConsumerProduct:              studioConsumerProduct,
			Action:                       "validate-dependency",
			ExpectedSecretType:           req.ExpectedSecretType,
			RequiredScope:                req.RequiredScope,
		})
		if err != nil {
			base.State = StudioDepStateUnavailable
			base.Reason = "secret reference lookup failed"
			return base, nil
		}
		if !check.Exists {
			if strings.Contains(check.Reason, "unauthorized") {
				base.State = StudioDepStateUnauthorized
			} else {
				base.State = StudioDepStateUnavailable
			}
			base.Reason = check.Reason
			return base, nil
		}
		// Check consumer authorization BEFORE lifecycle flags so unauthorized consumers get unauthorized without lifecycle leaks (P2-2).
		if !check.Authorized && strings.Contains(check.Reason, "consumer product is not authorized") {
			base.State = StudioDepStateUnauthorized
			base.Reason = check.Reason
			return base, nil
		}
		base.EnvironmentID = check.EnvironmentID
		if check.Revoked {
			base.State = StudioDepStateUnavailable
			base.Reason = "secret reference is revoked in Platform Settings"
			return base, nil
		}
		if check.Expired {
			base.State = StudioDepStateStale
			base.Reason = "secret reference has expired in Platform Settings"
			return base, nil
		}
		if !check.Authorized {
			if strings.Contains(check.Reason, "type mismatch") {
				base.State = StudioDepStateIncompatible
			} else if check.EffectiveState == platformsettings.SecretRefStatePending {
				base.State = StudioDepStateUnavailable
			} else {
				base.State = StudioDepStateUnauthorized
			}
			base.Reason = check.Reason
			return base, nil
		}
		base.CompatibleWithAsset = true
		if check.EffectiveState == platformsettings.SecretRefStateRotating {
			base.State = StudioDepStateDegraded
			base.Reason = "secret reference is currently rotating in Platform Settings"
		} else {
			base.State = StudioDepStateAvailable
		}
		return base, nil
	}

	if s.dependencies == nil {
		base.State = StudioDepStateUnavailable
		base.Reason = "Platform Settings dependency projection service unavailable"
		return base, nil
	}
	proj, err := s.dependencies.InspectProjection(ctx, s.toSettingsAuth(auth, req.TenantRef), req.TenantRef, req.EnvironmentID, req.RefID, studioConsumerProduct)
	if err != nil {
		base.State = StudioDepStateUnavailable
		base.Reason = "dependency projection not available in Platform Settings"
		return base, nil
	}
	if proj.HealthState == platformsettings.DependencyStateUnauthorized {
		base.State = StudioDepStateUnauthorized
		base.Reason = "dependency reference is unauthorized for Studio consumer"
		return base, nil
	}
	if StudioDependencyKind(proj.Kind) != req.Kind {
		base.State = StudioDepStateIncompatible
		base.Reason = fmt.Sprintf("Settings reference %q has kind %q, expected %q", proj.RefID, proj.Kind, req.Kind)
		return base, nil
	}
	base.EnvironmentID = proj.EnvironmentID
	base.CheckedAt = proj.CheckedAt
	base.ExpiresAt = proj.ExpiresAt
	base.AuthoritativeSource = proj.AuthoritativeSource
	base.EvidenceRef = proj.EvidenceRef
	base.State = mapSettingsDepState(proj.HealthState)
	base.Reason = proj.Message
	if req.TargetAssetKind != "" && len(proj.CompatibleAssetKinds) > 0 && !containsTrimmed(proj.CompatibleAssetKinds, string(req.TargetAssetKind)) {
		base.CompatibleWithAsset = false
		if base.State == StudioDepStateAvailable || base.State == StudioDepStateDegraded {
			base.State = StudioDepStateIncompatible
			base.Reason = fmt.Sprintf("dependency %q is incompatible with asset kind %q", proj.RefID, req.TargetAssetKind)
		}
		return base, nil
	}
	base.CompatibleWithAsset = base.State != StudioDepStateIncompatible
	return base, nil
}

// BindDependencyReference creates a Studio-owned functional binding to an authorized Platform Settings
// reference without storing credentials and without modifying Settings lifecycle (CAP-STD-015 §10, §12, §20).
func (s *DependencyBoundaryService) BindDependencyReference(
	ctx context.Context,
	auth AuthContext,
	req BindDependencyRequest,
) (*StudioDependencyBinding, *ErrorEnvelope) {
	corr, corrErr := s.resolveCorrelationID(req.CorrelationID)
	if corrErr != nil {
		return nil, corrErr
	}
	now := s.now().UTC()
	if errEnv := ValidateTenantScope(auth, req.TenantRef, corr); errEnv != nil {
		return nil, errEnv
	}
	if errEnv := RequireActiveTenantMutation(auth, req.TenantRef, corr); errEnv != nil {
		return nil, errEnv
	}
	if !auth.CanReadAssetKind(req.AssetKind) || !auth.CanManageAssetKind(req.AssetKind) {
		return nil, NewError(ErrorCodePermissionDenied, "read and manage permissions for asset kind are required to bind dependencies", corr, 403, false)
	}
	if err := validateStoreIdentifier(req.AssetID, "asset_id"); err != nil || looksLikeRawSecret(req.AssetID) {
		return nil, NewError(ErrorCodeInvalidInput, "invalid asset_id", corr, 400, false)
	}
	if err := validateStoreIdentifier(req.AssetVersion, "asset_version"); err != nil || looksLikeRawSecret(req.AssetVersion) {
		return nil, NewError(ErrorCodeInvalidInput, "invalid asset_version", corr, 400, false)
	}
	if err := validateStoreIdentifier(req.RefID, "ref_id"); err != nil || looksLikeRawSecret(req.RefID) {
		return nil, NewError(ErrorCodeInvalidInput, "invalid ref_id", corr, 400, false)
	}
	if req.ExpectedSecretType != "" && (validateStoreIdentifier(req.ExpectedSecretType, "expected_secret_type") != nil || looksLikeRawSecret(req.ExpectedSecretType)) {
		return nil, NewError(ErrorCodeInvalidInput, "invalid expected_secret_type", corr, 400, false)
	}
	if req.RequiredScope != "" && (validateStoreIdentifier(req.RequiredScope, "required_scope") != nil || looksLikeRawSecret(req.RequiredScope)) {
		return nil, NewError(ErrorCodeInvalidInput, "invalid required_scope", corr, 400, false)
	}
	if strings.TrimSpace(req.Purpose) == "" || hasControlRune(req.Purpose) {
		return nil, NewError(ErrorCodeInvalidInput, "binding purpose is required and must be safe text", corr, 400, false)
	}
	if looksLikeRawSecret(req.Purpose) {
		return nil, NewError(ErrorCodeInvalidInput, "raw secret material is forbidden in Studio dependency bindings", corr, 400, false)
	}
	resolvedEnv, envErr := resolveMutationEnvironment(auth, req.EnvironmentID, corr)
	if envErr != nil {
		return nil, envErr
	}

	// STD-05: Verify real canonical Studio asset/tool existence, kind, pinned version, tenant, environment, status, and permissions.
	verifiedAsset, assetErr := s.verifyCanonicalTargetAsset(
		ctx, auth, req.TenantRef, resolvedEnv, req.AssetID, req.AssetKind, req.AssetVersion, true, corr,
	)
	if assetErr != nil {
		return nil, assetErr
	}
	if resolvedEnv == "" && verifiedAsset.environmentID != "" {
		resolvedEnv = verifiedAsset.environmentID
	}

	assessment, valErr := s.ValidateDependencyAvailability(ctx, auth, ValidateDependencyRequest{
		TenantRef:          req.TenantRef,
		EnvironmentID:      resolvedEnv,
		RefID:              req.RefID,
		Kind:               req.Kind,
		TargetAssetKind:    verifiedAsset.kind,
		ExpectedSecretType: req.ExpectedSecretType,
		RequiredScope:      req.RequiredScope,
		CorrelationID:      corr,
	})
	if valErr != nil {
		return nil, valErr
	}

	// Preserve Settings dependency environment scope without widening or stripping it (P1-6).
	effectiveBindingEnv := resolvedEnv
	if assessment.EnvironmentID != "" {
		if effectiveBindingEnv == "" {
			if !EnvironmentVisibleToCaller(auth, assessment.EnvironmentID) {
				return nil, NewError(ErrorCodeCrossScopeBlocked, "target dependency environment is not authorized for caller", corr, 403, false)
			}
			effectiveBindingEnv = assessment.EnvironmentID
		} else if effectiveBindingEnv != assessment.EnvironmentID {
			return nil, NewError(ErrorCodeCrossScopeBlocked, "binding environment does not match target Settings dependency environment", corr, 403, false)
		}
	}

	// Strict allowlist: ONLY available or degraded dependencies may be bound (P3-1).
	if assessment.State != StudioDepStateAvailable && assessment.State != StudioDepStateDegraded {
		s.store.appendAudit(DependencyBindingAuditRecord{
			EventID: s.nextID("aud-std015"), CorrelationID: corr, ActorPrincipalID: sanitizeAuditActor(auth.PrincipalID),
			TenantID: req.TenantRef, EnvironmentID: effectiveBindingEnv, AssetID: req.AssetID, AssetKind: verifiedAsset.kind, RefID: req.RefID,
			Kind: req.Kind, Purpose: strings.TrimSpace(req.Purpose), Action: "bind-denied",
			HealthSnapshot: assessment.State, Outcome: "denied", Reason: assessment.Reason, Timestamp: now,
		})
		switch assessment.State {
		case StudioDepStateUnauthorized:
			return nil, NewError(ErrorCodePermissionDenied, "dependency reference is unauthorized for Studio binding", corr, 403, false)
		case StudioDepStateIncompatible:
			return nil, NewError(ErrorCodeIncompatibleDependency, assessment.Reason, corr, 400, false)
		default:
			return nil, NewError(ErrorCodeUnavailableRuntime, assessment.Reason, corr, 400, false)
		}
	}

	masked := req.RefID
	var expectedType, reqScope string
	if req.Kind == StudioDepKindSecretReference {
		masked = platformsettings.MaskedSecretMarker
		expectedType = strings.TrimSpace(req.ExpectedSecretType)
		reqScope = strings.TrimSpace(req.RequiredScope)
	}
	persistedVer := verifiedAsset.version
	if persistedVer == "" {
		persistedVer = strings.TrimSpace(req.AssetVersion)
	}
	binding := &StudioDependencyBinding{
		BindingID:                    s.nextID("bind-std015"),
		AssetID:                      req.AssetID,
		AssetKind:                    verifiedAsset.kind,
		AssetVersion:                 persistedVer,
		TenantID:                     req.TenantRef,
		EnvironmentID:                effectiveBindingEnv,
		RefID:                        req.RefID,
		Kind:                         req.Kind,
		Purpose:                      strings.TrimSpace(req.Purpose),
		ExpectedSecretType:           expectedType,
		RequiredScope:                reqScope,
		SettingsOwner:                platformsettings.CanonicalOwnerSettings,
		MaskedDisplay:                masked,
		HealthState:                  assessment.State,
		CheckedAt:                    assessment.CheckedAt,
		ExpiresAt:                    assessment.ExpiresAt,
		AuthoritativeSource:          assessment.AuthoritativeSource,
		EvidenceRef:                  assessment.EvidenceRef,
		BoundBy:                      auth.PrincipalID,
		BoundAt:                      now,
		HealthRefreshedAt:            now,
		CorrelationID:                corr,
		GrantsExecutionAuthorization: false,
	}
	if err := s.store.createWithAudit(binding, DependencyBindingAuditRecord{
		EventID: s.nextID("aud-std015"), CorrelationID: corr, ActorPrincipalID: sanitizeAuditActor(auth.PrincipalID),
		TenantID: binding.TenantID, EnvironmentID: binding.EnvironmentID, AssetID: binding.AssetID, AssetKind: binding.AssetKind,
		BindingID: binding.BindingID, RefID: binding.RefID, Kind: binding.Kind, Purpose: binding.Purpose,
		Action: "bind-dependency", HealthSnapshot: binding.HealthState, Outcome: "allowed", Timestamp: now,
	}); err != nil {
		return nil, NewError(ErrorCodeConcurrencyConflict, "failed to persist dependency binding and audit atomically", corr, 409, false)
	}
	return binding.Clone(), nil
}

// RefreshDependencyHealth refreshes a Studio binding's read-only health/freshness snapshot
// directly from Platform Settings without rebinding or altering Settings lifecycle (CAP-STD-015 §17).
// Enforces RequireActiveTenantMutation (ADR-0008: MSSP read-only) and explicit req.EnvironmentID checks (P1-5).
func (s *DependencyBoundaryService) RefreshDependencyHealth(
	ctx context.Context,
	auth AuthContext,
	req RefreshDependencyHealthRequest,
) (*StudioDependencyBinding, *ErrorEnvelope) {
	corr, corrErr := s.resolveCorrelationID(req.CorrelationID)
	if corrErr != nil {
		return nil, corrErr
	}
	now := s.now().UTC()
	if errEnv := ValidateTenantScope(auth, req.TenantRef, corr); errEnv != nil {
		return nil, errEnv
	}
	if errEnv := RequireActiveTenantMutation(auth, req.TenantRef, corr); errEnv != nil {
		return nil, errEnv
	}
	if !auth.HasPermission(PermStudioLibraryRead) {
		return nil, NewError(ErrorCodePermissionDenied, "perm.studio.library.read is required to refresh dependency health", corr, 403, false)
	}
	if req.EnvironmentID != "" {
		if hasControlRune(req.EnvironmentID) || isWildcardScopeSelector(req.EnvironmentID) || !EnvironmentVisibleToCaller(auth, req.EnvironmentID) {
			return nil, NewError(ErrorCodeCrossScopeBlocked, "requested refresh environment is invalid or unauthorized", corr, 403, false)
		}
	}
	existing, ok := s.store.get(req.TenantRef, req.BindingID)
	if !ok {
		return nil, NewError(ErrorCodeAssetNotFound, "dependency binding not found", corr, 404, false)
	}
	if existing.EnvironmentID != "" {
		if !EnvironmentVisibleToCaller(auth, existing.EnvironmentID) {
			return nil, NewError(ErrorCodeAssetNotFound, "dependency binding not found", corr, 404, false)
		}
		if req.EnvironmentID != "" && strings.TrimSpace(req.EnvironmentID) != existing.EnvironmentID {
			return nil, NewError(ErrorCodeCrossScopeBlocked, "requested refresh environment does not match binding environment", corr, 403, false)
		}
	}
	if !auth.CanReadAssetKind(existing.AssetKind) {
		return nil, NewError(ErrorCodePermissionDenied, fmt.Sprintf("read permission for bound asset kind %s is required to refresh dependency health", existing.AssetKind), corr, 403, false)
	}

	assessment, valErr := s.ValidateDependencyAvailability(ctx, auth, ValidateDependencyRequest{
		TenantRef:          existing.TenantID,
		EnvironmentID:      existing.EnvironmentID,
		RefID:              existing.RefID,
		Kind:               existing.Kind,
		TargetAssetKind:    existing.AssetKind,
		ExpectedSecretType: existing.ExpectedSecretType,
		RequiredScope:      existing.RequiredScope,
		CorrelationID:      corr,
	})
	if valErr != nil {
		return nil, valErr
	}

	// Preserve original binding identity/BoundAt/BoundBy — refresh updates health snapshot ONLY (no rebinding).
	updated := existing.Clone()
	updated.HealthState = assessment.State
	updated.CheckedAt = assessment.CheckedAt
	updated.ExpiresAt = assessment.ExpiresAt
	updated.AuthoritativeSource = assessment.AuthoritativeSource
	updated.EvidenceRef = assessment.EvidenceRef
	updated.HealthRefreshedAt = now
	if err := s.store.updateWithAudit(updated, DependencyBindingAuditRecord{
		EventID: s.nextID("aud-std015"), CorrelationID: corr, ActorPrincipalID: sanitizeAuditActor(auth.PrincipalID),
		TenantID: updated.TenantID, EnvironmentID: updated.EnvironmentID, AssetID: updated.AssetID, AssetKind: updated.AssetKind,
		BindingID: updated.BindingID, RefID: updated.RefID, Kind: updated.Kind, Purpose: updated.Purpose,
		Action: "refresh-health", HealthSnapshot: updated.HealthState, Outcome: "allowed", Timestamp: now,
	}); err != nil {
		return nil, NewError(ErrorCodeConcurrencyConflict, "failed to persist refreshed dependency health and audit", corr, 409, false)
	}
	return updated.Clone(), nil
}

// ListBindings returns Studio dependency bindings scoped to the caller's tenant, environment, and asset-kind permissions (STD-05).
func (s *DependencyBoundaryService) ListBindings(
	ctx context.Context,
	auth AuthContext,
	tenantRef, assetID string,
) ([]*StudioDependencyBinding, *ErrorEnvelope) {
	corr := s.nextID("corr-std015")
	if errEnv := ValidateTenantScope(auth, tenantRef, corr); errEnv != nil {
		return nil, errEnv
	}
	if !auth.HasPermission(PermStudioLibraryRead) {
		return nil, NewError(ErrorCodePermissionDenied, "perm.studio.library.read is required", corr, 403, false)
	}
	all := s.store.list(tenantRef, assetID)
	out := make([]*StudioDependencyBinding, 0, len(all))
	for _, b := range all {
		if b.EnvironmentID != "" && !EnvironmentVisibleToCaller(auth, b.EnvironmentID) {
			continue
		}
		if !auth.CanReadAssetKind(b.AssetKind) {
			continue
		}
		out = append(out, b.Clone())
	}
	return out, nil
}

// ListBindingAudit returns immutable CAP-STD-015 provenance records filtered by the caller's
// tenant, environment visibility, and asset-kind permissions (STD-05).
func (s *DependencyBoundaryService) ListBindingAudit(
	ctx context.Context,
	auth AuthContext,
	tenantRef, assetID string,
) ([]DependencyBindingAuditRecord, *ErrorEnvelope) {
	corr := s.nextID("corr-std015")
	if errEnv := ValidateTenantScope(auth, tenantRef, corr); errEnv != nil {
		return nil, errEnv
	}
	if !auth.HasPermission(PermStudioLibraryRead) {
		return nil, NewError(ErrorCodePermissionDenied, "perm.studio.library.read is required", corr, 403, false)
	}
	raw := s.store.listAudit(tenantRef, assetID)
	out := make([]DependencyBindingAuditRecord, 0, len(raw))
	for _, rec := range raw {
		if rec.EnvironmentID != "" && !EnvironmentVisibleToCaller(auth, rec.EnvironmentID) {
			continue
		}
		if !auth.CanReadAssetKind(rec.AssetKind) {
			continue
		}
		out = append(out, rec)
	}
	return out, nil
}

// Permanently blocked REQ-PROD-006 execution triggers on DependencyBoundaryService.
func (s *DependencyBoundaryService) Invoke(_ context.Context, _ AuthContext, _ any) error {
	return NewError(ErrorCodeExecutionBlocked, "Dependency boundary cannot execute tools or providers (REQ-PROD-006)", s.nextID("corr-std015"), 400, false)
}
func (s *DependencyBoundaryService) Execute(_ context.Context, _ AuthContext, _ any) error {
	return NewError(ErrorCodeExecutionBlocked, "Dependency boundary cannot execute tools or providers (REQ-PROD-006)", s.nextID("corr-std015"), 400, false)
}
func (s *DependencyBoundaryService) Run(_ context.Context, _ AuthContext, _ any) error {
	return NewError(ErrorCodeExecutionBlocked, "Dependency boundary cannot execute tools or providers (REQ-PROD-006)", s.nextID("corr-std015"), 400, false)
}
func (s *DependencyBoundaryService) Call(_ context.Context, _ AuthContext, _ any) error {
	return NewError(ErrorCodeExecutionBlocked, "Dependency boundary cannot execute tools or providers (REQ-PROD-006)", s.nextID("corr-std015"), 400, false)
}
func (s *DependencyBoundaryService) Trigger(_ context.Context, _ AuthContext, _ any) error {
	return NewError(ErrorCodeExecutionBlocked, "Dependency boundary cannot execute tools or providers (REQ-PROD-006)", s.nextID("corr-std015"), 400, false)
}

var studioPEMKeyPattern = regexp.MustCompile(`(?i)-----\s*BEGIN\s+[A-Z0-9 ]*(?:PRIVATE\s+KEY|CERTIFICATE|OPENSSH|PGP)`)

func looksLikeRawSecret(v string) bool {
	return studioPEMKeyPattern.MatchString(v) ||
		inlineAuthHeaderPattern.MatchString(v) ||
		inlineBearerPattern.MatchString(v) ||
		inlineCredURLPattern.MatchString(v) ||
		inlineTokenPattern.MatchString(v) ||
		inlineSecretKVPattern.MatchString(v)
}
