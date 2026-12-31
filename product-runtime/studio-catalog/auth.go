package studiocatalog

import (
	"fmt"
	"strings"
)

// Canonical permission identifiers from cmdr-product-spec/14-security-permissions-and-trust/permission-catalog.md
const (
	PermStudioLibraryRead           = "perm.studio.library.read"
	PermStudioSkillRead             = "perm.studio.skill.read"
	PermStudioSkillManage           = "perm.studio.skill.manage"
	PermStudioWorkflowRead          = "perm.studio.workflow.read"
	PermStudioWorkflowManage        = "perm.studio.workflow.manage"
	PermStudioAutomationAgentRead   = "perm.studio.automation-agent.read"
	PermStudioAutomationAgentManage = "perm.studio.automation-agent.manage"
	PermStudioAgentTeamRead         = "perm.studio.agent-team.read"
	PermStudioAgentTeamManage       = "perm.studio.agent-team.manage"
	PermStudioArtifactManage        = "perm.studio.artifact.manage"
	PermCmdrStudioVersionRead       = "perm.cmdr-studio.version.read"
	PermCmdrStudioVersionManage     = "perm.cmdr-studio.version.manage"
	PermStudioBuilderRead           = "perm.studio.builder.read"
	PermStudioControlRoomRead       = "perm.studio.control-room.read"
	PermStudioDeploymentManage      = "perm.studio.deployment.manage"
	PermStudioAssuranceApprove      = "perm.studio.assurance.approve"
	PermCmdrStudioHumanGateRead     = "perm.cmdr-studio.human-gate.read"
	PermCmdrStudioHumanGateManage   = "perm.cmdr-studio.human-gate.manage"
)

// AuthContext holds caller identity, tenant/environment authorization context, and permissions.
type AuthContext struct {
	PrincipalID                    string          `json:"principal_id"`
	TenantID                       string          `json:"tenant_id"`
	EnvironmentID                  string          `json:"environment_id,omitempty"`
	AuthorizedTenantSet            []string        `json:"authorized_tenant_set"`                      // ATS for MSSP aggregation
	AuthorizedEnvironments         []string        `json:"authorized_environments,omitempty"`          // Explicit allowed environments for caller
	ExplicitAuthorizedTenants      bool            `json:"explicit_authorized_tenants,omitempty"`      // True when ATS was explicitly supplied (empty fails closed per CTX-04)
	ExplicitAuthorizedEnvironments bool            `json:"explicit_authorized_environments,omitempty"` // True when AuthorizedEnvironments was explicitly supplied (empty fails closed per CTX-04)
	Permissions                    map[string]bool `json:"permissions"`
}

func cloneStringsPreserveEmpty(in []string) []string {
	if in == nil {
		return nil
	}
	out := make([]string, len(in))
	copy(out, in)
	return out
}

// isWildcardScopeSelector rejects wildcard selectors ("*", "%", "all") case-insensitively.
func isWildcardScopeSelector(v string) bool {
	trimmed := strings.TrimSpace(v)
	return trimmed == "*" || trimmed == "%" || strings.EqualFold(trimmed, "all")
}

// WithEnvironment returns a copy of AuthContext bound to the specified environment and optional allowed set.
// Control characters are preserved untouched so ValidateEnvironmentContext fails closed instead of silently laundering them.
func (ac AuthContext) WithEnvironment(envID string, authorizedEnvs ...string) AuthContext {
	if !hasControlRune(envID) {
		envID = strings.TrimSpace(envID)
	}
	ac.EnvironmentID = envID
	if len(authorizedEnvs) > 0 {
		ac.AuthorizedEnvironments = cloneStringsPreserveEmpty(authorizedEnvs)
		ac.ExplicitAuthorizedEnvironments = true
	}
	return ac
}

// WithAuthorizedTenants sets an explicit AuthorizedTenantSet on AuthContext (empty fails closed per CTX-04).
func (ac AuthContext) WithAuthorizedTenants(tenants ...string) AuthContext {
	out := make([]string, len(tenants))
	copy(out, tenants)
	ac.AuthorizedTenantSet = out
	ac.ExplicitAuthorizedTenants = true
	return ac
}

// RevokeTenant removes tenantID from AuthorizedTenantSet, preserving ExplicitAuthorizedTenants=true
// so revoking the last tenant fails closed rather than falling back to TenantID (CTX-04).
func (ac AuthContext) RevokeTenant(tenantID string) AuthContext {
	target := strings.TrimSpace(tenantID)
	remaining := make([]string, 0)
	if ac.ExplicitAuthorizedTenants || ac.AuthorizedTenantSet != nil {
		for _, t := range ac.AuthorizedTenantSet {
			if strings.TrimSpace(t) != target {
				remaining = append(remaining, t)
			}
		}
	} else if ac.TenantID != "" && strings.TrimSpace(ac.TenantID) != target {
		remaining = append(remaining, ac.TenantID)
	}
	ac.AuthorizedTenantSet = remaining
	ac.ExplicitAuthorizedTenants = true
	return ac
}

// WithAuthorizedEnvironments sets an explicit AuthorizedEnvironments list (empty fails closed per CTX-04).
func (ac AuthContext) WithAuthorizedEnvironments(envs ...string) AuthContext {
	out := make([]string, len(envs))
	copy(out, envs)
	ac.AuthorizedEnvironments = out
	ac.ExplicitAuthorizedEnvironments = true
	return ac
}

// RevokeEnvironment removes envID from AuthorizedEnvironments, preserving ExplicitAuthorizedEnvironments=true
// so revoking the last environment fails closed (CTX-04).
func (ac AuthContext) RevokeEnvironment(envID string) AuthContext {
	target := strings.TrimSpace(envID)
	remaining := make([]string, 0)
	if ac.ExplicitAuthorizedEnvironments || ac.AuthorizedEnvironments != nil {
		for _, e := range ac.AuthorizedEnvironments {
			if strings.TrimSpace(e) != target {
				remaining = append(remaining, e)
			}
		}
	} else if ac.EnvironmentID != "" && strings.TrimSpace(ac.EnvironmentID) != target {
		remaining = append(remaining, ac.EnvironmentID)
	}
	ac.AuthorizedEnvironments = remaining
	ac.ExplicitAuthorizedEnvironments = true
	return ac
}

// NewAuthContext constructs an AuthContext with normalized permissions.
// A non-nil authorizedTenants slice (including []string{}) marks ExplicitAuthorizedTenants=true so empty ATS fails closed (CTX-04).
func NewAuthContext(principalID, tenantID string, authorizedTenants []string, permissions ...string) AuthContext {
	perms := make(map[string]bool)
	for _, p := range permissions {
		perms[strings.TrimSpace(p)] = true
	}
	return AuthContext{
		PrincipalID:               principalID,
		TenantID:                  tenantID,
		AuthorizedTenantSet:       cloneStringsPreserveEmpty(authorizedTenants),
		ExplicitAuthorizedTenants: authorizedTenants != nil,
		Permissions:               perms,
	}
}

// HasPermission checks if the context contains the required permission, checking canonical aliases.
func (ac *AuthContext) HasPermission(permission string) bool {
	if ac.Permissions == nil {
		return false
	}
	if ac.Permissions[permission] {
		return true
	}

	// Normalize between perm.studio.* and perm.cmdr-studio.* namespaces
	alias := resolvePermissionAlias(permission)
	if alias != "" && ac.Permissions[alias] {
		return true
	}

	return false
}

// resolvePermissionAlias resolves dual-namespace identifiers.
func resolvePermissionAlias(perm string) string {
	switch perm {
	case PermStudioSkillRead:
		return "perm.cmdr-studio.skill.read"
	case "perm.cmdr-studio.skill.read":
		return PermStudioSkillRead
	case PermStudioSkillManage:
		return "perm.cmdr-studio.skill.manage"
	case "perm.cmdr-studio.skill.manage":
		return PermStudioSkillManage

	case PermStudioWorkflowRead:
		return "perm.cmdr-studio.workflow.read"
	case "perm.cmdr-studio.workflow.read":
		return PermStudioWorkflowRead
	case PermStudioWorkflowManage:
		return "perm.cmdr-studio.workflow.manage"
	case "perm.cmdr-studio.workflow.manage":
		return PermStudioWorkflowManage

	case PermStudioAutomationAgentRead:
		return "perm.cmdr-studio.automation-agent.read"
	case "perm.cmdr-studio.automation-agent.read":
		return PermStudioAutomationAgentRead
	case PermStudioAutomationAgentManage:
		return "perm.cmdr-studio.automation-agent.manage"
	case "perm.cmdr-studio.automation-agent.manage":
		return PermStudioAutomationAgentManage

	case PermStudioAgentTeamRead:
		return "perm.cmdr-studio.agent-team.read"
	case "perm.cmdr-studio.agent-team.read":
		return PermStudioAgentTeamRead
	case PermStudioAgentTeamManage:
		return "perm.cmdr-studio.agent-team.manage"
	case "perm.cmdr-studio.agent-team.manage":
		return PermStudioAgentTeamManage

	case PermStudioDeploymentManage:
		return "perm.cmdr-studio.deployment.manage"
	case "perm.cmdr-studio.deployment.manage":
		return PermStudioDeploymentManage

	default:
		return ""
	}
}

// canonicalAssetReadPermission returns the canonical permission-catalog.md read permission for kind (SET-04 / P2-4).
func canonicalAssetReadPermission(kind AssetKind) string {
	switch kind {
	case AssetKindSkill:
		return PermStudioSkillRead
	case AssetKindWorkflow:
		return PermStudioWorkflowRead
	case AssetKindAutomationAgent:
		return PermStudioAutomationAgentRead
	case AssetKindAgentTeam:
		return PermStudioAgentTeamRead
	default:
		return PermStudioLibraryRead
	}
}

// CanReadAssetKind checks whether the caller has the specific read permission for an asset kind.
// Under canonical permission catalog, Tool has no dedicated atomic permission and is governed by PermStudioLibraryRead.
func (ac *AuthContext) CanReadAssetKind(kind AssetKind) bool {
	// Baseline check: Studio Library read is required for all
	if !ac.HasPermission(PermStudioLibraryRead) {
		return false
	}

	switch kind {
	case AssetKindSkill:
		return ac.HasPermission(PermStudioSkillRead)
	case AssetKindWorkflow:
		return ac.HasPermission(PermStudioWorkflowRead)
	case AssetKindAutomationAgent:
		return ac.HasPermission(PermStudioAutomationAgentRead)
	case AssetKindAgentTeam:
		return ac.HasPermission(PermStudioAgentTeamRead)
	case AssetKindTool:
		// Governed strictly by perm.studio.library.read
		return true
	default:
		return false
	}
}

// CanManageAssetKind checks whether the caller has the specific manage permission for an asset kind.
// It NEVER returns true based solely on read permissions.
func (ac *AuthContext) CanManageAssetKind(kind AssetKind) bool {
	switch kind {
	case AssetKindSkill:
		return ac.HasPermission(PermStudioSkillManage)
	case AssetKindWorkflow:
		return ac.HasPermission(PermStudioWorkflowManage)
	case AssetKindAutomationAgent:
		return ac.HasPermission(PermStudioAutomationAgentManage)
	case AssetKindAgentTeam:
		return ac.HasPermission(PermStudioAgentTeamManage)
	case AssetKindTool:
		return ac.HasPermission(PermStudioArtifactManage)
	default:
		return false
	}
}

// ValidateEnvironmentContext validates the caller's environment authorization context resolved by the
// trusted identity layer (tenant-scope-contract.md: "Environment optional/required by object",
// "No wildcard default"). A wildcard, blank-entry, or control-character environment selector, or an
// active environment absent from AuthorizedEnvironments, is rejected with 403 cross-scope-blocked.
func ValidateEnvironmentContext(auth AuthContext, correlationID string) *ErrorEnvelope {
	env := strings.TrimSpace(auth.EnvironmentID)
	if isWildcardScopeSelector(env) || hasControlRune(auth.EnvironmentID) {
		return NewError(ErrorCodeCrossScopeBlocked, "Wildcard or invalid caller environment selector is strictly forbidden (cross-scope-blocked)", correlationID, 403, false)
	}
	explicitEnvs := auth.ExplicitAuthorizedEnvironments || auth.AuthorizedEnvironments != nil
	for _, ae := range auth.AuthorizedEnvironments {
		trimmed := strings.TrimSpace(ae)
		if trimmed == "" || isWildcardScopeSelector(trimmed) || hasControlRune(ae) {
			return NewError(ErrorCodeCrossScopeBlocked, "Wildcard, blank, or invalid authorized_environments entry is forbidden (cross-scope-blocked)", correlationID, 403, false)
		}
	}
	if env != "" && explicitEnvs && !containsTrimmed(auth.AuthorizedEnvironments, env) {
		return NewError(ErrorCodeCrossScopeBlocked, "Active environment is not authorized for caller (cross-scope-blocked)", correlationID, 403, false)
	}
	return nil
}

// EnvironmentVisibleToCaller is the single Studio environment visibility policy (AUDIT-A / CTX-04).
// Objects without an environment binding are tenant-scoped and remain visible within the validated tenant.
// An environment-scoped object is visible only when it matches the caller's active environment (when set)
// and belongs to the caller's AuthorizedEnvironments (when explicitly set; an explicit empty slice fails closed).
func EnvironmentVisibleToCaller(auth AuthContext, objectEnv string) bool {
	if hasControlRune(objectEnv) {
		return false
	}
	obj := strings.TrimSpace(objectEnv)
	if obj == "" {
		return true
	}
	if isWildcardScopeSelector(obj) {
		return false
	}
	caller := strings.TrimSpace(auth.EnvironmentID)
	if isWildcardScopeSelector(caller) {
		return false
	}
	if caller != "" && obj != caller {
		return false
	}
	if auth.ExplicitAuthorizedEnvironments || auth.AuthorizedEnvironments != nil {
		return containsTrimmed(auth.AuthorizedEnvironments, obj)
	}
	return caller != ""
}

// RequireActiveTenantMutation forbids Class 2 mutations (and clone preparation targeting a tenant) outside
// the caller's active tenant, even when the target is in the MSSP Authorized Tenant Set (ADR-0008:
// MSSP aggregation is read-only).
func RequireActiveTenantMutation(auth AuthContext, tenantRef string, correlationID string) *ErrorEnvelope {
	active := strings.TrimSpace(auth.TenantID)
	if active == "" || strings.TrimSpace(tenantRef) != active {
		return NewError(ErrorCodeCrossTenantMutationForbidden, "Cross-tenant mutation outside the active tenant is strictly forbidden", correlationID, 403, false)
	}
	return nil
}

// resolveMutationEnvironment determines the environment binding for a newly created Studio object.
// An explicit request environment must be visible to the caller; an omitted one inherits the caller's
// active environment (never an unauthorized fallback); with neither, the object is tenant-scoped.
func resolveMutationEnvironment(auth AuthContext, requested string, correlationID string) (string, *ErrorEnvelope) {
	if hasControlRune(requested) {
		return "", NewError(ErrorCodeCrossScopeBlocked, "Requested environment contains forbidden control characters (cross-scope-blocked)", correlationID, 403, false)
	}
	req := strings.TrimSpace(requested)
	if req == "" {
		return strings.TrimSpace(auth.EnvironmentID), nil
	}
	if isWildcardScopeSelector(req) || !EnvironmentVisibleToCaller(auth, req) {
		return "", NewError(ErrorCodeCrossScopeBlocked, "Requested environment is not authorized for caller (cross-scope-blocked)", correlationID, 403, false)
	}
	return req, nil
}

func containsTrimmed(set []string, target string) bool {
	t := strings.TrimSpace(target)
	for _, v := range set {
		if strings.TrimSpace(v) == t {
			return true
		}
	}
	return false
}

// ValidateTenantScope enforces tenant scoping rules under tenant-scope-contract.md.
// Active tenant (auth.TenantID) is always enforced, even when ATS is nil or empty.
// Empty TenantID or ATS inconsistent with TenantID is rejected at entry.
// The caller environment context is validated as part of the same scope check (AUDIT-A).
func ValidateTenantScope(auth AuthContext, tenantRef string, correlationID string) *ErrorEnvelope {
	activeTenant := strings.TrimSpace(auth.TenantID)
	if activeTenant == "" {
		return NewError(
			ErrorCodeMissingTenant,
			"Active tenant identifier is required in auth context",
			correlationID,
			400,
			false,
		)
	}
	if isWildcardScopeSelector(activeTenant) {
		return NewError(
			ErrorCodeWildcardTenant,
			"Wildcard active tenant selector is strictly forbidden",
			correlationID,
			400,
			false,
		)
	}

	// CTX-04: Distinguish omitted (nil) from explicitly empty ([]string{}) ATS; empty ATS fails closed!
	explicitATS := auth.ExplicitAuthorizedTenants || auth.AuthorizedTenantSet != nil
	if explicitATS {
		activeFound := false
		for _, t := range auth.AuthorizedTenantSet {
			if strings.TrimSpace(t) == activeTenant {
				activeFound = true
				break
			}
		}
		if !activeFound {
			return NewError(
				ErrorCodeUnauthorizedTenantInSet,
				fmt.Sprintf("Active tenant %q is not in caller's Authorized Tenant Set (ATS)", activeTenant),
				correlationID,
				403,
				false,
			)
		}
	}

	trimmed := strings.TrimSpace(tenantRef)
	if trimmed == "" {
		return NewError(
			ErrorCodeMissingTenant,
			"Tenant identifier is required for all Studio catalog operations",
			correlationID,
			400,
			false,
		)
	}

	if trimmed == "*" || trimmed == "%" || strings.EqualFold(trimmed, "all") {
		return NewError(
			ErrorCodeWildcardTenant,
			"Wildcard tenant selectors ('*', '%', 'all') are strictly forbidden",
			correlationID,
			400,
			false,
		)
	}

	// If ATS is explicitly specified (including empty), requested tenant must be in the set.
	if explicitATS {
		found := false
		for _, t := range auth.AuthorizedTenantSet {
			if strings.TrimSpace(t) == trimmed {
				found = true
				break
			}
		}
		if !found {
			return NewError(
				ErrorCodeUnauthorizedTenantInSet,
				fmt.Sprintf("Requested tenant %q is not in caller's Authorized Tenant Set (ATS)", trimmed),
				correlationID,
				403,
				false,
			)
		}
	} else {
		// Single-tenant mode: requested tenant must strictly match active tenant
		if trimmed != activeTenant {
			return NewError(
				ErrorCodeUnauthorizedTenantInSet,
				fmt.Sprintf("Cross-tenant access forbidden: requested tenant %q does not match active tenant %q", trimmed, activeTenant),
				correlationID,
				403,
				false,
			)
		}
	}

	return ValidateEnvironmentContext(auth, correlationID)
}

// ValidateMSSPTenantSet enforces that all requested tenants are within the Authorized Tenant Set.
// ADR-0008 approved decision D4: requested ⊆ authorized.
func ValidateMSSPTenantSet(requestedTenants []string, authorizedTenants []string, correlationID string) *ErrorEnvelope {
	if len(requestedTenants) == 0 {
		return NewError(
			ErrorCodeMissingTenant,
			"At least one tenant identifier must be requested",
			correlationID,
			400,
			false,
		)
	}

	authMap := make(map[string]bool)
	for _, at := range authorizedTenants {
		authMap[strings.TrimSpace(at)] = true
	}

	for _, rt := range requestedTenants {
		rtTrimmed := strings.TrimSpace(rt)
		if rtTrimmed == "" {
			return NewError(ErrorCodeMissingTenant, "Empty tenant ref in requested tenant set", correlationID, 400, false)
		}
		if rtTrimmed == "*" || rtTrimmed == "%" || strings.EqualFold(rtTrimmed, "all") {
			return NewError(ErrorCodeWildcardTenant, "Wildcards are forbidden in MSSP tenant set", correlationID, 400, false)
		}
		if !authMap[rtTrimmed] {
			return NewError(
				ErrorCodeUnauthorizedTenantInSet,
				"Requested tenant "+rtTrimmed+" is not in caller's Authorized Tenant Set",
				correlationID,
				403,
				false,
			)
		}
	}

	return nil
}

// SanitizeAssetForInspect creates a sanitized 200 OK stub when an asset exists within the caller's tenant
// but the caller lacks the specific asset read permission (Existence Oracle Elimination).
func SanitizeAssetForInspect(original *Asset) *Asset {
	if original == nil {
		return nil
	}
	stub := &Asset{
		ID:            original.ID,
		TenantID:      original.TenantID,
		EnvironmentID: original.EnvironmentID,
		Type:          original.Type,
		Name:          original.Name,
		DisplayName:   original.DisplayName,
		Description:   "", // Redacted
		Tags:          []string{},
		Owner: Owner{
			OwnerID:     "redacted",
			OwnerName:   "redacted",
			OwnerType:   "unknown",
			IsUnknown:   true,
			DisplayName: "owner unknown",
		},
		Contributors: []string{},
		Version: VersionInfo{
			VersionID:   original.Version.VersionID,
			SemVer:      original.Version.SemVer,
			CreatedAt:   original.Version.CreatedAt,
			IsImmutable: original.Version.IsImmutable,
		},
		LifecycleState:     original.LifecycleState,
		FunctionalState:    FunctionalStatePermissionFiltered,
		DeliveryMode:       original.DeliveryMode,
		ExecutionClass:     original.ExecutionClass,
		RiskClassification: original.RiskClassification,
		IsAIPowered:        original.IsAIPowered,
		HasNonAIFallback:   original.HasNonAIFallback,
		Parameters:         []Parameter{},
		Dependencies:       []Dependency{},
		Consumers:          []Consumer{},
		Supersession: Supersession{
			IsSuperseded: original.Supersession.IsSuperseded,
		},
		Provenance: Provenance{
			CreatedAt: original.Provenance.CreatedAt,
			UpdatedAt: original.Provenance.UpdatedAt,
		},
		AuditTrail: []AuditRecord{},
		CreatedAt:  original.CreatedAt,
		UpdatedAt:  original.UpdatedAt,
	}
	return stub
}
