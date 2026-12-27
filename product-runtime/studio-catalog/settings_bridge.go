package studiocatalog

import (
	"context"
	"fmt"
	"strings"

	platformsettings "github.com/tobianahillel-afk/cmdr/product-runtime/platform-settings"
)

const studioConsumerProduct = "cmdr-studio"

// PlatformSettingsSecretAuthorizer wires CMDR Studio Tool Input Validation (CAP-STD-004)
// directly to the owning Platform Settings Secret Reference service (CAP-SET-009).
// Raw secret values are never requested, received, stored, or logged across this boundary.
type PlatformSettingsSecretAuthorizer struct {
	service *platformsettings.SecretReferenceService
}

// NewPlatformSettingsSecretAuthorizer constructs a real CAP-SET-009 -> CAP-STD-004 adapter.
func NewPlatformSettingsSecretAuthorizer(service *platformsettings.SecretReferenceService) *PlatformSettingsSecretAuthorizer {
	return &PlatformSettingsSecretAuthorizer{service: service}
}

// attachVerifiedStudioConsumerContext derives a server-attested Platform Settings consumer context
// strictly from a server-validated Studio AuthContext (never from untrusted SecretReferenceCheckRequest fields, SET-06 / P1-1).
func attachVerifiedStudioConsumerContext(ctx context.Context, auth AuthContext, effectiveEnv string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	envID := strings.TrimSpace(auth.EnvironmentID)
	if envID == "" {
		cand := strings.TrimSpace(effectiveEnv)
		if cand != "" && EnvironmentVisibleToCaller(auth, cand) {
			envID = cand
		}
	}
	return platformsettings.WithAuthenticatedConsumerContext(ctx, platformsettings.AuthenticatedConsumerContext{
		PrincipalID:                    auth.PrincipalID,
		TenantID:                       auth.TenantID,
		EnvironmentID:                  envID,
		AuthorizedTenants:              cloneStringsPreserveEmpty(auth.AuthorizedTenantSet),
		AuthorizedEnvironments:         cloneStringsPreserveEmpty(auth.AuthorizedEnvironments),
		ExplicitAuthorizedTenants:      auth.ExplicitAuthorizedTenants || auth.AuthorizedTenantSet != nil,
		ExplicitAuthorizedEnvironments: auth.ExplicitAuthorizedEnvironments || auth.AuthorizedEnvironments != nil,
		ConsumerProduct:                studioConsumerProduct,
		Action:                         "validate-binding",
	})
}

// VerifySecretReference verifies existence, caller authorization, revocation/expiry,
// secret type, required scope, and tenant/environment isolation against Platform Settings.
// SET-06 (P1-1): Strictly requires a server-attested AuthenticatedConsumerContext already on ctx;
// untrusted SecretReferenceCheckRequest.Caller* fields are NEVER promoted to AuthenticatedConsumerContext.
func (a *PlatformSettingsSecretAuthorizer) VerifySecretReference(
	ctx context.Context,
	req SecretReferenceCheckRequest,
) (SecretReferenceCheckResult, error) {
	if a == nil || a.service == nil {
		return SecretReferenceCheckResult{
			Exists:     false,
			Authorized: false,
			Reason:     "Platform Settings CAP-SET-009 service is unavailable",
		}, nil
	}
	if req.Owner != "" && req.Owner != platformsettings.CanonicalOwnerSettings {
		return SecretReferenceCheckResult{
			Exists:     false,
			Authorized: false,
			Reason:     "secret reference owner must be Platform Settings (CAP-SET-009)",
		}, nil
	}
	if ctx == nil {
		return SecretReferenceCheckResult{
			Exists:     false,
			Authorized: false,
			Reason:     "authenticated consumer context is required on ctx",
		}, nil
	}
	if err := ctx.Err(); err != nil {
		return SecretReferenceCheckResult{
			Exists:     false,
			Authorized: false,
			Reason:     "secret reference verification failed",
		}, err
	}
	if _, ok := platformsettings.AuthenticatedConsumerFromContext(ctx); !ok {
		return SecretReferenceCheckResult{
			Exists:     false,
			Authorized: false,
			Reason:     "authenticated consumer context is required on ctx",
		}, nil
	}
	res, err := a.service.ResolveSecretReferenceForConsumer(ctx, platformsettings.ConsumerSecretCheckRequest{
		RefID:                        req.RefID,
		TenantID:                     req.TenantID,
		EnvironmentID:                req.EnvironmentID,
		CallerPrincipalID:            req.CallerPrincipalID,
		CallerTenantID:               req.CallerTenantID,
		CallerEnvironmentID:          req.CallerEnvironmentID,
		CallerAuthorizedEnvironments: cloneStringsPreserveEmpty(req.CallerAuthorizedEnvironments),
		ConsumerProduct:              studioConsumerProduct,
		Action:                       "validate-binding",
		ExpectedVersion:              req.ExpectedVersion,
		ExpectedSecretType:           req.SecretType,
		RequiredScope:                req.RequiredScope,
	})
	if err != nil {
		return SecretReferenceCheckResult{
			Exists:     false,
			Authorized: false,
			Reason:     "secret reference verification failed",
		}, err
	}
	return SecretReferenceCheckResult{
		Exists:        res.Exists,
		Authorized:    res.Authorized,
		Revoked:       res.Revoked,
		Expired:       res.Expired,
		TenantID:      res.TenantID,
		EnvironmentID: res.EnvironmentID,
		SecretType:    res.SecretType,
		Version:       res.Version,
		ExpiresAt:     res.ExpiresAt,
		Reason:        res.Reason,
	}, nil
}

// PlatformSettingsRuntimeHealthAuthority wires CMDR Studio Tool Runtime Availability
// (CAP-STD-003 AUDIT-E / CAP-STD-015) directly to real Platform Settings provider,
// runtime, and integration health projections.
type PlatformSettingsRuntimeHealthAuthority struct {
	dependencies *platformsettings.DependencyProjectionService
	tools        ToolStore
}

// NewPlatformSettingsRuntimeHealthAuthority constructs a real CAP-STD-015/Settings -> CAP-STD-003 adapter.
func NewPlatformSettingsRuntimeHealthAuthority(
	dependencies *platformsettings.DependencyProjectionService,
	tools ToolStore,
) *PlatformSettingsRuntimeHealthAuthority {
	return &PlatformSettingsRuntimeHealthAuthority{
		dependencies: dependencies,
		tools:        tools,
	}
}

func mapStudioHealthToSettingsState(status RuntimeAvailabilityStatus) (platformsettings.DependencyHealthState, bool) {
	hs := strings.ToLower(strings.TrimSpace(status.HealthStatus))
	// Reject contradictory availability flags (e.g., IsAvailable=true paired with HealthStatus="degraded", P1-7).
	if status.IsAvailable && hs != "" && hs != "available" {
		return "", false
	}
	switch hs {
	case "available":
		return platformsettings.DependencyStateAvailable, true
	case "degraded", "partial":
		return platformsettings.DependencyStateDegraded, true
	case "stale":
		return platformsettings.DependencyStateStale, true
	case "unavailable":
		return platformsettings.DependencyStateUnavailable, true
	default:
		if status.IsAvailable {
			return platformsettings.DependencyStateAvailable, true
		}
		return platformsettings.DependencyStateUnavailable, true
	}
}

// VerifyRuntimeHealthReport validates a reported runtime availability update against
// real Platform Settings projections for the Tool's declared provider/runtime/integration refs.
func (a *PlatformSettingsRuntimeHealthAuthority) VerifyRuntimeHealthReport(
	ctx context.Context,
	req RuntimeHealthVerificationRequest,
) (RuntimeHealthVerificationResult, error) {
	if a == nil || a.dependencies == nil || a.tools == nil {
		return RuntimeHealthVerificationResult{
			Authorized: false,
			Reason:     "Platform Settings runtime health authority is unavailable",
		}, nil
	}
	reqTenant := strings.TrimSpace(req.TenantID)
	reqVersion := strings.TrimSpace(req.ToolVersion)
	var tool *ToolDefinition
	var err error
	if reqVersion != "" {
		if vts, ok := a.tools.(VersionedToolStore); ok {
			tool, err = vts.GetByVersion(ctx, reqTenant, req.ToolID, reqVersion)
		} else {
			tool, err = a.tools.Get(ctx, reqTenant, req.ToolID)
			if err == nil && tool != nil && strings.TrimSpace(tool.Version.SemVer) != reqVersion {
				tool = nil
			}
		}
	} else {
		tool, err = a.tools.Get(ctx, reqTenant, req.ToolID)
	}
	if err != nil || tool == nil {
		return RuntimeHealthVerificationResult{
			Authorized: false,
			Reason:     fmt.Sprintf("tool %q (version %q) not found in canonical ToolStore", req.ToolID, reqVersion),
		}, nil
	}
	if stVer := strings.TrimSpace(req.Status.ToolVersion); stVer != "" && strings.TrimSpace(tool.Version.SemVer) != "" && stVer != strings.TrimSpace(tool.Version.SemVer) {
		return RuntimeHealthVerificationResult{
			Authorized: false,
			Reason:     "reported status tool_version does not match canonical tool version (STD-09)",
		}, nil
	}
	if strings.TrimSpace(tool.TenantID) != reqTenant {
		return RuntimeHealthVerificationResult{
			Authorized: false,
			Reason:     "canonical tool tenant does not match reported runtime health tenant",
		}, nil
	}
	targetEnv := strings.TrimSpace(req.EnvironmentID)
	toolEnv := strings.TrimSpace(tool.EnvironmentID)
	if targetEnv != toolEnv {
		return RuntimeHealthVerificationResult{
			Authorized: false,
			Reason:     "reported runtime health environment must strictly match canonical tool environment",
		}, nil
	}
	depsDigest := computeToolDependenciesDigest(tool)
	if reqDigest := strings.TrimSpace(req.DependenciesDigest); reqDigest != "" && reqDigest != depsDigest {
		return RuntimeHealthVerificationResult{
			Authorized: false,
			Reason:     "reported runtime health dependencies_digest does not match canonical pinned tool dependencies (STD-09)",
		}, nil
	}
	mappedState, ok := mapStudioHealthToSettingsState(req.Status)
	if !ok {
		return RuntimeHealthVerificationResult{
			Authorized: false,
			Reason:     "contradictory runtime availability flags: is_available=true requires health_status='available'",
		}, nil
	}
	refIDs, expectedKinds := collectToolSettingsDependencyRefs(tool)
	if len(refIDs) == 0 {
		return RuntimeHealthVerificationResult{
			Authorized: false,
			Reason:     "tool declares no bound Platform Settings provider, runtime, or integration references",
		}, nil
	}
	// STD-09: Bind runtime_id strictly to declared runtime/provider refs of this exact pinned tool version.
	runtimeID := strings.TrimSpace(req.RuntimeID)
	if runtimeID == "" {
		runtimeID = strings.TrimSpace(req.Status.RuntimeID)
	}
	if runtimeID != "" {
		if _, declared := expectedKinds[runtimeID]; !declared {
			return RuntimeHealthVerificationResult{
				Authorized: false,
				Reason:     fmt.Sprintf("reported runtime_id %q is not bound to tool %q version %q (STD-09)", runtimeID, tool.ID, tool.Version.SemVer),
			}, nil
		}
	} else {
		for _, id := range refIDs {
			if expectedKinds[id] == platformsettings.DependencyKindRuntime {
				runtimeID = id
				break
			}
		}
		if runtimeID == "" && len(refIDs) > 0 {
			runtimeID = refIDs[0]
		}
	}
	res, err := a.dependencies.VerifyRuntimeHealthEvidence(ctx, platformsettings.RuntimeHealthCheckRequest{
		TenantID:           reqTenant,
		EnvironmentID:      targetEnv,
		DependencyRefIDs:   refIDs,
		ExpectedKindsByRef: expectedKinds,
		TargetAssetKind:    string(AssetKindTool),
		ConsumerProduct:    studioConsumerProduct,
		RequestedState:     mappedState,
		EvidenceRef:        strings.TrimSpace(req.Status.EvidenceRef),
	})
	if err != nil {
		return RuntimeHealthVerificationResult{
			Authorized: false,
			Reason:     "runtime health verification failed",
		}, err
	}
	return RuntimeHealthVerificationResult{
		Authorized:          res.Authorized,
		AuthoritativeSource: res.AuthoritativeSource,
		EvidenceRef:         res.EvidenceRef,
		FreshnessTTL:        res.FreshnessTTL,
		CheckedAt:           res.CheckedAt,
		ExpiresAt:           res.ExpiresAt,
		RuntimeID:           runtimeID,
		DependenciesDigest:  depsDigest,
		ProofVersion:        res.ProofVersion,
		Reason:              res.Reason,
	}, nil
}

func collectToolSettingsDependencyRefs(tool *ToolDefinition) ([]string, map[string]platformsettings.DependencyKind) {
	seen := make(map[string]bool)
	out := make([]string, 0)
	kinds := make(map[string]platformsettings.DependencyKind)
	add := func(id string, kind platformsettings.DependencyKind) {
		trimmed := strings.TrimSpace(id)
		if trimmed == "" {
			return
		}
		if !seen[trimmed] {
			seen[trimmed] = true
			out = append(out, trimmed)
		}
		if kind != "" {
			kinds[trimmed] = kind
		}
	}
	for _, pr := range tool.ProviderRefs {
		var k platformsettings.DependencyKind
		switch strings.ToLower(strings.TrimSpace(pr.ProviderType)) {
		case "provider", "model-provider":
			k = platformsettings.DependencyKindProvider
		case "runtime", "runtime-host":
			k = platformsettings.DependencyKindRuntime
		case "integration":
			k = platformsettings.DependencyKindIntegration
		}
		add(pr.ProviderID, k)
	}
	for _, dep := range tool.Dependencies {
		if dep.IsOptional {
			continue
		}
		switch strings.ToLower(strings.TrimSpace(dep.Kind)) {
		case "provider", "model-provider":
			add(dep.RefID, platformsettings.DependencyKindProvider)
		case "runtime", "runtime-host":
			add(dep.RefID, platformsettings.DependencyKindRuntime)
		case "integration":
			add(dep.RefID, platformsettings.DependencyKindIntegration)
		}
	}
	return out, kinds
}
