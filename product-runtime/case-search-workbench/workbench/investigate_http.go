package workbench

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	casequeue "github.com/tobianahillel-afk/cmdr/product-runtime/case-queue"
	contextenvelope "github.com/tobianahillel-afk/cmdr/product-runtime/context-envelope"
	inspection "github.com/tobianahillel-afk/cmdr/product-runtime/event-inspection"
	inspectionhost "github.com/tobianahillel-afk/cmdr/product-runtime/event-inspection-host"
	search "github.com/tobianahillel-afk/cmdr/product-runtime/event-search"
	hunt "github.com/tobianahillel-afk/cmdr/product-runtime/hunt-management"
	timeline "github.com/tobianahillel-afk/cmdr/product-runtime/investigation-timeline"
	savedquery "github.com/tobianahillel-afk/cmdr/product-runtime/saved-query-assets"
)

const maxInvestigateBodyBytes = 64 << 10

// InvestigateHTTPSessionResolver authenticates an HTTP request strictly server-side and returns
// the verified InvestigateCallerScope (never trusting client headers, query params, or JSON).
type InvestigateHTTPSessionResolver interface {
	ResolveInvestigateCaller(r *http.Request) (context.Context, InvestigateCallerScope, error)
}

// InvestigateReturnAuthorizerResolver resolves an owner-authority-backed ReturnRouteAuthorizer
// and RouteRegistry for cross-product ?return= / _return links on Investigate (F06).
type InvestigateReturnAuthorizerResolver func(ctx context.Context, caller InvestigateCallerScope) (contextenvelope.ReturnRouteAuthorizer, *contextenvelope.RouteRegistry)

type investigateOfflineCtxKey struct{}

// WithInvestigateOffline attaches real server-side offline read-only state to the request context (F08).
func WithInvestigateOffline(ctx context.Context, offline bool) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, investigateOfflineCtxKey{}, offline)
}

// IsInvestigateOffline reports whether the verified server session context is in offline read-only mode (F08).
func IsInvestigateOffline(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(investigateOfflineCtxKey{}).(bool)
	return v
}

// FullInvestigateHTTPConfig configures the unified Investigate HTTP/HTML host composing:
//   - GET /investigate/event-search, GET /investigate/jobs[/{job_id}], plus all 11 Search/Inspection/Pivot/Actions POST routes
//   - GET /investigate/timeline + POST /investigate/timeline/entries{,/correct,/dispute}
//   - GET /investigate/hunts[/{id}] + 7 Hunt POST routes
//   - GET /investigate/saved-queries[/{id}] + 9 Saved Query POST routes
//   - GET /investigate/cases[/{id}] (all workspace tabs) + 43 Case/Hypothesis/Entity/Artifact/Evidence/Finding POST routes
type FullInvestigateHTTPConfig struct {
	Sessions                      inspectionhost.SessionResolver
	InvestigateAuth               InvestigateHTTPSessionResolver
	AccessPolicy                  *inspectionhost.CanonicalInspectionAccessPolicy
	ReadPolicy                    search.TelemetryReadPolicy
	CaseVerifier                  inspectionhost.CaseTargetVerifier
	AuditRecorder                 inspectionhost.ActionAuditRecorder
	ReturnRouteAuthorizerResolver InvestigateReturnAuthorizerResolver
	CSRFSecret                    []byte
	Now                           func() time.Time
}

func invRequestCredentialDigest(r *http.Request) string {
	if r == nil {
		return ""
	}
	authVals := r.Header.Values("Authorization")
	var sessionCookie string
	cookieCount := 0
	for _, c := range r.Cookies() {
		if c != nil && c.Name == "cmdr_session" {
			cookieCount++
			sessionCookie = strings.TrimSpace(c.Value)
		}
	}
	if len(authVals) > 1 || cookieCount > 1 || (len(authVals) == 1 && cookieCount == 1) {
		return ""
	}
	var tok string
	if len(authVals) == 1 {
		parts := strings.SplitN(strings.TrimSpace(authVals[0]), " ", 2)
		if len(parts) == 2 && strings.EqualFold(parts[0], "Bearer") {
			tok = strings.TrimSpace(parts[1])
		}
	} else if cookieCount == 1 {
		tok = sessionCookie
	}
	if tok == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(tok))
	return hex.EncodeToString(sum[:])
}

func computeInvestigateCSRFTokenWithDigest(secret []byte, caller InvestigateCallerScope, credDigest string) string {
	mac := hmac.New(sha256.New, secret)
	parts := []string{"cmdr-investigate-csrf-v1", caller.PrincipalID, caller.TenantRef, caller.EnvironmentRef}
	if credDigest != "" {
		parts = []string{"cmdr-investigate-csrf-v2", caller.PrincipalID, caller.TenantRef, caller.EnvironmentRef, credDigest}
	}
	for _, part := range parts {
		_, _ = mac.Write([]byte(fmt.Sprintf("%d:%s|", len(part), part)))
	}
	return hex.EncodeToString(mac.Sum(nil))
}

// ComputeInvestigateCSRFToken derives a caller- and scope-bound HMAC-SHA256 CSRF token.
func ComputeInvestigateCSRFToken(secret []byte, caller InvestigateCallerScope) string {
	return computeInvestigateCSRFTokenWithDigest(secret, caller, "")
}

// ComputeInvestigateCSRFTokenForRequest derives a session-credential-bound HMAC-SHA256 CSRF token.
func ComputeInvestigateCSRFTokenForRequest(secret []byte, caller InvestigateCallerScope, r *http.Request) string {
	return computeInvestigateCSRFTokenWithDigest(secret, caller, invRequestCredentialDigest(r))
}

// VerifyInvestigateCSRFToken verifies a submitted CSRF token in constant time.
func VerifyInvestigateCSRFToken(secret []byte, caller InvestigateCallerScope, candidate string) bool {
	if len(secret) < 32 || len(candidate) != 64 {
		return false
	}
	expected := ComputeInvestigateCSRFToken(secret, caller)
	return subtle.ConstantTimeCompare([]byte(expected), []byte(candidate)) == 1
}

// VerifyInvestigateCSRFTokenForRequest verifies a request-bound CSRF token in constant time.
func VerifyInvestigateCSRFTokenForRequest(secret []byte, caller InvestigateCallerScope, r *http.Request, candidate string) bool {
	if len(secret) < 32 || len(candidate) != 64 {
		return false
	}
	expected := ComputeInvestigateCSRFTokenForRequest(secret, caller, r)
	return subtle.ConstantTimeCompare([]byte(expected), []byte(candidate)) == 1
}

type invPolicyLiveAdapter struct {
	pol *inspectionhost.CanonicalInspectionAccessPolicy
}

func (a *invPolicyLiveAdapter) AuthorizeScope(ctx context.Context, principal, tenant, env string) (bool, error) {
	if a == nil || a.pol == nil || ctx == nil || ctx.Err() != nil {
		return false, nil
	}
	return len(a.pol.GrantedPermissions(principal, tenant, env)) > 0, nil
}

func (a *invPolicyLiveAdapter) HasPermission(ctx context.Context, principal, tenant, env, perm string) (bool, error) {
	if a == nil || a.pol == nil || ctx == nil || ctx.Err() != nil {
		return false, nil
	}
	return a.pol.HasPermission(principal, tenant, env, perm), nil
}

type mergeProposalMeta struct {
	caseID         string
	sourceEntityID string
	targetEntityID string
}

type fullInvestigateWorkbenchHandler struct {
	ws                 *InvestigateWorkspace
	auth               InvestigateHTTPSessionResolver
	returnAuthResolver InvestigateReturnAuthorizerResolver
	csrfSecret         []byte
	now                func() time.Time
	proposalMu         sync.RWMutex
	proposalMeta       map[string]mergeProposalMeta
}

// NewFullInvestigateHTTPHandler builds the fail-closed full Investigate HTTP/HTML workbench.
func (w *InvestigateWorkspace) NewFullInvestigateHTTPHandler(cfg FullInvestigateHTTPConfig) (http.Handler, error) {
	if w == nil || cfg.Sessions == nil || cfg.InvestigateAuth == nil || cfg.AccessPolicy == nil || cfg.ReadPolicy == nil {
		return nil, errors.New("full investigate HTTP handler requires workspace, sessions, investigate auth, access policy, and read policy")
	}
	if len(cfg.CSRFSecret) < 32 {
		return nil, errors.New("full investigate HTTP handler requires CSRF secret >= 32 bytes")
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	if w.Backend != nil {
		w.Backend.WithReadPolicy(cfg.ReadPolicy)
	}
	caseVerifier := cfg.CaseVerifier
	if caseVerifier == nil {
		caseVerifier = w.NewCaseTargetVerifier()
	}
	auditRecorder := cfg.AuditRecorder
	if auditRecorder == nil {
		auditRecorder = w.InspectionAuditStore
	}
	intersectedPol, err := inspectionhost.NewIntersectedInspectionAccessPolicy(cfg.AccessPolicy, cfg.ReadPolicy)
	if err != nil {
		return nil, err
	}
	searchOwner, err := inspectionhost.NewSearchJobStoreOwner(w.JobStore, intersectedPol)
	if err != nil {
		return nil, err
	}
	searchOwner.WithExecutionStore(w.ExecutionStore)
	telOwner, err := inspectionhost.NewTelemetryStoreOwner(w.TelemetryStore, intersectedPol)
	if err != nil {
		return nil, err
	}
	inspHandler, err := inspectionhost.NewHandlerWithPivotAuthorizer(cfg.Sessions, searchOwner, telOwner, intersectedPol)
	if err != nil {
		return nil, err
	}
	searchHandler, err := inspectionhost.NewSearchHandler(inspectionhost.SearchHTTPConfig{
		Sessions:    cfg.Sessions,
		Coordinator: w.SearchCoordinator,
		JobStore:    w.JobStore,
		ExecStore:   w.ExecutionStore,
		Events:      w.TelemetryStore,
		ReadPolicy:  cfg.ReadPolicy,
		Policy:      cfg.AccessPolicy,
	})
	if err != nil {
		return nil, err
	}
	actionsHandler, err := inspectionhost.NewActionsHandler(inspectionhost.InspectionActionsConfig{
		Sessions:      cfg.Sessions,
		Search:        searchOwner,
		Events:        telOwner,
		Policy:        cfg.AccessPolicy,
		Class2Policy:  inspectionPolicyAdapter{base: w.Policy},
		CaseVerifier:  caseVerifier,
		HandoffStore:  w.InspectionHandoffStore,
		AuditRecorder: auditRecorder,
	})
	if err != nil {
		return nil, err
	}
	wb := &fullInvestigateWorkbenchHandler{
		ws:                 w,
		auth:               cfg.InvestigateAuth,
		returnAuthResolver: cfg.ReturnRouteAuthorizerResolver,
		csrfSecret:         append([]byte(nil), cfg.CSRFSecret...),
		now:                nowFn,
		proposalMeta:       make(map[string]mergeProposalMeta),
	}

	livePolAdapter := &invPolicyLiveAdapter{pol: cfg.AccessPolicy}
	searchReturnAuth := func(ctx context.Context, session inspectionhost.Session, raw string) (string, bool) {
		caller := InvestigateCallerScope{
			PrincipalID:            session.Principal,
			TenantRef:              session.Tenant,
			AuthorizedTenants:      []string{session.Tenant},
			EnvironmentRef:         session.Environment,
			AuthorizedEnvironments: append([]string(nil), session.AuthorizedEnvironments...),
			Permissions:            cfg.AccessPolicy.GrantedPermissions(session.Principal, session.Tenant, session.Environment),
			LiveAuthorizer:         livePolAdapter,
		}
		if res := wb.authorizeReturnPath(ctx, caller, raw); res != "" {
			return res, true
		}
		return "", false
	}
	pageHandler, err := inspectionhost.NewSearchPageHandler(inspectionhost.SearchPageConfig{
		Sessions:              cfg.Sessions,
		Coordinator:           w.SearchCoordinator,
		JobStore:              w.JobStore,
		ExecStore:             w.ExecutionStore,
		Events:                w.TelemetryStore,
		ReadPolicy:            cfg.ReadPolicy,
		Policy:                cfg.AccessPolicy,
		ReturnRouteAuthorizer: searchReturnAuth,
		CSRFSecret:            cfg.CSRFSecret,
		Now:                   nowFn,
	})
	if err != nil {
		return nil, err
	}
	searchAndInsp := inspectionhost.NewUnifiedInvestigateHandlerWithPages(inspHandler, searchHandler, actionsHandler, pageHandler)

	tlAuthFn := func(r *http.Request) (timeline.PrincipalIdentity, error) {
		ctx, caller, err := cfg.InvestigateAuth.ResolveInvestigateCaller(r)
		if err != nil {
			return timeline.PrincipalIdentity{}, err
		}
		livePerms := liveIntersectInvestigatePerms(ctx, caller)
		return timeline.PrincipalIdentity{
			ActorRef:               caller.PrincipalID,
			TenantRef:              caller.TenantRef,
			AuthorizedTenants:      append([]string(nil), caller.AuthorizedTenants...),
			EnvironmentRef:         caller.EnvironmentRef,
			AuthorizedEnvironments: append([]string(nil), caller.AuthorizedEnvironments...),
			Permissions:            livePerms,
			CorrelationID:          "inv-tl-" + caller.PrincipalID,
		}, nil
	}
	tlProv, err := timeline.NewCanonicalTimelineProvider(tlAuthFn, w.TimelineStore, w.CaseAuthority, w.SourceAuthority)
	if err != nil {
		return nil, err
	}
	tlReturnAuth := func(ctx context.Context, p timeline.PrincipalIdentity, raw string) (string, bool) {
		caller := InvestigateCallerScope{
			PrincipalID:            p.ActorRef,
			TenantRef:              p.TenantRef,
			AuthorizedTenants:      append([]string(nil), p.AuthorizedTenants...),
			EnvironmentRef:         p.EnvironmentRef,
			AuthorizedEnvironments: append([]string(nil), p.AuthorizedEnvironments...),
			Permissions:            append([]string(nil), p.Permissions...),
			LiveAuthorizer:         livePolAdapter,
		}
		if res := wb.authorizeReturnPath(ctx, caller, raw); res != "" {
			return res, true
		}
		return "", false
	}
	tlMut, err := timeline.NewTimelineMutationsHTTPHandler(timeline.TimelineMutationsHTTPConfig{
		Sessions:              tlProv,
		Checker:               tlProv,
		Catalog:               tlProv,
		Entries:               tlProv,
		Sources:               tlProv,
		Mutations:             w.TimelineMutations,
		ReturnRouteAuthorizer: tlReturnAuth,
		CSRFSecret:            cfg.CSRFSecret,
	})
	if err != nil {
		return nil, err
	}

	return http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if r == nil || r.URL == nil {
			writeInvJSON(rw, http.StatusBadRequest, map[string]string{"error": "invalid-request"})
			return
		}
		p := r.URL.Path
		switch {
		case p == "/investigate/event-search" || strings.HasPrefix(p, "/investigate/event-search/") ||
			p == "/investigate/event-inspection" || strings.HasPrefix(p, "/investigate/event-inspection/") ||
			p == "/investigate/jobs" || strings.HasPrefix(p, "/investigate/jobs/"):
			searchAndInsp.ServeHTTP(rw, r)
		case p == "/investigate/timeline" || strings.HasPrefix(p, "/investigate/timeline/"):
			tlMut.ServeHTTP(rw, r)
		case p == "/investigate/hunts" || strings.HasPrefix(p, "/investigate/hunts/") ||
			p == "/investigate/saved-queries" || strings.HasPrefix(p, "/investigate/saved-queries/") ||
			p == "/investigate/cases" || strings.HasPrefix(p, "/investigate/cases/"):
			wb.ServeHTTP(rw, r)
		default:
			writeInvJSON(rw, http.StatusNotFound, map[string]string{"error": "not-found"})
		}
	}), nil
}

func setInvSecurityHeaders(w http.ResponseWriter, contentType string) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; base-uri 'none'; form-action 'self'; frame-ancestors 'none'")
	w.Header().Set("Content-Type", contentType)
}

func writeInvHTML(w http.ResponseWriter, status int, body string) {
	setInvSecurityHeaders(w, "text/html; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(body)) // #nosec G705 -- every dynamic interpolation is escaped with html.EscapeString under CSP default-src 'none'
}

func writeInvJSON(w http.ResponseWriter, status int, v any) {
	setInvSecurityHeaders(w, "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func checkInvSameOrigin(r *http.Request) bool {
	if r == nil {
		return false
	}
	sfsVals := r.Header.Values("Sec-Fetch-Site")
	if len(sfsVals) > 1 {
		return false
	}
	if len(sfsVals) == 1 {
		sfs := strings.ToLower(strings.TrimSpace(sfsVals[0]))
		if sfs != "" && sfs != "same-origin" && sfs != "none" {
			return false
		}
	}
	origVals := r.Header.Values("Origin")
	if len(origVals) > 1 {
		return false
	}
	if len(origVals) == 1 {
		origin := strings.TrimSpace(origVals[0])
		if origin != "" {
			u, err := url.Parse(origin)
			if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" ||
				u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" ||
				!strings.EqualFold(u.Host, r.Host) {
				return false
			}
		}
	}
	return true
}

func invStringInSlice(items []string, target string) bool {
	for _, it := range items {
		if it == target {
			return true
		}
	}
	return false
}

func invAnyStringMatch(a, b []string) bool {
	for _, x := range a {
		for _, y := range b {
			if x == y {
				return true
			}
		}
	}
	return false
}

// maskEntityRecord masks sensitive entity values, top-level aliases, and annotation aliases
// consistently across both GET /investigate/cases/{id} and POST /investigate/cases/entities/*.
func maskEntityRecord(rec casequeue.EntityRefRecord) casequeue.EntityRefRecord {
	cp := rec
	cp.Value = maskSensitiveEntityValue(rec.EntityType, rec.Value)
	if len(rec.Aliases) > 0 {
		cp.Aliases = make([]string, len(rec.Aliases))
		for i, a := range rec.Aliases {
			cp.Aliases[i] = maskSensitiveEntityValue(rec.EntityType, a)
		}
	}
	if len(rec.Annotations) > 0 {
		cp.Annotations = make([]casequeue.EntityAnnotation, len(rec.Annotations))
		for i, ann := range rec.Annotations {
			annCp := ann
			if len(ann.Aliases) > 0 {
				annCp.Aliases = make([]string, len(ann.Aliases))
				for j, a := range ann.Aliases {
					annCp.Aliases[j] = maskSensitiveEntityValue(rec.EntityType, a)
				}
			}
			cp.Annotations[i] = annCp
		}
	}
	return cp
}

func (h *fullInvestigateWorkbenchHandler) liveAuthorizedSources(ctx context.Context, caller InvestigateCallerScope) []string {
	out := make([]string, 0, len(caller.AuthorizedSources))
	for _, src := range caller.AuthorizedSources {
		if !validWorkbenchRef(src) {
			continue
		}
		if caller.SourceAuthorizer != nil && !caller.SourceAuthorizer.AuthorizeSource(ctx, caller.PrincipalID, caller.TenantRef, caller.EnvironmentRef, src) {
			continue
		}
		if h.ws.SourceAuth != nil && !h.ws.SourceAuth.AuthorizeSource(ctx, caller.PrincipalID, caller.TenantRef, caller.EnvironmentRef, src) {
			continue
		}
		if h.ws.SourceAuthority != nil && h.ws.SourceAuthority.IsObjectRevoked(caller.TenantRef, caller.EnvironmentRef, "telemetry-source", src) {
			continue
		}
		out = append(out, src)
	}
	return out
}

func (h *fullInvestigateWorkbenchHandler) isEventLinkAllowed(ctx context.Context, caller InvestigateCallerScope, lnk casequeue.CaseEventLink) bool {
	srcs := make([]string, 0, 2)
	if lnk.SourceRef != "" {
		srcs = append(srcs, lnk.SourceRef)
	}
	if lnk.DataSourceRef != "" && lnk.DataSourceRef != lnk.SourceRef {
		srcs = append(srcs, lnk.DataSourceRef)
	}
	if len(srcs) == 0 {
		return false
	}
	for _, src := range srcs {
		if !validWorkbenchRef(src) {
			return false
		}
		if caller.SourceAuthorizer != nil && !caller.SourceAuthorizer.AuthorizeSource(ctx, caller.PrincipalID, caller.TenantRef, caller.EnvironmentRef, src) {
			// DataSourceRef may be a sub-alias (e.g., "edr-prod") while SourceRef is canonical ("edr");
			// enforce SourceAuthorizer strictly on canonical SourceRef (or DataSourceRef if SourceRef is empty).
			if lnk.SourceRef == "" || src == lnk.SourceRef {
				return false
			}
		}
		if h.ws.SourceAuth != nil && !h.ws.SourceAuth.AuthorizeSource(ctx, caller.PrincipalID, caller.TenantRef, caller.EnvironmentRef, src) {
			if lnk.SourceRef == "" || src == lnk.SourceRef {
				return false
			}
		}
		if h.ws.SourceAuthority != nil {
			if h.ws.SourceAuthority.IsObjectRevoked(caller.TenantRef, caller.EnvironmentRef, "telemetry-source", src) {
				return false
			}
			if lnk.EventRef != "" {
				if h.ws.SourceAuthority.IsObjectRevoked(caller.TenantRef, caller.EnvironmentRef, "telemetry-event", lnk.EventRef) ||
					h.ws.SourceAuthority.IsObjectRevoked(caller.TenantRef, caller.EnvironmentRef, "telemetry-event", src+"@"+lnk.EventRef) {
					return false
				}
			}
		}
	}
	if lnk.JobID != "" {
		if h.ws.SourceAuthority != nil && h.ws.SourceAuthority.IsObjectRevoked(caller.TenantRef, caller.EnvironmentRef, "search-job", lnk.JobID) {
			return false
		}
		if h.ws.RefResolver != nil && h.ws.RefResolver.IsReferenceRevoked(caller.TenantRef, caller.EnvironmentRef, string(hunt.ReferenceSearchJob), lnk.JobID) {
			return false
		}
	}
	return true
}

func (h *fullInvestigateWorkbenchHandler) isCaseRevoked(caller InvestigateCallerScope, caseID string) bool {
	return h.ws.CaseAuthority != nil && caseID != "" && h.ws.CaseAuthority.IsRevoked(caller.TenantRef, caller.EnvironmentRef, caseID)
}

func (h *fullInvestigateWorkbenchHandler) isSubObjectRevoked(caller InvestigateCallerScope, kind, id string) bool {
	return h.ws.SourceAuthority != nil && kind != "" && id != "" && h.ws.SourceAuthority.IsObjectRevoked(caller.TenantRef, caller.EnvironmentRef, kind, id)
}

func (h *fullInvestigateWorkbenchHandler) ensureCaseNotRevoked(caller InvestigateCallerScope, caseID string) (int, string) {
	if h.isCaseRevoked(caller, caseID) {
		return http.StatusNotFound, "not-found"
	}
	return 0, ""
}

func (h *fullInvestigateWorkbenchHandler) ensureHypothesisNotRevoked(caller InvestigateCallerScope, hypID string) (int, string) {
	if h.isSubObjectRevoked(caller, "hypothesis", hypID) {
		return http.StatusNotFound, "not-found"
	}
	if rec, ok := h.ws.CaseStore.GetHypothesis(caller.TenantRef, hypID); ok {
		if rec.EnvironmentRef == caller.EnvironmentRef && h.isCaseRevoked(caller, rec.CaseID) {
			return http.StatusNotFound, "not-found"
		}
	}
	return 0, ""
}

func (h *fullInvestigateWorkbenchHandler) ensureEntityNotRevoked(caller InvestigateCallerScope, entityID string) (int, string) {
	if h.isSubObjectRevoked(caller, "entity", entityID) {
		return http.StatusNotFound, "not-found"
	}
	if rec, ok := h.ws.CaseStore.GetEntity(caller.TenantRef, entityID); ok {
		if rec.EnvironmentRef == caller.EnvironmentRef && h.isCaseRevoked(caller, rec.CaseID) {
			return http.StatusNotFound, "not-found"
		}
	}
	return 0, ""
}

func (h *fullInvestigateWorkbenchHandler) ensureArtifactNotRevoked(caller InvestigateCallerScope, artifactID string) (int, string) {
	if h.isSubObjectRevoked(caller, "artifact", artifactID) {
		return http.StatusNotFound, "not-found"
	}
	if rec, ok := h.ws.CaseStore.GetArtifact(caller.TenantRef, artifactID); ok {
		if rec.EnvironmentRef == caller.EnvironmentRef && h.isCaseRevoked(caller, rec.CaseID) {
			return http.StatusNotFound, "not-found"
		}
	}
	return 0, ""
}

func (h *fullInvestigateWorkbenchHandler) ensureEvidenceNotRevoked(caller InvestigateCallerScope, evidenceID string) (int, string) {
	if h.isSubObjectRevoked(caller, "evidence", evidenceID) {
		return http.StatusNotFound, "not-found"
	}
	if rec, ok := h.ws.CaseStore.GetEvidence(caller.TenantRef, evidenceID); ok {
		if rec.EnvironmentRef == caller.EnvironmentRef && h.isCaseRevoked(caller, rec.CaseID) {
			return http.StatusNotFound, "not-found"
		}
	}
	return 0, ""
}

func (h *fullInvestigateWorkbenchHandler) ensureFindingNotRevoked(caller InvestigateCallerScope, findingID string) (int, string) {
	if h.isSubObjectRevoked(caller, "finding", findingID) {
		return http.StatusNotFound, "not-found"
	}
	if rec, ok := h.ws.CaseStore.GetFinding(caller.TenantRef, findingID); ok {
		if rec.EnvironmentRef == caller.EnvironmentRef && h.isCaseRevoked(caller, rec.CaseID) {
			return http.StatusNotFound, "not-found"
		}
	}
	return 0, ""
}

func (h *fullInvestigateWorkbenchHandler) recordProposalMeta(caller InvestigateCallerScope, prop casequeue.EntityMergeProposal) {
	if prop.ProposalID == "" {
		return
	}
	key := caller.TenantRef + "|" + caller.EnvironmentRef + "|" + prop.ProposalID
	h.proposalMu.Lock()
	h.proposalMeta[key] = mergeProposalMeta{
		caseID:         prop.CaseID,
		sourceEntityID: prop.SourceEntityID,
		targetEntityID: prop.TargetEntityID,
	}
	h.proposalMu.Unlock()
}

func (h *fullInvestigateWorkbenchHandler) ensureMergeProposalNotRevoked(ctx context.Context, caller InvestigateCallerScope, proposalID string) (int, string) {
	if proposalID == "" {
		return 0, ""
	}
	key := caller.TenantRef + "|" + caller.EnvironmentRef + "|" + proposalID
	h.proposalMu.RLock()
	meta, ok := h.proposalMeta[key]
	h.proposalMu.RUnlock()
	if !ok && h.ws.Dir != "" {
		cleanPath := filepath.Clean(filepath.Join(h.ws.Dir, "cases.json"))
		if !filepath.IsAbs(cleanPath) {
			return http.StatusServiceUnavailable, "unavailable"
		}
		unlock, lErr := acquireWorkbenchFileLock(ctx, cleanPath)
		if lErr != nil {
			return http.StatusServiceUnavailable, "unavailable"
		}
		defer unlock()
		info, sErr := os.Lstat(cleanPath)
		if sErr != nil {
			if !errors.Is(sErr, os.ErrNotExist) {
				return http.StatusServiceUnavailable, "unavailable"
			}
		} else {
			if !info.Mode().IsRegular() {
				return http.StatusServiceUnavailable, "unavailable"
			}
			f, oErr := os.Open(cleanPath) // #nosec G304 -- validated absolute workspace cases.json path checked via Lstat + SameFile
			if oErr != nil {
				return http.StatusServiceUnavailable, "unavailable"
			}
			fInfo, stErr := f.Stat()
			if stErr != nil || !fInfo.Mode().IsRegular() || !os.SameFile(info, fInfo) {
				_ = f.Close()
				return http.StatusServiceUnavailable, "unavailable"
			}
			const maxCasesSnapshotBytes = 8 << 20
			raw, rErr := io.ReadAll(io.LimitReader(f, maxCasesSnapshotBytes+1))
			_ = f.Close()
			if rErr != nil || len(raw) > maxCasesSnapshotBytes {
				return http.StatusServiceUnavailable, "unavailable"
			}
			var snap struct {
				MergeProposals []casequeue.EntityMergeProposal `json:"merge_proposals"`
			}
			if uErr := json.Unmarshal(raw, &snap); uErr != nil {
				return http.StatusServiceUnavailable, "unavailable"
			}
			for _, p := range snap.MergeProposals {
				if p.TenantRef == caller.TenantRef && p.EnvironmentRef == caller.EnvironmentRef && p.ProposalID == proposalID {
					meta = mergeProposalMeta{caseID: p.CaseID, sourceEntityID: p.SourceEntityID, targetEntityID: p.TargetEntityID}
					ok = true
					break
				}
			}
		}
	}
	if ok {
		if h.isCaseRevoked(caller, meta.caseID) ||
			h.isSubObjectRevoked(caller, "entity", meta.sourceEntityID) ||
			h.isSubObjectRevoked(caller, "entity", meta.targetEntityID) {
			return http.StatusNotFound, "not-found"
		}
	}
	return 0, ""
}

func invEntryAllowsGET(entry contextenvelope.RouteEntry) bool {
	for _, m := range entry.Methods {
		if strings.EqualFold(m, http.MethodGet) {
			return true
		}
	}
	return false
}

func isSyntacticallySafeInvReturnPath(raw string) bool {
	raw = strings.TrimSpace(raw)
	return raw != "" && strings.HasPrefix(raw, "/") && !strings.HasPrefix(raw, "//") &&
		!strings.Contains(raw, "..") && !strings.ContainsAny(raw, "\r\n\x00\\?") && len(raw) <= 256
}

var investigateHTTPRouteRegistry = InvestigateRouteRegistry()

// authorizeReturnPath enforces server-side GET-route and owner-authority verification for ?return= and _return (F06).
func (h *fullInvestigateWorkbenchHandler) authorizeReturnPath(ctx context.Context, caller InvestigateCallerScope, raw string) string {
	raw = strings.TrimSpace(raw)
	if !isSyntacticallySafeInvReturnPath(raw) {
		return ""
	}
	if entry, _, ok := investigateHTTPRouteRegistry.Lookup(raw); ok && entry.SurfaceKind == contextenvelope.SurfaceMountedHTTP && invEntryAllowsGET(entry) {
		prodRoot, col, refs, refOK := contextenvelope.ExtractReturnRouteRefs(raw)
		if !refOK {
			return ""
		}
		invAuth := NewInvestigateReturnRouteAuthorizer(caller, h.ws)
		dec, err := invAuth.AuthorizeReturnRoute(ctx, contextenvelope.ReturnRouteAuthRequest{
			ReturnOrigin:       raw,
			ProductRoot:        prodRoot,
			Collection:         col,
			EmbeddedObjectRefs: refs,
			TenantRef:          caller.TenantRef,
			EnvironmentRef:     caller.EnvironmentRef,
		})
		if err != nil || !dec.Allowed {
			return ""
		}
		return raw
	}
	if h.returnAuthResolver == nil {
		return ""
	}
	foreignAuth, reg := h.returnAuthResolver(ctx, caller)
	if foreignAuth == nil {
		return ""
	}
	if raw == "/cmdr" {
		if caller.PrincipalID != "" && caller.TenantRef != "" {
			return "/cmdr"
		}
		return ""
	}
	if reg == nil {
		return ""
	}
	entry, _, ok := reg.Lookup(raw)
	if !ok || entry.SurfaceKind != contextenvelope.SurfaceMountedHTTP || !invEntryAllowsGET(entry) {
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
		TenantRef:          caller.TenantRef,
		EnvironmentRef:     caller.EnvironmentRef,
	})
	if err != nil || !dec.Allowed {
		return ""
	}
	return raw
}

func liveIntersectInvestigatePerms(ctx context.Context, caller InvestigateCallerScope) []string {
	if caller.LiveAuthorizer == nil || ctx == nil || ctx.Err() != nil {
		return nil
	}
	if ok, err := caller.LiveAuthorizer.AuthorizeScope(ctx, caller.PrincipalID, caller.TenantRef, caller.EnvironmentRef); err != nil || !ok {
		return nil
	}
	out := make([]string, 0, len(caller.Permissions))
	for _, p := range caller.Permissions {
		if ok, err := caller.LiveAuthorizer.HasPermission(ctx, caller.PrincipalID, caller.TenantRef, caller.EnvironmentRef, p); err == nil && ok {
			out = append(out, p)
		}
	}
	return out
}

func invCallerHasLivePerm(ctx context.Context, caller InvestigateCallerScope, perm string) bool {
	if caller.LiveAuthorizer == nil || !principalHasPerm(caller.Permissions, perm) {
		return false
	}
	ok, err := caller.LiveAuthorizer.HasPermission(ctx, caller.PrincipalID, caller.TenantRef, caller.EnvironmentRef, perm)
	return err == nil && ok
}

func toHuntCaller(ctx context.Context, caller InvestigateCallerScope) hunt.CallerContext {
	return hunt.CallerContext{
		PrincipalID:            caller.PrincipalID,
		ActiveTenantRef:        caller.TenantRef,
		AuthorizedTenants:      append([]string(nil), caller.AuthorizedTenants...),
		ActiveEnvironmentRef:   caller.EnvironmentRef,
		AuthorizedEnvironments: append([]string(nil), caller.AuthorizedEnvironments...),
		Teams:                  append([]string(nil), caller.Teams...),
		Permissions:            liveIntersectInvestigatePerms(ctx, caller),
	}
}

func toSavedQueryCaller(ctx context.Context, caller InvestigateCallerScope) savedquery.CallerContext {
	return savedquery.CallerContext{
		PrincipalID:            caller.PrincipalID,
		ActiveTenantRef:        caller.TenantRef,
		AuthorizedTenants:      append([]string(nil), caller.AuthorizedTenants...),
		ActiveEnvironmentRef:   caller.EnvironmentRef,
		AuthorizedEnvironments: append([]string(nil), caller.AuthorizedEnvironments...),
		Teams:                  append([]string(nil), caller.Teams...),
		Permissions:            liveIntersectInvestigatePerms(ctx, caller),
	}
}

func toCaseCaller(ctx context.Context, caller InvestigateCallerScope) casequeue.CallerContext {
	return casequeue.CallerContext{
		ActorRef:               caller.PrincipalID,
		TenantRef:              caller.TenantRef,
		EnvironmentRef:         caller.EnvironmentRef,
		AuthorizedTenants:      append([]string(nil), caller.AuthorizedTenants...),
		AuthorizedEnvironments: append([]string(nil), caller.AuthorizedEnvironments...),
		Permissions:            liveIntersectInvestigatePerms(ctx, caller),
		CorrelationID:          "inv-http-" + caller.PrincipalID,
	}
}

type invFormMeta struct {
	uiFlow  string
	retPath string
	tab     string
	caseID  string
	huntID  string
	assetID string
}

func wantsInvHTMLPost(r *http.Request, uiFlow string) bool {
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

func validInvTab(tab string) bool {
	switch tab {
	case "overview", "hypotheses", "entities", "artifacts", "evidence", "review", "findings", "timeline":
		return true
	default:
		return false
	}
}

func buildInvRedirectURL(basePath, tab string, meta invFormMeta, notice string) string {
	q := url.Values{}
	if strings.HasPrefix(basePath, "/investigate/cases/") && validInvTab(tab) {
		q.Set("tab", tab)
	}
	if isSyntacticallySafeInvReturnPath(meta.retPath) {
		q.Set("return", strings.TrimSpace(meta.retPath))
	}
	if _, ok := investigateNoticeMessages[notice]; ok {
		q.Set("notice", notice)
	}
	if enc := q.Encode(); enc != "" {
		return basePath + "?" + enc
	}
	return basePath
}

func resolveInvPostRedirect(path string, meta invFormMeta, res any) (string, string, string) {
	resMap, _ := res.(map[string]any)
	extractCaseID := func() string {
		if resMap != nil {
			if c, ok := resMap["case"].(casequeue.CaseRecord); ok && validWorkbenchRef(c.CaseID) {
				return c.CaseID
			}
			if c, ok := resMap["case"].(*casequeue.CaseRecord); ok && c != nil && validWorkbenchRef(c.CaseID) {
				return c.CaseID
			}
			if h, ok := resMap["hypothesis"].(casequeue.HypothesisRecord); ok && validWorkbenchRef(h.CaseID) {
				return h.CaseID
			}
			if e, ok := resMap["entity"].(casequeue.EntityRefRecord); ok && validWorkbenchRef(e.CaseID) {
				return e.CaseID
			}
			if a, ok := resMap["artifact"].(casequeue.ArtifactRecord); ok && validWorkbenchRef(a.CaseID) {
				return a.CaseID
			}
			if ev, ok := resMap["evidence"].(casequeue.EvidenceRecord); ok && validWorkbenchRef(ev.CaseID) {
				return ev.CaseID
			}
			if f, ok := resMap["finding"].(casequeue.FindingRecord); ok && validWorkbenchRef(f.CaseID) {
				return f.CaseID
			}
		}
		if validWorkbenchRef(meta.caseID) {
			return meta.caseID
		}
		return ""
	}
	extractHuntID := func() string {
		if resMap != nil {
			if hr, ok := resMap["hunt"].(*hunt.HuntRecord); ok && hr != nil && validWorkbenchRef(hr.HuntID) {
				return hr.HuntID
			}
			if hr, ok := resMap["hunt"].(hunt.HuntRecord); ok && validWorkbenchRef(hr.HuntID) {
				return hr.HuntID
			}
		}
		if validWorkbenchRef(meta.huntID) {
			return meta.huntID
		}
		return ""
	}
	extractAssetID := func() string {
		if resMap != nil {
			if a, ok := resMap["asset"].(*savedquery.SavedQueryAssetRecord); ok && a != nil && validWorkbenchRef(a.AssetID) {
				return a.AssetID
			}
			if a, ok := resMap["asset"].(savedquery.SavedQueryAssetRecord); ok && validWorkbenchRef(a.AssetID) {
				return a.AssetID
			}
		}
		if validWorkbenchRef(meta.assetID) {
			return meta.assetID
		}
		return ""
	}

	switch {
	case strings.HasPrefix(path, "/investigate/hunts/"):
		notice := "hunt-updated"
		switch path {
		case "/investigate/hunts/create":
			notice = "hunt-created"
		case "/investigate/hunts/transition":
			notice = "hunt-transitioned"
		case "/investigate/hunts/launch-search":
			notice = "hunt-search-launched"
		case "/investigate/hunts/promote-case":
			notice = "hunt-promoted"
		}
		if hid := extractHuntID(); hid != "" {
			return "/investigate/hunts/" + hid, "", notice
		}
		return "/investigate/hunts", "", notice

	case strings.HasPrefix(path, "/investigate/saved-queries/"):
		notice := "query-updated"
		switch path {
		case "/investigate/saved-queries/create":
			notice = "query-created"
		case "/investigate/saved-queries/validate":
			notice = "query-validated"
		case "/investigate/saved-queries/execute":
			notice = "query-executed"
		}
		if aid := extractAssetID(); aid != "" {
			return "/investigate/saved-queries/" + aid, "", notice
		}
		return "/investigate/saved-queries", "", notice

	case strings.HasPrefix(path, "/investigate/cases/hypotheses/"):
		notice := "hypothesis-updated"
		if path == "/investigate/cases/hypotheses/propose" {
			notice = "hypothesis-proposed"
		}
		if cid := extractCaseID(); cid != "" {
			return "/investigate/cases/" + cid, "hypotheses", notice
		}
		return "/investigate/cases", "", notice

	case strings.HasPrefix(path, "/investigate/cases/entities/"):
		if cid := extractCaseID(); cid != "" {
			return "/investigate/cases/" + cid, "entities", "entity-updated"
		}
		return "/investigate/cases", "", "entity-updated"

	case strings.HasPrefix(path, "/investigate/cases/artifacts/"):
		if cid := extractCaseID(); cid != "" {
			return "/investigate/cases/" + cid, "artifacts", "artifact-updated"
		}
		return "/investigate/cases", "", "artifact-updated"

	case strings.HasPrefix(path, "/investigate/cases/evidence/"):
		tab := "evidence"
		if meta.tab == "review" {
			tab = "review"
		}
		if cid := extractCaseID(); cid != "" {
			return "/investigate/cases/" + cid, tab, "evidence-updated"
		}
		return "/investigate/cases", "", "evidence-updated"

	case strings.HasPrefix(path, "/investigate/cases/findings/"):
		if cid := extractCaseID(); cid != "" {
			return "/investigate/cases/" + cid, "findings", "finding-updated"
		}
		return "/investigate/cases", "", "finding-updated"

	default:
		notice := "case-updated"
		if path == "/investigate/cases/create" {
			notice = "case-created"
		} else if path == "/investigate/cases/transition" {
			notice = "case-transitioned"
		}
		tab := meta.tab
		if !validInvTab(tab) {
			tab = "overview"
		}
		if cid := extractCaseID(); cid != "" {
			return "/investigate/cases/" + cid, tab, notice
		}
		return "/investigate/cases", "", notice
	}
}

func (h *fullInvestigateWorkbenchHandler) decodeInvRequestBody(ctx context.Context, w http.ResponseWriter, r *http.Request, caller InvestigateCallerScope, ct string, dst any) (string, invFormMeta, bool) {
	writeErr := func(meta invFormMeta, code string) {
		if wantsInvHTMLPost(r, meta.uiFlow) {
			authRet := h.authorizeReturnPath(ctx, caller, meta.retPath)
			scrubbed := invFormMeta{uiFlow: meta.uiFlow, retPath: authRet}
			base, tab, _ := resolveInvPostRedirect(r.URL.Path, scrubbed, nil)
			writeInvHTML(w, http.StatusBadRequest, renderInvestigatePostErrorHTML(caller, http.StatusBadRequest, code, buildInvRedirectURL(base, tab, scrubbed, ""), authRet))
			return
		}
		writeInvJSON(w, http.StatusBadRequest, map[string]string{"error": code})
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxInvestigateBodyBytes)
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		writeErr(invFormMeta{}, "invalid-body")
		return "", invFormMeta{}, false
	}
	var csrfFromBody string
	var meta invFormMeta
	var jsonBytes []byte
	if ct == "application/json" {
		var probe map[string]json.RawMessage
		if err := json.Unmarshal(raw, &probe); err != nil || probe == nil {
			writeErr(meta, "invalid-json")
			return "", meta, false
		}
		if rawCSRF, has := probe["_csrf"]; has {
			if err := json.Unmarshal(rawCSRF, &csrfFromBody); err != nil {
				writeErr(meta, "invalid-csrf-field")
				return "", meta, false
			}
			delete(probe, "_csrf")
		}
		decProbe := json.NewDecoder(bytes.NewReader(raw))
		var first any
		if err := decProbe.Decode(&first); err != nil {
			writeErr(meta, "invalid-json")
			return "", meta, false
		}
		var trailing any
		if err := decProbe.Decode(&trailing); err != io.EOF {
			writeErr(meta, "trailing-json")
			return "", meta, false
		}
		jsonBytes, _ = json.Marshal(probe)
	} else {
		vals, pErr := url.ParseQuery(string(raw))
		if pErr != nil {
			writeErr(meta, "invalid-form")
			return "", meta, false
		}
		if uf := strings.TrimSpace(vals.Get("_ui_flow")); uf != "" {
			if uf != "prg" {
				writeErr(meta, "invalid-ui-flow")
				return "", meta, false
			}
			meta.uiFlow = uf
		}
		if rawRet := strings.TrimSpace(vals.Get("_return")); isSyntacticallySafeInvReturnPath(rawRet) {
			meta.retPath = rawRet
		}
		meta.tab = strings.TrimSpace(vals.Get("_tab"))
		meta.caseID = strings.TrimSpace(vals.Get("_case_id"))
		if meta.caseID == "" {
			meta.caseID = strings.TrimSpace(vals.Get("case_id"))
		}
		meta.huntID = strings.TrimSpace(vals.Get("hunt_id"))
		meta.assetID = strings.TrimSpace(vals.Get("asset_id"))
		m := make(map[string]any, len(vals))
		for k, entries := range vals {
			if len(entries) != 1 {
				writeErr(meta, "duplicate-form-field")
				return "", meta, false
			}
			if k == "_csrf" {
				csrfFromBody = entries[0]
				continue
			}
			if k == "_ui_flow" || k == "_return" || k == "_tab" || k == "_case_id" {
				if len(entries[0]) > 256 || strings.ContainsAny(entries[0], "\x00\r\n") {
					writeErr(meta, "invalid-form")
					return "", meta, false
				}
				continue
			}
			v := entries[0]
			switch k {
			case "expected_rev":
				u, uErr := strconv.ParseUint(strings.TrimSpace(v), 10, 64)
				if uErr != nil {
					writeErr(meta, "invalid-expected-rev")
					return "", meta, false
				}
				m[k] = u
			case "restricted", "ai_proposed", "from_case_queue", "include_aliases", "include_derivatives", "allow_restricted", "acknowledged_contradictions":
				b, bErr := strconv.ParseBool(strings.TrimSpace(v))
				if bErr != nil {
					writeErr(meta, "invalid-bool")
					return "", meta, false
				}
				m[k] = b
			case "objectives", "contributor_refs", "limitations", "add", "remove", "sources", "required_source_ids", "allowed_teams", "allowed_principals", "shared_with", "aliases", "transformations", "evidence_ids", "supporting_evidence_ids", "contradicting_ids", "hypothesis_ids", "tool_call_refs", "new_support_ids", "selected_ref_ids", "selected_event_refs":
				if strings.TrimSpace(v) == "" {
					m[k] = []string{}
				} else {
					parts := strings.Split(v, ",")
					for i := range parts {
						parts[i] = strings.TrimSpace(parts[i])
					}
					m[k] = parts
				}
			default:
				m[k] = v
			}
		}
		jsonBytes, _ = json.Marshal(m)
	}
	dec := json.NewDecoder(bytes.NewReader(jsonBytes))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		writeErr(meta, "invalid-payload")
		return "", meta, false
	}
	return csrfFromBody, meta, true
}

func handleInvPost[T any](
	h *fullInvestigateWorkbenchHandler,
	w http.ResponseWriter,
	r *http.Request,
	successStatus int,
	exec func(ctx context.Context, caller InvestigateCallerScope, in T) (any, int, string),
) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeInvJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method-not-allowed"})
		return
	}
	if !checkInvSameOrigin(r) {
		if wantsInvHTMLPost(r, "") {
			writeInvHTML(w, http.StatusForbidden, renderInvestigatePostErrorHTML(InvestigateCallerScope{}, http.StatusForbidden, "origin-rejected", "/investigate/cases", ""))
			return
		}
		writeInvJSON(w, http.StatusForbidden, map[string]string{"error": "origin-rejected"})
		return
	}
	mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || (mt != "application/json" && mt != "application/x-www-form-urlencoded") {
		writeInvJSON(w, http.StatusUnsupportedMediaType, map[string]string{"error": "unsupported-media-type"})
		return
	}
	ctx, caller, sErr := h.auth.ResolveInvestigateCaller(r)
	if sErr != nil || ctx == nil || ctx.Err() != nil || !validWorkbenchRef(caller.PrincipalID) || !validWorkbenchRef(caller.TenantRef) || !validWorkbenchRef(caller.EnvironmentRef) {
		writeInvJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
		return
	}
	if caller.LiveAuthorizer == nil {
		if wantsInvHTMLPost(r, "") {
			writeInvHTML(w, http.StatusForbidden, renderInvestigatePostErrorHTML(caller, http.StatusForbidden, "forbidden", "/investigate/cases", ""))
			return
		}
		writeInvJSON(w, http.StatusForbidden, map[string]string{"error": "forbidden"})
		return
	}
	if scopeOK, err := caller.LiveAuthorizer.AuthorizeScope(ctx, caller.PrincipalID, caller.TenantRef, caller.EnvironmentRef); err != nil || !scopeOK {
		if wantsInvHTMLPost(r, "") {
			writeInvHTML(w, http.StatusForbidden, renderInvestigatePostErrorHTML(caller, http.StatusForbidden, "forbidden", "/investigate/cases", ""))
			return
		}
		writeInvJSON(w, http.StatusForbidden, map[string]string{"error": "forbidden"})
		return
	}
	var payload T
	csrfBody, meta, ok := h.decodeInvRequestBody(ctx, w, r, caller, mt, &payload)
	if !ok {
		return
	}
	meta.retPath = h.authorizeReturnPath(ctx, caller, meta.retPath)
	csrfTok := strings.TrimSpace(r.Header.Get("X-CSRF-Token"))
	if csrfTok == "" {
		csrfTok = strings.TrimSpace(csrfBody)
	}
	if !VerifyInvestigateCSRFTokenForRequest(h.csrfSecret, caller, r, csrfTok) {
		if wantsInvHTMLPost(r, meta.uiFlow) {
			scrubbed := invFormMeta{uiFlow: meta.uiFlow, retPath: meta.retPath}
			base, tab, _ := resolveInvPostRedirect(r.URL.Path, scrubbed, nil)
			writeInvHTML(w, http.StatusForbidden, renderInvestigatePostErrorHTML(caller, http.StatusForbidden, "csrf-invalid", buildInvRedirectURL(base, tab, scrubbed, ""), scrubbed.retPath))
			return
		}
		writeInvJSON(w, http.StatusForbidden, map[string]string{"error": "csrf-invalid"})
		return
	}
	if IsInvestigateOffline(ctx) {
		if wantsInvHTMLPost(r, meta.uiFlow) {
			base, tab, _ := resolveInvPostRedirect(r.URL.Path, meta, nil)
			writeInvHTML(w, http.StatusConflict, renderInvestigatePostErrorHTML(caller, http.StatusConflict, "offline-read-only", buildInvRedirectURL(base, tab, meta, ""), meta.retPath))
			return
		}
		writeInvJSON(w, http.StatusConflict, map[string]string{"error": "offline-read-only"})
		return
	}
	res, errStatus, errMsg := exec(ctx, caller, payload)
	if errStatus != 0 {
		if wantsInvHTMLPost(r, meta.uiFlow) {
			errMeta := meta
			if errStatus == http.StatusForbidden || errStatus == http.StatusNotFound {
				errMeta = invFormMeta{uiFlow: meta.uiFlow, retPath: meta.retPath}
			}
			base, tab, _ := resolveInvPostRedirect(r.URL.Path, errMeta, nil)
			writeInvHTML(w, errStatus, renderInvestigatePostErrorHTML(caller, errStatus, errMsg, buildInvRedirectURL(base, tab, errMeta, ""), errMeta.retPath))
			return
		}
		writeInvJSON(w, errStatus, map[string]string{"error": errMsg})
		return
	}
	if wantsInvHTMLPost(r, meta.uiFlow) {
		base, tab, notice := resolveInvPostRedirect(r.URL.Path, meta, res)
		loc := buildInvRedirectURL(base, tab, meta, notice)
		w.Header().Set("Location", loc)
		writeInvHTML(w, http.StatusSeeOther, `<!doctype html><html lang="en"><head><meta charset="utf-8"><title>CMDR Investigate — Updated</title></head><body><main><section data-ui-redirect="true" role="status"><a href="`+html.EscapeString(loc)+`">Continue to Investigate Workspace</a></section></main></body></html>`)
		return
	}
	writeInvJSON(w, successStatus, res)
}

func mapCaseErr(err error) (int, string) {
	if err == nil {
		return 0, ""
	}
	switch {
	case errors.Is(err, casequeue.ErrInvalidInput):
		return http.StatusBadRequest, "invalid-input"
	case errors.Is(err, casequeue.ErrUnauthorized), errors.Is(err, casequeue.ErrPolicyRequired):
		return http.StatusForbidden, "forbidden"
	case errors.Is(err, casequeue.ErrNotFound):
		return http.StatusNotFound, "not-found"
	case errors.Is(err, casequeue.ErrConflict):
		return http.StatusConflict, "conflict"
	case errors.Is(err, casequeue.ErrForbiddenInvariant):
		return http.StatusUnprocessableEntity, "invariant-violation"
	default:
		return http.StatusServiceUnavailable, "unavailable"
	}
}

func mapHuntErr(code hunt.ErrorCode) (int, string) {
	if code == hunt.ErrorNone {
		return 0, ""
	}
	switch code {
	case hunt.ErrorHuntPermissionDenied, hunt.ErrorCrossTenant, hunt.ErrorUnauthorizedEnvironment, hunt.ErrorMutationOpenDecision, hunt.ErrorReferenceAccessDenied:
		return http.StatusForbidden, string(code)
	case hunt.ErrorHuntNotFound, hunt.ErrorPromotionNotFound:
		return http.StatusNotFound, string(code)
	case hunt.ErrorHuntConcurrencyConflict, hunt.ErrorHuntAlreadyExists:
		return http.StatusConflict, string(code)
	case hunt.ErrorIllegalHuntTransition, hunt.ErrorHuntArchivedReadOnly, hunt.ErrorInvalidReferenceState, hunt.ErrorPromotionExpired:
		return http.StatusUnprocessableEntity, string(code)
	default:
		return http.StatusBadRequest, string(code)
	}
}

func mapQueryErr(code savedquery.ErrorCode) (int, string) {
	if code == savedquery.ErrorNone {
		return 0, ""
	}
	switch code {
	case savedquery.ErrorAssetAccessDenied, savedquery.ErrorCrossTenant, savedquery.ErrorUnauthorizedEnvironment, savedquery.ErrorMutationOpenDecision, savedquery.ErrorSearchJobExecutionForbidden:
		return http.StatusForbidden, string(code)
	case savedquery.ErrorAssetNotFound:
		return http.StatusNotFound, string(code)
	case savedquery.ErrorConcurrencyConflict, savedquery.ErrorAssetAlreadyExists, savedquery.ErrorImmutableVersion:
		return http.StatusConflict, string(code)
	case savedquery.ErrorArchivedAssetReadOnly, savedquery.ErrorDetectionRuleConversionForbidden, savedquery.ErrorSavedViewConflationForbidden, savedquery.ErrorSupersessionCycle:
		return http.StatusUnprocessableEntity, string(code)
	default:
		return http.StatusBadRequest, string(code)
	}
}

func (h *fullInvestigateWorkbenchHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p := r.URL.Path

	// Interactive GET pages
	if p == "/investigate/hunts" || p == "/investigate/saved-queries" || p == "/investigate/cases" {
		h.handleInteractiveGet(w, r, p, "")
		return
	}

	// Hunts POST & detail GET
	if strings.HasPrefix(p, "/investigate/hunts/") {
		rest := strings.TrimPrefix(p, "/investigate/hunts/")
		switch rest {
		case "create":
			h.routeHuntCreate(w, r)
			return
		case "transition":
			h.routeHuntTransition(w, r)
			return
		case "contributors":
			h.routeHuntContributors(w, r)
			return
		case "link-reference":
			h.routeHuntLinkReference(w, r)
			return
		case "launch-search":
			h.routeHuntLaunchSearch(w, r)
			return
		case "promote-case":
			h.routeHuntPromoteCase(w, r)
			return
		case "reuse":
			h.routeHuntReuse(w, r)
			return
		default:
			if !strings.Contains(rest, "/") {
				h.handleInteractiveGet(w, r, "/investigate/hunts/{id}", rest)
				return
			}
		}
	}

	// Saved Queries POST & detail GET
	if strings.HasPrefix(p, "/investigate/saved-queries/") {
		rest := strings.TrimPrefix(p, "/investigate/saved-queries/")
		switch rest {
		case "create":
			h.routeQueryCreate(w, r)
			return
		case "version":
			h.routeQueryVersion(w, r)
			return
		case "validate":
			h.routeQueryValidate(w, r)
			return
		case "share":
			h.routeQueryShare(w, r)
			return
		case "duplicate":
			h.routeQueryDuplicate(w, r)
			return
		case "deprecate":
			h.routeQueryDeprecate(w, r)
			return
		case "supersede":
			h.routeQuerySupersede(w, r)
			return
		case "archive":
			h.routeQueryArchive(w, r)
			return
		case "execute":
			h.routeQueryExecute(w, r)
			return
		default:
			if !strings.Contains(rest, "/") {
				h.handleInteractiveGet(w, r, "/investigate/saved-queries/{id}", rest)
				return
			}
		}
	}

	// Cases & Sub-capability POST & detail GET
	if strings.HasPrefix(p, "/investigate/cases/") {
		rest := strings.TrimPrefix(p, "/investigate/cases/")
		switch rest {
		// Case Lifecycle & Saved Views
		case "create":
			h.routeCaseCreate(w, r)
			return
		case "update":
			h.routeCaseUpdate(w, r)
			return
		case "assign":
			h.routeCaseAssign(w, r)
			return
		case "transition":
			h.routeCaseTransition(w, r)
			return
		case "link-incident":
			h.routeCaseLinkIncident(w, r)
			return
		case "accept-hunt":
			h.routeCaseAcceptHunt(w, r)
			return
		case "accept-search-link":
			h.routeCaseAcceptSearchLink(w, r)
			return
		case "accept-inspection-link":
			h.routeCaseAcceptInspectionLink(w, r)
			return
		case "views/save":
			h.routeCaseViewSave(w, r)
			return
		case "views/revoke":
			h.routeCaseViewRevoke(w, r)
			return
		// Hypotheses (CAP-INV-103)
		case "hypotheses/propose":
			h.routeHypPropose(w, r)
			return
		case "hypotheses/link-evidence":
			h.routeHypLinkEvidence(w, r)
			return
		case "hypotheses/transition":
			h.routeHypTransition(w, r)
			return
		case "hypotheses/supersede":
			h.routeHypSupersede(w, r)
			return
		// Entities & Relationships (CAP-INV-104)
		case "entities/register":
			h.routeEntityRegister(w, r)
			return
		case "entities/annotate":
			h.routeEntityAnnotate(w, r)
			return
		case "entities/pivot":
			h.routeEntityPivot(w, r)
			return
		case "entities/link":
			h.routeEntityLink(w, r)
			return
		case "entities/flag-conflict":
			h.routeEntityFlagConflict(w, r)
			return
		case "entities/propose-merge":
			h.routeEntityProposeMerge(w, r)
			return
		case "entities/approve-merge":
			h.routeEntityApproveMerge(w, r)
			return
		// Artifacts (CAP-INV-105)
		case "artifacts/register":
			h.routeArtifactRegister(w, r)
			return
		case "artifacts/accept-proposal":
			h.routeArtifactAcceptProposal(w, r)
			return
		case "artifacts/promote-attachment":
			h.routeArtifactPromoteAttachment(w, r)
			return
		case "artifacts/derivative":
			h.routeArtifactDerivative(w, r)
			return
		case "artifacts/mark-candidate":
			h.routeArtifactMarkCandidate(w, r)
			return
		case "artifacts/retire":
			h.routeArtifactRetire(w, r)
			return
		case "artifacts/export-prep":
			h.routeArtifactExportPrep(w, r)
			return
		// Evidence Creation & Qualification (CAP-INV-107, CAP-INV-108)
		case "evidence/create":
			h.routeEvidenceCreate(w, r)
			return
		case "evidence/accept-candidate":
			h.routeEvidenceAcceptCandidate(w, r)
			return
		case "evidence/qualify":
			h.routeEvidenceQualify(w, r)
			return
		case "evidence/contest":
			h.routeEvidenceContest(w, r)
			return
		case "evidence/resolve-contest":
			h.routeEvidenceResolveContest(w, r)
			return
		case "evidence/supersede":
			h.routeEvidenceSupersede(w, r)
			return
		case "evidence/withdraw":
			h.routeEvidenceWithdraw(w, r)
			return
		case "evidence/export-prep":
			h.routeEvidenceExportPrep(w, r)
			return
		// Findings (CAP-INV-109)
		case "findings/author":
			h.routeFindingAuthor(w, r)
			return
		case "findings/submit-review":
			h.routeFindingSubmitReview(w, r)
			return
		case "findings/confirm":
			h.routeFindingConfirm(w, r)
			return
		case "findings/dispute":
			h.routeFindingDispute(w, r)
			return
		case "findings/supersede":
			h.routeFindingSupersede(w, r)
			return
		case "findings/withdraw":
			h.routeFindingWithdraw(w, r)
			return
		case "findings/action-request-prep":
			h.routeFindingActionRequestPrep(w, r)
			return
		default:
			if !strings.Contains(rest, "/") {
				h.handleInteractiveGet(w, r, "/investigate/cases/{id}", rest)
				return
			}
		}
	}

	writeInvJSON(w, http.StatusNotFound, map[string]string{"error": "not-found"})
}

func (h *fullInvestigateWorkbenchHandler) writeDenied(w http.ResponseWriter, wantsJSON bool, caller InvestigateCallerScope, surface string) {
	if wantsJSON {
		writeInvJSON(w, http.StatusForbidden, map[string]string{"error": "forbidden"})
		return
	}
	writeInvHTML(w, http.StatusForbidden, renderInvestigatePermissionDeniedHTML(caller, surface))
}

func (h *fullInvestigateWorkbenchHandler) handleInteractiveGet(w http.ResponseWriter, r *http.Request, routeKind, objectID string) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		writeInvJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method-not-allowed"})
		return
	}
	if r.Body != nil && r.Body != http.NoBody || len(r.TransferEncoding) != 0 || len(r.URL.RawQuery) > 2048 {
		writeInvJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid-request"})
		return
	}
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		writeInvJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid-query"})
		return
	}
	var allowedParams map[string]bool
	switch routeKind {
	case "/investigate/cases":
		allowedParams = map[string]bool{
			"return": true, "view": true, "status": true,
			"selected": true, "scroll": true, "return_token": true, "notice": true,
		}
	case "/investigate/cases/{id}":
		allowedParams = map[string]bool{
			"return": true, "tab": true, "notice": true,
		}
	default:
		allowedParams = map[string]bool{
			"return": true, "notice": true,
		}
	}
	for k, vals := range q {
		if !allowedParams[k] || len(vals) != 1 || len(vals[0]) > 256 || strings.ContainsAny(vals[0], "\x00\r\n") {
			writeInvJSON(w, http.StatusBadRequest, map[string]string{"error": "unsupported-query-param"})
			return
		}
	}
	noticeCode := strings.TrimSpace(q.Get("notice"))
	if noticeCode != "" {
		if _, ok := investigateNoticeMessages[noticeCode]; !ok {
			writeInvJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid-notice"})
			return
		}
	}
	if objectID != "" && !validWorkbenchRef(objectID) {
		writeInvJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid-object-id"})
		return
	}
	ctx, caller, sErr := h.auth.ResolveInvestigateCaller(r)
	if sErr != nil || ctx == nil || ctx.Err() != nil || !validWorkbenchRef(caller.PrincipalID) || !validWorkbenchRef(caller.TenantRef) || !validWorkbenchRef(caller.EnvironmentRef) {
		writeInvJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
		return
	}
	wantsJSON := strings.Contains(strings.ToLower(r.Header.Get("Accept")), "application/json") &&
		!strings.Contains(strings.ToLower(r.Header.Get("Accept")), "text/html")
	if caller.LiveAuthorizer == nil {
		if objectID != "" {
			writeInvJSON(w, http.StatusNotFound, map[string]string{"error": "not-found"})
			return
		}
		h.writeDenied(w, wantsJSON, caller, "Investigate Workspace")
		return
	}
	if scopeOK, err := caller.LiveAuthorizer.AuthorizeScope(ctx, caller.PrincipalID, caller.TenantRef, caller.EnvironmentRef); err != nil || !scopeOK {
		if objectID != "" {
			writeInvJSON(w, http.StatusNotFound, map[string]string{"error": "not-found"})
			return
		}
		h.writeDenied(w, wantsJSON, caller, "Investigate Workspace")
		return
	}

	csrfTok := ComputeInvestigateCSRFTokenForRequest(h.csrfSecret, caller, r)
	retPath := h.authorizeReturnPath(ctx, caller, q.Get("return"))
	offline := IsInvestigateOffline(ctx)

	switch routeKind {
	case "/investigate/hunts":
		canRead := invCallerHasLivePerm(ctx, caller, hunt.PermissionHypothesisRead) ||
			invCallerHasLivePerm(ctx, caller, hunt.PermissionQueryRead) ||
			invCallerHasLivePerm(ctx, caller, hunt.PermissionCaseRead)
		if !canRead {
			h.writeDenied(w, wantsJSON, caller, "Hunt Management")
			return
		}
		hc := toHuntCaller(ctx, caller)
		allHunts, _ := h.ws.HuntStore.List(ctx, caller.TenantRef)
		visible := make([]*hunt.HuntRecord, 0, len(allHunts))
		for _, rec := range allHunts {
			if rec.EnvironmentRef != caller.EnvironmentRef || h.isSubObjectRevoked(caller, "hunt", rec.HuntID) {
				continue
			}
			if got, code := h.ws.Hunts.Get(ctx, hc, caller.TenantRef, caller.EnvironmentRef, rec.HuntID); code == hunt.ErrorNone && got != nil {
				visible = append(visible, h.sanitizeHuntForCaller(ctx, caller, got))
			}
		}
		eff := ""
		if offline {
			eff = "offline"
		} else if len(visible) == 0 {
			eff = "empty"
		}
		if wantsJSON {
			writeInvJSON(w, http.StatusOK, map[string]any{"hunts": visible, "ui_state": eff, "csrf_token": csrfTok})
			return
		}
		writeInvHTML(w, http.StatusOK, renderHuntsListHTML(caller, visible, eff, invCallerHasLivePerm(ctx, caller, hunt.PermissionHypothesisManage), csrfTok, retPath, noticeCode))

	case "/investigate/hunts/{id}":
		if h.isSubObjectRevoked(caller, "hunt", objectID) {
			writeInvJSON(w, http.StatusNotFound, map[string]string{"error": "not-found"})
			return
		}
		hc := toHuntCaller(ctx, caller)
		rec, code := h.ws.Hunts.Get(ctx, hc, caller.TenantRef, caller.EnvironmentRef, objectID)
		if code != hunt.ErrorNone || rec == nil {
			writeInvJSON(w, http.StatusNotFound, map[string]string{"error": "not-found"})
			return
		}
		sanRec := h.sanitizeHuntForCaller(ctx, caller, rec)
		proj := h.ws.Hunts.ProjectAuthoritative(ctx, hc, caller.TenantRef, caller.EnvironmentRef, objectID, "inv-http-"+caller.PrincipalID)
		eff := ""
		if offline {
			eff = "offline"
		}
		if wantsJSON {
			writeInvJSON(w, http.StatusOK, map[string]any{"hunt": sanRec, "projection": proj, "ui_state": eff, "csrf_token": csrfTok})
			return
		}
		writeInvHTML(w, http.StatusOK, renderHuntDetailHTML(
			caller, sanRec, eff,
			invCallerHasLivePerm(ctx, caller, hunt.PermissionHypothesisManage),
			invCallerHasLivePerm(ctx, caller, search.PermissionSearchExecute),
			invCallerHasLivePerm(ctx, caller, casequeue.PermCaseCreate),
			csrfTok, retPath, noticeCode,
		))

	case "/investigate/saved-queries":
		if !invCallerHasLivePerm(ctx, caller, savedquery.PermissionQueryRead) {
			h.writeDenied(w, wantsJSON, caller, "Saved Queries")
			return
		}
		qc := toSavedQueryCaller(ctx, caller)
		allAssets, _ := h.ws.AssetStore.List(ctx, caller.TenantRef)
		visible := make([]*savedquery.SavedQueryAssetRecord, 0, len(allAssets))
		for _, a := range allAssets {
			if (a.EnvironmentRef != "" && a.EnvironmentRef != caller.EnvironmentRef) ||
				h.isSavedQueryRefRevoked(caller, a.AssetID) ||
				h.isSavedQueryRefRevoked(caller, a.QueryRef) {
				continue
			}
			if got, code := h.ws.QueryAssets.Get(ctx, qc, caller.TenantRef, a.AssetID); code == savedquery.ErrorNone && got != nil {
				visible = append(visible, h.sanitizeSavedQueryForCaller(ctx, caller, got))
			}
		}
		eff := ""
		if offline {
			eff = "offline"
		} else if len(visible) == 0 {
			eff = "empty"
		}
		if wantsJSON {
			writeInvJSON(w, http.StatusOK, map[string]any{"assets": visible, "ui_state": eff, "csrf_token": csrfTok})
			return
		}
		writeInvHTML(w, http.StatusOK, renderSavedQueriesListHTML(caller, visible, eff, invCallerHasLivePerm(ctx, caller, savedquery.PermissionQueryManage), csrfTok, retPath, noticeCode))

	case "/investigate/saved-queries/{id}":
		if h.isSavedQueryRefRevoked(caller, objectID) {
			writeInvJSON(w, http.StatusNotFound, map[string]string{"error": "not-found"})
			return
		}
		qc := toSavedQueryCaller(ctx, caller)
		rec, code := h.ws.QueryAssets.Get(ctx, qc, caller.TenantRef, objectID)
		if code != savedquery.ErrorNone || rec == nil || (rec.EnvironmentRef != "" && rec.EnvironmentRef != caller.EnvironmentRef) ||
			h.isSavedQueryRefRevoked(caller, rec.AssetID) || h.isSavedQueryRefRevoked(caller, rec.QueryRef) {
			writeInvJSON(w, http.StatusNotFound, map[string]string{"error": "not-found"})
			return
		}
		sanRec := h.sanitizeSavedQueryForCaller(ctx, caller, rec)
		rawVers, _ := h.ws.QueryAssets.ListVersions(ctx, qc, caller.TenantRef, objectID)
		vers := make([]*savedquery.SavedQueryAssetRecord, 0, len(rawVers))
		for _, v := range rawVers {
			vers = append(vers, h.sanitizeSavedQueryForCaller(ctx, caller, v))
		}
		rawRuns, _ := h.ws.QueryAssets.ListExecutionHistoryFiltered(ctx, qc, caller.TenantRef, objectID, savedquery.ExecutionHistoryFilter{
			EnvironmentRef: caller.EnvironmentRef,
		})
		var runs []savedquery.ExecutionRunLink
		if invCallerHasLivePerm(ctx, caller, search.PermissionSearchJobRead) {
			runs = make([]savedquery.ExecutionRunLink, 0, len(rawRuns))
			for _, run := range rawRuns {
				if run.JobID != "" && !h.isSearchJobAuthorized(ctx, caller, run.JobID) {
					continue
				}
				runs = append(runs, run)
			}
		}
		eff := ""
		if offline {
			eff = "offline"
		}
		if wantsJSON {
			writeInvJSON(w, http.StatusOK, map[string]any{"asset": sanRec, "versions": vers, "executions": runs, "ui_state": eff, "csrf_token": csrfTok})
			return
		}
		writeInvHTML(w, http.StatusOK, renderSavedQueryDetailHTML(
			caller, sanRec, vers, runs, eff,
			invCallerHasLivePerm(ctx, caller, savedquery.PermissionQueryManage),
			invCallerHasLivePerm(ctx, caller, search.PermissionSearchExecute),
			csrfTok, retPath, noticeCode,
		))

	case "/investigate/cases":
		if !invCallerHasLivePerm(ctx, caller, casequeue.PermCaseRead) {
			h.writeDenied(w, wantsJSON, caller, "Case Queue")
			return
		}
		statusFilter := strings.TrimSpace(q.Get("status"))
		rawCases := h.ws.CaseStore.ListCases(caller.TenantRef, caller.EnvironmentRef)
		visible := make([]casequeue.CaseRecord, 0, len(rawCases))
		for _, c := range rawCases {
			if h.isCaseRevoked(caller, c.CaseID) {
				continue
			}
			if statusFilter != "" && !strings.EqualFold(string(c.State), statusFilter) {
				continue
			}
			visible = append(visible, h.maskCaseForCaller(ctx, caller, c))
		}
		var views []casequeue.SavedViewRecord
		if invCallerHasLivePerm(ctx, caller, casequeue.PermSavedViewRead) {
			rawViews := h.ws.CaseStore.ListSavedViews(caller.TenantRef, caller.EnvironmentRef)
			views = make([]casequeue.SavedViewRecord, 0, len(rawViews))
			for _, v := range rawViews {
				if v.Revoked {
					continue
				}
				if v.OwnerRef == caller.PrincipalID || invStringInSlice(v.SharedWith, caller.PrincipalID) || invAnyStringMatch(v.SharedWith, caller.Teams) {
					views = append(views, v)
				}
			}
		}
		eff := ""
		if offline {
			eff = "offline"
		} else if len(visible) == 0 {
			eff = "empty"
		}
		selectedID := q.Get("selected")
		if selectedID != "" {
			foundSel := false
			for _, c := range visible {
				if c.CaseID == selectedID {
					foundSel = true
					break
				}
			}
			if !foundSel {
				selectedID = ""
			}
		}
		if wantsJSON {
			writeInvJSON(w, http.StatusOK, map[string]any{
				"cases": visible, "saved_views": views, "selected": selectedID,
				"ui_state": eff, "csrf_token": csrfTok,
			})
			return
		}
		writeInvHTML(w, http.StatusOK, renderCasesQueueHTML(
			caller, visible, views, selectedID, q.Get("scroll"), q.Get("return_token"),
			eff, invCallerHasLivePerm(ctx, caller, casequeue.PermCaseCreate), csrfTok, retPath, noticeCode,
		))

	case "/investigate/cases/{id}":
		if !invCallerHasLivePerm(ctx, caller, casequeue.PermCaseRead) {
			writeInvJSON(w, http.StatusNotFound, map[string]string{"error": "not-found"})
			return
		}
		if h.isCaseRevoked(caller, objectID) {
			writeInvJSON(w, http.StatusNotFound, map[string]string{"error": "not-found"})
			return
		}
		cRec, ok := h.ws.CaseStore.GetCase(caller.TenantRef, objectID)
		if !ok || cRec.EnvironmentRef != caller.EnvironmentRef {
			writeInvJSON(w, http.StatusNotFound, map[string]string{"error": "not-found"})
			return
		}
		cRec = h.maskCaseForCaller(ctx, caller, cRec)
		tab := q.Get("tab")
		if tab == "" {
			tab = "overview"
		}
		switch tab {
		case "overview", "hypotheses", "entities", "artifacts", "evidence", "review", "findings", "timeline":
		default:
			writeInvJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid-tab"})
			return
		}
		cc := toCaseCaller(ctx, caller)
		// P2-1: Pre-compute non-artifact Evidence IDs denied by live EvidenceSourceResolver once per case read
		// so Hypotheses, Findings, ObjectLinks, and Evidence enforce identical live authorization!
		rawEvsAll := h.ws.CaseStore.ListEvidenceForCase(caller.TenantRef, objectID)
		deniedNonArtEv := make(map[string]bool)
		if h.ws.EvidenceSources != nil {
			for _, ev := range rawEvsAll {
				if ev.SourceKind != "artifact" {
					if res, err := h.ws.EvidenceSources.ResolveEvidenceSource(ctx, cc, objectID, ev.SourceKind, ev.SourceID, ev.Origin); err != nil || !res.Exists || !res.Allowed {
						deniedNonArtEv[ev.EvidenceID] = true
					}
				}
			}
		}
		var hyps []casequeue.HypothesisRecord
		var comp *casequeue.HypothesisComparison
		if invCallerHasLivePerm(ctx, caller, casequeue.PermHypothesisRead) {
			rawHyps := h.ws.CaseStore.ListHypothesesForCase(caller.TenantRef, objectID)
			hyps = make([]casequeue.HypothesisRecord, 0, len(rawHyps))
			for _, hyp := range rawHyps {
				if !h.isSubObjectRevoked(caller, "hypothesis", hyp.HypothesisID) {
					hyps = append(hyps, h.ws.CaseStore.SanitizeHypothesisForCallerWithDenied(ctx, h.ws.ObjectAuthorizer, cc, hyp, deniedNonArtEv))
				}
			}
			if tab == "hypotheses" && len(hyps) >= 2 {
				ids := make([]string, 0, len(hyps))
				for _, hyp := range hyps {
					ids = append(ids, hyp.HypothesisID)
				}
				if cRes, cErr := h.ws.Hypotheses.CompareHypotheses(ctx, cc, objectID, ids); cErr == nil {
					comp = &cRes
				}
			}
		}
		var entities []casequeue.EntityRefRecord
		canEntityRead := invCallerHasLivePerm(ctx, caller, casequeue.PermEntityRead)
		if canEntityRead {
			rawEnts := h.ws.CaseStore.ListEntitiesForCase(caller.TenantRef, objectID)
			entities = make([]casequeue.EntityRefRecord, 0, len(rawEnts))
			for _, e := range rawEnts {
				if h.isSubObjectRevoked(caller, "entity", e.EntityID) {
					continue
				}
				entities = append(entities, maskEntityRecord(h.ws.CaseStore.SanitizeEntityForCaller(ctx, h.ws.ObjectAuthorizer, cc, e)))
			}
		}
		var links []casequeue.ObjectLinkRecord
		rawLinks := h.ws.CaseStore.ListObjectLinksForCase(caller.TenantRef, objectID)
		links = make([]casequeue.ObjectLinkRecord, 0, len(rawLinks))
		for _, lnk := range rawLinks {
			if !h.canReadLinkedObjectKind(ctx, caller, lnk.FromKind) || !h.canReadLinkedObjectKind(ctx, caller, lnk.ToKind) {
				continue
			}
			if !isTelemetryObjectLinkAllowed(cRec.EventLinks, lnk) {
				continue
			}
			if h.isSubObjectRevoked(caller, lnk.FromKind, lnk.FromID) || h.isSubObjectRevoked(caller, lnk.ToKind, lnk.ToID) {
				continue
			}
			if (lnk.FromKind == "evidence" && deniedNonArtEv[lnk.FromID]) ||
				(lnk.ToKind == "evidence" && deniedNonArtEv[lnk.ToID]) {
				continue
			}
			if !h.ws.CaseStore.IsCaseObjectEndpointAuthorized(ctx, h.ws.ObjectAuthorizer, cc, objectID, lnk.FromKind, lnk.FromID) ||
				!h.ws.CaseStore.IsCaseObjectEndpointAuthorized(ctx, h.ws.ObjectAuthorizer, cc, objectID, lnk.ToKind, lnk.ToID) ||
				(lnk.SourceRef != "" && !h.isLinkedEndpointAuthorized(ctx, cc, "object-link-source", lnk.SourceRef)) {
				continue
			}
			links = append(links, lnk)
		}
		var arts []casequeue.ArtifactRecord
		if invCallerHasLivePerm(ctx, caller, casequeue.PermArtifactRead) {
			rawArts := h.ws.CaseStore.ListArtifactsForCase(caller.TenantRef, objectID)
			arts = make([]casequeue.ArtifactRecord, 0, len(rawArts))
			for _, a := range rawArts {
				if sanArt, ok := h.ws.CaseStore.SanitizeArtifactForCaller(ctx, h.ws.ObjectAuthorizer, cc, a); ok {
					arts = append(arts, sanArt)
				}
			}
		}
		var evs []casequeue.EvidenceRecord
		if invCallerHasLivePerm(ctx, caller, casequeue.PermEvidenceRead) {
			evs = make([]casequeue.EvidenceRecord, 0, len(rawEvsAll))
			for _, ev := range rawEvsAll {
				sanEv, ok := h.ws.CaseStore.SanitizeEvidenceForCallerWithDenied(ctx, h.ws.ObjectAuthorizer, cc, ev, deniedNonArtEv)
				if !ok {
					continue
				}
				evs = append(evs, sanEv)
			}
		}
		var fnds []casequeue.FindingRecord
		if invCallerHasLivePerm(ctx, caller, casequeue.PermFindingRead) {
			rawFnds := h.ws.CaseStore.ListFindingsForCase(caller.TenantRef, objectID)
			fnds = make([]casequeue.FindingRecord, 0, len(rawFnds))
			for _, f := range rawFnds {
				if !h.isSubObjectRevoked(caller, "finding", f.FindingID) {
					fnds = append(fnds, h.ws.CaseStore.SanitizeFindingForCallerWithDenied(ctx, h.ws.ObjectAuthorizer, cc, f, deniedNonArtEv))
				}
			}
		}
		eff := ""
		if offline {
			eff = "offline"
		} else if !canEntityRead {
			eff = "partial"
		}
		if wantsJSON {
			writeInvJSON(w, http.StatusOK, map[string]any{
				"case": cRec, "tab": tab, "hypotheses": hyps, "hypothesis_comparison": comp,
				"entities": entities, "entities_restricted": !canEntityRead, "object_links": links,
				"artifacts": arts, "evidence": evs, "findings": fnds, "ui_state": eff, "csrf_token": csrfTok,
			})
			return
		}
		writeInvHTML(w, http.StatusOK, renderCaseWorkspaceHTML(caller, caseWorkspaceRenderData{
			Case: cRec, Tab: tab, Hypotheses: hyps, Comparison: comp,
			Entities: entities, CanEntityRead: canEntityRead, ObjectLinks: links, Artifacts: arts, Evidence: evs, Findings: fnds,
			UIState:   eff,
			CanManage: invCallerHasLivePerm(ctx, caller, casequeue.PermCaseManage),
			CanHyp:    invCallerHasLivePerm(ctx, caller, casequeue.PermHypothesisManage),
			CanArt:    invCallerHasLivePerm(ctx, caller, casequeue.PermArtifactManage),
			CanEv:     invCallerHasLivePerm(ctx, caller, casequeue.PermEvidenceManage),
			CanFind:   invCallerHasLivePerm(ctx, caller, casequeue.PermFindingManage),
			CSRFTok:   csrfTok, RetPath: retPath, NoticeCode: noticeCode,
		}))
	}
}

func (h *fullInvestigateWorkbenchHandler) isLinkedEndpointAuthorized(ctx context.Context, cc casequeue.CallerContext, kind, id string) bool {
	if h.ws.ObjectAuthorizer == nil {
		return true
	}
	ok, err := h.ws.ObjectAuthorizer.AuthorizeObjectRead(ctx, cc, kind, id)
	return err == nil && ok
}

func (h *fullInvestigateWorkbenchHandler) maskCaseForCaller(ctx context.Context, caller InvestigateCallerScope, cRec casequeue.CaseRecord) casequeue.CaseRecord {
	cc := toCaseCaller(ctx, caller)
	maskedCase := false
	if !invCallerHasLivePerm(ctx, caller, casequeue.PermIncidentRead) {
		if len(cRec.LinkedIncidentIDs) > 0 {
			maskedCase = true
		}
		cRec.LinkedIncidentIDs = nil
	} else if len(cRec.LinkedIncidentIDs) > 0 {
		keptInc := make([]string, 0, len(cRec.LinkedIncidentIDs))
		for _, iid := range cRec.LinkedIncidentIDs {
			if h.isLinkedEndpointAuthorized(ctx, cc, "incident", iid) {
				keptInc = append(keptInc, iid)
			}
		}
		if len(keptInc) < len(cRec.LinkedIncidentIDs) {
			maskedCase = true
		}
		cRec.LinkedIncidentIDs = keptInc
	}
	if !invCallerHasLivePerm(ctx, caller, hunt.PermissionHypothesisRead) {
		if len(cRec.HuntLinks) > 0 {
			maskedCase = true
		}
		cRec.HuntLinks = nil
	} else if len(cRec.HuntLinks) > 0 {
		keptHunts := make([]casequeue.HuntProvenanceLink, 0, len(cRec.HuntLinks))
		for _, hl := range cRec.HuntLinks {
			if !h.isLinkedEndpointAuthorized(ctx, cc, "hunt", hl.HuntID) {
				maskedCase = true
				continue
			}
			hlCp := hl
			if len(hl.SelectedReferences) > 0 {
				keptRefs := make([]casequeue.PromotedHuntReference, 0, len(hl.SelectedReferences))
				for _, ref := range hl.SelectedReferences {
					if !h.isHuntRefAuthorized(ctx, caller, cc, ref.Kind, ref.ID, ref.QueryRef, ref.ProvenanceRef) {
						maskedCase = true
						continue
					}
					keptRefs = append(keptRefs, ref)
				}
				hlCp.SelectedReferences = keptRefs
			}
			if len(hl.Limitations) > 0 {
				keptLims, dropped := h.filterHuntLimitations(ctx, caller, hl.Limitations)
				if dropped {
					maskedCase = true
				}
				hlCp.Limitations = keptLims
			}
			keptHunts = append(keptHunts, hlCp)
		}
		cRec.HuntLinks = keptHunts
	}
	if !invCallerHasLivePerm(ctx, caller, search.PermissionTelemetryRead) {
		if len(cRec.EventLinks) > 0 {
			maskedCase = true
		}
		cRec.EventLinks = nil
	} else if len(cRec.EventLinks) > 0 {
		canJobRead := invCallerHasLivePerm(ctx, caller, search.PermissionSearchJobRead)
		visLinks := make([]casequeue.CaseEventLink, 0, len(cRec.EventLinks))
		for _, lnk := range cRec.EventLinks {
			if h.isEventLinkAllowed(ctx, caller, lnk) {
				if !canJobRead {
					lnk.JobID = ""
					lnk.RunID = ""
				}
				visLinks = append(visLinks, lnk)
			}
		}
		if len(visLinks) < len(cRec.EventLinks) {
			maskedCase = true
		}
		cRec.EventLinks = visLinks
	}
	if maskedCase {
		cRec.AuditTrail = nil
	}
	return cRec
}

func (h *fullInvestigateWorkbenchHandler) isHuntRefKindPermitted(ctx context.Context, caller InvestigateCallerScope, kind string) bool {
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case string(hunt.ReferenceQuery), "saved-query":
		return invCallerHasLivePerm(ctx, caller, savedquery.PermissionQueryRead)
	case string(hunt.ReferenceSearchJob):
		return invCallerHasLivePerm(ctx, caller, search.PermissionSearchJobRead)
	case string(hunt.ReferenceCase):
		return invCallerHasLivePerm(ctx, caller, casequeue.PermCaseRead)
	case string(hunt.ReferenceHypothesis):
		return invCallerHasLivePerm(ctx, caller, casequeue.PermHypothesisRead)
	case string(hunt.ReferenceIncident):
		return invCallerHasLivePerm(ctx, caller, casequeue.PermIncidentRead)
	default:
		return false
	}
}

func (h *fullInvestigateWorkbenchHandler) isSavedQueryRefRevoked(caller InvestigateCallerScope, idOrQueryRef string) bool {
	if idOrQueryRef == "" {
		return false
	}
	if h.isSubObjectRevoked(caller, "saved-query", idOrQueryRef) || h.isSubObjectRevoked(caller, "query", idOrQueryRef) {
		return true
	}
	if h.ws.RefResolver != nil && (h.ws.RefResolver.IsReferenceRevoked(caller.TenantRef, caller.EnvironmentRef, string(hunt.ReferenceQuery), idOrQueryRef) ||
		h.ws.RefResolver.IsReferenceRevoked(caller.TenantRef, caller.EnvironmentRef, "saved-query", idOrQueryRef)) {
		return true
	}
	return false
}

func (h *fullInvestigateWorkbenchHandler) ensureSavedQueryNotRevoked(ctx context.Context, caller InvestigateCallerScope, assetID string) (int, string) {
	if assetID == "" {
		return 0, ""
	}
	if h.isSavedQueryRefRevoked(caller, assetID) {
		return http.StatusNotFound, "not-found"
	}
	if rec, err := h.ws.AssetStore.Get(ctx, caller.TenantRef, assetID); err == nil && rec != nil {
		if h.isSavedQueryRefRevoked(caller, rec.AssetID) || h.isSavedQueryRefRevoked(caller, rec.QueryRef) {
			return http.StatusNotFound, "not-found"
		}
	}
	return 0, ""
}

func (h *fullInvestigateWorkbenchHandler) isSavedQueryAssetAuthorized(ctx context.Context, caller InvestigateCallerScope, assetID string) bool {
	if assetID == "" || !invCallerHasLivePerm(ctx, caller, savedquery.PermissionQueryRead) {
		return false
	}
	if h.isSavedQueryRefRevoked(caller, assetID) {
		return false
	}
	qc := toSavedQueryCaller(ctx, caller)
	rec, code := h.ws.QueryAssets.Get(ctx, qc, caller.TenantRef, assetID)
	if code != savedquery.ErrorNone || rec == nil {
		return false
	}
	if rec.EnvironmentRef != "" && rec.EnvironmentRef != caller.EnvironmentRef {
		return false
	}
	if h.isSavedQueryRefRevoked(caller, rec.AssetID) || h.isSavedQueryRefRevoked(caller, rec.QueryRef) {
		return false
	}
	return true
}

func (h *fullInvestigateWorkbenchHandler) isSearchJobAuthorized(ctx context.Context, caller InvestigateCallerScope, jobID string) bool {
	if jobID == "" || !invCallerHasLivePerm(ctx, caller, search.PermissionSearchJobRead) {
		return false
	}
	cc := toCaseCaller(ctx, caller)
	if !h.isLinkedEndpointAuthorized(ctx, cc, "search-job", jobID) {
		return false
	}
	if h.ws.JobStore != nil {
		job, err := h.ws.JobStore.Get(ctx, caller.TenantRef, jobID)
		if err == nil {
			if job.Provenance.EnvironmentRef != "" && job.Provenance.EnvironmentRef != caller.EnvironmentRef {
				return false
			}
			for _, src := range job.Provenance.Sources {
				if caller.SourceAuthorizer != nil && !caller.SourceAuthorizer.AuthorizeSource(ctx, caller.PrincipalID, caller.TenantRef, caller.EnvironmentRef, src) {
					return false
				}
				if h.ws.SourceAuth != nil && !h.ws.SourceAuth.AuthorizeSource(ctx, caller.PrincipalID, caller.TenantRef, caller.EnvironmentRef, src) {
					return false
				}
				if h.ws.SourceAuthority != nil && h.ws.SourceAuthority.IsObjectRevoked(caller.TenantRef, caller.EnvironmentRef, "telemetry-source", src) {
					return false
				}
			}
			if job.Provenance.SavedAssetID != "" && !h.isSavedQueryAssetAuthorized(ctx, caller, job.Provenance.SavedAssetID) {
				return false
			}
			if job.Provenance.QueryRef != "" && h.isSavedQueryRefRevoked(caller, job.Provenance.QueryRef) {
				return false
			}
		}
	}
	return true
}

func (h *fullInvestigateWorkbenchHandler) isHuntRefAuthorized(ctx context.Context, caller InvestigateCallerScope, cc casequeue.CallerContext, kind, id, queryRef, provenanceRef string) bool {
	if !h.isHuntRefKindPermitted(ctx, caller, kind) {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case string(hunt.ReferenceQuery), "saved-query":
		if h.isSavedQueryRefRevoked(caller, id) || (provenanceRef != "" && h.isSavedQueryRefRevoked(caller, provenanceRef)) {
			return false
		}
		qc := toSavedQueryCaller(ctx, caller)
		if provenanceRef != "" {
			rec, pCode := h.ws.QueryAssets.Get(ctx, qc, caller.TenantRef, provenanceRef)
			switch pCode {
			case savedquery.ErrorNone:
				if rec == nil || (rec.EnvironmentRef != "" && rec.EnvironmentRef != caller.EnvironmentRef) {
					return false
				}
				return !h.isSavedQueryRefRevoked(caller, rec.AssetID) && !h.isSavedQueryRefRevoked(caller, rec.QueryRef)
			case savedquery.ErrorAssetAccessDenied, savedquery.ErrorCrossTenant, savedquery.ErrorUnauthorizedEnvironment:
				return false
			case savedquery.ErrorAssetNotFound:
				// Non-asset ProvenanceRef (e.g. LaunchSearch correlation ID or ad-hoc SearchJob ID):
				// if it matches a persisted SearchJob, enforce live job authorization, then fall through to id checks (R2-P2-1).
				if h.ws.JobStore != nil {
					if _, jErr := h.ws.JobStore.Get(ctx, caller.TenantRef, provenanceRef); jErr == nil {
						if !h.isSearchJobAuthorized(ctx, caller, provenanceRef) {
							return false
						}
					}
				}
			default:
				return false
			}
		}
		latest, _, code := h.ws.QueryAssets.ResolveAuthorizedByQueryRef(ctx, qc, caller.TenantRef, caller.EnvironmentRef, id, "")
		switch code {
		case savedquery.ErrorNone:
			return !h.isSavedQueryRefRevoked(caller, latest.AssetID) && !h.isSavedQueryRefRevoked(caller, latest.QueryRef)
		case savedquery.ErrorAssetAccessDenied, savedquery.ErrorCrossTenant, savedquery.ErrorUnauthorizedEnvironment:
			return false
		case savedquery.ErrorAssetNotFound:
			if rec, gCode := h.ws.QueryAssets.Get(ctx, qc, caller.TenantRef, id); gCode == savedquery.ErrorNone && rec != nil {
				return (rec.EnvironmentRef == "" || rec.EnvironmentRef == caller.EnvironmentRef) &&
					!h.isSavedQueryRefRevoked(caller, rec.AssetID) && !h.isSavedQueryRefRevoked(caller, rec.QueryRef)
			} else if gCode == savedquery.ErrorAssetAccessDenied || gCode == savedquery.ErrorCrossTenant {
				return false
			}
			// Ad-hoc query reference: already checked revocation above.
			return h.isLinkedEndpointAuthorized(ctx, cc, "query", id)
		default:
			return false
		}
	case string(hunt.ReferenceSearchJob):
		if !h.isSearchJobAuthorized(ctx, caller, id) {
			return false
		}
		if queryRef != "" {
			if h.isSavedQueryRefRevoked(caller, queryRef) {
				return false
			}
			qc := toSavedQueryCaller(ctx, caller)
			latest, _, code := h.ws.QueryAssets.ResolveAuthorizedByQueryRef(ctx, qc, caller.TenantRef, caller.EnvironmentRef, queryRef, "")
			if code == savedquery.ErrorAssetAccessDenied || code == savedquery.ErrorCrossTenant || code == savedquery.ErrorUnauthorizedEnvironment {
				return false
			}
			if code == savedquery.ErrorNone && latest != nil &&
				(h.isSavedQueryRefRevoked(caller, latest.AssetID) || h.isSavedQueryRefRevoked(caller, latest.QueryRef)) {
				return false
			}
		}
		return true
	case string(hunt.ReferenceHypothesis):
		return h.ws.CaseStore.IsCaseObjectEndpointAuthorized(ctx, h.ws.ObjectAuthorizer, cc, "", "hypothesis", id)
	default:
		return h.isLinkedEndpointAuthorized(ctx, cc, kind, id)
	}
}

func (h *fullInvestigateWorkbenchHandler) filterHuntLimitations(ctx context.Context, caller InvestigateCallerScope, lims []string) ([]string, bool) {
	if len(lims) == 0 {
		return lims, false
	}
	kept := make([]string, 0, len(lims))
	dropped := false
	for _, lim := range lims {
		if strings.HasPrefix(lim, "search-job:") {
			rest := strings.TrimPrefix(lim, "search-job:")
			jobID, _, _ := strings.Cut(rest, ":")
			if jobID != "" && !h.isSearchJobAuthorized(ctx, caller, jobID) {
				dropped = true
				continue
			}
		}
		kept = append(kept, lim)
	}
	return kept, dropped
}

func (h *fullInvestigateWorkbenchHandler) sanitizeHuntForCaller(ctx context.Context, caller InvestigateCallerScope, rec *hunt.HuntRecord) *hunt.HuntRecord {
	if rec == nil {
		return nil
	}
	cc := toCaseCaller(ctx, caller)
	cp := rec.Clone()
	scrubbed := false
	if cp.DerivedFromHuntID != "" && !h.isLinkedEndpointAuthorized(ctx, cc, "hunt", cp.DerivedFromHuntID) {
		cp.DerivedFromHuntID = ""
		scrubbed = true
	}
	if len(cp.PromotedCaseRefs) > 0 {
		if !invCallerHasLivePerm(ctx, caller, casequeue.PermCaseRead) {
			cp.PromotedCaseRefs = nil
			scrubbed = true
		} else {
			kept := make([]string, 0, len(cp.PromotedCaseRefs))
			for _, cid := range cp.PromotedCaseRefs {
				if h.isLinkedEndpointAuthorized(ctx, cc, "case", cid) {
					kept = append(kept, cid)
				} else {
					scrubbed = true
				}
			}
			cp.PromotedCaseRefs = kept
		}
	}
	if len(cp.References) > 0 {
		kept := make([]hunt.Reference, 0, len(cp.References))
		for _, ref := range cp.References {
			if !h.isHuntRefAuthorized(ctx, caller, cc, string(ref.Kind), ref.ID, ref.QueryRef, ref.ProvenanceRef) {
				scrubbed = true
				continue
			}
			kept = append(kept, ref)
		}
		cp.References = kept
	}
	if len(cp.Limitations) > 0 {
		keptLims, dropped := h.filterHuntLimitations(ctx, caller, cp.Limitations)
		if dropped {
			scrubbed = true
		}
		cp.Limitations = keptLims
	}
	if scrubbed {
		cp.AuditTrail = nil
	}
	return cp
}

func (h *fullInvestigateWorkbenchHandler) sanitizeSavedQueryForCaller(ctx context.Context, caller InvestigateCallerScope, rec *savedquery.SavedQueryAssetRecord) *savedquery.SavedQueryAssetRecord {
	if rec == nil {
		return nil
	}
	cc := toCaseCaller(ctx, caller)
	cp := rec.Clone()
	scrubbed := false
	checkAsset := func(id string) bool {
		return h.isSavedQueryAssetAuthorized(ctx, caller, id)
	}
	if cp.LineageRef != "" && !checkAsset(cp.LineageRef) {
		cp.LineageRef = ""
		cp.LineageVersion = ""
		scrubbed = true
	}
	if cp.ReplacementAssetRef != "" && !checkAsset(cp.ReplacementAssetRef) {
		cp.ReplacementAssetRef = ""
		scrubbed = true
	}
	if cp.SupersedesAssetRef != "" && !checkAsset(cp.SupersedesAssetRef) {
		cp.SupersedesAssetRef = ""
		scrubbed = true
	}
	if cp.SupersededByAssetRef != "" && !checkAsset(cp.SupersededByAssetRef) {
		cp.SupersededByAssetRef = ""
		scrubbed = true
	}
	if len(cp.LinkedHuntRefs) > 0 {
		if !invCallerHasLivePerm(ctx, caller, hunt.PermissionHypothesisRead) {
			cp.LinkedHuntRefs = nil
			scrubbed = true
		} else {
			kept := make([]string, 0, len(cp.LinkedHuntRefs))
			for _, hid := range cp.LinkedHuntRefs {
				if h.isLinkedEndpointAuthorized(ctx, cc, "hunt", hid) {
					kept = append(kept, hid)
				} else {
					scrubbed = true
				}
			}
			cp.LinkedHuntRefs = kept
		}
	}
	if len(cp.LinkedCaseRefs) > 0 {
		if !invCallerHasLivePerm(ctx, caller, casequeue.PermCaseRead) {
			cp.LinkedCaseRefs = nil
			scrubbed = true
		} else {
			kept := make([]string, 0, len(cp.LinkedCaseRefs))
			for _, cid := range cp.LinkedCaseRefs {
				if h.isLinkedEndpointAuthorized(ctx, cc, "case", cid) {
					kept = append(kept, cid)
				} else {
					scrubbed = true
				}
			}
			cp.LinkedCaseRefs = kept
		}
	}
	if scrubbed {
		cp.AuditTrail = nil
	}
	return cp
}

func (h *fullInvestigateWorkbenchHandler) canReadLinkedObjectKind(ctx context.Context, caller InvestigateCallerScope, kind string) bool {
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case "case":
		return invCallerHasLivePerm(ctx, caller, casequeue.PermCaseRead)
	case "entity":
		return invCallerHasLivePerm(ctx, caller, casequeue.PermEntityRead)
	case "hypothesis":
		return invCallerHasLivePerm(ctx, caller, casequeue.PermHypothesisRead)
	case "artifact":
		return invCallerHasLivePerm(ctx, caller, casequeue.PermArtifactRead)
	case "evidence":
		return invCallerHasLivePerm(ctx, caller, casequeue.PermEvidenceRead)
	case "finding":
		return invCallerHasLivePerm(ctx, caller, casequeue.PermFindingRead)
	case "incident":
		return invCallerHasLivePerm(ctx, caller, casequeue.PermIncidentRead)
	case "hunt":
		return invCallerHasLivePerm(ctx, caller, hunt.PermissionHypothesisRead)
	case "telemetry-event":
		return invCallerHasLivePerm(ctx, caller, search.PermissionTelemetryRead)
	default:
		return false
	}
}

func isTelemetryObjectLinkAllowed(authorizedEventLinks []casequeue.CaseEventLink, lnk casequeue.ObjectLinkRecord) bool {
	checkEnd := func(kind, rawID string) bool {
		if !strings.EqualFold(strings.TrimSpace(kind), "telemetry-event") {
			return true
		}
		id := strings.TrimSpace(rawID)
		if id == "" {
			return false
		}
		hasAt := strings.Contains(id, "@")
		for _, ev := range authorizedEventLinks {
			if hasAt {
				if ev.SourceRef != "" && ev.SourceRef+"@"+ev.EventRef == id {
					return true
				}
			} else if ev.EventRef == id {
				return true
			}
		}
		return false
	}
	return checkEnd(lnk.FromKind, lnk.FromID) && checkEnd(lnk.ToKind, lnk.ToID)
}

// -------------------------------------------------------------------------
// CAP-INV-005 Hunt Management POST Routes (7)
// -------------------------------------------------------------------------

func (h *fullInvestigateWorkbenchHandler) routeHuntCreate(w http.ResponseWriter, r *http.Request) {
	type reqT struct {
		HuntID          string   `json:"hunt_id,omitempty"`
		Question        string   `json:"question"`
		Scope           string   `json:"scope"`
		Objectives      []string `json:"objectives,omitempty"`
		TimeStart       string   `json:"time_start"`
		TimeEnd         string   `json:"time_end"`
		OwnerRef        string   `json:"owner_ref,omitempty"`
		ContributorRefs []string `json:"contributor_refs,omitempty"`
	}
	handleInvPost(h, w, r, http.StatusCreated, func(ctx context.Context, caller InvestigateCallerScope, in reqT) (any, int, string) {
		owner := in.OwnerRef
		if owner == "" {
			owner = caller.PrincipalID
		}
		rec, code := h.ws.Hunts.CreateDraft(ctx, toHuntCaller(ctx, caller), hunt.CreateHuntRequest{
			TenantRef: caller.TenantRef, EnvironmentRef: caller.EnvironmentRef,
			HuntID: in.HuntID, Question: in.Question, Scope: in.Scope, Objectives: in.Objectives,
			TimeStart: in.TimeStart, TimeEnd: in.TimeEnd, OwnerRef: owner, ContributorRefs: in.ContributorRefs,
			CorrelationID: "inv-hunt-" + caller.PrincipalID,
		})
		st, msg := mapHuntErr(code)
		return map[string]any{"hunt": rec}, st, msg
	})
}

func (h *fullInvestigateWorkbenchHandler) routeHuntTransition(w http.ResponseWriter, r *http.Request) {
	type reqT struct {
		HuntID           string         `json:"hunt_id"`
		ExpectedRevision uint64         `json:"expected_rev"`
		TargetState      hunt.HuntState `json:"target_state"`
		Conclusion       string         `json:"conclusion,omitempty"`
		Limitations      []string       `json:"limitations,omitempty"`
		Reason           string         `json:"reason,omitempty"`
	}
	handleInvPost(h, w, r, http.StatusOK, func(ctx context.Context, caller InvestigateCallerScope, in reqT) (any, int, string) {
		if h.isSubObjectRevoked(caller, "hunt", in.HuntID) {
			return nil, http.StatusNotFound, "not-found"
		}
		rec, code := h.ws.Hunts.TransitionState(ctx, toHuntCaller(ctx, caller), hunt.TransitionHuntRequest{
			TenantRef: caller.TenantRef, EnvironmentRef: caller.EnvironmentRef,
			HuntID: in.HuntID, ExpectedRevision: in.ExpectedRevision, TargetState: in.TargetState,
			Conclusion: in.Conclusion, Limitations: in.Limitations, Reason: in.Reason,
			CorrelationID: "inv-hunt-" + caller.PrincipalID,
		})
		st, msg := mapHuntErr(code)
		if code == hunt.ErrorNone {
			rec = h.sanitizeHuntForCaller(ctx, caller, rec)
		}
		return map[string]any{"hunt": rec}, st, msg
	})
}

func (h *fullInvestigateWorkbenchHandler) routeHuntContributors(w http.ResponseWriter, r *http.Request) {
	type reqT struct {
		HuntID           string   `json:"hunt_id"`
		ExpectedRevision uint64   `json:"expected_rev"`
		Add              []string `json:"add,omitempty"`
		Remove           []string `json:"remove,omitempty"`
	}
	handleInvPost(h, w, r, http.StatusOK, func(ctx context.Context, caller InvestigateCallerScope, in reqT) (any, int, string) {
		if h.isSubObjectRevoked(caller, "hunt", in.HuntID) {
			return nil, http.StatusNotFound, "not-found"
		}
		rec, code := h.ws.Hunts.ManageContributors(ctx, toHuntCaller(ctx, caller), caller.TenantRef, caller.EnvironmentRef, in.HuntID, in.ExpectedRevision, in.Add, in.Remove, "inv-hunt-"+caller.PrincipalID)
		st, msg := mapHuntErr(code)
		if code == hunt.ErrorNone {
			rec = h.sanitizeHuntForCaller(ctx, caller, rec)
		}
		return map[string]any{"hunt": rec}, st, msg
	})
}

func (h *fullInvestigateWorkbenchHandler) routeHuntLinkReference(w http.ResponseWriter, r *http.Request) {
	type linkRefDTO struct {
		Kind          hunt.ReferenceKind `json:"kind"`
		ID            string             `json:"id"`
		Version       string             `json:"version,omitempty"`
		QueryRef      string             `json:"query_ref,omitempty"`
		ProvenanceRef string             `json:"provenance_ref,omitempty"`
	}
	type reqT struct {
		HuntID           string     `json:"hunt_id"`
		ExpectedRevision uint64     `json:"expected_rev"`
		Reference        linkRefDTO `json:"reference"`
	}
	handleInvPost(h, w, r, http.StatusOK, func(ctx context.Context, caller InvestigateCallerScope, in reqT) (any, int, string) {
		if h.isSubObjectRevoked(caller, "hunt", in.HuntID) {
			return nil, http.StatusNotFound, "not-found"
		}
		ref := hunt.Reference{
			Kind:           in.Reference.Kind,
			ID:             in.Reference.ID,
			TenantRef:      caller.TenantRef,
			EnvironmentRef: caller.EnvironmentRef,
			AccessDecision: hunt.AccessAllow,
			QueryRef:       in.Reference.QueryRef,
			State:          hunt.ReferenceAvailable,
			Version:        in.Reference.Version,
			ProvenanceRef:  in.Reference.ProvenanceRef,
		}
		rec, code := h.ws.Hunts.LinkReference(ctx, toHuntCaller(ctx, caller), caller.TenantRef, caller.EnvironmentRef, in.HuntID, in.ExpectedRevision, ref, "inv-hunt-"+caller.PrincipalID)
		st, msg := mapHuntErr(code)
		if code == hunt.ErrorNone {
			rec = h.sanitizeHuntForCaller(ctx, caller, rec)
		}
		return map[string]any{"hunt": rec}, st, msg
	})
}

func (h *fullInvestigateWorkbenchHandler) routeHuntLaunchSearch(w http.ResponseWriter, r *http.Request) {
	type reqT struct {
		HuntID           string                      `json:"hunt_id"`
		ExpectedRevision uint64                      `json:"expected_rev"`
		SavedAssetID     string                      `json:"saved_asset_id,omitempty"`
		QueryRef         string                      `json:"query_ref,omitempty"`
		QueryVersion     string                      `json:"query_version,omitempty"`
		QueryText        string                      `json:"query_text,omitempty"`
		Sources          []string                    `json:"sources,omitempty"`
		ParameterValues  []savedquery.ParameterValue `json:"parameter_values,omitempty"`
		Rationale        string                      `json:"rationale,omitempty"`
	}
	handleInvPost(h, w, r, http.StatusCreated, func(ctx context.Context, caller InvestigateCallerScope, in reqT) (any, int, string) {
		if h.isSubObjectRevoked(caller, "hunt", in.HuntID) {
			return nil, http.StatusNotFound, "not-found"
		}
		if st, msg := h.ensureSavedQueryNotRevoked(ctx, caller, in.SavedAssetID); st != 0 {
			return nil, st, msg
		}
		if in.QueryRef != "" && h.isSavedQueryRefRevoked(caller, in.QueryRef) {
			return nil, http.StatusNotFound, "not-found"
		}
		rec, job, code := h.ws.Hunts.LaunchSearch(ctx, toHuntCaller(ctx, caller), hunt.LaunchHuntSearchRequest{
			TenantRef: caller.TenantRef, EnvironmentRef: caller.EnvironmentRef,
			HuntID: in.HuntID, ExpectedRevision: in.ExpectedRevision, SavedAssetID: in.SavedAssetID,
			QueryRef: in.QueryRef, QueryVersion: in.QueryVersion, QueryText: in.QueryText,
			Sources: in.Sources, AuthorizedSources: h.liveAuthorizedSources(ctx, caller),
			ParameterValues: in.ParameterValues, Rationale: in.Rationale,
			CorrelationID: "inv-hunt-" + caller.PrincipalID,
		})
		st, msg := mapHuntErr(code)
		if code == hunt.ErrorNone {
			rec = h.sanitizeHuntForCaller(ctx, caller, rec)
		}
		return map[string]any{"hunt": rec, "job": job}, st, msg
	})
}

func (h *fullInvestigateWorkbenchHandler) routeHuntPromoteCase(w http.ResponseWriter, r *http.Request) {
	type reqT struct {
		HuntID            string                       `json:"hunt_id"`
		SelectedRefIDs    []string                     `json:"selected_ref_ids,omitempty"`
		SelectedRefs      []hunt.ReferenceSelector     `json:"selected_refs,omitempty"`
		SelectedEventRefs []string                     `json:"selected_event_refs,omitempty"`
		SelectedEvents    []hunt.PromotedEventSelector `json:"selected_events,omitempty"`
		Summary           string                       `json:"summary"`
	}
	handleInvPost(h, w, r, http.StatusCreated, func(ctx context.Context, caller InvestigateCallerScope, in reqT) (any, int, string) {
		if h.isSubObjectRevoked(caller, "hunt", in.HuntID) {
			return nil, http.StatusNotFound, "not-found"
		}
		pkg, code := h.ws.Hunts.PrepareCasePromotion(ctx, toHuntCaller(ctx, caller), hunt.PrepareCasePromotionRequest{
			TenantRef: caller.TenantRef, EnvironmentRef: caller.EnvironmentRef,
			HuntID: in.HuntID, SelectedRefIDs: in.SelectedRefIDs, SelectedRefs: in.SelectedRefs,
			SelectedEventRefs: in.SelectedEventRefs, SelectedEvents: in.SelectedEvents,
			AuthorizedSources: h.liveAuthorizedSources(ctx, caller), Summary: in.Summary,
			CorrelationID: "inv-hunt-" + caller.PrincipalID,
		})
		st, msg := mapHuntErr(code)
		return map[string]any{"promotion": pkg}, st, msg
	})
}

func (h *fullInvestigateWorkbenchHandler) routeHuntReuse(w http.ResponseWriter, r *http.Request) {
	type reqT struct {
		ArchivedHuntID string `json:"archived_hunt_id"`
		NewHuntID      string `json:"new_hunt_id,omitempty"`
		NewTimeStart   string `json:"new_time_start"`
		NewTimeEnd     string `json:"new_time_end"`
	}
	handleInvPost(h, w, r, http.StatusCreated, func(ctx context.Context, caller InvestigateCallerScope, in reqT) (any, int, string) {
		if h.isSubObjectRevoked(caller, "hunt", in.ArchivedHuntID) {
			return nil, http.StatusNotFound, "not-found"
		}
		rec, code := h.ws.Hunts.ReuseFromArchive(ctx, toHuntCaller(ctx, caller), caller.TenantRef, caller.EnvironmentRef, in.ArchivedHuntID, in.NewHuntID, in.NewTimeStart, in.NewTimeEnd, "inv-hunt-"+caller.PrincipalID)
		st, msg := mapHuntErr(code)
		if code == hunt.ErrorNone {
			rec = h.sanitizeHuntForCaller(ctx, caller, rec)
		}
		return map[string]any{"hunt": rec}, st, msg
	})
}

// -------------------------------------------------------------------------
// CAP-INV-006 Saved Query Asset POST Routes (9)
// -------------------------------------------------------------------------

func (h *fullInvestigateWorkbenchHandler) routeQueryCreate(w http.ResponseWriter, r *http.Request) {
	type reqT struct {
		AssetID                string                     `json:"asset_id,omitempty"`
		AssetKind              savedquery.AssetKind       `json:"asset_kind,omitempty"`
		Name                   string                     `json:"name"`
		Description            string                     `json:"description,omitempty"`
		QueryRef               string                     `json:"query_ref,omitempty"`
		QueryVersion           string                     `json:"query_version,omitempty"`
		QueryText              string                     `json:"query_text"`
		Parameters             []savedquery.ParameterSpec `json:"parameters,omitempty"`
		RequiredSourceIDs      []string                   `json:"required_source_ids,omitempty"`
		RequiredFieldsBySource map[string][]string        `json:"required_fields_by_source,omitempty"`
		SharingScope           savedquery.SharingScope    `json:"sharing_scope,omitempty"`
	}
	handleInvPost(h, w, r, http.StatusCreated, func(ctx context.Context, caller InvestigateCallerScope, in reqT) (any, int, string) {
		kind := in.AssetKind
		if kind == "" {
			kind = savedquery.AssetSavedSearch
		}
		scope := in.SharingScope
		if scope == "" {
			scope = savedquery.SharePersonal
		}
		rec, code := h.ws.QueryAssets.CreateDraft(ctx, toSavedQueryCaller(ctx, caller), savedquery.CreateAssetRequest{
			TenantRef: caller.TenantRef, EnvironmentRef: caller.EnvironmentRef,
			AssetID: in.AssetID, AssetKind: kind, Name: in.Name, Description: in.Description,
			QueryRef: in.QueryRef, QueryVersion: in.QueryVersion, QueryText: in.QueryText,
			Parameters: in.Parameters, RequiredSourceIDs: in.RequiredSourceIDs,
			RequiredFieldsBySource: in.RequiredFieldsBySource, SharingScope: scope,
			CorrelationID: "inv-sqa-" + caller.PrincipalID,
		})
		st, msg := mapQueryErr(code)
		return map[string]any{"asset": rec}, st, msg
	})
}

func (h *fullInvestigateWorkbenchHandler) routeQueryVersion(w http.ResponseWriter, r *http.Request) {
	type reqT struct {
		AssetID                string                     `json:"asset_id"`
		ExpectedRevision       uint64                     `json:"expected_rev"`
		NewQueryVersion        string                     `json:"new_query_version"`
		QueryText              string                     `json:"query_text"`
		Parameters             []savedquery.ParameterSpec `json:"parameters,omitempty"`
		RequiredSourceIDs      []string                   `json:"required_source_ids,omitempty"`
		RequiredFieldsBySource map[string][]string        `json:"required_fields_by_source,omitempty"`
		Reason                 string                     `json:"reason,omitempty"`
	}
	handleInvPost(h, w, r, http.StatusOK, func(ctx context.Context, caller InvestigateCallerScope, in reqT) (any, int, string) {
		if st, msg := h.ensureSavedQueryNotRevoked(ctx, caller, in.AssetID); st != 0 {
			return nil, st, msg
		}
		rec, code := h.ws.QueryAssets.SaveNewVersion(ctx, toSavedQueryCaller(ctx, caller), savedquery.SaveNewVersionRequest{
			TenantRef: caller.TenantRef, AssetID: in.AssetID, ExpectedRevision: in.ExpectedRevision,
			NewQueryVersion: in.NewQueryVersion, QueryText: in.QueryText, Parameters: in.Parameters,
			RequiredSourceIDs: in.RequiredSourceIDs, RequiredFieldsBySource: in.RequiredFieldsBySource,
			Reason: in.Reason, CorrelationID: "inv-sqa-" + caller.PrincipalID,
		})
		st, msg := mapQueryErr(code)
		if code == savedquery.ErrorNone {
			rec = h.sanitizeSavedQueryForCaller(ctx, caller, rec)
		}
		return map[string]any{"asset": rec}, st, msg
	})
}

func (h *fullInvestigateWorkbenchHandler) routeQueryValidate(w http.ResponseWriter, r *http.Request) {
	type reqT struct {
		AssetID string `json:"asset_id"`
	}
	handleInvPost(h, w, r, http.StatusOK, func(ctx context.Context, caller InvestigateCallerScope, in reqT) (any, int, string) {
		if st, msg := h.ensureSavedQueryNotRevoked(ctx, caller, in.AssetID); st != 0 {
			return nil, st, msg
		}
		rec, code := h.ws.QueryAssets.ValidateCompatibility(ctx, toSavedQueryCaller(ctx, caller), caller.TenantRef, in.AssetID, "inv-sqa-"+caller.PrincipalID)
		st, msg := mapQueryErr(code)
		if code == savedquery.ErrorNone {
			rec = h.sanitizeSavedQueryForCaller(ctx, caller, rec)
		}
		return map[string]any{"asset": rec}, st, msg
	})
}

func (h *fullInvestigateWorkbenchHandler) routeQueryShare(w http.ResponseWriter, r *http.Request) {
	type reqT struct {
		AssetID           string                  `json:"asset_id"`
		ExpectedRevision  uint64                  `json:"expected_rev"`
		SharingScope      savedquery.SharingScope `json:"sharing_scope"`
		AllowedTeams      []string                `json:"allowed_teams,omitempty"`
		AllowedPrincipals []string                `json:"allowed_principals,omitempty"`
	}
	handleInvPost(h, w, r, http.StatusOK, func(ctx context.Context, caller InvestigateCallerScope, in reqT) (any, int, string) {
		if st, msg := h.ensureSavedQueryNotRevoked(ctx, caller, in.AssetID); st != 0 {
			return nil, st, msg
		}
		rec, code := h.ws.QueryAssets.Share(ctx, toSavedQueryCaller(ctx, caller), savedquery.ShareAssetRequest{
			TenantRef: caller.TenantRef, AssetID: in.AssetID, ExpectedRevision: in.ExpectedRevision,
			SharingScope: in.SharingScope, AllowedTeams: in.AllowedTeams, AllowedPrincipals: in.AllowedPrincipals,
			CorrelationID: "inv-sqa-" + caller.PrincipalID,
		})
		st, msg := mapQueryErr(code)
		if code == savedquery.ErrorNone {
			rec = h.sanitizeSavedQueryForCaller(ctx, caller, rec)
		}
		return map[string]any{"asset": rec}, st, msg
	})
}

func (h *fullInvestigateWorkbenchHandler) routeQueryDuplicate(w http.ResponseWriter, r *http.Request) {
	type reqT struct {
		SourceAssetID string `json:"source_asset_id"`
		NewAssetID    string `json:"new_asset_id,omitempty"`
		NewName       string `json:"new_name"`
	}
	handleInvPost(h, w, r, http.StatusCreated, func(ctx context.Context, caller InvestigateCallerScope, in reqT) (any, int, string) {
		if st, msg := h.ensureSavedQueryNotRevoked(ctx, caller, in.SourceAssetID); st != 0 {
			return nil, st, msg
		}
		rec, code := h.ws.QueryAssets.Duplicate(ctx, toSavedQueryCaller(ctx, caller), caller.TenantRef, in.SourceAssetID, in.NewAssetID, in.NewName, "inv-sqa-"+caller.PrincipalID)
		st, msg := mapQueryErr(code)
		if code == savedquery.ErrorNone {
			rec = h.sanitizeSavedQueryForCaller(ctx, caller, rec)
		}
		return map[string]any{"asset": rec}, st, msg
	})
}

func (h *fullInvestigateWorkbenchHandler) routeQueryDeprecate(w http.ResponseWriter, r *http.Request) {
	type reqT struct {
		AssetID             string `json:"asset_id"`
		ExpectedRevision    uint64 `json:"expected_rev"`
		Reason              string `json:"reason"`
		ReplacementAssetRef string `json:"replacement_asset_ref,omitempty"`
	}
	handleInvPost(h, w, r, http.StatusOK, func(ctx context.Context, caller InvestigateCallerScope, in reqT) (any, int, string) {
		if st, msg := h.ensureSavedQueryNotRevoked(ctx, caller, in.AssetID); st != 0 {
			return nil, st, msg
		}
		if st, msg := h.ensureSavedQueryNotRevoked(ctx, caller, in.ReplacementAssetRef); st != 0 {
			return nil, st, msg
		}
		rec, code := h.ws.QueryAssets.Deprecate(ctx, toSavedQueryCaller(ctx, caller), caller.TenantRef, in.AssetID, in.ExpectedRevision, in.Reason, in.ReplacementAssetRef, "inv-sqa-"+caller.PrincipalID)
		st, msg := mapQueryErr(code)
		if code == savedquery.ErrorNone {
			rec = h.sanitizeSavedQueryForCaller(ctx, caller, rec)
		}
		return map[string]any{"asset": rec}, st, msg
	})
}

func (h *fullInvestigateWorkbenchHandler) routeQuerySupersede(w http.ResponseWriter, r *http.Request) {
	type reqT struct {
		OlderID string `json:"older_id"`
		NewerID string `json:"newer_id"`
		Reason  string `json:"reason"`
	}
	handleInvPost(h, w, r, http.StatusOK, func(ctx context.Context, caller InvestigateCallerScope, in reqT) (any, int, string) {
		if st, msg := h.ensureSavedQueryNotRevoked(ctx, caller, in.OlderID); st != 0 {
			return nil, st, msg
		}
		if st, msg := h.ensureSavedQueryNotRevoked(ctx, caller, in.NewerID); st != 0 {
			return nil, st, msg
		}
		oldRec, newRec, code := h.ws.QueryAssets.Supersede(ctx, toSavedQueryCaller(ctx, caller), caller.TenantRef, in.OlderID, in.NewerID, in.Reason, "inv-sqa-"+caller.PrincipalID)
		st, msg := mapQueryErr(code)
		if code == savedquery.ErrorNone {
			oldRec = h.sanitizeSavedQueryForCaller(ctx, caller, oldRec)
			newRec = h.sanitizeSavedQueryForCaller(ctx, caller, newRec)
		}
		return map[string]any{"older": oldRec, "newer": newRec}, st, msg
	})
}

func (h *fullInvestigateWorkbenchHandler) routeQueryArchive(w http.ResponseWriter, r *http.Request) {
	type reqT struct {
		AssetID          string `json:"asset_id"`
		ExpectedRevision uint64 `json:"expected_rev"`
		Reason           string `json:"reason"`
	}
	handleInvPost(h, w, r, http.StatusOK, func(ctx context.Context, caller InvestigateCallerScope, in reqT) (any, int, string) {
		if st, msg := h.ensureSavedQueryNotRevoked(ctx, caller, in.AssetID); st != 0 {
			return nil, st, msg
		}
		rec, code := h.ws.QueryAssets.Archive(ctx, toSavedQueryCaller(ctx, caller), caller.TenantRef, in.AssetID, in.ExpectedRevision, in.Reason, "inv-sqa-"+caller.PrincipalID)
		st, msg := mapQueryErr(code)
		if code == savedquery.ErrorNone {
			rec = h.sanitizeSavedQueryForCaller(ctx, caller, rec)
		}
		return map[string]any{"asset": rec}, st, msg
	})
}

func (h *fullInvestigateWorkbenchHandler) routeQueryExecute(w http.ResponseWriter, r *http.Request) {
	type reqT struct {
		AssetID         string                      `json:"asset_id"`
		QueryVersion    string                      `json:"query_version,omitempty"`
		TimeStart       string                      `json:"time_start"`
		TimeEnd         string                      `json:"time_end"`
		ParameterValues []savedquery.ParameterValue `json:"parameter_values,omitempty"`
		Rationale       string                      `json:"rationale,omitempty"`
	}
	handleInvPost(h, w, r, http.StatusCreated, func(ctx context.Context, caller InvestigateCallerScope, in reqT) (any, int, string) {
		if st, msg := h.ensureSavedQueryNotRevoked(ctx, caller, in.AssetID); st != 0 {
			return nil, st, msg
		}
		resp, code := h.ws.QueryAssets.ExecuteViaEventSearch(ctx, toSavedQueryCaller(ctx, caller), savedquery.ExecuteAssetRequest{
			TenantRef: caller.TenantRef, EnvironmentRef: caller.EnvironmentRef,
			AssetID: in.AssetID, QueryVersion: in.QueryVersion, TimeStart: in.TimeStart, TimeEnd: in.TimeEnd,
			AuthorizedSources: h.liveAuthorizedSources(ctx, caller), ParameterValues: in.ParameterValues,
			Rationale: in.Rationale, CorrelationID: "inv-sqa-" + caller.PrincipalID,
		})
		st, msg := mapQueryErr(code)
		return map[string]any{"execution": resp}, st, msg
	})
}

// -------------------------------------------------------------------------
// CAP-INV-101/102 Case Lifecycle & Saved Views POST Routes (10)
// -------------------------------------------------------------------------

func (h *fullInvestigateWorkbenchHandler) routeCaseCreate(w http.ResponseWriter, r *http.Request) {
	type reqT struct {
		HumanID         string              `json:"human_id,omitempty"`
		Title           string              `json:"title"`
		Objective       string              `json:"objective"`
		Scope           string              `json:"scope"`
		NextAction      string              `json:"next_action,omitempty"`
		OwnerRef        string              `json:"owner_ref,omitempty"`
		ContributorRefs []string            `json:"contributor_refs,omitempty"`
		InitialState    casequeue.CaseState `json:"initial_state,omitempty"`
		Rationale       string              `json:"rationale"`
	}
	handleInvPost(h, w, r, http.StatusCreated, func(ctx context.Context, caller InvestigateCallerScope, in reqT) (any, int, string) {
		rec, err := h.ws.Cases.CreateCase(ctx, toCaseCaller(ctx, caller), casequeue.CreateCaseRequest{
			HumanID: in.HumanID, Title: in.Title, Objective: in.Objective, Scope: in.Scope,
			NextAction: in.NextAction, OwnerRef: in.OwnerRef, ContributorRefs: in.ContributorRefs,
			InitialState: in.InitialState, Rationale: in.Rationale,
		})
		if err == nil {
			rec = h.maskCaseForCaller(ctx, caller, rec)
		}
		st, msg := mapCaseErr(err)
		return map[string]any{"case": rec}, st, msg
	})
}

func (h *fullInvestigateWorkbenchHandler) routeCaseUpdate(w http.ResponseWriter, r *http.Request) {
	type reqT struct {
		CaseID           string `json:"case_id"`
		ExpectedRevision uint64 `json:"expected_rev"`
		Objective        string `json:"objective"`
		Scope            string `json:"scope"`
		NextAction       string `json:"next_action,omitempty"`
		Rationale        string `json:"rationale"`
	}
	handleInvPost(h, w, r, http.StatusOK, func(ctx context.Context, caller InvestigateCallerScope, in reqT) (any, int, string) {
		if st, msg := h.ensureCaseNotRevoked(caller, in.CaseID); st != 0 {
			return nil, st, msg
		}
		rec, err := h.ws.Cases.UpdateMetadata(ctx, toCaseCaller(ctx, caller), casequeue.UpdateCaseMetadataRequest{
			CaseID: in.CaseID, ExpectedRevision: in.ExpectedRevision, Objective: in.Objective,
			Scope: in.Scope, NextAction: in.NextAction, Rationale: in.Rationale,
		})
		if err == nil {
			rec = h.maskCaseForCaller(ctx, caller, rec)
		}
		st, msg := mapCaseErr(err)
		return map[string]any{"case": rec}, st, msg
	})
}

func (h *fullInvestigateWorkbenchHandler) routeCaseAssign(w http.ResponseWriter, r *http.Request) {
	type reqT struct {
		CaseID           string   `json:"case_id"`
		ExpectedRevision uint64   `json:"expected_rev"`
		OwnerRef         string   `json:"owner_ref"`
		ContributorRefs  []string `json:"contributor_refs,omitempty"`
		Rationale        string   `json:"rationale"`
		FromCaseQueue    bool     `json:"from_case_queue,omitempty"`
	}
	handleInvPost(h, w, r, http.StatusOK, func(ctx context.Context, caller InvestigateCallerScope, in reqT) (any, int, string) {
		if st, msg := h.ensureCaseNotRevoked(caller, in.CaseID); st != 0 {
			return nil, st, msg
		}
		rec, err := h.ws.Cases.AssignCase(ctx, toCaseCaller(ctx, caller), casequeue.AssignCaseRequest{
			CaseID: in.CaseID, ExpectedRevision: in.ExpectedRevision, OwnerRef: in.OwnerRef,
			ContributorRefs: in.ContributorRefs, Rationale: in.Rationale, FromCaseQueue: in.FromCaseQueue,
		})
		if err == nil {
			rec = h.maskCaseForCaller(ctx, caller, rec)
		}
		st, msg := mapCaseErr(err)
		return map[string]any{"case": rec}, st, msg
	})
}

func (h *fullInvestigateWorkbenchHandler) routeCaseTransition(w http.ResponseWriter, r *http.Request) {
	type reqT struct {
		CaseID           string              `json:"case_id"`
		ExpectedRevision uint64              `json:"expected_rev"`
		TargetState      casequeue.CaseState `json:"target_state"`
		Rationale        string              `json:"rationale"`
	}
	handleInvPost(h, w, r, http.StatusOK, func(ctx context.Context, caller InvestigateCallerScope, in reqT) (any, int, string) {
		if st, msg := h.ensureCaseNotRevoked(caller, in.CaseID); st != 0 {
			return nil, st, msg
		}
		rec, err := h.ws.Cases.TransitionState(ctx, toCaseCaller(ctx, caller), casequeue.TransitionCaseRequest{
			CaseID: in.CaseID, ExpectedRevision: in.ExpectedRevision, TargetState: in.TargetState, Rationale: in.Rationale,
		})
		if err == nil {
			rec = h.maskCaseForCaller(ctx, caller, rec)
		}
		st, msg := mapCaseErr(err)
		return map[string]any{"case": rec}, st, msg
	})
}

func (h *fullInvestigateWorkbenchHandler) routeCaseLinkIncident(w http.ResponseWriter, r *http.Request) {
	type reqT struct {
		CaseID           string `json:"case_id"`
		ExpectedRevision uint64 `json:"expected_rev"`
		IncidentID       string `json:"incident_id"`
		Rationale        string `json:"rationale"`
	}
	handleInvPost(h, w, r, http.StatusOK, func(ctx context.Context, caller InvestigateCallerScope, in reqT) (any, int, string) {
		if st, msg := h.ensureCaseNotRevoked(caller, in.CaseID); st != 0 {
			return nil, st, msg
		}
		ctxWithPrincipal := WithCommandIncidentPrincipal(ctx, caller.PrincipalID)
		res, err := h.ws.Cases.LinkIncident(ctxWithPrincipal, toCaseCaller(ctx, caller), in.CaseID, in.ExpectedRevision, in.IncidentID, in.Rationale)
		if err == nil {
			res.Case = h.maskCaseForCaller(ctx, caller, res.Case)
		}
		st, msg := mapCaseErr(err)
		return map[string]any{"link": res}, st, msg
	})
}

func (h *fullInvestigateWorkbenchHandler) routeCaseAcceptHunt(w http.ResponseWriter, r *http.Request) {
	type reqT struct {
		Promotion *hunt.CasePromotionPackage `json:"promotion"`
		Title     string                     `json:"title"`
	}
	handleInvPost(h, w, r, http.StatusCreated, func(ctx context.Context, caller InvestigateCallerScope, in reqT) (any, int, string) {
		if in.Promotion != nil && h.isSubObjectRevoked(caller, "hunt", in.Promotion.SourceHuntID) {
			return nil, http.StatusNotFound, "not-found"
		}
		rec, err := h.ws.Cases.AcceptHuntPromotion(ctx, toCaseCaller(ctx, caller), in.Promotion, in.Title)
		if err == nil {
			rec = h.maskCaseForCaller(ctx, caller, rec)
		}
		st, msg := mapCaseErr(err)
		return map[string]any{"case": rec}, st, msg
	})
}

func (h *fullInvestigateWorkbenchHandler) routeCaseAcceptSearchLink(w http.ResponseWriter, r *http.Request) {
	type reqT struct {
		ExpectedRevision uint64                      `json:"expected_rev"`
		Draft            *search.CaseResultLinkDraft `json:"draft"`
	}
	handleInvPost(h, w, r, http.StatusOK, func(ctx context.Context, caller InvestigateCallerScope, in reqT) (any, int, string) {
		if in.Draft != nil {
			if st, msg := h.ensureCaseNotRevoked(caller, in.Draft.CaseRef); st != 0 {
				return nil, st, msg
			}
		}
		rec, err := h.ws.Cases.AcceptEventSearchLink(ctx, toCaseCaller(ctx, caller), in.ExpectedRevision, in.Draft)
		if err == nil {
			rec = h.maskCaseForCaller(ctx, caller, rec)
		}
		st, msg := mapCaseErr(err)
		return map[string]any{"case": rec}, st, msg
	})
}

func (h *fullInvestigateWorkbenchHandler) routeCaseAcceptInspectionLink(w http.ResponseWriter, r *http.Request) {
	type reqT struct {
		ExpectedRevision uint64                         `json:"expected_rev"`
		Draft            *inspection.CaseEventLinkDraft `json:"draft"`
	}
	handleInvPost(h, w, r, http.StatusOK, func(ctx context.Context, caller InvestigateCallerScope, in reqT) (any, int, string) {
		if in.Draft != nil {
			if st, msg := h.ensureCaseNotRevoked(caller, in.Draft.CaseRef); st != 0 {
				return nil, st, msg
			}
		}
		rec, err := h.ws.Cases.AcceptEventInspectionLink(ctx, toCaseCaller(ctx, caller), in.ExpectedRevision, in.Draft)
		if err == nil {
			rec = h.maskCaseForCaller(ctx, caller, rec)
		}
		st, msg := mapCaseErr(err)
		return map[string]any{"case": rec}, st, msg
	})
}

func (h *fullInvestigateWorkbenchHandler) routeCaseViewSave(w http.ResponseWriter, r *http.Request) {
	type reqT struct {
		ViewID           string   `json:"view_id,omitempty"`
		ExpectedRevision uint64   `json:"expected_rev,omitempty"`
		Name             string   `json:"name"`
		Version          string   `json:"version"`
		SharedWith       []string `json:"shared_with,omitempty"`
	}
	handleInvPost(h, w, r, http.StatusCreated, func(ctx context.Context, caller InvestigateCallerScope, in reqT) (any, int, string) {
		rec, err := h.ws.SavedViews.SaveView(ctx, toCaseCaller(ctx, caller), casequeue.SaveViewRequest{
			ViewID: in.ViewID, ExpectedRevision: in.ExpectedRevision, Name: in.Name, Version: in.Version, SharedWith: in.SharedWith,
		})
		st, msg := mapCaseErr(err)
		return map[string]any{"view": rec}, st, msg
	})
}

func (h *fullInvestigateWorkbenchHandler) routeCaseViewRevoke(w http.ResponseWriter, r *http.Request) {
	type reqT struct {
		ViewID    string `json:"view_id"`
		Rationale string `json:"rationale"`
	}
	handleInvPost(h, w, r, http.StatusOK, func(ctx context.Context, caller InvestigateCallerScope, in reqT) (any, int, string) {
		rec, err := h.ws.SavedViews.RevokeView(ctx, toCaseCaller(ctx, caller), in.ViewID, in.Rationale)
		st, msg := mapCaseErr(err)
		return map[string]any{"view": rec}, st, msg
	})
}

// -------------------------------------------------------------------------
// CAP-INV-103 Hypothesis POST Routes (4)
// -------------------------------------------------------------------------

func (h *fullInvestigateWorkbenchHandler) routeHypPropose(w http.ResponseWriter, r *http.Request) {
	type reqT struct {
		CaseID               string   `json:"case_id"`
		Statement            string   `json:"statement"`
		ConfirmationCriteria string   `json:"confirmation_criteria"`
		RefutationCriteria   string   `json:"refutation_criteria"`
		AIProposed           bool     `json:"ai_proposed,omitempty"`
		AgentRef             string   `json:"agent_ref,omitempty"`
		AgentVersion         string   `json:"agent_version,omitempty"`
		ToolCallRefs         []string `json:"tool_call_refs,omitempty"`
	}
	handleInvPost(h, w, r, http.StatusCreated, func(ctx context.Context, caller InvestigateCallerScope, in reqT) (any, int, string) {
		if st, msg := h.ensureCaseNotRevoked(caller, in.CaseID); st != 0 {
			return nil, st, msg
		}
		rec, err := h.ws.Hypotheses.ProposeHypothesis(ctx, toCaseCaller(ctx, caller), casequeue.ProposeHypothesisRequest{
			CaseID: in.CaseID, Statement: in.Statement, ConfirmationCriteria: in.ConfirmationCriteria,
			RefutationCriteria: in.RefutationCriteria, AIProposed: in.AIProposed, AgentRef: in.AgentRef,
			AgentVersion: in.AgentVersion, ToolCallRefs: in.ToolCallRefs,
		})
		st, msg := mapCaseErr(err)
		return map[string]any{"hypothesis": rec}, st, msg
	})
}

func (h *fullInvestigateWorkbenchHandler) routeHypLinkEvidence(w http.ResponseWriter, r *http.Request) {
	type reqT struct {
		HypothesisID string `json:"hypothesis_id"`
		EvidenceID   string `json:"evidence_id"`
		Relation     string `json:"relation"`
		Rationale    string `json:"rationale"`
	}
	handleInvPost(h, w, r, http.StatusOK, func(ctx context.Context, caller InvestigateCallerScope, in reqT) (any, int, string) {
		if st, msg := h.ensureHypothesisNotRevoked(caller, in.HypothesisID); st != 0 {
			return nil, st, msg
		}
		if st, msg := h.ensureEvidenceNotRevoked(caller, in.EvidenceID); st != 0 {
			return nil, st, msg
		}
		cc := toCaseCaller(ctx, caller)
		rec, err := h.ws.Hypotheses.LinkEvidence(ctx, cc, in.HypothesisID, in.EvidenceID, in.Relation, in.Rationale)
		st, msg := mapCaseErr(err)
		if err == nil {
			rec = h.ws.CaseStore.SanitizeHypothesisForCaller(ctx, h.ws.ObjectAuthorizer, cc, rec)
		}
		return map[string]any{"hypothesis": rec}, st, msg
	})
}

func (h *fullInvestigateWorkbenchHandler) routeHypTransition(w http.ResponseWriter, r *http.Request) {
	type reqT struct {
		HypothesisID string                    `json:"hypothesis_id"`
		TargetState  casequeue.HypothesisState `json:"target_state"`
		Rationale    string                    `json:"rationale"`
	}
	handleInvPost(h, w, r, http.StatusOK, func(ctx context.Context, caller InvestigateCallerScope, in reqT) (any, int, string) {
		if st, msg := h.ensureHypothesisNotRevoked(caller, in.HypothesisID); st != 0 {
			return nil, st, msg
		}
		cc := toCaseCaller(ctx, caller)
		rec, err := h.ws.Hypotheses.TransitionState(ctx, cc, in.HypothesisID, in.TargetState, in.Rationale)
		st, msg := mapCaseErr(err)
		if err == nil {
			rec = h.ws.CaseStore.SanitizeHypothesisForCaller(ctx, h.ws.ObjectAuthorizer, cc, rec)
		}
		return map[string]any{"hypothesis": rec}, st, msg
	})
}

func (h *fullInvestigateWorkbenchHandler) routeHypSupersede(w http.ResponseWriter, r *http.Request) {
	type reqT struct {
		OlderID   string `json:"older_id"`
		Statement string `json:"statement"`
		Confirm   string `json:"confirmation_criteria"`
		Refute    string `json:"refutation_criteria"`
		Rationale string `json:"rationale"`
	}
	handleInvPost(h, w, r, http.StatusCreated, func(ctx context.Context, caller InvestigateCallerScope, in reqT) (any, int, string) {
		if st, msg := h.ensureHypothesisNotRevoked(caller, in.OlderID); st != 0 {
			return nil, st, msg
		}
		cc := toCaseCaller(ctx, caller)
		rec, err := h.ws.Hypotheses.SupersedeHypothesis(ctx, cc, in.OlderID, in.Statement, in.Confirm, in.Refute, in.Rationale)
		st, msg := mapCaseErr(err)
		if err == nil {
			rec = h.ws.CaseStore.SanitizeHypothesisForCaller(ctx, h.ws.ObjectAuthorizer, cc, rec)
		}
		return map[string]any{"hypothesis": rec}, st, msg
	})
}

// -------------------------------------------------------------------------
// CAP-INV-104 Entities & Relationships POST Routes (7)
// -------------------------------------------------------------------------

func (h *fullInvestigateWorkbenchHandler) routeEntityRegister(w http.ResponseWriter, r *http.Request) {
	type reqT struct {
		CaseID     string                `json:"case_id"`
		EntityType string                `json:"entity_type"`
		Value      string                `json:"value"`
		State      casequeue.EntityState `json:"state"`
	}
	handleInvPost(h, w, r, http.StatusCreated, func(ctx context.Context, caller InvestigateCallerScope, in reqT) (any, int, string) {
		if st, msg := h.ensureCaseNotRevoked(caller, in.CaseID); st != 0 {
			return nil, st, msg
		}
		rec, err := h.ws.ObjectLinks.RegisterEntity(ctx, toCaseCaller(ctx, caller), in.CaseID, in.EntityType, in.Value, in.State)
		st, msg := mapCaseErr(err)
		return map[string]any{"entity": maskEntityRecord(rec)}, st, msg
	})
}

func (h *fullInvestigateWorkbenchHandler) routeEntityAnnotate(w http.ResponseWriter, r *http.Request) {
	type reqT struct {
		EntityID         string   `json:"entity_id"`
		ExpectedRevision uint64   `json:"expected_rev"`
		Body             string   `json:"body"`
		Aliases          []string `json:"aliases,omitempty"`
		Rationale        string   `json:"rationale"`
	}
	handleInvPost(h, w, r, http.StatusOK, func(ctx context.Context, caller InvestigateCallerScope, in reqT) (any, int, string) {
		if st, msg := h.ensureEntityNotRevoked(caller, in.EntityID); st != 0 {
			return nil, st, msg
		}
		cc := toCaseCaller(ctx, caller)
		rec, err := h.ws.ObjectLinks.AnnotateEntity(ctx, cc, casequeue.AnnotateEntityRequest{
			EntityID: in.EntityID, ExpectedRevision: in.ExpectedRevision, Body: in.Body, Aliases: in.Aliases, Rationale: in.Rationale,
		})
		st, msg := mapCaseErr(err)
		if err == nil {
			rec = h.ws.CaseStore.SanitizeEntityForCaller(ctx, h.ws.ObjectAuthorizer, cc, rec)
		}
		return map[string]any{"entity": maskEntityRecord(rec)}, st, msg
	})
}

func (h *fullInvestigateWorkbenchHandler) routeEntityPivot(w http.ResponseWriter, r *http.Request) {
	type reqT struct {
		EntityID       string                      `json:"entity_id"`
		Target         casequeue.EntityPivotTarget `json:"target"`
		TimeStart      time.Time                   `json:"time_start"`
		TimeEnd        time.Time                   `json:"time_end"`
		IncludeAliases bool                        `json:"include_aliases,omitempty"`
		ReturnOrigin   string                      `json:"return_origin,omitempty"`
	}
	handleInvPost(h, w, r, http.StatusOK, func(ctx context.Context, caller InvestigateCallerScope, in reqT) (any, int, string) {
		if st, msg := h.ensureEntityNotRevoked(caller, in.EntityID); st != 0 {
			return nil, st, msg
		}
		draft, err := h.ws.ObjectLinks.PrepareEntityPivot(ctx, toCaseCaller(ctx, caller), casequeue.PrepareEntityPivotRequest{
			EntityID: in.EntityID, Target: in.Target, TimeStart: in.TimeStart, TimeEnd: in.TimeEnd,
			IncludeAliases: in.IncludeAliases, ReturnOrigin: in.ReturnOrigin,
		})
		st, msg := mapCaseErr(err)
		return map[string]any{"pivot": draft}, st, msg
	})
}

func (h *fullInvestigateWorkbenchHandler) routeEntityLink(w http.ResponseWriter, r *http.Request) {
	type reqT struct {
		CaseID       string    `json:"case_id"`
		FromKind     string    `json:"from_kind"`
		FromID       string    `json:"from_id"`
		ToKind       string    `json:"to_kind"`
		ToID         string    `json:"to_id"`
		RelationType string    `json:"relation_type"`
		SourceRef    string    `json:"source_ref"`
		ObservedAt   time.Time `json:"observed_at"`
	}
	handleInvPost(h, w, r, http.StatusCreated, func(ctx context.Context, caller InvestigateCallerScope, in reqT) (any, int, string) {
		if st, msg := h.ensureCaseNotRevoked(caller, in.CaseID); st != 0 {
			return nil, st, msg
		}
		if h.isSubObjectRevoked(caller, in.FromKind, in.FromID) || h.isSubObjectRevoked(caller, in.ToKind, in.ToID) ||
			(in.SourceRef != "" && h.isSubObjectRevoked(caller, "telemetry-source", in.SourceRef)) {
			return nil, http.StatusNotFound, "not-found"
		}
		rec, err := h.ws.ObjectLinks.LinkObjects(ctx, toCaseCaller(ctx, caller), casequeue.LinkObjectsRequest{
			CaseID: in.CaseID, FromKind: in.FromKind, FromID: in.FromID, ToKind: in.ToKind, ToID: in.ToID,
			RelationType: in.RelationType, SourceRef: in.SourceRef, ObservedAt: in.ObservedAt,
		})
		st, msg := mapCaseErr(err)
		return map[string]any{"link": rec}, st, msg
	})
}

func (h *fullInvestigateWorkbenchHandler) routeEntityFlagConflict(w http.ResponseWriter, r *http.Request) {
	type reqT struct {
		EntityID string `json:"entity_id"`
		Note     string `json:"note"`
	}
	handleInvPost(h, w, r, http.StatusOK, func(ctx context.Context, caller InvestigateCallerScope, in reqT) (any, int, string) {
		if st, msg := h.ensureEntityNotRevoked(caller, in.EntityID); st != 0 {
			return nil, st, msg
		}
		cc := toCaseCaller(ctx, caller)
		rec, err := h.ws.ObjectLinks.FlagConflict(ctx, cc, in.EntityID, in.Note)
		st, msg := mapCaseErr(err)
		if err == nil {
			rec = h.ws.CaseStore.SanitizeEntityForCaller(ctx, h.ws.ObjectAuthorizer, cc, rec)
		}
		return map[string]any{"entity": maskEntityRecord(rec)}, st, msg
	})
}

func (h *fullInvestigateWorkbenchHandler) routeEntityProposeMerge(w http.ResponseWriter, r *http.Request) {
	type reqT struct {
		SourceID  string `json:"source_id"`
		TargetID  string `json:"target_id"`
		Rationale string `json:"rationale"`
	}
	handleInvPost(h, w, r, http.StatusCreated, func(ctx context.Context, caller InvestigateCallerScope, in reqT) (any, int, string) {
		if st, msg := h.ensureEntityNotRevoked(caller, in.SourceID); st != 0 {
			return nil, st, msg
		}
		if st, msg := h.ensureEntityNotRevoked(caller, in.TargetID); st != 0 {
			return nil, st, msg
		}
		prop, err := h.ws.ObjectLinks.ProposeMerge(ctx, toCaseCaller(ctx, caller), in.SourceID, in.TargetID, in.Rationale)
		if err == nil {
			h.recordProposalMeta(caller, prop)
		}
		st, msg := mapCaseErr(err)
		return map[string]any{"proposal": prop}, st, msg
	})
}

func (h *fullInvestigateWorkbenchHandler) routeEntityApproveMerge(w http.ResponseWriter, r *http.Request) {
	type reqT struct {
		ProposalID string `json:"proposal_id"`
		Rationale  string `json:"rationale"`
	}
	handleInvPost(h, w, r, http.StatusOK, func(ctx context.Context, caller InvestigateCallerScope, in reqT) (any, int, string) {
		if st, msg := h.ensureMergeProposalNotRevoked(ctx, caller, in.ProposalID); st != 0 {
			return nil, st, msg
		}
		prop, err := h.ws.ObjectLinks.ApproveMergeBySharedOwner(ctx, toCaseCaller(ctx, caller), in.ProposalID, in.Rationale)
		st, msg := mapCaseErr(err)
		return map[string]any{"proposal": prop}, st, msg
	})
}

// -------------------------------------------------------------------------
// CAP-INV-105 Artifact POST Routes (7)
// -------------------------------------------------------------------------

func (h *fullInvestigateWorkbenchHandler) routeArtifactRegister(w http.ResponseWriter, r *http.Request) {
	type reqT struct {
		CaseID            string `json:"case_id"`
		ArtifactType      string `json:"artifact_type"`
		Origin            string `json:"origin,omitempty"`
		AcquisitionMethod string `json:"acquisition_method,omitempty"`
		SourceRef         string `json:"source_ref,omitempty"`
		DigestRef         string `json:"digest_ref,omitempty"`
		Restricted        bool   `json:"restricted,omitempty"`
	}
	handleInvPost(h, w, r, http.StatusCreated, func(ctx context.Context, caller InvestigateCallerScope, in reqT) (any, int, string) {
		if st, msg := h.ensureCaseNotRevoked(caller, in.CaseID); st != 0 {
			return nil, st, msg
		}
		rec, err := h.ws.Artifacts.RegisterArtifact(ctx, toCaseCaller(ctx, caller), casequeue.RegisterArtifactRequest{
			CaseID: in.CaseID, ArtifactType: in.ArtifactType, Origin: in.Origin,
			AcquisitionMethod: in.AcquisitionMethod, SourceRef: in.SourceRef,
			DigestRef: in.DigestRef, Restricted: in.Restricted,
		})
		st, msg := mapCaseErr(err)
		return map[string]any{"artifact": rec}, st, msg
	})
}

func (h *fullInvestigateWorkbenchHandler) routeArtifactAcceptProposal(w http.ResponseWriter, r *http.Request) {
	type reqT struct {
		Draft             *inspection.ArtifactProposalDraft `json:"draft"`
		ArtifactType      string                            `json:"artifact_type"`
		AcquisitionMethod string                            `json:"acquisition_method"`
	}
	handleInvPost(h, w, r, http.StatusCreated, func(ctx context.Context, caller InvestigateCallerScope, in reqT) (any, int, string) {
		if in.Draft != nil {
			if st, msg := h.ensureCaseNotRevoked(caller, in.Draft.CaseRef); st != 0 {
				return nil, st, msg
			}
		}
		rec, err := h.ws.Artifacts.AcceptArtifactProposal(ctx, toCaseCaller(ctx, caller), in.Draft, in.ArtifactType, in.AcquisitionMethod)
		st, msg := mapCaseErr(err)
		return map[string]any{"artifact": rec}, st, msg
	})
}

func (h *fullInvestigateWorkbenchHandler) routeArtifactPromoteAttachment(w http.ResponseWriter, r *http.Request) {
	type reqT struct {
		CaseID            string `json:"case_id"`
		AttachmentID      string `json:"attachment_id"`
		OriginNoteRef     string `json:"origin_note_ref"`
		ArtifactType      string `json:"artifact_type"`
		AcquisitionMethod string `json:"acquisition_method"`
		Rationale         string `json:"rationale"`
	}
	handleInvPost(h, w, r, http.StatusCreated, func(ctx context.Context, caller InvestigateCallerScope, in reqT) (any, int, string) {
		if st, msg := h.ensureCaseNotRevoked(caller, in.CaseID); st != 0 {
			return nil, st, msg
		}
		rec, err := h.ws.Artifacts.PromoteAttachmentToArtifact(ctx, toCaseCaller(ctx, caller), in.CaseID, in.AttachmentID, in.OriginNoteRef, in.ArtifactType, in.AcquisitionMethod, in.Rationale)
		st, msg := mapCaseErr(err)
		return map[string]any{"artifact": rec}, st, msg
	})
}

func (h *fullInvestigateWorkbenchHandler) routeArtifactDerivative(w http.ResponseWriter, r *http.Request) {
	type reqT struct {
		ParentID       string `json:"parent_id"`
		ArtifactType   string `json:"artifact_type"`
		Transformation string `json:"transformation"`
		Producer       string `json:"producer"`
		Rationale      string `json:"rationale"`
	}
	handleInvPost(h, w, r, http.StatusCreated, func(ctx context.Context, caller InvestigateCallerScope, in reqT) (any, int, string) {
		if st, msg := h.ensureArtifactNotRevoked(caller, in.ParentID); st != 0 {
			return nil, st, msg
		}
		rec, err := h.ws.Artifacts.CreateDerivative(ctx, toCaseCaller(ctx, caller), in.ParentID, in.ArtifactType, in.Transformation, in.Producer, in.Rationale)
		st, msg := mapCaseErr(err)
		return map[string]any{"artifact": rec}, st, msg
	})
}

func (h *fullInvestigateWorkbenchHandler) routeArtifactMarkCandidate(w http.ResponseWriter, r *http.Request) {
	type reqT struct {
		ArtifactID string `json:"artifact_id"`
		Rationale  string `json:"rationale"`
	}
	handleInvPost(h, w, r, http.StatusOK, func(ctx context.Context, caller InvestigateCallerScope, in reqT) (any, int, string) {
		if st, msg := h.ensureArtifactNotRevoked(caller, in.ArtifactID); st != 0 {
			return nil, st, msg
		}
		cc := toCaseCaller(ctx, caller)
		rec, err := h.ws.Artifacts.MarkCandidateEvidence(ctx, cc, in.ArtifactID, in.Rationale)
		st, msg := mapCaseErr(err)
		if err == nil {
			if san, ok := h.ws.CaseStore.SanitizeArtifactForCaller(ctx, h.ws.ObjectAuthorizer, cc, rec); ok {
				rec = san
			}
		}
		return map[string]any{"artifact": rec}, st, msg
	})
}

func (h *fullInvestigateWorkbenchHandler) routeArtifactRetire(w http.ResponseWriter, r *http.Request) {
	type reqT struct {
		ArtifactID string `json:"artifact_id"`
		Rationale  string `json:"rationale"`
	}
	handleInvPost(h, w, r, http.StatusOK, func(ctx context.Context, caller InvestigateCallerScope, in reqT) (any, int, string) {
		if st, msg := h.ensureArtifactNotRevoked(caller, in.ArtifactID); st != 0 {
			return nil, st, msg
		}
		cc := toCaseCaller(ctx, caller)
		rec, err := h.ws.Artifacts.RetireArtifact(ctx, cc, in.ArtifactID, in.Rationale)
		st, msg := mapCaseErr(err)
		if err == nil {
			if san, ok := h.ws.CaseStore.SanitizeArtifactForCaller(ctx, h.ws.ObjectAuthorizer, cc, rec); ok {
				rec = san
			}
		}
		return map[string]any{"artifact": rec}, st, msg
	})
}

func (h *fullInvestigateWorkbenchHandler) routeArtifactExportPrep(w http.ResponseWriter, r *http.Request) {
	type reqT struct {
		ArtifactID         string `json:"artifact_id"`
		Format             string `json:"format"`
		Classification     string `json:"classification"`
		RecipientRef       string `json:"recipient_ref"`
		IncludeDerivatives bool   `json:"include_derivatives,omitempty"`
		AllowRestricted    bool   `json:"allow_restricted,omitempty"`
		Rationale          string `json:"rationale"`
	}
	handleInvPost(h, w, r, http.StatusOK, func(ctx context.Context, caller InvestigateCallerScope, in reqT) (any, int, string) {
		if st, msg := h.ensureArtifactNotRevoked(caller, in.ArtifactID); st != 0 {
			return nil, st, msg
		}
		pkg, err := h.ws.Artifacts.PrepareArtifactExport(ctx, toCaseCaller(ctx, caller), casequeue.PrepareArtifactExportRequest{
			ArtifactID: in.ArtifactID, Format: in.Format, Classification: in.Classification,
			RecipientRef: in.RecipientRef, IncludeDerivatives: in.IncludeDerivatives,
			AllowRestricted: in.AllowRestricted, Rationale: in.Rationale,
		})
		st, msg := mapCaseErr(err)
		return map[string]any{"export_package": pkg}, st, msg
	})
}

// -------------------------------------------------------------------------
// CAP-INV-107/108 Evidence Creation & Qualification POST Routes (8)
// -------------------------------------------------------------------------

func (h *fullInvestigateWorkbenchHandler) routeEvidenceCreate(w http.ResponseWriter, r *http.Request) {
	type reqT struct {
		CaseID            string   `json:"case_id"`
		SourceKind        string   `json:"source_kind"`
		SourceID          string   `json:"source_id"`
		Origin            string   `json:"origin"`
		AcquisitionMethod string   `json:"acquisition_method"`
		QualificationNote string   `json:"qualification_note,omitempty"`
		ContentDigest     string   `json:"content_digest,omitempty"`
		Transformations   []string `json:"transformations,omitempty"`
	}
	handleInvPost(h, w, r, http.StatusCreated, func(ctx context.Context, caller InvestigateCallerScope, in reqT) (any, int, string) {
		if st, msg := h.ensureCaseNotRevoked(caller, in.CaseID); st != 0 {
			return nil, st, msg
		}
		if h.isSubObjectRevoked(caller, in.SourceKind, in.SourceID) {
			return nil, http.StatusNotFound, "not-found"
		}
		rec, err := h.ws.Evidence.CreateEvidence(ctx, toCaseCaller(ctx, caller), casequeue.CreateEvidenceRequest{
			CaseID: in.CaseID, SourceKind: in.SourceKind, SourceID: in.SourceID, Origin: in.Origin,
			AcquisitionMethod: in.AcquisitionMethod, QualificationNote: in.QualificationNote,
			ContentDigest: in.ContentDigest, Transformations: in.Transformations,
		})
		st, msg := mapCaseErr(err)
		return map[string]any{"evidence": rec}, st, msg
	})
}

func (h *fullInvestigateWorkbenchHandler) routeEvidenceAcceptCandidate(w http.ResponseWriter, r *http.Request) {
	type reqT struct {
		Draft             *inspection.EvidenceCandidateDraft `json:"draft"`
		AcquisitionMethod string                             `json:"acquisition_method"`
	}
	handleInvPost(h, w, r, http.StatusCreated, func(ctx context.Context, caller InvestigateCallerScope, in reqT) (any, int, string) {
		if in.Draft != nil {
			if st, msg := h.ensureCaseNotRevoked(caller, in.Draft.CaseRef); st != 0 {
				return nil, st, msg
			}
		}
		rec, err := h.ws.Evidence.AcceptEvidenceCandidate(ctx, toCaseCaller(ctx, caller), in.Draft, in.AcquisitionMethod)
		st, msg := mapCaseErr(err)
		return map[string]any{"evidence": rec}, st, msg
	})
}

func (h *fullInvestigateWorkbenchHandler) routeEvidenceQualify(w http.ResponseWriter, r *http.Request) {
	type reqT struct {
		EvidenceID          string                        `json:"evidence_id"`
		TargetQualification casequeue.QualificationState  `json:"target_qualification"`
		Integrity           casequeue.DimensionAssessment `json:"integrity"`
		Relevance           casequeue.DimensionAssessment `json:"relevance"`
		Reliability         casequeue.DimensionAssessment `json:"reliability"`
		Confidence          casequeue.DimensionAssessment `json:"confidence"`
		CollectionRationale string                        `json:"collection_rationale,omitempty"`
	}
	handleInvPost(h, w, r, http.StatusOK, func(ctx context.Context, caller InvestigateCallerScope, in reqT) (any, int, string) {
		if st, msg := h.ensureEvidenceNotRevoked(caller, in.EvidenceID); st != 0 {
			return nil, st, msg
		}
		cc := toCaseCaller(ctx, caller)
		res, err := h.ws.Evidence.ReviewAndQualify(ctx, cc, casequeue.QualifyEvidenceRequest{
			EvidenceID: in.EvidenceID, TargetQualification: in.TargetQualification,
			Integrity: in.Integrity, Relevance: in.Relevance, Reliability: in.Reliability,
			Confidence: in.Confidence, CollectionRationale: in.CollectionRationale,
		})
		st, msg := mapCaseErr(err)
		if err == nil {
			if san, ok := h.ws.CaseStore.SanitizeEvidenceForCaller(ctx, h.ws.ObjectAuthorizer, cc, res.Evidence); ok {
				res.Evidence = san
			}
		}
		return map[string]any{"qualification": res}, st, msg
	})
}

func (h *fullInvestigateWorkbenchHandler) routeEvidenceContest(w http.ResponseWriter, r *http.Request) {
	type reqT struct {
		EvidenceID string `json:"evidence_id"`
		Reason     string `json:"reason"`
	}
	handleInvPost(h, w, r, http.StatusOK, func(ctx context.Context, caller InvestigateCallerScope, in reqT) (any, int, string) {
		if st, msg := h.ensureEvidenceNotRevoked(caller, in.EvidenceID); st != 0 {
			return nil, st, msg
		}
		cc := toCaseCaller(ctx, caller)
		rec, notified, err := h.ws.Evidence.ContestEvidence(ctx, cc, in.EvidenceID, in.Reason)
		st, msg := mapCaseErr(err)
		if err == nil {
			if san, ok := h.ws.CaseStore.SanitizeEvidenceForCaller(ctx, h.ws.ObjectAuthorizer, cc, rec); ok {
				rec = san
			}
		}
		return map[string]any{"evidence": rec, "notified_findings": notified}, st, msg
	})
}

func (h *fullInvestigateWorkbenchHandler) routeEvidenceResolveContest(w http.ResponseWriter, r *http.Request) {
	type reqT struct {
		EvidenceID          string                       `json:"evidence_id"`
		ContestID           string                       `json:"contest_id"`
		ExpectedRevision    uint64                       `json:"expected_rev"`
		Disposition         casequeue.ContestDisposition `json:"disposition"`
		ResolutionRationale string                       `json:"resolution_rationale"`
		CollectionRationale string                       `json:"collection_rationale,omitempty"`
	}
	handleInvPost(h, w, r, http.StatusOK, func(ctx context.Context, caller InvestigateCallerScope, in reqT) (any, int, string) {
		if st, msg := h.ensureEvidenceNotRevoked(caller, in.EvidenceID); st != 0 {
			return nil, st, msg
		}
		cc := toCaseCaller(ctx, caller)
		res, err := h.ws.Evidence.ResolveContest(ctx, cc, casequeue.ResolveContestRequest{
			EvidenceID: in.EvidenceID, ContestID: in.ContestID, ExpectedRevision: in.ExpectedRevision,
			Disposition: in.Disposition, ResolutionRationale: in.ResolutionRationale, CollectionRationale: in.CollectionRationale,
		})
		st, msg := mapCaseErr(err)
		if err == nil {
			if san, ok := h.ws.CaseStore.SanitizeEvidenceForCaller(ctx, h.ws.ObjectAuthorizer, cc, res.Evidence); ok {
				res.Evidence = san
			}
		}
		return map[string]any{"resolution": res}, st, msg
	})
}

func (h *fullInvestigateWorkbenchHandler) routeEvidenceSupersede(w http.ResponseWriter, r *http.Request) {
	type reqT struct {
		OlderEvidenceID   string   `json:"older_evidence_id"`
		ExpectedRevision  uint64   `json:"expected_rev"`
		SourceKind        string   `json:"source_kind"`
		SourceID          string   `json:"source_id"`
		Origin            string   `json:"origin"`
		AcquisitionMethod string   `json:"acquisition_method"`
		QualificationNote string   `json:"qualification_note,omitempty"`
		ContentDigest     string   `json:"content_digest,omitempty"`
		Transformations   []string `json:"transformations,omitempty"`
		Rationale         string   `json:"rationale"`
	}
	handleInvPost(h, w, r, http.StatusCreated, func(ctx context.Context, caller InvestigateCallerScope, in reqT) (any, int, string) {
		if st, msg := h.ensureEvidenceNotRevoked(caller, in.OlderEvidenceID); st != 0 {
			return nil, st, msg
		}
		if h.isSubObjectRevoked(caller, in.SourceKind, in.SourceID) {
			return nil, http.StatusNotFound, "not-found"
		}
		cc := toCaseCaller(ctx, caller)
		res, err := h.ws.Evidence.SupersedeEvidence(ctx, cc, casequeue.SupersedeEvidenceRequest{
			OlderEvidenceID: in.OlderEvidenceID, ExpectedRevision: in.ExpectedRevision,
			SourceKind: in.SourceKind, SourceID: in.SourceID, Origin: in.Origin,
			AcquisitionMethod: in.AcquisitionMethod, QualificationNote: in.QualificationNote,
			ContentDigest: in.ContentDigest, Transformations: in.Transformations, Rationale: in.Rationale,
		})
		st, msg := mapCaseErr(err)
		if err == nil {
			if san, ok := h.ws.CaseStore.SanitizeEvidenceForCaller(ctx, h.ws.ObjectAuthorizer, cc, res.Predecessor); ok {
				res.Predecessor = san
			}
			if san, ok := h.ws.CaseStore.SanitizeEvidenceForCaller(ctx, h.ws.ObjectAuthorizer, cc, res.Successor); ok {
				res.Successor = san
			}
		}
		return map[string]any{"supersession": res}, st, msg
	})
}

func (h *fullInvestigateWorkbenchHandler) routeEvidenceWithdraw(w http.ResponseWriter, r *http.Request) {
	type reqT struct {
		EvidenceID string `json:"evidence_id"`
		Reason     string `json:"reason"`
	}
	handleInvPost(h, w, r, http.StatusOK, func(ctx context.Context, caller InvestigateCallerScope, in reqT) (any, int, string) {
		if st, msg := h.ensureEvidenceNotRevoked(caller, in.EvidenceID); st != 0 {
			return nil, st, msg
		}
		cc := toCaseCaller(ctx, caller)
		rec, notified, err := h.ws.Evidence.WithdrawEvidence(ctx, cc, in.EvidenceID, in.Reason)
		st, msg := mapCaseErr(err)
		if err == nil {
			if san, ok := h.ws.CaseStore.SanitizeEvidenceForCaller(ctx, h.ws.ObjectAuthorizer, cc, rec); ok {
				rec = san
			}
		}
		return map[string]any{"evidence": rec, "notified_findings": notified}, st, msg
	})
}

func (h *fullInvestigateWorkbenchHandler) routeEvidenceExportPrep(w http.ResponseWriter, r *http.Request) {
	type reqT struct {
		CaseID          string   `json:"case_id"`
		EvidenceIDs     []string `json:"evidence_ids"`
		Format          string   `json:"format"`
		Classification  string   `json:"classification"`
		RecipientRef    string   `json:"recipient_ref"`
		AllowRestricted bool     `json:"allow_restricted,omitempty"`
		Rationale       string   `json:"rationale"`
	}
	handleInvPost(h, w, r, http.StatusOK, func(ctx context.Context, caller InvestigateCallerScope, in reqT) (any, int, string) {
		if st, msg := h.ensureCaseNotRevoked(caller, in.CaseID); st != 0 {
			return nil, st, msg
		}
		for _, evID := range in.EvidenceIDs {
			if st, msg := h.ensureEvidenceNotRevoked(caller, evID); st != 0 {
				return nil, st, msg
			}
		}
		pkg, err := h.ws.Evidence.PrepareEvidenceExportPackage(ctx, toCaseCaller(ctx, caller), casequeue.PrepareEvidenceExportRequest{
			CaseID: in.CaseID, EvidenceIDs: in.EvidenceIDs, Format: in.Format,
			Classification: in.Classification, RecipientRef: in.RecipientRef,
			AllowRestricted: in.AllowRestricted, Rationale: in.Rationale,
		})
		st, msg := mapCaseErr(err)
		return map[string]any{"export_package": pkg}, st, msg
	})
}

// -------------------------------------------------------------------------
// CAP-INV-109 Finding POST Routes (7)
// -------------------------------------------------------------------------

func (h *fullInvestigateWorkbenchHandler) routeFindingAuthor(w http.ResponseWriter, r *http.Request) {
	type reqT struct {
		CaseID                string   `json:"case_id"`
		Title                 string   `json:"title"`
		Summary               string   `json:"summary"`
		SupportingEvidenceIDs []string `json:"supporting_evidence_ids"`
		ContradictingIDs      []string `json:"contradicting_ids,omitempty"`
		HypothesisIDs         []string `json:"hypothesis_ids,omitempty"`
		AIProposed            bool     `json:"ai_proposed,omitempty"`
		AgentRef              string   `json:"agent_ref,omitempty"`
		AgentVersion          string   `json:"agent_version,omitempty"`
	}
	handleInvPost(h, w, r, http.StatusCreated, func(ctx context.Context, caller InvestigateCallerScope, in reqT) (any, int, string) {
		if st, msg := h.ensureCaseNotRevoked(caller, in.CaseID); st != 0 {
			return nil, st, msg
		}
		for _, evID := range in.SupportingEvidenceIDs {
			if st, msg := h.ensureEvidenceNotRevoked(caller, evID); st != 0 {
				return nil, st, msg
			}
		}
		for _, evID := range in.ContradictingIDs {
			if st, msg := h.ensureEvidenceNotRevoked(caller, evID); st != 0 {
				return nil, st, msg
			}
		}
		for _, hypID := range in.HypothesisIDs {
			if st, msg := h.ensureHypothesisNotRevoked(caller, hypID); st != 0 {
				return nil, st, msg
			}
		}
		rec, err := h.ws.Findings.AuthorFinding(ctx, toCaseCaller(ctx, caller), casequeue.AuthorFindingRequest{
			CaseID: in.CaseID, Title: in.Title, Summary: in.Summary,
			SupportingEvidenceIDs: in.SupportingEvidenceIDs, ContradictingIDs: in.ContradictingIDs,
			HypothesisIDs: in.HypothesisIDs, AIProposed: in.AIProposed, AgentRef: in.AgentRef, AgentVersion: in.AgentVersion,
		})
		st, msg := mapCaseErr(err)
		return map[string]any{"finding": rec}, st, msg
	})
}

func (h *fullInvestigateWorkbenchHandler) routeFindingSubmitReview(w http.ResponseWriter, r *http.Request) {
	type reqT struct {
		FindingID string `json:"finding_id"`
		Rationale string `json:"rationale"`
	}
	handleInvPost(h, w, r, http.StatusOK, func(ctx context.Context, caller InvestigateCallerScope, in reqT) (any, int, string) {
		if st, msg := h.ensureFindingNotRevoked(caller, in.FindingID); st != 0 {
			return nil, st, msg
		}
		cc := toCaseCaller(ctx, caller)
		rec, err := h.ws.Findings.SubmitForReview(ctx, cc, in.FindingID, in.Rationale)
		st, msg := mapCaseErr(err)
		if err == nil {
			rec = h.ws.CaseStore.SanitizeFindingForCaller(ctx, h.ws.ObjectAuthorizer, cc, rec)
		}
		return map[string]any{"finding": rec}, st, msg
	})
}

func (h *fullInvestigateWorkbenchHandler) routeFindingConfirm(w http.ResponseWriter, r *http.Request) {
	type reqT struct {
		FindingID                  string `json:"finding_id"`
		ReviewMethod               string `json:"review_method"`
		Rationale                  string `json:"rationale"`
		AcknowledgedContradictions bool   `json:"acknowledged_contradictions,omitempty"`
	}
	handleInvPost(h, w, r, http.StatusOK, func(ctx context.Context, caller InvestigateCallerScope, in reqT) (any, int, string) {
		if st, msg := h.ensureFindingNotRevoked(caller, in.FindingID); st != 0 {
			return nil, st, msg
		}
		cc := toCaseCaller(ctx, caller)
		rec, err := h.ws.Findings.ConfirmFinding(ctx, cc, casequeue.ConfirmFindingRequest{
			FindingID: in.FindingID, ReviewMethod: in.ReviewMethod, Rationale: in.Rationale,
			AcknowledgedContradictions: in.AcknowledgedContradictions,
		})
		st, msg := mapCaseErr(err)
		if err == nil {
			rec = h.ws.CaseStore.SanitizeFindingForCaller(ctx, h.ws.ObjectAuthorizer, cc, rec)
		}
		return map[string]any{"finding": rec}, st, msg
	})
}

func (h *fullInvestigateWorkbenchHandler) routeFindingDispute(w http.ResponseWriter, r *http.Request) {
	type reqT struct {
		FindingID string `json:"finding_id"`
		Reason    string `json:"reason"`
	}
	handleInvPost(h, w, r, http.StatusOK, func(ctx context.Context, caller InvestigateCallerScope, in reqT) (any, int, string) {
		if st, msg := h.ensureFindingNotRevoked(caller, in.FindingID); st != 0 {
			return nil, st, msg
		}
		cc := toCaseCaller(ctx, caller)
		rec, err := h.ws.Findings.DisputeFinding(ctx, cc, in.FindingID, in.Reason)
		st, msg := mapCaseErr(err)
		if err == nil {
			rec = h.ws.CaseStore.SanitizeFindingForCaller(ctx, h.ws.ObjectAuthorizer, cc, rec)
		}
		return map[string]any{"finding": rec}, st, msg
	})
}

func (h *fullInvestigateWorkbenchHandler) routeFindingSupersede(w http.ResponseWriter, r *http.Request) {
	type reqT struct {
		OlderID       string   `json:"older_id"`
		NewTitle      string   `json:"new_title"`
		NewSummary    string   `json:"new_summary"`
		Rationale     string   `json:"rationale"`
		NewSupportIDs []string `json:"new_support_ids"`
	}
	handleInvPost(h, w, r, http.StatusCreated, func(ctx context.Context, caller InvestigateCallerScope, in reqT) (any, int, string) {
		if st, msg := h.ensureFindingNotRevoked(caller, in.OlderID); st != 0 {
			return nil, st, msg
		}
		for _, evID := range in.NewSupportIDs {
			if st, msg := h.ensureEvidenceNotRevoked(caller, evID); st != 0 {
				return nil, st, msg
			}
		}
		cc := toCaseCaller(ctx, caller)
		rec, err := h.ws.Findings.SupersedeFinding(ctx, cc, in.OlderID, in.NewTitle, in.NewSummary, in.Rationale, in.NewSupportIDs)
		st, msg := mapCaseErr(err)
		if err == nil {
			rec = h.ws.CaseStore.SanitizeFindingForCaller(ctx, h.ws.ObjectAuthorizer, cc, rec)
		}
		return map[string]any{"finding": rec}, st, msg
	})
}

func (h *fullInvestigateWorkbenchHandler) routeFindingWithdraw(w http.ResponseWriter, r *http.Request) {
	type reqT struct {
		FindingID        string `json:"finding_id"`
		ExpectedRevision uint64 `json:"expected_rev"`
		Rationale        string `json:"rationale"`
	}
	handleInvPost(h, w, r, http.StatusOK, func(ctx context.Context, caller InvestigateCallerScope, in reqT) (any, int, string) {
		if st, msg := h.ensureFindingNotRevoked(caller, in.FindingID); st != 0 {
			return nil, st, msg
		}
		cc := toCaseCaller(ctx, caller)
		rec, err := h.ws.Findings.WithdrawFinding(ctx, cc, casequeue.WithdrawFindingRequest{
			FindingID: in.FindingID, ExpectedRevision: in.ExpectedRevision, Rationale: in.Rationale,
		})
		st, msg := mapCaseErr(err)
		if err == nil {
			rec = h.ws.CaseStore.SanitizeFindingForCaller(ctx, h.ws.ObjectAuthorizer, cc, rec)
		}
		return map[string]any{"finding": rec}, st, msg
	})
}

func (h *fullInvestigateWorkbenchHandler) routeFindingActionRequestPrep(w http.ResponseWriter, r *http.Request) {
	type reqT struct {
		FindingID      string `json:"finding_id"`
		ProposedAction string `json:"proposed_action"`
		Rationale      string `json:"rationale"`
	}
	handleInvPost(h, w, r, http.StatusOK, func(ctx context.Context, caller InvestigateCallerScope, in reqT) (any, int, string) {
		if st, msg := h.ensureFindingNotRevoked(caller, in.FindingID); st != 0 {
			return nil, st, msg
		}
		draft, err := h.ws.Findings.PrepareActionRequestInput(ctx, toCaseCaller(ctx, caller), in.FindingID, in.ProposedAction, in.Rationale)
		st, msg := mapCaseErr(err)
		return map[string]any{"action_request_input": draft}, st, msg
	})
}
