package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

const (
	runtimeSecurityPolicyPath   = "engineering/security/runtime-security-policy.json"
	runtimeSecurityEvidencePath = "engineering/testing/runtime-security-evidence.json"
)

type RuntimeSecurityScope struct {
	BoundaryID               string   `json:"boundary_id"`
	Owner                    string   `json:"owner"`
	SecurityCriticalPaths    []string `json:"security_critical_paths"`
	AuthorizationRequired    bool     `json:"authorization_required"`
	AuthorizationRationale   string   `json:"authorization_rationale"`
	TenantIsolationRequired  bool     `json:"tenant_isolation_required"`
	TenantIsolationRationale string   `json:"tenant_isolation_rationale"`
}

type RuntimeSecurityPolicy struct {
	SchemaVersion                        int                    `json:"schema_version"`
	DefaultPolicy                        string                 `json:"default_policy"`
	GlobalCoverageFloorPercent           float64                `json:"global_coverage_floor_percent"`
	ChangedSecurityCriticalCoverageFloor float64                `json:"changed_security_critical_coverage_floor_percent"`
	AuthorizationGateID                  string                 `json:"authorization_gate_id"`
	TenantIsolationGateID                string                 `json:"tenant_isolation_gate_id"`
	Scopes                               []RuntimeSecurityScope `json:"scopes"`
}

type RuntimeSecurityEvidenceScope struct {
	BoundaryID                     string   `json:"boundary_id"`
	ImplementationState            string   `json:"implementation_state"`
	ChangedSecurityCritical        bool     `json:"changed_security_critical"`
	ChangedSecurityCriticalPercent *float64 `json:"changed_security_critical_coverage_percent"`
	AuthorizationNegativePassed    *bool    `json:"authorization_negative_passed"`
	TenantIsolationNegativePassed  *bool    `json:"tenant_isolation_negative_passed"`
}

type RuntimeSecurityEvidence struct {
	SchemaVersion         int                            `json:"schema_version"`
	Status                string                         `json:"status"`
	Reason                string                         `json:"reason"`
	SourceCommit          string                         `json:"source_commit"`
	WatchedTreeDigest     string                         `json:"watched_tree_digest,omitempty"`
	GlobalCoveragePercent *float64                       `json:"global_coverage_percent"`
	Scopes                []RuntimeSecurityEvidenceScope `json:"scopes"`
}

type SecurityTestAuditSummary struct {
	RuntimeBoundaries             int      `json:"runtime_boundaries"`
	RegisteredScopes              int      `json:"registered_scopes"`
	PreimplementationScopes       int      `json:"preimplementation_scopes"`
	ImplementedScopes             int      `json:"implemented_scopes"`
	AuthorizationRequired         int      `json:"authorization_required"`
	TenantIsolationRequired       int      `json:"tenant_isolation_required"`
	ChangedSecurityCriticalScopes int      `json:"changed_security_critical_scopes"`
	CoverageStatus                string   `json:"coverage_status"`
	GlobalCoveragePercent         *float64 `json:"global_coverage_percent,omitempty"`
	GlobalCoverageFloorPercent    float64  `json:"global_coverage_floor_percent"`
	ChangedCoverageFloorPercent   float64  `json:"changed_security_critical_coverage_floor_percent"`
	NotApplicableReason           string   `json:"not_applicable_reason,omitempty"`
}

const (
	pilotSecurityRuntimeRoot                     = "product-runtime/context-envelope"
	pilotSecurityModuleIdentity                  = "github.com/tobianahillel-afk/cmdr/product-runtime/context-envelope"
	pilotAuthorizationTestRegexp                 = "^TestProjectMatchesPredeclaredContractFixtures$/^permission-denied-masks-protected-refs$"
	pilotTenantTestRegexp                        = "^TestProjectMatchesPredeclaredContractFixtures$/(^tenant-change-clears-inherited-environment$|^environment-tenant-mismatch-is-cleared$)"
	eventSearchSecurityRuntimeRoot               = "product-runtime/event-search"
	eventSearchSecurityModuleIdentity            = "github.com/tobianahillel-afk/cmdr/product-runtime/event-search"
	eventSearchAuthorizationTestRegexp           = "^TestValidateContractFixtures$/^permission-denied-masks-protected-data$"
	eventSearchTenantTestRegexp                  = "^TestValidateContractFixtures$/(^missing-tenant-is-rejected$|^wildcard-tenant-is-rejected$|^cross-tenant-is-rejected$)"
	eventInspectionSecurityRuntimeRoot           = "product-runtime/event-inspection"
	eventInspectionSecurityModuleIdentity        = "github.com/tobianahillel-afk/cmdr/product-runtime/event-inspection"
	eventInspectionAuthorizationTestRegexp       = "^TestProjectMatchesPredeclaredContractFixtures$/^permission-denied-masks-projection$"
	eventInspectionTenantTestRegexp              = "^TestProjectMatchesPredeclaredContractFixtures$/(^missing-tenant-is-rejected$|^wildcard-tenant-is-rejected$|^cross-tenant-is-rejected$|^event-tenant-mismatch-is-rejected$)"
	huntManagementSecurityRuntimeRoot            = "product-runtime/hunt-management"
	huntManagementSecurityModuleIdentity         = "github.com/tobianahillel-afk/cmdr/product-runtime/hunt-management"
	huntManagementAuthorizationTestRegexp        = "^TestProjectMatchesPredeclaredContractFixtures$/^denied-reference-is-rejected$"
	huntManagementTenantTestRegexp               = "^TestProjectMatchesPredeclaredContractFixtures$/(^missing-tenant-is-rejected$|^wildcard-tenant-is-rejected$|^cross-tenant-workspace-is-rejected$|^cross-tenant-reference-is-rejected$)"
	savedQueryAssetsSecurityRuntimeRoot          = "product-runtime/saved-query-assets"
	savedQueryAssetsSecurityModuleIdentity       = "github.com/tobianahillel-afk/cmdr/product-runtime/saved-query-assets"
	savedQueryAssetsAuthorizationTestRegexp      = "^TestProjectMatchesPredeclaredContractFixtures$/(^asset-access-denied-is-rejected$|^query-access-denied-is-rejected$)"
	savedQueryAssetsTenantTestRegexp             = "^TestProjectMatchesPredeclaredContractFixtures$/(^missing-tenant-is-rejected$|^wildcard-tenant-is-rejected$|^cross-tenant-asset-is-rejected$|^cross-tenant-query-is-rejected$|^cross-tenant-source-is-rejected$)"
	commandWorkQueueSecurityRuntimeRoot          = "product-runtime/work-queue"
	commandWorkQueueSecurityModuleIdentity       = "github.com/tobianahillel-afk/cmdr/product-runtime/work-queue"
	commandWorkQueueAuthorizationTestRegexp      = "^(TestSingleCommandRouteRendersCanonicalSixViewsWithIndependentOwnerACL|TestCommandHTTPRejectsMissingHostAuthRevocationAndOwnerFailure)$"
	commandWorkQueueTenantTestRegexp             = "^(TestCommandRouteNeverTrustsClientScopeOrUnrecognizedView|TestCommandAdversarialGuardsMSSPPolicyRevocationAndCorruptSnapshots)$"
	caseQueueSecurityRuntimeRoot                 = "product-runtime/case-queue"
	caseQueueSecurityModuleIdentity              = "github.com/tobianahillel-afk/cmdr/product-runtime/case-queue"
	caseQueueAuthorizationTestRegexp             = "^TestProjectMatchesPredeclaredContractFixtures$/^permission-filtered-case-is-hidden$"
	caseQueueTenantTestRegexp                    = "^TestProjectMatchesPredeclaredContractFixtures$/(^missing-tenant-is-rejected$|^wildcard-tenant-is-rejected$|^cross-tenant-case-is-rejected$|^cross-tenant-incident-is-rejected$|^cross-tenant-finding-is-rejected$|^cross-tenant-saved-view-is-rejected$)"
	investigationTimelineSecurityRuntimeRoot     = "product-runtime/investigation-timeline"
	investigationTimelineSecurityModuleIdentity  = "github.com/tobianahillel-afk/cmdr/product-runtime/investigation-timeline"
	investigationTimelineAuthorizationTestRegexp = "^TestProjectMatchesContractFixtures$/(^case-denied$|^timeline-denied$|^unknown-case-access-denied$|^hidden-source-masked$)"
	investigationTimelineTenantTestRegexp        = "^TestProjectMatchesContractFixtures$/(^no-tenant-denied$|^wildcard-tenant-denied$|^no-environment-denied$|^cross-tenant-entry-masked$)"
	eventSearchFrontendSecurityRuntimeRoot       = "product-runtime/event-search-frontend"
	eventSearchFrontendAuthorizationTestRegexp   = "^(authorization-state-cannot-be-deeplinked|permission-denied-reveals-no-protected-content|permission-denied-outcome-clears-results-and-exposes-no-protected-projection)$"
	eventSearchFrontendTenantTestRegexp          = "^(tenant-mismatch-is-rejected|tenant-wildcard-is-rejected|transport-tenant-mismatch-fails-closed)$"
)

const eventInspectionHostSecurityRuntimeRoot = "product-runtime/event-inspection-host"
const eventInspectionHostSecurityModuleIdentity = "github.com/tobianahillel-afk/cmdr/product-runtime/event-inspection-host"
const eventInspectionHostAuthorizationTestRegexp = "^(TestDeniedSearchNeverCallsTelemetryAndDenialsAreGeneric|TestHTTPPivotRequiresDistinctHostActionGrant)$"
const eventInspectionHostTenantTestRegexp = "^(TestSessionScopeIsNeverTakenFromClient|TestAUDIT_H_StrictEnvironmentAndWildcardHardening)$"

var canonicalSecurityGuarantees = []string{
	"authentication",
	"authorization",
	"tenant_isolation",
	"environment_isolation",
	"revocation",
	"redaction",
	"integrity",
	"concurrency",
	"persistence",
}

type SecurityGuaranteeRequirement struct {
	Guarantee     string
	Required      bool
	NotApplicable string
	RequiredTests []string
}

type runtimeSecurityAdapter struct {
	BoundaryID             string
	RuntimeRoot            string
	RuntimeKind            string
	ModuleIdentity         string
	TestFiles              []string
	CoverageIncludes       []string
	AuthorizationTestRegex string
	TenantTestRegex        string
	SecurityGuarantees     []SecurityGuaranteeRequirement
}

func runtimeSecurityAdapters() map[string]runtimeSecurityAdapter {
	return map[string]runtimeSecurityAdapter{
		pilotRuntimeBoundaryID: {
			BoundaryID: pilotRuntimeBoundaryID, RuntimeRoot: pilotSecurityRuntimeRoot, RuntimeKind: "go",
			ModuleIdentity:         pilotSecurityModuleIdentity,
			AuthorizationTestRegex: pilotAuthorizationTestRegexp,
			TenantTestRegex:        pilotTenantTestRegexp,
			SecurityGuarantees: []SecurityGuaranteeRequirement{
				{Guarantee: "authentication", Required: false, NotApplicable: "pure in-process envelope projector; session authentication owned by HTTP hosts"},
				{Guarantee: "authorization", Required: true, RequiredTests: []string{"TestProjectMatchesPredeclaredContractFixtures/permission-denied-masks-protected-refs", "TestProjectUnknownAuthorizationFailsClosed"}},
				{Guarantee: "tenant_isolation", Required: true, RequiredTests: []string{"TestProjectMatchesPredeclaredContractFixtures/tenant-change-clears-inherited-environment", "TestProjectRejectsInvalidTenantReferences"}},
				{Guarantee: "environment_isolation", Required: true, RequiredTests: []string{"TestProjectMatchesPredeclaredContractFixtures/environment-tenant-mismatch-is-cleared"}},
				{Guarantee: "revocation", Required: false, NotApplicable: "stateless projector; live revocation enforced by host ReturnRouteAuthorizer implementations"},
				{Guarantee: "redaction", Required: true, RequiredTests: []string{"TestProjectMatchesPredeclaredContractFixtures/permission-denied-masks-protected-refs", "TestAUDIT_L_ReturnContextHardening"}},
				{Guarantee: "integrity", Required: true, RequiredTests: []string{"TestProjectRejectsUnsafeReturnOrigins"}},
				{Guarantee: "concurrency", Required: false, NotApplicable: "pure stateless value projection with zero shared mutable state"},
				{Guarantee: "persistence", Required: false, NotApplicable: "pure stateless context envelope projector with no durable store"},
			},
		},
		eventSearchRuntimeBoundaryID: {
			BoundaryID: eventSearchRuntimeBoundaryID, RuntimeRoot: eventSearchSecurityRuntimeRoot, RuntimeKind: "go",
			ModuleIdentity:         eventSearchSecurityModuleIdentity,
			AuthorizationTestRegex: eventSearchAuthorizationTestRegexp,
			TenantTestRegex:        eventSearchTenantTestRegexp,
			SecurityGuarantees: []SecurityGuaranteeRequirement{
				{Guarantee: "authentication", Required: false, NotApplicable: "domain search engine receives pre-authenticated actor scope from HTTP/CLI hosts"},
				{Guarantee: "authorization", Required: true, RequiredTests: []string{"TestValidateContractFixtures/permission-denied-masks-protected-data", "TestOrchestratorOperationAuthorizerAndProvenance"}},
				{Guarantee: "tenant_isolation", Required: true, RequiredTests: []string{"TestValidateContractFixtures/missing-tenant-is-rejected", "TestValidateContractFixtures/wildcard-tenant-is-rejected", "TestValidateContractFixtures/cross-tenant-is-rejected", "TestSearchJobRejectsCrossTenantBackendResultWithoutLeakingReferences"}},
				{Guarantee: "environment_isolation", Required: true, RequiredTests: []string{"TestValidateHardeningEnvironmentAndQueryStructure", "TestAUDIT_H_CreateAuthorizedAndStrictBackendEnvironment"}},
				{Guarantee: "revocation", Required: true, RequiredTests: []string{"TestAUDIT_I_L2Round1AdversarialRegressions"}},
				{Guarantee: "redaction", Required: true, RequiredTests: []string{"TestSearchJobBackendErrorFailsWithoutPersistingErrorText"}},
				{Guarantee: "integrity", Required: true, RequiredTests: []string{"TestSearchJobTerminalStateCannotRestartInPlace", "TestValidateBackendResultRejectsMalformedEvidence"}},
				{Guarantee: "concurrency", Required: true, RequiredTests: []string{"TestAUDIT_I_CoordinatorMandatoryLifecycleAndConcurrency"}},
				{Guarantee: "persistence", Required: true, RequiredTests: []string{"TestPhase3EventSearchEnginePersistenceAndCaseLink", "TestAUDIT_I_StoreAndCoordinatorEdgeCases"}},
			},
		},
		eventInspectionRuntimeBoundaryID: {
			BoundaryID: eventInspectionRuntimeBoundaryID, RuntimeRoot: eventInspectionSecurityRuntimeRoot, RuntimeKind: "go",
			ModuleIdentity:         eventInspectionSecurityModuleIdentity,
			AuthorizationTestRegex: eventInspectionAuthorizationTestRegexp,
			TenantTestRegex:        eventInspectionTenantTestRegexp,
			SecurityGuarantees: []SecurityGuaranteeRequirement{
				{Guarantee: "authentication", Required: false, NotApplicable: "stateless domain inspector; authentication verified by event-inspection-http-host-runtime"},
				{Guarantee: "authorization", Required: true, RequiredTests: []string{"TestProjectMatchesPredeclaredContractFixtures/permission-denied-masks-projection", "TestPhase3EventInspectionActionsAndOpen013Open014"}},
				{Guarantee: "tenant_isolation", Required: true, RequiredTests: []string{"TestProjectMatchesPredeclaredContractFixtures/missing-tenant-is-rejected", "TestProjectMatchesPredeclaredContractFixtures/wildcard-tenant-is-rejected", "TestProjectMatchesPredeclaredContractFixtures/cross-tenant-is-rejected", "TestProjectMatchesPredeclaredContractFixtures/event-tenant-mismatch-is-rejected"}},
				{Guarantee: "environment_isolation", Required: true, RequiredTests: []string{"TestProjectHardeningEnvironmentAndTimestamps"}},
				{Guarantee: "revocation", Required: false, NotApplicable: "stateless domain projection; live revocation verified by event-inspection-http-host-runtime"},
				{Guarantee: "redaction", Required: true, RequiredTests: []string{"TestRawDeniedNeverLeaksOrSynthesizesRawContent", "TestPreparePivotRejectsRestrictedValueBeforeLookup"}},
				{Guarantee: "integrity", Required: true, RequiredTests: []string{"TestProjectionDeepCopiesCallerOwnedData", "TestPreparePivotRequiresValueFromVisibleProjection"}},
				{Guarantee: "concurrency", Required: false, NotApplicable: "pure stateless projection/pivot functions with deep-copied outputs"},
				{Guarantee: "persistence", Required: false, NotApplicable: "pure stateless inspection and pivot builder with no durable store"},
			},
		},
		"event-inspection-http-host-runtime": {
			BoundaryID: "event-inspection-http-host-runtime", RuntimeRoot: eventInspectionHostSecurityRuntimeRoot, RuntimeKind: "go",
			ModuleIdentity:         eventInspectionHostSecurityModuleIdentity,
			AuthorizationTestRegex: eventInspectionHostAuthorizationTestRegexp,
			TenantTestRegex:        eventInspectionHostTenantTestRegexp,
			SecurityGuarantees: []SecurityGuaranteeRequirement{
				{Guarantee: "authentication", Required: true, RequiredTests: []string{"TestVerifiedSessionResolverFailClosedExpiryAndRevocation"}},
				{Guarantee: "authorization", Required: true, RequiredTests: []string{"TestDeniedSearchNeverCallsTelemetryAndDenialsAreGeneric", "TestHTTPPivotRequiresDistinctHostActionGrant"}},
				{Guarantee: "tenant_isolation", Required: true, RequiredTests: []string{"TestSessionScopeIsNeverTakenFromClient", "TestHTTPPivotMalformedAndCrossScopeRequestsFailWithoutOwnerOrSensitiveBytes"}},
				{Guarantee: "environment_isolation", Required: true, RequiredTests: []string{"TestAUDIT_H_StrictEnvironmentAndWildcardHardening"}},
				{Guarantee: "revocation", Required: true, RequiredTests: []string{"TestMalformedAndRevokedSourceNeverPublishesPreviousData", "TestHTTPPivotDraftIndependentlyReauthorizesSelectedSearchAndEvent"}},
				{Guarantee: "redaction", Required: true, RequiredTests: []string{"TestInvalidProviderFieldsAndPayloadCannotEscapeInError", "TestHTTPPivotNeverCopiesDeniedRawDerivedOrForgedScope"}},
				{Guarantee: "integrity", Required: true, RequiredTests: []string{"TestUnknownUnboundedAndNonPostRequestsAreRejectedPreAuth", "TestDAST_EventInspectionHost"}},
				{Guarantee: "concurrency", Required: true, RequiredTests: []string{"TestHTTPPivotCancellationAndOwnerFailureNeverReturnDraft"}},
				{Guarantee: "persistence", Required: false, NotApplicable: "HTTP host delegates durable storage to event-search and case-queue owners"},
			},
		},
		huntManagementRuntimeBoundaryID: {
			BoundaryID: huntManagementRuntimeBoundaryID, RuntimeRoot: huntManagementSecurityRuntimeRoot, RuntimeKind: "go",
			ModuleIdentity:         huntManagementSecurityModuleIdentity,
			AuthorizationTestRegex: huntManagementAuthorizationTestRegexp,
			TenantTestRegex:        huntManagementTenantTestRegexp,
			SecurityGuarantees: []SecurityGuaranteeRequirement{
				{Guarantee: "authentication", Required: false, NotApplicable: "domain hunt service receives authenticated actor scope from workspace host"},
				{Guarantee: "authorization", Required: true, RequiredTests: []string{"TestProjectMatchesPredeclaredContractFixtures/denied-reference-is-rejected", "TestAUDIT_J_HuntScopeAndOwnerResolution"}},
				{Guarantee: "tenant_isolation", Required: true, RequiredTests: []string{"TestProjectMatchesPredeclaredContractFixtures/missing-tenant-is-rejected", "TestProjectMatchesPredeclaredContractFixtures/wildcard-tenant-is-rejected", "TestProjectMatchesPredeclaredContractFixtures/cross-tenant-workspace-is-rejected", "TestProjectMatchesPredeclaredContractFixtures/cross-tenant-reference-is-rejected"}},
				{Guarantee: "environment_isolation", Required: true, RequiredTests: []string{"TestPhase3HuntManagementNegativeAndStoreCoverage"}},
				{Guarantee: "revocation", Required: false, NotApplicable: "delegates live source/query revocation to injected workspace resolvers tested in case-search-workbench-runtime"},
				{Guarantee: "redaction", Required: true, RequiredTests: []string{"TestProjectionDoesNotSynthesizeOptionalCorrelationOrProvenance"}},
				{Guarantee: "integrity", Required: true, RequiredTests: []string{"TestProjectionDeepCopiesCallerOwnedWorkspace", "TestProjectionPreservesCanonicalOwnershipVersionAndProvenance"}},
				{Guarantee: "concurrency", Required: false, NotApplicable: "single-store mutex-guarded service; multi-instance concurrency hardening tracked in Lot 3"},
				{Guarantee: "persistence", Required: true, RequiredTests: []string{"TestPhase3HuntLifecycleSearchInconclusiveAndSelectivePromotion"}},
			},
		},
		savedQueryAssetsRuntimeBoundaryID: {
			BoundaryID: savedQueryAssetsRuntimeBoundaryID, RuntimeRoot: savedQueryAssetsSecurityRuntimeRoot, RuntimeKind: "go",
			ModuleIdentity:         savedQueryAssetsSecurityModuleIdentity,
			AuthorizationTestRegex: savedQueryAssetsAuthorizationTestRegexp,
			TenantTestRegex:        savedQueryAssetsTenantTestRegexp,
			SecurityGuarantees: []SecurityGuaranteeRequirement{
				{Guarantee: "authentication", Required: false, NotApplicable: "domain saved query service receives authenticated actor scope from workspace host"},
				{Guarantee: "authorization", Required: true, RequiredTests: []string{"TestProjectMatchesPredeclaredContractFixtures/asset-access-denied-is-rejected", "TestProjectMatchesPredeclaredContractFixtures/query-access-denied-is-rejected"}},
				{Guarantee: "tenant_isolation", Required: true, RequiredTests: []string{"TestProjectMatchesPredeclaredContractFixtures/missing-tenant-is-rejected", "TestProjectMatchesPredeclaredContractFixtures/wildcard-tenant-is-rejected", "TestProjectMatchesPredeclaredContractFixtures/cross-tenant-asset-is-rejected", "TestProjectMatchesPredeclaredContractFixtures/cross-tenant-query-is-rejected", "TestProjectMatchesPredeclaredContractFixtures/cross-tenant-source-is-rejected"}},
				{Guarantee: "environment_isolation", Required: true, RequiredTests: []string{"TestAUDIT_J_SavedQueryAssetsScopeAndOwnerResolution"}},
				{Guarantee: "revocation", Required: false, NotApplicable: "delegates live execution revocation to event-search and workspace operation authorizer"},
				{Guarantee: "redaction", Required: true, RequiredTests: []string{"TestProjectionDoesNotSynthesizeOptionalMetadata"}},
				{Guarantee: "integrity", Required: true, RequiredTests: []string{"TestBuildExecutionHandoffDeepCopiesProjectionAndParameterValues", "TestBuildExecutionHandoffRejectsIneligibleProjection"}},
				{Guarantee: "concurrency", Required: false, NotApplicable: "single-store mutex-guarded service; multi-instance concurrency hardening tracked in Lot 3"},
				{Guarantee: "persistence", Required: true, RequiredTests: []string{"TestPhase3SavedQueryAssetsLifecycleVersioningAndEventSearchExecution", "TestPhase3SavedQueryAssetsNegativeAndStoreCoverage"}},
			},
		},
		"command-work-queue-runtime": {
			BoundaryID: "command-work-queue-runtime", RuntimeRoot: commandWorkQueueSecurityRuntimeRoot, RuntimeKind: "go",
			ModuleIdentity:         commandWorkQueueSecurityModuleIdentity,
			AuthorizationTestRegex: commandWorkQueueAuthorizationTestRegexp,
			TenantTestRegex:        commandWorkQueueTenantTestRegexp,
			SecurityGuarantees: []SecurityGuaranteeRequirement{
				{Guarantee: "authentication", Required: true, RequiredTests: []string{"TestIncidentDetailRejectsNonHTMLMethodAndUnavailableSession"}},
				{Guarantee: "authorization", Required: true, RequiredTests: []string{"TestSingleCommandRouteRendersCanonicalSixViewsWithIndependentOwnerACL", "TestCommandHTTPRejectsMissingHostAuthRevocationAndOwnerFailure"}},
				{Guarantee: "tenant_isolation", Required: true, RequiredTests: []string{"TestCommandRouteNeverTrustsClientScopeOrUnrecognizedView", "TestCommandAdversarialGuardsMSSPPolicyRevocationAndCorruptSnapshots"}},
				{Guarantee: "environment_isolation", Required: true, RequiredTests: []string{"TestCommandOwnerPortsTaskPathsAndExhaustiveNegatives"}},
				{Guarantee: "revocation", Required: true, RequiredTests: []string{"TestMyWorkOperationalRelationsPreserveExistingRouteAndRevocation"}},
				{Guarantee: "redaction", Required: true, RequiredTests: []string{"TestFactorSourceDenialAndProviderErrorNeverRevealPartialSelectedRow", "TestCanonicalOwnershipViewEscapesUntrustedRegistryText"}},
				{Guarantee: "integrity", Required: true, RequiredTests: []string{"TestDAST_CommandWorkQueue", "TestCommandL2Round1All12FindingsRegressions"}},
				{Guarantee: "concurrency", Required: true, RequiredTests: []string{"TestCommandConcurrentRaceHardening"}},
				{Guarantee: "persistence", Required: true, RequiredTests: []string{"TestCommandCapabilitiesFullLifecycleAndPersistence", "TestCommandNegativeMatrixAndPersistenceRollback"}},
			},
		},
		caseQueueRuntimeBoundaryID: {
			BoundaryID: caseQueueRuntimeBoundaryID, RuntimeRoot: caseQueueSecurityRuntimeRoot, RuntimeKind: "go",
			ModuleIdentity:         caseQueueSecurityModuleIdentity,
			AuthorizationTestRegex: caseQueueAuthorizationTestRegexp,
			TenantTestRegex:        caseQueueTenantTestRegexp,
			SecurityGuarantees: []SecurityGuaranteeRequirement{
				{Guarantee: "authentication", Required: false, NotApplicable: "domain case queue and investigation store receives authenticated actor scope from hosts"},
				{Guarantee: "authorization", Required: true, RequiredTests: []string{"TestProjectMatchesPredeclaredContractFixtures/permission-filtered-case-is-hidden", "TestHypothesesEntitiesArtifactsEvidenceFindingsAndSoD"}},
				{Guarantee: "tenant_isolation", Required: true, RequiredTests: []string{"TestProjectMatchesPredeclaredContractFixtures/missing-tenant-is-rejected", "TestProjectMatchesPredeclaredContractFixtures/wildcard-tenant-is-rejected", "TestProjectMatchesPredeclaredContractFixtures/cross-tenant-case-is-rejected", "TestProjectMatchesPredeclaredContractFixtures/cross-tenant-incident-is-rejected", "TestProjectMatchesPredeclaredContractFixtures/cross-tenant-finding-is-rejected", "TestProjectMatchesPredeclaredContractFixtures/cross-tenant-saved-view-is-rejected"}},
				{Guarantee: "environment_isolation", Required: true, RequiredTests: []string{"TestAUDIT_J_CaseQueueScopeAndOwnerResolution"}},
				{Guarantee: "revocation", Required: true, RequiredTests: []string{"TestCaseWorkspaceRestoreRevalidatesAuthorityAndVersion"}},
				{Guarantee: "redaction", Required: true, RequiredTests: []string{"TestApplySavedViewFallsBackWithoutLeakingDeniedConfiguration"}},
				{Guarantee: "integrity", Required: true, RequiredTests: []string{"TestCaseWorkspaceRestoreRejectsMalformedOrForgedTokens", "TestL2Round1SnapshotIntegrityAndLinkKinds"}},
				{Guarantee: "concurrency", Required: true, RequiredTests: []string{"TestL2Round1AdversarialRegressionsP1P2"}},
				{Guarantee: "persistence", Required: true, RequiredTests: []string{"TestInvestigateCaseLifecycleSavedViewsResolverAndPersistence", "TestEvidenceFindingInvariantsAndPersistenceRollback"}},
			},
		},
		"command-investigate-host-runtime": {
			BoundaryID:             "command-investigate-host-runtime",
			RuntimeRoot:            "product-runtime/command-investigate-host",
			RuntimeKind:            "go",
			ModuleIdentity:         "github.com/tobianahillel-afk/cmdr/product-runtime/command-investigate-host",
			AuthorizationTestRegex: "^(TestRealSameOriginCommandToInvestigateNavigationIndependentlyReauthorizes|TestSameOriginHostRoutesFailClosedWithoutGrantingOrRedirecting)$",
			TenantTestRegex:        "^(TestCommandInvestigateContextPreservationAndReturnScrubbing|TestCertifiedCommandJourneys1And2EndToEndWithAdversarialGuards)$",
			SecurityGuarantees: []SecurityGuaranteeRequirement{
				{Guarantee: "authentication", Required: true, RequiredTests: []string{"TestWorkspaceSessionResolverFailClosedExpiryAndRevocation"}},
				{Guarantee: "authorization", Required: true, RequiredTests: []string{"TestRealSameOriginCommandToInvestigateNavigationIndependentlyReauthorizes", "TestSameOriginHostRoutesFailClosedWithoutGrantingOrRedirecting"}},
				{Guarantee: "tenant_isolation", Required: true, RequiredTests: []string{"TestCommandInvestigateContextPreservationAndReturnScrubbing"}},
				{Guarantee: "environment_isolation", Required: true, RequiredTests: []string{"TestCertifiedCommandJourneys1And2EndToEndWithAdversarialGuards"}},
				{Guarantee: "revocation", Required: true, RequiredTests: []string{"TestWorkspaceSessionResolverFailClosedExpiryAndRevocation", "TestCommandInvestigateContextPreservationAndReturnScrubbing"}},
				{Guarantee: "redaction", Required: true, RequiredTests: []string{"TestCommandCaseNavigationRendersOnlyAuthorizedTimelineCorrectionState"}},
				{Guarantee: "integrity", Required: true, RequiredTests: []string{"TestDAST_CommandInvestigateHost", "TestHostRejectsNilOrUnroutableRequestWithoutInvokingOwners"}},
				{Guarantee: "concurrency", Required: false, NotApplicable: "composition host delegates concurrent store access to work-queue and case-queue"},
				{Guarantee: "persistence", Required: true, RequiredTests: []string{"TestCommandLinkedCaseOpensActualOwnerAuthorizedHTMLTimeline"}},
			},
		},
		"investigation-timeline-runtime": {
			BoundaryID: "investigation-timeline-runtime", RuntimeRoot: investigationTimelineSecurityRuntimeRoot, RuntimeKind: "go",
			ModuleIdentity:         investigationTimelineSecurityModuleIdentity,
			AuthorizationTestRegex: investigationTimelineAuthorizationTestRegexp,
			TenantTestRegex:        investigationTimelineTenantTestRegexp,
			SecurityGuarantees: []SecurityGuaranteeRequirement{
				{Guarantee: "authentication", Required: true, RequiredTests: []string{"TestCaseTimelineHTTPRejectsMalformedAuthenticatedSession"}},
				{Guarantee: "authorization", Required: true, RequiredTests: []string{"TestProjectMatchesContractFixtures/case-denied", "TestProjectMatchesContractFixtures/timeline-denied", "TestProjectMatchesContractFixtures/unknown-case-access-denied", "TestProjectMatchesContractFixtures/hidden-source-masked"}},
				{Guarantee: "tenant_isolation", Required: true, RequiredTests: []string{"TestProjectMatchesContractFixtures/no-tenant-denied", "TestProjectMatchesContractFixtures/wildcard-tenant-denied", "TestProjectMatchesContractFixtures/cross-tenant-entry-masked"}},
				{Guarantee: "environment_isolation", Required: true, RequiredTests: []string{"TestProjectMatchesContractFixtures/no-environment-denied"}},
				{Guarantee: "revocation", Required: true, RequiredTests: []string{"TestCaseDiscoveryRevocationDuringEnumerationFailsClosed", "TestCaseSourceNavigationRejectsRevokedDestination"}},
				{Guarantee: "redaction", Required: true, RequiredTests: []string{"TestProjectMasksInaccessibleSupersessionReferences", "TestCaseHTMLTemplateEscapesAllSourceControlledFields"}},
				{Guarantee: "integrity", Required: true, RequiredTests: []string{"TestDAST_InvestigationTimeline", "TestCaseTimelineHTTPRejectsMutationOrBody"}},
				{Guarantee: "concurrency", Required: true, RequiredTests: []string{"TestMemoryOwnerInputImmutabilityAndConcurrentReads"}},
				{Guarantee: "persistence", Required: true, RequiredTests: []string{"TestDurableTimelineMutationsHTTPAndPersistence", "TestDurableTimelineStoreErrorsAndGuards"}},
			},
		},
		"event-search-frontend-runtime": {
			BoundaryID: "event-search-frontend-runtime", RuntimeRoot: eventSearchFrontendSecurityRuntimeRoot, RuntimeKind: "node",
			TestFiles:              []string{"state.test.mjs", "shell.test.mjs", "results.test.mjs", "integration.test.mjs", "inspection.test.mjs", "inspection-http.test.mjs", "e2e.test.mjs", "lot5-remediation.test.mjs", "lot7-ux-and-actions.test.mjs", "a01-a04-a06-remediation.test.mjs"},
			CoverageIncludes:       []string{"state.mjs", "shell.mjs", "results.mjs", "integration.mjs", "inspection.mjs", "inspection-http.mjs", "search-http.mjs"},
			AuthorizationTestRegex: eventSearchFrontendAuthorizationTestRegexp,
			TenantTestRegex:        eventSearchFrontendTenantTestRegexp,
			SecurityGuarantees: []SecurityGuaranteeRequirement{
				{Guarantee: "authentication", Required: false, NotApplicable: "client-side ES modules never hold or verify server credentials; host sessions are server-owned"},
				{Guarantee: "authorization", Required: true, RequiredTests: []string{"authorization-state-cannot-be-deeplinked", "permission-denied-reveals-no-protected-content", "permission-denied-outcome-clears-results-and-exposes-no-protected-projection"}},
				{Guarantee: "tenant_isolation", Required: true, RequiredTests: []string{"tenant-mismatch-is-rejected", "tenant-wildcard-is-rejected", "transport-tenant-mismatch-fails-closed"}},
				{Guarantee: "environment_isolation", Required: true, RequiredTests: []string{"environment-mismatch-is-rejected", "scope-change-scrubs-active-object-and-incompatible-return-path"}},
				{Guarantee: "revocation", Required: true, RequiredTests: []string{"revocation during slow inspection prevents publication and back cannot restore revoked context", "ambiguous host denial cannot republish cached Search results after owner revocation"}},
				{Guarantee: "redaction", Required: true, RequiredTests: []string{"raw denial strips raw-derived content, rejects forged raw and keeps rendered accessible", "e2e-permission-denial-clears-previous-results-and-masks-query"}},
				{Guarantee: "integrity", Required: true, RequiredTests: []string{"browser refuses forged pivot draft provenance and keeps Inspector available", "same-origin transport never sends draft on a client-chosen URL"}},
				{Guarantee: "concurrency", Required: true, RequiredTests: []string{"new-execution-supersedes-stale-response", "e2e-cancellation-prevents-stale-result-publication"}},
				{Guarantee: "persistence", Required: false, NotApplicable: "browser-side stateless view/controller ES modules with zero durable storage"},
			},
		},
		"platform-settings-runtime": {
			BoundaryID:             "platform-settings-runtime",
			RuntimeRoot:            "product-runtime/platform-settings",
			RuntimeKind:            "go",
			ModuleIdentity:         "github.com/tobianahillel-afk/cmdr/product-runtime/platform-settings",
			AuthorizationTestRegex: "^(TestAuthorizationSecretReferenceDeniedAndSoDStepUp|TestDefaultClass2GovernanceGateFailClosedAndRevocation)$",
			TenantTestRegex:        "^(TestTenantIsolationSecretReferenceAndConsumerBoundary|TestAuthorizationAndTenantIsolationDependencyProjection)$",
			SecurityGuarantees: []SecurityGuaranteeRequirement{
				{Guarantee: "authentication", Required: false, NotApplicable: "settings service receives pre-authenticated AuthContext from host middleware"},
				{Guarantee: "authorization", Required: true, RequiredTests: []string{"TestAuthorizationSecretReferenceDeniedAndSoDStepUp", "TestDefaultClass2GovernanceGateFailClosedAndRevocation"}},
				{Guarantee: "tenant_isolation", Required: true, RequiredTests: []string{"TestTenantIsolationSecretReferenceAndConsumerBoundary", "TestAuthorizationAndTenantIsolationDependencyProjection"}},
				{Guarantee: "environment_isolation", Required: true, RequiredTests: []string{"TestContextPreservationServiceAndSettingsReturnRouteAuthorizer"}},
				{Guarantee: "revocation", Required: true, RequiredTests: []string{"TestSecretReferenceLifecycleExternalHandoffAndAudit"}},
				{Guarantee: "redaction", Required: true, RequiredTests: []string{"TestL2Round1SecretReferenceSecurityRegressions"}},
				{Guarantee: "integrity", Required: true, RequiredTests: []string{"TestL2Round1DependencyProjectionSecurityRegressions"}},
				{Guarantee: "concurrency", Required: true, RequiredTests: []string{"TestSecretReferenceConcurrencyRace"}},
				{Guarantee: "persistence", Required: true, RequiredTests: []string{"TestFileSecretReferenceStoreDurabilityAndLimits", "TestFileDependencyProjectionStoreDurabilityAndRace"}},
			},
		},
		"studio-catalog-runtime": {
			BoundaryID:             "studio-catalog-runtime",
			RuntimeRoot:            "product-runtime/studio-catalog",
			RuntimeKind:            "go",
			ModuleIdentity:         "github.com/tobianahillel-afk/cmdr/product-runtime/studio-catalog",
			AuthorizationTestRegex: "^(TestTool_Inspect_PermissionDenied|TestTool_CreateDraft_PermissionDenied|TestChallenger_DefectB_ToolRBACMutations_ReadOnlyRejected|TestREM04_AuditE_RuntimeAvailabilityAuthoritySeparation)$",
			TenantTestRegex:        "^(TestAdversarial_CrossTenant_OpenForeignAsset_ReturnsUniform404|TestToolInput_CrossTenantIsolation_Enforced|TestChallenger_DefectA_TenantIsolationEnforcement)$",
			SecurityGuarantees: []SecurityGuaranteeRequirement{
				{Guarantee: "authentication", Required: false, NotApplicable: "domain studio service receives authenticated AuthContext from Studio host"},
				{Guarantee: "authorization", Required: true, RequiredTests: []string{"TestTool_Inspect_PermissionDenied", "TestTool_CreateDraft_PermissionDenied", "TestChallenger_DefectB_ToolRBACMutations_ReadOnlyRejected", "TestREM04_AuditE_RuntimeAvailabilityAuthoritySeparation"}},
				{Guarantee: "tenant_isolation", Required: true, RequiredTests: []string{"TestAdversarial_CrossTenant_OpenForeignAsset_ReturnsUniform404", "TestToolInput_CrossTenantIsolation_Enforced", "TestChallenger_DefectA_TenantIsolationEnforcement"}},
				{Guarantee: "environment_isolation", Required: true, RequiredTests: []string{"TestREM01_StudioEnvironmentIsolationMatrix", "TestCAPSTD004_A_EnvironmentIsolationAndScopePropagation"}},
				{Guarantee: "revocation", Required: true, RequiredTests: []string{"TestDefaultOpen013PolicyPortFailClosedAndRevocation", "TestCAP_SET_009_WiredIntoCAP_STD_004_ToolInputValidation"}},
				{Guarantee: "redaction", Required: true, RequiredTests: []string{"TestChallenge_DraftBindings_SecretNonDisclosure", "TestCAPSTD005_Adversarial_SecretRedactionAndValueReceivers"}},
				{Guarantee: "integrity", Required: true, RequiredTests: []string{"TestChallenger_DefectF_SignedCursor_TamperResistanceFailsClosed", "TestREM09_AuditK_AuthoritativeToolCallProvenanceAndHardening"}},
				{Guarantee: "concurrency", Required: true, RequiredTests: []string{"TestAdversarial_ConcurrentStoreStress", "TestChallenge_Concurrency_HighContentionHarness"}},
				{Guarantee: "persistence", Required: true, RequiredTests: []string{"TestFileCatalogToolAndUnifiedStoreFullLifecycleAndGuards", "TestFileToolOutputContractStoreDurabilityAndImmutability"}},
			},
		},
		"case-search-workbench-runtime": {
			BoundaryID:             "case-search-workbench-runtime",
			RuntimeRoot:            "product-runtime/case-search-workbench",
			RuntimeKind:            "go",
			ModuleIdentity:         "github.com/tobianahillel-afk/cmdr/product-runtime/case-search-workbench",
			AuthorizationTestRegex: "^(TestAuthorizedCaseSearchBoundsAndLeastPrivilege|TestWorkspaceOperationAuthorizerFailClosedAndRevocable)$",
			TenantTestRegex:        "^(TestCaseSearchBackendRevocationAndTrustBoundaries|TestAUDIT_H_CaseSearchWorkbenchStrictAuthorizerAndEnvironment)$",
			SecurityGuarantees: []SecurityGuaranteeRequirement{
				{Guarantee: "authentication", Required: false, NotApplicable: "workspace integration and CLI runner receives verified principal scope from caller/host"},
				{Guarantee: "authorization", Required: true, RequiredTests: []string{"TestAuthorizedCaseSearchBoundsAndLeastPrivilege", "TestWorkspaceOperationAuthorizerFailClosedAndRevocable"}},
				{Guarantee: "tenant_isolation", Required: true, RequiredTests: []string{"TestCaseSearchBackendRevocationAndTrustBoundaries", "TestCommandStoreIncidentReadAdapterAndInvestigateContextEnvelope"}},
				{Guarantee: "environment_isolation", Required: true, RequiredTests: []string{"TestAUDIT_H_CaseSearchWorkbenchStrictAuthorizerAndEnvironment"}},
				{Guarantee: "revocation", Required: true, RequiredTests: []string{"TestCaseSearchFullPaginationAndSecondPageRevocation"}},
				{Guarantee: "redaction", Required: true, RequiredTests: []string{"TestCaseSearchJobCLIReadsActualSnapshotAndWritesNoPartialDenials"}},
				{Guarantee: "integrity", Required: true, RequiredTests: []string{"TestDAST_CaseSearchWorkbenchHTTPBoundary", "TestCaseSearchOwnerSnapshotRejectsUnsafeFiles"}},
				{Guarantee: "concurrency", Required: false, NotApplicable: "delegates concurrent search/case storage to event-search and case-queue owners"},
				{Guarantee: "persistence", Required: true, RequiredTests: []string{"TestFileSourceSchemaCatalogDurabilityAndResolution", "TestAuthorizedInvestigateJourneysAtoEAndAdversarial"}},
			},
		},
	}
}

func validateExactMandatoryTestName(name string) error {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" || trimmed != name {
		return fmt.Errorf("mandatory test name %q must be non-empty without surrounding whitespace", name)
	}
	if strings.ContainsAny(name, "*+?|()[]^$\\{}") {
		return fmt.Errorf("mandatory test name %q must be an exact literal without regex metacharacters", name)
	}
	segments := strings.Split(name, "/")
	if len(segments) < 1 || len(segments) > 3 {
		return fmt.Errorf("mandatory test name %q has invalid subtest depth", name)
	}
	for _, seg := range segments {
		if strings.TrimSpace(seg) == "" {
			return fmt.Errorf("mandatory test name %q contains empty path segment", name)
		}
	}
	return nil
}

func equalStringSets(a, b []string) bool {
	sa := sortedUniqueStrings(a)
	sb := sortedUniqueStrings(b)
	if len(sa) != len(sb) {
		return false
	}
	for i := range sa {
		if sa[i] != sb[i] {
			return false
		}
	}
	return true
}

// validateRuntimeSecurityAdapterManifest enforces ENG-05: every runtime adapter
// must declare explicit, literal, non-wildcard test manifests across all 9
// canonical security guarantees, forbid identical auth/tenant selectors, and
// prevent a single generic test from artificially satisfying multiple guarantees.
func validateRuntimeSecurityAdapterManifest(adapter runtimeSecurityAdapter) error {
	for label, rx := range map[string]string{
		"authorization": adapter.AuthorizationTestRegex,
		"tenant":        adapter.TenantTestRegex,
	} {
		if strings.TrimSpace(rx) == "" {
			return fmt.Errorf("adapter %s missing %s selector", adapter.BoundaryID, label)
		}
		if !strings.HasPrefix(rx, "^") || (!strings.HasSuffix(rx, "$") && !strings.HasSuffix(rx, "$)")) || strings.ContainsAny(rx, "*+?.[]{}\\") {
			return fmt.Errorf("adapter %s %s selector %q must be an anchored literal test selector without wildcards, quantifiers, or character classes", adapter.BoundaryID, label, rx)
		}
	}
	if adapter.AuthorizationTestRegex == adapter.TenantTestRegex {
		return fmt.Errorf("adapter %s reuses identical regex for authorization and tenant isolation", adapter.BoundaryID)
	}
	byGuarantee := make(map[string]SecurityGuaranteeRequirement, len(adapter.SecurityGuarantees))
	for _, req := range adapter.SecurityGuarantees {
		if _, dup := byGuarantee[req.Guarantee]; dup {
			return fmt.Errorf("adapter %s duplicates security guarantee %q", adapter.BoundaryID, req.Guarantee)
		}
		byGuarantee[req.Guarantee] = req
	}
	for _, canonical := range canonicalSecurityGuarantees {
		req, ok := byGuarantee[canonical]
		if !ok {
			return fmt.Errorf("adapter %s missing canonical security guarantee %q", adapter.BoundaryID, canonical)
		}
		if req.Required {
			if len(req.RequiredTests) == 0 {
				return fmt.Errorf("adapter %s required security guarantee %q has no mandatory tests", adapter.BoundaryID, canonical)
			}
			seen := map[string]bool{}
			for _, tn := range req.RequiredTests {
				if err := validateExactMandatoryTestName(tn); err != nil {
					return fmt.Errorf("adapter %s guarantee %q: %w", adapter.BoundaryID, canonical, err)
				}
				if seen[tn] {
					return fmt.Errorf("adapter %s guarantee %q duplicates test %q", adapter.BoundaryID, canonical, tn)
				}
				seen[tn] = true
			}
		} else if strings.TrimSpace(req.NotApplicable) == "" {
			return fmt.Errorf("adapter %s non-required guarantee %q requires explicit rationale", adapter.BoundaryID, canonical)
		}
	}
	if len(byGuarantee) != len(canonicalSecurityGuarantees) {
		return fmt.Errorf("adapter %s contains unknown security guarantee entries", adapter.BoundaryID)
	}

	authReq := byGuarantee["authorization"]
	tenantReq := byGuarantee["tenant_isolation"]
	if authReq.Required && tenantReq.Required && equalStringSets(authReq.RequiredTests, tenantReq.RequiredTests) {
		return fmt.Errorf("adapter %s reuses identical mandatory test set for authorization and tenant_isolation", adapter.BoundaryID)
	}

	// Anti-cheat: forbid reusing the exact same test set across any two required
	// guarantees (so one generic auth test cannot satisfy multiple categories).
	var requiredList []SecurityGuaranteeRequirement
	for _, canonical := range canonicalSecurityGuarantees {
		if req := byGuarantee[canonical]; req.Required {
			requiredList = append(requiredList, req)
		}
	}
	for i := 0; i < len(requiredList); i++ {
		for j := i + 1; j < len(requiredList); j++ {
			if equalStringSets(requiredList[i].RequiredTests, requiredList[j].RequiredTests) {
				return fmt.Errorf("adapter %s reuses identical mandatory test set across distinct guarantees %q and %q",
					adapter.BoundaryID, requiredList[i].Guarantee, requiredList[j].Guarantee)
			}
		}
	}
	return nil
}

func validateAllRuntimeSecurityAdapters(adapters map[string]runtimeSecurityAdapter) error {
	ids := make([]string, 0, len(adapters))
	for id := range adapters {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		if err := validateRuntimeSecurityAdapterManifest(adapters[id]); err != nil {
			return err
		}
	}
	return nil
}

type RuntimeCoverageMeasurement struct {
	GlobalPercent            float64
	ChangedExecutablePercent float64
	ChangedExecutableStmts   int
	TotalStatements          int
	CoveredStatements        int
}

func generateMeasuredRuntimeSecurityEvidence(root, tempDir, changesFile string) (RuntimeSecurityEvidence, bool, error) {
	var architecture ArchitectureRegistry
	if err := decodeStrict(root, filepath.Join(root, filepath.FromSlash(architectureRegistryPath)), &architecture); err != nil {
		return RuntimeSecurityEvidence{}, false, err
	}
	if err := validateArchitectureRegistry(architecture); err != nil {
		return RuntimeSecurityEvidence{}, false, err
	}
	var policy RuntimeSecurityPolicy
	if err := decodeStrict(root, filepath.Join(root, filepath.FromSlash(runtimeSecurityPolicyPath)), &policy); err != nil {
		return RuntimeSecurityEvidence{}, false, err
	}
	if err := validateRuntimeSecurityPolicy(policy); err != nil {
		return RuntimeSecurityEvidence{}, false, err
	}
	if strings.TrimSpace(changesFile) == "" {
		return RuntimeSecurityEvidence{}, false, fmt.Errorf("measured runtime security evidence requires changed-path evidence")
	}
	changed, err := readChangedPaths(root, changesFile)
	if err != nil {
		return RuntimeSecurityEvidence{}, false, err
	}
	states, err := detectRuntimeImplementationStates(root, architecture)
	if err != nil {
		return RuntimeSecurityEvidence{}, false, err
	}

	scopeByBoundary := map[string]RuntimeSecurityScope{}
	for _, scope := range policy.Scopes {
		scopeByBoundary[scope.BoundaryID] = scope
	}
	adapters := runtimeSecurityAdapters()
	if err := validateAllRuntimeSecurityAdapters(adapters); err != nil {
		return RuntimeSecurityEvidence{}, false, fmt.Errorf("runtime security adapter manifest invalid: %w", err)
	}
	measurements := map[string]RuntimeCoverageMeasurement{}
	authorizationPassed := map[string]bool{}
	tenantPassed := map[string]bool{}
	implemented := 0
	preimplementation := 0
	totalStatements := 0
	coveredStatements := 0

	var boundaryIDs []string
	for boundaryID := range states {
		boundaryIDs = append(boundaryIDs, boundaryID)
	}
	sort.Strings(boundaryIDs)
	for _, boundaryID := range boundaryIDs {
		state := states[boundaryID]
		switch state {
		case "preimplementation":
			preimplementation++
			continue
		case "implemented":
			implemented++
		default:
			return RuntimeSecurityEvidence{}, false, fmt.Errorf("unknown runtime implementation state %q", state)
		}

		adapter, ok := adapters[boundaryID]
		if !ok {
			return RuntimeSecurityEvidence{}, false, fmt.Errorf("implemented runtime %s has no measured evidence adapter", boundaryID)
		}
		scope, ok := scopeByBoundary[boundaryID]
		if !ok {
			return RuntimeSecurityEvidence{}, false, fmt.Errorf("implemented runtime %s has no security scope", boundaryID)
		}
		coverage, err := measureRuntimeCoverage(root, tempDir, changed, adapter)
		if err != nil {
			return RuntimeSecurityEvidence{}, false, fmt.Errorf("%s coverage: %w", boundaryID, err)
		}
		measurements[boundaryID] = coverage
		totalStatements += coverage.TotalStatements
		coveredStatements += coverage.CoveredStatements

		if err := runRuntimeSecurityGuaranteeManifest(root, adapter, scope); err != nil {
			return RuntimeSecurityEvidence{}, false, err
		}
		if scope.AuthorizationRequired {
			authorizationPassed[boundaryID] = true
		}
		if scope.TenantIsolationRequired {
			tenantPassed[boundaryID] = true
		}
	}
	if implemented == 0 {
		return RuntimeSecurityEvidence{}, false, nil
	}
	if totalStatements == 0 {
		return RuntimeSecurityEvidence{}, false, fmt.Errorf("implemented runtimes produced no executable coverage statements")
	}

	head, err := currentRepositoryCommit(root)
	if err != nil {
		return RuntimeSecurityEvidence{}, false, err
	}
	watchedDigest, err := computeWatchedTreeDigest(root, head)
	if err != nil {
		return RuntimeSecurityEvidence{}, false, err
	}
	globalCoverage := 100 * float64(coveredStatements) / float64(totalStatements)
	status := "measured"
	if preimplementation > 0 {
		status = "mixed"
	}
	evidence := RuntimeSecurityEvidence{
		SchemaVersion:         1,
		Status:                status,
		Reason:                "CI-generated measured runtime security evidence for the exact checked-out commit",
		SourceCommit:          head,
		WatchedTreeDigest:     watchedDigest,
		GlobalCoveragePercent: &globalCoverage,
	}
	for _, scope := range policy.Scopes {
		state, ok := states[scope.BoundaryID]
		if !ok {
			return RuntimeSecurityEvidence{}, false, fmt.Errorf("security scope %s has no runtime implementation state", scope.BoundaryID)
		}
		item := RuntimeSecurityEvidenceScope{
			BoundaryID:          scope.BoundaryID,
			ImplementationState: state,
		}
		if state == "implemented" {
			coverage, ok := measurements[scope.BoundaryID]
			if !ok {
				return RuntimeSecurityEvidence{}, false, fmt.Errorf("implemented runtime %s has no coverage measurement", scope.BoundaryID)
			}
			item.ChangedSecurityCritical = scopeChanged(scope, changed)
			if item.ChangedSecurityCritical {
				percent := coverage.GlobalPercent
				if coverage.ChangedExecutableStmts > 0 {
					percent = coverage.ChangedExecutablePercent
				}
				item.ChangedSecurityCriticalPercent = &percent
			}
			if scope.AuthorizationRequired {
				passed := authorizationPassed[scope.BoundaryID]
				item.AuthorizationNegativePassed = &passed
			}
			if scope.TenantIsolationRequired {
				passed := tenantPassed[scope.BoundaryID]
				item.TenantIsolationNegativePassed = &passed
			}
		}
		evidence.Scopes = append(evidence.Scopes, item)
	}
	data, err := json.MarshalIndent(evidence, "", "  ")
	if err != nil {
		return RuntimeSecurityEvidence{}, false, err
	}
	data = append(data, '\n')
	if _, err := writeRepoFile(root, runtimeSecurityEvidencePath, data); err != nil {
		return RuntimeSecurityEvidence{}, false, fmt.Errorf("write measured runtime security evidence: %w", err)
	}
	return evidence, true, nil
}

func measureRuntimeCoverage(root, tempDir string, changedPaths []string, adapter runtimeSecurityAdapter) (RuntimeCoverageMeasurement, error) {
	if adapter.RuntimeKind == "node" {
		return measureNodeRuntimeCoverage(root, tempDir, changedPaths, adapter)
	}
	if adapter.RuntimeKind != "" && adapter.RuntimeKind != "go" {
		return RuntimeCoverageMeasurement{}, fmt.Errorf("unsupported runtime security adapter kind %q", adapter.RuntimeKind)
	}
	moduleRoot, err := resolveRepoPath(root, adapter.RuntimeRoot, false)
	if err != nil {
		return RuntimeCoverageMeasurement{}, err
	}
	coverName := strings.ReplaceAll(adapter.BoundaryID, "/", "-") + ".coverprofile"
	coverPath, err := resolveRepoPath(root, filepath.Join(tempDir, coverName), true)
	if err != nil {
		return RuntimeCoverageMeasurement{}, err
	}
	// #nosec G204,G702 -- executable/flags are fixed; coverPath is repository-confined and no shell is used.
	cmd := exec.Command("go", "test", "-count=1", "-covermode=atomic", "-coverprofile="+coverPath, "./...")
	cmd.Dir = moduleRoot
	cmd.Env = withGoWorkOff(os.Environ())
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return RuntimeCoverageMeasurement{}, fmt.Errorf("%s runtime coverage test failed: %w; go test output: %s", adapter.BoundaryID, err, strings.TrimSpace(stdout.String()+"\n"+stderr.String()))
	}
	data, err := readRepoFile(root, coverPath)
	if err != nil {
		return RuntimeCoverageMeasurement{}, err
	}
	return parseRuntimeCoverageProfile(data, changedPaths, adapter)
}

func runRuntimeSecurityGuaranteeManifest(root string, adapter runtimeSecurityAdapter, scope RuntimeSecurityScope) error {
	if err := validateRuntimeSecurityAdapterManifest(adapter); err != nil {
		return err
	}
	byGuarantee := make(map[string]SecurityGuaranteeRequirement, len(adapter.SecurityGuarantees))
	var allRequired []string
	seen := map[string]bool{}
	for _, req := range adapter.SecurityGuarantees {
		byGuarantee[req.Guarantee] = req
		if !req.Required {
			continue
		}
		for _, tn := range req.RequiredTests {
			if !seen[tn] {
				seen[tn] = true
				allRequired = append(allRequired, tn)
			}
		}
	}
	if scope.AuthorizationRequired && !byGuarantee["authorization"].Required {
		return fmt.Errorf("%s security scope requires authorization but manifest marked it not-required", adapter.BoundaryID)
	}
	if scope.TenantIsolationRequired && !byGuarantee["tenant_isolation"].Required {
		return fmt.Errorf("%s security scope requires tenant_isolation but manifest marked it not-required", adapter.BoundaryID)
	}
	if len(allRequired) == 0 {
		return fmt.Errorf("%s security manifest defines zero required tests", adapter.BoundaryID)
	}
	sort.Strings(allRequired)
	if adapter.RuntimeKind == "node" {
		return runNodeRuntimeMandatoryTests(root, adapter, allRequired, "security-manifest")
	}
	return runGoRuntimeMandatoryTests(root, adapter, allRequired, "security-manifest")
}

func runGoRuntimeMandatoryTests(root string, adapter runtimeSecurityAdapter, requiredTests []string, label string) error {
	if adapter.RuntimeKind != "" && adapter.RuntimeKind != "go" {
		return fmt.Errorf("unsupported runtime security adapter kind %q", adapter.RuntimeKind)
	}
	if len(requiredTests) == 0 {
		return fmt.Errorf("%s %s requires at least one mandatory Go test", adapter.BoundaryID, label)
	}
	moduleRoot, err := resolveRepoPath(root, adapter.RuntimeRoot, false)
	if err != nil {
		return err
	}

	var topLevel []string
	subtestsByParent := map[string][]string{}
	for _, tn := range requiredTests {
		if err := validateExactMandatoryTestName(tn); err != nil {
			return fmt.Errorf("%s %s mandatory test invalid: %w", adapter.BoundaryID, label, err)
		}
		if parent, sub, hasSub := strings.Cut(tn, "/"); hasSub {
			subtestsByParent[parent] = append(subtestsByParent[parent], sub)
		} else {
			topLevel = append(topLevel, tn)
		}
	}
	sort.Strings(topLevel)
	if len(topLevel) > 0 {
		quoted := make([]string, len(topLevel))
		for i, name := range topLevel {
			quoted[i] = regexp.QuoteMeta(name)
		}
		pattern := "^(" + strings.Join(quoted, "|") + ")$"
		// #nosec G204,G702 -- fixed Go executable; pattern is exact quoted union of validated test identifiers.
		cmd := exec.Command("go", "test", "-json", "-count=1", "-run", pattern, "./...")
		cmd.Dir = moduleRoot
		cmd.Env = withGoWorkOff(os.Environ())
		var stdout, stderr bytes.Buffer
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("%s %s mandatory Go tests failed: %w; %s", adapter.BoundaryID, label, err, strings.TrimSpace(stderr.String()))
		}
		if err := verifyGoExactMandatoryTests(stdout.Bytes(), topLevel, adapter.ModuleIdentity); err != nil {
			return fmt.Errorf("%s %s mandatory Go test evidence invalid: %w", adapter.BoundaryID, label, err)
		}
	}

	parents := make([]string, 0, len(subtestsByParent))
	for p := range subtestsByParent {
		parents = append(parents, p)
	}
	sort.Strings(parents)
	for _, parent := range parents {
		subs := sortedUniqueStrings(subtestsByParent[parent])
		quotedSubs := make([]string, len(subs))
		expectedFull := make([]string, len(subs))
		for i, sub := range subs {
			quotedSubs[i] = regexp.QuoteMeta(sub)
			expectedFull[i] = parent + "/" + sub
		}
		pattern := "^" + regexp.QuoteMeta(parent) + "$/^(" + strings.Join(quotedSubs, "|") + ")$"
		// #nosec G204,G702 -- fixed Go executable; pattern is exact quoted parent and subtest union.
		cmd := exec.Command("go", "test", "-json", "-count=1", "-run", pattern, "./...")
		cmd.Dir = moduleRoot
		cmd.Env = withGoWorkOff(os.Environ())
		var stdout, stderr bytes.Buffer
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("%s %s mandatory Go subtests (%s) failed: %w; %s", adapter.BoundaryID, label, parent, err, strings.TrimSpace(stderr.String()))
		}
		if err := verifyGoExactMandatoryTests(stdout.Bytes(), expectedFull, adapter.ModuleIdentity); err != nil {
			return fmt.Errorf("%s %s mandatory Go subtest evidence invalid: %w", adapter.BoundaryID, label, err)
		}
	}
	return nil
}

func packageWithinModule(pkg, moduleIdentity string) bool {
	if pkg == "" || moduleIdentity == "" {
		return false
	}
	return pkg == moduleIdentity || strings.HasPrefix(pkg, moduleIdentity+"/")
}

// verifyGoExactMandatoryTests verifies that every exact required Go test name
// (top-level or parent/subtest) actually started ("run") and passed ("pass")
// without failing or skipping inside the adapter's exact Go module.
func verifyGoExactMandatoryTests(output []byte, requiredTests []string, expectedPackage string) error {
	if strings.TrimSpace(expectedPackage) == "" {
		return fmt.Errorf("missing expected Go module identity for mandatory test evidence")
	}
	if len(requiredTests) == 0 {
		return fmt.Errorf("required Go test list is empty")
	}
	const (
		stateRun uint8 = 1 << iota
		statePass
		stateSkip
		stateFail
	)
	observed := map[string]uint8{}
	decoder := json.NewDecoder(bytes.NewReader(output))
	for {
		var event struct {
			Action  string `json:"Action"`
			Package string `json:"Package"`
			Test    string `json:"Test"`
		}
		if err := decoder.Decode(&event); err != nil {
			if err == io.EOF {
				break
			}
			return fmt.Errorf("invalid Go test JSON event: %w", err)
		}
		if !packageWithinModule(event.Package, expectedPackage) || event.Test == "" {
			continue
		}
		switch event.Action {
		case "run":
			observed[event.Test] |= stateRun
		case "pass":
			if observed[event.Test]&stateRun != 0 {
				observed[event.Test] |= statePass
			}
		case "skip":
			observed[event.Test] |= stateSkip
		case "fail":
			observed[event.Test] |= stateFail
		}
	}
	for _, req := range requiredTests {
		state := observed[req]
		if state&stateFail != 0 {
			return fmt.Errorf("required Go test %q failed in module %q", req, expectedPackage)
		}
		if state&stateSkip != 0 {
			return fmt.Errorf("required Go test %q was skipped in module %q", req, expectedPackage)
		}
		if state&(stateRun|statePass) != (stateRun | statePass) {
			return fmt.Errorf("required Go test %q did not run and pass in module %q", req, expectedPackage)
		}
	}
	return nil
}

func runRuntimeNegativeTest(root string, adapter runtimeSecurityAdapter, pattern, label string) error {
	if strings.TrimSpace(pattern) == "" {
		return fmt.Errorf("%s has no %s negative-test pattern", adapter.BoundaryID, label)
	}
	if adapter.RuntimeKind == "node" {
		return runNodeRuntimeNegativeTest(root, adapter, pattern, label)
	}
	if adapter.RuntimeKind != "" && adapter.RuntimeKind != "go" {
		return fmt.Errorf("unsupported runtime security adapter kind %q", adapter.RuntimeKind)
	}
	moduleRoot, err := resolveRepoPath(root, adapter.RuntimeRoot, false)
	if err != nil {
		return err
	}
	// A zero-match -run still exits with status 0 in Go. Require a PASS
	// event for every explicitly named negative case before claiming evidence.
	// #nosec G204,G702 -- fixed Go executable; regex is compiled from explicit runtime adapters.
	cmd := exec.Command("go", "test", "-json", "-count=1", "-run", pattern, "./...")
	cmd.Dir = moduleRoot
	cmd.Env = withGoWorkOff(os.Environ())
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%s %s negative test failed: %w; %s", adapter.BoundaryID, label, err, strings.TrimSpace(stderr.String()))
	}
	if err := verifyGoNegativeTestSelection(stdout.Bytes(), pattern, adapter.ModuleIdentity); err != nil {
		return fmt.Errorf("%s %s negative test evidence invalid: %w", adapter.BoundaryID, label, err)
	}
	return nil
}

// verifyGoNegativeTestSelection prevents the common false-positive in which
// go test -run returns PASS but zero selected subtests actually ran. Each
// explicit alternative in the adapter pattern is a required negative case.
// Go test -json emits per-test pass events, unlike the package-level PASS.
func verifyGoNegativeTestSelection(output []byte, pattern, expectedPackage string) error {
	if strings.TrimSpace(expectedPackage) == "" {
		return fmt.Errorf("missing expected Go module identity for negative-test evidence")
	}
	parts := strings.Split(pattern, "/")
	if len(parts) < 1 || len(parts) > 2 {
		return fmt.Errorf("unsupported Go negative-test selector %q", pattern)
	}
	root, err := regexp.Compile(parts[0])
	if err != nil {
		return fmt.Errorf("invalid Go negative-test root selector: %w", err)
	}
	leafSelectors := []string{parts[0]}
	if len(parts) == 2 {
		leaf := parts[1]
		if strings.HasPrefix(leaf, "(") && strings.HasSuffix(leaf, ")") {
			leaf = strings.TrimSuffix(strings.TrimPrefix(leaf, "("), ")")
		}
		leafSelectors = strings.Split(leaf, "|")
	}
	compiled := make([]*regexp.Regexp, len(leafSelectors))
	for i, expression := range leafSelectors {
		compiled[i], err = regexp.Compile(expression)
		if err != nil {
			return fmt.Errorf("invalid Go negative-test leaf selector %q: %w", expression, err)
		}
	}
	// A package in ./... may imitate the test names of this runtime. Evidence
	// must come from the adapter's exact module identity, not any package.
	const testRun, testPass = uint8(1), uint8(2)
	observed := make(map[string]uint8)
	decoder := json.NewDecoder(bytes.NewReader(output))
	for {
		var event struct {
			Action  string `json:"Action"`
			Package string `json:"Package"`
			Test    string `json:"Test"`
		}
		if err := decoder.Decode(&event); err != nil {
			if err == io.EOF {
				break
			}
			return fmt.Errorf("invalid Go test JSON event: %w", err)
		}
		if !packageWithinModule(event.Package, expectedPackage) || event.Test == "" ||
			(event.Action != "run" && event.Action != "pass") {
			continue
		}
		segments := strings.Split(event.Test, "/")
		if len(segments) != len(parts) || !root.MatchString(segments[0]) {
			continue // parent and deeper nested tests cannot substitute for a required case
		}
		name := segments[len(segments)-1]
		if len(parts) == 2 {
			matched := false
			for _, expression := range compiled {
				if expression.MatchString(name) {
					matched = true
					break
				}
			}
			if !matched {
				continue
			}
		}
		if event.Action == "run" {
			observed[event.Test] |= testRun
		} else if observed[event.Test]&testRun != 0 {
			observed[event.Test] |= testPass
		}
	}
	for _, expression := range compiled {
		found := false
		for testName, state := range observed {
			if state != testRun|testPass {
				continue
			}
			segments := strings.Split(testName, "/")
			if expression.MatchString(segments[len(segments)-1]) {
				found = true
				break
			}
		}
		if !found {
			return fmt.Errorf("no required negative test ran and passed in module %q for selector %q", expectedPackage, expression.String())
		}
	}
	return nil
}

func parseRuntimeCoverageProfile(data []byte, changedPaths []string, adapter runtimeSecurityAdapter) (RuntimeCoverageMeasurement, error) {
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) < 2 || !strings.HasPrefix(lines[0], "mode: ") {
		return RuntimeCoverageMeasurement{}, fmt.Errorf("invalid Go coverage profile header")
	}
	changed := map[string]bool{}
	for _, path := range changedPaths {
		changed[filepath.ToSlash(path)] = true
	}
	var total, covered, changedTotal, changedCovered int
	prefix := adapter.ModuleIdentity + "/"
	for _, line := range lines[1:] {
		fields := strings.Fields(line)
		if len(fields) != 3 {
			return RuntimeCoverageMeasurement{}, fmt.Errorf("invalid Go coverage profile record")
		}
		sep := strings.LastIndex(fields[0], ":")
		if sep < 1 {
			return RuntimeCoverageMeasurement{}, fmt.Errorf("coverage record has no source coordinate")
		}
		profilePath := fields[0][:sep]
		if !strings.HasPrefix(profilePath, prefix) {
			return RuntimeCoverageMeasurement{}, fmt.Errorf("coverage source %q is outside runtime module %s", profilePath, adapter.BoundaryID)
		}
		rel := strings.TrimPrefix(profilePath, prefix)
		repoPath := filepath.ToSlash(filepath.Join(adapter.RuntimeRoot, filepath.FromSlash(rel)))
		statements, err := strconv.Atoi(fields[1])
		if err != nil || statements < 0 {
			return RuntimeCoverageMeasurement{}, fmt.Errorf("invalid coverage statement count %q", fields[1])
		}
		count, err := strconv.ParseInt(fields[2], 10, 64)
		if err != nil || count < 0 {
			return RuntimeCoverageMeasurement{}, fmt.Errorf("invalid coverage execution count %q", fields[2])
		}
		total += statements
		if count > 0 {
			covered += statements
		}
		if changed[repoPath] {
			changedTotal += statements
			if count > 0 {
				changedCovered += statements
			}
		}
	}
	if total == 0 {
		return RuntimeCoverageMeasurement{}, fmt.Errorf("%s runtime coverage profile contains no executable statements", adapter.BoundaryID)
	}
	measurement := RuntimeCoverageMeasurement{
		GlobalPercent:     100 * float64(covered) / float64(total),
		TotalStatements:   total,
		CoveredStatements: covered,
	}
	if changedTotal > 0 {
		measurement.ChangedExecutableStmts = changedTotal
		measurement.ChangedExecutablePercent = 100 * float64(changedCovered) / float64(changedTotal)
	}
	return measurement, nil
}

func measurePilotRuntimeCoverage(root, tempDir string, changedPaths []string) (RuntimeCoverageMeasurement, error) {
	return measureRuntimeCoverage(root, tempDir, changedPaths, runtimeSecurityAdapters()[pilotRuntimeBoundaryID])
}

func runPilotRuntimeNegativeTest(root, pattern, label string) error {
	return runRuntimeNegativeTest(root, runtimeSecurityAdapters()[pilotRuntimeBoundaryID], pattern, label)
}

func parsePilotCoverageProfile(data []byte, changedPaths []string) (RuntimeCoverageMeasurement, error) {
	return parseRuntimeCoverageProfile(data, changedPaths, runtimeSecurityAdapters()[pilotRuntimeBoundaryID])
}

func validateImplementedNodeAdaptersCoverageCompleteness(root string, adapters map[string]runtimeSecurityAdapter, implementationStates map[string]string) error {
	ids := make([]string, 0, len(adapters))
	for id := range adapters {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		adapter := adapters[id]
		if adapter.RuntimeKind != "node" || implementationStates[id] != "implemented" {
			continue
		}
		if err := validateNodeCoverageCompleteness(root, adapter); err != nil {
			return fmt.Errorf("adapter %s: %w", id, err)
		}
	}
	return nil
}

func runSecurityTestAudit(root, changesFile string) (SecurityTestAuditSummary, error) {
	var architecture ArchitectureRegistry
	if err := decodeStrict(root, filepath.Join(root, filepath.FromSlash(architectureRegistryPath)), &architecture); err != nil {
		return SecurityTestAuditSummary{}, err
	}
	if err := validateArchitectureRegistry(architecture); err != nil {
		return SecurityTestAuditSummary{}, err
	}
	gates, err := loadSecurityGateRegistry(root)
	if err != nil {
		return SecurityTestAuditSummary{}, err
	}
	var policy RuntimeSecurityPolicy
	if err := decodeStrict(root, filepath.Join(root, filepath.FromSlash(runtimeSecurityPolicyPath)), &policy); err != nil {
		return SecurityTestAuditSummary{}, err
	}
	var evidence RuntimeSecurityEvidence
	if err := decodeStrict(root, filepath.Join(root, filepath.FromSlash(runtimeSecurityEvidencePath)), &evidence); err != nil {
		return SecurityTestAuditSummary{}, err
	}
	var changed []string
	if strings.TrimSpace(changesFile) != "" {
		changed, err = readChangedPaths(root, changesFile)
		if err != nil {
			return SecurityTestAuditSummary{}, err
		}
	}
	head, err := currentRepositoryCommit(root)
	if err != nil {
		return SecurityTestAuditSummary{}, err
	}
	adapters := runtimeSecurityAdapters()
	if err := validateAllRuntimeSecurityAdapters(adapters); err != nil {
		return SecurityTestAuditSummary{}, fmt.Errorf("runtime security adapter manifest invalid: %w", err)
	}
	implementationStates, err := detectRuntimeImplementationStates(root, architecture)
	if err != nil {
		return SecurityTestAuditSummary{}, err
	}
	if err := validateImplementedNodeAdaptersCoverageCompleteness(root, adapters, implementationStates); err != nil {
		return SecurityTestAuditSummary{}, fmt.Errorf("runtime security node coverage completeness invalid: %w", err)
	}
	return evaluateSecurityTestPolicyWithImplementationStates(
		architecture, gates, policy, evidence, changed, head, implementationStates,
	)
}

func runCommittedRuntimeSecurityEvidenceAudit(root string) (SecurityTestAuditSummary, error) {
	var architecture ArchitectureRegistry
	if err := decodeStrict(root, filepath.Join(root, filepath.FromSlash(architectureRegistryPath)), &architecture); err != nil {
		return SecurityTestAuditSummary{}, err
	}
	if err := validateArchitectureRegistry(architecture); err != nil {
		return SecurityTestAuditSummary{}, err
	}
	gates, err := loadSecurityGateRegistry(root)
	if err != nil {
		return SecurityTestAuditSummary{}, err
	}
	var policy RuntimeSecurityPolicy
	if err := decodeStrict(root, filepath.Join(root, filepath.FromSlash(runtimeSecurityPolicyPath)), &policy); err != nil {
		return SecurityTestAuditSummary{}, err
	}
	var evidence RuntimeSecurityEvidence
	if err := decodeStrict(root, filepath.Join(root, filepath.FromSlash(runtimeSecurityEvidencePath)), &evidence); err != nil {
		return SecurityTestAuditSummary{}, err
	}
	adapters := runtimeSecurityAdapters()
	if err := validateAllRuntimeSecurityAdapters(adapters); err != nil {
		return SecurityTestAuditSummary{}, fmt.Errorf("runtime security adapter manifest invalid: %w", err)
	}
	implementationStates, err := detectRuntimeImplementationStates(root, architecture)
	if err != nil {
		return SecurityTestAuditSummary{}, err
	}
	if err := validateImplementedNodeAdaptersCoverageCompleteness(root, adapters, implementationStates); err != nil {
		return SecurityTestAuditSummary{}, fmt.Errorf("runtime security node coverage completeness invalid: %w", err)
	}
	summary, err := validateCommittedRuntimeSecurityEvidence(
		architecture, gates, policy, evidence, implementationStates,
	)
	if err != nil {
		return summary, err
	}
	if summary.CoverageStatus == "measured" || summary.CoverageStatus == "mixed" {
		if _, gitErr := lstatRepoEntry(root, ".git"); gitErr == nil {
			head, err := currentRepositoryCommit(root)
			if err != nil {
				return summary, fmt.Errorf("resolve repository HEAD for runtime security evidence: %w", err)
			}
			dirty, err := runtimeSecurityWatchedPathsDirty(root)
			if err != nil {
				return summary, err
			}
			if dirty {
				return summary, fmt.Errorf("runtime security evidence source_commit %s is stale relative to HEAD %s: watched runtime or security-policy paths have uncommitted changes", evidence.SourceCommit, head)
			}
			if err := ensureGitAncestor(root, evidence.SourceCommit, head); err != nil {
				return summary, fmt.Errorf("runtime security evidence source_commit %s is not a valid ancestor of HEAD %s: %w", evidence.SourceCommit, head, err)
			}
			stale, err := runtimeSecurityWatchedPathsChanged(root, evidence.SourceCommit, head)
			if err != nil {
				return summary, err
			}
			if evidence.WatchedTreeDigest != "" {
				if !watchedTreeDigestPattern.MatchString(evidence.WatchedTreeDigest) {
					return summary, fmt.Errorf("runtime security evidence watched_tree_digest must match sha256:<64-hex>")
				}
				headDigest, err := computeWatchedTreeDigest(root, head)
				if err != nil {
					return summary, err
				}
				if headDigest != evidence.WatchedTreeDigest {
					return summary, fmt.Errorf("runtime security evidence watched_tree_digest %s is stale relative to HEAD %s (%s): watched runtime or security-policy paths changed", evidence.WatchedTreeDigest, head, headDigest)
				}
			} else if stale {
				return summary, fmt.Errorf("runtime security evidence source_commit %s is stale relative to HEAD %s: watched runtime or security-policy paths changed", evidence.SourceCommit, head)
			}
		}
	}
	return summary, nil
}

var watchedTreeDigestPattern = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

var runtimeSecurityWatchedPaths = []string{
	"product-runtime",
	"engineering/security/runtime-security-policy.json",
	"engineering/security/security-gates.json",
	"engineering/architecture/boundaries.json",
	"tools/cmdr-dev/security_tests.go",
	"tools/cmdr-dev/security_gates.go",
	"tools/cmdr-dev/runtime_security_node.go",
	"tools/cmdr-dev/architecture.go",
	"tools/cmdr-dev/implementation_ledger.go",
	"tools/cmdr-dev/permission_catalog.go",
}

func computeWatchedTreeDigest(root, commit string) (string, error) {
	normalized, err := validateFullCommitID(commit)
	if err != nil {
		return "", fmt.Errorf("invalid commit for watched tree digest: %w", err)
	}
	args := append([]string{"-C", root, "ls-tree", "-r", "-z", "--full-tree", normalized, "--"}, runtimeSecurityWatchedPaths...)
	cmd := exec.Command("git", args...) // #nosec G204,G702 -- fixed git ls-tree with full-hex validated commit and static watched paths
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("compute watched tree digest for %s: %w (%s)", normalized, err, strings.TrimSpace(stderr.String()))
	}
	rawRecords := bytes.Split(stdout.Bytes(), []byte{0})
	var records []string
	for _, rec := range rawRecords {
		if len(rec) == 0 {
			continue
		}
		records = append(records, string(rec))
	}
	if len(records) == 0 {
		return "", fmt.Errorf("compute watched tree digest for %s: no watched tree entries found", normalized)
	}
	sort.Strings(records)
	watched := append([]string(nil), runtimeSecurityWatchedPaths...)
	sort.Strings(watched)
	h := sha256.New()
	for _, p := range watched {
		h.Write([]byte("watched:"))
		h.Write([]byte(p))
		h.Write([]byte{0})
	}
	h.Write([]byte("entries"))
	h.Write([]byte{0})
	for _, rec := range records {
		h.Write([]byte(rec))
		h.Write([]byte{0})
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil)), nil
}

func runtimeSecurityWatchedPathsDirty(root string) (bool, error) {
	args := append([]string{"-C", root, "status", "--porcelain", "-z", "--untracked-files=all", "--"}, runtimeSecurityWatchedPaths...)
	cmd := exec.Command("git", args...) // #nosec G204,G702 -- fixed git status with static watched paths
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return false, fmt.Errorf("check watched runtime security paths working tree status: %w (%s)", err, strings.TrimSpace(stderr.String()))
	}
	return len(stdout.Bytes()) > 0, nil
}

func runtimeSecurityWatchedPathsChanged(root, fromCommit, toCommit string) (bool, error) {
	from, err := validateFullCommitID(fromCommit)
	if err != nil {
		return false, fmt.Errorf("invalid evidence source_commit: %w", err)
	}
	to, err := validateFullCommitID(toCommit)
	if err != nil {
		return false, fmt.Errorf("invalid repository HEAD commit: %w", err)
	}
	if from == to {
		return false, nil
	}
	args := append([]string{"-C", root, "diff", "--no-ext-diff", "--no-renames", "--quiet", from, to, "--"}, runtimeSecurityWatchedPaths...)
	cmd := exec.Command("git", args...) // #nosec G204,G702 -- fixed git diff with full-hex validated commits and static watched paths
	if err := cmd.Run(); err != nil {
		var exitErr *exec.ExitError
		if ok := errorAs(err, &exitErr); ok && exitErr.ExitCode() == 1 {
			return true, nil
		}
		return false, fmt.Errorf("verify runtime security evidence equivalence between %s and %s: %w", from, to, err)
	}
	return false, nil
}

func validateCommittedRuntimeSecurityEvidence(
	architecture ArchitectureRegistry,
	gates SecurityGateRegistry,
	policy RuntimeSecurityPolicy,
	evidence RuntimeSecurityEvidence,
	implementationStates map[string]string,
) (SecurityTestAuditSummary, error) {
	if err := validateRuntimeSecurityPolicy(policy); err != nil {
		return SecurityTestAuditSummary{}, err
	}
	if evidence.SchemaVersion != 1 {
		return SecurityTestAuditSummary{}, fmt.Errorf("unsupported runtime security evidence schema_version %d", evidence.SchemaVersion)
	}
	if strings.TrimSpace(evidence.Reason) == "" {
		return SecurityTestAuditSummary{}, fmt.Errorf("runtime security evidence requires a non-empty reason")
	}

	var runtime []ArchitectureBoundary
	for _, boundary := range architecture.Boundaries {
		if isProductRuntimeBoundary(boundary.Kind) {
			runtime = append(runtime, boundary)
		}
	}
	sort.Slice(runtime, func(i, j int) bool { return runtime[i].ID < runtime[j].ID })

	summary := SecurityTestAuditSummary{
		RuntimeBoundaries:           len(runtime),
		RegisteredScopes:            len(policy.Scopes),
		GlobalCoverageFloorPercent:  policy.GlobalCoverageFloorPercent,
		ChangedCoverageFloorPercent: policy.ChangedSecurityCriticalCoverageFloor,
	}

	scopeByBoundary := map[string]RuntimeSecurityScope{}
	runtimeByID := map[string]ArchitectureBoundary{}
	for _, boundary := range runtime {
		runtimeByID[boundary.ID] = boundary
	}
	for _, scope := range policy.Scopes {
		if _, duplicate := scopeByBoundary[scope.BoundaryID]; duplicate {
			return summary, fmt.Errorf("duplicate runtime security scope for boundary %s", scope.BoundaryID)
		}
		boundary, ok := runtimeByID[scope.BoundaryID]
		if !ok {
			return summary, fmt.Errorf("runtime security scope %s references non-runtime or unknown boundary", scope.BoundaryID)
		}
		if err := validateRuntimeSecurityScope(scope, boundary); err != nil {
			return summary, err
		}
		scopeByBoundary[scope.BoundaryID] = scope
		if scope.AuthorizationRequired {
			summary.AuthorizationRequired++
		}
		if scope.TenantIsolationRequired {
			summary.TenantIsolationRequired++
		}
	}
	for _, boundary := range runtime {
		if _, ok := scopeByBoundary[boundary.ID]; !ok {
			return summary, fmt.Errorf("product-runtime boundary %s has no explicit security ownership scope", boundary.ID)
		}
	}

	if len(runtime) == 0 {
		if len(policy.Scopes) != 0 || len(implementationStates) != 0 {
			return summary, fmt.Errorf("runtime security state exists while no product-runtime boundary exists")
		}
		if evidence.Status != "not-applicable" {
			return summary, fmt.Errorf("runtime security evidence must be not-applicable while no product runtime exists")
		}
		if evidence.SourceCommit != "" || evidence.WatchedTreeDigest != "" || evidence.GlobalCoveragePercent != nil || len(evidence.Scopes) != 0 {
			return summary, fmt.Errorf("not-applicable runtime security evidence must contain only a reason")
		}
		summary.CoverageStatus = "not-applicable"
		summary.NotApplicableReason = evidence.Reason
		return summary, nil
	}

	if len(implementationStates) != len(runtime) {
		return summary, fmt.Errorf("runtime implementation-state count does not match product-runtime boundaries")
	}
	for _, boundary := range runtime {
		state, ok := implementationStates[boundary.ID]
		if !ok {
			return summary, fmt.Errorf("runtime boundary %s has no detected implementation state", boundary.ID)
		}
		switch state {
		case "preimplementation":
			summary.PreimplementationScopes++
		case "implemented":
			summary.ImplementedScopes++
		default:
			return summary, fmt.Errorf("runtime boundary %s has unknown implementation state %q", boundary.ID, state)
		}
	}

	evidenceByBoundary := map[string]RuntimeSecurityEvidenceScope{}
	for _, item := range evidence.Scopes {
		if _, duplicate := evidenceByBoundary[item.BoundaryID]; duplicate {
			return summary, fmt.Errorf("duplicate runtime security evidence for boundary %s", item.BoundaryID)
		}
		if _, ok := scopeByBoundary[item.BoundaryID]; !ok {
			return summary, fmt.Errorf("runtime security evidence references unregistered scope %s", item.BoundaryID)
		}
		evidenceByBoundary[item.BoundaryID] = item
	}
	if len(evidenceByBoundary) != len(scopeByBoundary) {
		return summary, fmt.Errorf("runtime security evidence scope count does not match registered runtime security scopes")
	}
	for _, boundary := range runtime {
		item := evidenceByBoundary[boundary.ID]
		state := implementationStates[boundary.ID]
		if item.ImplementationState != state {
			return summary, fmt.Errorf("scope %s implementation-state evidence mismatch: got %q want %q",
				boundary.ID, item.ImplementationState, state)
		}
		if state == "preimplementation" {
			if item.ChangedSecurityCritical || item.ChangedSecurityCriticalPercent != nil ||
				item.AuthorizationNegativePassed != nil || item.TenantIsolationNegativePassed != nil {
				return summary, fmt.Errorf("preimplementation scope %s must not claim runtime coverage or negative-test evidence", boundary.ID)
			}
		}
	}

	expectedStatus := "measured"
	if summary.ImplementedScopes == 0 {
		expectedStatus = "preimplementation"
	} else if summary.PreimplementationScopes > 0 {
		expectedStatus = "mixed"
	}
	if evidence.Status != expectedStatus {
		return summary, fmt.Errorf("runtime security evidence status %q does not match detected state %q", evidence.Status, expectedStatus)
	}
	if expectedStatus == "preimplementation" {
		if evidence.SourceCommit != "" || evidence.WatchedTreeDigest != "" || evidence.GlobalCoveragePercent != nil {
			return summary, fmt.Errorf("preimplementation runtime evidence must not claim commit-bound coverage")
		}
		summary.CoverageStatus = "preimplementation"
		summary.NotApplicableReason = evidence.Reason
		return summary, nil
	}

	if !fullCommitIDPattern.MatchString(evidence.SourceCommit) {
		return summary, fmt.Errorf("runtime security evidence source_commit must be a full 40-character hexadecimal commit id")
	}
	if evidence.WatchedTreeDigest != "" && !watchedTreeDigestPattern.MatchString(evidence.WatchedTreeDigest) {
		return summary, fmt.Errorf("runtime security evidence watched_tree_digest must match sha256:<64-hex>")
	}
	if evidence.GlobalCoveragePercent == nil || !validCoveragePercent(*evidence.GlobalCoveragePercent) {
		return summary, fmt.Errorf("runtime security evidence requires a valid global coverage percent")
	}
	if *evidence.GlobalCoveragePercent < policy.GlobalCoverageFloorPercent {
		return summary, fmt.Errorf("global runtime coverage %.2f is below %.2f floor", *evidence.GlobalCoveragePercent, policy.GlobalCoverageFloorPercent)
	}
	summary.CoverageStatus = expectedStatus
	summary.GlobalCoveragePercent = evidence.GlobalCoveragePercent

	gateByID := map[string]SecurityGate{}
	for _, gate := range gates.Gates {
		gateByID[gate.ID] = gate
	}
	for _, boundary := range runtime {
		scope := scopeByBoundary[boundary.ID]
		item := evidenceByBoundary[boundary.ID]
		if implementationStates[boundary.ID] == "preimplementation" {
			continue
		}
		if item.ChangedSecurityCritical {
			summary.ChangedSecurityCriticalScopes++
			if item.ChangedSecurityCriticalPercent == nil || !validCoveragePercent(*item.ChangedSecurityCriticalPercent) {
				return summary, fmt.Errorf("scope %s requires changed security-critical coverage evidence", scope.BoundaryID)
			}
			if *item.ChangedSecurityCriticalPercent < policy.ChangedSecurityCriticalCoverageFloor {
				return summary, fmt.Errorf("scope %s changed security-critical coverage %.2f is below %.2f floor",
					scope.BoundaryID, *item.ChangedSecurityCriticalPercent, policy.ChangedSecurityCriticalCoverageFloor)
			}
		} else if item.ChangedSecurityCriticalPercent != nil {
			return summary, fmt.Errorf("scope %s must not claim changed coverage when no security-critical path changed", scope.BoundaryID)
		}

		if scope.AuthorizationRequired {
			if err := requireActiveNegativeGate(gateByID, policy.AuthorizationGateID, "authorization"); err != nil {
				return summary, err
			}
			if item.AuthorizationNegativePassed == nil || !*item.AuthorizationNegativePassed {
				return summary, fmt.Errorf("scope %s requires passing authorization negative tests", scope.BoundaryID)
			}
		} else if item.AuthorizationNegativePassed != nil {
			return summary, fmt.Errorf("scope %s must not claim authorization negative-test evidence when not required", scope.BoundaryID)
		}
		if scope.TenantIsolationRequired {
			if err := requireActiveNegativeGate(gateByID, policy.TenantIsolationGateID, "tenant isolation"); err != nil {
				return summary, err
			}
			if item.TenantIsolationNegativePassed == nil || !*item.TenantIsolationNegativePassed {
				return summary, fmt.Errorf("scope %s requires passing tenant-isolation negative tests", scope.BoundaryID)
			}
		} else if item.TenantIsolationNegativePassed != nil {
			return summary, fmt.Errorf("scope %s must not claim tenant-isolation evidence when not required", scope.BoundaryID)
		}
	}
	return summary, nil
}

func evaluateSecurityTestPolicy(
	architecture ArchitectureRegistry,
	gates SecurityGateRegistry,
	policy RuntimeSecurityPolicy,
	evidence RuntimeSecurityEvidence,
	changedPaths []string,
	currentCommit string,
) (SecurityTestAuditSummary, error) {
	states := map[string]string{}
	for _, boundary := range architecture.Boundaries {
		if isProductRuntimeBoundary(boundary.Kind) {
			states[boundary.ID] = "implemented"
		}
	}
	return evaluateSecurityTestPolicyWithImplementationStates(
		architecture, gates, policy, evidence, changedPaths, currentCommit, states,
	)
}

func evaluateSecurityTestPolicyWithImplementationStates(
	architecture ArchitectureRegistry,
	gates SecurityGateRegistry,
	policy RuntimeSecurityPolicy,
	evidence RuntimeSecurityEvidence,
	changedPaths []string,
	currentCommit string,
	implementationStates map[string]string,
) (SecurityTestAuditSummary, error) {
	if err := validateRuntimeSecurityPolicy(policy); err != nil {
		return SecurityTestAuditSummary{}, err
	}
	if evidence.SchemaVersion != 1 {
		return SecurityTestAuditSummary{}, fmt.Errorf("unsupported runtime security evidence schema_version %d", evidence.SchemaVersion)
	}

	var runtime []ArchitectureBoundary
	for _, boundary := range architecture.Boundaries {
		if isProductRuntimeBoundary(boundary.Kind) {
			runtime = append(runtime, boundary)
		}
	}
	sort.Slice(runtime, func(i, j int) bool { return runtime[i].ID < runtime[j].ID })

	summary := SecurityTestAuditSummary{
		RuntimeBoundaries:           len(runtime),
		RegisteredScopes:            len(policy.Scopes),
		GlobalCoverageFloorPercent:  policy.GlobalCoverageFloorPercent,
		ChangedCoverageFloorPercent: policy.ChangedSecurityCriticalCoverageFloor,
	}

	scopeByBoundary := map[string]RuntimeSecurityScope{}
	runtimeByID := map[string]ArchitectureBoundary{}
	for _, boundary := range runtime {
		runtimeByID[boundary.ID] = boundary
	}
	for _, scope := range policy.Scopes {
		if _, duplicate := scopeByBoundary[scope.BoundaryID]; duplicate {
			return summary, fmt.Errorf("duplicate runtime security scope for boundary %s", scope.BoundaryID)
		}
		boundary, ok := runtimeByID[scope.BoundaryID]
		if !ok {
			return summary, fmt.Errorf("runtime security scope %s references non-runtime or unknown boundary", scope.BoundaryID)
		}
		if err := validateRuntimeSecurityScope(scope, boundary); err != nil {
			return summary, err
		}
		scopeByBoundary[scope.BoundaryID] = scope
		if scope.AuthorizationRequired {
			summary.AuthorizationRequired++
		}
		if scope.TenantIsolationRequired {
			summary.TenantIsolationRequired++
		}
	}
	for _, boundary := range runtime {
		if _, ok := scopeByBoundary[boundary.ID]; !ok {
			return summary, fmt.Errorf("product-runtime boundary %s has no explicit security ownership scope", boundary.ID)
		}
	}

	if len(runtime) == 0 {
		if len(policy.Scopes) != 0 || len(implementationStates) != 0 {
			return summary, fmt.Errorf("runtime security state exists while no product-runtime boundary exists")
		}
		if evidence.Status != "not-applicable" {
			return summary, fmt.Errorf("runtime security evidence must be not-applicable while no product runtime exists")
		}
		if strings.TrimSpace(evidence.Reason) == "" || evidence.SourceCommit != "" || evidence.WatchedTreeDigest != "" || evidence.GlobalCoveragePercent != nil || len(evidence.Scopes) != 0 {
			return summary, fmt.Errorf("not-applicable runtime security evidence must contain only a reason")
		}
		summary.CoverageStatus = "not-applicable"
		summary.NotApplicableReason = evidence.Reason
		return summary, nil
	}

	if len(implementationStates) != len(runtime) {
		return summary, fmt.Errorf("runtime implementation-state count does not match product-runtime boundaries")
	}
	for _, boundary := range runtime {
		state, ok := implementationStates[boundary.ID]
		if !ok {
			return summary, fmt.Errorf("runtime boundary %s has no detected implementation state", boundary.ID)
		}
		switch state {
		case "preimplementation":
			summary.PreimplementationScopes++
		case "implemented":
			summary.ImplementedScopes++
		default:
			return summary, fmt.Errorf("runtime boundary %s has unknown implementation state %q", boundary.ID, state)
		}
	}

	evidenceByBoundary := map[string]RuntimeSecurityEvidenceScope{}
	for _, item := range evidence.Scopes {
		if _, duplicate := evidenceByBoundary[item.BoundaryID]; duplicate {
			return summary, fmt.Errorf("duplicate runtime security evidence for boundary %s", item.BoundaryID)
		}
		if _, ok := scopeByBoundary[item.BoundaryID]; !ok {
			return summary, fmt.Errorf("runtime security evidence references unregistered scope %s", item.BoundaryID)
		}
		evidenceByBoundary[item.BoundaryID] = item
	}
	if len(evidenceByBoundary) != len(scopeByBoundary) {
		return summary, fmt.Errorf("runtime security evidence scope count does not match registered runtime security scopes")
	}
	for _, boundary := range runtime {
		item := evidenceByBoundary[boundary.ID]
		state := implementationStates[boundary.ID]
		if item.ImplementationState != state {
			return summary, fmt.Errorf("scope %s implementation-state evidence mismatch: got %q want %q",
				boundary.ID, item.ImplementationState, state)
		}
		if state == "preimplementation" {
			if item.ChangedSecurityCritical || item.ChangedSecurityCriticalPercent != nil ||
				item.AuthorizationNegativePassed != nil || item.TenantIsolationNegativePassed != nil {
				return summary, fmt.Errorf("preimplementation scope %s must not claim runtime coverage or negative-test evidence", boundary.ID)
			}
		}
	}

	expectedStatus := "measured"
	if summary.ImplementedScopes == 0 {
		expectedStatus = "preimplementation"
	} else if summary.PreimplementationScopes > 0 {
		expectedStatus = "mixed"
	}
	if evidence.Status != expectedStatus {
		return summary, fmt.Errorf("runtime security evidence status %q does not match detected state %q", evidence.Status, expectedStatus)
	}
	if expectedStatus == "preimplementation" {
		if strings.TrimSpace(evidence.Reason) == "" || evidence.SourceCommit != "" || evidence.WatchedTreeDigest != "" || evidence.GlobalCoveragePercent != nil {
			return summary, fmt.Errorf("preimplementation runtime evidence requires a reason and must not claim commit-bound coverage")
		}
		summary.CoverageStatus = "preimplementation"
		summary.NotApplicableReason = evidence.Reason
		return summary, nil
	}

	if len(changedPaths) == 0 {
		return summary, fmt.Errorf("runtime security audit requires changed-path evidence once executable product runtime exists")
	}
	if !fullCommitIDPattern.MatchString(evidence.SourceCommit) || evidence.SourceCommit != currentCommit {
		return summary, fmt.Errorf("runtime security evidence source_commit does not match checked-out commit")
	}
	if evidence.WatchedTreeDigest != "" && !watchedTreeDigestPattern.MatchString(evidence.WatchedTreeDigest) {
		return summary, fmt.Errorf("runtime security evidence watched_tree_digest must match sha256:<64-hex>")
	}
	if evidence.GlobalCoveragePercent == nil || !validCoveragePercent(*evidence.GlobalCoveragePercent) {
		return summary, fmt.Errorf("runtime security evidence requires a valid global coverage percent")
	}
	if *evidence.GlobalCoveragePercent < policy.GlobalCoverageFloorPercent {
		return summary, fmt.Errorf("global runtime coverage %.2f is below %.2f floor", *evidence.GlobalCoveragePercent, policy.GlobalCoverageFloorPercent)
	}
	summary.CoverageStatus = expectedStatus
	summary.GlobalCoveragePercent = evidence.GlobalCoveragePercent

	gateByID := map[string]SecurityGate{}
	for _, gate := range gates.Gates {
		gateByID[gate.ID] = gate
	}
	for _, boundary := range runtime {
		scope := scopeByBoundary[boundary.ID]
		item := evidenceByBoundary[boundary.ID]
		if implementationStates[boundary.ID] == "preimplementation" {
			continue
		}
		changed := scopeChanged(scope, changedPaths)
		if item.ChangedSecurityCritical != changed {
			return summary, fmt.Errorf("scope %s changed-security-critical evidence mismatch", scope.BoundaryID)
		}
		if changed {
			summary.ChangedSecurityCriticalScopes++
			if item.ChangedSecurityCriticalPercent == nil || !validCoveragePercent(*item.ChangedSecurityCriticalPercent) {
				return summary, fmt.Errorf("scope %s requires changed security-critical coverage evidence", scope.BoundaryID)
			}
			if *item.ChangedSecurityCriticalPercent < policy.ChangedSecurityCriticalCoverageFloor {
				return summary, fmt.Errorf("scope %s changed security-critical coverage %.2f is below %.2f floor",
					scope.BoundaryID, *item.ChangedSecurityCriticalPercent, policy.ChangedSecurityCriticalCoverageFloor)
			}
		} else if item.ChangedSecurityCriticalPercent != nil {
			return summary, fmt.Errorf("scope %s must not claim changed coverage when no security-critical path changed", scope.BoundaryID)
		}

		if scope.AuthorizationRequired {
			if err := requireActiveNegativeGate(gateByID, policy.AuthorizationGateID, "authorization"); err != nil {
				return summary, err
			}
			if item.AuthorizationNegativePassed == nil || !*item.AuthorizationNegativePassed {
				return summary, fmt.Errorf("scope %s requires passing authorization negative tests", scope.BoundaryID)
			}
		} else if item.AuthorizationNegativePassed != nil {
			return summary, fmt.Errorf("scope %s must not claim authorization negative-test evidence when not required", scope.BoundaryID)
		}
		if scope.TenantIsolationRequired {
			if err := requireActiveNegativeGate(gateByID, policy.TenantIsolationGateID, "tenant isolation"); err != nil {
				return summary, err
			}
			if item.TenantIsolationNegativePassed == nil || !*item.TenantIsolationNegativePassed {
				return summary, fmt.Errorf("scope %s requires passing tenant-isolation negative tests", scope.BoundaryID)
			}
		} else if item.TenantIsolationNegativePassed != nil {
			return summary, fmt.Errorf("scope %s must not claim tenant-isolation evidence when not required", scope.BoundaryID)
		}
	}
	return summary, nil
}

func detectRuntimeImplementationStates(root string, architecture ArchitectureRegistry) (map[string]string, error) {
	states := map[string]string{}
	for _, boundary := range architecture.Boundaries {
		if !isProductRuntimeBoundary(boundary.Kind) {
			continue
		}
		state, err := detectRuntimeBoundaryImplementationState(root, boundary)
		if err != nil {
			return nil, err
		}
		states[boundary.ID] = state
	}
	return states, nil
}

func detectRuntimeBoundaryImplementationState(root string, boundary ArchitectureBoundary) (string, error) {
	implemented := false
	for _, pattern := range boundary.Roots {
		prefix := strings.TrimSuffix(patternPrefix(pattern), "/")
		if prefix == "" {
			return "", fmt.Errorf("runtime boundary %s has non-concrete root %q", boundary.ID, pattern)
		}
		info, err := statRepoPath(root, prefix)
		if err != nil {
			return "", fmt.Errorf("runtime boundary %s root: %w", boundary.ID, err)
		}
		if !info.IsDir() {
			return "", fmt.Errorf("runtime boundary %s root must resolve to a directory", boundary.ID)
		}
		err = walkRepoDir(root, prefix, func(current string, entry os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if entry.Type()&os.ModeSymlink != 0 {
				return fmt.Errorf("runtime boundary %s contains symlink %s", boundary.ID, current)
			}
			if entry.IsDir() {
				return nil
			}
			name := strings.ToLower(entry.Name())
			if name == "readme.md" || name == ".gitkeep" {
				return nil
			}
			implemented = true
			return filepath.SkipAll
		})
		if err != nil {
			return "", err
		}
		if implemented {
			break
		}
	}
	if implemented {
		return "implemented", nil
	}
	return "preimplementation", nil
}

func validateRuntimeSecurityPolicy(policy RuntimeSecurityPolicy) error {
	if policy.SchemaVersion != 1 {
		return fmt.Errorf("unsupported runtime security policy schema_version %d", policy.SchemaVersion)
	}
	if policy.DefaultPolicy != "deny-unregistered-runtime-boundary" {
		return fmt.Errorf("runtime security policy default must be deny-unregistered-runtime-boundary")
	}
	if policy.GlobalCoverageFloorPercent < 80 || !validCoveragePercent(policy.GlobalCoverageFloorPercent) {
		return fmt.Errorf("global runtime coverage floor must be between 80 and 100")
	}
	if policy.ChangedSecurityCriticalCoverageFloor < 90 || !validCoveragePercent(policy.ChangedSecurityCriticalCoverageFloor) {
		return fmt.Errorf("changed security-critical coverage floor must be between 90 and 100")
	}
	if policy.AuthorizationGateID != "SEC-AUTH-NEG-001" || policy.TenantIsolationGateID != "SEC-TENANT-ISO-001" {
		return fmt.Errorf("runtime security policy must reference canonical authorization and tenant-isolation gates")
	}
	return nil
}

func validateRuntimeSecurityScope(scope RuntimeSecurityScope, boundary ArchitectureBoundary) error {
	if strings.TrimSpace(scope.Owner) == "" {
		return fmt.Errorf("runtime security scope %s requires an owner", scope.BoundaryID)
	}
	if len(scope.SecurityCriticalPaths) == 0 {
		return fmt.Errorf("runtime security scope %s requires security-critical paths", scope.BoundaryID)
	}
	for _, pattern := range scope.SecurityCriticalPaths {
		normalized, err := normalizeArchitecturePattern(pattern)
		if err != nil {
			return fmt.Errorf("scope %s security-critical path: %w", scope.BoundaryID, err)
		}
		covered := false
		for _, root := range boundary.Roots {
			if patternCovers(root, normalized) {
				covered = true
				break
			}
		}
		if !covered {
			return fmt.Errorf("scope %s security-critical path %q is outside boundary roots", scope.BoundaryID, pattern)
		}
	}
	if strings.TrimSpace(scope.AuthorizationRationale) == "" || strings.TrimSpace(scope.TenantIsolationRationale) == "" {
		return fmt.Errorf("runtime security scope %s requires explicit authorization and tenant-isolation rationales", scope.BoundaryID)
	}
	return nil
}

func scopeChanged(scope RuntimeSecurityScope, changedPaths []string) bool {
	for _, changed := range changedPaths {
		for _, pattern := range scope.SecurityCriticalPaths {
			if triggerPatternMatches(pattern, changed) {
				return true
			}
		}
	}
	return false
}

func requireActiveNegativeGate(gates map[string]SecurityGate, id, label string) error {
	gate, ok := gates[id]
	if !ok {
		return fmt.Errorf("canonical %s negative-test gate %s is missing", label, id)
	}
	if gate.Readiness != "active" || gate.ImplementationKey == "" {
		return fmt.Errorf("%s negative-test gate %s must be active before runtime scope requires it", label, id)
	}
	return nil
}

func validCoveragePercent(value float64) bool {
	return value >= 0 && value <= 100
}

func currentRepositoryCommit(root string) (string, error) {
	cmd := exec.Command("git", "-C", root, "rev-parse", "HEAD") // #nosec G204,G702 -- executable/arguments are fixed and root is a validated CMDR repository root.
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("resolve current repository commit: %w", err)
	}
	commit := strings.TrimSpace(stdout.String())
	if !fullCommitIDPattern.MatchString(commit) {
		return "", fmt.Errorf("current repository commit is not a full Git object id")
	}
	return strings.ToLower(commit), nil
}
