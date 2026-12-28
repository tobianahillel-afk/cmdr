package workqueue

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
	"strconv"
	"strings"
	"time"
)

const maxCommandMutationBodyBytes = 64 << 10

// CommandCallerSessionResolver authenticates an HTTP request strictly server-side and returns
// the verified CommandCallerContext (never trusting client headers, query params, or JSON).
type CommandCallerSessionResolver interface {
	ResolveCommandCaller(r *http.Request) (context.Context, CommandCallerContext, error)
}

// CommandReturnAuthorizerFunc enforces server-side owner authorization for non-local ?return= / _return paths (F06).
type CommandReturnAuthorizerFunc func(ctx context.Context, caller CommandCallerContext, raw string) (string, bool)

type commandOfflineCtxKey struct{}

// WithCommandOffline attaches real server-side offline read-only state to the request context (F08).
func WithCommandOffline(ctx context.Context, offline bool) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, commandOfflineCtxKey{}, offline)
}

// IsCommandOffline reports whether the verified server session context is in offline read-only mode (F08).
func IsCommandOffline(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(commandOfflineCtxKey{}).(bool)
	return v
}

// CommandMutationsHTTPConfig wires interactive Command HTML/JSON pages and all same-origin
// CSRF-protected POST mutation routes directly to the durable Command services while leaving
// legacy read-only GET /command/work-queue and GET /command/incident-detail untouched.
type CommandMutationsHTTPConfig struct {
	Sessions              CommandCallerSessionResolver
	Store                 *FileCommandStore
	Owner                 *CanonicalCommandOwner
	Auth                  CommandAccessAuthorizer
	QueueSvc              *CommandQueueService
	AssignmentSvc         *AssignmentService
	OwnershipSvc          *OwnershipService
	PrioritySvc           *PriorityService
	SLASvc                *SLAService
	IncidentSvc           *IncidentService
	TaskSvc               *TaskService
	BulkSvc               *BulkService
	EscalationSvc         *EscalationService
	ReturnRouteAuthorizer CommandReturnAuthorizerFunc
	CSRFSecret            []byte
	Now                   func() time.Time
}

type commandMutationsHTTPHandler struct {
	cfg        CommandMutationsHTTPConfig
	csrfSecret []byte
}

func (h *commandMutationsHTTPHandler) effectiveCaseReadPort() InvestigateCaseReadPort {
	if h == nil {
		return nil
	}
	if h.cfg.Owner != nil && h.cfg.Owner.casePort != nil {
		return h.cfg.Owner.casePort
	}
	if cp := h.cfg.IncidentSvc.effectiveCaseReadPort(); cp != nil {
		return cp
	}
	if cp := h.cfg.EscalationSvc.effectiveCaseReadPort(); cp != nil {
		return cp
	}
	return resolveCaseReadPort(nil, nil, h.cfg.Auth)
}

func cmdRequestCredentialDigest(r *http.Request) string {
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

func computeCommandCSRFTokenWithDigest(secret []byte, caller CommandCallerContext, credDigest string) string {
	mac := hmac.New(sha256.New, secret)
	parts := []string{"cmdr-command-csrf-v1", caller.ActorRef, caller.TenantRef, caller.EnvironmentRef}
	if credDigest != "" {
		parts = []string{"cmdr-command-csrf-v2", caller.ActorRef, caller.TenantRef, caller.EnvironmentRef, credDigest}
	}
	for _, part := range parts {
		_, _ = mac.Write([]byte(fmt.Sprintf("%d:%s|", len(part), part)))
	}
	return hex.EncodeToString(mac.Sum(nil))
}

// ComputeCommandCSRFToken derives a caller- and scope-bound HMAC-SHA256 CSRF token.
func ComputeCommandCSRFToken(secret []byte, caller CommandCallerContext) string {
	return computeCommandCSRFTokenWithDigest(secret, caller, "")
}

// ComputeCommandCSRFTokenForRequest derives a session-credential-bound HMAC-SHA256 CSRF token.
func ComputeCommandCSRFTokenForRequest(secret []byte, caller CommandCallerContext, r *http.Request) string {
	return computeCommandCSRFTokenWithDigest(secret, caller, cmdRequestCredentialDigest(r))
}

// VerifyCommandCSRFToken verifies a submitted CSRF token in constant time.
func VerifyCommandCSRFToken(secret []byte, caller CommandCallerContext, candidate string) bool {
	if len(secret) < 32 || len(candidate) != 64 {
		return false
	}
	expected := ComputeCommandCSRFToken(secret, caller)
	return subtle.ConstantTimeCompare([]byte(expected), []byte(candidate)) == 1
}

// VerifyCommandCSRFTokenForRequest verifies a request-bound CSRF token in constant time.
func VerifyCommandCSRFTokenForRequest(secret []byte, caller CommandCallerContext, r *http.Request, candidate string) bool {
	if len(secret) < 32 || len(candidate) != 64 {
		return false
	}
	expected := ComputeCommandCSRFTokenForRequest(secret, caller, r)
	return subtle.ConstantTimeCompare([]byte(expected), []byte(candidate)) == 1
}

// NewCommandMutationsHTTPHandler constructs the fail-closed interactive Command HTTP/HTML host.
func NewCommandMutationsHTTPHandler(cfg CommandMutationsHTTPConfig) (http.Handler, error) {
	if cfg.Sessions == nil || cfg.Store == nil || cfg.Owner == nil || cfg.Auth == nil ||
		cfg.QueueSvc == nil || cfg.AssignmentSvc == nil || cfg.OwnershipSvc == nil ||
		cfg.PrioritySvc == nil || cfg.SLASvc == nil || cfg.IncidentSvc == nil ||
		cfg.TaskSvc == nil || cfg.BulkSvc == nil || cfg.EscalationSvc == nil {
		return nil, errors.New("command interactive HTTP handler requires non-nil session resolver, store, owner, authorizer, and all durable command services")
	}
	if len(cfg.CSRFSecret) < 32 {
		return nil, errors.New("command interactive HTTP handler requires CSRF secret >= 32 bytes")
	}
	if cfg.Now == nil {
		cfg.Now = func() time.Time { return time.Now().UTC() }
	}
	return &commandMutationsHTTPHandler{
		cfg:        cfg,
		csrfSecret: append([]byte(nil), cfg.CSRFSecret...),
	}, nil
}

func setCmdSecurityHeaders(w http.ResponseWriter, contentType string) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; base-uri 'none'; form-action 'self'; frame-ancestors 'none'")
	w.Header().Set("Content-Type", contentType)
}

func writeCmdHTML(w http.ResponseWriter, status int, body string) {
	setCmdSecurityHeaders(w, "text/html; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(body)) // #nosec G705 -- every dynamic interpolation is escaped with html.EscapeString under CSP default-src 'none'
}

func writeCmdJSON(w http.ResponseWriter, status int, v any) {
	setCmdSecurityHeaders(w, "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func mapCmdErrorStatus(err error) (int, string) {
	switch {
	case errors.Is(err, ErrCommandInvalidInput):
		return http.StatusBadRequest, "invalid-input"
	case errors.Is(err, ErrCommandUnauthorized), errors.Is(err, ErrCommandPolicyRequired):
		return http.StatusForbidden, "forbidden"
	case errors.Is(err, ErrCommandNotFound):
		return http.StatusNotFound, "not-found"
	case errors.Is(err, ErrCommandConflict):
		return http.StatusConflict, "conflict"
	case errors.Is(err, ErrCommandInvariant), errors.Is(err, ErrCommandGovernBoundary), errors.Is(err, ErrCommandStaleMutation), errors.Is(err, ErrCommandPreviewRequired), errors.Is(err, ErrCommandMSSPReadOnly):
		return http.StatusUnprocessableEntity, "invariant-or-boundary-violation"
	case errors.Is(err, ErrCommandExternalUnavailable):
		return http.StatusServiceUnavailable, "external-owner-unavailable"
	default:
		return http.StatusServiceUnavailable, "unavailable"
	}
}

func writeCmdError(w http.ResponseWriter, err error) {
	st, code := mapCmdErrorStatus(err)
	writeCmdJSON(w, st, map[string]string{"error": code})
}

type cmdFormMeta struct {
	uiFlow   string
	retPath  string
	targetID string
	kind     string
}

func wantsCmdHTMLPost(r *http.Request, uiFlow string) bool {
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

func buildCmdRedirectURL(basePath string, meta cmdFormMeta, notice string) string {
	q := url.Values{}
	if isSyntacticallySafeCmdReturnPath(meta.retPath) {
		q.Set("return", strings.TrimSpace(meta.retPath))
	}
	if _, ok := commandNoticeMessages[notice]; ok {
		q.Set("notice", notice)
	}
	if enc := q.Encode(); enc != "" {
		return basePath + "?" + enc
	}
	return basePath
}

func resolveCmdPostRedirect(path string, meta cmdFormMeta, res any) (string, string) {
	targetFromMeta := func() string {
		if cmdValidStrictID(meta.targetID) {
			switch strings.ToLower(meta.kind) {
			case "task":
				return "/command/tasks/" + meta.targetID
			case "incident":
				return "/command/incidents/" + meta.targetID
			}
		}
		return ""
	}
	extractIncidentID := func(m map[string]any) string {
		if m != nil {
			if inc, ok := m["incident"].(CommandIncidentRecord); ok && cmdValidStrictID(inc.IncidentID) {
				return inc.IncidentID
			}
			if inc, ok := m["incident"].(*CommandIncidentRecord); ok && inc != nil && cmdValidStrictID(inc.IncidentID) {
				return inc.IncidentID
			}
			if id, ok := m["incident_id"].(string); ok && cmdValidStrictID(id) {
				return id
			}
		}
		if cmdValidStrictID(meta.targetID) {
			return meta.targetID
		}
		return ""
	}
	extractTaskID := func(m map[string]any) string {
		if m != nil {
			if tsk, ok := m["task"].(CommandTaskRecord); ok && cmdValidStrictID(tsk.TaskID) {
				return tsk.TaskID
			}
			if tsk, ok := m["task"].(*CommandTaskRecord); ok && tsk != nil && cmdValidStrictID(tsk.TaskID) {
				return tsk.TaskID
			}
			if id, ok := m["task_id"].(string); ok && cmdValidStrictID(id) {
				return id
			}
		}
		if cmdValidStrictID(meta.targetID) {
			return meta.targetID
		}
		return ""
	}
	resMap, _ := res.(map[string]any)
	switch {
	case path == "/command/incidents/ingest-alert":
		return "/command/incidents", "alert-ingested"
	case path == "/command/incidents/create":
		if id := extractIncidentID(resMap); id != "" {
			return "/command/incidents/" + id, "incident-created"
		}
		return "/command/incidents", "incident-created"
	case path == "/command/incidents/transition":
		if id := extractIncidentID(resMap); id != "" {
			return "/command/incidents/" + id, "incident-transitioned"
		}
		return "/command/incidents", "incident-transitioned"
	case strings.HasPrefix(path, "/command/incidents/"):
		if id := extractIncidentID(resMap); id != "" {
			return "/command/incidents/" + id, "incident-updated"
		}
		return "/command/incidents", "incident-updated"
	case path == "/command/tasks/create":
		if id := extractTaskID(resMap); id != "" {
			return "/command/tasks/" + id, "task-created"
		}
		return "/command/tasks", "task-created"
	case path == "/command/tasks/transition":
		if id := extractTaskID(resMap); id != "" {
			return "/command/tasks/" + id, "task-transitioned"
		}
		return "/command/tasks", "task-transitioned"
	case path == "/command/tasks/close":
		if id := extractTaskID(resMap); id != "" {
			return "/command/tasks/" + id, "task-closed"
		}
		return "/command/tasks", "task-closed"
	case strings.HasPrefix(path, "/command/tasks/"):
		if id := extractTaskID(resMap); id != "" {
			return "/command/tasks/" + id, "task-updated"
		}
		return "/command/tasks", "task-updated"
	case strings.HasPrefix(path, "/command/assignment/"):
		if t := targetFromMeta(); t != "" {
			return t, "assignment-updated"
		}
		return "/command/incidents", "assignment-updated"
	case strings.HasPrefix(path, "/command/ownership/"):
		if t := targetFromMeta(); t != "" {
			return t, "ownership-updated"
		}
		return "/command/incidents", "ownership-updated"
	case strings.HasPrefix(path, "/command/priority/"):
		if t := targetFromMeta(); t != "" {
			return t, "priority-updated"
		}
		return "/command/incidents", "priority-updated"
	case strings.HasPrefix(path, "/command/sla/"):
		if t := targetFromMeta(); t != "" {
			return t, "sla-updated"
		}
		return "/command/tasks", "sla-updated"
	case strings.HasPrefix(path, "/command/freshness/"):
		if t := targetFromMeta(); t != "" {
			return t, "freshness-updated"
		}
		return "/command/incidents", "freshness-updated"
	case strings.HasPrefix(path, "/command/bulk/"):
		return "/command/bulk", "bulk-updated"
	case strings.HasPrefix(path, "/command/escalations/"):
		return "/command/escalations", "escalation-updated"
	default:
		return "/command/incidents", "view-updated"
	}
}

func checkCmdSameOrigin(r *http.Request) bool {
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

func hasDegradedCmdFreshness(f *SourceFreshness) bool {
	return f != nil && (f.Health == "partial" || f.Health == "unavailable")
}

func isSyntacticallySafeCmdReturnPath(raw string) bool {
	raw = strings.TrimSpace(raw)
	return raw != "" && strings.HasPrefix(raw, "/") && !strings.HasPrefix(raw, "//") &&
		!strings.Contains(raw, "..") && !strings.ContainsAny(raw, "\r\n\x00\\?") && len(raw) <= 256
}

// authorizeReturnPath enforces server-side GET-route and owner-authority verification for ?return= and _return (F06).
func (h *commandMutationsHTTPHandler) authorizeReturnPath(ctx context.Context, caller CommandCallerContext, raw string) string {
	raw = strings.TrimSpace(raw)
	if !isSyntacticallySafeCmdReturnPath(raw) {
		return ""
	}
	hasPerm := func(perm string) bool {
		ok, err := h.cfg.Auth.HasPermission(ctx, caller.ActorRef, caller.TenantRef, caller.EnvironmentRef, perm)
		return err == nil && ok
	}
	switch {
	case raw == "/command/work-queue" || raw == "/command/tasks" || raw == "/command/bulk" || raw == "/command/escalations":
		if hasPerm(PermCommandRead) {
			return raw
		}
		return ""
	case raw == "/command/incident-detail" || raw == "/command/incidents":
		if hasPerm(PermIncidentRead) {
			return raw
		}
		return ""
	case strings.HasPrefix(raw, "/command/incidents/"):
		id := strings.TrimPrefix(raw, "/command/incidents/")
		if !strings.Contains(id, "/") && cmdValidStrictID(id) {
			if ok, err := h.cfg.Owner.CanRead(ctx, caller.ActorRef, caller.TenantRef, caller.EnvironmentRef, Incident, id); err == nil && ok {
				if _, exists := h.cfg.Store.GetIncident(caller.TenantRef, caller.EnvironmentRef, id); exists {
					return raw
				}
			}
		}
		return ""
	case strings.HasPrefix(raw, "/command/tasks/"):
		id := strings.TrimPrefix(raw, "/command/tasks/")
		if !strings.Contains(id, "/") && cmdValidStrictID(id) {
			if ok, err := h.cfg.Owner.CanRead(ctx, caller.ActorRef, caller.TenantRef, caller.EnvironmentRef, Task, id); err == nil && ok {
				if _, exists := h.cfg.Store.GetTask(caller.TenantRef, caller.EnvironmentRef, id); exists {
					return raw
				}
			}
		}
		return ""
	}
	if h.cfg.ReturnRouteAuthorizer == nil {
		return ""
	}
	if allowed, ok := h.cfg.ReturnRouteAuthorizer(ctx, caller, raw); ok && isSyntacticallySafeCmdReturnPath(allowed) {
		return strings.TrimSpace(allowed)
	}
	return ""
}

// decodeCmdRequestBody decodes application/json OR application/x-www-form-urlencoded strictly
// with DisallowUnknownFields() + trailing EOF check, extracting optional _csrf and HTML PRG context fields.
func (h *commandMutationsHTTPHandler) decodeCmdRequestBody(ctx context.Context, w http.ResponseWriter, r *http.Request, caller CommandCallerContext, ct string, dst any) (string, cmdFormMeta, bool) {
	writeDecodeErr := func(meta cmdFormMeta, code string) {
		if wantsCmdHTMLPost(r, meta.uiFlow) {
			authRet := h.authorizeReturnPath(ctx, caller, meta.retPath)
			scrubbed := cmdFormMeta{uiFlow: meta.uiFlow, retPath: authRet}
			base, _ := resolveCmdPostRedirect(r.URL.Path, scrubbed, nil)
			writeCmdHTML(w, http.StatusBadRequest, renderCommandPostErrorHTML(caller, http.StatusBadRequest, code, buildCmdRedirectURL(base, scrubbed, ""), authRet))
			return
		}
		writeCmdJSON(w, http.StatusBadRequest, map[string]string{"error": code})
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxCommandMutationBodyBytes)
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		writeDecodeErr(cmdFormMeta{}, "invalid-body")
		return "", cmdFormMeta{}, false
	}
	var csrfFromBody string
	var meta cmdFormMeta
	var jsonBytes []byte
	if ct == "application/json" {
		var probe map[string]json.RawMessage
		if err := json.Unmarshal(raw, &probe); err != nil || probe == nil {
			writeDecodeErr(meta, "invalid-json")
			return "", meta, false
		}
		if rawCSRF, has := probe["_csrf"]; has {
			if err := json.Unmarshal(rawCSRF, &csrfFromBody); err != nil {
				writeDecodeErr(meta, "invalid-csrf-field")
				return "", meta, false
			}
			delete(probe, "_csrf")
		}
		// Ensure strict trailing-token EOF check on the original JSON stream.
		decProbe := json.NewDecoder(bytes.NewReader(raw))
		var first any
		if err := decProbe.Decode(&first); err != nil {
			writeDecodeErr(meta, "invalid-json")
			return "", meta, false
		}
		var trailing any
		if err := decProbe.Decode(&trailing); err != io.EOF {
			writeDecodeErr(meta, "trailing-json")
			return "", meta, false
		}
		jsonBytes, _ = json.Marshal(probe)
	} else {
		vals, pErr := url.ParseQuery(string(raw))
		if pErr != nil {
			writeDecodeErr(meta, "invalid-form")
			return "", meta, false
		}
		if uf := strings.TrimSpace(vals.Get("_ui_flow")); uf != "" {
			if uf != "prg" {
				writeDecodeErr(meta, "invalid-ui-flow")
				return "", meta, false
			}
			meta.uiFlow = uf
		}
		if rawRet := strings.TrimSpace(vals.Get("_return")); isSyntacticallySafeCmdReturnPath(rawRet) {
			meta.retPath = rawRet
		}
		meta.kind = strings.TrimSpace(vals.Get("kind"))
		for _, idKey := range []string{"incident_id", "task_id", "target_id", "object_id", "id"} {
			if v := strings.TrimSpace(vals.Get(idKey)); v != "" {
				meta.targetID = v
				break
			}
		}
		m := make(map[string]any, len(vals))
		for k, entries := range vals {
			if len(entries) != 1 {
				writeDecodeErr(meta, "duplicate-form-field")
				return "", meta, false
			}
			if k == "_csrf" {
				csrfFromBody = entries[0]
				continue
			}
			if k == "_ui_flow" || k == "_return" {
				if len(entries[0]) > 256 || strings.ContainsAny(entries[0], "\x00\r\n") {
					writeDecodeErr(meta, "invalid-form")
					return "", meta, false
				}
				continue
			}
			v := entries[0]
			switch k {
			case "expected_rev":
				u, uErr := strconv.ParseUint(strings.TrimSpace(v), 10, 64)
				if uErr != nil {
					writeDecodeErr(meta, "invalid-expected-rev")
					return "", meta, false
				}
				m[k] = u
			case "take_ownership", "draft", "create_validation_task", "ai_proposed", "improvement_action", "pause_allowed", "applicable":
				b, bErr := strconv.ParseBool(strings.TrimSpace(v))
				if bErr != nil {
					writeDecodeErr(meta, "invalid-bool")
					return "", meta, false
				}
				m[k] = b
			case "target_seconds", "at_risk_threshold_seconds", "approaching_seconds":
				iv, iErr := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
				if iErr != nil {
					writeDecodeErr(meta, "invalid-int")
					return "", meta, false
				}
				m[k] = iv
			case "contributors", "watchers", "dimensions", "alert_ids", "shared_with":
				if strings.TrimSpace(v) == "" {
					m[k] = []string{}
				} else {
					parts := strings.Split(v, ",")
					cleaned := make([]string, 0, len(parts))
					for _, p := range parts {
						if t := strings.TrimSpace(p); t != "" {
							cleaned = append(cleaned, t)
						}
					}
					m[k] = cleaned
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
		writeDecodeErr(meta, "invalid-payload-schema")
		return "", meta, false
	}
	return csrfFromBody, meta, true
}

func handleCmdPost[T any](h *commandMutationsHTTPHandler, w http.ResponseWriter, r *http.Request, okStatus int, fn func(context.Context, CommandCallerContext, T) (any, error)) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeCmdJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method-not-allowed"})
		return
	}
	if !checkCmdSameOrigin(r) {
		if wantsCmdHTMLPost(r, "") {
			writeCmdHTML(w, http.StatusForbidden, renderCommandPostErrorHTML(CommandCallerContext{}, http.StatusForbidden, "cross-origin-forbidden", "/command/incidents", ""))
			return
		}
		writeCmdJSON(w, http.StatusForbidden, map[string]string{"error": "cross-origin-forbidden"})
		return
	}
	ctx, caller, sErr := h.cfg.Sessions.ResolveCommandCaller(r)
	if sErr != nil || ctx == nil || ctx.Err() != nil {
		writeCmdJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
		return
	}
	if _, vErr := cmdValidateCaller(caller); vErr != nil {
		writeCmdJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
		return
	}
	ct, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if ct != "application/json" && ct != "application/x-www-form-urlencoded" {
		writeCmdJSON(w, http.StatusUnsupportedMediaType, map[string]string{"error": "unsupported-media-type"})
		return
	}
	var payload T
	bodyCSRF, meta, ok := h.decodeCmdRequestBody(ctx, w, r, caller, ct, &payload)
	if !ok {
		return
	}
	meta.retPath = h.authorizeReturnPath(ctx, caller, meta.retPath)
	csrfTok := strings.TrimSpace(r.Header.Get("X-CSRF-Token"))
	if csrfTok == "" {
		csrfTok = strings.TrimSpace(bodyCSRF)
	}
	if !VerifyCommandCSRFTokenForRequest(h.csrfSecret, caller, r, csrfTok) {
		if wantsCmdHTMLPost(r, meta.uiFlow) {
			scrubbed := cmdFormMeta{uiFlow: meta.uiFlow, retPath: meta.retPath}
			base, _ := resolveCmdPostRedirect(r.URL.Path, scrubbed, nil)
			writeCmdHTML(w, http.StatusForbidden, renderCommandPostErrorHTML(caller, http.StatusForbidden, "csrf-invalid", buildCmdRedirectURL(base, scrubbed, ""), scrubbed.retPath))
			return
		}
		writeCmdJSON(w, http.StatusForbidden, map[string]string{"error": "csrf-invalid"})
		return
	}
	if IsCommandOffline(ctx) {
		if wantsCmdHTMLPost(r, meta.uiFlow) {
			base, _ := resolveCmdPostRedirect(r.URL.Path, meta, nil)
			writeCmdHTML(w, http.StatusConflict, renderCommandPostErrorHTML(caller, http.StatusConflict, "offline-read-only", buildCmdRedirectURL(base, meta, ""), meta.retPath))
			return
		}
		writeCmdJSON(w, http.StatusConflict, map[string]string{"error": "offline-read-only"})
		return
	}
	res, err := fn(ctx, caller, payload)
	if err != nil {
		if wantsCmdHTMLPost(r, meta.uiFlow) {
			st, code := mapCmdErrorStatus(err)
			errMeta := meta
			if st == http.StatusForbidden || st == http.StatusNotFound {
				errMeta = cmdFormMeta{uiFlow: meta.uiFlow, retPath: meta.retPath}
			}
			base, _ := resolveCmdPostRedirect(r.URL.Path, errMeta, nil)
			writeCmdHTML(w, st, renderCommandPostErrorHTML(caller, st, code, buildCmdRedirectURL(base, errMeta, ""), errMeta.retPath))
			return
		}
		writeCmdError(w, err)
		return
	}
	if wantsCmdHTMLPost(r, meta.uiFlow) {
		base, notice := resolveCmdPostRedirect(r.URL.Path, meta, res)
		loc := buildCmdRedirectURL(base, meta, notice)
		w.Header().Set("Location", loc)
		writeCmdHTML(w, http.StatusSeeOther, `<!doctype html><html lang="en"><head><meta charset="utf-8"><title>CMDR Command — Updated</title></head><body><main><section data-ui-redirect="true" role="status"><a href="`+html.EscapeString(loc)+`">Continue to Command Workspace</a></section></main></body></html>`)
		return
	}
	writeCmdJSON(w, okStatus, res)
}

func (h *commandMutationsHTTPHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL == nil {
		writeCmdJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid-request"})
		return
	}
	p := r.URL.Path

	// Interactive GET pages
	if p == "/command/incidents" || p == "/command/tasks" || p == "/command/bulk" || p == "/command/escalations" {
		h.handleInteractiveGet(w, r, p, "")
		return
	}
	if strings.HasPrefix(p, "/command/incidents/") {
		rest := strings.TrimPrefix(p, "/command/incidents/")
		switch rest {
		case "ingest-alert":
			h.routeIngestAlert(w, r)
			return
		case "create":
			h.routeCreateIncident(w, r)
			return
		case "transition":
			h.routeTransitionIncident(w, r)
			return
		case "link-case":
			h.routeLinkCase(w, r)
			return
		case "link-govern-result":
			h.routeLinkGovernResult(w, r)
			return
		case "action-request":
			h.routeIncidentActionRequest(w, r)
			return
		case "reconcile-outbox":
			h.routeReconcileOutbox(w, r)
			return
		default:
			if !strings.Contains(rest, "/") {
				h.handleInteractiveGet(w, r, "/command/incidents/{id}", rest)
				return
			}
		}
	}
	if strings.HasPrefix(p, "/command/tasks/") {
		rest := strings.TrimPrefix(p, "/command/tasks/")
		switch rest {
		case "create":
			h.routeCreateTask(w, r)
			return
		case "dependency":
			h.routeAddTaskDependency(w, r)
			return
		case "transition":
			h.routeTransitionTask(w, r)
			return
		case "close":
			h.routeCloseTask(w, r)
			return
		case "invalidate-relation":
			h.routeInvalidateRelation(w, r)
			return
		default:
			if !strings.Contains(rest, "/") {
				h.handleInteractiveGet(w, r, "/command/tasks/{id}", rest)
				return
			}
		}
	}

	switch p {
	// CAP-CMD-102 Assignment
	case "/command/assignment/propose":
		h.routeAssignmentPropose(w, r)
	case "/command/assignment/assign":
		h.routeAssignmentAssign(w, r)
	case "/command/assignment/accept":
		h.routeAssignmentAccept(w, r)
	case "/command/assignment/decline":
		h.routeAssignmentDecline(w, r)
	case "/command/assignment/release":
		h.routeAssignmentRelease(w, r)
	// CAP-CMD-103 Ownership
	case "/command/ownership/operational":
		h.routeOwnershipOperational(w, r)
	case "/command/ownership/canonical":
		h.routeOwnershipCanonical(w, r)
	// CAP-CMD-104 Priority / Severity
	case "/command/priority/update":
		h.routePriorityUpdate(w, r)
	case "/command/priority/divergence":
		h.routePriorityDivergence(w, r)
	case "/command/priority/suggest":
		h.routePrioritySuggest(w, r)
	case "/command/priority/contest":
		h.routePriorityContest(w, r)
	// CAP-CMD-105 SLA
	case "/command/sla/register-policy":
		h.routeSLARegisterPolicy(w, r)
	case "/command/sla/attach":
		h.routeSLAAttach(w, r)
	case "/command/sla/pause":
		h.routeSLAPause(w, r)
	case "/command/sla/resume":
		h.routeSLAResume(w, r)
	case "/command/sla/breach-followup":
		h.routeSLABreachFollowUp(w, r)
	// CAP-CMD-108 Bulk Operations
	case "/command/bulk/preview":
		h.routeBulkPreview(w, r)
	case "/command/bulk/execute":
		h.routeBulkExecute(w, r)
	case "/command/bulk/retry-preview":
		h.routeBulkRetryPreview(w, r)
	case "/command/bulk/recover":
		h.routeBulkRecover(w, r)
	case "/command/bulk/export-prep":
		h.routeBulkExportPrep(w, r)
	// CAP-CMD-109 Freshness & Staleness
	case "/command/freshness/acknowledge":
		h.routeFreshnessAcknowledge(w, r)
	case "/command/freshness/update":
		h.routeFreshnessUpdate(w, r)
	// CAP-CMD-110 Escalations
	case "/command/escalations/create":
		h.routeEscalationCreate(w, r)
	case "/command/escalations/send":
		h.routeEscalationSend(w, r)
	case "/command/escalations/accept":
		h.routeEscalationAccept(w, r)
	case "/command/escalations/decline-return":
		h.routeEscalationDeclineReturn(w, r)
	case "/command/escalations/handoff-investigate":
		h.routeEscalationHandoffInvestigate(w, r)
	case "/command/escalations/action-request":
		h.routeEscalationActionRequest(w, r)
	// CAP-CMD-101 Saved Views
	case "/command/views/save":
		h.routeSaveView(w, r)
	case "/command/views/revoke":
		h.routeRevokeView(w, r)
	default:
		writeCmdJSON(w, http.StatusNotFound, map[string]string{"error": "not-found"})
	}
}

// -------------------------------------------------------------------------
// Interactive GET Surfaces (HTML + JSON, Server-Authorized, Anti-Oracle)
// -------------------------------------------------------------------------

func (h *commandMutationsHTTPHandler) handleInteractiveGet(w http.ResponseWriter, r *http.Request, routeKind, objectID string) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		writeCmdJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method-not-allowed"})
		return
	}
	if r.Body != nil && r.Body != http.NoBody || len(r.TransferEncoding) != 0 || len(r.URL.RawQuery) > 2048 {
		writeCmdJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid-request"})
		return
	}
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		writeCmdJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid-query"})
		return
	}
	for k, vals := range q {
		if (k != "return" && k != "notice") || len(vals) != 1 || len(vals[0]) > 256 || strings.ContainsAny(vals[0], "\x00\r\n") {
			writeCmdJSON(w, http.StatusBadRequest, map[string]string{"error": "unsupported-query-param"})
			return
		}
	}
	noticeCode := strings.TrimSpace(q.Get("notice"))
	if noticeCode != "" {
		if _, ok := commandNoticeMessages[noticeCode]; !ok {
			writeCmdJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid-notice"})
			return
		}
	}
	if objectID != "" && !cmdValidStrictID(objectID) {
		writeCmdJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid-object-id"})
		return
	}
	ctx, caller, sErr := h.cfg.Sessions.ResolveCommandCaller(r)
	if sErr != nil || ctx == nil || ctx.Err() != nil {
		writeCmdJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
		return
	}
	if _, vErr := cmdValidateCaller(caller); vErr != nil {
		writeCmdJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
		return
	}
	wantsJSON := strings.Contains(strings.ToLower(r.Header.Get("Accept")), "application/json") &&
		!strings.Contains(strings.ToLower(r.Header.Get("Accept")), "text/html")
	if scAuth, ok := h.cfg.Auth.(interface {
		AuthorizeScope(context.Context, string, string, string) (bool, error)
	}); ok {
		if scopeOK, err := scAuth.AuthorizeScope(ctx, caller.ActorRef, caller.TenantRef, caller.EnvironmentRef); err != nil || !scopeOK {
			if objectID != "" {
				writeCmdJSON(w, http.StatusNotFound, map[string]string{"error": "not-found"})
				return
			}
			h.writePermissionDenied(w, wantsJSON, caller, "Command Workspace")
			return
		}
	}
	csrfTok := ComputeCommandCSRFTokenForRequest(h.csrfSecret, caller, r)
	retPath := h.authorizeReturnPath(ctx, caller, q.Get("return"))
	offline := IsCommandOffline(ctx)
	now := h.cfg.Now().UTC()

	hasPerm := func(perm string) bool {
		ok, err := h.cfg.Auth.HasPermission(ctx, caller.ActorRef, caller.TenantRef, caller.EnvironmentRef, perm)
		return err == nil && ok
	}

	switch routeKind {
	case "/command/incidents":
		if !hasPerm(PermIncidentRead) {
			h.writePermissionDenied(w, wantsJSON, caller, "Command Incidents")
			return
		}
		rawIncs := h.cfg.Store.ListIncidents(caller.TenantRef, caller.EnvironmentRef)
		visible := make([]CommandIncidentRecord, 0, len(rawIncs))
		hasPartial := false
		hasStale := false
		for _, inc := range rawIncs {
			if ok, err := h.cfg.Owner.CanRead(ctx, caller.ActorRef, caller.TenantRef, caller.EnvironmentRef, Incident, inc.IncidentID); err != nil || !ok {
				continue
			}
			masked, mErr := maskIncidentRecordLiveWithCasePort(ctx, h.cfg.Auth, h.cfg.Store, h.effectiveCaseReadPort(), caller, inc)
			if mErr != nil {
				continue
			}
			if hasDegradedCmdFreshness(masked.SourceFreshness) {
				hasPartial = true
			}
			if _, fErr := checkFreshnessForMutation(masked.SourceFreshness, now); fErr != nil {
				hasStale = true
			}
			visible = append(visible, masked)
		}
		effState := resolveCmdPageUIState(offline, len(visible), hasPartial, hasStale)
		if wantsJSON {
			writeCmdJSON(w, http.StatusOK, map[string]any{"incidents": visible, "ui_state": effState, "csrf_token": csrfTok})
			return
		}
		writeCmdHTML(w, http.StatusOK, renderCommandIncidentsListHTML(caller, visible, effState, hasPerm(PermIncidentManage), csrfTok, retPath, noticeCode))

	case "/command/incidents/{id}":
		if ok, err := h.cfg.Owner.CanRead(ctx, caller.ActorRef, caller.TenantRef, caller.EnvironmentRef, Incident, objectID); err != nil || !ok {
			writeCmdJSON(w, http.StatusNotFound, map[string]string{"error": "not-found"})
			return
		}
		inc, exists := h.cfg.Store.GetIncident(caller.TenantRef, caller.EnvironmentRef, objectID)
		if !exists {
			writeCmdJSON(w, http.StatusNotFound, map[string]string{"error": "not-found"})
			return
		}
		masked, mErr := maskIncidentRecordLiveWithCasePort(ctx, h.cfg.Auth, h.cfg.Store, h.effectiveCaseReadPort(), caller, inc)
		if mErr != nil {
			writeCmdJSON(w, http.StatusNotFound, map[string]string{"error": "not-found"})
			return
		}
		_, fErr := checkFreshnessForMutation(masked.SourceFreshness, now)
		effState := resolveCmdPageUIState(offline, 1, hasDegradedCmdFreshness(masked.SourceFreshness), fErr != nil)
		if wantsJSON {
			writeCmdJSON(w, http.StatusOK, map[string]any{"incident": masked, "ui_state": effState, "csrf_token": csrfTok})
			return
		}
		writeCmdHTML(w, http.StatusOK, renderCommandIncidentDetailInteractiveHTML(caller, masked, effState, hasPerm(PermIncidentManage), hasPerm(PermCommandCoordinate), csrfTok, retPath, noticeCode))

	case "/command/tasks":
		if !hasPerm(PermCommandRead) {
			h.writePermissionDenied(w, wantsJSON, caller, "Command Tasks")
			return
		}
		rawTasks := h.cfg.Store.ListTasks(caller.TenantRef, caller.EnvironmentRef)
		visible := make([]CommandTaskRecord, 0, len(rawTasks))
		hasPartial := false
		hasStale := false
		for _, tsk := range rawTasks {
			if ok, err := h.cfg.Owner.CanRead(ctx, caller.ActorRef, caller.TenantRef, caller.EnvironmentRef, Task, tsk.TaskID); err != nil || !ok {
				continue
			}
			masked, mErr := maskTaskRecordLive(ctx, h.cfg.Auth, h.cfg.Store, caller, tsk)
			if mErr != nil {
				continue
			}
			if hasDegradedCmdFreshness(masked.SourceFreshness) {
				hasPartial = true
			}
			if _, fErr := checkFreshnessForMutation(masked.SourceFreshness, now); fErr != nil {
				hasStale = true
			}
			visible = append(visible, masked)
		}
		effState := resolveCmdPageUIState(offline, len(visible), hasPartial, hasStale)
		if wantsJSON {
			writeCmdJSON(w, http.StatusOK, map[string]any{"tasks": visible, "ui_state": effState, "csrf_token": csrfTok})
			return
		}
		writeCmdHTML(w, http.StatusOK, renderCommandTasksListHTML(caller, visible, effState, hasPerm(PermTaskManage), csrfTok, retPath, noticeCode))

	case "/command/tasks/{id}":
		if ok, err := h.cfg.Owner.CanRead(ctx, caller.ActorRef, caller.TenantRef, caller.EnvironmentRef, Task, objectID); err != nil || !ok {
			writeCmdJSON(w, http.StatusNotFound, map[string]string{"error": "not-found"})
			return
		}
		tsk, exists := h.cfg.Store.GetTask(caller.TenantRef, caller.EnvironmentRef, objectID)
		if !exists {
			writeCmdJSON(w, http.StatusNotFound, map[string]string{"error": "not-found"})
			return
		}
		masked, mErr := maskTaskRecordLive(ctx, h.cfg.Auth, h.cfg.Store, caller, tsk)
		if mErr != nil {
			writeCmdJSON(w, http.StatusNotFound, map[string]string{"error": "not-found"})
			return
		}
		_, fErr := checkFreshnessForMutation(masked.SourceFreshness, now)
		effState := resolveCmdPageUIState(offline, 1, hasDegradedCmdFreshness(masked.SourceFreshness), fErr != nil)
		if wantsJSON {
			writeCmdJSON(w, http.StatusOK, map[string]any{"task": masked, "ui_state": effState, "csrf_token": csrfTok})
			return
		}
		writeCmdHTML(w, http.StatusOK, renderCommandTaskDetailInteractiveHTML(caller, masked, effState, hasPerm(PermTaskManage), hasPerm(PermCommandCoordinate), csrfTok, retPath, noticeCode))

	case "/command/bulk":
		if !hasPerm(PermCommandRead) {
			h.writePermissionDenied(w, wantsJSON, caller, "Command Bulk Operations")
			return
		}
		rawJobs := h.cfg.Store.ListBulkJobs(caller.TenantRef, caller.EnvironmentRef)
		jobs := make([]BulkJobRecord, 0, len(rawJobs))
		for _, job := range rawJobs {
			visResults := make([]BulkItemResult, 0, len(job.Results))
			for _, item := range job.Results {
				if ok, err := h.cfg.Owner.CanRead(ctx, caller.ActorRef, caller.TenantRef, caller.EnvironmentRef, item.Kind, item.ID); err == nil && ok {
					visResults = append(visResults, item)
				}
			}
			if len(job.Results) > 0 && len(visResults) == 0 {
				continue
			}
			if len(job.Results) == 0 && job.ActorRef != caller.ActorRef {
				continue
			}
			cp := job
			cp.Results = visResults
			cp.AuditTrail = nil
			if len(visResults) < len(job.Results) {
				cp.Rationale = ""
			}
			jobs = append(jobs, cp)
		}
		effState := resolveCmdPageUIState(offline, len(jobs), false, false)
		if wantsJSON {
			writeCmdJSON(w, http.StatusOK, map[string]any{"bulk_jobs": jobs, "ui_state": effState, "csrf_token": csrfTok})
			return
		}
		writeCmdHTML(w, http.StatusOK, renderCommandBulkHTML(caller, jobs, effState, hasPerm(PermCommandCoordinate), csrfTok, retPath, noticeCode))

	case "/command/escalations":
		if !hasPerm(PermCommandRead) {
			h.writePermissionDenied(w, wantsJSON, caller, "Command Escalations")
			return
		}
		rawEscs := h.cfg.Store.ListEscalations(caller.TenantRef, caller.EnvironmentRef)
		visible := make([]EscalationRecord, 0, len(rawEscs))
		casePort := h.effectiveCaseReadPort()
		for _, esc := range rawEscs {
			if ok, err := h.cfg.Owner.CanRead(ctx, caller.ActorRef, caller.TenantRef, caller.EnvironmentRef, esc.TargetKind, esc.TargetID); err != nil || !ok {
				continue
			}
			cp, mErr := maskEscalationRecordLive(ctx, h.cfg.Auth, casePort, caller, esc)
			if mErr != nil {
				continue
			}
			visible = append(visible, cp)
		}
		effState := resolveCmdPageUIState(offline, len(visible), false, false)
		if wantsJSON {
			writeCmdJSON(w, http.StatusOK, map[string]any{"escalations": visible, "ui_state": effState, "csrf_token": csrfTok})
			return
		}
		writeCmdHTML(w, http.StatusOK, renderCommandEscalationsHTML(caller, visible, effState, hasPerm(PermCommandCoordinate), csrfTok, retPath, noticeCode))
	}
}

func resolveCmdPageUIState(offline bool, visibleCount int, partial, stale bool) string {
	if offline {
		return "offline"
	}
	if partial && stale {
		return "partial-stale"
	}
	if partial {
		return "partial"
	}
	if stale {
		return "stale"
	}
	if visibleCount == 0 {
		return "empty"
	}
	return ""
}

func (h *commandMutationsHTTPHandler) writePermissionDenied(w http.ResponseWriter, wantsJSON bool, caller CommandCallerContext, surface string) {
	if wantsJSON {
		writeCmdJSON(w, http.StatusForbidden, map[string]string{"error": "permission-denied"})
		return
	}
	writeCmdHTML(w, http.StatusForbidden, renderCommandPermissionDeniedHTML(caller, surface))
}

// -------------------------------------------------------------------------
// CAP-CMD-102 Assignment Routes
// -------------------------------------------------------------------------

func (h *commandMutationsHTTPHandler) routeAssignmentPropose(w http.ResponseWriter, r *http.Request) {
	type reqT struct {
		Kind             Kind       `json:"kind"`
		TargetID         string     `json:"target_id"`
		ExpectedRevision uint64     `json:"expected_rev"`
		ProposedOwner    string     `json:"proposed_owner"`
		ProposedTeam     string     `json:"proposed_team,omitempty"`
		ExpiresAt        *time.Time `json:"expires_at,omitempty"`
		Rationale        string     `json:"rationale"`
		AIProposed       bool       `json:"ai_proposed,omitempty"`
		AgentRef         string     `json:"agent_ref,omitempty"`
		AgentVersion     string     `json:"agent_version,omitempty"`
	}
	handleCmdPost(h, w, r, http.StatusCreated, func(ctx context.Context, caller CommandCallerContext, in reqT) (any, error) {
		p, err := h.cfg.AssignmentSvc.ProposeAssignment(ctx, caller, ProposeAssignmentRequest{
			Kind: in.Kind, TargetID: in.TargetID, ExpectedRevision: in.ExpectedRevision,
			ProposedOwner: in.ProposedOwner, ProposedTeam: in.ProposedTeam, ExpiresAt: in.ExpiresAt,
			Rationale: in.Rationale, AIProposed: in.AIProposed, AgentRef: in.AgentRef, AgentVersion: in.AgentVersion,
		})
		return map[string]any{"proposal": p}, err
	})
}

func (h *commandMutationsHTTPHandler) routeAssignmentAssign(w http.ResponseWriter, r *http.Request) {
	type reqT struct {
		Kind             Kind   `json:"kind"`
		TargetID         string `json:"target_id"`
		ExpectedRevision uint64 `json:"expected_rev"`
		NewOwner         string `json:"new_owner"`
		NewTeam          string `json:"new_team,omitempty"`
		ProposalID       string `json:"proposal_id,omitempty"`
		Rationale        string `json:"rationale"`
	}
	handleCmdPost(h, w, r, http.StatusOK, func(ctx context.Context, caller CommandCallerContext, in reqT) (any, error) {
		rev, err := h.cfg.AssignmentSvc.Assign(ctx, caller, AssignRequest{
			Kind: in.Kind, TargetID: in.TargetID, ExpectedRevision: in.ExpectedRevision,
			NewOwner: in.NewOwner, NewTeam: in.NewTeam, ProposalID: in.ProposalID, Rationale: in.Rationale,
		})
		return map[string]any{"revision": rev}, err
	})
}

func (h *commandMutationsHTTPHandler) routeAssignmentAccept(w http.ResponseWriter, r *http.Request) {
	type reqT struct {
		Kind             Kind   `json:"kind"`
		TargetID         string `json:"target_id"`
		ExpectedRevision uint64 `json:"expected_rev"`
		ProposalID       string `json:"proposal_id"`
		Rationale        string `json:"rationale"`
	}
	handleCmdPost(h, w, r, http.StatusOK, func(ctx context.Context, caller CommandCallerContext, in reqT) (any, error) {
		rev, err := h.cfg.AssignmentSvc.AcceptAssignment(ctx, caller, in.Kind, in.TargetID, in.ExpectedRevision, in.ProposalID, in.Rationale)
		return map[string]any{"revision": rev}, err
	})
}

func (h *commandMutationsHTTPHandler) routeAssignmentDecline(w http.ResponseWriter, r *http.Request) {
	type reqT struct {
		Kind             Kind   `json:"kind"`
		TargetID         string `json:"target_id"`
		ExpectedRevision uint64 `json:"expected_rev"`
		ProposalID       string `json:"proposal_id"`
		Rationale        string `json:"rationale"`
	}
	handleCmdPost(h, w, r, http.StatusOK, func(ctx context.Context, caller CommandCallerContext, in reqT) (any, error) {
		err := h.cfg.AssignmentSvc.DeclineAssignmentProposal(ctx, caller, in.Kind, in.TargetID, in.ExpectedRevision, in.ProposalID, in.Rationale)
		return map[string]any{"declined": true}, err
	})
}

func (h *commandMutationsHTTPHandler) routeAssignmentRelease(w http.ResponseWriter, r *http.Request) {
	type reqT struct {
		Kind             Kind   `json:"kind"`
		TargetID         string `json:"target_id"`
		ExpectedRevision uint64 `json:"expected_rev"`
		Rationale        string `json:"rationale"`
	}
	handleCmdPost(h, w, r, http.StatusOK, func(ctx context.Context, caller CommandCallerContext, in reqT) (any, error) {
		rev, err := h.cfg.AssignmentSvc.ReleaseAssignment(ctx, caller, in.Kind, in.TargetID, in.ExpectedRevision, in.Rationale)
		return map[string]any{"revision": rev}, err
	})
}

// -------------------------------------------------------------------------
// CAP-CMD-103 Ownership Routes
// -------------------------------------------------------------------------

func (h *commandMutationsHTTPHandler) routeOwnershipOperational(w http.ResponseWriter, r *http.Request) {
	type reqT struct {
		Kind             Kind     `json:"kind"`
		ObjectID         string   `json:"object_id"`
		ExpectedRevision uint64   `json:"expected_rev"`
		OperationalOwner string   `json:"operational_owner,omitempty"`
		TeamRef          string   `json:"team_ref,omitempty"`
		Contributors     []string `json:"contributors,omitempty"`
		Watchers         []string `json:"watchers,omitempty"`
		Provenance       string   `json:"provenance"`
		Rationale        string   `json:"rationale"`
	}
	handleCmdPost(h, w, r, http.StatusOK, func(ctx context.Context, caller CommandCallerContext, in reqT) (any, error) {
		rev, err := h.cfg.OwnershipSvc.UpdateOperationalOwnership(ctx, caller, UpdateOperationalOwnershipRequest{
			Kind: in.Kind, ObjectID: in.ObjectID, ExpectedRevision: in.ExpectedRevision,
			OperationalOwner: in.OperationalOwner, TeamRef: in.TeamRef,
			Contributors: in.Contributors, Watchers: in.Watchers, Provenance: in.Provenance, Rationale: in.Rationale,
		})
		return map[string]any{"revision": rev}, err
	})
}

func (h *commandMutationsHTTPHandler) routeOwnershipCanonical(w http.ResponseWriter, r *http.Request) {
	type reqT struct {
		Kind              Kind   `json:"kind"`
		ObjectID          string `json:"object_id"`
		ProductOwner      string `json:"product_owner,omitempty"`
		RegisterSource    string `json:"register_source"`
		RegisterVersion   string `json:"register_version"`
		IdentityStatus    string `json:"identity_status"`
		GovernApproverRef string `json:"govern_approver_ref,omitempty"`
	}
	handleCmdPost(h, w, r, http.StatusOK, func(ctx context.Context, caller CommandCallerContext, in reqT) (any, error) {
		rec, err := h.cfg.OwnershipSvc.RegisterCanonicalOwnership(ctx, caller, RegisterCanonicalOwnershipRequest{
			Kind: in.Kind, ObjectID: in.ObjectID, ProductOwner: in.ProductOwner,
			RegisterSource: in.RegisterSource, RegisterVersion: in.RegisterVersion,
			IdentityStatus: in.IdentityStatus, GovernApproverRef: in.GovernApproverRef,
		})
		return map[string]any{"canonical_ownership": rec}, err
	})
}

// -------------------------------------------------------------------------
// CAP-CMD-104 Priority / Severity Routes
// -------------------------------------------------------------------------

func (h *commandMutationsHTTPHandler) routePriorityUpdate(w http.ResponseWriter, r *http.Request) {
	type reqT struct {
		Kind                Kind   `json:"kind"`
		ObjectID            string `json:"object_id"`
		ExpectedRevision    uint64 `json:"expected_rev"`
		Priority            string `json:"priority,omitempty"`
		Urgency             string `json:"urgency,omitempty"`
		Impact              string `json:"impact,omitempty"`
		AttemptedSeverity   string `json:"attempted_severity,omitempty"`
		AttemptedConfidence string `json:"attempted_confidence,omitempty"`
		AttemptedSLARisk    string `json:"attempted_sla_risk,omitempty"`
		Rationale           string `json:"rationale"`
	}
	handleCmdPost(h, w, r, http.StatusOK, func(ctx context.Context, caller CommandCallerContext, in reqT) (any, error) {
		factors, rev, err := h.cfg.PrioritySvc.UpdateCommandFactorsWithRevision(ctx, caller, UpdateCommandFactorsRequest{
			Kind: in.Kind, ObjectID: in.ObjectID, ExpectedRevision: in.ExpectedRevision,
			Priority: in.Priority, Urgency: in.Urgency, Impact: in.Impact,
			AttemptedSeverity: in.AttemptedSeverity, AttemptedConfidence: in.AttemptedConfidence,
			AttemptedSLARisk: in.AttemptedSLARisk, Rationale: in.Rationale,
		})
		return map[string]any{"factors": factors, "revision": rev}, err
	})
}

func (h *commandMutationsHTTPHandler) routePriorityDivergence(w http.ResponseWriter, r *http.Request) {
	type reqT struct {
		IncidentID       string   `json:"incident_id"`
		ExpectedRevision uint64   `json:"expected_rev"`
		Dimensions       []string `json:"dimensions"`
		Explanation      string   `json:"explanation"`
	}
	handleCmdPost(h, w, r, http.StatusOK, func(ctx context.Context, caller CommandCallerContext, in reqT) (any, error) {
		note, err := h.cfg.PrioritySvc.RecordDivergenceExplanation(ctx, caller, in.IncidentID, in.ExpectedRevision, in.Dimensions, in.Explanation)
		return map[string]any{"note": note}, err
	})
}

func (h *commandMutationsHTTPHandler) routePrioritySuggest(w http.ResponseWriter, r *http.Request) {
	type reqT struct {
		IncidentID       string `json:"incident_id"`
		ExpectedRevision uint64 `json:"expected_rev"`
		Dimension        string `json:"dimension"`
		Value            string `json:"value"`
		Rationale        string `json:"rationale"`
		AIProposed       bool   `json:"ai_proposed,omitempty"`
	}
	handleCmdPost(h, w, r, http.StatusCreated, func(ctx context.Context, caller CommandCallerContext, in reqT) (any, error) {
		sug, err := h.cfg.PrioritySvc.SubmitFactorSuggestion(ctx, caller, in.IncidentID, in.ExpectedRevision, in.Dimension, in.Value, in.Rationale, in.AIProposed)
		return map[string]any{"suggestion": sug}, err
	})
}

func (h *commandMutationsHTTPHandler) routePriorityContest(w http.ResponseWriter, r *http.Request) {
	type reqT struct {
		IncidentID       string `json:"incident_id"`
		ExpectedRevision uint64 `json:"expected_rev"`
		Dimension        string `json:"dimension"`
		TargetSource     string `json:"target_source"`
		Rationale        string `json:"rationale"`
	}
	handleCmdPost(h, w, r, http.StatusOK, func(ctx context.Context, caller CommandCallerContext, in reqT) (any, error) {
		c, err := h.cfg.PrioritySvc.ContestSourceFactor(ctx, caller, in.IncidentID, in.ExpectedRevision, in.Dimension, in.TargetSource, in.Rationale)
		return map[string]any{"contest": c}, err
	})
}

// -------------------------------------------------------------------------
// CAP-CMD-105 SLA Routes
// -------------------------------------------------------------------------

func (h *commandMutationsHTTPHandler) routeSLARegisterPolicy(w http.ResponseWriter, r *http.Request) {
	type reqT struct {
		PolicyID               string      `json:"policy_id"`
		Version                string      `json:"version"`
		PolicySource           string      `json:"policy_source"`
		CalendarSource         string      `json:"calendar_source"`
		Timezone               string      `json:"timezone"`
		Calendar               SLACalendar `json:"calendar,omitempty"`
		TargetSeconds          int64       `json:"target_seconds"`
		AtRiskThresholdSeconds int64       `json:"at_risk_threshold_seconds"`
		ApproachingSeconds     int64       `json:"approaching_seconds"`
		PauseAllowed           bool        `json:"pause_allowed"`
		Applicable             bool        `json:"applicable"`
	}
	handleCmdPost(h, w, r, http.StatusCreated, func(ctx context.Context, caller CommandCallerContext, in reqT) (any, error) {
		pol, err := h.cfg.SLASvc.RegisterPolicy(ctx, caller, SLAPolicyRecord{
			PolicyID:               in.PolicyID,
			TenantRef:              caller.TenantRef,
			EnvironmentRef:         caller.EnvironmentRef,
			DeploymentMode:         caller.DeploymentMode,
			Version:                in.Version,
			PolicySource:           in.PolicySource,
			CalendarSource:         in.CalendarSource,
			Timezone:               in.Timezone,
			Calendar:               in.Calendar,
			TargetSeconds:          in.TargetSeconds,
			AtRiskThresholdSeconds: in.AtRiskThresholdSeconds,
			ApproachingSeconds:     in.ApproachingSeconds,
			PauseAllowed:           in.PauseAllowed,
			Applicable:             in.Applicable,
		})
		return map[string]any{"policy": pol}, err
	})
}

func (h *commandMutationsHTTPHandler) routeSLAAttach(w http.ResponseWriter, r *http.Request) {
	type reqT struct {
		Kind             Kind   `json:"kind"`
		TargetID         string `json:"target_id"`
		ExpectedRevision uint64 `json:"expected_rev"`
		PolicyID         string `json:"policy_id"`
		PolicyVersion    string `json:"policy_version,omitempty"`
		Rationale        string `json:"rationale"`
	}
	handleCmdPost(h, w, r, http.StatusOK, func(ctx context.Context, caller CommandCallerContext, in reqT) (any, error) {
		err := h.cfg.SLASvc.AttachPolicyVersion(ctx, caller, in.Kind, in.TargetID, in.ExpectedRevision, in.PolicyID, in.PolicyVersion, in.Rationale)
		return map[string]any{"attached": true}, err
	})
}

func (h *commandMutationsHTTPHandler) routeSLAPause(w http.ResponseWriter, r *http.Request) {
	type reqT struct {
		Kind             Kind   `json:"kind"`
		TargetID         string `json:"target_id"`
		ExpectedRevision uint64 `json:"expected_rev"`
		Timezone         string `json:"timezone"`
		Reason           string `json:"reason"`
	}
	handleCmdPost(h, w, r, http.StatusOK, func(ctx context.Context, caller CommandCallerContext, in reqT) (any, error) {
		sla, err := h.cfg.SLASvc.PauseSLAWithRevision(ctx, caller, in.Kind, in.TargetID, in.ExpectedRevision, in.Timezone, in.Reason)
		return map[string]any{"sla": sla}, err
	})
}

func (h *commandMutationsHTTPHandler) routeSLAResume(w http.ResponseWriter, r *http.Request) {
	type reqT struct {
		Kind             Kind   `json:"kind"`
		TargetID         string `json:"target_id"`
		ExpectedRevision uint64 `json:"expected_rev"`
		Reason           string `json:"reason"`
	}
	handleCmdPost(h, w, r, http.StatusOK, func(ctx context.Context, caller CommandCallerContext, in reqT) (any, error) {
		sla, err := h.cfg.SLASvc.ResumeSLAWithRevision(ctx, caller, in.Kind, in.TargetID, in.ExpectedRevision, in.Reason)
		return map[string]any{"sla": sla}, err
	})
}

func (h *commandMutationsHTTPHandler) routeSLABreachFollowUp(w http.ResponseWriter, r *http.Request) {
	type reqT struct {
		Kind             Kind   `json:"kind"`
		TargetID         string `json:"target_id"`
		ExpectedRevision uint64 `json:"expected_rev"`
		RecipientRef     string `json:"recipient_ref"`
		Rationale        string `json:"rationale"`
	}
	handleCmdPost(h, w, r, http.StatusOK, func(ctx context.Context, caller CommandCallerContext, in reqT) (any, error) {
		res, err := h.cfg.SLASvc.CreateBreachFollowUp(ctx, caller, in.Kind, in.TargetID, in.ExpectedRevision, in.RecipientRef, in.Rationale)
		return map[string]any{"followup": res}, err
	})
}

// -------------------------------------------------------------------------
// CAP-CMD-106 Incident Routes
// -------------------------------------------------------------------------

func (h *commandMutationsHTTPHandler) routeIngestAlert(w http.ResponseWriter, r *http.Request) {
	type reqT struct {
		AlertID       string    `json:"alert_id,omitempty"`
		Kind          string    `json:"kind"`
		DedupKey      string    `json:"dedup_key"`
		Severity      string    `json:"severity"`
		Confidence    string    `json:"confidence,omitempty"`
		Status        string    `json:"status"`
		Disposition   string    `json:"disposition,omitempty"`
		SourceRef     string    `json:"source_ref"`
		SourceVersion string    `json:"source_version"`
		ObservedAt    time.Time `json:"observed_at"`
	}
	handleCmdPost(h, w, r, http.StatusCreated, func(ctx context.Context, caller CommandCallerContext, in reqT) (any, error) {
		rec, err := h.cfg.IncidentSvc.IngestAlertOrSignal(ctx, caller, IngestAlertRequest{
			AlertID: in.AlertID, Kind: in.Kind, DedupKey: in.DedupKey, Severity: in.Severity,
			Confidence: in.Confidence, Status: in.Status, Disposition: in.Disposition,
			SourceRef: in.SourceRef, SourceVersion: in.SourceVersion, ObservedAt: in.ObservedAt,
		})
		return map[string]any{"alert": rec}, err
	})
}

func (h *commandMutationsHTTPHandler) routeCreateIncident(w http.ResponseWriter, r *http.Request) {
	type reqT struct {
		IncidentID      string           `json:"incident_id,omitempty"`
		DedupKey        string           `json:"dedup_key,omitempty"`
		Title           string           `json:"title"`
		BusinessImpact  string           `json:"business_impact,omitempty"`
		NextAction      string           `json:"next_action,omitempty"`
		NextActionDueAt string           `json:"next_action_due_at,omitempty"`
		Priority        string           `json:"priority,omitempty"`
		Urgency         string           `json:"urgency,omitempty"`
		Impact          string           `json:"impact,omitempty"`
		AlertIDs        []string         `json:"alert_ids,omitempty"`
		SourceRef       string           `json:"source_ref,omitempty"`
		SourceVersion   string           `json:"source_version,omitempty"`
		SourceFreshness *SourceFreshness `json:"source_freshness,omitempty"`
		Rationale       string           `json:"rationale,omitempty"`
	}
	handleCmdPost(h, w, r, http.StatusCreated, func(ctx context.Context, caller CommandCallerContext, in reqT) (any, error) {
		return h.cfg.IncidentSvc.CreateOrDeduplicateIncident(ctx, caller, CreateIncidentRequest{
			IncidentID: in.IncidentID, DedupKey: in.DedupKey, Title: in.Title,
			BusinessImpact: in.BusinessImpact, NextAction: in.NextAction, NextActionDueAt: in.NextActionDueAt,
			Priority: in.Priority, Urgency: in.Urgency, Impact: in.Impact, AlertIDs: in.AlertIDs,
			SourceRef: in.SourceRef, SourceVersion: in.SourceVersion, SourceFreshness: in.SourceFreshness,
			Rationale: in.Rationale,
		})
	})
}

func (h *commandMutationsHTTPHandler) routeTransitionIncident(w http.ResponseWriter, r *http.Request) {
	type reqT struct {
		IncidentID       string        `json:"incident_id"`
		ExpectedRevision uint64        `json:"expected_rev"`
		TargetState      IncidentState `json:"target_state"`
		DuplicateOfID    string        `json:"duplicate_of_id,omitempty"`
		NextAction       string        `json:"next_action,omitempty"`
		NextActionDueAt  string        `json:"next_action_due_at,omitempty"`
		Rationale        string        `json:"rationale"`
	}
	handleCmdPost(h, w, r, http.StatusOK, func(ctx context.Context, caller CommandCallerContext, in reqT) (any, error) {
		inc, err := h.cfg.IncidentSvc.TransitionIncident(ctx, caller, TransitionIncidentRequest{
			IncidentID: in.IncidentID, ExpectedRevision: in.ExpectedRevision, TargetState: in.TargetState,
			DuplicateOfID: in.DuplicateOfID, NextAction: in.NextAction, NextActionDueAt: in.NextActionDueAt,
			Rationale: in.Rationale,
		})
		return map[string]any{"incident": inc}, err
	})
}

func (h *commandMutationsHTTPHandler) routeLinkCase(w http.ResponseWriter, r *http.Request) {
	type reqT struct {
		IncidentID     string `json:"incident_id"`
		ExistingCaseID string `json:"existing_case_id,omitempty"`
		Title          string `json:"title,omitempty"`
		Objective      string `json:"objective,omitempty"`
		Rationale      string `json:"rationale"`
	}
	handleCmdPost(h, w, r, http.StatusOK, func(ctx context.Context, caller CommandCallerContext, in reqT) (any, error) {
		res, err := h.cfg.IncidentSvc.OpenOrLinkInvestigateCase(ctx, caller, in.IncidentID, in.ExistingCaseID, in.Title, in.Objective, in.Rationale)
		return map[string]any{"handoff": res}, err
	})
}

func (h *commandMutationsHTTPHandler) routeLinkGovernResult(w http.ResponseWriter, r *http.Request) {
	type reqT struct {
		IncidentID       string `json:"incident_id"`
		ExpectedRevision uint64 `json:"expected_rev"`
		ResultID         string `json:"result_id"`
		Rationale        string `json:"rationale"`
	}
	handleCmdPost(h, w, r, http.StatusOK, func(ctx context.Context, caller CommandCallerContext, in reqT) (any, error) {
		err := h.cfg.IncidentSvc.LinkGovernResultRef(ctx, caller, in.IncidentID, in.ExpectedRevision, in.ResultID, in.Rationale)
		return map[string]any{"linked": true}, err
	})
}

func (h *commandMutationsHTTPHandler) routeIncidentActionRequest(w http.ResponseWriter, r *http.Request) {
	type reqT struct {
		IncidentID     string `json:"incident_id"`
		ProposedAction string `json:"proposed_action"`
		TargetScope    string `json:"target_scope"`
		Rationale      string `json:"rationale"`
	}
	handleCmdPost(h, w, r, http.StatusCreated, func(ctx context.Context, caller CommandCallerContext, in reqT) (any, error) {
		rec, err := h.cfg.IncidentSvc.SubmitActionRequest(ctx, caller, in.IncidentID, in.ProposedAction, in.TargetScope, in.Rationale)
		return map[string]any{"receipt": rec}, err
	})
}

func (h *commandMutationsHTTPHandler) routeReconcileOutbox(w http.ResponseWriter, r *http.Request) {
	type reqT struct {
		OutboxID string `json:"outbox_id"`
	}
	handleCmdPost(h, w, r, http.StatusOK, func(ctx context.Context, caller CommandCallerContext, in reqT) (any, error) {
		rec, err := h.cfg.IncidentSvc.ReconcileOutboxEntry(ctx, caller, in.OutboxID)
		return map[string]any{"outbox": rec}, err
	})
}

// -------------------------------------------------------------------------
// CAP-CMD-107 Task Routes
// -------------------------------------------------------------------------

func (h *commandMutationsHTTPHandler) routeCreateTask(w http.ResponseWriter, r *http.Request) {
	type reqT struct {
		TaskID            string           `json:"task_id,omitempty"`
		Title             string           `json:"title"`
		ExpectedResult    string           `json:"expected_result"`
		SourceKind        string           `json:"source_kind"`
		SourceID          string           `json:"source_id,omitempty"`
		IncidentID        string           `json:"incident_id,omitempty"`
		ResultID          string           `json:"result_id,omitempty"`
		ImprovementAction bool             `json:"improvement_action,omitempty"`
		OwnerRef          string           `json:"owner_ref,omitempty"`
		Priority          string           `json:"priority,omitempty"`
		DueAt             string           `json:"due_at,omitempty"`
		SourceFreshness   *SourceFreshness `json:"source_freshness,omitempty"`
		Rationale         string           `json:"rationale,omitempty"`
	}
	handleCmdPost(h, w, r, http.StatusCreated, func(ctx context.Context, caller CommandCallerContext, in reqT) (any, error) {
		tsk, err := h.cfg.TaskSvc.CreateTask(ctx, caller, CreateTaskRequest{
			TaskID: in.TaskID, Title: in.Title, ExpectedResult: in.ExpectedResult, SourceKind: in.SourceKind,
			SourceID: in.SourceID, IncidentID: in.IncidentID, ResultID: in.ResultID,
			ImprovementAction: in.ImprovementAction, OwnerRef: in.OwnerRef, Priority: in.Priority,
			DueAt: in.DueAt, SourceFreshness: in.SourceFreshness, Rationale: in.Rationale,
		})
		return map[string]any{"task": tsk}, err
	})
}

func (h *commandMutationsHTTPHandler) routeAddTaskDependency(w http.ResponseWriter, r *http.Request) {
	type reqT struct {
		TaskID           string `json:"task_id"`
		ExpectedRevision uint64 `json:"expected_rev"`
		DependsOnTaskID  string `json:"depends_on_task_id"`
		Rationale        string `json:"rationale"`
	}
	handleCmdPost(h, w, r, http.StatusOK, func(ctx context.Context, caller CommandCallerContext, in reqT) (any, error) {
		tsk, err := h.cfg.TaskSvc.AddDependency(ctx, caller, in.TaskID, in.ExpectedRevision, in.DependsOnTaskID, in.Rationale)
		return map[string]any{"task": tsk}, err
	})
}

func (h *commandMutationsHTTPHandler) routeTransitionTask(w http.ResponseWriter, r *http.Request) {
	type reqT struct {
		TaskID           string    `json:"task_id"`
		ExpectedRevision uint64    `json:"expected_rev"`
		TargetState      TaskState `json:"target_state"`
		BlockerReason    string    `json:"blocker_reason,omitempty"`
		Rationale        string    `json:"rationale"`
	}
	handleCmdPost(h, w, r, http.StatusOK, func(ctx context.Context, caller CommandCallerContext, in reqT) (any, error) {
		tsk, err := h.cfg.TaskSvc.TransitionTask(ctx, caller, in.TaskID, in.ExpectedRevision, in.TargetState, in.BlockerReason, in.Rationale)
		return map[string]any{"task": tsk}, err
	})
}

func (h *commandMutationsHTTPHandler) routeCloseTask(w http.ResponseWriter, r *http.Request) {
	type reqT struct {
		TaskID           string    `json:"task_id"`
		ExpectedRevision uint64    `json:"expected_rev"`
		TerminalState    TaskState `json:"terminal_state"`
		Outcome          string    `json:"outcome"`
		CloseReason      string    `json:"close_reason"`
	}
	handleCmdPost(h, w, r, http.StatusOK, func(ctx context.Context, caller CommandCallerContext, in reqT) (any, error) {
		tsk, err := h.cfg.TaskSvc.CloseTask(ctx, caller, CloseTaskRequest{
			TaskID: in.TaskID, ExpectedRevision: in.ExpectedRevision,
			TerminalState: in.TerminalState, Outcome: in.Outcome, CloseReason: in.CloseReason,
		})
		return map[string]any{"task": tsk}, err
	})
}

func (h *commandMutationsHTTPHandler) routeInvalidateRelation(w http.ResponseWriter, r *http.Request) {
	type reqT struct {
		RelationID string `json:"relation_id"`
		Reason     string `json:"reason"`
	}
	handleCmdPost(h, w, r, http.StatusOK, func(ctx context.Context, caller CommandCallerContext, in reqT) (any, error) {
		rel, err := h.cfg.TaskSvc.InvalidateRelation(ctx, caller, in.RelationID, in.Reason)
		return map[string]any{"relation": rel}, err
	})
}

// -------------------------------------------------------------------------
// CAP-CMD-108 Bulk Routes
// -------------------------------------------------------------------------

func (h *commandMutationsHTTPHandler) routeBulkPreview(w http.ResponseWriter, r *http.Request) {
	type reqT struct {
		Action  BulkActionType `json:"action"`
		Value   string         `json:"value"`
		Targets []BulkTarget   `json:"targets"`
	}
	handleCmdPost(h, w, r, http.StatusOK, func(ctx context.Context, caller CommandCallerContext, in reqT) (any, error) {
		prev, err := h.cfg.BulkSvc.PreviewBulkAction(ctx, caller, in.Action, in.Value, in.Targets)
		return map[string]any{"preview": prev}, err
	})
}

func (h *commandMutationsHTTPHandler) routeBulkExecute(w http.ResponseWriter, r *http.Request) {
	type reqT struct {
		PreviewID    string `json:"preview_id"`
		Rationale    string `json:"rationale"`
		RetryOfJobID string `json:"retry_of_job_id,omitempty"`
	}
	handleCmdPost(h, w, r, http.StatusOK, func(ctx context.Context, caller CommandCallerContext, in reqT) (any, error) {
		job, err := h.cfg.BulkSvc.ExecuteBulkAction(ctx, caller, in.PreviewID, in.Rationale, in.RetryOfJobID)
		return map[string]any{"job": job}, err
	})
}

func (h *commandMutationsHTTPHandler) routeBulkRetryPreview(w http.ResponseWriter, r *http.Request) {
	type reqT struct {
		PriorJobID string         `json:"prior_job_id"`
		Action     BulkActionType `json:"action"`
		Value      string         `json:"value"`
	}
	handleCmdPost(h, w, r, http.StatusOK, func(ctx context.Context, caller CommandCallerContext, in reqT) (any, error) {
		prev, err := h.cfg.BulkSvc.PreviewRetryFailedItems(ctx, caller, in.PriorJobID, in.Action, in.Value)
		return map[string]any{"preview": prev}, err
	})
}

func (h *commandMutationsHTTPHandler) routeBulkRecover(w http.ResponseWriter, r *http.Request) {
	type reqT struct {
		JobID  string `json:"job_id"`
		Reason string `json:"reason"`
	}
	handleCmdPost(h, w, r, http.StatusOK, func(ctx context.Context, caller CommandCallerContext, in reqT) (any, error) {
		job, err := h.cfg.BulkSvc.RecoverInterruptedBulkJob(ctx, caller, in.JobID, in.Reason)
		return map[string]any{"job": job}, err
	})
}

func (h *commandMutationsHTTPHandler) routeBulkExportPrep(w http.ResponseWriter, r *http.Request) {
	type reqT struct {
		Format    string       `json:"format"`
		Targets   []BulkTarget `json:"targets"`
		Rationale string       `json:"rationale"`
	}
	handleCmdPost(h, w, r, http.StatusOK, func(ctx context.Context, caller CommandCallerContext, in reqT) (any, error) {
		rec, err := h.cfg.BulkSvc.PrepareBulkExport(ctx, caller, in.Format, in.Targets, in.Rationale)
		return map[string]any{"export": rec}, err
	})
}

// -------------------------------------------------------------------------
// CAP-CMD-109 Freshness Routes
// -------------------------------------------------------------------------

func (h *commandMutationsHTTPHandler) routeFreshnessAcknowledge(w http.ResponseWriter, r *http.Request) {
	type reqT struct {
		Kind                 Kind   `json:"kind"`
		ID                   string `json:"id"`
		ExpectedRevision     uint64 `json:"expected_rev"`
		Rationale            string `json:"rationale"`
		CreateValidationTask bool   `json:"create_validation_task,omitempty"`
	}
	handleCmdPost(h, w, r, http.StatusOK, func(ctx context.Context, caller CommandCallerContext, in reqT) (any, error) {
		res, err := h.cfg.QueueSvc.AcknowledgeStaleness(ctx, caller, in.Kind, in.ID, in.ExpectedRevision, in.Rationale, in.CreateValidationTask)
		return map[string]any{"staleness": res}, err
	})
}

func (h *commandMutationsHTTPHandler) routeFreshnessUpdate(w http.ResponseWriter, r *http.Request) {
	type reqT struct {
		Kind             Kind            `json:"kind"`
		TargetID         string          `json:"target_id"`
		ExpectedRevision uint64          `json:"expected_rev"`
		SourceFreshness  SourceFreshness `json:"source_freshness"`
		Rationale        string          `json:"rationale"`
	}
	handleCmdPost(h, w, r, http.StatusOK, func(ctx context.Context, caller CommandCallerContext, in reqT) (any, error) {
		err := h.cfg.IncidentSvc.UpdateSourceFreshness(ctx, caller, in.Kind, in.TargetID, in.ExpectedRevision, in.SourceFreshness, in.Rationale)
		return map[string]any{"updated": true}, err
	})
}

// -------------------------------------------------------------------------
// CAP-CMD-110 Escalation & CAP-CMD-101 Saved View Routes
// -------------------------------------------------------------------------

func (h *commandMutationsHTTPHandler) routeEscalationCreate(w http.ResponseWriter, r *http.Request) {
	type reqT struct {
		TargetKind         Kind           `json:"target_kind"`
		TargetID           string         `json:"target_id"`
		Type               EscalationType `json:"type"`
		TargetRecipientRef string         `json:"target_recipient_ref"`
		DeadlineAt         time.Time      `json:"deadline_at"`
		Rationale          string         `json:"rationale"`
		Draft              bool           `json:"draft,omitempty"`
	}
	handleCmdPost(h, w, r, http.StatusCreated, func(ctx context.Context, caller CommandCallerContext, in reqT) (any, error) {
		rec, err := h.cfg.EscalationSvc.CreateEscalation(ctx, caller, CreateEscalationRequest{
			TargetKind: in.TargetKind, TargetID: in.TargetID, Type: in.Type,
			TargetRecipientRef: in.TargetRecipientRef, DeadlineAt: in.DeadlineAt,
			Rationale: in.Rationale, Draft: in.Draft,
		})
		return map[string]any{"escalation": rec}, err
	})
}

func (h *commandMutationsHTTPHandler) routeEscalationSend(w http.ResponseWriter, r *http.Request) {
	type reqT struct {
		EscalationID     string    `json:"escalation_id"`
		ExpectedRevision uint64    `json:"expected_rev"`
		NewDeadlineAt    time.Time `json:"new_deadline_at,omitempty"`
		Note             string    `json:"note"`
	}
	handleCmdPost(h, w, r, http.StatusOK, func(ctx context.Context, caller CommandCallerContext, in reqT) (any, error) {
		rec, err := h.cfg.EscalationSvc.SendEscalation(ctx, caller, in.EscalationID, in.ExpectedRevision, in.NewDeadlineAt, in.Note)
		return map[string]any{"escalation": rec}, err
	})
}

func (h *commandMutationsHTTPHandler) routeEscalationAccept(w http.ResponseWriter, r *http.Request) {
	type reqT struct {
		EscalationID     string `json:"escalation_id"`
		ExpectedRevision uint64 `json:"expected_rev"`
		TakeOwnership    bool   `json:"take_ownership,omitempty"`
		Note             string `json:"note"`
	}
	handleCmdPost(h, w, r, http.StatusOK, func(ctx context.Context, caller CommandCallerContext, in reqT) (any, error) {
		rec, err := h.cfg.EscalationSvc.AcceptEscalation(ctx, caller, in.EscalationID, in.ExpectedRevision, in.TakeOwnership, in.Note)
		return map[string]any{"escalation": rec}, err
	})
}

func (h *commandMutationsHTTPHandler) routeEscalationDeclineReturn(w http.ResponseWriter, r *http.Request) {
	type reqT struct {
		EscalationID     string          `json:"escalation_id"`
		ExpectedRevision uint64          `json:"expected_rev"`
		TargetState      EscalationState `json:"target_state"`
		Note             string          `json:"note"`
	}
	handleCmdPost(h, w, r, http.StatusOK, func(ctx context.Context, caller CommandCallerContext, in reqT) (any, error) {
		rec, err := h.cfg.EscalationSvc.DeclineOrReturnEscalation(ctx, caller, in.EscalationID, in.ExpectedRevision, in.TargetState, in.Note)
		return map[string]any{"escalation": rec}, err
	})
}

func (h *commandMutationsHTTPHandler) routeEscalationHandoffInvestigate(w http.ResponseWriter, r *http.Request) {
	type reqT struct {
		EscalationID   string `json:"escalation_id"`
		ExistingCaseID string `json:"existing_case_id,omitempty"`
		Title          string `json:"title,omitempty"`
		Objective      string `json:"objective,omitempty"`
		Rationale      string `json:"rationale"`
	}
	handleCmdPost(h, w, r, http.StatusOK, func(ctx context.Context, caller CommandCallerContext, in reqT) (any, error) {
		esc, handoff, err := h.cfg.EscalationSvc.HandoffToInvestigate(ctx, caller, in.EscalationID, in.ExistingCaseID, in.Title, in.Objective, in.Rationale)
		return map[string]any{"escalation": esc, "handoff": handoff}, err
	})
}

func (h *commandMutationsHTTPHandler) routeEscalationActionRequest(w http.ResponseWriter, r *http.Request) {
	type reqT struct {
		EscalationID   string `json:"escalation_id"`
		ProposedAction string `json:"proposed_action"`
		TargetScope    string `json:"target_scope"`
		Rationale      string `json:"rationale"`
	}
	handleCmdPost(h, w, r, http.StatusCreated, func(ctx context.Context, caller CommandCallerContext, in reqT) (any, error) {
		esc, rec, err := h.cfg.EscalationSvc.SubmitGovernActionRequest(ctx, caller, in.EscalationID, in.ProposedAction, in.TargetScope, in.Rationale)
		return map[string]any{"escalation": esc, "receipt": rec}, err
	})
}

func (h *commandMutationsHTTPHandler) routeSaveView(w http.ResponseWriter, r *http.Request) {
	type reqT struct {
		ViewID           string                   `json:"view_id"`
		ExpectedRevision uint64                   `json:"expected_rev,omitempty"`
		Name             string                   `json:"name"`
		BaseView         View                     `json:"base_view"`
		StatusFilter     string                   `json:"status_filter,omitempty"`
		OwnerFilter      string                   `json:"owner_filter,omitempty"`
		GroupBy          string                   `json:"group_by,omitempty"`
		SortOrder        string                   `json:"sort_order,omitempty"`
		SearchQuery      string                   `json:"search_query,omitempty"`
		Columns          []CommandSavedViewColumn `json:"columns,omitempty"`
		SharedWith       []string                 `json:"shared_with,omitempty"`
		Version          string                   `json:"version"`
	}
	handleCmdPost(h, w, r, http.StatusCreated, func(ctx context.Context, caller CommandCallerContext, in reqT) (any, error) {
		rec, err := h.cfg.QueueSvc.SaveView(ctx, caller, SaveCommandViewRequest{
			ViewID: in.ViewID, ExpectedRevision: in.ExpectedRevision, Name: in.Name, BaseView: in.BaseView,
			StatusFilter: in.StatusFilter, OwnerFilter: in.OwnerFilter, GroupBy: in.GroupBy,
			SortOrder: in.SortOrder, SearchQuery: in.SearchQuery, Columns: in.Columns,
			SharedWith: in.SharedWith, Version: in.Version,
		})
		return map[string]any{"view": rec}, err
	})
}

func (h *commandMutationsHTTPHandler) routeRevokeView(w http.ResponseWriter, r *http.Request) {
	type reqT struct {
		ViewID           string `json:"view_id"`
		ExpectedRevision uint64 `json:"expected_rev"`
		Rationale        string `json:"rationale"`
	}
	handleCmdPost(h, w, r, http.StatusOK, func(ctx context.Context, caller CommandCallerContext, in reqT) (any, error) {
		rec, err := h.cfg.QueueSvc.RevokeView(ctx, caller, in.ViewID, in.ExpectedRevision, in.Rationale)
		return map[string]any{"view": rec}, err
	})
}
