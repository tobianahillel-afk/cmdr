package commandinvestigatehost

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	contextenvelope "github.com/tobianahillel-afk/cmdr/product-runtime/context-envelope"
	timeline "github.com/tobianahillel-afk/cmdr/product-runtime/investigation-timeline"
	queue "github.com/tobianahillel-afk/cmdr/product-runtime/work-queue"
)

// -------------------------------------------------------------------------
// First-Party Server-Side WorkspaceSessionResolver (workqueue.SessionResolver, §49 / CTX-05)
// -------------------------------------------------------------------------

const maxWorkspaceSessionStoreBytes = 4 << 20

var (
	ErrSessionUnauthorized = errors.New("session unauthorized")
	ErrSessionExpired      = errors.New("session expired")
	ErrSessionStoreCorrupt = errors.New("session store corrupt")
)

type registeredSession struct {
	scope     queue.SessionScope
	expiresAt time.Time
	revoked   bool
}

type durableWorkspaceSessionRecord struct {
	TokenSHA256 string             `json:"token_sha256"`
	Scope       queue.SessionScope `json:"scope"`
	ExpiresAt   time.Time          `json:"expires_at"`
	Revoked     bool               `json:"revoked"`
}

type durableWorkspaceSessionSnapshot struct {
	SchemaVersion int                             `json:"schema_version"`
	Sessions      []durableWorkspaceSessionRecord `json:"sessions"`
}

// WorkspaceSessionResolver is a first-party, fail-closed server-side session resolver
// implementing workqueue.SessionResolver and Timeline principal resolution.
// Sessions are keyed strictly by SHA-256 digests of server-registered opaque tokens,
// session-to-identity bindings are immutable until explicit RotateSession, revoked tokens
// can never be resurrected, duplicate or simultaneous Authorization/cookie credentials fail closed,
// and client-supplied tenant/principal headers or queries are never trusted.
//
// Durability contract (CTX-05):
// - NewWorkspaceSessionResolver() is strictly process-ephemeral (in-memory only; revocations do NOT survive restart).
// - NewDurableWorkspaceSessionResolver(path) atomically persists SHA-256 digests and revocations to disk (0600) so revocations survive restart.
type WorkspaceSessionResolver struct {
	mu           sync.RWMutex
	sessions     map[[32]byte]registeredSession
	localRevoked map[[32]byte]bool
	now          func() time.Time
	storePath    string
}

// NewWorkspaceSessionResolver constructs an in-memory, process-ephemeral fail-closed WorkspaceSessionResolver.
// Sessions and revocations created on this constructor do NOT survive process restarts; use
// NewDurableWorkspaceSessionResolver(path) when restart-durable revocation is required (CTX-05).
func NewWorkspaceSessionResolver() *WorkspaceSessionResolver {
	return &WorkspaceSessionResolver{
		sessions:     make(map[[32]byte]registeredSession),
		localRevoked: make(map[[32]byte]bool),
		now:          func() time.Time { return time.Now().UTC() },
	}
}

// NewDurableWorkspaceSessionResolver opens or initializes a file-backed WorkspaceSessionResolver
// storing ONLY SHA-256 token digests, verified scopes, expiries, and permanent revocation flags (0600, atomic write).
func NewDurableWorkspaceSessionResolver(path string) (*WorkspaceSessionResolver, error) {
	if strings.TrimSpace(path) == "" {
		return nil, ErrSessionStoreCorrupt
	}
	clean := filepath.Clean(path)
	r := &WorkspaceSessionResolver{
		sessions:     make(map[[32]byte]registeredSession),
		localRevoked: make(map[[32]byte]bool),
		now:          func() time.Time { return time.Now().UTC() },
		storePath:    clean,
	}
	if statInfo, statErr := os.Lstat(filepath.Dir(clean)); statErr == nil && statInfo.IsDir() {
		unlock, err := acquireHostFileLock(context.Background(), clean)
		if err != nil {
			return nil, err
		}
		defer unlock()
		if err := r.loadLocked(); err != nil {
			return nil, err
		}
	} else if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
		return nil, statErr
	}
	return r, nil
}

func (r *WorkspaceSessionResolver) lockAndReload(ctx context.Context) (func(), error) {
	r.mu.Lock()
	if r.storePath == "" {
		return func() { r.mu.Unlock() }, nil
	}
	unlockFile, err := acquireHostFileLock(ctx, r.storePath)
	if err != nil {
		r.mu.Unlock()
		return nil, err
	}
	if err := r.loadLocked(); err != nil {
		unlockFile()
		r.mu.Unlock()
		return nil, err
	}
	return func() {
		unlockFile()
		r.mu.Unlock()
	}, nil
}

// IsDurable reports whether this resolver persists sessions and revocations across restarts.
func (r *WorkspaceSessionResolver) IsDurable() bool {
	if r == nil {
		return false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.storePath != ""
}

func (r *WorkspaceSessionResolver) loadLocked() error {
	cleanPath := filepath.Clean(r.storePath)
	if info, err := os.Lstat(cleanPath); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	} else if !info.Mode().IsRegular() {
		return ErrSessionStoreCorrupt
	}
	f, err := os.Open(cleanPath) // #nosec G304 -- validated server-configured local regular-file session store path.
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxWorkspaceSessionStoreBytes+1))
	if err != nil {
		return err
	}
	if len(data) == 0 || len(data) > maxWorkspaceSessionStoreBytes {
		return ErrSessionStoreCorrupt
	}
	var snap durableWorkspaceSessionSnapshot
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&snap); err != nil {
		return fmt.Errorf("%w: %v", ErrSessionStoreCorrupt, err)
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return fmt.Errorf("%w: trailing data", ErrSessionStoreCorrupt)
	}
	if snap.SchemaVersion != 1 {
		return fmt.Errorf("%w: unsupported schema_version %d", ErrSessionStoreCorrupt, snap.SchemaVersion)
	}
	loaded := make(map[[32]byte]registeredSession, len(snap.Sessions))
	for _, rec := range snap.Sessions {
		rawDigest, err := hex.DecodeString(rec.TokenSHA256)
		if err != nil || len(rawDigest) != 32 {
			return fmt.Errorf("%w: invalid token_sha256", ErrSessionStoreCorrupt)
		}
		if !validScopeRef(rec.Scope.Principal) || !validScopeRef(rec.Scope.Tenant) || !validScopeRef(rec.Scope.Environment) || rec.ExpiresAt.IsZero() {
			return fmt.Errorf("%w: invalid session scope or expiry", ErrSessionStoreCorrupt)
		}
		var d [32]byte
		copy(d[:], rawDigest)
		if _, dup := loaded[d]; dup {
			return fmt.Errorf("%w: duplicate token digest", ErrSessionStoreCorrupt)
		}
		loaded[d] = registeredSession{
			scope:     rec.Scope,
			expiresAt: rec.ExpiresAt.UTC(),
			revoked:   rec.Revoked,
		}
	}
	for d := range r.localRevoked {
		if s, exists := loaded[d]; exists {
			s.revoked = true
			loaded[d] = s
		}
	}
	r.sessions = loaded
	return nil
}

func (r *WorkspaceSessionResolver) persistLocked(sessions map[[32]byte]registeredSession) error {
	if r.storePath == "" {
		return nil
	}
	records := make([]durableWorkspaceSessionRecord, 0, len(sessions))
	for d, s := range sessions {
		records = append(records, durableWorkspaceSessionRecord{
			TokenSHA256: hex.EncodeToString(d[:]),
			Scope:       s.scope,
			ExpiresAt:   s.expiresAt.UTC(),
			Revoked:     s.revoked,
		})
	}
	sort.Slice(records, func(i, j int) bool { return records[i].TokenSHA256 < records[j].TokenSHA256 })
	payload, err := json.MarshalIndent(durableWorkspaceSessionSnapshot{
		SchemaVersion: 1,
		Sessions:      records,
	}, "", "  ")
	if err != nil {
		return err
	}
	payload = append(payload, '\n')
	if len(payload) > maxWorkspaceSessionStoreBytes {
		return ErrSessionStoreCorrupt
	}
	dir := filepath.Dir(r.storePath)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".cmdr-ws-sessions-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
	}
	if err := tmp.Chmod(0o600); err != nil {
		cleanup()
		return err
	}
	if _, err := tmp.Write(payload); err != nil {
		cleanup()
		return err
	}
	if err := tmp.Sync(); err != nil {
		cleanup()
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, r.storePath); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return syncHostStoreDir(dir)
}

// WithClock overrides the clock safely under mutex synchronization.
func (r *WorkspaceSessionResolver) WithClock(fn func() time.Time) *WorkspaceSessionResolver {
	if r != nil && fn != nil {
		r.mu.Lock()
		r.now = fn
		r.mu.Unlock()
	}
	return r
}

// RegisterSession registers a verified server-side opaque session token bound to an exact scope.
// Reassigning ANY already-registered token (active, expired, or revoked) is permanently forbidden (CTX-05);
// use RotateSession for legitimate session rotation.
func (r *WorkspaceSessionResolver) RegisterSession(token string, scope queue.SessionScope, expiresAt time.Time) error {
	if r == nil || !validSessionToken(token) || !validScopeRef(scope.Principal) ||
		!validScopeRef(scope.Tenant) || !validScopeRef(scope.Environment) || expiresAt.IsZero() {
		return ErrSessionUnauthorized
	}
	digest := sha256.Sum256([]byte(token))
	unlock, err := r.lockAndReload(context.Background())
	if err != nil {
		return err
	}
	defer unlock()
	if _, exists := r.sessions[digest]; exists || r.localRevoked[digest] {
		return ErrSessionUnauthorized
	}
	next := make(map[[32]byte]registeredSession, len(r.sessions)+1)
	for k, v := range r.sessions {
		next[k] = v
	}
	next[digest] = registeredSession{scope: scope, expiresAt: expiresAt.UTC()}
	if err := r.persistLocked(next); err != nil {
		return err
	}
	r.sessions = next
	return nil
}

// RotateSession atomically revokes an active, non-expired session token and issues a fresh
// unused token with the validated target scope and expiry (CTX-05).
func (r *WorkspaceSessionResolver) RotateSession(oldToken, newToken string, scope queue.SessionScope, expiresAt time.Time) error {
	if r == nil || !validSessionToken(oldToken) || !validSessionToken(newToken) || oldToken == newToken ||
		!validScopeRef(scope.Principal) || !validScopeRef(scope.Tenant) || !validScopeRef(scope.Environment) || expiresAt.IsZero() {
		return ErrSessionUnauthorized
	}
	oldDigest := sha256.Sum256([]byte(oldToken))
	newDigest := sha256.Sum256([]byte(newToken))
	unlock, err := r.lockAndReload(context.Background())
	if err != nil {
		return err
	}
	defer unlock()
	prev, exists := r.sessions[oldDigest]
	if !exists || prev.revoked || r.localRevoked[oldDigest] {
		return ErrSessionUnauthorized
	}
	if !r.now().UTC().Before(prev.expiresAt) {
		return ErrSessionExpired
	}
	// CTX-05 (P2-5): Session rotation MUST preserve immutable (Principal, Tenant) identity binding.
	if scope.Principal != prev.scope.Principal || scope.Tenant != prev.scope.Tenant {
		return ErrSessionUnauthorized
	}
	if _, used := r.sessions[newDigest]; used || r.localRevoked[newDigest] {
		return ErrSessionUnauthorized
	}
	next := make(map[[32]byte]registeredSession, len(r.sessions)+1)
	for k, v := range r.sessions {
		next[k] = v
	}
	prev.revoked = true
	next[oldDigest] = prev
	next[newDigest] = registeredSession{scope: scope, expiresAt: expiresAt.UTC()}
	if err := r.persistLocked(next); err != nil {
		return err
	}
	if r.localRevoked == nil {
		r.localRevoked = make(map[[32]byte]bool)
	}
	r.localRevoked[oldDigest] = true
	r.sessions = next
	return nil
}

// RevokeSession immediately and permanently invalidates a registered opaque session token.
// In-memory revocation is always applied fail-closed even if durable persistence fails (Codex P1).
func (r *WorkspaceSessionResolver) RevokeSession(token string) {
	_ = r.RevokeSessionErr(token)
}

// RevokeSessionErr immediately and permanently invalidates a registered opaque session token,
// returning any durable persistence error if backed by disk. The in-memory revocation is always
// committed first so a persistence error can never leave a revoked session active in-process (Codex P1).
func (r *WorkspaceSessionResolver) RevokeSessionErr(token string) error {
	if r == nil || token == "" {
		return nil
	}
	digest := sha256.Sum256([]byte(token))
	r.mu.Lock()
	defer r.mu.Unlock()
	// Codex P1 / Lot 3 P1-1 fail-closed: record monotonic in-process revocation BEFORE any lock/disk I/O
	// so even an unloaded cross-instance token or a later reload after transient disk failure can NEVER resurrect it.
	if r.localRevoked == nil {
		r.localRevoked = make(map[[32]byte]bool)
	}
	r.localRevoked[digest] = true
	if s, ok := r.sessions[digest]; ok && !s.revoked {
		s.revoked = true
		r.sessions[digest] = s
	}
	if r.storePath != "" {
		unlockFile, lockErr := acquireHostFileLock(context.Background(), r.storePath)
		if lockErr != nil {
			return lockErr
		}
		defer unlockFile()
		if loadErr := r.loadLocked(); loadErr != nil {
			return loadErr
		}
	}
	s, ok := r.sessions[digest]
	if !ok {
		return nil
	}
	next := make(map[[32]byte]registeredSession, len(r.sessions))
	for k, v := range r.sessions {
		next[k] = v
	}
	s.revoked = true
	next[digest] = s
	r.sessions = next
	if err := r.persistLocked(next); err != nil {
		return err
	}
	return nil
}

// extractOpaqueSessionToken enforces an unambiguous single-channel credential contract (CTX-05):
// duplicate Authorization headers, duplicate cmdr_session cookies, or simultaneous Authorization + cmdr_session
// cookie credentials ALWAYS fail closed.
func extractOpaqueSessionToken(req *http.Request) string {
	if req == nil {
		return ""
	}
	authValues := req.Header.Values("Authorization")
	if len(authValues) > 1 {
		return ""
	}
	hasAuthHeader := len(authValues) == 1
	var sessionCookie string
	cookieMatches := 0
	for _, c := range req.Cookies() {
		if c != nil && c.Name == "cmdr_session" {
			cookieMatches++
			sessionCookie = strings.TrimSpace(c.Value)
		}
	}
	if cookieMatches > 1 {
		return ""
	}
	// Reject ambiguous/contradictory simultaneous Authorization header and cmdr_session cookie!
	if hasAuthHeader && cookieMatches > 0 {
		return ""
	}
	if hasAuthHeader {
		trimmed := strings.TrimSpace(authValues[0])
		if trimmed == "" {
			return ""
		}
		parts := strings.SplitN(trimmed, " ", 2)
		if len(parts) == 2 && strings.EqualFold(parts[0], "Bearer") {
			tok := strings.TrimSpace(parts[1])
			if validSessionToken(tok) {
				return tok
			}
		}
		return ""
	}
	if cookieMatches == 1 && validSessionToken(sessionCookie) {
		return sessionCookie
	}
	return ""
}

func validSessionToken(tok string) bool {
	if len(tok) < 8 || len(tok) > 256 || !utf8.ValidString(tok) {
		return false
	}
	for _, r := range tok {
		if unicode.IsControl(r) || unicode.IsSpace(r) {
			return false
		}
	}
	return true
}

func validScopeRef(v string) bool {
	if len(v) == 0 || len(v) > 128 || strings.TrimSpace(v) != v || !utf8.ValidString(v) {
		return false
	}
	if strings.EqualFold(v, "all") || strings.Contains(v, "..") {
		return false
	}
	for _, r := range v {
		if r == '*' || r == '%' || r == '/' || r == '\\' || unicode.IsSpace(r) || unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return false
		}
	}
	return true
}

// ResolveSession implements workqueue.SessionResolver fail-closed from the SHA-256 token registry.
func (r *WorkspaceSessionResolver) ResolveSession(ctx context.Context, req *http.Request) (queue.SessionScope, error) {
	if r == nil || ctx == nil || ctx.Err() != nil || req == nil {
		return queue.SessionScope{}, ErrSessionUnauthorized
	}
	tok := extractOpaqueSessionToken(req)
	if tok == "" {
		return queue.SessionScope{}, ErrSessionUnauthorized
	}
	digest := sha256.Sum256([]byte(tok))
	var entry registeredSession
	var ok bool
	var locallyRevoked bool
	var nowFn func() time.Time
	if r.storePath != "" {
		unlock, err := r.lockAndReload(ctx)
		if err != nil {
			return queue.SessionScope{}, ErrSessionUnauthorized
		}
		entry, ok = r.sessions[digest]
		locallyRevoked = r.localRevoked[digest]
		nowFn = r.now
		unlock()
	} else {
		r.mu.RLock()
		entry, ok = r.sessions[digest]
		locallyRevoked = r.localRevoked[digest]
		nowFn = r.now
		r.mu.RUnlock()
	}
	if !ok || entry.revoked || locallyRevoked {
		return queue.SessionScope{}, ErrSessionUnauthorized
	}
	if !nowFn().UTC().Before(entry.expiresAt) {
		return queue.SessionScope{}, ErrSessionExpired
	}
	return entry.scope, nil
}

// ResolveTimelinePrincipal resolves an independent Investigation Timeline principal from the
// same verified server-side session registry without translating Command permissions into Case access.
func (r *WorkspaceSessionResolver) ResolveTimelinePrincipal(req *http.Request) (timeline.PrincipalIdentity, error) {
	if req == nil {
		return timeline.PrincipalIdentity{}, ErrSessionUnauthorized
	}
	scope, err := r.ResolveSession(req.Context(), req)
	if err != nil {
		return timeline.PrincipalIdentity{}, err
	}
	return timeline.PrincipalIdentity{
		ActorRef:       scope.Principal,
		TenantRef:      scope.Tenant,
		EnvironmentRef: scope.Environment,
	}, nil
}

// -------------------------------------------------------------------------
// CAP-SET-004 — Command & Command<->Investigate Context Envelope Integration
// -------------------------------------------------------------------------

// CommandInvestigateReturnAuthorizer implements contextenvelope.ReturnRouteAuthorizer
// against live CommandStore, CommandOwner (Incidents/Tasks), CaseBridge (Cases), and WorkspaceCommandAuthorizer.
type CommandInvestigateReturnAuthorizer struct {
	principal string
	tenant    string
	env       string
	auth      *WorkspaceCommandAuthorizer
	store     *queue.FileCommandStore
	owner     *queue.CanonicalCommandOwner
	cases     *WorkspaceInvestigateCaseBridge
}

// NewCommandInvestigateReturnAuthorizer binds a verified principal and live workspace owners.
func NewCommandInvestigateReturnAuthorizer(
	principal, tenant, env string,
	auth *WorkspaceCommandAuthorizer,
	store *queue.FileCommandStore,
	owner *queue.CanonicalCommandOwner,
	cases *WorkspaceInvestigateCaseBridge,
) *CommandInvestigateReturnAuthorizer {
	return &CommandInvestigateReturnAuthorizer{
		principal: principal,
		tenant:    tenant,
		env:       env,
		auth:      auth,
		store:     store,
		owner:     owner,
		cases:     cases,
	}
}

func (a *CommandInvestigateReturnAuthorizer) canReadWorkQueue(ctx context.Context, tenant, env string) bool {
	if a.auth == nil {
		return false
	}
	if ok, err := a.auth.HasPermission(ctx, a.principal, tenant, env, queue.PermCommandRead); err == nil && ok {
		return true
	}
	if ok, err := a.auth.HasPermission(ctx, a.principal, tenant, env, queue.PermIncidentRead); err == nil && ok {
		return true
	}
	return false
}

func (a *CommandInvestigateReturnAuthorizer) safeCommandFallback(ctx context.Context, tenant, env string) string {
	if a.canReadWorkQueue(ctx, tenant, env) {
		return "/command/work-queue"
	}
	return ""
}

// CommandInvestigateMountedRoutes returns the exact HTTP routes genuinely mounted by
// command-investigate-host (legacy read-only NewSameOriginHTTPHandler + interactive
// NewSameOriginInteractiveHTTPHandler) — never claiming unmounted paths (CMD-12 / CTX-02 / R-15).
func CommandInvestigateMountedRoutes() []contextenvelope.RouteEntry {
	mounted := []contextenvelope.RouteEntry{
		{
			Path:                "/command/work-queue",
			OwnerModule:         "command-investigate-host",
			Product:             "command",
			SurfaceKind:         contextenvelope.SurfaceMountedHTTP,
			Methods:             []string{"GET"},
			AllowedQueryParams:  []string{"view", "status", "owner", "group", "sort", "selected", "cursor", "restore"},
			RequiredPermissions: []string{queue.PermCommandRead, queue.PermIncidentRead},
		},
		{
			Path:                "/command/incident-detail",
			OwnerModule:         "command-investigate-host",
			Product:             "command",
			SurfaceKind:         contextenvelope.SurfaceMountedHTTP,
			Methods:             []string{"GET"},
			AllowedQueryParams:  []string{"incident", "return_view", "return_status", "return_owner", "return_group", "return_sort"},
			RequiredPermissions: []string{queue.PermIncidentRead},
		},
		{
			Path:                "/case-timeline",
			OwnerModule:         "command-investigate-host",
			Product:             "investigate",
			SurfaceKind:         contextenvelope.SurfaceMountedHTTP,
			Methods:             []string{"GET"},
			AllowedQueryParams:  []string{"case_id", "kind", "q", "from", "to", "limit", "offset", "origin_incident", "origin_view", "return_view", "return_status", "return_owner", "return_group", "return_sort"},
			RequiredPermissions: []string{queue.PermInvestigateCaseRead},
		},
		{
			Path:                "/command/incidents",
			OwnerModule:         "command-investigate-host",
			Product:             "command",
			SurfaceKind:         contextenvelope.SurfaceMountedHTTP,
			Methods:             []string{"GET"},
			AllowedQueryParams:  []string{"return"},
			AllowObjectSuffix:   true,
			MaxObjectSegments:   1,
			RequiredPermissions: []string{queue.PermIncidentRead},
		},
		{
			Path:                "/command/tasks",
			OwnerModule:         "command-investigate-host",
			Product:             "command",
			SurfaceKind:         contextenvelope.SurfaceMountedHTTP,
			Methods:             []string{"GET"},
			AllowedQueryParams:  []string{"return"},
			AllowObjectSuffix:   true,
			MaxObjectSegments:   1,
			RequiredPermissions: []string{queue.PermCommandRead},
		},
		{
			Path:                "/command/bulk",
			OwnerModule:         "command-investigate-host",
			Product:             "command",
			SurfaceKind:         contextenvelope.SurfaceMountedHTTP,
			Methods:             []string{"GET"},
			AllowedQueryParams:  []string{"return"},
			RequiredPermissions: []string{queue.PermCommandRead},
		},
		{
			Path:                "/command/escalations",
			OwnerModule:         "command-investigate-host",
			Product:             "command",
			SurfaceKind:         contextenvelope.SurfaceMountedHTTP,
			Methods:             []string{"GET"},
			AllowedQueryParams:  []string{"return"},
			RequiredPermissions: []string{queue.PermCommandRead},
		},
		{
			Path:                "/investigate/timeline",
			OwnerModule:         "command-investigate-host",
			Product:             "investigate",
			SurfaceKind:         contextenvelope.SurfaceMountedHTTP,
			Methods:             []string{"GET"},
			AllowedQueryParams:  []string{"case_id", "kind", "q", "from", "to", "limit", "offset", "return"},
			RequiredPermissions: []string{queue.PermInvestigateCaseRead, "perm.shared-capabilities.timeline-entry.read"},
		},
	}
	cmdPosts := []struct {
		path  string
		perms []string
	}{
		{"/command/assignment/propose", []string{queue.PermCommandCoordinate}},
		{"/command/assignment/assign", []string{queue.PermCommandCoordinate}},
		{"/command/assignment/accept", []string{queue.PermCommandCoordinate}},
		{"/command/assignment/decline", []string{queue.PermCommandCoordinate}},
		{"/command/assignment/release", []string{queue.PermCommandCoordinate}},
		{"/command/ownership/operational", []string{queue.PermCommandCoordinate}},
		{"/command/ownership/canonical", []string{queue.PermSettingsTenantManage}},
		{"/command/priority/update", []string{queue.PermCommandCoordinate}},
		{"/command/priority/divergence", []string{queue.PermCommandCoordinate}},
		{"/command/priority/suggest", []string{queue.PermCommandCoordinate}},
		{"/command/priority/contest", []string{queue.PermCommandCoordinate}},
		{"/command/sla/register-policy", []string{queue.PermSettingsTenantManage}},
		{"/command/sla/attach", []string{queue.PermCommandCoordinate}},
		{"/command/sla/pause", []string{queue.PermCommandCoordinate}},
		{"/command/sla/resume", []string{queue.PermCommandCoordinate}},
		{"/command/sla/breach-followup", []string{queue.PermCommandCoordinate}},
		{"/command/incidents/ingest-alert", []string{queue.PermAlertManage}},
		{"/command/incidents/create", []string{queue.PermIncidentManage}},
		{"/command/incidents/transition", []string{queue.PermIncidentManage}},
		{"/command/incidents/link-case", []string{queue.PermIncidentManage}},
		{"/command/incidents/link-govern-result", []string{queue.PermIncidentManage, queue.PermGovernResultRead}},
		{"/command/incidents/action-request", []string{queue.PermGovernActionRequestCreate}},
		{"/command/incidents/reconcile-outbox", []string{queue.PermCommandCoordinate}},
		{"/command/tasks/create", []string{queue.PermTaskManage}},
		{"/command/tasks/dependency", []string{queue.PermTaskManage}},
		{"/command/tasks/transition", []string{queue.PermTaskManage}},
		{"/command/tasks/close", []string{queue.PermTaskManage}},
		{"/command/tasks/invalidate-relation", []string{queue.PermTaskManage}},
		{"/command/bulk/preview", []string{queue.PermCommandCoordinate}},
		{"/command/bulk/execute", []string{queue.PermCommandCoordinate}},
		{"/command/bulk/retry-preview", []string{queue.PermCommandCoordinate}},
		{"/command/bulk/recover", []string{queue.PermCommandCoordinate}},
		{"/command/bulk/export-prep", []string{queue.PermSharedReportExport}},
		{"/command/freshness/acknowledge", []string{queue.PermCommandCoordinate}},
		{"/command/freshness/update", []string{queue.PermCommandCoordinate}},
		{"/command/escalations/create", []string{queue.PermCommandCoordinate}},
		{"/command/escalations/send", []string{queue.PermCommandCoordinate}},
		{"/command/escalations/accept", []string{queue.PermCommandCoordinate}},
		{"/command/escalations/decline-return", []string{queue.PermCommandCoordinate}},
		{"/command/escalations/handoff-investigate", []string{queue.PermCommandCoordinate}},
		{"/command/escalations/action-request", []string{queue.PermGovernActionRequestCreate}},
		{"/command/views/save", []string{queue.PermSharedSavedViewManage}},
		{"/command/views/revoke", []string{queue.PermSharedSavedViewManage}},
	}
	for _, cp := range cmdPosts {
		mounted = append(mounted, contextenvelope.RouteEntry{
			Path:                cp.path,
			OwnerModule:         "command-investigate-host",
			Product:             "command",
			SurfaceKind:         contextenvelope.SurfaceMountedHTTP,
			Methods:             []string{"POST"},
			RequiredPermissions: cp.perms,
		})
	}
	for _, tp := range []string{
		"/investigate/timeline/entries",
		"/investigate/timeline/entries/correct",
		"/investigate/timeline/entries/dispute",
	} {
		mounted = append(mounted, contextenvelope.RouteEntry{
			Path:                tp,
			OwnerModule:         "command-investigate-host",
			Product:             "investigate",
			SurfaceKind:         contextenvelope.SurfaceMountedHTTP,
			Methods:             []string{"POST"},
			RequiredPermissions: []string{timeline.PermTimelineManage},
		})
	}
	return mounted
}

// CommandInvestigateRouteRegistry returns the canonical RouteRegistry for Command & Investigate
// host navigation, separating mounted HTTP routes from logical domain surface contracts (CTX-02 / R-15).
func CommandInvestigateRouteRegistry() *contextenvelope.RouteRegistry {
	entries := append(CommandInvestigateMountedRoutes(),
		contextenvelope.RouteEntry{
			Path:                "/investigate/cases",
			OwnerModule:         "case-search-workbench",
			Product:             "investigate",
			SurfaceKind:         contextenvelope.SurfaceMountedHTTP,
			Methods:             []string{"GET"},
			AllowedQueryParams:  []string{"tab", "view", "status", "selected", "scroll", "return", "return_token"},
			AllowObjectSuffix:   true,
			MaxObjectSegments:   1,
			RequiredPermissions: []string{queue.PermInvestigateCaseRead},
		},
	)
	reg, err := contextenvelope.NewRouteRegistry(entries...)
	if err != nil {
		panic("invalid CommandInvestigateRouteRegistry: " + err.Error())
	}
	return reg
}

var commandInvestigateRegistry = CommandInvestigateRouteRegistry()

// RouteRegistry implements contextenvelope.RouteRegistryProvider (CTX-02 / R-15).
func (a *CommandInvestigateReturnAuthorizer) RouteRegistry() *contextenvelope.RouteRegistry {
	return commandInvestigateRegistry
}

// AuthorizeDestinationContext computes destination authorization, freshness, and environment
// compatibility strictly server-side from live WorkspaceCommandAuthorizer (even when ReturnOrigin == "", CTX-01).
func (a *CommandInvestigateReturnAuthorizer) AuthorizeDestinationContext(ctx context.Context, req contextenvelope.DestinationContextAuthRequest) (contextenvelope.DestinationContextAuthDecision, error) {
	if a == nil || ctx == nil || ctx.Err() != nil || a.auth == nil {
		return contextenvelope.DestinationContextAuthDecision{Allowed: false}, nil
	}
	if !validScopeRef(a.principal) || !validScopeRef(req.DestinationTenantRef) || req.DestinationTenantRef != a.tenant {
		return contextenvelope.DestinationContextAuthDecision{Allowed: false}, nil
	}
	checkEnv := req.EnvironmentRef
	if checkEnv == "" {
		checkEnv = a.env
	}
	if !validScopeRef(checkEnv) {
		return contextenvelope.DestinationContextAuthDecision{Allowed: false}, nil
	}
	if scopeOK, err := a.auth.AuthorizeScope(ctx, a.principal, req.DestinationTenantRef, checkEnv); err != nil || !scopeOK {
		return contextenvelope.DestinationContextAuthDecision{Allowed: false}, nil
	}
	destProd := strings.ToLower(strings.TrimSpace(req.DestinationProduct))
	var allowed bool
	switch destProd {
	case "", "command":
		allowed = a.canReadWorkQueue(ctx, req.DestinationTenantRef, checkEnv)
	case "investigate":
		ok, err := a.auth.HasPermission(ctx, a.principal, req.DestinationTenantRef, checkEnv, queue.PermInvestigateCaseRead)
		allowed = err == nil && ok
	default:
		allowed = false
	}
	if !allowed {
		return contextenvelope.DestinationContextAuthDecision{Allowed: false}, nil
	}
	envCompat := req.EnvironmentRef != "" && req.EnvironmentRef == a.env && req.EnvironmentTenantRef == req.DestinationTenantRef
	now := time.Now().UTC()
	exp := now.Add(15 * time.Minute)
	return contextenvelope.DestinationContextAuthDecision{
		Allowed:                        true,
		ContextFresh:                   true,
		DestinationRequiresEnvironment: true,
		EnvironmentCompatible:          envCompat,
		IssuedAt:                       &now,
		ExpiresAt:                      &exp,
	}, nil
}

// AuthorizeReturnRoute re-authorizes Command and Investigate return routes and embedded
// Incident, Task, or Case identifiers without transferring permissions between products.
func (a *CommandInvestigateReturnAuthorizer) AuthorizeReturnRoute(ctx context.Context, req contextenvelope.ReturnRouteAuthRequest) (contextenvelope.ReturnRouteAuthDecision, error) {
	if a == nil || ctx == nil || ctx.Err() != nil || a.auth == nil {
		return contextenvelope.ReturnRouteAuthDecision{Allowed: false}, nil
	}
	if !validScopeRef(a.principal) || !validScopeRef(req.TenantRef) || !validScopeRef(req.EnvironmentRef) {
		return contextenvelope.ReturnRouteAuthDecision{Allowed: false}, nil
	}
	if a.tenant != req.TenantRef || a.env != req.EnvironmentRef {
		return contextenvelope.ReturnRouteAuthDecision{Allowed: false}, nil
	}
	if scopeOK, err := a.auth.AuthorizeScope(ctx, a.principal, req.TenantRef, req.EnvironmentRef); err != nil || !scopeOK {
		return contextenvelope.ReturnRouteAuthDecision{Allowed: false}, nil
	}

	switch req.ProductRoot {
	case "case-timeline":
		hasCaseRead, err := a.auth.HasPermission(ctx, a.principal, req.TenantRef, req.EnvironmentRef, queue.PermInvestigateCaseRead)
		if err != nil || !hasCaseRead || len(req.EmbeddedObjectRefs) != 0 {
			return contextenvelope.ReturnRouteAuthDecision{Allowed: false}, nil
		}
		return contextenvelope.ReturnRouteAuthDecision{Allowed: true}, nil

	case "command":
		switch req.Collection {
		case "work-queue":
			if len(req.EmbeddedObjectRefs) == 0 && a.canReadWorkQueue(ctx, req.TenantRef, req.EnvironmentRef) {
				return contextenvelope.ReturnRouteAuthDecision{Allowed: true}, nil
			}
			return contextenvelope.ReturnRouteAuthDecision{Allowed: false, SafeFallbackRoute: a.safeCommandFallback(ctx, req.TenantRef, req.EnvironmentRef)}, nil
		case "incident-detail":
			if len(req.EmbeddedObjectRefs) == 0 {
				ok, err := a.auth.HasPermission(ctx, a.principal, req.TenantRef, req.EnvironmentRef, queue.PermIncidentRead)
				if err == nil && ok {
					return contextenvelope.ReturnRouteAuthDecision{Allowed: true}, nil
				}
			}
			return contextenvelope.ReturnRouteAuthDecision{Allowed: false, SafeFallbackRoute: a.safeCommandFallback(ctx, req.TenantRef, req.EnvironmentRef)}, nil
		case "incidents":
			if len(req.EmbeddedObjectRefs) == 0 {
				ok, err := a.auth.HasPermission(ctx, a.principal, req.TenantRef, req.EnvironmentRef, queue.PermIncidentRead)
				if err == nil && ok {
					return contextenvelope.ReturnRouteAuthDecision{Allowed: true}, nil
				}
				return contextenvelope.ReturnRouteAuthDecision{Allowed: false, SafeFallbackRoute: a.safeCommandFallback(ctx, req.TenantRef, req.EnvironmentRef)}, nil
			}
			if len(req.EmbeddedObjectRefs) != 1 || a.owner == nil || a.store == nil {
				return contextenvelope.ReturnRouteAuthDecision{Allowed: false, SafeFallbackRoute: a.safeCommandFallback(ctx, req.TenantRef, req.EnvironmentRef)}, nil
			}
			ok, err := a.owner.CanRead(ctx, a.principal, req.TenantRef, req.EnvironmentRef, queue.Incident, req.EmbeddedObjectRefs[0])
			if err != nil || !ok {
				return contextenvelope.ReturnRouteAuthDecision{Allowed: false, SafeFallbackRoute: a.safeCommandFallback(ctx, req.TenantRef, req.EnvironmentRef)}, nil
			}
			if _, exists := a.store.GetIncident(req.TenantRef, req.EnvironmentRef, req.EmbeddedObjectRefs[0]); !exists {
				return contextenvelope.ReturnRouteAuthDecision{Allowed: false, SafeFallbackRoute: a.safeCommandFallback(ctx, req.TenantRef, req.EnvironmentRef)}, nil
			}
			return contextenvelope.ReturnRouteAuthDecision{Allowed: true}, nil
		case "tasks":
			if len(req.EmbeddedObjectRefs) == 0 {
				ok, err := a.auth.HasPermission(ctx, a.principal, req.TenantRef, req.EnvironmentRef, queue.PermCommandRead)
				if err == nil && ok {
					return contextenvelope.ReturnRouteAuthDecision{Allowed: true}, nil
				}
				return contextenvelope.ReturnRouteAuthDecision{Allowed: false}, nil
			}
			if len(req.EmbeddedObjectRefs) != 1 || a.owner == nil || a.store == nil {
				return contextenvelope.ReturnRouteAuthDecision{Allowed: false, SafeFallbackRoute: a.safeCommandFallback(ctx, req.TenantRef, req.EnvironmentRef)}, nil
			}
			ok, err := a.owner.CanRead(ctx, a.principal, req.TenantRef, req.EnvironmentRef, queue.Task, req.EmbeddedObjectRefs[0])
			if err != nil || !ok {
				return contextenvelope.ReturnRouteAuthDecision{Allowed: false, SafeFallbackRoute: a.safeCommandFallback(ctx, req.TenantRef, req.EnvironmentRef)}, nil
			}
			if _, exists := a.store.GetTask(req.TenantRef, req.EnvironmentRef, req.EmbeddedObjectRefs[0]); !exists {
				return contextenvelope.ReturnRouteAuthDecision{Allowed: false, SafeFallbackRoute: a.safeCommandFallback(ctx, req.TenantRef, req.EnvironmentRef)}, nil
			}
			return contextenvelope.ReturnRouteAuthDecision{Allowed: true}, nil
		case "bulk", "escalations":
			if len(req.EmbeddedObjectRefs) == 0 {
				ok, err := a.auth.HasPermission(ctx, a.principal, req.TenantRef, req.EnvironmentRef, queue.PermCommandRead)
				if err == nil && ok {
					return contextenvelope.ReturnRouteAuthDecision{Allowed: true}, nil
				}
			}
			return contextenvelope.ReturnRouteAuthDecision{Allowed: false, SafeFallbackRoute: a.safeCommandFallback(ctx, req.TenantRef, req.EnvironmentRef)}, nil
		default:
			return contextenvelope.ReturnRouteAuthDecision{Allowed: false, SafeFallbackRoute: a.safeCommandFallback(ctx, req.TenantRef, req.EnvironmentRef)}, nil
		}

	case "investigate":
		hasCaseRead, err := a.auth.HasPermission(ctx, a.principal, req.TenantRef, req.EnvironmentRef, queue.PermInvestigateCaseRead)
		if err != nil || !hasCaseRead {
			return contextenvelope.ReturnRouteAuthDecision{Allowed: false}, nil
		}
		switch req.Collection {
		case "timeline":
			hasTLRead, err := a.auth.HasPermission(ctx, a.principal, req.TenantRef, req.EnvironmentRef, "perm.shared-capabilities.timeline-entry.read")
			if err != nil || !hasTLRead {
				return contextenvelope.ReturnRouteAuthDecision{Allowed: false, SafeFallbackRoute: "/investigate/cases"}, nil
			}
			if len(req.EmbeddedObjectRefs) == 0 {
				return contextenvelope.ReturnRouteAuthDecision{Allowed: true}, nil
			}
			return contextenvelope.ReturnRouteAuthDecision{Allowed: false, SafeFallbackRoute: "/investigate/timeline"}, nil
		case "cases":
			if len(req.EmbeddedObjectRefs) == 0 {
				return contextenvelope.ReturnRouteAuthDecision{Allowed: true}, nil
			}
			if len(req.EmbeddedObjectRefs) != 1 || a.cases == nil {
				return contextenvelope.ReturnRouteAuthDecision{Allowed: false, SafeFallbackRoute: "/investigate/cases"}, nil
			}
			verdict, err := a.cases.AuthorizeCaseRead(ctx, timeline.PrincipalIdentity{
				ActorRef:       a.principal,
				TenantRef:      req.TenantRef,
				EnvironmentRef: req.EnvironmentRef,
			}, req.EmbeddedObjectRefs[0])
			if err != nil || verdict != "allow" {
				return contextenvelope.ReturnRouteAuthDecision{Allowed: false, SafeFallbackRoute: "/investigate/cases"}, nil
			}
			return contextenvelope.ReturnRouteAuthDecision{Allowed: true}, nil
		default:
			return contextenvelope.ReturnRouteAuthDecision{Allowed: false, SafeFallbackRoute: "/investigate/cases"}, nil
		}

	default:
		return contextenvelope.ReturnRouteAuthDecision{Allowed: false}, nil
	}
}

// ProjectCommandContext computes destination authorization, freshness, environment compatibility,
// and return-route authorization strictly server-side via WorkspaceCommandAuthorizer & RouteRegistry (CTX-01 / CTX-02).
func (w *CommandInvestigateWorkspace) ProjectCommandContext(
	ctx context.Context,
	principal, tenant, env string,
	in contextenvelope.Input,
) contextenvelope.Result {
	if w == nil {
		return contextenvelope.ProjectAuthorized(ctx, in, nil)
	}
	authz := NewCommandInvestigateReturnAuthorizer(principal, tenant, env, w.Auth, w.CommandStore, w.CommandOwner, w.CaseBridge)
	return contextenvelope.ProjectServerAuthorized(ctx, in, authz, authz, commandInvestigateRegistry)
}

// EvaluateCommandReturn re-authorizes a projected Context Envelope on return navigation,
// preserving deterministic tenant/environment drift reasons while enforcing live
// WorkspaceCommandAuthorizer scope & route permissions fail-closed (CTX-01..03).
func (w *CommandInvestigateWorkspace) EvaluateCommandReturn(
	ctx context.Context,
	principal, tenant, env string,
	authorizedTenants, authorizedEnvs []string,
	envelope contextenvelope.Result,
) contextenvelope.ReturnEvaluation {
	if w == nil || w.Auth == nil {
		return contextenvelope.EvaluateReturn(ctx, envelope, contextenvelope.ReturnScope{}, nil)
	}
	authz := NewCommandInvestigateReturnAuthorizer(principal, tenant, env, w.Auth, w.CommandStore, w.CommandOwner, w.CaseBridge)
	scope := contextenvelope.ReturnScope{
		TenantRef:              tenant,
		EnvironmentRef:         env,
		AuthorizedTenants:      append([]string(nil), authorizedTenants...),
		AuthorizedEnvironments: append([]string(nil), authorizedEnvs...),
	}
	return contextenvelope.EvaluateReturn(ctx, envelope, scope, authz)
}

func isValidWorkQueueView(v string) bool {
	for _, sv := range queue.SystemViews {
		if string(sv) == v {
			return true
		}
	}
	return false
}

func isValidWorkQueueSelection(sel string) bool {
	kind, id, ok := strings.Cut(sel, ":")
	if !ok || (kind != string(queue.Incident) && kind != string(queue.Task)) {
		return false
	}
	return validScopeRef(id) && !strings.Contains(id, ":")
}

func isValidQueueCursor(cursor string) bool {
	if cursor == "" || len(cursor) > 256 {
		return false
	}
	for i := 0; i < len(cursor); i++ {
		c := cursor[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

// BuildWorkQueueReturnURL composes a safe, presentation-only /command/work-queue return URL
// guaranteed to satisfy workqueue.NewHTTPHandler's strict query grammar, preserving ONLY validated
// view/status/owner/sort presentation parameters when the context-envelope return evaluation succeeded
// without scrubbing. Object-bearing `selected` tokens are NEVER injected here without live authorization;
// callers preserving object selection MUST use CommandInvestigateWorkspace.BuildAuthorizedWorkQueueReturnURL (CTX-03).
func BuildWorkQueueReturnURL(eval contextenvelope.ReturnEvaluation, view, status, owner, sortBy, _ string) string {
	if !eval.Allowed || eval.Scrubbed {
		return eval.ReturnOrigin
	}
	if eval.ReturnOrigin != "/command/work-queue" {
		return eval.ReturnOrigin
	}
	q := url.Values{}
	if isValidWorkQueueView(view) {
		q.Set("view", view)
	}
	if len(status) <= 64 && validScopeRef(status) {
		q.Set("status", status)
	}
	if validScopeRef(owner) {
		q.Set("owner", owner)
	}
	if sortBy == "newest" || sortBy == "oldest" {
		q.Set("sort", sortBy)
	}
	if len(q) == 0 {
		return eval.ReturnOrigin
	}
	return eval.ReturnOrigin + "?" + q.Encode()
}

// BuildAuthorizedWorkQueueReturnURL re-verifies LIVE object read authorization and store existence
// on any selected Incident/Task before building a /command/work-queue return URL (CTX-03 / CMD-12).
// If selected has been revoked or deleted, selected is cleanly stripped rather than reinjected.
// Validated view, status, owner, group, sort, and page restoration (restore=1 + #selected-context
// focus anchor when selected is authorized and no cursor is set, or cursor otherwise) are preserved.
func (w *CommandInvestigateWorkspace) BuildAuthorizedWorkQueueReturnURL(
	ctx context.Context,
	principal, tenant, env string,
	eval contextenvelope.ReturnEvaluation,
	view, status, ownerFilter, group, sortBy, cursor, selected string,
) string {
	if w == nil || ctx == nil || ctx.Err() != nil || !eval.Allowed || eval.Scrubbed || eval.ReturnOrigin != "/command/work-queue" {
		return eval.ReturnOrigin
	}
	q := url.Values{}
	if isValidWorkQueueView(view) {
		q.Set("view", view)
	}
	if len(status) <= 64 && validScopeRef(status) {
		q.Set("status", status)
	}
	if validScopeRef(ownerFilter) {
		q.Set("owner", ownerFilter)
	}
	if group == "type" || group == "status" {
		q.Set("group", group)
	}
	if sortBy == "newest" || sortBy == "oldest" {
		q.Set("sort", sortBy)
	}
	selAuthorized := false
	if isValidWorkQueueSelection(selected) && w.CommandOwner != nil && w.CommandStore != nil {
		kindStr, id, _ := strings.Cut(selected, ":")
		k := queue.Kind(kindStr)
		okRead, err := w.CommandOwner.CanRead(ctx, principal, tenant, env, k, id)
		if err == nil && okRead {
			exists := false
			if k == queue.Incident {
				_, exists = w.CommandStore.GetIncident(tenant, env, id)
			} else if k == queue.Task {
				_, exists = w.CommandStore.GetTask(tenant, env, id)
			}
			if exists {
				selAuthorized = true
				q.Set("selected", selected)
			}
		}
	}
	if selAuthorized && cursor == "" && (view == "" || isValidWorkQueueView(view)) {
		// Compatible view check so restore=1 never triggers 400 on cross-kind view.
		kindStr, _, _ := strings.Cut(selected, ":")
		compatible := view == "" || view == string(queue.All) ||
			(kindStr == string(queue.Incident) && view != string(queue.Tasks)) ||
			(kindStr == string(queue.Task) && view != string(queue.Incidents))
		if compatible {
			if view == "" {
				if kindStr == string(queue.Incident) {
					q.Set("view", string(queue.Incidents))
				} else {
					q.Set("view", string(queue.Tasks))
				}
			}
			q.Set("restore", "1")
		}
	} else if isValidQueueCursor(cursor) {
		q.Set("cursor", cursor)
	}
	if len(q) == 0 {
		return eval.ReturnOrigin
	}
	out := eval.ReturnOrigin + "?" + q.Encode()
	if selAuthorized {
		out += "#selected-context"
	}
	return out
}
