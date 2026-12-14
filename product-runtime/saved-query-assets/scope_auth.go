package savedqueryassets

import (
	"context"
	"reflect"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"
)

// ResolvedAsset is the authoritative owner view of a Saved Search / Query Asset.
// When QueryRef, QueryVersion, or RequiredSourceIDs are populated by the canonical
// owner, ProjectAuthorized and BuildExecutionHandoffAuthorized enforce exact binding
// so callers cannot detach a QueryRef or strip prerequisite Data Sources.
type ResolvedAsset struct {
	Exists              bool
	Allowed             bool
	TenantRef           string
	Kind                AssetKind
	AuthorRef           string
	ValidationState     ValidationState
	QueryRef            string
	QueryVersion        string
	RequiredSourceIDs   []string
	ParameterNames      []string
	LineageRef          string
	DeprecationReason   string
	ReplacementAssetRef string
}

// ResolvedQuery is the authoritative Shared Capabilities view of a versioned Query.
type ResolvedQuery struct {
	Exists         bool
	Allowed        bool
	TenantRef      string
	EnvironmentRef string
	Version        string
}

// ResolvedField is the authoritative field availability & access status for a Data Source.
type ResolvedField struct {
	Name    string
	Allowed bool
	State   FieldState
}

// ResolvedSource is the authoritative Platform Settings (CAP-SET-012) tenant-scoped Data Source view.
type ResolvedSource struct {
	Exists         bool
	Allowed        bool
	TenantRef      string
	EnvironmentRef string
	State          SourceState
	Fields         []ResolvedField
}

// ResolvedLinkedAsset is the authoritative owner check for lineage / replacement references.
type ResolvedLinkedAsset struct {
	Exists    bool
	Allowed   bool
	TenantRef string
}

// AssetOwnerResolver resolves Saved Search / Query Asset, Shared Query, Platform Settings
// Data Source prerequisites, and linked lineage/replacement references server-side (AUDIT-J).
type AssetOwnerResolver interface {
	ResolveAsset(ctx context.Context, tenantRef, assetID string, kind AssetKind) (ResolvedAsset, error)
	ResolveQuery(ctx context.Context, tenantRef, queryRef, queryVersion string) (ResolvedQuery, error)
	ResolveSource(ctx context.Context, tenantRef, sourceID string, fieldNames []string) (ResolvedSource, error)
	ResolveLinkedAsset(ctx context.Context, tenantRef, linkedAssetRef, role string) (ResolvedLinkedAsset, error)
}

// ProjectAuthorized produces an authoritative Saved Search / Query Asset projection (AUDIT-J):
//   - Requires active non-nil ctx, non-nil AssetOwnerResolver, and explicit non-empty AuthorizedEnvironments.
//   - Resolves asset, exact Query version, tenant-scoped Data Sources/fields (respecting CAP-SET-012),
//     and lineage/replacement references against their canonical owners rather than caller-asserted flags.
//   - Marks Projection.Authoritative = true.
func ProjectAuthorized(ctx context.Context, in Input, resolver AssetOwnerResolver) Result {
	result := Result{AuditRequired: true, Diagnostics: []string{}}
	reject := func(code ErrorCode) Result {
		result.ErrorCode = code
		result.Diagnostics = []string{}
		return result
	}

	if ctx == nil || ctx.Err() != nil || isNilInterface(resolver) {
		return reject(ErrorOwnerResolverRequired)
	}
	if strings.TrimSpace(in.MutationRequested) != "" {
		return reject(ErrorMutationOpenDecision)
	}
	if in.SearchJobExecutionRequested {
		return reject(ErrorSearchJobExecutionForbidden)
	}
	if strings.TrimSpace(in.TenantRef) == "" {
		return reject(ErrorMissingTenant)
	}
	if isWildcardScope(in.TenantRef) || !validScopeRef(in.TenantRef) {
		return reject(ErrorWildcardTenant)
	}
	if !containsValidScope(in.AuthorizedTenants, in.TenantRef) {
		return reject(ErrorCrossTenant)
	}
	if strings.TrimSpace(in.EnvironmentRef) == "" {
		return reject(ErrorMissingEnvironment)
	}
	if isWildcardScope(in.EnvironmentRef) || !validScopeRef(in.EnvironmentRef) {
		return reject(ErrorWildcardEnvironment)
	}
	if len(in.AuthorizedEnvironments) == 0 || !containsValidScope(in.AuthorizedEnvironments, in.EnvironmentRef) {
		return reject(ErrorUnauthorizedEnvironment)
	}
	if strings.TrimSpace(in.AssetID) == "" || isWildcardScope(in.AssetID) || !validScopeRef(in.AssetID) {
		return reject(ErrorMissingAssetID)
	}
	if in.AssetKind != AssetSavedSearch && in.AssetKind != AssetQueryAsset {
		return reject(ErrorInvalidAssetKind)
	}
	if strings.TrimSpace(in.QueryRef) == "" || isWildcardScope(in.QueryRef) || !validScopeRef(in.QueryRef) {
		return reject(ErrorMissingQueryRef)
	}
	if strings.TrimSpace(in.QueryVersion) == "" || isWildcardScope(in.QueryVersion) || !validScopeRef(in.QueryVersion) {
		return reject(ErrorMissingQueryVersion)
	}
	if len(in.Sources) == 0 {
		return reject(ErrorMissingSourcePrerequisites)
	}

	asset, err := resolver.ResolveAsset(ctx, in.TenantRef, in.AssetID, in.AssetKind)
	if err != nil {
		return reject(ErrorOwnerResolutionFailed)
	}
	if !asset.Exists || !asset.Allowed {
		return reject(ErrorAssetAccessDenied)
	}
	if asset.TenantRef != in.TenantRef {
		return reject(ErrorCrossTenant)
	}
	if asset.Kind != in.AssetKind {
		return reject(ErrorInvalidAssetKind)
	}
	if strings.TrimSpace(asset.AuthorRef) == "" {
		return reject(ErrorMissingAuthor)
	}
	if asset.QueryRef != "" && asset.QueryRef != in.QueryRef {
		return reject(ErrorMissingQueryRef)
	}
	if asset.QueryVersion != "" && asset.QueryVersion != in.QueryVersion {
		return reject(ErrorMissingQueryVersion)
	}
	if len(asset.RequiredSourceIDs) > 0 {
		providedSources := make(map[string]bool, len(in.Sources))
		for _, s := range in.Sources {
			providedSources[s.ID] = true
		}
		for _, reqID := range asset.RequiredSourceIDs {
			if strings.TrimSpace(reqID) == "" || !providedSources[reqID] {
				return reject(ErrorMissingSourcePrerequisites)
			}
		}
	}

	query, err := resolver.ResolveQuery(ctx, in.TenantRef, in.QueryRef, in.QueryVersion)
	if err != nil {
		return reject(ErrorOwnerResolutionFailed)
	}
	if !query.Exists || !query.Allowed {
		return reject(ErrorQueryAccessDenied)
	}
	if query.TenantRef != in.TenantRef {
		return reject(ErrorCrossTenantQuery)
	}
	if query.Version != in.QueryVersion {
		return reject(ErrorMissingQueryVersion)
	}
	if query.EnvironmentRef != "" {
		if isWildcardScope(query.EnvironmentRef) || !validScopeRef(query.EnvironmentRef) || query.EnvironmentRef != in.EnvironmentRef {
			return reject(ErrorCrossEnvironmentQuery)
		}
	}

	if strings.TrimSpace(asset.LineageRef) != "" {
		lineage, lErr := resolver.ResolveLinkedAsset(ctx, in.TenantRef, asset.LineageRef, "lineage")
		if lErr != nil {
			return reject(ErrorOwnerResolutionFailed)
		}
		if !lineage.Exists || !lineage.Allowed {
			return reject(ErrorLineageAccessDenied)
		}
		if lineage.TenantRef != in.TenantRef {
			return reject(ErrorCrossTenantLineage)
		}
	}
	if strings.TrimSpace(asset.ReplacementAssetRef) != "" {
		repl, rErr := resolver.ResolveLinkedAsset(ctx, in.TenantRef, asset.ReplacementAssetRef, "replacement")
		if rErr != nil {
			return reject(ErrorOwnerResolutionFailed)
		}
		if !repl.Exists || !repl.Allowed {
			return reject(ErrorReplacementAccessDenied)
		}
		if repl.TenantRef != in.TenantRef {
			return reject(ErrorCrossTenantReplacement)
		}
	}

	incompatible := false
	stale := false
	switch asset.ValidationState {
	case ValidationValidated:
	case ValidationStale:
		stale = true
		result.Diagnostics = append(result.Diagnostics, "validation:stale")
	case ValidationIncompatible:
		incompatible = true
		result.Diagnostics = append(result.Diagnostics, "validation:incompatible")
	default:
		return reject(ErrorInvalidValidationState)
	}

	parameters := make([]string, len(asset.ParameterNames))
	for i, parameter := range asset.ParameterNames {
		if strings.TrimSpace(parameter) == "" {
			return reject(ErrorInvalidParameter)
		}
		parameters[i] = parameter
	}

	sources := make([]ProjectedSource, 0, len(in.Sources))
	for _, reqSource := range in.Sources {
		if strings.TrimSpace(reqSource.ID) == "" || isWildcardScope(reqSource.ID) || !validScopeRef(reqSource.ID) {
			return reject(ErrorInvalidSource)
		}
		fieldNames := make([]string, len(reqSource.Fields))
		for i, f := range reqSource.Fields {
			if strings.TrimSpace(f.Name) == "" {
				return reject(ErrorInvalidField)
			}
			fieldNames[i] = f.Name
		}
		resolvedSrc, sErr := resolver.ResolveSource(ctx, in.TenantRef, reqSource.ID, fieldNames)
		if sErr != nil {
			return reject(ErrorOwnerResolutionFailed)
		}
		if !resolvedSrc.Exists || !resolvedSrc.Allowed {
			return reject(ErrorSourceAccessDenied)
		}
		if resolvedSrc.TenantRef != in.TenantRef {
			return reject(ErrorCrossTenantSource)
		}
		// CAP-SET-012: Data Source is tenant-scoped; do not require EnvironmentRef, but validate when attached.
		if resolvedSrc.EnvironmentRef != "" {
			if isWildcardScope(resolvedSrc.EnvironmentRef) || !validScopeRef(resolvedSrc.EnvironmentRef) || resolvedSrc.EnvironmentRef != in.EnvironmentRef {
				return reject(ErrorCrossEnvironmentSource)
			}
		}
		projected := ProjectedSource{
			ID: reqSource.ID, TenantRef: resolvedSrc.TenantRef, State: resolvedSrc.State,
			Fields: make([]ProjectedField, 0, len(resolvedSrc.Fields)),
		}
		switch resolvedSrc.State {
		case SourceAvailable:
		case SourceStale:
			stale = true
			result.Diagnostics = append(result.Diagnostics, "source:"+reqSource.ID+":stale")
		case SourceMissing:
			incompatible = true
			result.Diagnostics = append(result.Diagnostics, "source:"+reqSource.ID+":missing")
			sources = append(sources, projected)
			continue
		default:
			return reject(ErrorInvalidSourceState)
		}
		resolvedFieldByName := make(map[string]ResolvedField, len(resolvedSrc.Fields))
		for _, field := range resolvedSrc.Fields {
			if strings.TrimSpace(field.Name) == "" {
				return reject(ErrorInvalidField)
			}
			if _, dup := resolvedFieldByName[field.Name]; dup {
				return reject(ErrorInvalidField)
			}
			if !field.Allowed {
				return reject(ErrorFieldAccessDenied)
			}
			switch field.State {
			case FieldAvailable:
			case FieldStale:
				stale = true
				result.Diagnostics = append(result.Diagnostics, "field:"+reqSource.ID+"/"+field.Name+":stale")
			case FieldMissing, FieldRemoved:
				incompatible = true
				result.Diagnostics = append(result.Diagnostics, "field:"+reqSource.ID+"/"+field.Name+":"+string(field.State))
			default:
				return reject(ErrorInvalidFieldState)
			}
			resolvedFieldByName[field.Name] = field
			projected.Fields = append(projected.Fields, ProjectedField{Name: field.Name, State: field.State})
		}
		// Fail closed if the canonical owner omitted any requested prerequisite field.
		for _, reqField := range fieldNames {
			if _, present := resolvedFieldByName[reqField]; !present {
				return reject(ErrorFieldAccessDenied)
			}
		}
		sources = append(sources, projected)
	}

	sort.Strings(result.Diagnostics)
	result.Compatibility = "compatible"
	if incompatible {
		result.Compatibility = "incompatible"
	} else if stale {
		result.Compatibility = "stale"
	}
	result.Allowed = true
	result.HandoffEligible = result.Compatibility == "compatible"
	result.ImmutableProjection = true
	result.DeepCopyIsolated = true
	result.Projection = &Projection{
		TenantRef:           in.TenantRef,
		EnvironmentRef:      in.EnvironmentRef,
		AssetID:             in.AssetID,
		AssetKind:           in.AssetKind,
		QueryRef:            in.QueryRef,
		QueryTenantRef:      query.TenantRef,
		QueryVersion:        query.Version,
		AuthorRef:           asset.AuthorRef,
		ValidationState:     asset.ValidationState,
		ParameterNames:      parameters,
		Sources:             sources,
		LineageRef:          asset.LineageRef,
		DeprecationReason:   asset.DeprecationReason,
		ReplacementAssetRef: asset.ReplacementAssetRef,
		Compatibility:       result.Compatibility,
		Diagnostics:         append([]string(nil), result.Diagnostics...),
		HandoffEligible:     result.HandoffEligible,
		Authoritative:       true,
	}
	return result
}

// BuildExecutionHandoffAuthorized enforces authoritative projection provenance and live
// owner re-evaluation of asset, query version, and prerequisite Data Sources/fields at
// handoff time (AUDIT-J).
func BuildExecutionHandoffAuthorized(ctx context.Context, projected Result, in HandoffInput, resolver AssetOwnerResolver) HandoffResult {
	reject := func(code ErrorCode) HandoffResult {
		return HandoffResult{AuditRequired: true, ErrorCode: code}
	}
	if ctx == nil || ctx.Err() != nil || isNilInterface(resolver) {
		return reject(ErrorOwnerResolverRequired)
	}
	if !projected.Allowed || projected.Projection == nil {
		return reject(ErrorHandoffProjectionUnavailable)
	}
	if !projected.Projection.Authoritative {
		return reject(ErrorOwnerResolverRequired)
	}
	if len(in.AuthorizedEnvironments) == 0 || !containsValidScope(in.AuthorizedEnvironments, in.EnvironmentRef) {
		return reject(ErrorUnauthorizedEnvironment)
	}
	base := BuildExecutionHandoff(projected, in)
	if !base.Allowed || base.Draft == nil {
		return base
	}
	// Read exclusively from the deep-copied base.Draft to prevent TOCTOU mutation of projected.Projection.
	draft := base.Draft
	if len(draft.Sources) == 0 {
		return reject(ErrorMissingSourcePrerequisites)
	}
	asset, err := resolver.ResolveAsset(ctx, draft.TenantRef, draft.ReturnContext.AssetID, draft.ReturnContext.AssetKind)
	if err != nil {
		return reject(ErrorOwnerResolutionFailed)
	}
	if !asset.Exists || !asset.Allowed || asset.TenantRef != draft.TenantRef || asset.ValidationState != ValidationValidated {
		return reject(ErrorAssetAccessDenied)
	}
	if asset.Kind != draft.ReturnContext.AssetKind {
		return reject(ErrorInvalidAssetKind)
	}
	if asset.QueryRef != "" && asset.QueryRef != draft.QueryRef {
		return reject(ErrorMissingQueryRef)
	}
	if asset.QueryVersion != "" && asset.QueryVersion != draft.QueryVersion {
		return reject(ErrorMissingQueryVersion)
	}
	if len(asset.RequiredSourceIDs) > 0 {
		draftSources := make(map[string]bool, len(draft.Sources))
		for _, s := range draft.Sources {
			draftSources[s.ID] = true
		}
		for _, reqID := range asset.RequiredSourceIDs {
			if strings.TrimSpace(reqID) == "" || !draftSources[reqID] {
				return reject(ErrorMissingSourcePrerequisites)
			}
		}
	}
	liveParams := make(map[string]bool, len(asset.ParameterNames))
	for _, pName := range asset.ParameterNames {
		if strings.TrimSpace(pName) == "" {
			return reject(ErrorInvalidParameter)
		}
		liveParams[pName] = true
	}
	for _, binding := range draft.ParameterValues {
		if !liveParams[binding.Name] {
			return reject(ErrorHandoffUnknownParameter)
		}
	}

	query, err := resolver.ResolveQuery(ctx, draft.TenantRef, draft.QueryRef, draft.QueryVersion)
	if err != nil {
		return reject(ErrorOwnerResolutionFailed)
	}
	if !query.Exists || !query.Allowed || query.TenantRef != draft.TenantRef || query.Version != draft.QueryVersion {
		return reject(ErrorQueryAccessDenied)
	}
	if query.EnvironmentRef != "" && query.EnvironmentRef != draft.EnvironmentRef {
		return reject(ErrorCrossEnvironmentQuery)
	}
	for _, src := range draft.Sources {
		resolvedSrc, sErr := resolver.ResolveSource(ctx, draft.TenantRef, src.ID, src.RequiredFields)
		if sErr != nil {
			return reject(ErrorOwnerResolutionFailed)
		}
		if !resolvedSrc.Exists || !resolvedSrc.Allowed || resolvedSrc.TenantRef != draft.TenantRef {
			return reject(ErrorSourceAccessDenied)
		}
		if resolvedSrc.EnvironmentRef != "" && resolvedSrc.EnvironmentRef != draft.EnvironmentRef {
			return reject(ErrorCrossEnvironmentSource)
		}
		if resolvedSrc.State != SourceAvailable {
			return reject(ErrorHandoffIneligible)
		}
		resolvedFieldByName := make(map[string]ResolvedField, len(resolvedSrc.Fields))
		for _, f := range resolvedSrc.Fields {
			if strings.TrimSpace(f.Name) == "" {
				return reject(ErrorInvalidField)
			}
			if _, dup := resolvedFieldByName[f.Name]; dup {
				return reject(ErrorInvalidField)
			}
			if !f.Allowed {
				return reject(ErrorFieldAccessDenied)
			}
			if f.State != FieldAvailable {
				return reject(ErrorHandoffIneligible)
			}
			resolvedFieldByName[f.Name] = f
		}
		for _, reqField := range src.RequiredFields {
			if _, present := resolvedFieldByName[reqField]; !present {
				return reject(ErrorFieldAccessDenied)
			}
		}
	}
	draft.Authoritative = true
	return base
}

func isWildcardScope(value string) bool {
	trimmed := strings.TrimSpace(value)
	return trimmed == "*" || trimmed == "%" || strings.EqualFold(trimmed, "all") ||
		strings.Contains(trimmed, "*") || strings.Contains(trimmed, "%")
}

func validScopeRef(value string) bool {
	if value == "" || len(value) > 128 || !utf8.ValidString(value) {
		return false
	}
	for _, r := range value {
		if unicode.IsSpace(r) || unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return false
		}
	}
	return true
}

func containsValidScope(values []string, want string) bool {
	if !validScopeRef(want) || isWildcardScope(want) {
		return false
	}
	for _, value := range values {
		if value == want && validScopeRef(value) && !isWildcardScope(value) {
			return true
		}
	}
	return false
}

func isNilInterface(v any) bool {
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
