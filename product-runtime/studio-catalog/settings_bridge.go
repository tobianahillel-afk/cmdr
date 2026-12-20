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

// VerifySecretReference verifies existence, caller authorization, revocation/expiry,
// secret type, required scope, and tenant/environment isolation against Platform Settings.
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
	consumerCtx := ctx
	if _, ok := platformsettings.AuthenticatedConsumerFromContext(ctx); !ok {
		cc := platformsettings.AuthenticatedConsumerContext{
			PrincipalID:                    req.CallerPrincipalID,
			TenantID:                       req.CallerTenantID,
			EnvironmentID:                  req.CallerEnvironmentID,
			AuthorizedTenants:              cloneStringsPreserveEmpty(req.CallerAuthorizedTenants),
			AuthorizedEnvironments:         cloneStringsPreserveEmpty(req.CallerAuthorizedEnvironments),
			ExplicitAuthorizedTenants:      req.ExplicitAuthorizedTenants || req.CallerAuthorizedTenants != nil,
			ExplicitAuthorizedEnvironments: req.ExplicitAuthorizedEnvironments || req.CallerAuthorizedEnvironments != nil,
			ConsumerProduct:                studioConsumerProduct,
			Action:                         "validate-binding",
		}
		consumerCtx = platformsettings.WithAuthenticatedConsumerContext(ctx, cc)
	}
	res, err := a.service.ResolveSecretReferenceForConsumer(consumerCtx, platformsettings.ConsumerSecretCheckRequest{
		RefID:                        req.RefID,
		TenantID:                     req.TenantID,
		EnvironmentID:                req.EnvironmentID,
		CallerPrincipalID:            req.CallerPrincipalID,
		CallerTenantID:               req.CallerTenantID,
		CallerEnvironmentID:          req.CallerEnvironmentID,
		CallerAuthorizedEnvironments: cloneStringsPreserveEmpty(req.CallerAuthorizedEnvironments),
		ConsumerProduct:              studioConsumerProduct,
		Action:                       "validate-binding",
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
	tool, err := a.tools.Get(ctx, reqTenant, req.ToolID)
	if err != nil || tool == nil {
		return RuntimeHealthVerificationResult{
			Authorized: false,
			Reason:     fmt.Sprintf("tool %q not found in canonical ToolStore", req.ToolID),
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
		switch strings.ToLower(strings.TrimSpace(dep.Kind)) {
		case "provider":
			add(dep.RefID, platformsettings.DependencyKindProvider)
		case "runtime":
			add(dep.RefID, platformsettings.DependencyKindRuntime)
		case "integration":
			add(dep.RefID, platformsettings.DependencyKindIntegration)
		}
	}
	return out, kinds
}
