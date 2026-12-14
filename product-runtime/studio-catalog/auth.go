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
	PermStudioRuntimeHealthReport   = "perm.studio.runtime-health.report"
	PermStudioToolInvoke            = "perm.studio.tool.invoke"
	PermStudioToolSensitiveInvoke   = "perm.studio.tool.sensitive-invoke"
	PermStudioToolCallRead          = "perm.studio.tool-call.read"
	PermStudioToolCallCancel        = "perm.studio.tool-call.cancel"
	PermStudioToolCallReconcile     = "perm.studio.tool-call.reconcile"
)

// AuthContext holds caller identity, tenant/environment authorization context, and permissions.
type AuthContext struct {
	PrincipalID            string          `json:"principal_id"`
	TenantID               string          `json:"tenant_id"`
	EnvironmentID          string          `json:"environment_id,omitempty"`
	AuthorizedTenantSet    []string        `json:"authorized_tenant_set"`             // ATS for MSSP aggregation
	AuthorizedEnvironments []string        `json:"authorized_environments,omitempty"` // Explicit allowed environments for caller
	Permissions            map[string]bool `json:"permissions"`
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
		ac.AuthorizedEnvironments = cloneStrings(authorizedEnvs)
	}
	return ac
}

// NewAuthContext constructs an AuthContext with normalized permissions.
func NewAuthContext(principalID, tenantID string, authorizedTenants []string, permissions ...string) AuthContext {
	perms := make(map[string]bool)
	for _, p := range permissions {
		perms[strings.TrimSpace(p)] = true
	}
	return AuthContext{
		PrincipalID:         principalID,
		TenantID:            tenantID,
		AuthorizedTenantSet: authorizedTenants,
		Permissions:         perms,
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

	case PermCmdrStudioVersionRead:
		return "perm.studio.version.read"
	case "perm.studio.version.read":
		return PermCmdrStudioVersionRead
	case PermCmdrStudioVersionManage:
		return "perm.studio.version.manage"
	case "perm.studio.version.manage":
		return PermCmdrStudioVersionManage

	case PermStudioArtifactManage:
		return "perm.cmdr-studio.artifact.manage"
	case "perm.cmdr-studio.artifact.manage":
		return PermStudioArtifactManage

	case PermStudioRuntimeHealthReport:
		return "perm.cmdr-studio.runtime-health.report"
	case "perm.cmdr-studio.runtime-health.report":
		return PermStudioRuntimeHealthReport

	case PermStudioToolInvoke:
		return "perm.cmdr-studio.tool.invoke"
	case "perm.cmdr-studio.tool.invoke":
		return PermStudioToolInvoke

	case PermStudioToolSensitiveInvoke:
		return "perm.cmdr-studio.tool.sensitive-invoke"
	case "perm.cmdr-studio.tool.sensitive-invoke":
		return PermStudioToolSensitiveInvoke

	case PermStudioToolCallRead:
		return "perm.cmdr-studio.tool-call.read"
	case "perm.cmdr-studio.tool-call.read":
		return PermStudioToolCallRead

	case PermStudioToolCallCancel:
		return "perm.cmdr-studio.tool-call.cancel"
	case "perm.cmdr-studio.tool-call.cancel":
		return PermStudioToolCallCancel

	case PermStudioToolCallReconcile:
		return "perm.cmdr-studio.tool-call.reconcile"
	case "perm.cmdr-studio.tool-call.reconcile":
		return PermStudioToolCallReconcile

	default:
		return ""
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
	for _, ae := range auth.AuthorizedEnvironments {
		trimmed := strings.TrimSpace(ae)
		if trimmed == "" || isWildcardScopeSelector(trimmed) || hasControlRune(ae) {
			return NewError(ErrorCodeCrossScopeBlocked, "Wildcard, blank, or invalid authorized_environments entry is forbidden (cross-scope-blocked)", correlationID, 403, false)
		}
	}
	if env != "" && len(auth.AuthorizedEnvironments) > 0 && !containsTrimmed(auth.AuthorizedEnvironments, env) {
		return NewError(ErrorCodeCrossScopeBlocked, "Active environment is not authorized for caller (cross-scope-blocked)", correlationID, 403, false)
	}
	return nil
}

// EnvironmentVisibleToCaller is the single Studio environment visibility policy (AUDIT-A).
// Objects without an environment binding are tenant-scoped and remain visible within the validated tenant.
// An environment-scoped object is visible only when it matches the caller's active environment (when set)
// and belongs to the caller's AuthorizedEnvironments (when set). A caller with neither an active nor an
// authorized environment cannot see environment-scoped objects (no implicit wildcard default).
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
	if len(auth.AuthorizedEnvironments) > 0 {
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

	// If ATS is present, active tenant must be in the ATS
	if len(auth.AuthorizedTenantSet) > 0 {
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

	// If ATS is specified, requested tenant must be in the set
	if len(auth.AuthorizedTenantSet) > 0 {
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
