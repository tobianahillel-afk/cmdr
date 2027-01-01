package studiocatalog

import (
	"context"
	"crypto/subtle"
	"errors"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	contextenvelope "github.com/tobianahillel-afk/cmdr/product-runtime/context-envelope"
)

// RuntimeReconcilerRequestResolver extracts a server-verified runtime reconciler identity
// from an authenticated HTTP request (STD-07). Client-supplied body/header fields NEVER self-declare authority.
type RuntimeReconcilerRequestResolver func(r *http.Request, auth AuthContext) (AuthenticatedRuntimeReconciler, bool)

// RuntimeHealthReporterRequestResolver extracts a server-verified runtime health reporter identity
// from an authenticated HTTP request (STD-09). Client-supplied body/header fields NEVER self-declare authority.
type RuntimeHealthReporterRequestResolver func(r *http.Request, auth AuthContext) (AuthenticatedRuntimeHealthReporter, bool)

// StudioHTTPConfig wires the fail-closed server-authorized CMDR Studio HTTP/HTML host:
//   - GET /studio/library[/{asset_id}|/{kind}/{asset_id}], POST /studio/library/{validate-metadata,metadata,assign-owner,supersede,clone-prep}
//   - GET /studio/tools[/{tool_id}], POST /studio/tools/{create,update,validate,runtime-availability}
//   - POST /studio/tools/inputs/{validate,prepare}
//   - POST /studio/tools/outputs/{register,evaluate,explain-error,consumer-link}
//   - POST /studio/tools/eligibility
//   - POST /studio/tools/dependencies/{validate,bind,refresh}
//   - GET /studio/tool-calls[/{call_id}], POST /studio/tool-calls/{prepare,submit,cancel,handoff}
//   - GET /studio/control-room, POST /studio/control-room/reconcile
//
// Permanent REQ-PROD-006 guard: ANY path suffix or JSON/form action/verb equal to
// invoke, execute, run, call, or trigger is rejected with HTTP 400 execution-blocked.
type StudioHTTPConfig struct {
	Sessions                      StudioSessionResolver
	LibraryFacade                 *LibraryCatalogFacade
	CatalogSvc                    *DefaultCatalogService
	ToolStore                     ToolStore
	ToolSvc                       *DefaultToolService
	ToolInputSvc                  *DefaultToolInputService
	ToolOutputSvc                 *DefaultToolOutputService
	EligibilitySvc                *EligibilityService
	DependencySvc                 *DependencyBoundaryService
	ToolCallSvc                   *ToolCallService
	ToolVersionSvc                *ToolVersionService
	SkillSvc                      *SkillService
	SkillCompositionSvc           *SkillCompositionService
	SkillIOSvc                    *SkillIOService
	SkillVersionSvc               *SkillVersionService
	SkillDiscoverySvc             *SkillDiscoveryService
	WorkflowGraphSvc              *WorkflowGraphService
	SubworkflowSvc                *SubworkflowCompositionService
	ReturnRouteAuthorizerResolver SkillReturnAuthorizerResolver
	RuntimeReconcilerResolver     RuntimeReconcilerRequestResolver
	RuntimeHealthReporterResolver RuntimeHealthReporterRequestResolver
	CSRFSecret                    []byte
	Now                           func() time.Time
}

type studioHTTPHandler struct {
	cfg        StudioHTTPConfig
	csrfSecret []byte
	now        func() time.Time
}

// NewStudioHTTPHandler constructs the fail-closed server-authorized CMDR Studio HTTP/HTML handler.
func NewStudioHTTPHandler(cfg StudioHTTPConfig) (http.Handler, error) {
	if cfg.Sessions == nil || cfg.LibraryFacade == nil || cfg.CatalogSvc == nil ||
		cfg.ToolStore == nil || cfg.ToolSvc == nil || cfg.ToolInputSvc == nil ||
		cfg.ToolOutputSvc == nil || cfg.EligibilitySvc == nil ||
		cfg.DependencySvc == nil || cfg.ToolCallSvc == nil {
		return nil, errors.New("studio HTTP handler requires all canonical CMDR Studio services and sessions")
	}
	if len(cfg.CSRFSecret) < 32 {
		return nil, errors.New("studio HTTP handler requires CSRF secret >= 32 bytes")
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	if cfg.ToolVersionSvc == nil {
		vSvc := NewToolVersionService(cfg.ToolStore, cfg.ToolSvc, cfg.DependencySvc).WithClock(nowFn)
		if cfg.ToolCallSvc != nil {
			vSvc.WithToolCallStore(cfg.ToolCallSvc.store)
		}
		if cfg.ToolOutputSvc != nil {
			vSvc.WithOutputContractStore(cfg.ToolOutputSvc.contracts)
		}
		if cfg.SkillSvc != nil {
			vSvc.WithSkillStore(cfg.SkillSvc.store)
		}
		cfg.ToolVersionSvc = vSvc
	}
	if cfg.SkillCompositionSvc == nil && cfg.SkillSvc != nil {
		cfg.SkillCompositionSvc = NewSkillCompositionService(cfg.SkillSvc.store, cfg.ToolStore, cfg.DependencySvc).
			WithToolVersionService(cfg.ToolVersionSvc).
			WithClock(nowFn)
	}
	if cfg.SkillIOSvc == nil && cfg.SkillSvc != nil {
		var outStore ToolOutputContractStore
		if cfg.ToolOutputSvc != nil {
			outStore = cfg.ToolOutputSvc.contracts
		}
		var secAuth SecretReferenceAuthorizer
		if cfg.ToolInputSvc != nil {
			secAuth = cfg.ToolInputSvc.secretReferenceAuthorizer()
		}
		cfg.SkillIOSvc = NewSkillIOService(cfg.SkillSvc.store, cfg.ToolStore, outStore, secAuth).WithClock(nowFn)
	}
	if cfg.SkillVersionSvc == nil && cfg.SkillSvc != nil {
		sv := NewSkillVersionService(cfg.SkillSvc.store, cfg.ToolStore, cfg.DependencySvc).
			WithSkillCompositionService(cfg.SkillCompositionSvc).
			WithSkillIOService(cfg.SkillIOSvc).
			WithClock(nowFn)
		if cfg.ToolOutputSvc != nil {
			sv.WithOutputContractStore(cfg.ToolOutputSvc.contracts)
		}
		cfg.SkillVersionSvc = sv
	}
	h := &studioHTTPHandler{
		cfg:        cfg,
		csrfSecret: append([]byte(nil), cfg.CSRFSecret...),
		now:        nowFn,
	}
	if h.cfg.SkillDiscoverySvc == nil && h.cfg.SkillSvc != nil {
		linkStore := NewInMemorySkillLinkStore()
		if h.cfg.SkillVersionSvc != nil && h.cfg.SkillVersionSvc.linkStore == nil {
			h.cfg.SkillVersionSvc.WithSkillLinkStore(linkStore)
		}
		sd := NewSkillDiscoveryService(h.cfg.SkillSvc.store, linkStore, h.cfg.ToolStore).
			WithEligibilityService(h.cfg.EligibilitySvc).
			WithSkillCompositionService(h.cfg.SkillCompositionSvc).
			WithSkillVersionService(h.cfg.SkillVersionSvc).
			WithDependencyBoundaryService(h.cfg.DependencySvc).
			WithCatalogStore(h.cfg.CatalogSvc.store).
			WithToolCallStore(h.cfg.ToolCallSvc.store).
			WithClock(nowFn).
			WithConsumerReturnAuthorizerResolver(func(ctx context.Context, auth AuthContext, envRef string) (contextenvelope.ReturnRouteAuthorizer, *contextenvelope.RouteRegistry) {
				if h.cfg.ReturnRouteAuthorizerResolver != nil {
					return h.cfg.ReturnRouteAuthorizerResolver(ctx, auth, envRef)
				}
				return nil, nil
			})
		h.cfg.SkillDiscoverySvc = sd
	}
	if h.cfg.WorkflowGraphSvc == nil {
		var skStore SkillStore
		if h.cfg.SkillSvc != nil {
			skStore = h.cfg.SkillSvc.store
		}
		wg := NewWorkflowGraphService(NewInMemoryWorkflowGraphStore(), h.cfg.ToolStore, skStore).
			WithCatalogStore(h.cfg.CatalogSvc.store).
			WithToolCallStore(h.cfg.ToolCallSvc.store).
			WithClock(nowFn).
			WithConsumerReturnAuthorizerResolver(func(ctx context.Context, auth AuthContext, envRef string) (contextenvelope.ReturnRouteAuthorizer, *contextenvelope.RouteRegistry) {
				if h.cfg.ReturnRouteAuthorizerResolver != nil {
					return h.cfg.ReturnRouteAuthorizerResolver(ctx, auth, envRef)
				}
				return nil, nil
			})
		h.cfg.WorkflowGraphSvc = wg
	}
	if h.cfg.SubworkflowSvc == nil {
		var skStore SkillStore
		if h.cfg.SkillSvc != nil {
			skStore = h.cfg.SkillSvc.store
		}
		var wfStore WorkflowGraphStore
		if h.cfg.WorkflowGraphSvc != nil {
			wfStore = h.cfg.WorkflowGraphSvc.Store()
		}
		sw := NewSubworkflowCompositionService(NewInMemorySubworkflowRefStore(), wfStore).
			WithCatalogStore(h.cfg.CatalogSvc.store).
			WithToolStore(h.cfg.ToolStore).
			WithSkillStore(skStore).
			WithToolCallStore(h.cfg.ToolCallSvc.store).
			WithClock(nowFn).
			WithConsumerReturnAuthorizerResolver(func(ctx context.Context, auth AuthContext, envRef string) (contextenvelope.ReturnRouteAuthorizer, *contextenvelope.RouteRegistry) {
				if h.cfg.ReturnRouteAuthorizerResolver != nil {
					return h.cfg.ReturnRouteAuthorizerResolver(ctx, auth, envRef)
				}
				return nil, nil
			})
		if h.cfg.ToolOutputSvc != nil {
			sw.WithOutputContractStore(h.cfg.ToolOutputSvc.contracts)
		}
		h.cfg.SubworkflowSvc = sw
	}
	if h.cfg.SubworkflowSvc != nil && h.cfg.ToolOutputSvc != nil && h.cfg.SubworkflowSvc.outputContractStore == nil {
		h.cfg.SubworkflowSvc.WithOutputContractStore(h.cfg.ToolOutputSvc.contracts)
	}
	if h.cfg.WorkflowGraphSvc != nil && h.cfg.SubworkflowSvc != nil {
		h.cfg.WorkflowGraphSvc.WithSubworkflowCompositionService(h.cfg.SubworkflowSvc)
	}
	return h, nil
}

func studioEntryAllowsGET(entry contextenvelope.RouteEntry) bool {
	for _, m := range entry.Methods {
		if strings.EqualFold(m, http.MethodGet) {
			return true
		}
	}
	return false
}

func isSyntacticallySafeStudioReturnPath(raw string) bool {
	raw = strings.TrimSpace(raw)
	if raw == "" || !strings.HasPrefix(raw, "/") || strings.HasPrefix(raw, "//") ||
		strings.Contains(raw, "..") || strings.ContainsAny(raw, "\r\n\x00\\?") || len(raw) > 256 {
		return false
	}
	_, blocked := studioPathBlockedExecutionVerb(raw)
	return !blocked
}

// authorizeReturnPath enforces server-side GET-route and owner-authority verification for ?return= and _return (F06).
func (h *studioHTTPHandler) authorizeReturnPath(ctx context.Context, auth AuthContext, raw string) string {
	raw = strings.TrimSpace(raw)
	if !isSyntacticallySafeStudioReturnPath(raw) {
		return ""
	}
	var skillStore SkillStore
	if h.cfg.SkillSvc != nil {
		skillStore = h.cfg.SkillSvc.store
	}
	var wfStore WorkflowGraphStore
	if h.cfg.WorkflowGraphSvc != nil {
		wfStore = h.cfg.WorkflowGraphSvc.Store()
	}
	if entry, rest, ok := studioRegistry.Lookup(raw); ok && entry.SurfaceKind == contextenvelope.SurfaceMountedHTTP && studioEntryAllowsGET(entry) {
		if entry.Path == "/studio/library" && len(rest) == 2 && !IsValidAssetKind(AssetKind(rest[0])) {
			return ""
		}
		prodRoot, col, refs, refOK := contextenvelope.ExtractReturnRouteRefs(raw)
		if !refOK {
			return ""
		}
		studioAuth := NewStudioReturnRouteAuthorizer(auth, h.cfg.CatalogSvc.store, h.cfg.ToolStore, h.cfg.ToolCallSvc.store).
			WithSkillStore(skillStore).
			WithWorkflowGraphStore(wfStore)
		dec, err := studioAuth.AuthorizeReturnRoute(ctx, contextenvelope.ReturnRouteAuthRequest{
			ReturnOrigin:       raw,
			ProductRoot:        prodRoot,
			Collection:         col,
			EmbeddedObjectRefs: refs,
			TenantRef:          auth.TenantID,
			EnvironmentRef:     auth.EnvironmentID,
		})
		if err != nil || !dec.Allowed {
			return ""
		}
		return raw
	}
	if h.cfg.ReturnRouteAuthorizerResolver == nil {
		return ""
	}
	foreignAuth, reg := h.cfg.ReturnRouteAuthorizerResolver(ctx, auth, auth.EnvironmentID)
	if foreignAuth == nil {
		return ""
	}
	if raw == "/cmdr" {
		if authorizeStudioCallerScope(auth, auth.TenantID, auth.EnvironmentID) {
			return "/cmdr"
		}
		return ""
	}
	if reg == nil {
		return ""
	}
	entry, _, ok := reg.Lookup(raw)
	if !ok || entry.SurfaceKind != contextenvelope.SurfaceMountedHTTP || !studioEntryAllowsGET(entry) {
		return ""
	}
	prodRoot, col, refs, refOK := contextenvelope.ExtractReturnRouteRefs(raw)
	if !refOK {
		return ""
	}
	dec, err := foreignAuth.AuthorizeReturnRoute(ctx, contextenvelope.ReturnRouteAuthRequest{
		ReturnOrigin:       raw,
		ProductRoot:        prodRoot,
		Collection:         col,
		EmbeddedObjectRefs: refs,
		TenantRef:          auth.TenantID,
		EnvironmentRef:     auth.EnvironmentID,
	})
	if err != nil || !dec.Allowed {
		return ""
	}
	return raw
}

func maskSensitiveParameters(params []Parameter) {
	for i := range params {
		if params[i].DefaultValue == nil {
			continue
		}
		if NormalizeFunctionalType(params[i].Type) == FunctionalTypeSecretRef || looksLikeSensitiveParamName(params[i].Name) {
			params[i].DefaultValue = "***"
		}
	}
}

func maskSensitiveInputContract(c *ToolInputContract) *ToolInputContract {
	if c == nil {
		return nil
	}
	cp := c.Clone()
	for i := range cp.Parameters {
		if cp.Parameters[i].DefaultValue == nil {
			continue
		}
		if NormalizeFunctionalType(string(cp.Parameters[i].FunctionalType)) == FunctionalTypeSecretRef || cp.Parameters[i].IsSensitive || looksLikeSensitiveParamName(cp.Parameters[i].Name) {
			cp.Parameters[i].DefaultValue = "***"
		}
	}
	return cp
}

func sanitizeToolForHTTP(t *ToolDefinition) *ToolDefinition {
	if t == nil {
		return nil
	}
	cp := t.Clone()
	cp.Owner.Normalize()
	maskSensitiveParameters(cp.Parameters)
	maskSensitiveParameters(cp.OutputParameters)
	for i := range cp.Operations {
		maskSensitiveParameters(cp.Operations[i].Parameters)
		maskSensitiveParameters(cp.Operations[i].OutputParameters)
	}
	if cp.InputContract != nil {
		cp.InputContract = maskSensitiveInputContract(cp.InputContract)
	}
	return cp
}

func sanitizeAssetForHTTP(a *Asset) *Asset {
	if a == nil {
		return nil
	}
	cp := a.Clone()
	cp.Owner.Normalize()
	maskSensitiveParameters(cp.Parameters)
	return cp
}

func resolveValidatedStudioEnv(auth AuthContext, rawEnv, corrID string) (string, *ErrorEnvelope) {
	envID := strings.TrimSpace(rawEnv)
	if envID == "" {
		envID = strings.TrimSpace(auth.EnvironmentID)
	}
	if envID != "" && !EnvironmentVisibleToCaller(auth, envID) {
		return "", NewError(ErrorCodeCrossScopeBlocked, "requested environment is not authorized for caller (cross-scope-blocked)", corrID, http.StatusForbidden, false)
	}
	return envID, nil
}

func studioWantsJSON(r *http.Request) bool {
	acc := strings.ToLower(r.Header.Get("Accept"))
	return strings.Contains(acc, "application/json") && !strings.Contains(acc, "text/html")
}

func studioWantsHTMLPost(r *http.Request, uiFlow string) bool {
	if r == nil {
		return false
	}
	acc := strings.ToLower(r.Header.Get("Accept"))
	if strings.Contains(acc, "application/json") && !strings.Contains(acc, "text/html") {
		return false
	}
	if strings.Contains(acc, "text/html") {
		return true
	}
	return uiFlow == "prg"
}

func isValidStudioRedirectVersion(v string) bool {
	if len(v) == 0 || len(v) > 256 || strings.ContainsAny(v, "\x00\r\n \t/?#\\") {
		return false
	}
	return isStrictPinnedSkillSemVer(v)
}

func buildStudioRedirectURL(basePath string, meta studioFormMeta, notice string) string {
	q := url.Values{}
	if isSyntacticallySafeStudioReturnPath(meta.retPath) {
		q.Set("return", strings.TrimSpace(meta.retPath))
	}
	if basePath == "/studio/library" && meta.kind != "" && IsValidAssetKind(AssetKind(meta.kind)) {
		q.Set("kind", meta.kind)
	}
	if basePath == "/studio/skills" && meta.state != "" && SkillFunctionalState(meta.state).IsValid() {
		q.Set("state", meta.state)
	}
	if basePath == "/studio/workflows" && meta.state != "" && WorkflowGraphState(meta.state).IsValid() {
		q.Set("state", meta.state)
	}
	if (strings.HasPrefix(basePath, "/studio/tools/") || strings.HasPrefix(basePath, "/studio/skills/") || strings.HasPrefix(basePath, "/studio/workflows/")) && isValidStudioRedirectVersion(meta.version) {
		q.Set("version", meta.version)
	}
	if _, ok := studioNoticeMessages[notice]; ok {
		q.Set("notice", notice)
	}
	if enc := q.Encode(); enc != "" {
		return basePath + "?" + enc
	}
	return basePath
}

func studioCollectionRootForPath(p string) string {
	switch {
	case strings.HasPrefix(p, "/studio/tools"):
		return "/studio/tools"
	case strings.HasPrefix(p, "/studio/tool-calls"):
		return "/studio/tool-calls"
	case strings.HasPrefix(p, "/studio/skills"):
		return "/studio/skills"
	case strings.HasPrefix(p, "/studio/workflows"):
		return "/studio/workflows"
	case strings.HasPrefix(p, "/studio/control-room"):
		return "/studio/control-room"
	default:
		return "/studio/library"
	}
}

func studioFallbackPathForRoute(p string, meta studioFormMeta) string {
	switch {
	case strings.HasPrefix(p, "/studio/library"):
		if meta.refID != "" && validateStoreIdentifier(meta.refID, "asset_id") == nil {
			if meta.kind != "" && IsValidAssetKind(AssetKind(meta.kind)) {
				return "/studio/library/" + meta.kind + "/" + meta.refID
			}
			return "/studio/library/" + meta.refID
		}
		return "/studio/library"
	case strings.HasPrefix(p, "/studio/tools"):
		if meta.refID != "" && validateStoreIdentifier(meta.refID, "tool_id") == nil {
			return "/studio/tools/" + meta.refID
		}
		return "/studio/tools"
	case strings.HasPrefix(p, "/studio/tool-calls"):
		if meta.refID != "" && validateStoreIdentifier(meta.refID, "call_id") == nil {
			return "/studio/tool-calls/" + meta.refID
		}
		return "/studio/tool-calls"
	case strings.HasPrefix(p, "/studio/skills"):
		if meta.refID != "" && validateStoreIdentifier(meta.refID, "skill_id") == nil {
			return "/studio/skills/" + meta.refID
		}
		return "/studio/skills"
	case strings.HasPrefix(p, "/studio/workflows"):
		if meta.refID != "" && validateStoreIdentifier(meta.refID, "workflow_id") == nil {
			return "/studio/workflows/" + meta.refID
		}
		return "/studio/workflows"
	case strings.HasPrefix(p, "/studio/control-room"):
		return "/studio/control-room"
	default:
		return "/studio/library"
	}
}

func writeStudioPostSuccess(w http.ResponseWriter, r *http.Request, meta studioFormMeta, jsonStatus int, jsonPayload any, targetPath, notice string) {
	if studioWantsHTMLPost(r, meta.uiFlow) {
		loc := buildStudioRedirectURL(targetPath, meta, notice)
		w.Header().Set("Location", loc)
		writeStudioHTML(w, http.StatusSeeOther, wrapStudioHTMLDoc("CMDR Studio — Updated", `<main><section data-ui-redirect="true" role="status"><a href="`+escStudio(loc)+`">Continue to CMDR Studio</a></section></main>`))
		return
	}
	writeStudioJSON(w, jsonStatus, jsonPayload)
}

func writeStudioPostError(w http.ResponseWriter, r *http.Request, auth AuthContext, meta studioFormMeta, env *ErrorEnvelope, fallbackPath string) {
	if studioWantsHTMLPost(r, meta.uiFlow) {
		st := http.StatusBadRequest
		if env != nil && env.HTTPStatus != 0 {
			st = env.HTTPStatus
		}
		safeFallback := fallbackPath
		if st == http.StatusForbidden || st == http.StatusNotFound {
			safeFallback = studioCollectionRootForPath(fallbackPath)
		}
		backURL := buildStudioRedirectURL(safeFallback, meta, "")
		writeStudioHTML(w, st, renderStudioPostErrorHTML(auth, env, backURL, meta.retPath))
		return
	}
	writeStudioErrorEnvelope(w, env)
}

func studioPathBlockedExecutionVerb(p string) (string, bool) {
	if !strings.HasPrefix(p, "/studio/") {
		return "", false
	}
	trimmed := strings.TrimSuffix(p, "/")
	idx := strings.LastIndex(trimmed, "/")
	if idx < 0 || idx+1 >= len(trimmed) {
		return "", false
	}
	return isStudioBlockedExecutionVerb(trimmed[idx+1:])
}

func mapStudioErrToEnvelope(err error) *ErrorEnvelope {
	if err == nil {
		return nil
	}
	var env *ErrorEnvelope
	if errors.As(err, &env) && env != nil {
		return env
	}
	corr := GenerateCorrelationID()
	switch {
	case errors.Is(err, ErrExecutionBlocked):
		return NewExecutionBlockedError("execution", corr)
	case errors.Is(err, ErrConcurrencyConflict):
		return NewConcurrencyConflictError("studio-object", corr)
	case errors.Is(err, ErrAssetNotFound):
		return NewError(ErrorCodeAssetNotFound, "resource not found", corr, http.StatusNotFound, false)
	case errors.Is(err, ErrAssetAlreadyExists), errors.Is(err, ErrToolAlreadyExists):
		return NewError(ErrorCodeAssetAlreadyExists, "resource already exists", corr, http.StatusConflict, false)
	case errors.Is(err, ErrImmutableAssetMutation):
		return NewError(ErrorCodeImmutableAssetMutation, "immutable resource cannot be mutated", corr, http.StatusBadRequest, false)
	case errors.Is(err, ErrRestrictedInput), errors.Is(err, ErrCrossScopeBlocked):
		return NewError(ErrorCodePermissionDenied, "permission denied", corr, http.StatusForbidden, false)
	default:
		return NewError(ErrorCodeInvalidInput, "invalid request", corr, http.StatusBadRequest, false)
	}
}

func (h *studioHTTPHandler) invokeServiceBlockedVerb(ctx context.Context, auth AuthContext, verb string, path string) *ErrorEnvelope {
	var err error
	if strings.HasPrefix(path, "/studio/tools/versions/") && h.cfg.ToolVersionSvc != nil {
		switch verb {
		case "invoke":
			err = h.cfg.ToolVersionSvc.Invoke(ctx, auth, nil)
		case "execute":
			err = h.cfg.ToolVersionSvc.Execute(ctx, auth, nil)
		case "run":
			err = h.cfg.ToolVersionSvc.Run(ctx, auth, nil)
		case "call":
			err = h.cfg.ToolVersionSvc.Call(ctx, auth, nil)
		case "trigger":
			err = h.cfg.ToolVersionSvc.Trigger(ctx, auth, nil)
		default:
			err = NewExecutionBlockedError(verb, GenerateCorrelationID())
		}
		return mapStudioErrToEnvelope(err)
	}
	if strings.HasPrefix(path, "/studio/skills/composition/") && h.cfg.SkillCompositionSvc != nil {
		switch verb {
		case "invoke":
			err = h.cfg.SkillCompositionSvc.Invoke(ctx, auth, nil)
		case "execute":
			err = h.cfg.SkillCompositionSvc.Execute(ctx, auth, nil)
		case "run":
			err = h.cfg.SkillCompositionSvc.Run(ctx, auth, nil)
		case "call":
			err = h.cfg.SkillCompositionSvc.Call(ctx, auth, nil)
		case "trigger":
			err = h.cfg.SkillCompositionSvc.Trigger(ctx, auth, nil)
		default:
			err = NewExecutionBlockedError(verb, GenerateCorrelationID())
		}
		return mapStudioErrToEnvelope(err)
	}
	if strings.HasPrefix(path, "/studio/skills/io/") && h.cfg.SkillIOSvc != nil {
		switch verb {
		case "invoke":
			err = h.cfg.SkillIOSvc.Invoke(ctx, auth, nil)
		case "execute":
			err = h.cfg.SkillIOSvc.Execute(ctx, auth, nil)
		case "run":
			err = h.cfg.SkillIOSvc.Run(ctx, auth, nil)
		case "call":
			err = h.cfg.SkillIOSvc.Call(ctx, auth, nil)
		case "trigger":
			err = h.cfg.SkillIOSvc.Trigger(ctx, auth, nil)
		default:
			err = NewExecutionBlockedError(verb, GenerateCorrelationID())
		}
		return mapStudioErrToEnvelope(err)
	}
	if (strings.HasPrefix(path, "/studio/skills/discovery/") || strings.HasPrefix(path, "/studio/skills/links/")) && h.cfg.SkillDiscoverySvc != nil {
		switch verb {
		case "invoke":
			err = h.cfg.SkillDiscoverySvc.Invoke(ctx, auth, nil)
		case "execute":
			err = h.cfg.SkillDiscoverySvc.Execute(ctx, auth, nil)
		case "run":
			err = h.cfg.SkillDiscoverySvc.Run(ctx, auth, nil)
		case "call":
			err = h.cfg.SkillDiscoverySvc.Call(ctx, auth, nil)
		case "trigger":
			err = h.cfg.SkillDiscoverySvc.Trigger(ctx, auth, nil)
		default:
			err = NewExecutionBlockedError(verb, GenerateCorrelationID())
		}
		return mapStudioErrToEnvelope(err)
	}
	if strings.HasPrefix(path, "/studio/skills/versions/") && h.cfg.SkillVersionSvc != nil {
		switch verb {
		case "invoke":
			err = h.cfg.SkillVersionSvc.Invoke(ctx, auth, nil)
		case "execute":
			err = h.cfg.SkillVersionSvc.Execute(ctx, auth, nil)
		case "run":
			err = h.cfg.SkillVersionSvc.Run(ctx, auth, nil)
		case "call":
			err = h.cfg.SkillVersionSvc.Call(ctx, auth, nil)
		case "trigger":
			err = h.cfg.SkillVersionSvc.Trigger(ctx, auth, nil)
		default:
			err = NewExecutionBlockedError(verb, GenerateCorrelationID())
		}
		return mapStudioErrToEnvelope(err)
	}
	if strings.HasPrefix(path, "/studio/workflows/subworkflows/") && h.cfg.SubworkflowSvc != nil {
		switch verb {
		case "invoke":
			err = h.cfg.SubworkflowSvc.Invoke(ctx, auth, nil)
		case "execute":
			err = h.cfg.SubworkflowSvc.Execute(ctx, auth, nil)
		case "run":
			err = h.cfg.SubworkflowSvc.Run(ctx, auth, nil)
		case "call":
			err = h.cfg.SubworkflowSvc.Call(ctx, auth, nil)
		case "trigger":
			err = h.cfg.SubworkflowSvc.Trigger(ctx, auth, nil)
		default:
			err = NewExecutionBlockedError(verb, GenerateCorrelationID())
		}
		return mapStudioErrToEnvelope(err)
	}
	if strings.HasPrefix(path, "/studio/workflows") && h.cfg.WorkflowGraphSvc != nil {
		switch verb {
		case "invoke":
			err = h.cfg.WorkflowGraphSvc.Invoke(ctx, auth, nil)
		case "execute":
			err = h.cfg.WorkflowGraphSvc.Execute(ctx, auth, nil)
		case "run":
			err = h.cfg.WorkflowGraphSvc.Run(ctx, auth, nil)
		case "call":
			err = h.cfg.WorkflowGraphSvc.Call(ctx, auth, nil)
		case "trigger":
			err = h.cfg.WorkflowGraphSvc.Trigger(ctx, auth, nil)
		default:
			err = NewExecutionBlockedError(verb, GenerateCorrelationID())
		}
		return mapStudioErrToEnvelope(err)
	}
	if strings.HasPrefix(path, "/studio/skills") && h.cfg.SkillSvc != nil {
		switch verb {
		case "invoke":
			err = h.cfg.SkillSvc.Invoke(ctx, auth, nil)
		case "execute":
			err = h.cfg.SkillSvc.Execute(ctx, auth, nil)
		case "run":
			err = h.cfg.SkillSvc.Run(ctx, auth, nil)
		case "call":
			err = h.cfg.SkillSvc.Call(ctx, auth, nil)
		case "trigger":
			err = h.cfg.SkillSvc.Trigger(ctx, auth, nil)
		default:
			err = NewExecutionBlockedError(verb, GenerateCorrelationID())
		}
		return mapStudioErrToEnvelope(err)
	}
	switch verb {
	case "invoke":
		err = h.cfg.CatalogSvc.Invoke(ctx, auth, nil)
	case "execute":
		err = h.cfg.ToolSvc.Execute(ctx, &auth, "", nil)
	case "run":
		err = h.cfg.ToolCallSvc.Run(ctx, auth, nil)
	case "call":
		err = h.cfg.EligibilitySvc.Call(ctx, auth, nil)
	case "trigger":
		err = h.cfg.DependencySvc.Trigger(ctx, auth, nil)
	default:
		err = NewExecutionBlockedError(verb, GenerateCorrelationID())
	}
	return mapStudioErrToEnvelope(err)
}

func (h *studioHTTPHandler) rejectExecutionBlocked(w http.ResponseWriter, r *http.Request, ctx context.Context, auth AuthContext, verb string) {
	reqPath := ""
	if r != nil && r.URL != nil {
		reqPath = r.URL.Path
	}
	env := h.invokeServiceBlockedVerb(ctx, auth, verb, reqPath)
	if env == nil {
		env = NewExecutionBlockedError(verb, GenerateCorrelationID())
	}
	env.HTTPStatus = http.StatusBadRequest
	if studioWantsJSON(r) || (r.Method == http.MethodPost && !strings.Contains(strings.ToLower(r.Header.Get("Accept")), "text/html")) {
		writeStudioErrorEnvelope(w, env)
		return
	}
	writeStudioHTML(w, http.StatusBadRequest, renderStudioExecutionBlockedHTML(auth, verb, env.CorrelationID))
}

func (h *studioHTTPHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r == nil || r.URL == nil {
		writeStudioErrorEnvelope(w, NewError(ErrorCodeInvalidInput, "bad request", GenerateCorrelationID(), http.StatusBadRequest, false))
		return
	}
	p := r.URL.Path

	// Permanent REQ-PROD-006 pre-dispatch execution block across ALL 5 verbs on ANY /studio/**/{verb} path!
	if verb, blocked := studioPathBlockedExecutionVerb(p); blocked {
		ctx, auth, sErr := h.cfg.Sessions.ResolveStudioSession(r)
		if sErr != nil || ctx == nil || ctx.Err() != nil {
			writeStudioErrorEnvelope(w, NewError(ErrorCodePermissionDenied, "unauthorized", GenerateCorrelationID(), http.StatusUnauthorized, false))
			return
		}
		h.rejectExecutionBlocked(w, r, ctx, auth, verb)
		return
	}

	switch p {
	case "/studio/library/validate-metadata",
		"/studio/library/metadata",
		"/studio/library/assign-owner",
		"/studio/library/supersede",
		"/studio/library/clone-prep",
		"/studio/tools/create",
		"/studio/tools/update",
		"/studio/tools/validate",
		"/studio/tools/runtime-availability",
		"/studio/tools/versions/create",
		"/studio/tools/versions/compare",
		"/studio/tools/versions/compatibility",
		"/studio/tools/versions/deprecate",
		"/studio/tools/versions/supersede",
		"/studio/tools/versions/disable",
		"/studio/tools/versions/retire",
		"/studio/tools/inputs/validate",
		"/studio/tools/inputs/prepare",
		"/studio/tools/outputs/register",
		"/studio/tools/outputs/evaluate",
		"/studio/tools/outputs/explain-error",
		"/studio/tools/outputs/consumer-link",
		"/studio/tools/eligibility",
		"/studio/tools/dependencies/validate",
		"/studio/tools/dependencies/bind",
		"/studio/tools/dependencies/refresh",
		"/studio/tool-calls/prepare",
		"/studio/tool-calls/submit",
		"/studio/tool-calls/cancel",
		"/studio/tool-calls/handoff",
		"/studio/control-room/reconcile":
		h.servePost(w, r, p)
		return
	case "/studio/skills/create",
		"/studio/skills/update",
		"/studio/skills/version",
		"/studio/skills/validate",
		"/studio/skills/lifecycle",
		"/studio/skills/consumer-ref",
		"/studio/skills/composition/inspect",
		"/studio/skills/composition/validate",
		"/studio/skills/composition/update",
		"/studio/skills/io/inspect",
		"/studio/skills/io/validate",
		"/studio/skills/io/suggest",
		"/studio/skills/io/update",
		"/studio/skills/versions/create",
		"/studio/skills/versions/compare",
		"/studio/skills/versions/compatibility",
		"/studio/skills/versions/deprecate",
		"/studio/skills/versions/supersede",
		"/studio/skills/versions/disable",
		"/studio/skills/versions/retire",
		"/studio/skills/discovery/search",
		"/studio/skills/discovery/compatibility",
		"/studio/skills/links/list",
		"/studio/skills/links/create",
		"/studio/skills/links/revoke":
		h.serveSkillPost(w, r, p)
		return
	case "/studio/workflows/graphs/validate",
		"/studio/workflows/graphs/open-ref",
		"/studio/workflows/graphs/create",
		"/studio/workflows/graphs/update",
		"/studio/workflows/graphs/nodes/add",
		"/studio/workflows/graphs/nodes/remove",
		"/studio/workflows/graphs/nodes/disable",
		"/studio/workflows/graphs/edges/add",
		"/studio/workflows/graphs/edges/remove",
		"/studio/workflows/graphs/reorder",
		"/studio/workflows/graphs/supersede":
		h.serveWorkflowPost(w, r, p)
		return
	case "/studio/workflows/subworkflows/inspect",
		"/studio/workflows/subworkflows/list",
		"/studio/workflows/subworkflows/candidates",
		"/studio/workflows/subworkflows/validate",
		"/studio/workflows/subworkflows/open-ref",
		"/studio/workflows/subworkflows/add",
		"/studio/workflows/subworkflows/update",
		"/studio/workflows/subworkflows/remove",
		"/studio/workflows/subworkflows/contracts/register",
		"/studio/workflows/subworkflows/contracts/deprecate":
		h.serveSubworkflowPost(w, r, p)
		return
	}

	switch {
	case p == "/studio/library" || strings.HasPrefix(p, "/studio/library/") ||
		p == "/studio/tools" || strings.HasPrefix(p, "/studio/tools/") ||
		p == "/studio/tool-calls" || strings.HasPrefix(p, "/studio/tool-calls/") ||
		p == "/studio/control-room" ||
		p == "/studio/skills" || strings.HasPrefix(p, "/studio/skills/") ||
		p == "/studio/workflows" || strings.HasPrefix(p, "/studio/workflows/"):
		h.serveGet(w, r, p)
		return
	default:
		writeStudioErrorEnvelope(w, NewError(ErrorCodeAssetNotFound, "not found", GenerateCorrelationID(), http.StatusNotFound, false))
	}
}

func (h *studioHTTPHandler) serveGet(w http.ResponseWriter, r *http.Request, p string) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		writeStudioErrorEnvelope(w, NewError(ErrorCodeInvalidInput, "method not allowed", GenerateCorrelationID(), http.StatusMethodNotAllowed, false))
		return
	}
	if (r.Body != nil && r.Body != http.NoBody) || len(r.TransferEncoding) != 0 || len(r.URL.RawQuery) > 4096 {
		writeStudioErrorEnvelope(w, NewError(ErrorCodeInvalidInput, "bad request", GenerateCorrelationID(), http.StatusBadRequest, false))
		return
	}
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		writeStudioErrorEnvelope(w, NewError(ErrorCodeInvalidInput, "bad query", GenerateCorrelationID(), http.StatusBadRequest, false))
		return
	}
	for k, vs := range q {
		switch k {
		case "return", "q", "kind", "version", "compare_with", "state", "discovery_state", "pinned_version", "owner", "consumer", "risk", "availability", "has_non_ai_fallback_only", "include_deprecated", "notice":
			allowMulti := p == "/studio/skills" && (k == "state" || k == "discovery_state" || k == "risk")
			if len(vs) == 0 || (!allowMulti && len(vs) != 1) || (allowMulti && len(vs) > 8) {
				writeStudioErrorEnvelope(w, NewError(ErrorCodeInvalidInput, "invalid query", GenerateCorrelationID(), http.StatusBadRequest, false))
				return
			}
			for _, v := range vs {
				if len(v) > 256 || strings.ContainsAny(v, "\x00\r\n") {
					writeStudioErrorEnvelope(w, NewError(ErrorCodeInvalidInput, "invalid query", GenerateCorrelationID(), http.StatusBadRequest, false))
					return
				}
			}
			if k == "kind" && p != "/studio/library" {
				writeStudioErrorEnvelope(w, NewError(ErrorCodeInvalidInput, "invalid query", GenerateCorrelationID(), http.StatusBadRequest, false))
				return
			}
			if k == "q" && p != "/studio/library" && p != "/studio/skills" && p != "/studio/workflows" {
				writeStudioErrorEnvelope(w, NewError(ErrorCodeInvalidInput, "invalid query", GenerateCorrelationID(), http.StatusBadRequest, false))
				return
			}
			if k == "state" && p != "/studio/skills" && p != "/studio/workflows" {
				writeStudioErrorEnvelope(w, NewError(ErrorCodeInvalidInput, "invalid query", GenerateCorrelationID(), http.StatusBadRequest, false))
				return
			}
			if (k == "discovery_state" || k == "pinned_version" || k == "owner" || k == "risk" || k == "availability" || k == "has_non_ai_fallback_only" || k == "include_deprecated") && p != "/studio/skills" {
				writeStudioErrorEnvelope(w, NewError(ErrorCodeInvalidInput, "invalid query", GenerateCorrelationID(), http.StatusBadRequest, false))
				return
			}
			if k == "consumer" && p != "/studio/skills" && !strings.HasPrefix(p, "/studio/skills/") {
				writeStudioErrorEnvelope(w, NewError(ErrorCodeInvalidInput, "invalid query", GenerateCorrelationID(), http.StatusBadRequest, false))
				return
			}
			if k == "version" && !strings.HasPrefix(p, "/studio/tools/") && !strings.HasPrefix(p, "/studio/skills/") && !strings.HasPrefix(p, "/studio/workflows/") {
				writeStudioErrorEnvelope(w, NewError(ErrorCodeInvalidInput, "invalid query", GenerateCorrelationID(), http.StatusBadRequest, false))
				return
			}
			if k == "compare_with" && !strings.HasPrefix(p, "/studio/tools/") && !strings.HasPrefix(p, "/studio/skills/") {
				writeStudioErrorEnvelope(w, NewError(ErrorCodeInvalidInput, "invalid query", GenerateCorrelationID(), http.StatusBadRequest, false))
				return
			}
		default:
			// Reject client-supplied tenant, principal, permission, synthetic ui_state, or unknown scope query params (F08).
			writeStudioErrorEnvelope(w, NewError(ErrorCodeInvalidInput, "invalid query parameter", GenerateCorrelationID(), http.StatusBadRequest, false))
			return
		}
	}
	noticeCode := strings.TrimSpace(q.Get("notice"))
	if noticeCode != "" {
		if _, ok := studioNoticeMessages[noticeCode]; !ok {
			writeStudioErrorEnvelope(w, NewError(ErrorCodeInvalidInput, "invalid notice", GenerateCorrelationID(), http.StatusBadRequest, false))
			return
		}
	}

	ctx, auth, sErr := h.cfg.Sessions.ResolveStudioSession(r)
	if sErr != nil || ctx == nil || ctx.Err() != nil {
		writeStudioErrorEnvelope(w, NewError(ErrorCodePermissionDenied, "unauthorized", GenerateCorrelationID(), http.StatusUnauthorized, false))
		return
	}
	offline := IsStudioOffline(ctx)
	wantsJSON := studioWantsJSON(r)
	csrfTok := ComputeStudioCSRFTokenForRequest(h.csrfSecret, auth, r)
	retPath := h.authorizeReturnPath(ctx, auth, q.Get("return"))
	corrID := GenerateCorrelationID()

	switch {
	case p == "/studio/skills" || strings.HasPrefix(p, "/studio/skills/"):
		h.serveSkillGet(w, r, ctx, auth, p, q, corrID, csrfTok, retPath, noticeCode, offline, wantsJSON)
		return

	case p == "/studio/workflows" || strings.HasPrefix(p, "/studio/workflows/"):
		h.serveWorkflowGet(w, r, ctx, auth, p, q, corrID, csrfTok, retPath, noticeCode, offline, wantsJSON)
		return

	case p == "/studio/library":
		queryStr := strings.TrimSpace(q.Get("q"))
		kindStr := strings.TrimSpace(q.Get("kind"))
		var kindFilter AssetKind
		if kindStr != "" {
			kindFilter = AssetKind(kindStr)
			if !IsValidAssetKind(kindFilter) {
				writeStudioErrorEnvelope(w, NewError(ErrorCodeInvalidAssetKind, "invalid asset kind", corrID, http.StatusBadRequest, false))
				return
			}
		}
		view, errEnv := h.cfg.LibraryFacade.DiscoverLibraryAssets(ctx, auth, LibraryCatalogQuery{
			TenantRef:     auth.TenantID,
			Query:         queryStr,
			KindFilter:    kindFilter,
			ReturnOrigin:  retPath,
			CorrelationID: corrID,
		})
		if errEnv != nil {
			if wantsJSON {
				writeStudioErrorEnvelope(w, errEnv)
				return
			}
			if errEnv.HTTPStatus == http.StatusForbidden {
				writeStudioHTML(w, http.StatusForbidden, renderStudioDeniedHTML(auth, "Permission Denied", errEnv.Message, errEnv.CorrelationID))
				return
			}
			writeStudioErrorEnvelope(w, errEnv)
			return
		}
		eff := ""
		if offline {
			eff = "offline"
		} else if len(view.Items) == 0 {
			eff = "empty"
		} else if view.State == FunctionalStatePartial || view.PermissionFiltered {
			eff = "partial"
		} else if view.State == FunctionalStateStale {
			eff = "stale"
		}
		if wantsJSON {
			writeStudioJSON(w, http.StatusOK, map[string]any{
				"tenant_id": auth.TenantID, "environment_id": auth.EnvironmentID,
				"library": view, "is_executable": false, "ui_state": eff, "csrf_token": csrfTok,
			})
			return
		}
		writeStudioHTML(w, http.StatusOK, renderStudioLibraryListHTML(auth, view, queryStr, kindStr, eff, corrID, csrfTok, retPath, noticeCode, offline))

	case strings.HasPrefix(p, "/studio/library/"):
		tail := strings.TrimPrefix(p, "/studio/library/")
		segs := strings.Split(tail, "/")
		var expectedKind AssetKind
		var assetID string
		switch len(segs) {
		case 1:
			assetID = segs[0]
		case 2:
			expectedKind = AssetKind(segs[0])
			if !IsValidAssetKind(expectedKind) {
				writeStudioErrorEnvelope(w, NewError(ErrorCodeInvalidAssetKind, "invalid asset kind", corrID, http.StatusBadRequest, false))
				return
			}
			assetID = segs[1]
		default:
			writeStudioErrorEnvelope(w, NewError(ErrorCodeInvalidInput, "invalid library asset path", corrID, http.StatusBadRequest, false))
			return
		}
		if validateStoreIdentifier(assetID, "asset_id") != nil {
			writeStudioErrorEnvelope(w, NewError(ErrorCodeInvalidInput, "invalid asset_id", corrID, http.StatusBadRequest, false))
			return
		}
		resp, err := h.cfg.CatalogSvc.Inspect(ctx, auth, InspectRequest{
			TenantRef:     auth.TenantID,
			AssetID:       assetID,
			CorrelationID: corrID,
		})
		if err != nil {
			env := mapStudioErrToEnvelope(err)
			if wantsJSON {
				writeStudioErrorEnvelope(w, env)
				return
			}
			if env.HTTPStatus == http.StatusForbidden {
				writeStudioHTML(w, http.StatusForbidden, renderStudioDeniedHTML(auth, "Permission Denied", env.Message, env.CorrelationID))
				return
			}
			writeStudioErrorEnvelope(w, env)
			return
		}
		if expectedKind != "" && resp.Asset != nil && resp.Asset.Type != expectedKind {
			writeStudioErrorEnvelope(w, NewAssetNotFoundError(assetID, auth.TenantID, corrID))
			return
		}
		restricted := resp.Asset != nil && resp.Asset.FunctionalState == FunctionalStatePermissionFiltered
		safeAsset := sanitizeAssetForHTTP(resp.Asset)
		var hist *SupersessionHistoryResponse
		if !restricted {
			hist, _ = h.cfg.CatalogSvc.GetSupersessionHistory(ctx, auth, SupersessionHistoryRequest{
				TenantRef: auth.TenantID, AssetID: assetID, CorrelationID: corrID,
			})
		}
		eff := ""
		if offline {
			eff = "offline"
		} else if restricted {
			eff = "partial"
		}
		if wantsJSON {
			writeStudioJSON(w, http.StatusOK, map[string]any{
				"asset": safeAsset, "restricted": restricted, "history": hist,
				"is_executable": false, "ui_state": eff, "csrf_token": csrfTok,
			})
			return
		}
		writeStudioHTML(w, http.StatusOK, renderStudioLibraryDetailHTML(auth, safeAsset, restricted, hist, eff, corrID, csrfTok, retPath, noticeCode, offline))

	case p == "/studio/tools":
		if !auth.HasPermission(PermStudioLibraryRead) {
			env := NewPermissionDeniedError(PermStudioLibraryRead, corrID)
			if wantsJSON {
				writeStudioErrorEnvelope(w, env)
				return
			}
			writeStudioHTML(w, http.StatusForbidden, renderStudioDeniedHTML(auth, "Permission Denied", env.Message, corrID))
			return
		}
		rawTools, err := h.cfg.ToolStore.List(ctx, auth.TenantID)
		if err != nil {
			writeStudioErrorEnvelope(w, mapStudioErrToEnvelope(err))
			return
		}
		nowUTC := h.now().UTC()
		visible := make([]*ToolDefinition, 0, len(rawTools))
		hasStale, hasDegraded := false, false
		for _, tl := range rawTools {
			if tl == nil || !EnvironmentVisibleToCaller(auth, tl.EnvironmentID) {
				continue
			}
			if tl.InputContract != nil && !toolMatchesCallerEnvironment(auth.EnvironmentID, auth.AuthorizedEnvironments, tl, tl.InputContract) {
				continue
			}
			cp := sanitizeToolForHTTP(tl)
			cp.RuntimeAvailability = h.cfg.ToolSvc.projectToolRuntimeAvailability(cp, nowUTC)
			if cp.RuntimeAvailability.HealthStatus == "stale" {
				hasStale = true
			} else if !cp.RuntimeAvailability.IsAvailable {
				hasDegraded = true
			}
			visible = append(visible, cp)
		}
		sort.Slice(visible, func(i, j int) bool { return visible[i].ID < visible[j].ID })
		eff := ""
		if offline {
			eff = "offline"
		} else if len(visible) == 0 {
			eff = "empty"
		} else if hasStale && hasDegraded {
			eff = "partial-stale"
		} else if hasStale {
			eff = "stale"
		} else if hasDegraded {
			eff = "partial"
		}
		if wantsJSON {
			writeStudioJSON(w, http.StatusOK, map[string]any{
				"tenant_id": auth.TenantID, "environment_id": auth.EnvironmentID,
				"tools": visible, "is_executable": false, "ui_state": eff, "csrf_token": csrfTok,
			})
			return
		}
		writeStudioHTML(w, http.StatusOK, renderStudioToolsListHTML(auth, visible, eff, corrID, csrfTok, retPath, noticeCode, offline))

	case strings.HasPrefix(p, "/studio/tools/"):
		toolID := strings.TrimPrefix(p, "/studio/tools/")
		if validateStoreIdentifier(toolID, "tool_id") != nil || strings.Contains(toolID, "/") {
			writeStudioErrorEnvelope(w, NewError(ErrorCodeInvalidInput, "invalid tool_id", corrID, http.StatusBadRequest, false))
			return
		}
		reqVer := strings.TrimSpace(q.Get("version"))
		var inspectResp *InspectToolResponse
		var err error
		if reqVer != "" {
			inspectResp, err = h.cfg.ToolSvc.InspectToolVersion(ctx, &auth, TenantRef(auth.TenantID), toolID, reqVer)
		} else {
			inspectResp, err = h.cfg.ToolSvc.InspectTool(ctx, &auth, TenantRef(auth.TenantID), toolID)
		}
		if err != nil {
			env := mapStudioErrToEnvelope(err)
			if wantsJSON {
				writeStudioErrorEnvelope(w, env)
				return
			}
			if env.HTTPStatus == http.StatusForbidden {
				writeStudioHTML(w, http.StatusForbidden, renderStudioDeniedHTML(auth, "Permission Denied", env.Message, env.CorrelationID))
				return
			}
			writeStudioErrorEnvelope(w, env)
			return
		}
		safeResp := *inspectResp
		safeResp.Tool = sanitizeToolForHTTP(inspectResp.Tool)
		pinnedSemVer := ""
		pinnedVerID := ""
		if safeResp.Tool != nil {
			pinnedSemVer = strings.TrimSpace(safeResp.Tool.Version.SemVer)
			pinnedVerID = strings.TrimSpace(safeResp.Tool.Version.VersionID)
		}
		rawVersions, _ := h.cfg.ToolSvc.ListToolVersions(ctx, &auth, TenantRef(auth.TenantID), toolID)
		versions := make([]*ToolDefinition, 0, len(rawVersions))
		for _, vt := range rawVersions {
			if vt != nil {
				versions = append(versions, sanitizeToolForHTTP(vt))
			}
		}
		var inContract *ToolInputContract
		if reqVer != "" && safeResp.Tool != nil {
			if safeResp.Tool.InputContract != nil {
				inContract = maskSensitiveInputContract(safeResp.Tool.InputContract)
			} else {
				inContract = maskSensitiveInputContract(projectToolInputContract(safeResp.Tool))
			}
		} else {
			inContract, _ = h.cfg.ToolInputSvc.InspectToolInputContract(ctx, &auth, TenantRef(auth.TenantID), toolID)
		}
		var outContract *ToolOutputContract
		if pinnedSemVer != "" {
			outContract, _ = h.cfg.ToolOutputSvc.InspectToolOutputContractVersion(ctx, &auth, TenantRef(auth.TenantID), toolID, pinnedSemVer, corrID)
		} else {
			outContract, _ = h.cfg.ToolOutputSvc.InspectToolOutputContract(ctx, &auth, TenantRef(auth.TenantID), toolID, corrID)
		}
		rawBindings, _ := h.cfg.DependencySvc.ListBindings(ctx, auth, auth.TenantID, toolID)
		bindings := make([]*StudioDependencyBinding, 0, len(rawBindings))
		for _, bd := range rawBindings {
			if bd == nil || bd.AssetKind != AssetKindTool {
				continue
			}
			if pinnedSemVer != "" && bd.AssetVersion != pinnedSemVer && (pinnedVerID == "" || bd.AssetVersion != pinnedVerID) {
				continue
			}
			bindings = append(bindings, bd)
		}
		eff := ""
		if offline {
			eff = "offline"
		} else if safeResp.RuntimeAvailability.HealthStatus == "stale" {
			eff = "stale"
		} else if !safeResp.RuntimeAvailability.IsAvailable {
			eff = "partial"
		}
		var versionDetail *ToolVersionDetailView
		var compat *ToolCompatibilityAssessmentResult
		var comparison *CompareToolVersionsResult
		compareWith := strings.TrimSpace(q.Get("compare_with"))
		if h.cfg.ToolVersionSvc != nil && auth.HasPermission(PermCmdrStudioVersionRead) {
			ctxWithConsumer := attachVerifiedStudioConsumerContext(ctx, auth, auth.EnvironmentID)
			if vd, vErr := h.cfg.ToolVersionSvc.InspectToolVersionDetail(ctxWithConsumer, auth, auth.TenantID, toolID, pinnedSemVer, corrID); vErr == nil {
				versionDetail = vd
			}
			if cm, cErr := h.cfg.ToolVersionSvc.AssessToolCompatibility(ctxWithConsumer, auth, AssessToolCompatibilityRequest{
				TenantRef:     auth.TenantID,
				EnvironmentID: auth.EnvironmentID,
				ToolID:        toolID,
				ToolVersion:   pinnedSemVer,
				TargetVersion: compareWith,
				CorrelationID: corrID,
				SkipAudit:     true,
			}); cErr == nil {
				compat = cm
				if cm.TargetComparison != nil {
					comparison = cm.TargetComparison
				}
				if eff == "" {
					if cm.UIState == "stale" {
						eff = "stale"
					} else if cm.UIState == "partial" {
						eff = "partial"
					}
				}
			}
			if compareWith != "" && comparison == nil {
				if cmpRes, cmpErr := h.cfg.ToolVersionSvc.CompareToolVersions(ctxWithConsumer, auth, CompareToolVersionsRequest{
					TenantRef:     auth.TenantID,
					ToolID:        toolID,
					FromVersion:   pinnedSemVer,
					ToVersion:     compareWith,
					CorrelationID: corrID,
					SkipAudit:     true,
				}); cmpErr == nil {
					comparison = cmpRes
				} else {
					if wantsJSON {
						writeStudioErrorEnvelope(w, cmpErr)
						return
					}
					if cmpErr.HTTPStatus == http.StatusForbidden {
						writeStudioHTML(w, http.StatusForbidden, renderStudioDeniedHTML(auth, "Permission Denied", cmpErr.Message, cmpErr.CorrelationID))
						return
					}
					writeStudioErrorEnvelope(w, cmpErr)
					return
				}
			}
		} else if compareWith != "" {
			env := NewPermissionDeniedError(PermCmdrStudioVersionRead, corrID)
			if wantsJSON {
				writeStudioErrorEnvelope(w, env)
				return
			}
			writeStudioHTML(w, http.StatusForbidden, renderStudioDeniedHTML(auth, "Permission Denied", env.Message, corrID))
			return
		}
		if wantsJSON {
			writeStudioJSON(w, http.StatusOK, map[string]any{
				"inspection": &safeResp, "versions": versions,
				"input_contract": inContract, "output_contract": outContract,
				"bindings": bindings, "version_detail": versionDetail,
				"compatibility": compat, "comparison": comparison,
				"is_executable": false, "ui_state": eff, "csrf_token": csrfTok,
			})
			return
		}
		writeStudioHTML(w, http.StatusOK, renderStudioToolDetailHTML(auth, safeResp.Tool, versions, inContract, outContract, bindings, versionDetail, compat, comparison, eff, corrID, csrfTok, retPath, noticeCode, offline))

	case p == "/studio/tool-calls":
		calls, errEnv := h.cfg.ToolCallSvc.ListToolCalls(ctx, auth, auth.TenantID)
		if errEnv != nil {
			if wantsJSON {
				writeStudioErrorEnvelope(w, errEnv)
				return
			}
			if errEnv.HTTPStatus == http.StatusForbidden {
				writeStudioHTML(w, http.StatusForbidden, renderStudioDeniedHTML(auth, "Permission Denied", errEnv.Message, errEnv.CorrelationID))
				return
			}
			writeStudioErrorEnvelope(w, errEnv)
			return
		}
		eff := ""
		if offline {
			eff = "offline"
		} else if len(calls) == 0 {
			eff = "empty"
		}
		if wantsJSON {
			writeStudioJSON(w, http.StatusOK, map[string]any{
				"tenant_id": auth.TenantID, "environment_id": auth.EnvironmentID,
				"tool_calls": calls, "ui_state": eff, "csrf_token": csrfTok,
			})
			return
		}
		writeStudioHTML(w, http.StatusOK, renderStudioToolCallsListHTML(auth, calls, eff, corrID, csrfTok, retPath, noticeCode, offline))

	case strings.HasPrefix(p, "/studio/tool-calls/"):
		callID := strings.TrimPrefix(p, "/studio/tool-calls/")
		if validateStoreIdentifier(callID, "call_id") != nil || strings.Contains(callID, "/") {
			writeStudioErrorEnvelope(w, NewError(ErrorCodeInvalidInput, "invalid call_id", corrID, http.StatusBadRequest, false))
			return
		}
		view, errEnv := h.cfg.ToolCallSvc.InspectToolCall(ctx, auth, auth.TenantID, callID)
		if errEnv != nil {
			if wantsJSON {
				writeStudioErrorEnvelope(w, errEnv)
				return
			}
			if errEnv.HTTPStatus == http.StatusForbidden {
				writeStudioHTML(w, http.StatusForbidden, renderStudioDeniedHTML(auth, "Permission Denied", errEnv.Message, errEnv.CorrelationID))
				return
			}
			writeStudioErrorEnvelope(w, errEnv)
			return
		}
		eff := ""
		if offline {
			eff = "offline"
		} else if view.IsStale {
			eff = "stale"
		}
		if wantsJSON {
			writeStudioJSON(w, http.StatusOK, map[string]any{
				"view": view, "ui_state": eff, "csrf_token": csrfTok,
			})
			return
		}
		var callInputContract *ToolInputContract
		if view != nil && view.Call != nil && h.cfg.ToolSvc != nil {
			if insp, iErr := h.cfg.ToolSvc.InspectToolVersion(ctx, &auth, TenantRef(auth.TenantID), view.Call.ToolID, view.Call.ToolVersion); iErr == nil && insp != nil && insp.Tool != nil {
				if insp.Tool.InputContract != nil {
					callInputContract = maskSensitiveInputContract(insp.Tool.InputContract)
				} else {
					callInputContract = maskSensitiveInputContract(projectToolInputContract(insp.Tool))
				}
			}
		}
		writeStudioHTML(w, http.StatusOK, renderStudioToolCallDetailHTML(auth, view, callInputContract, eff, corrID, csrfTok, retPath, noticeCode, offline))

	case p == "/studio/control-room":
		calls, errEnv := h.cfg.ToolCallSvc.ListToolCalls(ctx, auth, auth.TenantID)
		if errEnv != nil {
			if wantsJSON {
				writeStudioErrorEnvelope(w, errEnv)
				return
			}
			if errEnv.HTTPStatus == http.StatusForbidden {
				writeStudioHTML(w, http.StatusForbidden, renderStudioDeniedHTML(auth, "Permission Denied", errEnv.Message, errEnv.CorrelationID))
				return
			}
			writeStudioErrorEnvelope(w, errEnv)
			return
		}
		views := make([]*ToolCallInspectionView, 0, len(calls))
		hasStale, hasDegraded := false, false
		for _, c := range calls {
			if c == nil {
				continue
			}
			v, vErr := h.cfg.ToolCallSvc.InspectToolCall(ctx, auth, auth.TenantID, c.CallID)
			if vErr != nil || v == nil {
				continue
			}
			if v.IsStale {
				hasStale = true
			}
			if v.Call != nil && (len(v.Call.Warnings) > 0 || len(v.Call.Errors) > 0 ||
				v.Call.State == CallStatePartial || v.Call.State == CallStateFailed) {
				hasDegraded = true
			}
			views = append(views, v)
		}
		eff := ""
		if offline {
			eff = "offline"
		} else if len(views) == 0 {
			eff = "empty"
		} else if hasStale && hasDegraded {
			eff = "partial-stale"
		} else if hasStale {
			eff = "stale"
		} else if hasDegraded {
			eff = "partial"
		}
		if wantsJSON {
			writeStudioJSON(w, http.StatusOK, map[string]any{
				"tenant_id": auth.TenantID, "environment_id": auth.EnvironmentID,
				"views": views, "auto_promoted": false, "ui_state": eff, "csrf_token": csrfTok,
			})
			return
		}
		writeStudioHTML(w, http.StatusOK, renderStudioControlRoomHTML(auth, views, eff, corrID, csrfTok, retPath, noticeCode, offline))
	}
}

func (h *studioHTTPHandler) authenticatePost(w http.ResponseWriter, r *http.Request, dst any, allowOffline bool) (context.Context, AuthContext, studioFormMeta, bool) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeStudioErrorEnvelope(w, NewError(ErrorCodeInvalidInput, "method not allowed", GenerateCorrelationID(), http.StatusMethodNotAllowed, false))
		return nil, AuthContext{}, studioFormMeta{}, false
	}
	if !checkStudioSameOrigin(r) {
		writeStudioPostError(w, r, AuthContext{}, studioFormMeta{}, NewError(ErrorCodePermissionDenied, "cross-origin request forbidden", GenerateCorrelationID(), http.StatusForbidden, false), studioFallbackPathForRoute(r.URL.Path, studioFormMeta{}))
		return nil, AuthContext{}, studioFormMeta{}, false
	}
	ctx, auth, sErr := h.cfg.Sessions.ResolveStudioSession(r)
	if sErr != nil || ctx == nil || ctx.Err() != nil {
		writeStudioErrorEnvelope(w, NewError(ErrorCodePermissionDenied, "unauthorized", GenerateCorrelationID(), http.StatusUnauthorized, false))
		return nil, AuthContext{}, studioFormMeta{}, false
	}
	csrfField, meta, blockedVerb, st := decodeStudioPostBody(w, r, dst)
	meta.retPath = h.authorizeReturnPath(ctx, auth, meta.retPath)
	fallback := studioFallbackPathForRoute(r.URL.Path, meta)
	if blockedVerb != "" {
		h.rejectExecutionBlocked(w, r, ctx, auth, blockedVerb)
		return nil, AuthContext{}, meta, false
	}
	if st != http.StatusOK {
		writeStudioPostError(w, r, auth, meta, NewError(ErrorCodeInvalidInput, "invalid request body", GenerateCorrelationID(), st, false), fallback)
		return nil, AuthContext{}, meta, false
	}
	csrfHdr := strings.TrimSpace(r.Header.Get("X-CSRF-Token"))
	csrfCand := csrfField
	if csrfCand == "" {
		csrfCand = csrfHdr
	} else if csrfHdr != "" && subtle.ConstantTimeCompare([]byte(csrfCand), []byte(csrfHdr)) != 1 {
		writeStudioPostError(w, r, auth, meta, NewError(ErrorCodePermissionDenied, "csrf token mismatch", GenerateCorrelationID(), http.StatusForbidden, false), fallback)
		return nil, AuthContext{}, meta, false
	}
	if !VerifyStudioCSRFTokenForRequest(h.csrfSecret, auth, r, csrfCand) {
		writeStudioPostError(w, r, auth, meta, NewError(ErrorCodePermissionDenied, "invalid csrf token", GenerateCorrelationID(), http.StatusForbidden, false), fallback)
		return nil, AuthContext{}, meta, false
	}
	if !allowOffline && IsStudioOffline(ctx) {
		writeStudioPostError(w, r, auth, meta, NewError(ErrorCodeConcurrencyConflict, "offline read-only mode forbids mutations", GenerateCorrelationID(), http.StatusConflict, true), fallback)
		return nil, AuthContext{}, meta, false
	}
	return ctx, auth, meta, true
}

func (h *studioHTTPHandler) servePost(w http.ResponseWriter, r *http.Request, p string) {
	switch p {
	case "/studio/library/validate-metadata":
		type reqT struct {
			AssetID       string `json:"asset_id"`
			CorrelationID string `json:"correlation_id,omitempty"`
		}
		var in reqT
		ctx, auth, meta, ok := h.authenticatePost(w, r, &in, true)
		if !ok {
			return
		}
		fallback := studioFallbackPathForRoute(p, meta)
		resp, err := h.cfg.CatalogSvc.ValidateMetadata(ctx, auth, ValidateMetadataRequest{
			TenantRef: auth.TenantID, AssetID: in.AssetID, CorrelationID: in.CorrelationID,
		})
		if err != nil {
			writeStudioPostError(w, r, auth, meta, mapStudioErrToEnvelope(err), fallback)
			return
		}
		target := "/studio/library"
		if validateStoreIdentifier(in.AssetID, "asset_id") == nil {
			target = "/studio/library/" + in.AssetID
		}
		writeStudioPostSuccess(w, r, meta, http.StatusOK, resp, target, "metadata-validated")

	case "/studio/library/metadata":
		type reqT struct {
			AssetID            string             `json:"asset_id"`
			ExpectedRevision   uint64             `json:"expected_revision"`
			DisplayName        string             `json:"display_name,omitempty"`
			Description        string             `json:"description,omitempty"`
			Tags               []string           `json:"tags,omitempty"`
			RiskClassification RiskClassification `json:"risk_classification,omitempty"`
			DeliveryMode       DeliveryMode       `json:"delivery_mode,omitempty"`
			ExecutionClass     string             `json:"execution_class,omitempty"`
			IsAIPowered        *bool              `json:"is_ai_powered,omitempty"`
			HasNonAIFallback   *bool              `json:"has_non_ai_fallback,omitempty"`
			Reason             string             `json:"reason"`
			CorrelationID      string             `json:"correlation_id,omitempty"`
		}
		var in reqT
		ctx, auth, meta, ok := h.authenticatePost(w, r, &in, false)
		if !ok {
			return
		}
		fallback := studioFallbackPathForRoute(p, meta)
		if in.ExpectedRevision == 0 {
			writeStudioPostError(w, r, auth, meta, NewError(ErrorCodeInvalidInput, "expected_revision > 0 is required for optimistic concurrency (A07)", GenerateCorrelationID(), http.StatusBadRequest, false), fallback)
			return
		}
		resp, err := h.cfg.CatalogSvc.UpdateDraftMetadata(ctx, auth, UpdateDraftMetadataRequest{
			TenantRef: auth.TenantID, AssetID: in.AssetID, ExpectedRevision: in.ExpectedRevision,
			DisplayName: in.DisplayName, Description: in.Description, Tags: in.Tags,
			RiskClassification: in.RiskClassification, DeliveryMode: in.DeliveryMode,
			ExecutionClass: in.ExecutionClass, IsAIPowered: in.IsAIPowered,
			HasNonAIFallback: in.HasNonAIFallback, Actor: auth.PrincipalID,
			Reason: in.Reason, CorrelationID: in.CorrelationID,
		})
		if err != nil {
			writeStudioPostError(w, r, auth, meta, mapStudioErrToEnvelope(err), fallback)
			return
		}
		if resp != nil {
			resp.Asset = sanitizeAssetForHTTP(resp.Asset)
		}
		target := fallback
		if resp != nil && resp.Asset != nil && validateStoreIdentifier(resp.Asset.ID, "asset_id") == nil {
			target = "/studio/library/" + string(resp.Asset.Type) + "/" + resp.Asset.ID
		}
		writeStudioPostSuccess(w, r, meta, http.StatusOK, resp, target, "metadata-updated")

	case "/studio/library/assign-owner":
		type reqT struct {
			AssetID          string `json:"asset_id"`
			ExpectedRevision uint64 `json:"expected_revision"`
			NewOwner         Owner  `json:"new_owner"`
			Reason           string `json:"reason"`
			CorrelationID    string `json:"correlation_id,omitempty"`
		}
		var in reqT
		ctx, auth, meta, ok := h.authenticatePost(w, r, &in, false)
		if !ok {
			return
		}
		fallback := studioFallbackPathForRoute(p, meta)
		if in.ExpectedRevision == 0 {
			writeStudioPostError(w, r, auth, meta, NewError(ErrorCodeInvalidInput, "expected_revision > 0 is required for optimistic concurrency (A07)", GenerateCorrelationID(), http.StatusBadRequest, false), fallback)
			return
		}
		resp, err := h.cfg.CatalogSvc.AssignOwner(ctx, auth, AssignOwnerRequest{
			TenantRef: auth.TenantID, AssetID: in.AssetID, ExpectedRevision: in.ExpectedRevision,
			NewOwner: in.NewOwner, Actor: auth.PrincipalID, Reason: in.Reason, CorrelationID: in.CorrelationID,
		})
		if err != nil {
			writeStudioPostError(w, r, auth, meta, mapStudioErrToEnvelope(err), fallback)
			return
		}
		if resp != nil {
			resp.Asset = sanitizeAssetForHTTP(resp.Asset)
		}
		writeStudioPostSuccess(w, r, meta, http.StatusOK, resp, fallback, "owner-assigned")

	case "/studio/library/supersede":
		type reqT struct {
			OlderAssetID  string `json:"older_asset_id"`
			NewerAssetID  string `json:"newer_asset_id"`
			Reason        string `json:"reason"`
			CorrelationID string `json:"correlation_id,omitempty"`
		}
		var in reqT
		ctx, auth, meta, ok := h.authenticatePost(w, r, &in, false)
		if !ok {
			return
		}
		resp, err := h.cfg.CatalogSvc.RecordSupersession(ctx, auth, RecordSupersessionRequest{
			TenantRef: auth.TenantID, OlderAssetID: in.OlderAssetID, NewerAssetID: in.NewerAssetID,
			Actor: auth.PrincipalID, Reason: in.Reason, CorrelationID: in.CorrelationID,
		})
		if err != nil {
			writeStudioPostError(w, r, auth, meta, mapStudioErrToEnvelope(err), "/studio/library")
			return
		}
		writeStudioPostSuccess(w, r, meta, http.StatusOK, resp, "/studio/library", "asset-superseded")

	case "/studio/library/clone-prep":
		type reqT struct {
			SourceAssetID   string `json:"source_asset_id"`
			SourceVersionID string `json:"source_version_id,omitempty"`
			CorrelationID   string `json:"correlation_id,omitempty"`
		}
		var in reqT
		ctx, auth, meta, ok := h.authenticatePost(w, r, &in, false)
		if !ok {
			return
		}
		resp, err := h.cfg.CatalogSvc.ClonePreparation(ctx, auth, ClonePreparationRequest{
			TenantRef: auth.TenantID, TargetTenantRef: auth.TenantID,
			SourceAssetID: in.SourceAssetID, SourceVersionID: in.SourceVersionID,
			ClonedBy: auth.PrincipalID, CorrelationID: in.CorrelationID,
		})
		if err != nil {
			writeStudioPostError(w, r, auth, meta, mapStudioErrToEnvelope(err), "/studio/library")
			return
		}
		if resp != nil {
			resp.DraftClone.PrefilledMetadata = sanitizeAssetForHTTP(resp.DraftClone.PrefilledMetadata)
		}
		writeStudioPostSuccess(w, r, meta, http.StatusOK, resp, "/studio/library", "clone-prepared")

	case "/studio/tools/create":
		type reqT struct {
			EnvironmentID       string               `json:"environment_id,omitempty"`
			ID                  string               `json:"id,omitempty"`
			Name                string               `json:"name"`
			DisplayName         string               `json:"display_name,omitempty"`
			Description         string               `json:"description,omitempty"`
			Purpose             string               `json:"purpose"`
			Owner               Owner                `json:"owner"`
			ExecutionNature     ExecutionNature      `json:"execution_nature"`
			Boundary            ToolContractBoundary `json:"boundary,omitempty"`
			SupportedOperations []string             `json:"supported_operations"`
			Operations          []ToolOperation      `json:"operations,omitempty"`
			Parameters          []Parameter          `json:"parameters,omitempty"`
			OutputParameters    []Parameter          `json:"output_parameters,omitempty"`
			Dependencies        []Dependency         `json:"dependencies,omitempty"`
			ProviderRefs        []ProviderReference  `json:"provider_refs,omitempty"`
			Consumers           []Consumer           `json:"consumers,omitempty"`
			ActionClass         ActionClass          `json:"action_class,omitempty"`
			RiskClassification  RiskClassification   `json:"risk_classification,omitempty"`
			SideEffects         SideEffectContext    `json:"side_effects,omitempty"`
			Limitations         []string             `json:"limitations,omitempty"`
			Reason              string               `json:"reason,omitempty"`
		}
		var in reqT
		ctx, auth, meta, ok := h.authenticatePost(w, r, &in, false)
		if !ok {
			return
		}
		envID := strings.TrimSpace(in.EnvironmentID)
		if envID == "" {
			envID = auth.EnvironmentID
		}
		tl, err := h.cfg.ToolSvc.CreateDraftTool(ctx, &auth, &CreateDraftToolRequest{
			TenantRef: TenantRef(auth.TenantID), EnvironmentID: envID, ID: in.ID,
			Name: in.Name, DisplayName: in.DisplayName, Description: in.Description,
			Purpose: in.Purpose, Owner: in.Owner, ExecutionNature: in.ExecutionNature,
			Boundary: in.Boundary, SupportedOperations: in.SupportedOperations,
			Operations: in.Operations, Parameters: in.Parameters, OutputParameters: in.OutputParameters,
			Dependencies: in.Dependencies, ProviderRefs: in.ProviderRefs, Consumers: in.Consumers,
			ActionClass: in.ActionClass, RiskClassification: in.RiskClassification,
			SideEffects: in.SideEffects, Limitations: in.Limitations, Reason: in.Reason,
		})
		if err != nil {
			writeStudioPostError(w, r, auth, meta, mapStudioErrToEnvelope(err), "/studio/tools")
			return
		}
		safeTL := sanitizeToolForHTTP(tl)
		target := "/studio/tools"
		if safeTL != nil && validateStoreIdentifier(safeTL.ID, "tool_id") == nil {
			target = "/studio/tools/" + safeTL.ID
		}
		writeStudioPostSuccess(w, r, meta, http.StatusCreated, map[string]any{"tool": safeTL, "is_executable": false}, target, "tool-created")

	case "/studio/tools/update":
		type reqT struct {
			ToolID              string                `json:"tool_id"`
			Name                string                `json:"name,omitempty"`
			DisplayName         string                `json:"display_name,omitempty"`
			Description         string                `json:"description,omitempty"`
			Purpose             string                `json:"purpose,omitempty"`
			Owner               *Owner                `json:"owner,omitempty"`
			ExecutionNature     ExecutionNature       `json:"execution_nature,omitempty"`
			Boundary            *ToolContractBoundary `json:"boundary,omitempty"`
			FunctionalState     ToolFunctionalState   `json:"functional_state,omitempty"`
			SupportedOperations []string              `json:"supported_operations,omitempty"`
			Operations          []ToolOperation       `json:"operations,omitempty"`
			Parameters          []Parameter           `json:"parameters,omitempty"`
			OutputParameters    []Parameter           `json:"output_parameters,omitempty"`
			Dependencies        []Dependency          `json:"dependencies,omitempty"`
			ProviderRefs        []ProviderReference   `json:"provider_refs,omitempty"`
			Consumers           []Consumer            `json:"consumers,omitempty"`
			ActionClass         *ActionClass          `json:"action_class,omitempty"`
			RiskClassification  RiskClassification    `json:"risk_classification,omitempty"`
			SideEffects         *SideEffectContext    `json:"side_effects,omitempty"`
			Limitations         []string              `json:"limitations,omitempty"`
			Reason              string                `json:"reason,omitempty"`
		}
		var in reqT
		ctx, auth, meta, ok := h.authenticatePost(w, r, &in, false)
		if !ok {
			return
		}
		fallback := studioFallbackPathForRoute(p, meta)
		tl, err := h.cfg.ToolSvc.UpdateDraftTool(ctx, &auth, &UpdateDraftToolRequest{
			TenantRef: TenantRef(auth.TenantID), ToolID: in.ToolID,
			Name: in.Name, DisplayName: in.DisplayName, Description: in.Description,
			Purpose: in.Purpose, Owner: in.Owner, ExecutionNature: in.ExecutionNature,
			Boundary: in.Boundary, FunctionalState: in.FunctionalState,
			SupportedOperations: in.SupportedOperations, Operations: in.Operations,
			Parameters: in.Parameters, OutputParameters: in.OutputParameters,
			Dependencies: in.Dependencies, ProviderRefs: in.ProviderRefs, Consumers: in.Consumers,
			ActionClass: in.ActionClass, RiskClassification: in.RiskClassification,
			SideEffects: in.SideEffects, Limitations: in.Limitations, Reason: in.Reason,
		})
		if err != nil {
			writeStudioPostError(w, r, auth, meta, mapStudioErrToEnvelope(err), fallback)
			return
		}
		safeTL := sanitizeToolForHTTP(tl)
		target := fallback
		if safeTL != nil && validateStoreIdentifier(safeTL.ID, "tool_id") == nil {
			target = "/studio/tools/" + safeTL.ID
		}
		writeStudioPostSuccess(w, r, meta, http.StatusOK, map[string]any{"tool": safeTL, "is_executable": false}, target, "tool-updated")

	case "/studio/tools/validate":
		type reqT struct {
			ToolID string          `json:"tool_id,omitempty"`
			Tool   *ToolDefinition `json:"tool,omitempty"`
		}
		var in reqT
		ctx, auth, meta, ok := h.authenticatePost(w, r, &in, true)
		if !ok {
			return
		}
		fallback := studioFallbackPathForRoute(p, meta)
		res, err := h.cfg.ToolSvc.ValidateToolContract(ctx, &auth, &ValidateToolContractRequest{
			TenantRef: TenantRef(auth.TenantID), ToolID: in.ToolID, Tool: in.Tool,
		})
		if err != nil {
			writeStudioPostError(w, r, auth, meta, mapStudioErrToEnvelope(err), fallback)
			return
		}
		writeStudioPostSuccess(w, r, meta, http.StatusOK, res, fallback, "tool-validated")

	case "/studio/tools/runtime-availability":
		type reqT struct {
			ToolID      string                    `json:"tool_id"`
			ToolVersion string                    `json:"tool_version"`
			Status      RuntimeAvailabilityStatus `json:"status"`
		}
		var in reqT
		ctx, auth, meta, ok := h.authenticatePost(w, r, &in, false)
		if !ok {
			return
		}
		fallback := studioFallbackPathForRoute(p, meta)
		if h.cfg.RuntimeHealthReporterResolver == nil {
			writeStudioPostError(w, r, auth, meta, NewError(ErrorCodePermissionDenied, "server runtime health reporter resolver is not configured", GenerateCorrelationID(), http.StatusForbidden, false), fallback)
			return
		}
		reporter, repOK := h.cfg.RuntimeHealthReporterResolver(r, auth)
		if !repOK {
			writeStudioPostError(w, r, auth, meta, NewError(ErrorCodePermissionDenied, "caller is not an authenticated runtime health reporter", GenerateCorrelationID(), http.StatusForbidden, false), fallback)
			return
		}
		ctx = WithAuthenticatedRuntimeHealthReporter(ctx, reporter)
		if err := h.cfg.ToolSvc.SetVersionRuntimeAvailability(ctx, &auth, TenantRef(auth.TenantID), in.ToolID, in.ToolVersion, in.Status); err != nil {
			writeStudioPostError(w, r, auth, meta, mapStudioErrToEnvelope(err), fallback)
			return
		}
		writeStudioPostSuccess(w, r, meta, http.StatusOK, map[string]any{"updated": true, "tool_id": in.ToolID, "tool_version": in.ToolVersion}, fallback, "tool-availability-updated")

	case "/studio/tools/versions/create":
		type reqT struct {
			ToolID              string                `json:"tool_id"`
			BaseVersion         string                `json:"base_version,omitempty"`
			NewVersion          string                `json:"new_version"`
			Description         string                `json:"description,omitempty"`
			Purpose             string                `json:"purpose,omitempty"`
			ExecutionNature     ExecutionNature       `json:"execution_nature,omitempty"`
			Boundary            *ToolContractBoundary `json:"boundary,omitempty"`
			SupportedOperations []string              `json:"supported_operations,omitempty"`
			Operations          []ToolOperation       `json:"operations,omitempty"`
			Parameters          []Parameter           `json:"parameters,omitempty"`
			OutputParameters    []Parameter           `json:"output_parameters,omitempty"`
			Dependencies        []Dependency          `json:"dependencies,omitempty"`
			ProviderRefs        []ProviderReference   `json:"provider_refs,omitempty"`
			Consumers           []Consumer            `json:"consumers,omitempty"`
			ActionClass         *ActionClass          `json:"action_class,omitempty"`
			RiskClassification  RiskClassification    `json:"risk_classification,omitempty"`
			SideEffects         *SideEffectContext    `json:"side_effects,omitempty"`
			Limitations         []string              `json:"limitations,omitempty"`
			ChangeSummary       string                `json:"change_summary,omitempty"`
			Reason              string                `json:"reason"`
			CorrelationID       string                `json:"correlation_id,omitempty"`
		}
		var in reqT
		ctx, auth, meta, ok := h.authenticatePost(w, r, &in, false)
		if !ok {
			return
		}
		fallback := studioFallbackPathForRoute(p, meta)
		if validateStoreIdentifier(in.ToolID, "tool_id") == nil {
			fallback = "/studio/tools/" + url.PathEscape(in.ToolID)
		}
		res, errEnv := h.cfg.ToolVersionSvc.CreateToolVersion(ctx, auth, CreateToolVersionRequest{
			TenantRef: auth.TenantID, ToolID: in.ToolID, BaseVersion: in.BaseVersion, NewVersion: in.NewVersion,
			Description: in.Description, Purpose: in.Purpose, ExecutionNature: in.ExecutionNature,
			Boundary: in.Boundary, SupportedOperations: in.SupportedOperations, Operations: in.Operations,
			Parameters: in.Parameters, OutputParameters: in.OutputParameters, Dependencies: in.Dependencies,
			ProviderRefs: in.ProviderRefs, Consumers: in.Consumers, ActionClass: in.ActionClass,
			RiskClassification: in.RiskClassification, SideEffects: in.SideEffects, Limitations: in.Limitations,
			ChangeSummary: in.ChangeSummary, Reason: in.Reason, CorrelationID: in.CorrelationID,
		})
		if errEnv != nil {
			writeStudioPostError(w, r, auth, meta, errEnv, fallback)
			return
		}
		if res != nil && res.Tool != nil {
			meta.version = res.Tool.Version.SemVer
		}
		writeStudioPostSuccess(w, r, meta, http.StatusCreated, res, fallback, "version-created")

	case "/studio/tools/versions/compare":
		type reqT struct {
			ToolID        string `json:"tool_id"`
			FromVersion   string `json:"from_version"`
			ToVersion     string `json:"to_version"`
			CorrelationID string `json:"correlation_id,omitempty"`
		}
		var in reqT
		ctx, auth, meta, ok := h.authenticatePost(w, r, &in, true)
		if !ok {
			return
		}
		fallback := studioFallbackPathForRoute(p, meta)
		if validateStoreIdentifier(in.ToolID, "tool_id") == nil {
			fallback = "/studio/tools/" + url.PathEscape(in.ToolID)
		}
		res, errEnv := h.cfg.ToolVersionSvc.CompareToolVersions(ctx, auth, CompareToolVersionsRequest{
			TenantRef: auth.TenantID, ToolID: in.ToolID, FromVersion: in.FromVersion,
			ToVersion: in.ToVersion, CorrelationID: in.CorrelationID,
		})
		if errEnv != nil {
			writeStudioPostError(w, r, auth, meta, errEnv, fallback)
			return
		}
		if studioWantsHTMLPost(r, meta.uiFlow) {
			meta.version = res.FromVersion
			loc := buildStudioRedirectURL(fallback, meta, "version-compared")
			sep := "?"
			if strings.Contains(loc, "?") {
				sep = "&"
			}
			loc += sep + "compare_with=" + url.QueryEscape(res.ToVersion)
			w.Header().Set("Location", loc)
			writeStudioHTML(w, http.StatusSeeOther, wrapStudioHTMLDoc("CMDR Studio — Comparison Ready", `<main><section data-ui-redirect="true" role="status"><a href="`+escStudio(loc)+`">View Comparison Matrix</a></section></main>`))
			return
		}
		writeStudioJSON(w, http.StatusOK, res)

	case "/studio/tools/versions/compatibility":
		type reqT struct {
			EnvironmentID string `json:"environment_id,omitempty"`
			ToolID        string `json:"tool_id"`
			ToolVersion   string `json:"tool_version"`
			TargetVersion string `json:"target_version,omitempty"`
			CorrelationID string `json:"correlation_id,omitempty"`
		}
		var in reqT
		ctx, auth, meta, ok := h.authenticatePost(w, r, &in, true)
		if !ok {
			return
		}
		fallback := studioFallbackPathForRoute(p, meta)
		if validateStoreIdentifier(in.ToolID, "tool_id") == nil {
			fallback = "/studio/tools/" + url.PathEscape(in.ToolID)
		}
		envID, envErr := resolveValidatedStudioEnv(auth, in.EnvironmentID, in.CorrelationID)
		if envErr != nil {
			writeStudioPostError(w, r, auth, meta, envErr, fallback)
			return
		}
		ctx = attachVerifiedStudioConsumerContext(ctx, auth, envID)
		res, errEnv := h.cfg.ToolVersionSvc.AssessToolCompatibility(ctx, auth, AssessToolCompatibilityRequest{
			TenantRef: auth.TenantID, EnvironmentID: envID, ToolID: in.ToolID,
			ToolVersion: in.ToolVersion, TargetVersion: in.TargetVersion, CorrelationID: in.CorrelationID,
		})
		if errEnv != nil {
			writeStudioPostError(w, r, auth, meta, errEnv, fallback)
			return
		}
		meta.version = res.ToolVersion
		writeStudioPostSuccess(w, r, meta, http.StatusOK, res, fallback, "version-compatibility-assessed")

	case "/studio/tools/versions/deprecate":
		type reqT struct {
			ToolID             string `json:"tool_id"`
			ToolVersion        string `json:"tool_version"`
			Reason             string `json:"reason"`
			MigrationNotice    string `json:"migration_notice,omitempty"`
			ReplacementToolID  string `json:"replacement_tool_id,omitempty"`
			ReplacementVersion string `json:"replacement_version,omitempty"`
			TargetRetirementAt string `json:"target_retirement_at,omitempty"`
			CorrelationID      string `json:"correlation_id,omitempty"`
		}
		var in reqT
		ctx, auth, meta, ok := h.authenticatePost(w, r, &in, false)
		if !ok {
			return
		}
		fallback := studioFallbackPathForRoute(p, meta)
		if validateStoreIdentifier(in.ToolID, "tool_id") == nil {
			fallback = "/studio/tools/" + url.PathEscape(in.ToolID)
		}
		if !auth.HasPermission(PermStudioArtifactManage) {
			writeStudioPostError(w, r, auth, meta, NewPermissionDeniedError(PermStudioArtifactManage, GenerateCorrelationID()), fallback)
			return
		}
		if !auth.HasPermission(PermCmdrStudioVersionManage) {
			writeStudioPostError(w, r, auth, meta, NewPermissionDeniedError(PermCmdrStudioVersionManage, GenerateCorrelationID()), fallback)
			return
		}
		var targetRet *time.Time
		if tr := strings.TrimSpace(in.TargetRetirementAt); tr != "" {
			parsed, pErr := time.Parse(time.RFC3339, tr)
			if pErr != nil {
				writeStudioPostError(w, r, auth, meta, NewError(ErrorCodeInvalidInput, "invalid target_retirement_at RFC3339 timestamp", GenerateCorrelationID(), http.StatusBadRequest, false), fallback)
				return
			}
			t := parsed.UTC()
			targetRet = &t
		}
		res, errEnv := h.cfg.ToolVersionSvc.DeprecateToolVersion(ctx, auth, DeprecateToolVersionRequest{
			TenantRef: auth.TenantID, ToolID: in.ToolID, ToolVersion: in.ToolVersion,
			Reason: in.Reason, MigrationNotice: in.MigrationNotice,
			ReplacementToolID: in.ReplacementToolID, ReplacementVersion: in.ReplacementVersion,
			TargetRetirementAt: targetRet, CorrelationID: in.CorrelationID,
		})
		if errEnv != nil {
			writeStudioPostError(w, r, auth, meta, errEnv, fallback)
			return
		}
		if res != nil {
			meta.version = res.Version.SemVer
		}
		writeStudioPostSuccess(w, r, meta, http.StatusOK, map[string]any{"tool": res, "no_silent_upgrade": true}, fallback, "version-deprecated")

	case "/studio/tools/versions/supersede":
		type reqT struct {
			ToolID          string `json:"tool_id"`
			OlderVersion    string `json:"older_version"`
			NewerVersion    string `json:"newer_version"`
			Reason          string `json:"reason"`
			MigrationNotice string `json:"migration_notice,omitempty"`
			CorrelationID   string `json:"correlation_id,omitempty"`
		}
		var in reqT
		ctx, auth, meta, ok := h.authenticatePost(w, r, &in, false)
		if !ok {
			return
		}
		fallback := studioFallbackPathForRoute(p, meta)
		if validateStoreIdentifier(in.ToolID, "tool_id") == nil {
			fallback = "/studio/tools/" + url.PathEscape(in.ToolID)
		}
		res, errEnv := h.cfg.ToolVersionSvc.SupersedeToolVersion(ctx, auth, SupersedeToolVersionRequest{
			TenantRef: auth.TenantID, ToolID: in.ToolID, OlderVersion: in.OlderVersion,
			NewerVersion: in.NewerVersion, Reason: in.Reason,
			MigrationNotice: in.MigrationNotice, CorrelationID: in.CorrelationID,
		})
		if errEnv != nil {
			writeStudioPostError(w, r, auth, meta, errEnv, fallback)
			return
		}
		if res != nil && res.OlderVersion != nil {
			meta.version = res.OlderVersion.Version.SemVer
		}
		writeStudioPostSuccess(w, r, meta, http.StatusOK, res, fallback, "version-superseded")

	case "/studio/tools/versions/disable":
		type reqT struct {
			ToolID        string `json:"tool_id"`
			ToolVersion   string `json:"tool_version"`
			Reason        string `json:"reason"`
			CorrelationID string `json:"correlation_id,omitempty"`
		}
		var in reqT
		ctx, auth, meta, ok := h.authenticatePost(w, r, &in, false)
		if !ok {
			return
		}
		fallback := studioFallbackPathForRoute(p, meta)
		if validateStoreIdentifier(in.ToolID, "tool_id") == nil {
			fallback = "/studio/tools/" + url.PathEscape(in.ToolID)
		}
		res, errEnv := h.cfg.ToolVersionSvc.DisableToolVersion(ctx, auth, ToolVersionLifecycleActionRequest{
			TenantRef: auth.TenantID, ToolID: in.ToolID, ToolVersion: in.ToolVersion,
			Reason: in.Reason, CorrelationID: in.CorrelationID,
		})
		if errEnv != nil {
			writeStudioPostError(w, r, auth, meta, errEnv, fallback)
			return
		}
		if res != nil {
			meta.version = res.Version.SemVer
		}
		writeStudioPostSuccess(w, r, meta, http.StatusOK, map[string]any{"tool": res, "historical_ref_resolvable": true}, fallback, "version-disabled")

	case "/studio/tools/versions/retire":
		type reqT struct {
			ToolID        string `json:"tool_id"`
			ToolVersion   string `json:"tool_version"`
			Reason        string `json:"reason"`
			CorrelationID string `json:"correlation_id,omitempty"`
		}
		var in reqT
		ctx, auth, meta, ok := h.authenticatePost(w, r, &in, false)
		if !ok {
			return
		}
		fallback := studioFallbackPathForRoute(p, meta)
		if validateStoreIdentifier(in.ToolID, "tool_id") == nil {
			fallback = "/studio/tools/" + url.PathEscape(in.ToolID)
		}
		res, errEnv := h.cfg.ToolVersionSvc.RetireToolVersionReference(ctx, auth, ToolVersionLifecycleActionRequest{
			TenantRef: auth.TenantID, ToolID: in.ToolID, ToolVersion: in.ToolVersion,
			Reason: in.Reason, CorrelationID: in.CorrelationID,
		})
		if errEnv != nil {
			writeStudioPostError(w, r, auth, meta, errEnv, fallback)
			return
		}
		if res != nil {
			meta.version = res.Version.SemVer
		}
		writeStudioPostSuccess(w, r, meta, http.StatusOK, map[string]any{"tool": res, "historical_ref_resolvable": true}, fallback, "version-retired")

	case "/studio/tools/inputs/validate":
		type reqT struct {
			EnvironmentID        string             `json:"environment_id,omitempty"`
			ToolID               string             `json:"tool_id"`
			ToolVersion          string             `json:"tool_version,omitempty"`
			Contract             *ToolInputContract `json:"contract,omitempty"`
			RequireAuthoritative bool               `json:"require_authoritative,omitempty"`
			Bindings             []InputBinding     `json:"bindings"`
			CorrelationID        string             `json:"correlation_id,omitempty"`
		}
		var in reqT
		ctx, auth, meta, ok := h.authenticatePost(w, r, &in, true)
		if !ok {
			return
		}
		fallback := studioFallbackPathForRoute(p, meta)
		envID, envErr := resolveValidatedStudioEnv(auth, in.EnvironmentID, in.CorrelationID)
		if envErr != nil {
			writeStudioPostError(w, r, auth, meta, envErr, fallback)
			return
		}
		ctx = attachVerifiedStudioConsumerContext(ctx, auth, envID)
		out, err := h.cfg.ToolInputSvc.ValidateInputBindings(ctx, &auth, &ValidateInputBindingsRequest{
			TenantRef: TenantRef(auth.TenantID), EnvironmentID: envID, ToolID: in.ToolID,
			ToolVersion: in.ToolVersion, Contract: in.Contract,
			RequireAuthoritative: in.RequireAuthoritative, Bindings: in.Bindings,
			CorrelationID: in.CorrelationID,
		})
		if err != nil {
			writeStudioPostError(w, r, auth, meta, mapStudioErrToEnvelope(err), fallback)
			return
		}
		writeStudioPostSuccess(w, r, meta, http.StatusOK, out, fallback, "tool-inputs-validated")

	case "/studio/tools/inputs/prepare":
		type reqT struct {
			EnvironmentID string             `json:"environment_id,omitempty"`
			ToolID        string             `json:"tool_id"`
			ToolVersion   string             `json:"tool_version,omitempty"`
			Contract      *ToolInputContract `json:"contract,omitempty"`
			BaseBindings  []InputBinding     `json:"base_bindings"`
			Corrections   []InputBinding     `json:"corrections"`
			CorrelationID string             `json:"correlation_id,omitempty"`
		}
		var in reqT
		ctx, auth, meta, ok := h.authenticatePost(w, r, &in, false)
		if !ok {
			return
		}
		fallback := studioFallbackPathForRoute(p, meta)
		envID, envErr := resolveValidatedStudioEnv(auth, in.EnvironmentID, in.CorrelationID)
		if envErr != nil {
			writeStudioPostError(w, r, auth, meta, envErr, fallback)
			return
		}
		ctx = attachVerifiedStudioConsumerContext(ctx, auth, envID)
		out, err := h.cfg.ToolInputSvc.PrepareCorrectedBindings(ctx, &auth, &PrepareCorrectedBindingsRequest{
			TenantRef: TenantRef(auth.TenantID), EnvironmentID: envID, ToolID: in.ToolID,
			ToolVersion: in.ToolVersion, Contract: in.Contract,
			BaseBindings: in.BaseBindings, Corrections: in.Corrections, CorrelationID: in.CorrelationID,
		})
		if err != nil {
			writeStudioPostError(w, r, auth, meta, mapStudioErrToEnvelope(err), fallback)
			return
		}
		writeStudioPostSuccess(w, r, meta, http.StatusOK, out, fallback, "tool-inputs-prepared")

	case "/studio/tools/outputs/register":
		type reqT struct {
			Contract      ToolOutputContract `json:"contract"`
			CorrelationID string             `json:"correlation_id,omitempty"`
		}
		var in reqT
		ctx, auth, meta, ok := h.authenticatePost(w, r, &in, false)
		if !ok {
			return
		}
		in.Contract.TenantID = auth.TenantID
		if in.Contract.EnvironmentID == "" {
			in.Contract.EnvironmentID = auth.EnvironmentID
		}
		reg, errEnv := h.cfg.ToolOutputSvc.RegisterOutputContract(ctx, &auth, in.Contract, in.CorrelationID)
		if errEnv != nil {
			writeStudioPostError(w, r, auth, meta, errEnv, "/studio/tools")
			return
		}
		target := "/studio/tools"
		if reg != nil && validateStoreIdentifier(reg.ToolID, "tool_id") == nil {
			target = "/studio/tools/" + reg.ToolID
		}
		writeStudioPostSuccess(w, r, meta, http.StatusCreated, map[string]any{"contract": reg}, target, "tool-output-registered")

	case "/studio/tools/outputs/evaluate":
		type reqT struct {
			ToolID         string                  `json:"tool_id"`
			Raw            RawTechnicalOutputInput `json:"raw"`
			InlineContract *ToolOutputContract     `json:"inline_contract,omitempty"`
		}
		var in reqT
		ctx, auth, meta, ok := h.authenticatePost(w, r, &in, true)
		if !ok {
			return
		}
		fallback := studioFallbackPathForRoute(p, meta)
		out, errEnv := h.cfg.ToolOutputSvc.EvaluateTechnicalOutcome(ctx, &auth, TenantRef(auth.TenantID), in.ToolID, in.Raw, in.InlineContract)
		if errEnv != nil {
			writeStudioPostError(w, r, auth, meta, errEnv, fallback)
			return
		}
		writeStudioPostSuccess(w, r, meta, http.StatusOK, map[string]any{"outcome": out, "auto_promoted": false}, fallback, "tool-output-evaluated")

	case "/studio/tools/outputs/explain-error":
		type reqT struct {
			Outcome  *ToolExecutionOutcome `json:"outcome"`
			Contract *ToolOutputContract   `json:"contract,omitempty"`
		}
		var in reqT
		ctx, auth, meta, ok := h.authenticatePost(w, r, &in, true)
		if !ok {
			return
		}
		expl, errEnv := h.cfg.ToolOutputSvc.ExplainToolError(ctx, &auth, TenantRef(auth.TenantID), in.Outcome, in.Contract)
		if errEnv != nil {
			writeStudioPostError(w, r, auth, meta, errEnv, "/studio/tools")
			return
		}
		writeStudioPostSuccess(w, r, meta, http.StatusOK, expl, "/studio/tools", "tool-error-explained")

	case "/studio/tools/outputs/consumer-link":
		type reqT struct {
			EnvironmentRef   string                  `json:"environment_ref,omitempty"`
			ToolID           string                  `json:"tool_id"`
			TargetProduct    string                  `json:"target_product"`
			TargetObjectRef  string                  `json:"target_object_ref"`
			Raw              RawTechnicalOutputInput `json:"raw"`
			RequalifyAs      string                  `json:"requalify_as,omitempty"`
			AutoCreateObject bool                    `json:"auto_create_object,omitempty"`
			CorrelationID    string                  `json:"correlation_id,omitempty"`
		}
		var in reqT
		ctx, auth, meta, ok := h.authenticatePost(w, r, &in, false)
		if !ok {
			return
		}
		fallback := studioFallbackPathForRoute(p, meta)
		envRef := strings.TrimSpace(in.EnvironmentRef)
		if envRef == "" {
			envRef = auth.EnvironmentID
		}
		sealedOutcome, evalErr := h.cfg.ToolOutputSvc.EvaluateTechnicalOutcome(ctx, &auth, TenantRef(auth.TenantID), in.ToolID, in.Raw, nil)
		if evalErr != nil {
			writeStudioPostError(w, r, auth, meta, evalErr, fallback)
			return
		}
		link, errEnv := h.cfg.ToolOutputSvc.PrepareConsumerOutputLink(ctx, &auth, ConsumerOutputLinkRequest{
			TenantRef: TenantRef(auth.TenantID), EnvironmentRef: envRef,
			TargetProduct: in.TargetProduct, TargetObjectRef: in.TargetObjectRef,
			Outcome: sealedOutcome, RequalifyAs: in.RequalifyAs,
			AutoCreateObject: in.AutoCreateObject, CorrelationID: in.CorrelationID,
		})
		if errEnv != nil {
			writeStudioPostError(w, r, auth, meta, errEnv, fallback)
			return
		}
		writeStudioPostSuccess(w, r, meta, http.StatusOK, link, fallback, "tool-consumer-linked")

	case "/studio/tools/eligibility":
		type reqT struct {
			EnvironmentID             string         `json:"environment_id,omitempty"`
			ToolID                    string         `json:"tool_id"`
			ToolVersion               string         `json:"tool_version"`
			GovernAuthorityRef        string         `json:"govern_authority_ref,omitempty"`
			Bindings                  []InputBinding `json:"bindings,omitempty"`
			RequireAvailableReference bool           `json:"require_available_reference,omitempty"`
			CorrelationID             string         `json:"correlation_id,omitempty"`
		}
		var in reqT
		ctx, auth, meta, ok := h.authenticatePost(w, r, &in, true)
		if !ok {
			return
		}
		fallback := studioFallbackPathForRoute(p, meta)
		envID, envErr := resolveValidatedStudioEnv(auth, in.EnvironmentID, in.CorrelationID)
		if envErr != nil {
			writeStudioPostError(w, r, auth, meta, envErr, fallback)
			return
		}
		stampStudioBindingScopes(in.Bindings, auth.TenantID, envID)
		ctx = attachVerifiedStudioConsumerContext(ctx, auth, envID)
		res, errEnv := h.cfg.EligibilitySvc.EvaluateEligibility(ctx, auth, EvaluateEligibilityRequest{
			TenantRef: auth.TenantID, EnvironmentID: envID, ToolID: in.ToolID,
			ToolVersion: in.ToolVersion, GovernAuthorityRef: in.GovernAuthorityRef,
			Bindings: in.Bindings, RequireAvailableReference: in.RequireAvailableReference,
			CorrelationID: in.CorrelationID,
		})
		if errEnv != nil {
			writeStudioPostError(w, r, auth, meta, errEnv, fallback)
			return
		}
		writeStudioPostSuccess(w, r, meta, http.StatusOK, res, fallback, "tool-eligibility-evaluated")

	case "/studio/tools/dependencies/validate":
		type reqT struct {
			EnvironmentID      string               `json:"environment_id,omitempty"`
			RefID              string               `json:"ref_id"`
			Kind               StudioDependencyKind `json:"kind"`
			TargetAssetKind    AssetKind            `json:"target_asset_kind"`
			ExpectedSecretType string               `json:"expected_secret_type,omitempty"`
			RequiredScope      string               `json:"required_scope,omitempty"`
			CorrelationID      string               `json:"correlation_id,omitempty"`
		}
		var in reqT
		ctx, auth, meta, ok := h.authenticatePost(w, r, &in, true)
		if !ok {
			return
		}
		envID, envErr := resolveValidatedStudioEnv(auth, in.EnvironmentID, in.CorrelationID)
		if envErr != nil {
			writeStudioPostError(w, r, auth, meta, envErr, "/studio/tools")
			return
		}
		ctx = attachVerifiedStudioConsumerContext(ctx, auth, envID)
		res, errEnv := h.cfg.DependencySvc.ValidateDependencyAvailability(ctx, auth, ValidateDependencyRequest{
			TenantRef: auth.TenantID, EnvironmentID: envID, RefID: in.RefID,
			Kind: in.Kind, TargetAssetKind: in.TargetAssetKind,
			ExpectedSecretType: in.ExpectedSecretType, RequiredScope: in.RequiredScope,
			CorrelationID: in.CorrelationID,
		})
		if errEnv != nil {
			writeStudioPostError(w, r, auth, meta, errEnv, "/studio/tools")
			return
		}
		writeStudioPostSuccess(w, r, meta, http.StatusOK, res, "/studio/tools", "dependency-validated")

	case "/studio/tools/dependencies/bind":
		type reqT struct {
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
		var in reqT
		ctx, auth, meta, ok := h.authenticatePost(w, r, &in, false)
		if !ok {
			return
		}
		fallback := "/studio/tools"
		if validateStoreIdentifier(in.AssetID, "tool_id") == nil {
			fallback = "/studio/tools/" + in.AssetID
		}
		envID, envErr := resolveValidatedStudioEnv(auth, in.EnvironmentID, in.CorrelationID)
		if envErr != nil {
			writeStudioPostError(w, r, auth, meta, envErr, fallback)
			return
		}
		ctx = attachVerifiedStudioConsumerContext(ctx, auth, envID)
		binding, errEnv := h.cfg.DependencySvc.BindDependencyReference(ctx, auth, BindDependencyRequest{
			TenantRef: auth.TenantID, EnvironmentID: envID, AssetID: in.AssetID,
			AssetKind: in.AssetKind, AssetVersion: in.AssetVersion, RefID: in.RefID,
			Kind: in.Kind, Purpose: in.Purpose, ExpectedSecretType: in.ExpectedSecretType,
			RequiredScope: in.RequiredScope, CorrelationID: in.CorrelationID,
		})
		if errEnv != nil {
			writeStudioPostError(w, r, auth, meta, errEnv, fallback)
			return
		}
		writeStudioPostSuccess(w, r, meta, http.StatusCreated, binding, fallback, "dependency-bound")

	case "/studio/tools/dependencies/refresh":
		type reqT struct {
			EnvironmentID string `json:"environment_id,omitempty"`
			BindingID     string `json:"binding_id"`
			CorrelationID string `json:"correlation_id,omitempty"`
		}
		var in reqT
		ctx, auth, meta, ok := h.authenticatePost(w, r, &in, false)
		if !ok {
			return
		}
		envID, envErr := resolveValidatedStudioEnv(auth, in.EnvironmentID, in.CorrelationID)
		if envErr != nil {
			writeStudioPostError(w, r, auth, meta, envErr, "/studio/tools")
			return
		}
		ctx = attachVerifiedStudioConsumerContext(ctx, auth, envID)
		binding, errEnv := h.cfg.DependencySvc.RefreshDependencyHealth(ctx, auth, RefreshDependencyHealthRequest{
			TenantRef: auth.TenantID, EnvironmentID: envID, BindingID: in.BindingID, CorrelationID: in.CorrelationID,
		})
		if errEnv != nil {
			writeStudioPostError(w, r, auth, meta, errEnv, "/studio/tools")
			return
		}
		target := "/studio/tools"
		if binding != nil && validateStoreIdentifier(binding.AssetID, "tool_id") == nil {
			target = "/studio/tools/" + binding.AssetID
		}
		writeStudioPostSuccess(w, r, meta, http.StatusOK, binding, target, "dependency-refreshed")

	case "/studio/tool-calls/prepare":
		type reqT struct {
			EnvironmentID             string         `json:"environment_id,omitempty"`
			ToolID                    string         `json:"tool_id"`
			ToolVersion               string         `json:"tool_version"`
			CallerProduct             string         `json:"caller_product"`
			CallerObjectRef           string         `json:"caller_object_ref"`
			Reason                    string         `json:"reason"`
			Targets                   []string       `json:"targets,omitempty"`
			Bindings                  []InputBinding `json:"bindings,omitempty"`
			RuntimeSource             string         `json:"runtime_source"`
			RuntimeProviderRefs       []string       `json:"runtime_provider_refs,omitempty"`
			GovernAuthorityRef        string         `json:"govern_authority_ref,omitempty"`
			ReturnOrigin              string         `json:"return_origin"`
			TraceRef                  string         `json:"trace_ref,omitempty"`
			CorrelationID             string         `json:"correlation_id,omitempty"`
			RequireAvailableReference bool           `json:"require_available_reference,omitempty"`
		}
		var in reqT
		ctx, auth, meta, ok := h.authenticatePost(w, r, &in, false)
		if !ok {
			return
		}
		fallback := "/studio/tool-calls"
		if validateStoreIdentifier(in.ToolID, "tool_id") == nil {
			fallback = "/studio/tools/" + in.ToolID
		}
		envID, envErr := resolveValidatedStudioEnv(auth, in.EnvironmentID, in.CorrelationID)
		if envErr != nil {
			writeStudioPostError(w, r, auth, meta, envErr, fallback)
			return
		}
		stampStudioBindingScopes(in.Bindings, auth.TenantID, envID)
		ctx = attachVerifiedStudioConsumerContext(ctx, auth, envID)
		rec, errEnv := h.cfg.ToolCallSvc.PrepareToolCall(ctx, auth, PrepareToolCallRequest{
			TenantRef: auth.TenantID, EnvironmentID: envID, ToolID: in.ToolID,
			ToolVersion: in.ToolVersion, CallerProduct: in.CallerProduct,
			CallerObjectRef: in.CallerObjectRef, Reason: in.Reason, Targets: in.Targets,
			Bindings: in.Bindings, RuntimeSource: in.RuntimeSource,
			RuntimeProviderRefs: in.RuntimeProviderRefs, GovernAuthorityRef: in.GovernAuthorityRef,
			ReturnOrigin: in.ReturnOrigin, TraceRef: in.TraceRef, CorrelationID: in.CorrelationID,
			RequireAvailableReference: in.RequireAvailableReference,
		})
		if errEnv != nil {
			writeStudioPostError(w, r, auth, meta, errEnv, fallback)
			return
		}
		target := "/studio/tool-calls"
		if rec != nil && validateStoreIdentifier(rec.CallID, "call_id") == nil {
			target = "/studio/tool-calls/" + rec.CallID
		}
		writeStudioPostSuccess(w, r, meta, http.StatusCreated, map[string]any{"tool_call": rec}, target, "call-prepared")

	case "/studio/tool-calls/submit":
		type reqT struct {
			EnvironmentID string `json:"environment_id,omitempty"`
			CallID        string `json:"call_id"`
			CorrelationID string `json:"correlation_id,omitempty"`
		}
		var in reqT
		ctx, auth, meta, ok := h.authenticatePost(w, r, &in, false)
		if !ok {
			return
		}
		fallback := studioFallbackPathForRoute(p, meta)
		envID, envErr := resolveValidatedStudioEnv(auth, in.EnvironmentID, in.CorrelationID)
		if envErr != nil {
			writeStudioPostError(w, r, auth, meta, envErr, fallback)
			return
		}
		ctx = attachVerifiedStudioConsumerContext(ctx, auth, envID)
		rec, errEnv := h.cfg.ToolCallSvc.MarkCallSubmitted(ctx, auth, auth.TenantID, envID, in.CallID, in.CorrelationID)
		if errEnv != nil {
			writeStudioPostError(w, r, auth, meta, errEnv, fallback)
			return
		}
		target := fallback
		if rec != nil && validateStoreIdentifier(rec.CallID, "call_id") == nil {
			target = "/studio/tool-calls/" + rec.CallID
		}
		writeStudioPostSuccess(w, r, meta, http.StatusOK, map[string]any{"tool_call": rec}, target, "call-submitted")

	case "/studio/tool-calls/cancel":
		type reqT struct {
			EnvironmentID string `json:"environment_id,omitempty"`
			CallID        string `json:"call_id"`
			Reason        string `json:"reason"`
			CorrelationID string `json:"correlation_id,omitempty"`
		}
		var in reqT
		ctx, auth, meta, ok := h.authenticatePost(w, r, &in, false)
		if !ok {
			return
		}
		fallback := studioFallbackPathForRoute(p, meta)
		envID := strings.TrimSpace(in.EnvironmentID)
		if envID == "" {
			envID = auth.EnvironmentID
		}
		rec, errEnv := h.cfg.ToolCallSvc.RequestCancel(ctx, auth, CancelToolCallRequest{
			TenantRef: auth.TenantID, EnvironmentID: envID, CallID: in.CallID,
			Reason: in.Reason, CorrelationID: in.CorrelationID,
		})
		if errEnv != nil {
			writeStudioPostError(w, r, auth, meta, errEnv, fallback)
			return
		}
		target := fallback
		if rec != nil && validateStoreIdentifier(rec.CallID, "call_id") == nil {
			target = "/studio/tool-calls/" + rec.CallID
		}
		writeStudioPostSuccess(w, r, meta, http.StatusOK, map[string]any{"tool_call": rec}, target, "call-cancel-requested")

	case "/studio/tool-calls/handoff":
		type reqT struct {
			CallID             string `json:"call_id"`
			DestinationProduct string `json:"destination_product"`
		}
		var in reqT
		ctx, auth, meta, ok := h.authenticatePost(w, r, &in, false)
		if !ok {
			return
		}
		fallback := studioFallbackPathForRoute(p, meta)
		pkg, errEnv := h.cfg.ToolCallSvc.PrepareCrossProductHandoff(ctx, auth, auth.TenantID, in.CallID, in.DestinationProduct)
		if errEnv != nil {
			writeStudioPostError(w, r, auth, meta, errEnv, fallback)
			return
		}
		writeStudioPostSuccess(w, r, meta, http.StatusOK, pkg, fallback, "call-handoff-prepared")

	case "/studio/control-room/reconcile":
		type reqT struct {
			EnvironmentID    string                    `json:"environment_id,omitempty"`
			CallID           string                    `json:"call_id"`
			ToolID           string                    `json:"tool_id,omitempty"`
			ToolVersion      string                    `json:"tool_version,omitempty"`
			RunID            string                    `json:"run_id,omitempty"`
			EventID          string                    `json:"event_id"`
			RuntimeSource    string                    `json:"runtime_source"`
			TargetState      ToolCallLifecycleState    `json:"target_state"`
			ProgressPercent  int                       `json:"progress_percent,omitempty"`
			Message          string                    `json:"message,omitempty"`
			Warnings         []string                  `json:"warnings,omitempty"`
			Errors           []string                  `json:"errors,omitempty"`
			ProducedRefs     []string                  `json:"produced_refs,omitempty"`
			ReceiptID        string                    `json:"receipt_id,omitempty"`
			AuthorityID      string                    `json:"authority_id,omitempty"`
			OutputDigest     string                    `json:"output_digest,omitempty"`
			ExecutionReceipt *ToolCallExecutionReceipt `json:"execution_receipt,omitempty"`
			EventTime        string                    `json:"event_time"`
			FreshnessTTLSec  int64                     `json:"freshness_ttl_seconds,omitempty"`
			CorrelationID    string                    `json:"correlation_id,omitempty"`
		}
		var in reqT
		ctx, auth, meta, ok := h.authenticatePost(w, r, &in, false)
		if !ok {
			return
		}
		if h.cfg.RuntimeReconcilerResolver == nil {
			writeStudioPostError(w, r, auth, meta, NewError(ErrorCodePermissionDenied, "server runtime reconciler resolver is not configured", GenerateCorrelationID(), http.StatusForbidden, false), "/studio/control-room")
			return
		}
		reconciler, recOK := h.cfg.RuntimeReconcilerResolver(r, auth)
		if !recOK {
			writeStudioPostError(w, r, auth, meta, NewError(ErrorCodePermissionDenied, "caller is not an authenticated runtime reconciler", GenerateCorrelationID(), http.StatusForbidden, false), "/studio/control-room")
			return
		}
		evTime, pErr := time.Parse(time.RFC3339, strings.TrimSpace(in.EventTime))
		if pErr != nil {
			writeStudioPostError(w, r, auth, meta, NewError(ErrorCodeInvalidInput, "invalid event_time RFC3339 timestamp", GenerateCorrelationID(), http.StatusBadRequest, false), "/studio/control-room")
			return
		}
		envID := strings.TrimSpace(in.EnvironmentID)
		if envID == "" {
			envID = auth.EnvironmentID
		}
		var ttl time.Duration
		if in.FreshnessTTLSec > 0 {
			ttl = time.Duration(in.FreshnessTTLSec) * time.Second
		}
		ctx = WithAuthenticatedRuntimeReconciler(ctx, reconciler)
		rec, errEnv := h.cfg.ToolCallSvc.ReconcileRuntimeStatus(ctx, auth, ReconcileRuntimeStatusRequest{
			TenantRef: auth.TenantID, EnvironmentID: envID, CallID: in.CallID,
			ToolID: in.ToolID, ToolVersion: in.ToolVersion, RunID: in.RunID,
			EventID: in.EventID, RuntimeSource: in.RuntimeSource, TargetState: in.TargetState,
			ProgressPercent: in.ProgressPercent, Message: in.Message, Warnings: in.Warnings,
			Errors: in.Errors, ProducedRefs: in.ProducedRefs, ReceiptID: in.ReceiptID,
			AuthorityID: in.AuthorityID, OutputDigest: in.OutputDigest,
			ExecutionReceipt: in.ExecutionReceipt, EventTime: evTime.UTC(),
			FreshnessTTL: ttl, CorrelationID: in.CorrelationID,
		})
		if errEnv != nil {
			writeStudioPostError(w, r, auth, meta, errEnv, "/studio/control-room")
			return
		}
		writeStudioPostSuccess(w, r, meta, http.StatusOK, map[string]any{"tool_call": rec.Call, "duplicate_ignored": rec.DuplicateIgnored, "auto_promoted": false}, "/studio/control-room", "control-room-reconciled")
	}
}

// stampStudioBindingScopes fills empty tenant/environment scopes on browser form bindings
// strictly from the server-verified auth/env context without masking explicit cross-tenant mismatches.
func stampStudioBindingScopes(bindings []InputBinding, tenantID, envID string) {
	for i := range bindings {
		if strings.TrimSpace(bindings[i].TenantID) == "" {
			bindings[i].TenantID = tenantID
		}
		if strings.TrimSpace(bindings[i].EnvironmentID) == "" {
			bindings[i].EnvironmentID = envID
		}
		if bindings[i].SecretRef != nil {
			bindings[i].SecretRef.Mask()
			if strings.TrimSpace(bindings[i].SecretRef.TenantID) == "" {
				bindings[i].SecretRef.TenantID = tenantID
			}
			if strings.TrimSpace(bindings[i].SecretRef.EnvironmentID) == "" {
				bindings[i].SecretRef.EnvironmentID = envID
			}
		}
		if bindings[i].EntityRef != nil {
			if strings.TrimSpace(bindings[i].EntityRef.TenantID) == "" {
				bindings[i].EntityRef.TenantID = tenantID
			}
			if strings.TrimSpace(bindings[i].EntityRef.EnvironmentID) == "" {
				bindings[i].EntityRef.EnvironmentID = envID
			}
		}
		if bindings[i].QueryAssetRef != nil {
			if strings.TrimSpace(bindings[i].QueryAssetRef.TenantID) == "" {
				bindings[i].QueryAssetRef.TenantID = tenantID
			}
			if strings.TrimSpace(bindings[i].QueryAssetRef.EnvironmentID) == "" {
				bindings[i].QueryAssetRef.EnvironmentID = envID
			}
		}
	}
}
