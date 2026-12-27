package platformsettings

import (
	"context"
	"crypto/subtle"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	contextenvelope "github.com/tobianahillel-afk/cmdr/product-runtime/context-envelope"
)

// TechnicalOwnerRequestResolver extracts a server-verified external technical owner identity
// from an authenticated request (SET-02). Self-declared HTTP body fields NEVER suffice.
type TechnicalOwnerRequestResolver func(r *http.Request, auth AuthContext) (AuthenticatedTechnicalOwner, bool)

// HealthProducerRequestResolver extracts a server-verified technical health producer identity
// from an authenticated request (SET-04 / SET-05). Self-declared HTTP body fields NEVER suffice.
type HealthProducerRequestResolver func(r *http.Request, auth AuthContext) (AuthenticatedHealthProducer, bool)

// SettingsHTTPConfig wires the fail-closed server-authorized Platform Settings HTTP/HTML host:
//   - GET /settings/context, POST /settings/context/{project,evaluate-return}
//   - GET /settings/secrets[/{ref_id}], POST /settings/secrets/{register,validate,transition,handoff,external-outcome}
//   - GET /settings/dependencies[/{ref_id}], POST /settings/dependencies/{upsert,health,consumers,revoke}
type SettingsHTTPConfig struct {
	Sessions               SettingsSessionResolver
	ContextSvc             *ContextPreservationService
	SecretsSvc             *SecretReferenceService
	DependenciesSvc        *DependencyProjectionService
	TechnicalOwnerResolver TechnicalOwnerRequestResolver
	HealthProducerResolver HealthProducerRequestResolver
	CSRFSecret             []byte
	Now                    func() time.Time
}

type settingsHTTPHandler struct {
	cfg        SettingsHTTPConfig
	csrfSecret []byte
	now        func() time.Time
}

// NewSettingsHTTPHandler constructs the fail-closed server-authorized Platform Settings HTTP/HTML handler.
func NewSettingsHTTPHandler(cfg SettingsHTTPConfig) (http.Handler, error) {
	if cfg.Sessions == nil || cfg.ContextSvc == nil || cfg.SecretsSvc == nil || cfg.DependenciesSvc == nil {
		return nil, errors.New("settings HTTP handler requires non-nil sessions, context, secrets, and dependencies services")
	}
	if len(cfg.CSRFSecret) < 32 {
		return nil, errors.New("settings HTTP handler requires CSRF secret >= 32 bytes")
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	return &settingsHTTPHandler{
		cfg:        cfg,
		csrfSecret: append([]byte(nil), cfg.CSRFSecret...),
		now:        nowFn,
	}, nil
}

func validSettingsUIState(v string) bool {
	switch v {
	case "", "loading", "empty", "partial", "stale", "partial-stale", "error", "offline":
		return true
	default:
		return false
	}
}

func settingsEntryAllowsGET(entry contextenvelope.RouteEntry) bool {
	for _, m := range entry.Methods {
		if strings.EqualFold(m, http.MethodGet) {
			return true
		}
	}
	return false
}

func safeSettingsReturnPath(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" || !strings.HasPrefix(raw, "/") || strings.HasPrefix(raw, "//") ||
		strings.Contains(raw, "..") || strings.ContainsAny(raw, "\r\n\x00\\?") || len(raw) > 256 {
		return ""
	}
	if entry, _, ok := settingsRegistry.Lookup(raw); ok && entry.SurfaceKind == contextenvelope.SurfaceMountedHTTP && settingsEntryAllowsGET(entry) {
		return raw
	}
	for _, mounted := range []string{
		"/command/work-queue", "/command/incident-detail", "/command/incidents", "/command/tasks",
		"/command/bulk", "/command/escalations", "/case-timeline", "/investigate/timeline",
		"/investigate/event-search", "/investigate/jobs", "/investigate/hunts", "/investigate/saved-queries",
		"/investigate/cases", "/studio/library", "/studio/tools", "/studio/tool-calls", "/studio/control-room",
	} {
		if raw == mounted {
			return raw
		}
	}
	return ""
}

func settingsWantsJSON(r *http.Request) bool {
	acc := strings.ToLower(r.Header.Get("Accept"))
	return strings.Contains(acc, "application/json") && !strings.Contains(acc, "text/html")
}

func mapSettingsErrStatus(err error) (int, string) {
	switch {
	case err == nil:
		return http.StatusOK, ""
	case errors.Is(err, ErrRawSecretRejected):
		return http.StatusBadRequest, ErrRawSecretRejected.Error()
	case errors.Is(err, ErrInvalidIdentifier), errors.Is(err, ErrInvalidState), errors.Is(err, ErrInvalidTransition),
		errors.Is(err, ErrInvalidTimestamp), errors.Is(err, ErrInvalidDependencyKind), errors.Is(err, ErrMissingTenant),
		errors.Is(err, ErrWildcardScope), errors.Is(err, ErrHandoffMismatch):
		return http.StatusBadRequest, "invalid-request"
	case errors.Is(err, ErrPermissionDenied), errors.Is(err, ErrCrossTenant), errors.Is(err, ErrCrossEnvironment),
		errors.Is(err, ErrSoDViolation), errors.Is(err, ErrStepUpRequired), errors.Is(err, ErrGovernancePolicyBlocked),
		errors.Is(err, ErrUnauthorizedTechnicalOwner), errors.Is(err, ErrUnauthorizedHealthReport):
		return http.StatusForbidden, "permission-denied"
	case errors.Is(err, ErrNotFound), errors.Is(err, ErrHandoffNotFound):
		return http.StatusNotFound, "not-found"
	case errors.Is(err, ErrAlreadyExists), errors.Is(err, ErrVersionConflict), errors.Is(err, ErrOfflineMutationForbidden),
		errors.Is(err, ErrExternalOwnerUnassigned), errors.Is(err, ErrHandoffAlreadyCompleted),
		errors.Is(err, ErrHandoffExpired), errors.Is(err, ErrStaleHealthEvidence):
		return http.StatusConflict, err.Error()
	default:
		return http.StatusServiceUnavailable, "service-unavailable"
	}
}

func (h *settingsHTTPHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r == nil || r.URL == nil {
		writeSettingsJSON(w, http.StatusBadRequest, map[string]string{"error": "bad-request"})
		return
	}
	p := r.URL.Path
	switch {
	case p == "/settings/context" || p == "/settings/secrets" || p == "/settings/dependencies" ||
		strings.HasPrefix(p, "/settings/secrets/") || strings.HasPrefix(p, "/settings/dependencies/"):
		switch p {
		case "/settings/secrets/register", "/settings/secrets/validate", "/settings/secrets/transition",
			"/settings/secrets/handoff", "/settings/secrets/external-outcome",
			"/settings/dependencies/upsert", "/settings/dependencies/health",
			"/settings/dependencies/consumers", "/settings/dependencies/revoke":
			h.servePost(w, r, p)
			return
		default:
			h.serveGet(w, r, p)
			return
		}
	case p == "/settings/context/project" || p == "/settings/context/evaluate-return":
		h.servePost(w, r, p)
		return
	default:
		writeSettingsJSON(w, http.StatusNotFound, map[string]string{"error": "not-found"})
	}
}

func (h *settingsHTTPHandler) serveGet(w http.ResponseWriter, r *http.Request, p string) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		writeSettingsJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method-not-allowed"})
		return
	}
	if (r.Body != nil && r.Body != http.NoBody) || len(r.TransferEncoding) != 0 || len(r.URL.RawQuery) > 4096 {
		writeSettingsJSON(w, http.StatusBadRequest, map[string]string{"error": "bad-request"})
		return
	}
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		writeSettingsJSON(w, http.StatusBadRequest, map[string]string{"error": "bad-query"})
		return
	}
	for k, vs := range q {
		switch k {
		case "ui_state", "return", "kind":
			if len(vs) != 1 || len(vs[0]) > 256 || strings.ContainsAny(vs[0], "\x00\r\n") {
				writeSettingsJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid-query"})
				return
			}
			if k == "kind" && p != "/settings/dependencies" {
				writeSettingsJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid-query"})
				return
			}
		default:
			// Reject client-supplied tenant, principal, permission, step_up, or unknown parameters.
			writeSettingsJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid-query"})
			return
		}
	}
	uiState := q.Get("ui_state")
	if !validSettingsUIState(uiState) {
		writeSettingsJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid-ui-state"})
		return
	}

	ctx, auth, sErr := h.cfg.Sessions.ResolveSettingsSession(r)
	if sErr != nil || ctx == nil || ctx.Err() != nil {
		writeSettingsJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
		return
	}
	wantsJSON := settingsWantsJSON(r)
	csrfTok := ComputeSettingsCSRFTokenForRequest(h.csrfSecret, auth, r)
	retPath := safeSettingsReturnPath(q.Get("return"))

	switch {
	case p == "/settings/context":
		records, lErr := h.cfg.ContextSvc.ListContextDiagnosticsForScope(auth, auth.TenantID)
		if lErr != nil {
			st, code := mapSettingsErrStatus(lErr)
			if wantsJSON {
				writeSettingsJSON(w, st, map[string]string{"error": code})
				return
			}
			writeSettingsHTML(w, st, renderSettingsDeniedHTML(auth, "Permission Denied", "Permission denied for Platform Settings context diagnostics."))
			return
		}
		eff := uiState
		if eff == "" {
			if auth.Offline {
				eff = "offline"
			} else if len(records) == 0 {
				eff = "empty"
			}
		}
		if wantsJSON {
			writeSettingsJSON(w, http.StatusOK, map[string]any{
				"tenant_id": auth.TenantID, "environment_id": auth.EnvironmentID,
				"diagnostics": records, "ui_state": eff, "csrf_token": csrfTok,
			})
			return
		}
		writeSettingsHTML(w, http.StatusOK, renderSettingsContextPageHTML(auth, records, eff, csrfTok, retPath))

	case p == "/settings/secrets":
		refs, lErr := h.cfg.SecretsSvc.ListSecretReferences(ctx, auth, auth.TenantID)
		if lErr != nil {
			st, code := mapSettingsErrStatus(lErr)
			if wantsJSON {
				writeSettingsJSON(w, st, map[string]string{"error": code})
				return
			}
			writeSettingsHTML(w, st, renderSettingsDeniedHTML(auth, "Sensitive Metadata Unavailable", "Sensitive metadata unavailable: caller lacks secret reference read authority."))
			return
		}
		eff := uiState
		if eff == "" {
			if auth.Offline {
				eff = "offline"
			} else if len(refs) == 0 {
				eff = "empty"
			} else {
				hasStale := false
				for _, rp := range refs {
					if rp != nil && rp.IsStale {
						hasStale = true
						break
					}
				}
				if hasStale {
					eff = "stale"
				}
			}
		}
		if wantsJSON {
			writeSettingsJSON(w, http.StatusOK, map[string]any{
				"tenant_id": auth.TenantID, "environment_id": auth.EnvironmentID,
				"secrets": refs, "value_exposed": false, "masked_value": MaskedSecretMarker,
				"ui_state": eff, "csrf_token": csrfTok,
			})
			return
		}
		writeSettingsHTML(w, http.StatusOK, renderSettingsSecretsListHTML(auth, refs, eff, csrfTok, retPath))

	case strings.HasPrefix(p, "/settings/secrets/"):
		refID := strings.TrimPrefix(p, "/settings/secrets/")
		if !validIdentifier(refID) || strings.Contains(refID, "/") {
			writeSettingsJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid-ref-id"})
			return
		}
		proj, iErr := h.cfg.SecretsSvc.InspectSecretReference(ctx, auth, InspectSecretReferenceRequest{
			TenantID: auth.TenantID, EnvironmentID: auth.EnvironmentID, RefID: refID,
		})
		if iErr != nil {
			st, code := mapSettingsErrStatus(iErr)
			if wantsJSON {
				writeSettingsJSON(w, st, map[string]string{"error": code})
				return
			}
			if st == http.StatusForbidden {
				writeSettingsHTML(w, st, renderSettingsDeniedHTML(auth, "Sensitive Metadata Unavailable", "Sensitive metadata unavailable."))
				return
			}
			writeSettingsJSON(w, st, map[string]string{"error": code})
			return
		}
		handoffs, _ := h.cfg.SecretsSvc.ListExternalOperationHandoffs(ctx, auth, auth.TenantID, refID)
		audit, _ := h.cfg.SecretsSvc.ListAuditEvents(ctx, auth, auth.TenantID, refID)
		eff := uiState
		if eff == "" {
			if auth.Offline {
				eff = "offline"
			} else if proj.IsStale {
				eff = "stale"
			}
		}
		if wantsJSON {
			writeSettingsJSON(w, http.StatusOK, map[string]any{
				"projection": proj, "handoffs": handoffs, "audit": audit,
				"ui_state": eff, "csrf_token": csrfTok,
			})
			return
		}
		writeSettingsHTML(w, http.StatusOK, renderSettingsSecretDetailHTML(auth, proj, handoffs, audit, eff, csrfTok, retPath))

	case p == "/settings/dependencies":
		kindFilter := DependencyKind(strings.TrimSpace(q.Get("kind")))
		if kindFilter != "" && !kindFilter.IsValid() {
			writeSettingsJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid-dependency-kind"})
			return
		}
		deps, lErr := h.cfg.DependenciesSvc.ListProjections(ctx, auth, auth.TenantID, auth.EnvironmentID, "", kindFilter)
		if lErr != nil {
			st, code := mapSettingsErrStatus(lErr)
			if wantsJSON {
				writeSettingsJSON(w, st, map[string]string{"error": code})
				return
			}
			writeSettingsHTML(w, st, renderSettingsDeniedHTML(auth, "Permission Denied", "Permission denied for Platform Settings dependency projections."))
			return
		}
		eff := uiState
		if eff == "" {
			if auth.Offline {
				eff = "offline"
			} else if len(deps) == 0 {
				eff = "empty"
			} else {
				hasStale, hasDegraded := false, false
				for _, d := range deps {
					if d.HealthState == DependencyStateStale {
						hasStale = true
					} else if d.HealthState == DependencyStateDegraded || d.HealthState == DependencyStateUnavailable {
						hasDegraded = true
					}
				}
				switch {
				case hasStale && hasDegraded:
					eff = "partial-stale"
				case hasStale:
					eff = "stale"
				case hasDegraded:
					eff = "partial"
				}
			}
		}
		if wantsJSON {
			writeSettingsJSON(w, http.StatusOK, map[string]any{
				"tenant_id": auth.TenantID, "environment_id": auth.EnvironmentID,
				"dependencies": deps, "ui_state": eff, "csrf_token": csrfTok,
			})
			return
		}
		writeSettingsHTML(w, http.StatusOK, renderSettingsDependenciesListHTML(auth, deps, eff, csrfTok, retPath))

	case strings.HasPrefix(p, "/settings/dependencies/"):
		refID := strings.TrimPrefix(p, "/settings/dependencies/")
		if !validIdentifier(refID) || strings.Contains(refID, "/") {
			writeSettingsJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid-ref-id"})
			return
		}
		dep, iErr := h.cfg.DependenciesSvc.InspectProjection(ctx, auth, auth.TenantID, auth.EnvironmentID, refID, "")
		if iErr != nil {
			st, code := mapSettingsErrStatus(iErr)
			if wantsJSON {
				writeSettingsJSON(w, st, map[string]string{"error": code})
				return
			}
			if st == http.StatusForbidden {
				writeSettingsHTML(w, st, renderSettingsDeniedHTML(auth, "Permission Denied", "Permission denied."))
				return
			}
			writeSettingsJSON(w, st, map[string]string{"error": code})
			return
		}
		eff := uiState
		if eff == "" {
			if auth.Offline {
				eff = "offline"
			} else if dep.HealthState == DependencyStateStale {
				eff = "stale"
			} else if dep.HealthState == DependencyStateDegraded || dep.HealthState == DependencyStateUnavailable {
				eff = "partial"
			}
		}
		if wantsJSON {
			writeSettingsJSON(w, http.StatusOK, map[string]any{
				"dependency": dep, "ui_state": eff, "csrf_token": csrfTok,
			})
			return
		}
		writeSettingsHTML(w, http.StatusOK, renderSettingsDependencyDetailHTML(auth, dep, eff, csrfTok, retPath))
	}
}

func (h *settingsHTTPHandler) authenticatePost(w http.ResponseWriter, r *http.Request, dst any, allowOffline bool) (context.Context, AuthContext, bool) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeSettingsJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method-not-allowed"})
		return nil, AuthContext{}, false
	}
	if !checkSettingsSameOrigin(r) {
		writeSettingsJSON(w, http.StatusForbidden, map[string]string{"error": "cross-origin-forbidden"})
		return nil, AuthContext{}, false
	}
	ctx, auth, sErr := h.cfg.Sessions.ResolveSettingsSession(r)
	if sErr != nil || ctx == nil || ctx.Err() != nil {
		writeSettingsJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
		return nil, AuthContext{}, false
	}
	csrfField, st := decodeSettingsPostBody(w, r, dst)
	if st != http.StatusOK {
		writeSettingsJSON(w, st, map[string]string{"error": "invalid-request"})
		return nil, AuthContext{}, false
	}
	csrfHdr := strings.TrimSpace(r.Header.Get("X-CSRF-Token"))
	csrfCand := csrfField
	if csrfCand == "" {
		csrfCand = csrfHdr
	} else if csrfHdr != "" && subtle.ConstantTimeCompare([]byte(csrfCand), []byte(csrfHdr)) != 1 {
		writeSettingsJSON(w, http.StatusForbidden, map[string]string{"error": "csrf-mismatch"})
		return nil, AuthContext{}, false
	}
	if !VerifySettingsCSRFTokenForRequest(h.csrfSecret, auth, r, csrfCand) {
		writeSettingsJSON(w, http.StatusForbidden, map[string]string{"error": "csrf-invalid"})
		return nil, AuthContext{}, false
	}
	if !allowOffline && auth.Offline {
		writeSettingsJSON(w, http.StatusConflict, map[string]string{"error": ErrOfflineMutationForbidden.Error()})
		return nil, AuthContext{}, false
	}
	return ctx, auth, true
}

func (h *settingsHTTPHandler) servePost(w http.ResponseWriter, r *http.Request, p string) {
	switch p {
	case "/settings/context/project":
		type reqT struct {
			SourceProduct      string `json:"source_product"`
			DestinationProduct string `json:"destination_product"`
			EnvironmentRef     string `json:"environment_ref,omitempty"`
			ReturnOrigin       string `json:"return_origin,omitempty"`
			CorrelationID      string `json:"correlation_id,omitempty"`
		}
		var in reqT
		ctx, auth, ok := h.authenticatePost(w, r, &in, false)
		if !ok {
			return
		}
		envRef := strings.TrimSpace(in.EnvironmentRef)
		if envRef == "" {
			envRef = auth.EnvironmentID
		}
		if in.CorrelationID != "" {
			ctx = WithContextCorrelationID(ctx, in.CorrelationID)
		}
		res := h.cfg.ContextSvc.ProjectCrossProductContext(ctx, auth, contextenvelope.Input{
			SourceProduct:        in.SourceProduct,
			DestinationProduct:   in.DestinationProduct,
			SourceTenantRef:      auth.TenantID,
			DestinationTenantRef: auth.TenantID,
			EnvironmentRef:       envRef,
			EnvironmentTenantRef: auth.TenantID,
			ReturnOrigin:         in.ReturnOrigin,
		}, nil)
		status := http.StatusOK
		if res.Error != "" {
			status = http.StatusBadRequest
		} else if res.State == contextenvelope.StatePermissionDenied || !res.ServerAuthorized {
			status = http.StatusForbidden
		}
		writeSettingsJSON(w, status, map[string]any{"envelope": res})

	case "/settings/context/evaluate-return":
		type reqT struct {
			Envelope      contextenvelope.Result `json:"envelope"`
			CorrelationID string                 `json:"correlation_id,omitempty"`
		}
		var in reqT
		ctx, auth, ok := h.authenticatePost(w, r, &in, true)
		if !ok {
			return
		}
		if in.CorrelationID != "" {
			ctx = WithContextCorrelationID(ctx, in.CorrelationID)
		}
		eval := h.cfg.ContextSvc.EvaluateCrossProductReturn(ctx, auth, in.Envelope, nil)
		writeSettingsJSON(w, http.StatusOK, map[string]any{"evaluation": eval})

	case "/settings/secrets/register":
		type reqT struct {
			RefID            string               `json:"ref_id"`
			EnvironmentID    string               `json:"environment_id,omitempty"`
			Purpose          string               `json:"purpose"`
			SecretType       string               `json:"secret_type"`
			OpaqueLocator    string               `json:"opaque_locator"`
			AccessPolicyRef  string               `json:"access_policy_ref,omitempty"`
			AllowedConsumers []string             `json:"allowed_consumers,omitempty"`
			AllowedScopes    []string             `json:"allowed_scopes,omitempty"`
			InitialState     SecretReferenceState `json:"initial_state,omitempty"`
			ExpiresAt        string               `json:"expires_at,omitempty"`
			Reason           string               `json:"reason,omitempty"`
			CorrelationID    string               `json:"correlation_id,omitempty"`
		}
		var in reqT
		ctx, auth, ok := h.authenticatePost(w, r, &in, false)
		if !ok {
			return
		}
		var exp time.Time
		if strings.TrimSpace(in.ExpiresAt) != "" {
			parsed, pErr := time.Parse(time.RFC3339, strings.TrimSpace(in.ExpiresAt))
			if pErr != nil {
				writeSettingsJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid-timestamp"})
				return
			}
			exp = parsed.UTC()
		}
		envID := strings.TrimSpace(in.EnvironmentID)
		if envID == "" {
			envID = auth.EnvironmentID
		}
		ref, err := h.cfg.SecretsSvc.RegisterSecretReference(ctx, auth, RegisterSecretReferenceRequest{
			TenantID: auth.TenantID, EnvironmentID: envID, RefID: in.RefID,
			Purpose: in.Purpose, SecretType: in.SecretType, OpaqueLocator: in.OpaqueLocator,
			AccessPolicyRef: in.AccessPolicyRef, AllowedConsumers: in.AllowedConsumers,
			AllowedScopes: in.AllowedScopes, InitialState: in.InitialState,
			ExpiresAt: exp, Reason: in.Reason, CorrelationID: in.CorrelationID,
		})
		if err != nil {
			st, code := mapSettingsErrStatus(err)
			writeSettingsJSON(w, st, map[string]string{"error": code})
			return
		}
		writeSettingsJSON(w, http.StatusCreated, map[string]any{"reference": ref, "value_exposed": false, "masked_value": MaskedSecretMarker})

	case "/settings/secrets/validate":
		type reqT struct {
			RefID         string `json:"ref_id"`
			EnvironmentID string `json:"environment_id,omitempty"`
			CorrelationID string `json:"correlation_id,omitempty"`
		}
		var in reqT
		ctx, auth, ok := h.authenticatePost(w, r, &in, true)
		if !ok {
			return
		}
		envID := strings.TrimSpace(in.EnvironmentID)
		if envID == "" {
			envID = auth.EnvironmentID
		}
		res, err := h.cfg.SecretsSvc.ValidateSecretReference(ctx, auth, InspectSecretReferenceRequest{
			TenantID: auth.TenantID, EnvironmentID: envID, RefID: in.RefID, CorrelationID: in.CorrelationID,
		})
		if err != nil {
			st, code := mapSettingsErrStatus(err)
			writeSettingsJSON(w, st, map[string]string{"error": code})
			return
		}
		writeSettingsJSON(w, http.StatusOK, map[string]any{"validation": res})

	case "/settings/secrets/transition":
		type reqT struct {
			RefID            string               `json:"ref_id"`
			EnvironmentID    string               `json:"environment_id,omitempty"`
			ExpectedVersion  uint64               `json:"expected_version"`
			TargetState      SecretReferenceState `json:"target_state"`
			NewOpaqueLocator string               `json:"new_opaque_locator,omitempty"`
			NewExpiresAt     string               `json:"new_expires_at,omitempty"`
			Reason           string               `json:"reason"`
			CorrelationID    string               `json:"correlation_id,omitempty"`
		}
		var in reqT
		ctx, auth, ok := h.authenticatePost(w, r, &in, false)
		if !ok {
			return
		}
		var newExp time.Time
		if strings.TrimSpace(in.NewExpiresAt) != "" {
			parsed, pErr := time.Parse(time.RFC3339, strings.TrimSpace(in.NewExpiresAt))
			if pErr != nil {
				writeSettingsJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid-timestamp"})
				return
			}
			newExp = parsed.UTC()
		}
		envID := strings.TrimSpace(in.EnvironmentID)
		if envID == "" {
			envID = auth.EnvironmentID
		}
		ref, err := h.cfg.SecretsSvc.TransitionSecretReference(ctx, auth, TransitionSecretReferenceRequest{
			TenantID: auth.TenantID, EnvironmentID: envID, RefID: in.RefID,
			ExpectedVersion: in.ExpectedVersion, TargetState: in.TargetState,
			NewOpaqueLocator: in.NewOpaqueLocator, NewExpiresAt: newExp,
			Reason: in.Reason, CorrelationID: in.CorrelationID,
		})
		if err != nil {
			st, code := mapSettingsErrStatus(err)
			writeSettingsJSON(w, st, map[string]string{"error": code})
			return
		}
		writeSettingsJSON(w, http.StatusOK, map[string]any{"reference": ref, "value_exposed": false, "masked_value": MaskedSecretMarker})

	case "/settings/secrets/handoff":
		type reqT struct {
			RefID                string   `json:"ref_id"`
			EnvironmentID        string   `json:"environment_id,omitempty"`
			Operation            string   `json:"operation"`
			TargetTechnicalOwner string   `json:"target_technical_owner,omitempty"`
			Constraints          []string `json:"constraints,omitempty"`
			Reason               string   `json:"reason"`
			ExpiresAt            string   `json:"expires_at,omitempty"`
			IdempotencyKey       string   `json:"idempotency_key,omitempty"`
			CorrelationID        string   `json:"correlation_id,omitempty"`
		}
		var in reqT
		ctx, auth, ok := h.authenticatePost(w, r, &in, false)
		if !ok {
			return
		}
		var exp time.Time
		if strings.TrimSpace(in.ExpiresAt) != "" {
			parsed, pErr := time.Parse(time.RFC3339, strings.TrimSpace(in.ExpiresAt))
			if pErr != nil {
				writeSettingsJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid-timestamp"})
				return
			}
			exp = parsed.UTC()
		}
		envID := strings.TrimSpace(in.EnvironmentID)
		if envID == "" {
			envID = auth.EnvironmentID
		}
		handoff, err := h.cfg.SecretsSvc.PrepareExternalOperationHandoff(ctx, auth, ExternalOperationHandoffRequest{
			TenantID: auth.TenantID, EnvironmentID: envID, RefID: in.RefID,
			Operation: in.Operation, TargetTechnicalOwner: in.TargetTechnicalOwner,
			Constraints: in.Constraints, Reason: in.Reason, ExpiresAt: exp,
			IdempotencyKey: in.IdempotencyKey, CorrelationID: in.CorrelationID,
		})
		if err != nil {
			st, code := mapSettingsErrStatus(err)
			if errors.Is(err, ErrExternalOwnerUnassigned) && handoff != nil {
				writeSettingsJSON(w, st, map[string]any{"error": code, "handoff": handoff})
				return
			}
			writeSettingsJSON(w, st, map[string]string{"error": code})
			return
		}
		writeSettingsJSON(w, http.StatusCreated, map[string]any{"handoff": handoff})

	case "/settings/secrets/external-outcome":
		type reqT struct {
			RefID           string `json:"ref_id"`
			EnvironmentID   string `json:"environment_id,omitempty"`
			ExpectedVersion uint64 `json:"expected_version"`
			HandoffID       string `json:"handoff_id"`
			TechnicalOwner  string `json:"technical_owner"`
			Operation       string `json:"operation"`
			Result          string `json:"result"`
			Summary         string `json:"summary"`
			EvidenceRef     string `json:"evidence_ref,omitempty"`
			IdempotencyKey  string `json:"idempotency_key,omitempty"`
			ObservedAt      string `json:"observed_at"`
			CorrelationID   string `json:"correlation_id,omitempty"`
		}
		var in reqT
		ctx, auth, ok := h.authenticatePost(w, r, &in, false)
		if !ok {
			return
		}
		if h.cfg.TechnicalOwnerResolver == nil {
			writeSettingsJSON(w, http.StatusForbidden, map[string]string{"error": "unauthorized-technical-owner"})
			return
		}
		owner, ownerOK := h.cfg.TechnicalOwnerResolver(r, auth)
		if !ownerOK {
			writeSettingsJSON(w, http.StatusForbidden, map[string]string{"error": "unauthorized-technical-owner"})
			return
		}
		obsAt, pErr := time.Parse(time.RFC3339, strings.TrimSpace(in.ObservedAt))
		if pErr != nil {
			writeSettingsJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid-timestamp"})
			return
		}
		envID := strings.TrimSpace(in.EnvironmentID)
		if envID == "" {
			envID = auth.EnvironmentID
		}
		ctx = WithAuthenticatedTechnicalOwner(ctx, owner)
		ref, err := h.cfg.SecretsSvc.RecordObservedExternalOutcome(ctx, auth, RecordObservedExternalOutcomeRequest{
			TenantID: auth.TenantID, EnvironmentID: envID, RefID: in.RefID,
			ExpectedVersion: in.ExpectedVersion, HandoffID: in.HandoffID,
			TechnicalOwner: in.TechnicalOwner, Operation: in.Operation,
			Result: in.Result, Summary: in.Summary, EvidenceRef: in.EvidenceRef,
			IdempotencyKey: in.IdempotencyKey, ObservedAt: obsAt.UTC(), CorrelationID: in.CorrelationID,
		})
		if err != nil {
			st, code := mapSettingsErrStatus(err)
			writeSettingsJSON(w, st, map[string]string{"error": code})
			return
		}
		writeSettingsJSON(w, http.StatusOK, map[string]any{"reference": ref, "value_exposed": false, "masked_value": MaskedSecretMarker})

	case "/settings/dependencies/upsert":
		type reqT struct {
			RefID                string                `json:"ref_id"`
			EnvironmentID        string                `json:"environment_id,omitempty"`
			Kind                 DependencyKind        `json:"kind"`
			DisplayName          string                `json:"display_name"`
			HealthState          DependencyHealthState `json:"health_state"`
			CompatibleAssetKinds []string              `json:"compatible_asset_kinds,omitempty"`
			AllowedConsumers     []string              `json:"allowed_consumers,omitempty"`
			CheckedAt            string                `json:"checked_at,omitempty"`
			ExpiresAt            string                `json:"expires_at,omitempty"`
			AuthoritativeSource  string                `json:"authoritative_source"`
			EvidenceRef          string                `json:"evidence_ref"`
			Revoked              bool                  `json:"revoked,omitempty"`
			Message              string                `json:"message,omitempty"`
		}
		var in reqT
		ctx, auth, ok := h.authenticatePost(w, r, &in, false)
		if !ok {
			return
		}
		now := h.now().UTC()
		checkedAt := now
		if strings.TrimSpace(in.CheckedAt) != "" {
			parsed, pErr := time.Parse(time.RFC3339, strings.TrimSpace(in.CheckedAt))
			if pErr != nil {
				writeSettingsJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid-timestamp"})
				return
			}
			checkedAt = parsed.UTC()
		}
		expiresAt := checkedAt.Add(15 * time.Minute)
		if strings.TrimSpace(in.ExpiresAt) != "" {
			parsed, pErr := time.Parse(time.RFC3339, strings.TrimSpace(in.ExpiresAt))
			if pErr != nil {
				writeSettingsJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid-timestamp"})
				return
			}
			expiresAt = parsed.UTC()
		}
		envID := strings.TrimSpace(in.EnvironmentID)
		if envID == "" {
			envID = auth.EnvironmentID
		}
		dep, err := h.cfg.DependenciesSvc.UpsertProjection(ctx, auth, UpsertDependencyProjectionRequest{
			TenantID: auth.TenantID, EnvironmentID: envID, RefID: in.RefID,
			Kind: in.Kind, DisplayName: in.DisplayName, HealthState: in.HealthState,
			CompatibleAssetKinds: in.CompatibleAssetKinds, AllowedConsumers: in.AllowedConsumers,
			CheckedAt: checkedAt, ExpiresAt: expiresAt,
			AuthoritativeSource: in.AuthoritativeSource, EvidenceRef: in.EvidenceRef,
			Revoked: in.Revoked, Message: in.Message,
		})
		if err != nil {
			st, code := mapSettingsErrStatus(err)
			writeSettingsJSON(w, st, map[string]string{"error": code})
			return
		}
		writeSettingsJSON(w, http.StatusOK, map[string]any{"dependency": dep})

	case "/settings/dependencies/health":
		type reqT struct {
			RefID               string                `json:"ref_id"`
			EnvironmentID       string                `json:"environment_id,omitempty"`
			ExpectedVersion     uint64                `json:"expected_version"`
			HealthState         DependencyHealthState `json:"health_state"`
			CheckedAt           string                `json:"checked_at,omitempty"`
			ExpiresAt           string                `json:"expires_at,omitempty"`
			AuthoritativeSource string                `json:"authoritative_source"`
			EvidenceRef         string                `json:"evidence_ref"`
			Message             string                `json:"message,omitempty"`
		}
		var in reqT
		ctx, auth, ok := h.authenticatePost(w, r, &in, false)
		if !ok {
			return
		}
		envID := strings.TrimSpace(in.EnvironmentID)
		if envID == "" {
			envID = auth.EnvironmentID
		}
		if err := validateCallerScope(auth, auth.TenantID, envID); err != nil {
			st, code := mapSettingsErrStatus(err)
			writeSettingsJSON(w, st, map[string]string{"error": code})
			return
		}
		if h.cfg.HealthProducerResolver == nil {
			writeSettingsJSON(w, http.StatusForbidden, map[string]string{"error": "unauthorized-health-report"})
			return
		}
		producer, prodOK := h.cfg.HealthProducerResolver(r, auth)
		if !prodOK {
			writeSettingsJSON(w, http.StatusForbidden, map[string]string{"error": "unauthorized-health-report"})
			return
		}
		now := h.now().UTC()
		checkedAt := now
		if strings.TrimSpace(in.CheckedAt) != "" {
			parsed, pErr := time.Parse(time.RFC3339, strings.TrimSpace(in.CheckedAt))
			if pErr != nil {
				writeSettingsJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid-timestamp"})
				return
			}
			checkedAt = parsed.UTC()
		}
		expiresAt := checkedAt.Add(15 * time.Minute)
		if strings.TrimSpace(in.ExpiresAt) != "" {
			parsed, pErr := time.Parse(time.RFC3339, strings.TrimSpace(in.ExpiresAt))
			if pErr != nil {
				writeSettingsJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid-timestamp"})
				return
			}
			expiresAt = parsed.UTC()
		}
		dep, err := h.cfg.DependenciesSvc.ReportDependencyHealth(ctx, producer, ReportDependencyHealthRequest{
			TenantID: auth.TenantID, EnvironmentID: envID, RefID: in.RefID,
			ExpectedVersion: in.ExpectedVersion, HealthState: in.HealthState,
			CheckedAt: checkedAt, ExpiresAt: expiresAt,
			AuthoritativeSource: in.AuthoritativeSource, EvidenceRef: in.EvidenceRef,
			Message: in.Message,
		})
		if err != nil {
			st, code := mapSettingsErrStatus(err)
			writeSettingsJSON(w, st, map[string]string{"error": code})
			return
		}
		writeSettingsJSON(w, http.StatusOK, map[string]any{"dependency": dep})

	case "/settings/dependencies/consumers":
		type reqT struct {
			RefID            string   `json:"ref_id"`
			EnvironmentID    string   `json:"environment_id,omitempty"`
			ExpectedVersion  uint64   `json:"expected_version"`
			AllowedConsumers []string `json:"allowed_consumers"`
			Reason           string   `json:"reason"`
		}
		var in reqT
		ctx, auth, ok := h.authenticatePost(w, r, &in, false)
		if !ok {
			return
		}
		envID := strings.TrimSpace(in.EnvironmentID)
		if envID == "" {
			envID = auth.EnvironmentID
		}
		dep, err := h.cfg.DependenciesSvc.UpdateDependencyConsumers(ctx, auth, UpdateDependencyConsumersRequest{
			TenantID: auth.TenantID, EnvironmentID: envID, RefID: in.RefID,
			ExpectedVersion: in.ExpectedVersion, AllowedConsumers: in.AllowedConsumers, Reason: in.Reason,
		})
		if err != nil {
			st, code := mapSettingsErrStatus(err)
			writeSettingsJSON(w, st, map[string]string{"error": code})
			return
		}
		writeSettingsJSON(w, http.StatusOK, map[string]any{"dependency": dep})

	case "/settings/dependencies/revoke":
		type reqT struct {
			RefID           string `json:"ref_id"`
			EnvironmentID   string `json:"environment_id,omitempty"`
			ExpectedVersion uint64 `json:"expected_version"`
			Revoked         bool   `json:"revoked"`
			Reason          string `json:"reason"`
		}
		var in reqT
		ctx, auth, ok := h.authenticatePost(w, r, &in, false)
		if !ok {
			return
		}
		envID := strings.TrimSpace(in.EnvironmentID)
		if envID == "" {
			envID = auth.EnvironmentID
		}
		dep, err := h.cfg.DependenciesSvc.SetDependencyRevocation(ctx, auth, SetDependencyRevocationRequest{
			TenantID: auth.TenantID, EnvironmentID: envID, RefID: in.RefID,
			ExpectedVersion: in.ExpectedVersion, Revoked: in.Revoked, Reason: in.Reason,
		})
		if err != nil {
			st, code := mapSettingsErrStatus(err)
			writeSettingsJSON(w, st, map[string]string{"error": code})
			return
		}
		writeSettingsJSON(w, http.StatusOK, map[string]any{"dependency": dep})
	}
}
