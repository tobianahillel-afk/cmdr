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
	res, err := a.service.ResolveSecretReferenceForConsumer(ctx, platformsettings.ConsumerSecretCheckRequest{
		RefID:               req.RefID,
		TenantID:            req.TenantID,
		EnvironmentID:       req.EnvironmentID,
		CallerPrincipalID:   req.CallerPrincipalID,
		CallerTenantID:      req.CallerTenantID,
		CallerEnvironmentID: req.CallerEnvironmentID,
		ConsumerProduct:     studioConsumerProduct,
		ExpectedSecretType:  req.SecretType,
		RequiredScope:       req.RequiredScope,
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

func mapStudioHealthToSettingsState(status RuntimeAvailabilityStatus) platformsettings.DependencyHealthState {
	switch strings.ToLower(strings.TrimSpace(status.HealthStatus)) {
	case "available":
		return platformsettings.DependencyStateAvailable
	case "degraded", "partial":
		return platformsettings.DependencyStateDegraded
	case "stale":
		return platformsettings.DependencyStateStale
	case "unavailable":
		return platformsettings.DependencyStateUnavailable
	default:
		if status.IsAvailable {
			return platformsettings.DependencyStateAvailable
		}
		return platformsettings.DependencyStateUnavailable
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
	tool, err := a.tools.Get(ctx, req.TenantID, req.ToolID)
	if err != nil || tool == nil {
		return RuntimeHealthVerificationResult{
			Authorized: false,
			Reason:     fmt.Sprintf("tool %q not found in canonical ToolStore", req.ToolID),
		}, nil
	}
	refIDs := collectToolSettingsDependencyRefs(tool)
	if len(refIDs) == 0 {
		return RuntimeHealthVerificationResult{
			Authorized: false,
			Reason:     "tool declares no bound Platform Settings provider, runtime, or integration references",
		}, nil
	}
	targetEnv := strings.TrimSpace(req.EnvironmentID)
	toolEnv := strings.TrimSpace(tool.EnvironmentID)
	if toolEnv != "" && targetEnv != "" && toolEnv != targetEnv {
		return RuntimeHealthVerificationResult{
			Authorized: false,
			Reason:     "reported runtime health environment does not match canonical tool environment",
		}, nil
	}
	if targetEnv == "" {
		targetEnv = toolEnv
	}
	res, err := a.dependencies.VerifyRuntimeHealthEvidence(ctx, platformsettings.RuntimeHealthCheckRequest{
		TenantID:         req.TenantID,
		EnvironmentID:    targetEnv,
		DependencyRefIDs: refIDs,
		ConsumerProduct:  studioConsumerProduct,
		RequestedState:   mapStudioHealthToSettingsState(req.Status),
		EvidenceRef:      strings.TrimSpace(req.Status.EvidenceRef),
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

func collectToolSettingsDependencyRefs(tool *ToolDefinition) []string {
	seen := make(map[string]bool)
	out := make([]string, 0)
	add := func(id string) {
		trimmed := strings.TrimSpace(id)
		if trimmed != "" && !seen[trimmed] {
			seen[trimmed] = true
			out = append(out, trimmed)
		}
	}
	for _, pr := range tool.ProviderRefs {
		add(pr.ProviderID)
	}
	for _, dep := range tool.Dependencies {
		switch strings.ToLower(strings.TrimSpace(dep.Kind)) {
		case "provider", "runtime", "integration":
			add(dep.RefID)
		}
	}
	return out
}
