package inspectionhost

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
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	contextenvelope "github.com/tobianahillel-afk/cmdr/product-runtime/context-envelope"
	inspection "github.com/tobianahillel-afk/cmdr/product-runtime/event-inspection"
	eventsearch "github.com/tobianahillel-afk/cmdr/product-runtime/event-search"
)

const maxInspectionSessionStoreBytes = 4 << 20

var (
	ErrInspectionUnauthorized = errors.New("inspection session unauthorized")
	ErrInspectionExpired      = errors.New("inspection session expired")
	ErrInspectionStoreCorrupt = errors.New("inspection session store corrupt")
)

// -------------------------------------------------------------------------
// First-Party Server-Side VerifiedSessionResolver (SessionResolver, §49 / CTX-05)
// -------------------------------------------------------------------------

type registeredInspectionSession struct {
	session   Session
	expiresAt time.Time
	revoked   bool
}

type durableInspectionSessionRecord struct {
	TokenSHA256 string    `json:"token_sha256"`
	Session     Session   `json:"session"`
	ExpiresAt   time.Time `json:"expires_at"`
	Revoked     bool      `json:"revoked"`
}

type durableInspectionSessionSnapshot struct {
	SchemaVersion int                              `json:"schema_version"`
	Sessions      []durableInspectionSessionRecord `json:"sessions"`
}

// VerifiedSessionResolver is a first-party, fail-closed server-side SessionResolver.
// Sessions are keyed by SHA-256 token digests, session-to-identity bindings are immutable
// until explicit RotateSession, revoked tokens cannot be resurrected, duplicate or simultaneous
// Authorization/cookie credentials fail closed, and AuthorizedEnvironments is strictly
// validated against resolvedAuthorizedEnvironments without silent synthesis.
//
// Durability contract (CTX-05):
// - NewVerifiedSessionResolver() is strictly process-ephemeral (in-memory only; revocations do NOT survive restart).
// - NewDurableVerifiedSessionResolver(path) atomically persists SHA-256 digests and revocations to disk (0600) so revocations survive restart.
type VerifiedSessionResolver struct {
	mu           sync.RWMutex
	sessions     map[[32]byte]registeredInspectionSession
	localRevoked map[[32]byte]bool
	now          func() time.Time
	storePath    string
}

// NewVerifiedSessionResolver constructs an in-memory, process-ephemeral fail-closed VerifiedSessionResolver.
// Sessions and revocations created on this constructor do NOT survive process restarts; use
// NewDurableVerifiedSessionResolver(path) when restart-durable revocation is required (CTX-05).
func NewVerifiedSessionResolver() *VerifiedSessionResolver {
	return &VerifiedSessionResolver{
		sessions:     make(map[[32]byte]registeredInspectionSession),
		localRevoked: make(map[[32]byte]bool),
		now:          func() time.Time { return time.Now().UTC() },
	}
}

// NewDurableVerifiedSessionResolver opens or initializes a file-backed VerifiedSessionResolver
// storing ONLY SHA-256 token digests, validated scopes, expiries, and permanent revocation flags (0600, atomic write).
func NewDurableVerifiedSessionResolver(path string) (*VerifiedSessionResolver, error) {
	if strings.TrimSpace(path) == "" {
		return nil, ErrInspectionStoreCorrupt
	}
	clean := filepath.Clean(path)
	r := &VerifiedSessionResolver{
		sessions:     make(map[[32]byte]registeredInspectionSession),
		localRevoked: make(map[[32]byte]bool),
		now:          func() time.Time { return time.Now().UTC() },
		storePath:    clean,
	}
	if statInfo, statErr := os.Lstat(filepath.Dir(clean)); statErr == nil && statInfo.IsDir() {
		unlock, err := acquireInspectionFileLock(context.Background(), clean)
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

func (r *VerifiedSessionResolver) lockAndReload(ctx context.Context) (func(), error) {
	r.mu.Lock()
	if r.storePath == "" {
		return func() { r.mu.Unlock() }, nil
	}
	unlockFile, err := acquireInspectionFileLock(ctx, r.storePath)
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
func (r *VerifiedSessionResolver) IsDurable() bool {
	if r == nil {
		return false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.storePath != ""
}

func (r *VerifiedSessionResolver) loadLocked() error {
	cleanPath := filepath.Clean(r.storePath)
	if info, err := os.Lstat(cleanPath); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	} else if !info.Mode().IsRegular() {
		return ErrInspectionStoreCorrupt
	}
	f, err := os.Open(cleanPath) // #nosec G304 -- validated server-configured local regular-file session store path.
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxInspectionSessionStoreBytes+1))
	if err != nil {
		return err
	}
	if len(data) == 0 || len(data) > maxInspectionSessionStoreBytes {
		return ErrInspectionStoreCorrupt
	}
	var snap durableInspectionSessionSnapshot
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&snap); err != nil {
		return fmt.Errorf("%w: %v", ErrInspectionStoreCorrupt, err)
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return fmt.Errorf("%w: trailing data", ErrInspectionStoreCorrupt)
	}
	if snap.SchemaVersion != 1 {
		return fmt.Errorf("%w: unsupported schema_version %d", ErrInspectionStoreCorrupt, snap.SchemaVersion)
	}
	loaded := make(map[[32]byte]registeredInspectionSession, len(snap.Sessions))
	for _, rec := range snap.Sessions {
		rawDigest, err := hex.DecodeString(rec.TokenSHA256)
		if err != nil || len(rawDigest) != 32 {
			return fmt.Errorf("%w: invalid token_sha256", ErrInspectionStoreCorrupt)
		}
		if !validStrictSessionIdent(rec.Session.Principal) || !validStrictSessionIdent(rec.Session.Tenant) ||
			!validStrictSessionIdent(rec.Session.Environment) || rec.ExpiresAt.IsZero() {
			return fmt.Errorf("%w: invalid session scope or expiry", ErrInspectionStoreCorrupt)
		}
		authEnvs, ok := resolvedAuthorizedEnvironments(rec.Session)
		if !ok {
			return fmt.Errorf("%w: invalid authorized_environments", ErrInspectionStoreCorrupt)
		}
		cp := rec.Session
		cp.AuthorizedEnvironments = authEnvs
		var d [32]byte
		copy(d[:], rawDigest)
		if _, dup := loaded[d]; dup {
			return fmt.Errorf("%w: duplicate token digest", ErrInspectionStoreCorrupt)
		}
		loaded[d] = registeredInspectionSession{
			session:   cp,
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

func (r *VerifiedSessionResolver) persistLocked(sessions map[[32]byte]registeredInspectionSession) error {
	if r.storePath == "" {
		return nil
	}
	records := make([]durableInspectionSessionRecord, 0, len(sessions))
	for d, s := range sessions {
		cp := s.session
		cp.AuthorizedEnvironments = append([]string(nil), s.session.AuthorizedEnvironments...)
		records = append(records, durableInspectionSessionRecord{
			TokenSHA256: hex.EncodeToString(d[:]),
			Session:     cp,
			ExpiresAt:   s.expiresAt.UTC(),
			Revoked:     s.revoked,
		})
	}
	sort.Slice(records, func(i, j int) bool { return records[i].TokenSHA256 < records[j].TokenSHA256 })
	payload, err := json.MarshalIndent(durableInspectionSessionSnapshot{
		SchemaVersion: 1,
		Sessions:      records,
	}, "", "  ")
	if err != nil {
		return err
	}
	payload = append(payload, '\n')
	if len(payload) > maxInspectionSessionStoreBytes {
		return ErrInspectionStoreCorrupt
	}
	dir := filepath.Dir(r.storePath)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".cmdr-insp-sessions-*.tmp")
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
	return syncInspectionStoreDir(dir)
}

// WithClock overrides the clock safely under mutex synchronization.
func (r *VerifiedSessionResolver) WithClock(fn func() time.Time) *VerifiedSessionResolver {
	if r != nil && fn != nil {
		r.mu.Lock()
		r.now = fn
		r.mu.Unlock()
	}
	return r
}

func validOpaqueToken(tok string) bool {
	if len(tok) < 8 || len(tok) > 256 || !utf8.ValidString(tok) {
		return false
	}
	for _, c := range tok {
		if unicode.IsControl(c) || unicode.IsSpace(c) {
			return false
		}
	}
	return true
}

// validStrictSessionIdent validates a session Principal, Tenant, or Environment identifier,
// rejecting wildcards ("all", "*", "%") and path-traversal tokens ("/", "\\", "..") (CTX-05 / P2-5).
func validStrictSessionIdent(v string) bool {
	if !validRef(v) || isWildcardScope(v) {
		return false
	}
	if strings.ContainsAny(v, `/\`) || strings.Contains(v, "..") {
		return false
	}
	return true
}

// RegisterSession binds an opaque server-side token to a strictly validated Session scope and expiry.
// Session.AuthorizedEnvironments MUST be non-empty, valid, non-wildcard, and include Session.Environment.
// Reassigning ANY already-registered token (active, expired, or revoked) is permanently forbidden (CTX-05);
// use RotateSession for legitimate session rotation.
func (r *VerifiedSessionResolver) RegisterSession(token string, session Session, expiresAt time.Time) error {
	if r == nil || !validOpaqueToken(token) || !validStrictSessionIdent(session.Principal) ||
		!validStrictSessionIdent(session.Tenant) || !validStrictSessionIdent(session.Environment) || expiresAt.IsZero() {
		return ErrInspectionUnauthorized
	}
	authEnvs, ok := resolvedAuthorizedEnvironments(session)
	if !ok {
		return ErrInspectionUnauthorized
	}
	cp := session
	cp.AuthorizedEnvironments = authEnvs
	digest := sha256.Sum256([]byte(token))
	unlock, err := r.lockAndReload(context.Background())
	if err != nil {
		return err
	}
	defer unlock()
	if _, exists := r.sessions[digest]; exists || r.localRevoked[digest] {
		return ErrInspectionUnauthorized
	}
	next := make(map[[32]byte]registeredInspectionSession, len(r.sessions)+1)
	for k, v := range r.sessions {
		next[k] = v
	}
	next[digest] = registeredInspectionSession{session: cp, expiresAt: expiresAt.UTC()}
	if err := r.persistLocked(next); err != nil {
		return err
	}
	r.sessions = next
	return nil
}

// RotateSession atomically revokes an active, non-expired session token and issues a fresh
// unused token with the strictly validated target Session scope and expiry (CTX-05).
func (r *VerifiedSessionResolver) RotateSession(oldToken, newToken string, session Session, expiresAt time.Time) error {
	if r == nil || !validOpaqueToken(oldToken) || !validOpaqueToken(newToken) || oldToken == newToken ||
		!validStrictSessionIdent(session.Principal) || !validStrictSessionIdent(session.Tenant) ||
		!validStrictSessionIdent(session.Environment) || expiresAt.IsZero() {
		return ErrInspectionUnauthorized
	}
	authEnvs, ok := resolvedAuthorizedEnvironments(session)
	if !ok {
		return ErrInspectionUnauthorized
	}
	cp := session
	cp.AuthorizedEnvironments = authEnvs
	oldDigest := sha256.Sum256([]byte(oldToken))
	newDigest := sha256.Sum256([]byte(newToken))
	unlock, err := r.lockAndReload(context.Background())
	if err != nil {
		return err
	}
	defer unlock()
	prev, exists := r.sessions[oldDigest]
	if !exists || prev.revoked || r.localRevoked[oldDigest] {
		return ErrInspectionUnauthorized
	}
	if !r.now().UTC().Before(prev.expiresAt) {
		return ErrInspectionExpired
	}
	// CTX-05 (P2-5): Session rotation MUST preserve immutable (Principal, Tenant) identity binding.
	if cp.Principal != prev.session.Principal || cp.Tenant != prev.session.Tenant {
		return ErrInspectionUnauthorized
	}
	if _, used := r.sessions[newDigest]; used || r.localRevoked[newDigest] {
		return ErrInspectionUnauthorized
	}
	next := make(map[[32]byte]registeredInspectionSession, len(r.sessions)+1)
	for k, v := range r.sessions {
		next[k] = v
	}
	prev.revoked = true
	next[oldDigest] = prev
	next[newDigest] = registeredInspectionSession{session: cp, expiresAt: expiresAt.UTC()}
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

// RevokeSession immediately and permanently revokes a registered session token.
// In-memory revocation is always applied fail-closed even if durable persistence fails (Codex P1).
func (r *VerifiedSessionResolver) RevokeSession(token string) {
	_ = r.RevokeSessionErr(token)
}

// RevokeSessionErr immediately and permanently revokes a registered session token,
// returning any durable persistence error if backed by disk. The in-memory revocation is always
// committed first so a persistence error can never leave a revoked session active in-process (Codex P1).
func (r *VerifiedSessionResolver) RevokeSessionErr(token string) error {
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
		unlockFile, lockErr := acquireInspectionFileLock(context.Background(), r.storePath)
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
	next := make(map[[32]byte]registeredInspectionSession, len(r.sessions))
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

// extractToken enforces an unambiguous single-channel credential contract (CTX-05):
// duplicate Authorization headers, duplicate cmdr_session cookies, or simultaneous Authorization + cmdr_session
// cookie credentials ALWAYS fail closed.
func extractToken(req *http.Request) string {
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
			if validOpaqueToken(tok) {
				return tok
			}
		}
		return ""
	}
	if cookieMatches == 1 && validOpaqueToken(sessionCookie) {
		return sessionCookie
	}
	return ""
}

// ResolveInspectionSession implements SessionResolver fail-closed.
func (r *VerifiedSessionResolver) ResolveInspectionSession(req *http.Request) (context.Context, Session, error) {
	if r == nil || req == nil || req.Context() == nil || req.Context().Err() != nil {
		return nil, Session{}, ErrInspectionUnauthorized
	}
	tok := extractToken(req)
	if tok == "" {
		return nil, Session{}, ErrInspectionUnauthorized
	}
	digest := sha256.Sum256([]byte(tok))
	var entry registeredInspectionSession
	var ok bool
	var locallyRevoked bool
	var nowFn func() time.Time
	if r.storePath != "" {
		unlock, err := r.lockAndReload(req.Context())
		if err != nil {
			return nil, Session{}, ErrInspectionUnauthorized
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
		return nil, Session{}, ErrInspectionUnauthorized
	}
	if !nowFn().UTC().Before(entry.expiresAt) {
		return nil, Session{}, ErrInspectionExpired
	}
	cp := entry.session
	cp.AuthorizedEnvironments = append([]string(nil), entry.session.AuthorizedEnvironments...)
	return req.Context(), cp, nil
}

// -------------------------------------------------------------------------
// First-Party CanonicalInspectionAccessPolicy
// Implements SearchResultAccessPolicy, TelemetryAccessPolicy, PivotAuthorizer (§49)
// Uses ONLY canonical catalog permissions (0 invented perm.* IDs, CAP-SET-004 §21).
// -------------------------------------------------------------------------

type policyPrincipalKey struct {
	principal string
	tenant    string
	env       string
}

type policySourceKey struct {
	principal string
	tenant    string
	env       string
	source    string
}

// CanonicalInspectionAccessPolicy provides live, revocable, tenant- and environment-isolated
// authorization using canonical catalog permissions (eventsearch.PermissionSearchJobRead,
// eventsearch.PermissionTelemetryRead, eventsearch.PermissionQueryRead, eventsearch.PermissionSearchExecute)
// paired with host-owned raw/rendered/pivot access controls and classified-field redactions.
type CanonicalInspectionAccessPolicy struct {
	mu           sync.RWMutex
	perms        map[policyPrincipalKey]map[string]bool
	rawAccess    map[policyPrincipalKey]bool
	renderAccess map[policyPrincipalKey]bool
	pivotAccess  map[policyPrincipalKey]bool
	sources      map[policySourceKey]bool
	redacted     map[policySourceKey]map[string]bool
}

// NewCanonicalInspectionAccessPolicy creates a fail-closed CanonicalInspectionAccessPolicy.
func NewCanonicalInspectionAccessPolicy() *CanonicalInspectionAccessPolicy {
	return &CanonicalInspectionAccessPolicy{
		perms:        make(map[policyPrincipalKey]map[string]bool),
		rawAccess:    make(map[policyPrincipalKey]bool),
		renderAccess: make(map[policyPrincipalKey]bool),
		pivotAccess:  make(map[policyPrincipalKey]bool),
		sources:      make(map[policySourceKey]bool),
		redacted:     make(map[policySourceKey]map[string]bool),
	}
}

// Grant grants one or more canonical catalog permissions in (principal, tenant, env).
func (p *CanonicalInspectionAccessPolicy) Grant(principal, tenant, env string, perms ...string) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	k := policyPrincipalKey{principal: principal, tenant: tenant, env: env}
	if p.perms[k] == nil {
		p.perms[k] = make(map[string]bool)
	}
	for _, perm := range perms {
		p.perms[k][perm] = true
	}
}

// RevokePermission revokes a canonical catalog permission in (principal, tenant, env).
func (p *CanonicalInspectionAccessPolicy) RevokePermission(principal, tenant, env, perm string) {
	if p == nil {
		return
	}
	p.mu.Lock()
	k := policyPrincipalKey{principal: principal, tenant: tenant, env: env}
	if p.perms[k] != nil {
		delete(p.perms[k], perm)
	}
	p.mu.Unlock()
}

// AllowRawAccess grants host-owned raw telemetry payload visibility (paired with PermissionTelemetryRead).
func (p *CanonicalInspectionAccessPolicy) AllowRawAccess(principal, tenant, env string) {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.rawAccess[policyPrincipalKey{principal: principal, tenant: tenant, env: env}] = true
	p.mu.Unlock()
}

// RevokeRawAccess revokes host-owned raw telemetry payload visibility.
func (p *CanonicalInspectionAccessPolicy) RevokeRawAccess(principal, tenant, env string) {
	if p == nil {
		return
	}
	p.mu.Lock()
	delete(p.rawAccess, policyPrincipalKey{principal: principal, tenant: tenant, env: env})
	p.mu.Unlock()
}

// AllowRenderedAccess grants host-owned rendered telemetry payload visibility (paired with PermissionTelemetryRead).
func (p *CanonicalInspectionAccessPolicy) AllowRenderedAccess(principal, tenant, env string) {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.renderAccess[policyPrincipalKey{principal: principal, tenant: tenant, env: env}] = true
	p.mu.Unlock()
}

// RevokeRenderedAccess revokes host-owned rendered telemetry payload visibility.
func (p *CanonicalInspectionAccessPolicy) RevokeRenderedAccess(principal, tenant, env string) {
	if p == nil {
		return
	}
	p.mu.Lock()
	delete(p.renderAccess, policyPrincipalKey{principal: principal, tenant: tenant, env: env})
	p.mu.Unlock()
}

// AllowPivotDraft grants host-owned pivot-draft creation (paired with canonical Search/Query permission).
func (p *CanonicalInspectionAccessPolicy) AllowPivotDraft(principal, tenant, env string) {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.pivotAccess[policyPrincipalKey{principal: principal, tenant: tenant, env: env}] = true
	p.mu.Unlock()
}

// RevokePivotDraft revokes host-owned pivot-draft creation.
func (p *CanonicalInspectionAccessPolicy) RevokePivotDraft(principal, tenant, env string) {
	if p == nil {
		return
	}
	p.mu.Lock()
	delete(p.pivotAccess, policyPrincipalKey{principal: principal, tenant: tenant, env: env})
	p.mu.Unlock()
}

// AllowSource grants read access to a specific telemetry source in (principal, tenant, env).
func (p *CanonicalInspectionAccessPolicy) AllowSource(principal, tenant, env, source string) {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.sources[policySourceKey{principal: principal, tenant: tenant, env: env, source: source}] = true
	p.mu.Unlock()
}

// RevokeSource revokes access to a specific telemetry source in (principal, tenant, env).
func (p *CanonicalInspectionAccessPolicy) RevokeSource(principal, tenant, env, source string) {
	if p == nil {
		return
	}
	p.mu.Lock()
	delete(p.sources, policySourceKey{principal: principal, tenant: tenant, env: env, source: source})
	p.mu.Unlock()
}

// SetRedactedFields configures server-owned classified fields that must be redacted (and blocked from pivot).
func (p *CanonicalInspectionAccessPolicy) SetRedactedFields(principal, tenant, env, source string, fields ...string) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	k := policySourceKey{principal: principal, tenant: tenant, env: env, source: source}
	if len(fields) == 0 {
		delete(p.redacted, k)
		return
	}
	m := make(map[string]bool, len(fields))
	for _, f := range fields {
		m[f] = true
	}
	p.redacted[k] = m
}

func (p *CanonicalInspectionAccessPolicy) hasPermLocked(principal, tenant, env, perm string) bool {
	return p.perms[policyPrincipalKey{principal: principal, tenant: tenant, env: env}][perm]
}

// CanReadSearchJobSource implements SearchResultAccessPolicy fail-closed using canonical PermissionSearchJobRead.
func (p *CanonicalInspectionAccessPolicy) CanReadSearchJobSource(ctx context.Context, session Session, jobID, source string) (bool, error) {
	if p == nil || ctx == nil || ctx.Err() != nil || !validRef(jobID) || !validRef(source) {
		return false, nil
	}
	if _, ok := resolvedAuthorizedEnvironments(session); !ok {
		return false, nil
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	if !p.hasPermLocked(session.Principal, session.Tenant, session.Environment, eventsearch.PermissionSearchJobRead) {
		return false, nil
	}
	return p.sources[policySourceKey{principal: session.Principal, tenant: session.Tenant, env: session.Environment, source: source}], nil
}

// EvaluateTelemetryAccess implements TelemetryAccessPolicy with canonical PermissionTelemetryRead,
// independent raw/rendered policy grants, and classified field redactions.
func (p *CanonicalInspectionAccessPolicy) EvaluateTelemetryAccess(ctx context.Context, session Session, source, eventRef string) (TelemetryAccessDecision, error) {
	if p == nil || ctx == nil || ctx.Err() != nil || !validRef(source) || !validRef(eventRef) {
		return TelemetryAccessDecision{Allowed: false}, nil
	}
	if _, ok := resolvedAuthorizedEnvironments(session); !ok {
		return TelemetryAccessDecision{Allowed: false}, nil
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	pk := policyPrincipalKey{principal: session.Principal, tenant: session.Tenant, env: session.Environment}
	if !p.hasPermLocked(session.Principal, session.Tenant, session.Environment, eventsearch.PermissionTelemetryRead) {
		return TelemetryAccessDecision{Allowed: false}, nil
	}
	sk := policySourceKey{principal: session.Principal, tenant: session.Tenant, env: session.Environment, source: source}
	if !p.sources[sk] {
		return TelemetryAccessDecision{Allowed: false}, nil
	}
	rawDec := inspection.AccessDeny
	if p.rawAccess[pk] {
		rawDec = inspection.AccessAllow
	}
	renderDec := inspection.AccessDeny
	if p.renderAccess[pk] {
		renderDec = inspection.AccessAllow
	}
	var redacted map[string]bool
	if srcRedacted := p.redacted[sk]; len(srcRedacted) > 0 {
		redacted = make(map[string]bool, len(srcRedacted))
		for f, on := range srcRedacted {
			redacted[f] = on
		}
	}
	return TelemetryAccessDecision{
		Allowed:        true,
		RawDecision:    rawDec,
		RenderDecision: renderDec,
		RedactedFields: redacted,
	}, nil
}

// CanDraftPivot implements PivotAuthorizer independently from telemetry-event.read: requires
// explicit AllowPivotDraft AND canonical Query/Search permission, and blocks redacted fields.
func (p *CanonicalInspectionAccessPolicy) CanDraftPivot(ctx context.Context, session Session, req Request, field, _ string) (bool, error) {
	if p == nil || ctx == nil || ctx.Err() != nil || !validField(field) {
		return false, nil
	}
	if session.Tenant != req.TenantRef || session.Environment != req.EnvironmentRef {
		return false, nil
	}
	if _, ok := resolvedAuthorizedEnvironments(session); !ok {
		return false, nil
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	pk := policyPrincipalKey{principal: session.Principal, tenant: session.Tenant, env: session.Environment}
	if !p.pivotAccess[pk] {
		return false, nil
	}
	if !p.hasPermLocked(session.Principal, session.Tenant, session.Environment, eventsearch.PermissionSearchExecute) &&
		!p.hasPermLocked(session.Principal, session.Tenant, session.Environment, eventsearch.PermissionQueryRead) {
		return false, nil
	}
	sk := policySourceKey{principal: session.Principal, tenant: session.Tenant, env: session.Environment, source: req.SourceHint}
	if !p.sources[sk] || isFieldRedactedCI(p.redacted[sk], field) {
		return false, nil
	}
	return true, nil
}

// HasPermission reports whether principal holds perm in (tenant, env) live.
func (p *CanonicalInspectionAccessPolicy) HasPermission(principal, tenant, env, perm string) bool {
	if p == nil || !validRef(principal) || !validRef(tenant) || !validRef(env) || strings.TrimSpace(perm) == "" {
		return false
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.hasPermLocked(principal, tenant, env, perm)
}

// GrantedPermissions returns a sorted snapshot of live canonical permissions held by principal in (tenant, env).
func (p *CanonicalInspectionAccessPolicy) GrantedPermissions(principal, tenant, env string) []string {
	if p == nil {
		return nil
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	m := p.perms[policyPrincipalKey{principal: principal, tenant: tenant, env: env}]
	out := make([]string, 0, len(m))
	for perm, on := range m {
		if on {
			out = append(out, perm)
		}
	}
	sort.Strings(out)
	return out
}

// AuthorizedSources returns a sorted snapshot of live sources granted to principal in (tenant, env).
func (p *CanonicalInspectionAccessPolicy) AuthorizedSources(principal, tenant, env string) []string {
	if p == nil {
		return nil
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	out := make([]string, 0)
	for k, on := range p.sources {
		if on && k.principal == principal && k.tenant == tenant && k.env == env {
			out = append(out, k.source)
		}
	}
	sort.Strings(out)
	return out
}

// EvaluateTelemetryRead implements eventsearch.TelemetryReadPolicy directly so Event Search,
// aggregations, Event Inspector, and Pivot share ONE canonical live policy authority (INV-S01).
func (p *CanonicalInspectionAccessPolicy) EvaluateTelemetryRead(ctx context.Context, req eventsearch.TelemetryReadRequest) (eventsearch.TelemetryReadDecision, error) {
	if p == nil {
		return eventsearch.TelemetryReadDecision{}, eventsearch.ErrOperationUnauthorized
	}
	if ctx == nil {
		return eventsearch.TelemetryReadDecision{}, context.Canceled
	}
	if ctx.Err() != nil {
		return eventsearch.TelemetryReadDecision{}, ctx.Err()
	}
	if !validStrictSessionIdent(req.ActorRef) || !validStrictSessionIdent(req.TenantRef) || !validStrictSessionIdent(req.EnvironmentRef) {
		return eventsearch.TelemetryReadDecision{}, nil
	}
	if req.Source != "" && (!validRef(req.Source) || isWildcardScope(req.Source)) {
		return eventsearch.TelemetryReadDecision{}, nil
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	pk := policyPrincipalKey{principal: req.ActorRef, tenant: req.TenantRef, env: req.EnvironmentRef}
	canJobRead := p.hasPermLocked(req.ActorRef, req.TenantRef, req.EnvironmentRef, eventsearch.PermissionSearchJobRead)
	canTelRead := p.hasPermLocked(req.ActorRef, req.TenantRef, req.EnvironmentRef, eventsearch.PermissionTelemetryRead)
	if !canTelRead {
		return eventsearch.TelemetryReadDecision{
			Allowed:              false,
			SearchJobReadAllowed: canJobRead,
			TelemetryReadAllowed: false,
		}, nil
	}
	var redacted map[string]bool
	if req.Source != "" {
		sk := policySourceKey{principal: req.ActorRef, tenant: req.TenantRef, env: req.EnvironmentRef, source: req.Source}
		if !p.sources[sk] {
			return eventsearch.TelemetryReadDecision{
				Allowed:              false,
				SearchJobReadAllowed: canJobRead,
				TelemetryReadAllowed: false,
			}, nil
		}
		if srcRedacted := p.redacted[sk]; len(srcRedacted) > 0 {
			redacted = make(map[string]bool, len(srcRedacted))
			for f, on := range srcRedacted {
				if on {
					redacted[f] = true
				}
			}
		}
	}
	redactionsActive := hasActiveRedactions(redacted)
	aggAllowed := canJobRead && canTelRead
	if aggField := strings.TrimSpace(req.AggregateField); aggField != "" && isFieldRedactedCI(redacted, aggField) {
		aggAllowed = false
	}
	return eventsearch.TelemetryReadDecision{
		Allowed:              true,
		SearchJobReadAllowed: canJobRead,
		TelemetryReadAllowed: true,
		RawAllowed:           p.rawAccess[pk] && !redactionsActive,
		RenderedAllowed:      p.renderAccess[pk] && !redactionsActive,
		RawGranted:           p.rawAccess[pk],
		RenderedGranted:      p.renderAccess[pk],
		AggregateAllowed:     aggAllowed,
		RedactedFields:       redacted,
	}, nil
}

// AuthorizeOperation implements eventsearch.OperationAuthorizer against live canonical catalog
// permissions and source allowlists so HTTP Search endpoints and Coordinator enforce one policy (INV-S09).
func (p *CanonicalInspectionAccessPolicy) AuthorizeOperation(ctx context.Context, req eventsearch.OperationAuthRequest) error {
	if p == nil || ctx == nil || ctx.Err() != nil {
		return eventsearch.ErrOperationUnauthorized
	}
	if !validStrictSessionIdent(req.ActorRef) {
		return eventsearch.ErrOperationUnauthorized
	}
	// R2-P1-01 / INV-S11: Allow the exact upfront recovery capability probe (OpJobRecover with both
	// TenantRef and EnvironmentRef empty and zero Sources) iff ActorRef holds PermissionSearchManage
	// in at least one (tenant, env) scope. Per-job recovery STILL enforces exact (tenant, env, sources).
	if req.Operation == eventsearch.OpJobRecover && req.TenantRef == "" && req.EnvironmentRef == "" && len(req.Sources) == 0 {
		p.mu.RLock()
		defer p.mu.RUnlock()
		for k, perms := range p.perms {
			if k.principal == req.ActorRef && perms[eventsearch.PermissionSearchManage] {
				return nil
			}
		}
		return eventsearch.ErrOperationUnauthorized
	}
	if !validStrictSessionIdent(req.TenantRef) || !validStrictSessionIdent(req.EnvironmentRef) {
		return eventsearch.ErrOperationUnauthorized
	}
	var requiredPerm string
	switch req.Operation {
	case eventsearch.OpJobCreate, eventsearch.OpJobStart, eventsearch.OpJobExecute, eventsearch.OpJobRetry:
		requiredPerm = eventsearch.PermissionSearchExecute
	case eventsearch.OpJobCancel, eventsearch.OpJobRecover:
		requiredPerm = eventsearch.PermissionSearchManage
	case eventsearch.OpJobRead:
		requiredPerm = eventsearch.PermissionSearchJobRead
	default:
		return eventsearch.ErrOperationUnauthorized
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	if !p.hasPermLocked(req.ActorRef, req.TenantRef, req.EnvironmentRef, requiredPerm) {
		return eventsearch.ErrOperationUnauthorized
	}
	for _, src := range req.Sources {
		if !validRef(src) || isWildcardScope(src) {
			return eventsearch.ErrOperationUnauthorized
		}
		if !p.sources[policySourceKey{principal: req.ActorRef, tenant: req.TenantRef, env: req.EnvironmentRef, source: src}] {
			return eventsearch.ErrOperationUnauthorized
		}
	}
	return nil
}

// IntersectedInspectionAccessPolicy intersects CanonicalInspectionAccessPolicy with an
// authoritative eventsearch.TelemetryReadPolicy across Search Job inspection, Telemetry Event
// inspection, Pivot drafting, and Inspection actions so Event Search and Event Inspector NEVER
// diverge on redaction, raw/rendered visibility, or source revocation (INV-S01 / Codex P1).
type IntersectedInspectionAccessPolicy struct {
	base       *CanonicalInspectionAccessPolicy
	readPolicy eventsearch.TelemetryReadPolicy
}

// NewIntersectedInspectionAccessPolicy constructs a fail-closed intersection of base and readPolicy.
func NewIntersectedInspectionAccessPolicy(base *CanonicalInspectionAccessPolicy, readPolicy eventsearch.TelemetryReadPolicy) (*IntersectedInspectionAccessPolicy, error) {
	if base == nil || nilAuthority(readPolicy) {
		return nil, errors.New("intersected inspection policy requires non-nil base access policy and canonical telemetry read policy")
	}
	return &IntersectedInspectionAccessPolicy{base: base, readPolicy: readPolicy}, nil
}

// CanReadSearchJobSource requires BOTH base and readPolicy to authorize Search Job & source read live.
func (p *IntersectedInspectionAccessPolicy) CanReadSearchJobSource(ctx context.Context, session Session, jobID, source string) (bool, error) {
	if p == nil || p.base == nil || nilAuthority(p.readPolicy) || ctx == nil || ctx.Err() != nil {
		return false, nil
	}
	ok, err := p.base.CanReadSearchJobSource(ctx, session, jobID, source)
	if err != nil || !ok {
		return false, err
	}
	dec, err := p.readPolicy.EvaluateTelemetryRead(ctx, eventsearch.TelemetryReadRequest{
		ActorRef:       session.Principal,
		TenantRef:      session.Tenant,
		EnvironmentRef: session.Environment,
		JobID:          jobID,
		Source:         source,
	})
	if err != nil || !dec.Allowed || !dec.SearchJobReadAllowed || !dec.TelemetryReadAllowed {
		return false, err
	}
	return true, nil
}

// EvaluateTelemetryAccess intersects base and readPolicy live, unioning all classified-field
// redactions and ensuring redacted fields strip raw/rendered opaque bytes in TelemetryStoreOwner.
func (p *IntersectedInspectionAccessPolicy) EvaluateTelemetryAccess(ctx context.Context, session Session, source, eventRef string) (TelemetryAccessDecision, error) {
	if p == nil || p.base == nil || nilAuthority(p.readPolicy) || ctx == nil || ctx.Err() != nil {
		return TelemetryAccessDecision{Allowed: false}, nil
	}
	baseDec, err := p.base.EvaluateTelemetryAccess(ctx, session, source, eventRef)
	if err != nil || !baseDec.Allowed {
		return TelemetryAccessDecision{Allowed: false}, err
	}
	readDec, err := p.readPolicy.EvaluateTelemetryRead(ctx, eventsearch.TelemetryReadRequest{
		ActorRef:       session.Principal,
		TenantRef:      session.Tenant,
		EnvironmentRef: session.Environment,
		Source:         source,
		EventRef:       eventRef,
	})
	if err != nil || !readDec.Allowed || !readDec.TelemetryReadAllowed {
		return TelemetryAccessDecision{Allowed: false}, err
	}
	var mergedRedacted map[string]bool
	if len(baseDec.RedactedFields) > 0 || len(readDec.RedactedFields) > 0 {
		mergedRedacted = make(map[string]bool, len(baseDec.RedactedFields)+len(readDec.RedactedFields))
		for k, on := range baseDec.RedactedFields {
			if on {
				mergedRedacted[k] = true
			}
		}
		for k, on := range readDec.RedactedFields {
			if on {
				mergedRedacted[k] = true
			}
		}
		if len(mergedRedacted) == 0 {
			mergedRedacted = nil
		}
	}
	// R4-P1-02 / INV-S01: Strict surface intersection without privilege escalation.
	// RawGranted/RenderedGranted carry whether readPolicy granted the inspection surface before
	// opaque payload-byte suppression for active redactions; custom policies leaving them false
	// fall back strictly to RawAllowed/RenderedAllowed.
	readRawSurface := readDec.RawAllowed || readDec.RawGranted
	readRenderSurface := readDec.RenderedAllowed || readDec.RenderedGranted
	rawDec := inspection.AccessDeny
	if baseDec.RawDecision == inspection.AccessAllow && readRawSurface {
		if !hasActiveRedactions(mergedRedacted) || baseDec.RenderDecision == inspection.AccessDeny || !readRenderSurface {
			rawDec = inspection.AccessAllow
		}
	}
	renderDec := inspection.AccessDeny
	if baseDec.RenderDecision == inspection.AccessAllow && readRenderSurface {
		renderDec = inspection.AccessAllow
	}
	return TelemetryAccessDecision{
		Allowed:        true,
		RawDecision:    rawDec,
		RenderDecision: renderDec,
		RedactedFields: mergedRedacted,
	}, nil
}

// CanDraftPivot requires BOTH base and readPolicy to authorize access and blocks any field
// redacted by either policy.
func (p *IntersectedInspectionAccessPolicy) CanDraftPivot(ctx context.Context, session Session, req Request, field, value string) (bool, error) {
	if p == nil || p.base == nil || nilAuthority(p.readPolicy) || ctx == nil || ctx.Err() != nil {
		return false, nil
	}
	ok, err := p.base.CanDraftPivot(ctx, session, req, field, value)
	if err != nil || !ok {
		return false, err
	}
	readDec, err := p.readPolicy.EvaluateTelemetryRead(ctx, eventsearch.TelemetryReadRequest{
		ActorRef:       session.Principal,
		TenantRef:      session.Tenant,
		EnvironmentRef: session.Environment,
		JobID:          req.JobID,
		RunID:          req.RunID,
		Source:         req.SourceHint,
		EventRef:       req.EventRef,
	})
	if err != nil || !readDec.Allowed || !readDec.SearchJobReadAllowed || !readDec.TelemetryReadAllowed {
		return false, err
	}
	if isFieldRedactedCI(readDec.RedactedFields, field) {
		return false, nil
	}
	return true, nil
}

// -------------------------------------------------------------------------
// CAP-SET-004 — Event Inspection Context Envelope Projection & Return Guard
// -------------------------------------------------------------------------

// MountedRoutes returns the exact HTTP routes genuinely mounted by NewUnifiedInvestigateHandlerWithPages
// (CTX-02 / R-15) — never claiming unmounted or foreign product paths.
func MountedRoutes() []contextenvelope.RouteEntry {
	return []contextenvelope.RouteEntry{
		{Path: searchPageRoute, OwnerModule: "event-inspection-host", Product: "investigate", SurfaceKind: contextenvelope.SurfaceMountedHTTP, Methods: []string{"GET"}, AllowedQueryParams: []string{"q", "from", "to", "source", "job_id", "return", "ui_state"}, RequiredPermissions: []string{eventsearch.PermissionSearchExecute, eventsearch.PermissionSearchJobRead}},
		{Path: searchPageSubmitRoute, OwnerModule: "event-inspection-host", Product: "investigate", SurfaceKind: contextenvelope.SurfaceMountedHTTP, Methods: []string{"POST"}, RequiredPermissions: []string{eventsearch.PermissionSearchExecute}},
		{Path: jobsPageRoute, OwnerModule: "event-inspection-host", Product: "investigate", SurfaceKind: contextenvelope.SurfaceMountedHTTP, Methods: []string{"GET"}, AllowObjectSuffix: true, MaxObjectSegments: 1, AllowedQueryParams: []string{"return", "ui_state"}, RequiredPermissions: []string{eventsearch.PermissionSearchJobRead, eventsearch.PermissionTelemetryRead}},
		{Path: route, OwnerModule: "event-inspection-host", Product: "investigate", SurfaceKind: contextenvelope.SurfaceMountedHTTP, Methods: []string{"POST"}, RequiredPermissions: []string{eventsearch.PermissionSearchJobRead, eventsearch.PermissionTelemetryRead}},
		{Path: pivotRoute, OwnerModule: "event-inspection-host", Product: "investigate", SurfaceKind: contextenvelope.SurfaceMountedHTTP, Methods: []string{"POST"}, RequiredPermissions: []string{eventsearch.PermissionSearchJobRead, eventsearch.PermissionTelemetryRead, eventsearch.PermissionSearchExecute}},
		{Path: searchExecuteRoute, OwnerModule: "event-inspection-host", Product: "investigate", SurfaceKind: contextenvelope.SurfaceMountedHTTP, Methods: []string{"POST"}, RequiredPermissions: []string{eventsearch.PermissionSearchExecute}},
		{Path: searchStatusRoute, OwnerModule: "event-inspection-host", Product: "investigate", SurfaceKind: contextenvelope.SurfaceMountedHTTP, Methods: []string{"POST"}, RequiredPermissions: []string{eventsearch.PermissionSearchJobRead}},
		{Path: searchCancelRoute, OwnerModule: "event-inspection-host", Product: "investigate", SurfaceKind: contextenvelope.SurfaceMountedHTTP, Methods: []string{"POST"}, RequiredPermissions: []string{eventsearch.PermissionSearchJobRead, eventsearch.PermissionSearchManage}},
		{Path: searchRetryRoute, OwnerModule: "event-inspection-host", Product: "investigate", SurfaceKind: contextenvelope.SurfaceMountedHTTP, Methods: []string{"POST"}, RequiredPermissions: []string{eventsearch.PermissionSearchJobRead, eventsearch.PermissionSearchExecute}},
		{Path: searchResultsRoute, OwnerModule: "event-inspection-host", Product: "investigate", SurfaceKind: contextenvelope.SurfaceMountedHTTP, Methods: []string{"POST"}, RequiredPermissions: []string{eventsearch.PermissionSearchJobRead, eventsearch.PermissionTelemetryRead}},
		{Path: actionFieldCopyRoute, OwnerModule: "event-inspection-host", Product: "investigate", SurfaceKind: contextenvelope.SurfaceMountedHTTP, Methods: []string{"POST"}, RequiredPermissions: []string{eventsearch.PermissionSearchJobRead, eventsearch.PermissionTelemetryRead}},
		{Path: actionCaseLinkRoute, OwnerModule: "event-inspection-host", Product: "investigate", SurfaceKind: contextenvelope.SurfaceMountedHTTP, Methods: []string{"POST"}, RequiredPermissions: []string{eventsearch.PermissionSearchJobRead, eventsearch.PermissionTelemetryRead, inspection.PermissionCaseManage}},
		{Path: actionArtifactProposalRoute, OwnerModule: "event-inspection-host", Product: "investigate", SurfaceKind: contextenvelope.SurfaceMountedHTTP, Methods: []string{"POST"}, RequiredPermissions: []string{eventsearch.PermissionSearchJobRead, eventsearch.PermissionTelemetryRead, inspection.PermissionArtifactManage}},
		{Path: actionEvidenceCandidateRoute, OwnerModule: "event-inspection-host", Product: "investigate", SurfaceKind: contextenvelope.SurfaceMountedHTTP, Methods: []string{"POST"}, RequiredPermissions: []string{eventsearch.PermissionSearchJobRead, eventsearch.PermissionTelemetryRead, inspection.PermissionEvidenceManage}},
	}
}

// InspectionRouteRegistry binds Event Inspection & Search context-envelope transitions to the
// exact mounted HTTP routes served by NewUnifiedInvestigateHandlerWithPages (CTX-02 / R-15).
func InspectionRouteRegistry() *contextenvelope.RouteRegistry {
	reg, err := contextenvelope.NewRouteRegistry(MountedRoutes()...)
	if err != nil {
		panic("invalid InspectionRouteRegistry: " + err.Error())
	}
	return reg
}

var inspectionRegistry = InspectionRouteRegistry()

type pivotReturnAuthorizer struct {
	session           Session
	req               Request
	search            SearchOwner
	searchPreVerified bool
}

func (a pivotReturnAuthorizer) RouteRegistry() *contextenvelope.RouteRegistry {
	return inspectionRegistry
}

func (a pivotReturnAuthorizer) AuthorizeDestinationContext(ctx context.Context, req contextenvelope.DestinationContextAuthRequest) (contextenvelope.DestinationContextAuthDecision, error) {
	if ctx == nil || ctx.Err() != nil || nilAuthority(a.search) {
		return contextenvelope.DestinationContextAuthDecision{Allowed: false}, nil
	}
	if !validInspectionSessionScope(a.session, req.DestinationTenantRef, req.EnvironmentRef) {
		return contextenvelope.DestinationContextAuthDecision{Allowed: false}, nil
	}
	if strings.ToLower(strings.TrimSpace(req.DestinationProduct)) != "investigate" {
		return contextenvelope.DestinationContextAuthDecision{Allowed: false}, nil
	}
	if !a.searchPreVerified {
		ok, err := a.search.CanInspectSearchResult(ctx, a.session, a.req)
		if err != nil || !ok {
			return contextenvelope.DestinationContextAuthDecision{Allowed: false}, nil
		}
	}
	now := time.Now().UTC()
	exp := now.Add(15 * time.Minute)
	envCompat := req.EnvironmentRef != "" && req.EnvironmentRef == a.session.Environment && req.EnvironmentTenantRef == req.DestinationTenantRef
	return contextenvelope.DestinationContextAuthDecision{
		Allowed:                        true,
		ContextFresh:                   true,
		DestinationRequiresEnvironment: true,
		EnvironmentCompatible:          envCompat,
		IssuedAt:                       &now,
		ExpiresAt:                      &exp,
	}, nil
}

func (a pivotReturnAuthorizer) AuthorizeReturnRoute(ctx context.Context, req contextenvelope.ReturnRouteAuthRequest) (contextenvelope.ReturnRouteAuthDecision, error) {
	if ctx == nil || ctx.Err() != nil || nilAuthority(a.search) || req.EnvironmentRef == "" {
		return contextenvelope.ReturnRouteAuthDecision{Allowed: false}, nil
	}
	if !validInspectionSessionScope(a.session, req.TenantRef, req.EnvironmentRef) {
		return contextenvelope.ReturnRouteAuthDecision{Allowed: false}, nil
	}
	if req.ProductRoot == "investigate" && req.Collection == "event-search" && len(req.EmbeddedObjectRefs) == 0 {
		if a.searchPreVerified {
			return contextenvelope.ReturnRouteAuthDecision{Allowed: true}, nil
		}
		ok, err := a.search.CanInspectSearchResult(ctx, a.session, a.req)
		if err == nil && ok {
			return contextenvelope.ReturnRouteAuthDecision{Allowed: true}, nil
		}
	}
	return contextenvelope.ReturnRouteAuthDecision{Allowed: false}, nil
}

// InspectionReturnRouteAuthorizer implements contextenvelope.ReturnRouteAuthorizer,
// DestinationContextAuthorizer, and RouteRegistryProvider against live CanonicalInspectionAccessPolicy
// permissions (plus optional SearchJobStore & QueryExecutionStore for Search Job returns, CTX-01..03).
type InspectionReturnRouteAuthorizer struct {
	session Session
	policy  *CanonicalInspectionAccessPolicy
	jobs    eventsearch.SearchJobStore
	execs   eventsearch.QueryExecutionStore
	now     func() time.Time
}

// NewInspectionReturnRouteAuthorizer constructs a fail-closed ReturnRouteAuthorizer for Inspection transitions.
func NewInspectionReturnRouteAuthorizer(session Session, policy *CanonicalInspectionAccessPolicy) *InspectionReturnRouteAuthorizer {
	return &InspectionReturnRouteAuthorizer{
		session: session,
		policy:  policy,
		now:     func() time.Time { return time.Now().UTC() },
	}
}

// WithStores attaches durable SearchJobStore and QueryExecutionStore so /investigate/jobs/<id>
// returns re-verify job state, execution binding, TTL expiry, and live source grants (CTX-03).
func (a *InspectionReturnRouteAuthorizer) WithStores(jobs eventsearch.SearchJobStore, execs eventsearch.QueryExecutionStore) *InspectionReturnRouteAuthorizer {
	if a != nil {
		a.jobs = jobs
		a.execs = execs
	}
	return a
}

// RouteRegistry implements contextenvelope.RouteRegistryProvider (CTX-02 / R-15).
func (a *InspectionReturnRouteAuthorizer) RouteRegistry() *contextenvelope.RouteRegistry {
	return inspectionRegistry
}

func validInspectionSessionScope(session Session, tenantRef, envRef string) bool {
	if !validStrictSessionIdent(session.Principal) || !validStrictSessionIdent(session.Tenant) ||
		!validStrictSessionIdent(session.Environment) {
		return false
	}
	if _, ok := resolvedAuthorizedEnvironments(session); !ok {
		return false
	}
	if tenantRef != session.Tenant {
		return false
	}
	if envRef != "" && envRef != session.Environment {
		return false
	}
	return true
}

// AuthorizeDestinationContext computes destination authorization, freshness, and environment
// compatibility strictly server-side from live CanonicalInspectionAccessPolicy (CTX-01).
func (a *InspectionReturnRouteAuthorizer) AuthorizeDestinationContext(ctx context.Context, req contextenvelope.DestinationContextAuthRequest) (contextenvelope.DestinationContextAuthDecision, error) {
	if a == nil || a.policy == nil || ctx == nil || ctx.Err() != nil {
		return contextenvelope.DestinationContextAuthDecision{Allowed: false}, nil
	}
	if !validInspectionSessionScope(a.session, req.DestinationTenantRef, req.EnvironmentRef) {
		return contextenvelope.DestinationContextAuthDecision{Allowed: false}, nil
	}
	destProd := strings.ToLower(strings.TrimSpace(req.DestinationProduct))
	if destProd != "" && destProd != "investigate" {
		return contextenvelope.DestinationContextAuthDecision{Allowed: false}, nil
	}
	a.policy.mu.RLock()
	hasAny := a.policy.hasPermLocked(a.session.Principal, a.session.Tenant, a.session.Environment, eventsearch.PermissionSearchExecute) ||
		a.policy.hasPermLocked(a.session.Principal, a.session.Tenant, a.session.Environment, eventsearch.PermissionSearchJobRead) ||
		a.policy.hasPermLocked(a.session.Principal, a.session.Tenant, a.session.Environment, eventsearch.PermissionTelemetryRead)
	a.policy.mu.RUnlock()
	if !hasAny {
		return contextenvelope.DestinationContextAuthDecision{Allowed: false}, nil
	}
	now := time.Now().UTC()
	if a.now != nil {
		now = a.now().UTC()
	}
	exp := now.Add(15 * time.Minute)
	envCompat := req.EnvironmentRef != "" && req.EnvironmentRef == a.session.Environment && req.EnvironmentTenantRef == req.DestinationTenantRef
	return contextenvelope.DestinationContextAuthDecision{
		Allowed:                        true,
		ContextFresh:                   true,
		DestinationRequiresEnvironment: true,
		EnvironmentCompatible:          envCompat,
		IssuedAt:                       &now,
		ExpiresAt:                      &exp,
	}, nil
}

// AuthorizeReturnRoute re-authorizes Investigate Event Search, Event Inspection, and Search Job routes.
func (a *InspectionReturnRouteAuthorizer) AuthorizeReturnRoute(ctx context.Context, req contextenvelope.ReturnRouteAuthRequest) (contextenvelope.ReturnRouteAuthDecision, error) {
	if a == nil || a.policy == nil || ctx == nil || ctx.Err() != nil || req.EnvironmentRef == "" {
		return contextenvelope.ReturnRouteAuthDecision{Allowed: false}, nil
	}
	if !validInspectionSessionScope(a.session, req.TenantRef, req.EnvironmentRef) || req.ProductRoot != "investigate" {
		return contextenvelope.ReturnRouteAuthDecision{Allowed: false}, nil
	}
	a.policy.mu.RLock()
	canExec := a.policy.hasPermLocked(a.session.Principal, a.session.Tenant, a.session.Environment, eventsearch.PermissionSearchExecute)
	canJobRead := a.policy.hasPermLocked(a.session.Principal, a.session.Tenant, a.session.Environment, eventsearch.PermissionSearchJobRead)
	canManage := a.policy.hasPermLocked(a.session.Principal, a.session.Tenant, a.session.Environment, eventsearch.PermissionSearchManage)
	canEvent := a.policy.hasPermLocked(a.session.Principal, a.session.Tenant, a.session.Environment, eventsearch.PermissionTelemetryRead)
	hasAnySource := false
	for sk, on := range a.policy.sources {
		if on && sk.principal == a.session.Principal && sk.tenant == a.session.Tenant && sk.env == a.session.Environment {
			hasAnySource = true
			break
		}
	}
	a.policy.mu.RUnlock()
	canSearch := canJobRead || canExec

	switch req.Collection {
	case "event-search":
		if len(req.EmbeddedObjectRefs) == 0 && canSearch {
			return contextenvelope.ReturnRouteAuthDecision{Allowed: true}, nil
		}
		if len(req.EmbeddedObjectRefs) == 1 {
			switch req.EmbeddedObjectRefs[0] {
			case "execute":
				if canExec && hasAnySource {
					return contextenvelope.ReturnRouteAuthDecision{Allowed: true}, nil
				}
			case "cancel":
				if canManage && canJobRead && hasAnySource {
					return contextenvelope.ReturnRouteAuthDecision{Allowed: true}, nil
				}
			case "retry":
				if canExec && canJobRead && hasAnySource {
					return contextenvelope.ReturnRouteAuthDecision{Allowed: true}, nil
				}
			case "status":
				if canJobRead && hasAnySource {
					return contextenvelope.ReturnRouteAuthDecision{Allowed: true}, nil
				}
			case "results":
				if canJobRead && canEvent && hasAnySource {
					return contextenvelope.ReturnRouteAuthDecision{Allowed: true}, nil
				}
			}
		}
		if canSearch {
			return contextenvelope.ReturnRouteAuthDecision{Allowed: false, SafeFallbackRoute: "/investigate/event-search"}, nil
		}
		return contextenvelope.ReturnRouteAuthDecision{Allowed: false}, nil
	case "event-inspection":
		if len(req.EmbeddedObjectRefs) == 0 && canJobRead && canEvent && hasAnySource {
			return contextenvelope.ReturnRouteAuthDecision{Allowed: true}, nil
		}
		if canSearch {
			return contextenvelope.ReturnRouteAuthDecision{Allowed: false, SafeFallbackRoute: "/investigate/event-search"}, nil
		}
		return contextenvelope.ReturnRouteAuthDecision{Allowed: false}, nil
	case "jobs":
		// CTX-03: Returning to a Search Job MUST verify BOTH PermissionSearchJobRead AND PermissionTelemetryRead,
		// durable Job state, ExecutionStore binding + non-expired TTL, and live source grants for every source!
		if !canJobRead || !canEvent || !hasAnySource {
			if canSearch {
				return contextenvelope.ReturnRouteAuthDecision{Allowed: false, SafeFallbackRoute: "/investigate/event-search"}, nil
			}
			return contextenvelope.ReturnRouteAuthDecision{Allowed: false}, nil
		}
		if len(req.EmbeddedObjectRefs) == 0 {
			return contextenvelope.ReturnRouteAuthDecision{Allowed: true}, nil
		}
		if len(req.EmbeddedObjectRefs) != 1 || a.jobs == nil || a.execs == nil {
			return contextenvelope.ReturnRouteAuthDecision{Allowed: false, SafeFallbackRoute: "/investigate/event-search"}, nil
		}
		job, err := a.jobs.Get(ctx, req.TenantRef, req.EmbeddedObjectRefs[0])
		if err != nil || job.Provenance.TenantRef != req.TenantRef || job.Provenance.EnvironmentRef != req.EnvironmentRef || len(job.Provenance.Sources) == 0 {
			return contextenvelope.ReturnRouteAuthDecision{Allowed: false, SafeFallbackRoute: "/investigate/event-search"}, nil
		}
		if job.State != eventsearch.JobCompleted && job.State != eventsearch.JobPartial {
			return contextenvelope.ReturnRouteAuthDecision{Allowed: false, SafeFallbackRoute: "/investigate/event-search"}, nil
		}
		execRec, eErr := a.execs.GetExecution(ctx, req.TenantRef, job.RunID)
		now := time.Now().UTC()
		if a.now != nil {
			now = a.now().UTC()
		}
		if eErr != nil || eventsearch.ValidateExecutionBinding(job, execRec) != nil || execRec.ExpiresAt.IsZero() || !now.Before(execRec.ExpiresAt.UTC()) {
			return contextenvelope.ReturnRouteAuthDecision{Allowed: false, SafeFallbackRoute: "/investigate/event-search"}, nil
		}
		a.policy.mu.RLock()
		srcAllowed := true
		for _, src := range job.Provenance.Sources {
			if !a.policy.sources[policySourceKey{principal: a.session.Principal, tenant: req.TenantRef, env: req.EnvironmentRef, source: src}] {
				srcAllowed = false
				break
			}
		}
		if srcAllowed {
			for _, rr := range job.ResultRefs {
				if !a.policy.sources[policySourceKey{principal: a.session.Principal, tenant: req.TenantRef, env: req.EnvironmentRef, source: rr.Source}] {
					srcAllowed = false
					break
				}
			}
		}
		a.policy.mu.RUnlock()
		if !srcAllowed {
			return contextenvelope.ReturnRouteAuthDecision{Allowed: false, SafeFallbackRoute: "/investigate/event-search"}, nil
		}
		return contextenvelope.ReturnRouteAuthDecision{Allowed: true}, nil
	default:
		if canSearch {
			return contextenvelope.ReturnRouteAuthDecision{Allowed: false, SafeFallbackRoute: "/investigate/event-search"}, nil
		}
		return contextenvelope.ReturnRouteAuthDecision{Allowed: false}, nil
	}
}

// ProjectInspectionContext computes destination authorization, freshness, and environment
// compatibility strictly server-side via live CanonicalInspectionAccessPolicy & InspectionRouteRegistry (CTX-01 / CTX-02).
func ProjectInspectionContext(ctx context.Context, session Session, policy *CanonicalInspectionAccessPolicy, in contextenvelope.Input) contextenvelope.Result {
	authz := NewInspectionReturnRouteAuthorizer(session, policy)
	return contextenvelope.ProjectServerAuthorized(ctx, in, authz, authz, inspectionRegistry)
}

// EvaluateInspectionReturn re-authorizes a projected Inspection Context Envelope on return
// strictly using Session.AuthorizedEnvironments and live session tenant/environment validation (CTX-03).
func EvaluateInspectionReturn(ctx context.Context, session Session, policy *CanonicalInspectionAccessPolicy, authorizedTenants []string, envelope contextenvelope.Result) contextenvelope.ReturnEvaluation {
	if policy == nil || !validStrictSessionIdent(session.Principal) || !validStrictSessionIdent(session.Tenant) || !validStrictSessionIdent(session.Environment) {
		return contextenvelope.ReturnEvaluation{
			Allowed: false, Scrubbed: true, Reason: "session-scope-invalid",
			ProtectedRefsVisible: false, TraceMinimalOnly: true,
		}
	}
	scope := contextenvelope.ReturnScope{
		TenantRef:              session.Tenant,
		EnvironmentRef:         session.Environment,
		AuthorizedTenants:      append([]string(nil), authorizedTenants...),
		AuthorizedEnvironments: append([]string(nil), session.AuthorizedEnvironments...),
	}
	return contextenvelope.EvaluateReturn(ctx, envelope, scope, NewInspectionReturnRouteAuthorizer(session, policy))
}
