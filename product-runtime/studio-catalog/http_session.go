package studiocatalog

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	maxStudioHTTPBodyBytes     = 128 << 10
	maxStudioSessionStoreBytes = 4 << 20
)

var (
	// ErrStudioSessionUnauthorized signals missing, malformed, revoked, or conflicting session credentials.
	ErrStudioSessionUnauthorized = errors.New("studio-session-unauthorized")
	// ErrStudioSessionExpired signals an expired session credential.
	ErrStudioSessionExpired = errors.New("studio-session-expired")
)

type studioOfflineCtxKey struct{}

// WithStudioOffline marks a resolved HTTP request context as offline read-only mode.
func WithStudioOffline(ctx context.Context, offline bool) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, studioOfflineCtxKey{}, offline)
}

// IsStudioOffline reports whether the resolved HTTP request context is in offline read-only mode.
func IsStudioOffline(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(studioOfflineCtxKey{}).(bool)
	return v
}

// StudioSessionResolver authenticates an HTTP request strictly server-side and returns
// the verified CMDR Studio AuthContext (never derived from client-supplied query/body/headers).
type StudioSessionResolver interface {
	ResolveStudioSession(r *http.Request) (context.Context, AuthContext, error)
}

type registeredStudioSession struct {
	auth      AuthContext
	expiresAt time.Time
	revoked   bool
}

type durableStudioSessionRecord struct {
	TokenSHA256 string      `json:"token_sha256"`
	Auth        AuthContext `json:"auth"`
	ExpiresAt   time.Time   `json:"expires_at"`
	Revoked     bool        `json:"revoked"`
}

type durableStudioPermissionOverride struct {
	PrincipalID string   `json:"principal_id"`
	TenantID    string   `json:"tenant_id"`
	Revoked     []string `json:"revoked,omitempty"`
	Granted     []string `json:"granted,omitempty"`
}

type durableStudioSessionSnapshot struct {
	SchemaVersion       int                               `json:"schema_version"`
	Sessions            []durableStudioSessionRecord      `json:"sessions"`
	PermissionOverrides []durableStudioPermissionOverride `json:"permission_overrides,omitempty"`
}

type studioPrincipalScopeKey struct {
	principalID string
	tenantID    string
}

// VerifiedStudioSessionResolver is a first-party, fail-closed server-side StudioSessionResolver.
// Sessions are keyed exclusively by SHA-256 token digests, identity bindings are immutable,
// revoked tokens cannot be resurrected, and duplicate or dual Authorization/cookie credentials fail closed.
type VerifiedStudioSessionResolver struct {
	mu                    sync.RWMutex
	sessions              map[[32]byte]registeredStudioSession
	localRevoked          map[[32]byte]bool
	revokedPerms          map[studioPrincipalScopeKey]map[string]bool
	failedLocalRevokedPrm map[studioPrincipalScopeKey]map[string]bool
	grantedPerms          map[studioPrincipalScopeKey]map[string]bool
	offlineOverride       map[studioPrincipalScopeKey]bool
	now                   func() time.Time
	storePath             string
}

// NewVerifiedStudioSessionResolver constructs an in-memory, fail-closed VerifiedStudioSessionResolver.
func NewVerifiedStudioSessionResolver() *VerifiedStudioSessionResolver {
	return &VerifiedStudioSessionResolver{
		sessions:              make(map[[32]byte]registeredStudioSession),
		localRevoked:          make(map[[32]byte]bool),
		revokedPerms:          make(map[studioPrincipalScopeKey]map[string]bool),
		failedLocalRevokedPrm: make(map[studioPrincipalScopeKey]map[string]bool),
		grantedPerms:          make(map[studioPrincipalScopeKey]map[string]bool),
		offlineOverride:       make(map[studioPrincipalScopeKey]bool),
		now:                   func() time.Time { return time.Now().UTC() },
	}
}

// NewDurableVerifiedStudioSessionResolver opens or initializes a file-backed VerifiedStudioSessionResolver
// persisting ONLY SHA-256 token digests, validated AuthContext scopes, expiries, and permanent revocations (0600, atomic).
func NewDurableVerifiedStudioSessionResolver(path string) (*VerifiedStudioSessionResolver, error) {
	if strings.TrimSpace(path) == "" {
		return nil, ErrInvalidIdentifier
	}
	clean := filepath.Clean(path)
	r := NewVerifiedStudioSessionResolver()
	r.storePath = clean
	unlock, err := acquireStudioFileLock(context.Background(), clean)
	if err != nil {
		return nil, err
	}
	defer unlock()
	if err := r.loadLocked(); err != nil {
		return nil, err
	}
	return r, nil
}

// WithClock overrides the resolver clock for deterministic expiry testing.
func (r *VerifiedStudioSessionResolver) WithClock(fn func() time.Time) *VerifiedStudioSessionResolver {
	if r != nil && fn != nil {
		r.mu.Lock()
		r.now = fn
		r.mu.Unlock()
	}
	return r
}

// IsDurable reports whether sessions and revocations persist atomically to disk.
func (r *VerifiedStudioSessionResolver) IsDurable() bool {
	if r == nil {
		return false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.storePath != ""
}

func cloneStudioAuthContext(a AuthContext) AuthContext {
	cp := a
	cp.AuthorizedTenantSet = cloneStringsPreserveEmpty(a.AuthorizedTenantSet)
	cp.AuthorizedEnvironments = cloneStringsPreserveEmpty(a.AuthorizedEnvironments)
	if a.Permissions != nil {
		cp.Permissions = make(map[string]bool, len(a.Permissions))
		for k, v := range a.Permissions {
			cp.Permissions[k] = v
		}
	}
	return cp
}

func validateStudioSessionAuth(auth AuthContext) error {
	if validateStoreIdentifier(auth.PrincipalID, "principal_id") != nil || isWildcardScopeSelector(auth.PrincipalID) {
		return ErrStudioSessionUnauthorized
	}
	if validateStoreIdentifier(auth.TenantID, "tenant_id") != nil || isWildcardScopeSelector(auth.TenantID) {
		return ErrStudioSessionUnauthorized
	}
	if auth.EnvironmentID != "" && (validateStoreIdentifier(auth.EnvironmentID, "environment_id") != nil || isWildcardScopeSelector(auth.EnvironmentID)) {
		return ErrStudioSessionUnauthorized
	}
	if ValidateTenantScope(auth, auth.TenantID, "studio-session") != nil {
		return ErrStudioSessionUnauthorized
	}
	return nil
}

func (r *VerifiedStudioSessionResolver) loadLocked() error {
	if r.storePath == "" {
		return nil
	}
	data, exists, err := readBoundedStudioSnapshot(r.storePath, maxStudioSessionStoreBytes)
	if err != nil {
		return err
	}
	if !exists {
		r.sessions = make(map[[32]byte]registeredStudioSession)
		r.revokedPerms = make(map[studioPrincipalScopeKey]map[string]bool)
		r.grantedPerms = make(map[studioPrincipalScopeKey]map[string]bool)
		return nil
	}
	if len(data) == 0 {
		return fmt.Errorf("%w: truncated empty studio session store", ErrStudioCorruptSnapshot)
	}
	var snap durableStudioSessionSnapshot
	if err := unmarshalStrictStudioJSON(data, &snap); err != nil {
		return fmt.Errorf("%w: %v", ErrStudioCorruptSnapshot, err)
	}
	if snap.SchemaVersion != 1 {
		return fmt.Errorf("%w: unsupported studio session schema_version %d", ErrStudioCorruptSnapshot, snap.SchemaVersion)
	}
	loaded := make(map[[32]byte]registeredStudioSession, len(snap.Sessions))
	for _, rec := range snap.Sessions {
		rawDigest, dErr := hex.DecodeString(rec.TokenSHA256)
		if dErr != nil || len(rawDigest) != 32 || rec.ExpiresAt.IsZero() {
			return fmt.Errorf("%w: invalid studio session digest or expiry", ErrStudioCorruptSnapshot)
		}
		if err := validateStudioSessionAuth(rec.Auth); err != nil {
			return fmt.Errorf("%w: invalid studio session auth scope", ErrStudioCorruptSnapshot)
		}
		var d [32]byte
		copy(d[:], rawDigest)
		if _, dup := loaded[d]; dup {
			return fmt.Errorf("%w: duplicate studio session digest", ErrStudioCorruptSnapshot)
		}
		loaded[d] = registeredStudioSession{
			auth:      cloneStudioAuthContext(rec.Auth),
			expiresAt: rec.ExpiresAt.UTC(),
			revoked:   rec.Revoked,
		}
	}
	loadedRevoked := make(map[studioPrincipalScopeKey]map[string]bool, len(snap.PermissionOverrides))
	loadedGranted := make(map[studioPrincipalScopeKey]map[string]bool, len(snap.PermissionOverrides))
	seenOverrideKeys := make(map[studioPrincipalScopeKey]bool, len(snap.PermissionOverrides))
	for _, ov := range snap.PermissionOverrides {
		if validateStoreIdentifier(ov.PrincipalID, "principal_id") != nil || isWildcardScopeSelector(ov.PrincipalID) ||
			validateStoreIdentifier(ov.TenantID, "tenant_id") != nil || isWildcardScopeSelector(ov.TenantID) {
			return fmt.Errorf("%w: invalid studio permission override scope", ErrStudioCorruptSnapshot)
		}
		k := studioPrincipalScopeKey{principalID: ov.PrincipalID, tenantID: ov.TenantID}
		if seenOverrideKeys[k] {
			return fmt.Errorf("%w: duplicate studio permission override scope", ErrStudioCorruptSnapshot)
		}
		seenOverrideKeys[k] = true
		if len(ov.Revoked) > 0 {
			loadedRevoked[k] = make(map[string]bool, len(ov.Revoked))
			for _, p := range ov.Revoked {
				if strings.TrimSpace(p) == "" {
					return fmt.Errorf("%w: empty studio revoked permission entry", ErrStudioCorruptSnapshot)
				}
				for _, a := range studioPermissionAliases(p) {
					loadedRevoked[k][a] = true
				}
			}
		}
		if len(ov.Granted) > 0 {
			loadedGranted[k] = make(map[string]bool, len(ov.Granted))
			for _, p := range ov.Granted {
				if strings.TrimSpace(p) == "" {
					return fmt.Errorf("%w: empty studio granted permission entry", ErrStudioCorruptSnapshot)
				}
				for _, a := range studioPermissionAliases(p) {
					if loadedRevoked[k][a] {
						return fmt.Errorf("%w: conflicting studio granted and revoked permission %q", ErrStudioCorruptSnapshot, a)
					}
					loadedGranted[k][a] = true
				}
			}
		}
	}
	r.sessions = loaded
	r.revokedPerms = loadedRevoked
	r.grantedPerms = loadedGranted
	return nil
}

func studioPermissionAliases(perm string) []string {
	p := strings.TrimSpace(perm)
	if p == "" {
		return nil
	}
	out := []string{p}
	if alias := resolvePermissionAlias(p); alias != "" && alias != p {
		out = append(out, alias)
	}
	return out
}

func cloneStudioSessionMap(src map[[32]byte]registeredStudioSession) map[[32]byte]registeredStudioSession {
	dst := make(map[[32]byte]registeredStudioSession, len(src))
	for k, v := range src {
		dst[k] = registeredStudioSession{
			auth:      cloneStudioAuthContext(v.auth),
			expiresAt: v.expiresAt,
			revoked:   v.revoked,
		}
	}
	return dst
}

func cloneStudioPermOverrideMap(src map[studioPrincipalScopeKey]map[string]bool) map[studioPrincipalScopeKey]map[string]bool {
	dst := make(map[studioPrincipalScopeKey]map[string]bool, len(src))
	for k, perms := range src {
		if len(perms) == 0 {
			continue
		}
		cp := make(map[string]bool, len(perms))
		for p, v := range perms {
			if v {
				cp[p] = true
			}
		}
		if len(cp) > 0 {
			dst[k] = cp
		}
	}
	return dst
}

func (r *VerifiedStudioSessionResolver) persistCandidateLocked(
	candidate map[[32]byte]registeredStudioSession,
	revoked map[studioPrincipalScopeKey]map[string]bool,
	granted map[studioPrincipalScopeKey]map[string]bool,
) error {
	if r.storePath == "" {
		return nil
	}
	recs := make([]durableStudioSessionRecord, 0, len(candidate))
	for d, s := range candidate {
		recs = append(recs, durableStudioSessionRecord{
			TokenSHA256: hex.EncodeToString(d[:]),
			Auth:        cloneStudioAuthContext(s.auth),
			ExpiresAt:   s.expiresAt.UTC(),
			Revoked:     s.revoked,
		})
	}
	sort.Slice(recs, func(i, j int) bool { return recs[i].TokenSHA256 < recs[j].TokenSHA256 })

	scopeKeys := make(map[studioPrincipalScopeKey]bool)
	for k, m := range revoked {
		if len(m) > 0 {
			scopeKeys[k] = true
		}
	}
	for k, m := range granted {
		if len(m) > 0 {
			scopeKeys[k] = true
		}
	}
	overrides := make([]durableStudioPermissionOverride, 0, len(scopeKeys))
	for k := range scopeKeys {
		var revList, grantList []string
		for p, v := range revoked[k] {
			if v {
				revList = append(revList, p)
			}
		}
		for p, v := range granted[k] {
			if v && !revoked[k][p] {
				grantList = append(grantList, p)
			}
		}
		sort.Strings(revList)
		sort.Strings(grantList)
		if len(revList) > 0 || len(grantList) > 0 {
			overrides = append(overrides, durableStudioPermissionOverride{
				PrincipalID: k.principalID,
				TenantID:    k.tenantID,
				Revoked:     revList,
				Granted:     grantList,
			})
		}
	}
	sort.Slice(overrides, func(i, j int) bool {
		if overrides[i].TenantID != overrides[j].TenantID {
			return overrides[i].TenantID < overrides[j].TenantID
		}
		return overrides[i].PrincipalID < overrides[j].PrincipalID
	})

	payload, err := json.MarshalIndent(durableStudioSessionSnapshot{
		SchemaVersion:       1,
		Sessions:            recs,
		PermissionOverrides: overrides,
	}, "", "  ")
	if err != nil {
		return err
	}
	payload = append(payload, '\n')
	return writeStudioSnapshotAtomic(r.storePath, payload, maxStudioSessionStoreBytes)
}

func (r *VerifiedStudioSessionResolver) lockAndReload(ctx context.Context) (func(), error) {
	r.mu.Lock()
	if r.storePath == "" {
		return func() { r.mu.Unlock() }, nil
	}
	unlockFile, err := acquireStudioFileLock(ctx, r.storePath)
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

// RegisterSession registers a fresh session token immutably (rejects any already-registered
// active, expired, or revoked digest, and persists atomically before committing in memory).
func (r *VerifiedStudioSessionResolver) RegisterSession(token string, auth AuthContext, expiresAt time.Time) error {
	if r == nil || len(strings.TrimSpace(token)) < 8 || strings.TrimSpace(token) != token || expiresAt.IsZero() {
		return ErrStudioSessionUnauthorized
	}
	if err := validateStudioSessionAuth(auth); err != nil {
		return err
	}
	unlock, err := r.lockAndReload(context.Background())
	if err != nil {
		return err
	}
	defer unlock()
	digest := sha256.Sum256([]byte(token))
	if r.localRevoked[digest] {
		return ErrStudioSessionUnauthorized
	}
	if _, exists := r.sessions[digest]; exists {
		return ErrStudioSessionUnauthorized
	}
	candidate := cloneStudioSessionMap(r.sessions)
	candidate[digest] = registeredStudioSession{
		auth:      cloneStudioAuthContext(auth),
		expiresAt: expiresAt.UTC(),
		revoked:   false,
	}
	if err := r.persistCandidateLocked(candidate, r.revokedPerms, r.grantedPerms); err != nil {
		return err
	}
	r.sessions = candidate
	return nil
}

// RevokeSession permanently revokes token fail-closed (records local tombstone before disk/lock I/O
// so an I/O failure can never resurrect the credential, and persists atomically when durable).
func (r *VerifiedStudioSessionResolver) RevokeSession(token string) error {
	if r == nil || strings.TrimSpace(token) == "" {
		return nil
	}
	digest := sha256.Sum256([]byte(token))
	r.mu.Lock()
	r.localRevoked[digest] = true
	if existing, ok := r.sessions[digest]; ok {
		existing.revoked = true
		r.sessions[digest] = existing
	}
	r.mu.Unlock()

	unlock, err := r.lockAndReload(context.Background())
	if err != nil {
		return err
	}
	defer unlock()
	r.localRevoked[digest] = true
	if existing, ok := r.sessions[digest]; ok {
		candidate := cloneStudioSessionMap(r.sessions)
		existing.revoked = true
		candidate[digest] = existing
		if err := r.persistCandidateLocked(candidate, r.revokedPerms, r.grantedPerms); err != nil {
			return err
		}
		r.sessions = candidate
	}
	return nil
}

// RevokePermission dynamically revokes perm and all canonical dual-namespace aliases for (principalID, tenantID),
// persisting the revocation atomically when the resolver is durable and failing closed in-process on I/O error.
func (r *VerifiedStudioSessionResolver) RevokePermission(principalID, tenantID, perm string) {
	if r == nil {
		return
	}
	aliases := studioPermissionAliases(perm)
	if len(aliases) == 0 {
		return
	}
	k := studioPrincipalScopeKey{principalID: principalID, tenantID: tenantID}
	r.mu.Lock()
	if r.revokedPerms[k] == nil {
		r.revokedPerms[k] = make(map[string]bool)
	}
	if r.failedLocalRevokedPrm[k] == nil {
		r.failedLocalRevokedPrm[k] = make(map[string]bool)
	}
	for _, a := range aliases {
		r.revokedPerms[k][a] = true
		r.failedLocalRevokedPrm[k][a] = true
		if r.grantedPerms[k] != nil {
			delete(r.grantedPerms[k], a)
		}
	}
	durable := r.storePath != ""
	r.mu.Unlock()
	if !durable {
		return
	}
	if validateStoreIdentifier(principalID, "principal_id") != nil || isWildcardScopeSelector(principalID) ||
		validateStoreIdentifier(tenantID, "tenant_id") != nil || isWildcardScopeSelector(tenantID) {
		return
	}
	unlock, err := r.lockAndReload(context.Background())
	if err != nil {
		return
	}
	defer unlock()
	candRevoked := cloneStudioPermOverrideMap(r.revokedPerms)
	candGranted := cloneStudioPermOverrideMap(r.grantedPerms)
	if candRevoked[k] == nil {
		candRevoked[k] = make(map[string]bool)
	}
	for _, a := range aliases {
		candRevoked[k][a] = true
		if candGranted[k] != nil {
			delete(candGranted[k], a)
		}
	}
	if err := r.persistCandidateLocked(r.sessions, candRevoked, candGranted); err != nil {
		return
	}
	r.revokedPerms = candRevoked
	r.grantedPerms = candGranted
	if r.failedLocalRevokedPrm[k] != nil {
		for _, a := range aliases {
			delete(r.failedLocalRevokedPrm[k], a)
		}
		if len(r.failedLocalRevokedPrm[k]) == 0 {
			delete(r.failedLocalRevokedPrm, k)
		}
	}
}

// GrantPermission dynamically grants perm and clears any prior revocation across dual-namespace aliases,
// persisting atomically when durable (failing closed without committing in memory if disk persistence fails).
func (r *VerifiedStudioSessionResolver) GrantPermission(principalID, tenantID, perm string) {
	if r == nil {
		return
	}
	aliases := studioPermissionAliases(perm)
	if len(aliases) == 0 {
		return
	}
	k := studioPrincipalScopeKey{principalID: principalID, tenantID: tenantID}
	r.mu.RLock()
	durable := r.storePath != ""
	r.mu.RUnlock()
	if !durable {
		r.mu.Lock()
		if r.grantedPerms[k] == nil {
			r.grantedPerms[k] = make(map[string]bool)
		}
		for _, a := range aliases {
			r.grantedPerms[k][a] = true
			if r.revokedPerms[k] != nil {
				delete(r.revokedPerms[k], a)
			}
			if r.failedLocalRevokedPrm[k] != nil {
				delete(r.failedLocalRevokedPrm[k], a)
			}
		}
		r.mu.Unlock()
		return
	}
	if validateStoreIdentifier(principalID, "principal_id") != nil || isWildcardScopeSelector(principalID) ||
		validateStoreIdentifier(tenantID, "tenant_id") != nil || isWildcardScopeSelector(tenantID) {
		return
	}
	unlock, err := r.lockAndReload(context.Background())
	if err != nil {
		return
	}
	defer unlock()
	candRevoked := cloneStudioPermOverrideMap(r.revokedPerms)
	candGranted := cloneStudioPermOverrideMap(r.grantedPerms)
	if candGranted[k] == nil {
		candGranted[k] = make(map[string]bool)
	}
	for _, a := range aliases {
		candGranted[k][a] = true
		if candRevoked[k] != nil {
			delete(candRevoked[k], a)
		}
	}
	if err := r.persistCandidateLocked(r.sessions, candRevoked, candGranted); err != nil {
		return
	}
	r.revokedPerms = candRevoked
	r.grantedPerms = candGranted
	if r.failedLocalRevokedPrm[k] != nil {
		for _, a := range aliases {
			delete(r.failedLocalRevokedPrm[k], a)
		}
		if len(r.failedLocalRevokedPrm[k]) == 0 {
			delete(r.failedLocalRevokedPrm, k)
		}
	}
}

// SetOffline toggles server-side offline read-only mode for (principalID, tenantID).
func (r *VerifiedStudioSessionResolver) SetOffline(principalID, tenantID string, offline bool) {
	if r == nil {
		return
	}
	k := studioPrincipalScopeKey{principalID: principalID, tenantID: tenantID}
	r.mu.Lock()
	r.offlineOverride[k] = offline
	r.mu.Unlock()
}

func extractStudioRequestToken(r *http.Request) (string, bool) {
	if r == nil {
		return "", false
	}
	authVals := r.Header.Values("Authorization")
	cookieCount := 0
	var cookieTok string
	for _, c := range r.Cookies() {
		if c != nil && c.Name == "cmdr_session" {
			cookieCount++
			cookieTok = strings.TrimSpace(c.Value)
		}
	}
	if len(authVals) > 1 || cookieCount > 1 || (len(authVals) == 1 && cookieCount == 1) {
		return "", false
	}
	if len(authVals) == 1 {
		parts := strings.SplitN(strings.TrimSpace(authVals[0]), " ", 2)
		if len(parts) != 2 || !strings.EqualFold(parts[0], "Bearer") {
			return "", false
		}
		tok := strings.TrimSpace(parts[1])
		if tok == "" {
			return "", false
		}
		return tok, true
	}
	if cookieCount == 1 && cookieTok != "" {
		return cookieTok, true
	}
	return "", false
}

func studioRequestCredentialDigest(r *http.Request) string {
	tok, ok := extractStudioRequestToken(r)
	if !ok {
		return ""
	}
	sum := sha256.Sum256([]byte(tok))
	return hex.EncodeToString(sum[:])
}

// ResolveStudioSession validates the single-channel Bearer or cmdr_session credential
// against the durable session registry and applies live server-side permission/offline overrides.
func (r *VerifiedStudioSessionResolver) ResolveStudioSession(req *http.Request) (context.Context, AuthContext, error) {
	if r == nil || req == nil {
		return nil, AuthContext{}, ErrStudioSessionUnauthorized
	}
	tok, ok := extractStudioRequestToken(req)
	if !ok {
		return nil, AuthContext{}, ErrStudioSessionUnauthorized
	}
	unlock, err := r.lockAndReload(req.Context())
	if err != nil {
		return nil, AuthContext{}, ErrStudioSessionUnauthorized
	}
	defer unlock()
	digest := sha256.Sum256([]byte(tok))
	if r.localRevoked[digest] {
		return nil, AuthContext{}, ErrStudioSessionUnauthorized
	}
	rec, exists := r.sessions[digest]
	if !exists || rec.revoked {
		return nil, AuthContext{}, ErrStudioSessionUnauthorized
	}
	now := r.now().UTC()
	if !now.Before(rec.expiresAt) {
		return nil, AuthContext{}, ErrStudioSessionExpired
	}
	auth := cloneStudioAuthContext(rec.auth)
	if auth.Permissions == nil {
		auth.Permissions = make(map[string]bool)
	}
	k := studioPrincipalScopeKey{principalID: auth.PrincipalID, tenantID: auth.TenantID}
	for p := range r.grantedPerms[k] {
		for _, a := range studioPermissionAliases(p) {
			auth.Permissions[a] = true
		}
	}
	for p := range r.revokedPerms[k] {
		for _, a := range studioPermissionAliases(p) {
			delete(auth.Permissions, a)
		}
	}
	for p := range r.failedLocalRevokedPrm[k] {
		for _, a := range studioPermissionAliases(p) {
			delete(auth.Permissions, a)
		}
	}
	if err := validateStudioSessionAuth(auth); err != nil {
		return nil, AuthContext{}, ErrStudioSessionUnauthorized
	}
	ctx := req.Context()
	if r.offlineOverride[k] {
		ctx = WithStudioOffline(ctx, true)
	}
	return ctx, auth, nil
}

// ApplyLiveOverrides reloads durable permission overrides and applies them to a base Studio AuthContext (fail-closed on error).
func (r *VerifiedStudioSessionResolver) ApplyLiveOverrides(ctx context.Context, base AuthContext) (AuthContext, error) {
	if r == nil {
		return AuthContext{}, ErrStudioSessionUnauthorized
	}
	if ctx == nil {
		ctx = context.Background()
	}
	unlock, err := r.lockAndReload(ctx)
	if err != nil {
		return AuthContext{}, ErrStudioSessionUnauthorized
	}
	defer unlock()
	auth := cloneStudioAuthContext(base)
	if auth.Permissions == nil {
		auth.Permissions = make(map[string]bool)
	}
	k := studioPrincipalScopeKey{principalID: auth.PrincipalID, tenantID: auth.TenantID}
	for p := range r.grantedPerms[k] {
		for _, a := range studioPermissionAliases(p) {
			auth.Permissions[a] = true
		}
	}
	for p := range r.revokedPerms[k] {
		for _, a := range studioPermissionAliases(p) {
			delete(auth.Permissions, a)
		}
	}
	for p := range r.failedLocalRevokedPrm[k] {
		for _, a := range studioPermissionAliases(p) {
			delete(auth.Permissions, a)
		}
	}
	if err := validateStudioSessionAuth(auth); err != nil {
		return AuthContext{}, ErrStudioSessionUnauthorized
	}
	return auth, nil
}

// ResolveActiveAuthForScope reloads durable sessions and returns the active, live-override-adjusted
// Studio AuthContext for (principalID, tenantID, envID). When multiple active sessions match the same
// scope, base permissions are intersected (fail-closed, never escalating a narrower token).
func (r *VerifiedStudioSessionResolver) ResolveActiveAuthForScope(ctx context.Context, principalID, tenantID, envID string) (AuthContext, bool) {
	if r == nil || strings.TrimSpace(principalID) == "" || strings.TrimSpace(tenantID) == "" || strings.TrimSpace(envID) == "" {
		return AuthContext{}, false
	}
	if ctx == nil {
		ctx = context.Background()
	}
	unlock, err := r.lockAndReload(ctx)
	if err != nil {
		return AuthContext{}, false
	}
	defer unlock()
	now := r.now().UTC()
	type matchedRec struct {
		key string
		rec registeredStudioSession
	}
	var matched []matchedRec
	for digest, rec := range r.sessions {
		if r.localRevoked[digest] || rec.revoked || !now.Before(rec.expiresAt) {
			continue
		}
		if rec.auth.PrincipalID != principalID || rec.auth.TenantID != tenantID {
			continue
		}
		envAllowed := rec.auth.EnvironmentID == envID
		if !envAllowed {
			for _, ae := range rec.auth.AuthorizedEnvironments {
				if ae == envID {
					envAllowed = true
					break
				}
			}
		}
		if !envAllowed {
			continue
		}
		matched = append(matched, matchedRec{key: hex.EncodeToString(digest[:]), rec: rec})
	}
	if len(matched) == 0 {
		return AuthContext{}, false
	}
	sort.Slice(matched, func(i, j int) bool { return matched[i].key < matched[j].key })
	auth := cloneStudioAuthContext(matched[0].rec.auth)
	auth.EnvironmentID = envID
	if auth.Permissions == nil {
		auth.Permissions = make(map[string]bool)
	}
	for _, m := range matched[1:] {
		for p := range auth.Permissions {
			if !m.rec.auth.HasPermission(p) {
				delete(auth.Permissions, p)
			}
		}
	}
	k := studioPrincipalScopeKey{principalID: auth.PrincipalID, tenantID: auth.TenantID}
	for p := range r.grantedPerms[k] {
		for _, a := range studioPermissionAliases(p) {
			auth.Permissions[a] = true
		}
	}
	for p := range r.revokedPerms[k] {
		for _, a := range studioPermissionAliases(p) {
			delete(auth.Permissions, a)
		}
	}
	for p := range r.failedLocalRevokedPrm[k] {
		for _, a := range studioPermissionAliases(p) {
			delete(auth.Permissions, a)
		}
	}
	if err := validateStudioSessionAuth(auth); err != nil {
		return AuthContext{}, false
	}
	return auth, true
}

// ComputeStudioCSRFTokenForRequest derives a session- and credential-digest-bound HMAC-SHA256 CSRF token.
func ComputeStudioCSRFTokenForRequest(secret []byte, auth AuthContext, r *http.Request) string {
	mac := hmac.New(sha256.New, secret)
	credDigest := studioRequestCredentialDigest(r)
	parts := []string{"cmdr-studio-csrf-v2", auth.PrincipalID, auth.TenantID, auth.EnvironmentID, credDigest}
	for _, p := range parts {
		_, _ = mac.Write([]byte(fmt.Sprintf("%d:%s|", len(p), p)))
	}
	return hex.EncodeToString(mac.Sum(nil))
}

// VerifyStudioCSRFTokenForRequest verifies a request-bound CSRF token in constant time.
func VerifyStudioCSRFTokenForRequest(secret []byte, auth AuthContext, r *http.Request, candidate string) bool {
	if len(secret) < 32 || len(candidate) != 64 {
		return false
	}
	expected := ComputeStudioCSRFTokenForRequest(secret, auth, r)
	return subtle.ConstantTimeCompare([]byte(expected), []byte(candidate)) == 1
}

func checkStudioSameOrigin(r *http.Request) bool {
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

func setStudioSecurityHeaders(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; base-uri 'none'; form-action 'self'; frame-ancestors 'none'")
	w.Header().Del("Access-Control-Allow-Origin")
}

func writeStudioJSON(w http.ResponseWriter, status int, payload any) {
	setStudioSecurityHeaders(w)
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	raw, err := json.Marshal(payload)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":{"code":"internal-error","message":"marshal failed"}}` + "\n"))
		return
	}
	w.WriteHeader(status)
	_, _ = w.Write(append(raw, '\n'))
}

func writeStudioErrorEnvelope(w http.ResponseWriter, env *ErrorEnvelope) {
	if env == nil {
		env = NewError(ErrorCodeInternalError, "internal error", GenerateCorrelationID(), http.StatusInternalServerError, false)
	}
	st := env.HTTPStatus
	if st < 400 || st > 599 {
		st = http.StatusBadRequest
	}
	writeStudioJSON(w, st, ErrorResponse{Error: env})
}

func writeStudioHTML(w http.ResponseWriter, status int, body string) {
	setStudioSecurityHeaders(w)
	w.Header().Set("Content-Security-Policy", "default-src 'none'; base-uri 'none'; form-action 'self'; frame-ancestors 'none'")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(body)) // #nosec G705 -- every dynamic interpolation is escaped with html.EscapeString under CSP default-src 'none'
}

func isStudioBlockedExecutionVerb(v string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "invoke", "execute", "run", "call", "trigger":
		return strings.ToLower(strings.TrimSpace(v)), true
	default:
		return "", false
	}
}

// decodeStudioPostBody parses JSON or form-urlencoded POST bodies strictly, returning
// (csrfToken, blockedVerbIfAny, httpStatus).
type studioFormMeta struct {
	uiFlow  string
	retPath string
	kind    string
	version string
	state   string
	refID   string
}

func decodeStudioPostBody(w http.ResponseWriter, r *http.Request, dst any) (string, studioFormMeta, string, int) {
	if r.URL.RawQuery != "" || r.Body == nil {
		return "", studioFormMeta{}, "", http.StatusBadRequest
	}
	media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || (media != "application/json" && media != "application/x-www-form-urlencoded") {
		return "", studioFormMeta{}, "", http.StatusUnsupportedMediaType
	}
	if media == "application/json" {
		raw, rErr := io.ReadAll(http.MaxBytesReader(w, r.Body, maxStudioHTTPBodyBytes))
		if rErr != nil || len(raw) == 0 {
			return "", studioFormMeta{}, "", http.StatusBadRequest
		}
		var top map[string]json.RawMessage
		decTop := json.NewDecoder(strings.NewReader(string(raw)))
		if err := decTop.Decode(&top); err != nil || top == nil {
			return "", studioFormMeta{}, "", http.StatusBadRequest
		}
		var trailing any
		if err := decTop.Decode(&trailing); err != io.EOF {
			return "", studioFormMeta{}, "", http.StatusBadRequest
		}
		// Permanent REQ-PROD-006 guard: reject execution verb attempts in top-level action/verb fields (case-insensitive)!
		for key, rawVal := range top {
			if strings.EqualFold(key, "action") || strings.EqualFold(key, "verb") {
				var s string
				if json.Unmarshal(rawVal, &s) == nil {
					if verb, blocked := isStudioBlockedExecutionVerb(s); blocked {
						return "", studioFormMeta{}, verb, http.StatusBadRequest
					}
				}
			}
		}
		var csrfField string
		if rawCSRF, ok := top["_csrf"]; ok {
			if err := json.Unmarshal(rawCSRF, &csrfField); err != nil {
				return "", studioFormMeta{}, "", http.StatusBadRequest
			}
			delete(top, "_csrf")
		}
		cleaned, mErr := json.Marshal(top)
		if mErr != nil {
			return "", studioFormMeta{}, "", http.StatusBadRequest
		}
		dec := json.NewDecoder(strings.NewReader(string(cleaned)))
		dec.DisallowUnknownFields()
		if err := dec.Decode(dst); err != nil {
			return "", studioFormMeta{}, "", http.StatusBadRequest
		}
		return strings.TrimSpace(csrfField), studioFormMeta{}, "", http.StatusOK
	}

	raw, rErr := io.ReadAll(http.MaxBytesReader(w, r.Body, maxStudioHTTPBodyBytes))
	if rErr != nil {
		return "", studioFormMeta{}, "", http.StatusBadRequest
	}
	vals, pErr := url.ParseQuery(string(raw))
	if pErr != nil {
		return "", studioFormMeta{}, "", http.StatusBadRequest
	}
	flat := make(map[string]any, len(vals))
	var csrfField string
	var meta studioFormMeta
	// Pre-extract and strictly validate HTML PRG metadata in deterministic priority order
	// before iterating vals map so parse failures never depend on Go map randomization (L2 P2-6).
	if vs := vals["_ui_flow"]; len(vs) == 1 && len(vs[0]) <= 256 && !strings.ContainsAny(vs[0], "\x00\r\n") {
		v := strings.TrimSpace(vs[0])
		if v == "" || v == "prg" {
			meta.uiFlow = v
		}
	}
	if vs := vals["_return"]; len(vs) == 1 && len(vs[0]) <= 256 && !strings.ContainsAny(vs[0], "\x00\r\n") {
		if isSyntacticallySafeStudioReturnPath(vs[0]) {
			meta.retPath = strings.TrimSpace(vs[0])
		}
	}
	if vs := vals["_kind"]; len(vs) == 1 && len(vs[0]) <= 256 && !strings.ContainsAny(vs[0], "\x00\r\n") {
		v := strings.TrimSpace(vs[0])
		if v != "" && IsValidAssetKind(AssetKind(v)) {
			meta.kind = v
		}
	}
	if vs := vals["_version"]; len(vs) == 1 && len(vs[0]) <= 256 && !strings.ContainsAny(vs[0], "\x00\r\n") {
		v := strings.TrimSpace(vs[0])
		if v != "" && isValidStudioRedirectVersion(v) {
			meta.version = v
		}
	}
	if vs := vals["_state"]; len(vs) == 1 && len(vs[0]) <= 256 && !strings.ContainsAny(vs[0], "\x00\r\n") {
		v := strings.TrimSpace(vs[0])
		if v != "" && (SkillFunctionalState(v).IsValid() || WorkflowGraphState(v).IsValid()) {
			meta.state = v
		}
	}
	for _, idKey := range []string{"parent_workflow_id", "workflow_id", "skill_id", "tool_id", "call_id", "asset_id", "id"} {
		if vs := vals[idKey]; len(vs) == 1 && len(vs[0]) <= 256 && !strings.ContainsAny(vs[0], "\x00\r\n") {
			if cand := strings.TrimSpace(vs[0]); cand != "" {
				meta.refID = cand
				break
			}
		}
	}
	type formBindingSlot struct {
		name         string
		sourceType   string
		funcType     string
		value        string
		secretRefID  string
		secretType   string
		entityRefID  string
		entityKind   string
		queryAssetID string
	}
	type formParamSlot struct {
		name             string
		paramType        string
		required         bool
		description      string
		defaultValue     string
		defaultValueJSON string
		hasDefaultJSON   bool
	}
	type formToolDepSlot struct {
		toolID        string
		pinnedVersion string
		required      bool
		purpose       string
	}
	type formSkillDepSlot struct {
		skillID       string
		pinnedVersion string
		required      bool
		purpose       string
	}
	type formToolMapSlot struct {
		toolID           string
		toolVersion      string
		targetParameter  string
		sourceKind       string
		skillInputName   string
		literalValue     string
		literalValueJSON string
		hasLiteralJSON   bool
		secretRefID      string
		secretType       string
		entityRefID      string
		entityKind       string
		queryAssetID     string
		required         bool
		isSensitive      bool
		description      string
	}
	type formOutMapSlot struct {
		skillOutputName       string
		consumerProduct       string
		consumerField         string
		functionalType        string
		sourceToolID          string
		sourceToolVersion     string
		sourceToolOutputField string
		required              bool
		isSensitive           bool
		description           string
	}
	type formSubwfInputSlot struct {
		sourceKind  string
		sourceRef   string
		funcType    string
		targetInput string
		required    bool
		sensitive   bool
		secretRefID string
		description string
	}
	type formSubwfReturnSlot struct {
		subOutput   string
		subType     string
		parentRef   string
		parentType  string
		required    bool
		sensitive   bool
		description string
	}
	type formSubwfFailureSlot struct {
		failureMode   string
		parentOutcome string
		propagate     bool
		fallbackNode  string
		note          string
	}
	type formSubwfContractParamSlot struct {
		name               string
		funcType           string
		required           bool
		sensitive          bool
		hasExplicitDefault bool
		description        string
	}
	bindingSlots := make(map[int]*formBindingSlot)
	inputParamSlots := make(map[int]*formParamSlot)
	outputParamSlots := make(map[int]*formParamSlot)
	toolDepSlots := make(map[int]*formToolDepSlot)
	skillDepSlots := make(map[int]*formSkillDepSlot)
	toolMapSlots := make(map[int]*formToolMapSlot)
	outMapSlots := make(map[int]*formOutMapSlot)
	subwfInSlots := make(map[int]*formSubwfInputSlot)
	subwfRetSlots := make(map[int]*formSubwfReturnSlot)
	subwfFailSlots := make(map[int]*formSubwfFailureSlot)
	ioInSlots := make(map[int]*formSubwfContractParamSlot)
	ioOutSlots := make(map[int]*formSubwfContractParamSlot)
	parseIndexedSlot := func(key, prefix string) (int, string, bool) {
		rest := strings.TrimPrefix(key, prefix)
		sep := strings.IndexByte(rest, '_')
		if sep <= 0 || sep >= len(rest)-1 {
			return 0, "", false
		}
		idx, err := strconv.Atoi(rest[:sep])
		if err != nil || idx < 0 || idx >= 64 {
			return 0, "", false
		}
		return idx, rest[sep+1:], true
	}
	parseSlotBool := func(raw string) (bool, bool) {
		tr := strings.TrimSpace(raw)
		if tr == "" || strings.EqualFold(tr, "false") || tr == "0" {
			return false, true
		}
		if strings.EqualFold(tr, "true") || tr == "1" || strings.EqualFold(tr, "on") {
			return true, true
		}
		return false, false
	}
	for k, vs := range vals {
		if len(vs) != 1 || len(vs[0]) > 4096 || strings.ContainsAny(vs[0], "\x00\r\n") {
			return "", meta, "", http.StatusBadRequest
		}
		if strings.EqualFold(k, "action") || strings.EqualFold(k, "verb") {
			if verb, blocked := isStudioBlockedExecutionVerb(vs[0]); blocked {
				return "", meta, verb, http.StatusBadRequest
			}
		}
		switch k {
		case "_csrf":
			csrfField = strings.TrimSpace(vs[0])
			continue
		case "_ui_flow":
			v := strings.TrimSpace(vs[0])
			if v != "" && v != "prg" {
				return "", meta, "", http.StatusBadRequest
			}
			continue
		case "_return":
			continue
		case "_kind":
			v := strings.TrimSpace(vs[0])
			if v != "" && !IsValidAssetKind(AssetKind(v)) {
				return "", meta, "", http.StatusBadRequest
			}
			continue
		case "_version":
			v := strings.TrimSpace(vs[0])
			if v != "" && !isValidStudioRedirectVersion(v) {
				return "", meta, "", http.StatusBadRequest
			}
			continue
		case "_state":
			v := strings.TrimSpace(vs[0])
			if v != "" && !SkillFunctionalState(v).IsValid() && !WorkflowGraphState(v).IsValid() {
				return "", meta, "", http.StatusBadRequest
			}
			continue
		}
		if strings.HasPrefix(k, "binding_") {
			rest := strings.TrimPrefix(k, "binding_")
			sep := strings.IndexByte(rest, '_')
			if sep <= 0 || sep >= len(rest)-1 {
				return "", meta, "", http.StatusBadRequest
			}
			idx, idxErr := strconv.Atoi(rest[:sep])
			if idxErr != nil || idx < 0 || idx >= 64 {
				return "", meta, "", http.StatusBadRequest
			}
			slot := bindingSlots[idx]
			if slot == nil {
				slot = &formBindingSlot{}
				bindingSlots[idx] = slot
			}
			field := rest[sep+1:]
			switch field {
			case "name":
				slot.name = strings.TrimSpace(vs[0])
			case "source_type":
				slot.sourceType = strings.TrimSpace(vs[0])
			case "type":
				slot.funcType = strings.TrimSpace(vs[0])
			case "value":
				slot.value = vs[0]
			case "secret_ref_id":
				slot.secretRefID = strings.TrimSpace(vs[0])
			case "secret_type":
				slot.secretType = strings.TrimSpace(vs[0])
			case "entity_ref_id":
				slot.entityRefID = strings.TrimSpace(vs[0])
			case "entity_kind":
				slot.entityKind = strings.TrimSpace(vs[0])
			case "query_asset_id":
				slot.queryAssetID = strings.TrimSpace(vs[0])
			default:
				return "", meta, "", http.StatusBadRequest
			}
			continue
		}
		if strings.HasPrefix(k, "input_") || strings.HasPrefix(k, "output_") {
			prefix := "input_"
			targetSlots := inputParamSlots
			if strings.HasPrefix(k, "output_") {
				prefix = "output_"
				targetSlots = outputParamSlots
			}
			idx, field, ok := parseIndexedSlot(k, prefix)
			if !ok {
				return "", meta, "", http.StatusBadRequest
			}
			slot := targetSlots[idx]
			if slot == nil {
				slot = &formParamSlot{}
				targetSlots[idx] = slot
			}
			switch field {
			case "name":
				slot.name = strings.TrimSpace(vs[0])
			case "type":
				slot.paramType = strings.TrimSpace(vs[0])
			case "required":
				b, bOK := parseSlotBool(vs[0])
				if !bOK {
					return "", meta, "", http.StatusBadRequest
				}
				slot.required = b
			case "description":
				slot.description = strings.TrimSpace(vs[0])
			case "default_value":
				slot.defaultValue = vs[0]
			case "default_value_json":
				slot.defaultValueJSON = vs[0]
				slot.hasDefaultJSON = true
			default:
				return "", meta, "", http.StatusBadRequest
			}
			continue
		}
		if strings.HasPrefix(k, "tool_dep_") {
			idx, field, ok := parseIndexedSlot(k, "tool_dep_")
			if !ok {
				return "", meta, "", http.StatusBadRequest
			}
			slot := toolDepSlots[idx]
			if slot == nil {
				slot = &formToolDepSlot{}
				toolDepSlots[idx] = slot
			}
			switch field {
			case "tool_id":
				slot.toolID = strings.TrimSpace(vs[0])
			case "pinned_version":
				slot.pinnedVersion = strings.TrimSpace(vs[0])
			case "required":
				b, bOK := parseSlotBool(vs[0])
				if !bOK {
					return "", meta, "", http.StatusBadRequest
				}
				slot.required = b
			case "purpose":
				slot.purpose = strings.TrimSpace(vs[0])
			default:
				return "", meta, "", http.StatusBadRequest
			}
			continue
		}
		if strings.HasPrefix(k, "skill_dep_") {
			idx, field, ok := parseIndexedSlot(k, "skill_dep_")
			if !ok {
				return "", meta, "", http.StatusBadRequest
			}
			slot := skillDepSlots[idx]
			if slot == nil {
				slot = &formSkillDepSlot{}
				skillDepSlots[idx] = slot
			}
			switch field {
			case "skill_id":
				slot.skillID = strings.TrimSpace(vs[0])
			case "pinned_version":
				slot.pinnedVersion = strings.TrimSpace(vs[0])
			case "required":
				b, bOK := parseSlotBool(vs[0])
				if !bOK {
					return "", meta, "", http.StatusBadRequest
				}
				slot.required = b
			case "purpose":
				slot.purpose = strings.TrimSpace(vs[0])
			default:
				return "", meta, "", http.StatusBadRequest
			}
			continue
		}
		if strings.HasPrefix(k, "tool_map_") {
			idx, field, ok := parseIndexedSlot(k, "tool_map_")
			if !ok {
				return "", meta, "", http.StatusBadRequest
			}
			slot := toolMapSlots[idx]
			if slot == nil {
				slot = &formToolMapSlot{}
				toolMapSlots[idx] = slot
			}
			switch field {
			case "tool_id":
				slot.toolID = strings.TrimSpace(vs[0])
			case "tool_version":
				slot.toolVersion = strings.TrimSpace(vs[0])
			case "target_parameter":
				slot.targetParameter = strings.TrimSpace(vs[0])
			case "source_kind":
				slot.sourceKind = strings.TrimSpace(vs[0])
			case "skill_input_name":
				slot.skillInputName = strings.TrimSpace(vs[0])
			case "literal_value":
				slot.literalValue = vs[0]
			case "literal_value_json":
				slot.literalValueJSON = vs[0]
				slot.hasLiteralJSON = true
			case "secret_ref_id":
				slot.secretRefID = strings.TrimSpace(vs[0])
			case "secret_type":
				slot.secretType = strings.TrimSpace(vs[0])
			case "entity_ref_id":
				slot.entityRefID = strings.TrimSpace(vs[0])
			case "entity_kind":
				slot.entityKind = strings.TrimSpace(vs[0])
			case "query_asset_id":
				slot.queryAssetID = strings.TrimSpace(vs[0])
			case "required":
				b, bOK := parseSlotBool(vs[0])
				if !bOK {
					return "", meta, "", http.StatusBadRequest
				}
				slot.required = b
			case "is_sensitive":
				b, bOK := parseSlotBool(vs[0])
				if !bOK {
					return "", meta, "", http.StatusBadRequest
				}
				slot.isSensitive = b
			case "description":
				slot.description = strings.TrimSpace(vs[0])
			default:
				return "", meta, "", http.StatusBadRequest
			}
			continue
		}
		if strings.HasPrefix(k, "out_map_") {
			idx, field, ok := parseIndexedSlot(k, "out_map_")
			if !ok {
				return "", meta, "", http.StatusBadRequest
			}
			slot := outMapSlots[idx]
			if slot == nil {
				slot = &formOutMapSlot{}
				outMapSlots[idx] = slot
			}
			switch field {
			case "skill_output_name":
				slot.skillOutputName = strings.TrimSpace(vs[0])
			case "consumer_product":
				slot.consumerProduct = strings.TrimSpace(vs[0])
			case "consumer_field":
				slot.consumerField = strings.TrimSpace(vs[0])
			case "functional_type":
				slot.functionalType = strings.TrimSpace(vs[0])
			case "source_tool_id":
				slot.sourceToolID = strings.TrimSpace(vs[0])
			case "source_tool_version":
				slot.sourceToolVersion = strings.TrimSpace(vs[0])
			case "source_tool_output_field":
				slot.sourceToolOutputField = strings.TrimSpace(vs[0])
			case "required":
				b, bOK := parseSlotBool(vs[0])
				if !bOK {
					return "", meta, "", http.StatusBadRequest
				}
				slot.required = b
			case "is_sensitive":
				b, bOK := parseSlotBool(vs[0])
				if !bOK {
					return "", meta, "", http.StatusBadRequest
				}
				slot.isSensitive = b
			case "description":
				slot.description = strings.TrimSpace(vs[0])
			default:
				return "", meta, "", http.StatusBadRequest
			}
			continue
		}
		if strings.HasPrefix(k, "inmap_") {
			idx, field, ok := parseIndexedSlot(k, "inmap_")
			if !ok {
				return "", meta, "", http.StatusBadRequest
			}
			slot := subwfInSlots[idx]
			if slot == nil {
				slot = &formSubwfInputSlot{}
				subwfInSlots[idx] = slot
			}
			switch field {
			case "source_kind":
				slot.sourceKind = strings.TrimSpace(vs[0])
			case "source_ref":
				slot.sourceRef = strings.TrimSpace(vs[0])
			case "type":
				slot.funcType = strings.TrimSpace(vs[0])
			case "target":
				slot.targetInput = strings.TrimSpace(vs[0])
			case "required":
				b, bOK := parseSlotBool(vs[0])
				if !bOK {
					return "", meta, "", http.StatusBadRequest
				}
				slot.required = b
			case "sensitive":
				b, bOK := parseSlotBool(vs[0])
				if !bOK {
					return "", meta, "", http.StatusBadRequest
				}
				slot.sensitive = b
			case "secret_ref_id":
				slot.secretRefID = strings.TrimSpace(vs[0])
			case "description":
				slot.description = strings.TrimSpace(vs[0])
			default:
				return "", meta, "", http.StatusBadRequest
			}
			continue
		}
		if strings.HasPrefix(k, "retmap_") {
			idx, field, ok := parseIndexedSlot(k, "retmap_")
			if !ok {
				return "", meta, "", http.StatusBadRequest
			}
			slot := subwfRetSlots[idx]
			if slot == nil {
				slot = &formSubwfReturnSlot{}
				subwfRetSlots[idx] = slot
			}
			switch field {
			case "output":
				slot.subOutput = strings.TrimSpace(vs[0])
			case "output_type":
				slot.subType = strings.TrimSpace(vs[0])
			case "parent_ref":
				slot.parentRef = strings.TrimSpace(vs[0])
			case "parent_type":
				slot.parentType = strings.TrimSpace(vs[0])
			case "required":
				b, bOK := parseSlotBool(vs[0])
				if !bOK {
					return "", meta, "", http.StatusBadRequest
				}
				slot.required = b
			case "sensitive":
				b, bOK := parseSlotBool(vs[0])
				if !bOK {
					return "", meta, "", http.StatusBadRequest
				}
				slot.sensitive = b
			case "description":
				slot.description = strings.TrimSpace(vs[0])
			default:
				return "", meta, "", http.StatusBadRequest
			}
			continue
		}
		if strings.HasPrefix(k, "failmap_") {
			idx, field, ok := parseIndexedSlot(k, "failmap_")
			if !ok {
				return "", meta, "", http.StatusBadRequest
			}
			slot := subwfFailSlots[idx]
			if slot == nil {
				slot = &formSubwfFailureSlot{}
				subwfFailSlots[idx] = slot
			}
			switch field {
			case "mode":
				slot.failureMode = strings.TrimSpace(vs[0])
			case "outcome":
				slot.parentOutcome = strings.TrimSpace(vs[0])
			case "propagate":
				b, bOK := parseSlotBool(vs[0])
				if !bOK {
					return "", meta, "", http.StatusBadRequest
				}
				slot.propagate = b
			case "fallback_node":
				slot.fallbackNode = strings.TrimSpace(vs[0])
			case "note":
				slot.note = strings.TrimSpace(vs[0])
			default:
				return "", meta, "", http.StatusBadRequest
			}
			continue
		}
		if strings.HasPrefix(k, "io_in_") || strings.HasPrefix(k, "io_out_") {
			prefix := "io_in_"
			targetSlots := ioInSlots
			if strings.HasPrefix(k, "io_out_") {
				prefix = "io_out_"
				targetSlots = ioOutSlots
			}
			idx, field, ok := parseIndexedSlot(k, prefix)
			if !ok {
				return "", meta, "", http.StatusBadRequest
			}
			slot := targetSlots[idx]
			if slot == nil {
				slot = &formSubwfContractParamSlot{}
				targetSlots[idx] = slot
			}
			switch field {
			case "name":
				slot.name = strings.TrimSpace(vs[0])
			case "type":
				slot.funcType = strings.TrimSpace(vs[0])
			case "required":
				b, bOK := parseSlotBool(vs[0])
				if !bOK {
					return "", meta, "", http.StatusBadRequest
				}
				slot.required = b
			case "sensitive":
				b, bOK := parseSlotBool(vs[0])
				if !bOK {
					return "", meta, "", http.StatusBadRequest
				}
				slot.sensitive = b
			case "has_default":
				b, bOK := parseSlotBool(vs[0])
				if !bOK {
					return "", meta, "", http.StatusBadRequest
				}
				slot.hasExplicitDefault = b
			case "description":
				slot.description = strings.TrimSpace(vs[0])
			default:
				return "", meta, "", http.StatusBadRequest
			}
			continue
		}
		switch k {
		case "expected_revision", "expected_version":
			num, sErr := strconv.ParseUint(strings.TrimSpace(vs[0]), 10, 64)
			if sErr != nil {
				return "", meta, "", http.StatusBadRequest
			}
			flat[k] = num
		case "order_hint":
			num, sErr := strconv.Atoi(strings.TrimSpace(vs[0]))
			if sErr != nil {
				return "", meta, "", http.StatusBadRequest
			}
			flat[k] = num
		case "tags", "supported_operations", "targets", "runtime_provider_refs", "intended_consumers", "permission_limits", "preconditions", "ai_limits", "explicit_limitations", "available_fields", "states", "discovery_states", "risk_levels", "annotations", "node_ids", "failure_modes":
			parts := make([]string, 0)
			for _, p := range strings.Split(vs[0], ",") {
				if tr := strings.TrimSpace(p); tr != "" {
					parts = append(parts, tr)
				}
			}
			flat[k] = parts
		case "require_authoritative", "require_available_reference", "is_available", "ai_enabled", "is_ai_powered", "has_non_ai_fallback", "clear_tool_dependencies", "clear_skill_dependencies", "clear_preconditions", "reject_cycle_candidates", "clear_tool_input_mappings", "clear_consumer_output_mappings", "clear_input_schema", "clear_output_schema", "explicit_confirmation", "acknowledge_deprecated", "include_deprecated", "include_revoked", "has_non_ai_fallback_only", "auto_bind", "auto_bind_workflow", "auto_bind_agent", "deploy_on_link", "disabled", "required", "is_start_candidate", "is_terminal_candidate", "marked_for_review", "default_propagate", "propagate_partial_failure", "clear_input_mappings", "clear_return_mappings", "clear_failure_mappings", "copy_subworkflow", "auto_upgrade":
			tr := strings.TrimSpace(vs[0])
			switch {
			case strings.EqualFold(tr, "true"):
				flat[k] = true
			case strings.EqualFold(tr, "false"):
				flat[k] = false
			default:
				return "", meta, "", http.StatusBadRequest
			}
		default:
			flat[k] = vs[0]
		}
	}
	if len(bindingSlots) > 0 {
		indices := make([]int, 0, len(bindingSlots))
		for idx := range bindingSlots {
			indices = append(indices, idx)
		}
		sort.Ints(indices)
		assembled := make([]InputBinding, 0, len(indices))
		for _, idx := range indices {
			sl := bindingSlots[idx]
			hasPayload := strings.TrimSpace(sl.value) != "" || sl.secretRefID != "" || sl.entityRefID != "" || sl.queryAssetID != ""
			if sl.name == "" && !hasPayload {
				continue
			}
			if sl.name == "" && hasPayload {
				return "", meta, "", http.StatusBadRequest
			}
			if !hasPayload {
				// Optional parameter left blank in typed Tool Detail form.
				continue
			}
			srcType := BindingSourceType(sl.sourceType)
			if srcType == "" {
				switch {
				case sl.secretRefID != "":
					srcType = BindingSourceSecretRef
				case sl.entityRefID != "":
					srcType = BindingSourceEntityRef
				case sl.queryAssetID != "":
					srcType = BindingSourceAssetRef
				default:
					srcType = BindingSourceLiteral
				}
			}
			b := InputBinding{
				ParameterName: sl.name,
				SourceType:    srcType,
			}
			switch srcType {
			case BindingSourceSecretRef:
				if strings.TrimSpace(sl.value) != "" || sl.secretRefID == "" || sl.entityRefID != "" || sl.queryAssetID != "" {
					return "", meta, "", http.StatusBadRequest
				}
				b.SecretRef = &SecretReference{
					RefID:       sl.secretRefID,
					Owner:       "Settings",
					SecretType:  sl.secretType,
					IsMasked:    true,
					MaskedValue: "***",
				}
				b.IsSensitive = true
			case BindingSourceEntityRef:
				if sl.entityRefID == "" || strings.TrimSpace(sl.value) != "" || sl.secretRefID != "" || sl.queryAssetID != "" {
					return "", meta, "", http.StatusBadRequest
				}
				b.EntityRef = &EntityReference{
					RefID: sl.entityRefID,
					Kind:  sl.entityKind,
				}
			case BindingSourceAssetRef:
				if sl.queryAssetID == "" || strings.TrimSpace(sl.value) != "" || sl.secretRefID != "" || sl.entityRefID != "" {
					return "", meta, "", http.StatusBadRequest
				}
				b.QueryAssetRef = &QueryAssetReference{
					AssetID: sl.queryAssetID,
				}
			case BindingSourceLiteral:
				if strings.TrimSpace(sl.value) == "" || sl.secretRefID != "" || sl.entityRefID != "" || sl.queryAssetID != "" {
					return "", meta, "", http.StatusBadRequest
				}
				coerced, cOK := coerceFormLiteralBindingValue(sl.funcType, sl.value)
				if !cOK {
					return "", meta, "", http.StatusBadRequest
				}
				b.Value = coerced
			default:
				return "", meta, "", http.StatusBadRequest
			}
			assembled = append(assembled, b)
		}
		flat["bindings"] = assembled
	}
	assembleParams := func(slots map[int]*formParamSlot) ([]Parameter, bool) {
		if len(slots) == 0 {
			return nil, true
		}
		idxs := make([]int, 0, len(slots))
		for i := range slots {
			idxs = append(idxs, i)
		}
		sort.Ints(idxs)
		out := make([]Parameter, 0, len(idxs))
		for _, i := range idxs {
			sl := slots[i]
			if sl.name == "" && sl.paramType == "" && sl.description == "" && sl.defaultValue == "" && !sl.hasDefaultJSON {
				continue
			}
			p := Parameter{Name: sl.name, Type: sl.paramType, Required: sl.required, Description: sl.description}
			if sl.hasDefaultJSON && strings.TrimSpace(sl.defaultValueJSON) != "" {
				if sl.defaultValue != "" {
					return nil, false
				}
				var typed any
				if err := json.Unmarshal([]byte(sl.defaultValueJSON), &typed); err != nil {
					return nil, false
				}
				p.DefaultValue = typed
			} else if sl.defaultValue != "" {
				p.DefaultValue = sl.defaultValue
			}
			out = append(out, p)
		}
		return out, true
	}
	inParams, inOK := assembleParams(inputParamSlots)
	if !inOK {
		return "", meta, "", http.StatusBadRequest
	}
	if len(inParams) > 0 {
		flat["input_schema"] = inParams
	}
	outParams, outOK := assembleParams(outputParamSlots)
	if !outOK {
		return "", meta, "", http.StatusBadRequest
	}
	if len(outParams) > 0 {
		flat["output_schema"] = outParams
	}
	if len(toolDepSlots) > 0 {
		idxs := make([]int, 0, len(toolDepSlots))
		for i := range toolDepSlots {
			idxs = append(idxs, i)
		}
		sort.Ints(idxs)
		out := make([]SkillToolDependencyRef, 0, len(idxs))
		for _, i := range idxs {
			sl := toolDepSlots[i]
			if sl.toolID == "" && sl.pinnedVersion == "" && sl.purpose == "" {
				continue
			}
			out = append(out, SkillToolDependencyRef{ToolID: sl.toolID, PinnedVersion: sl.pinnedVersion, Required: sl.required, Purpose: sl.purpose})
		}
		if len(out) > 0 {
			flat["tool_dependencies"] = out
		}
	}
	if len(skillDepSlots) > 0 {
		idxs := make([]int, 0, len(skillDepSlots))
		for i := range skillDepSlots {
			idxs = append(idxs, i)
		}
		sort.Ints(idxs)
		out := make([]SkillDependencyRef, 0, len(idxs))
		for _, i := range idxs {
			sl := skillDepSlots[i]
			if sl.skillID == "" && sl.pinnedVersion == "" && sl.purpose == "" {
				continue
			}
			out = append(out, SkillDependencyRef{SkillID: sl.skillID, PinnedVersion: sl.pinnedVersion, Required: sl.required, Purpose: sl.purpose})
		}
		if len(out) > 0 {
			flat["skill_dependencies"] = out
		}
	}
	if len(toolMapSlots) > 0 {
		idxs := make([]int, 0, len(toolMapSlots))
		for i := range toolMapSlots {
			idxs = append(idxs, i)
		}
		sort.Ints(idxs)
		out := make([]SkillToolInputMapping, 0, len(idxs))
		for _, i := range idxs {
			sl := toolMapSlots[i]
			hasAny := sl.toolID != "" || sl.toolVersion != "" || sl.targetParameter != "" ||
				sl.skillInputName != "" || strings.TrimSpace(sl.literalValue) != "" ||
				(sl.hasLiteralJSON && strings.TrimSpace(sl.literalValueJSON) != "") ||
				sl.secretRefID != "" || sl.entityRefID != "" || sl.queryAssetID != ""
			if !hasAny {
				continue
			}
			srcKind := SkillIOMappingSourceKind(sl.sourceKind)
			if srcKind == "" {
				switch {
				case sl.secretRefID != "":
					srcKind = SkillIOMappingSourceSecretRef
				case sl.entityRefID != "":
					srcKind = SkillIOMappingSourceEntityRef
				case sl.queryAssetID != "":
					srcKind = SkillIOMappingSourceAssetRef
				case sl.skillInputName != "":
					srcKind = SkillIOMappingSourceSkillInput
				case strings.TrimSpace(sl.literalValue) != "" || (sl.hasLiteralJSON && strings.TrimSpace(sl.literalValueJSON) != ""):
					srcKind = SkillIOMappingSourceLiteral
				}
			}
			m := SkillToolInputMapping{
				ToolID:          sl.toolID,
				ToolVersion:     sl.toolVersion,
				TargetParameter: sl.targetParameter,
				SourceKind:      srcKind,
				SkillInputName:  sl.skillInputName,
				Required:        sl.required,
				IsSensitive:     sl.isSensitive,
				Description:     sl.description,
			}
			switch srcKind {
			case SkillIOMappingSourceSecretRef:
				if strings.TrimSpace(sl.literalValue) != "" || (sl.hasLiteralJSON && strings.TrimSpace(sl.literalValueJSON) != "") || sl.secretRefID == "" {
					return "", meta, "", http.StatusBadRequest
				}
				m.SecretRef = &SecretReference{
					RefID:       sl.secretRefID,
					Owner:       "Settings",
					SecretType:  sl.secretType,
					IsMasked:    true,
					MaskedValue: "***",
				}
				m.IsSensitive = true
			case SkillIOMappingSourceEntityRef:
				if sl.entityRefID == "" {
					return "", meta, "", http.StatusBadRequest
				}
				m.EntityRef = &EntityReference{RefID: sl.entityRefID, Kind: sl.entityKind}
			case SkillIOMappingSourceAssetRef:
				if sl.queryAssetID == "" {
					return "", meta, "", http.StatusBadRequest
				}
				m.QueryAssetRef = &QueryAssetReference{AssetID: sl.queryAssetID}
			case SkillIOMappingSourceLiteral:
				if sl.hasLiteralJSON && strings.TrimSpace(sl.literalValueJSON) != "" {
					if strings.TrimSpace(sl.literalValue) != "" {
						return "", meta, "", http.StatusBadRequest
					}
					var typed any
					if err := json.Unmarshal([]byte(sl.literalValueJSON), &typed); err != nil {
						return "", meta, "", http.StatusBadRequest
					}
					m.LiteralValue = typed
				} else if strings.TrimSpace(sl.literalValue) != "" {
					m.LiteralValue = sl.literalValue
				}
			}
			out = append(out, m)
		}
		if len(out) > 0 {
			flat["tool_input_mappings"] = out
		}
	}
	if len(outMapSlots) > 0 {
		idxs := make([]int, 0, len(outMapSlots))
		for i := range outMapSlots {
			idxs = append(idxs, i)
		}
		sort.Ints(idxs)
		out := make([]SkillConsumerOutputMapping, 0, len(idxs))
		for _, i := range idxs {
			sl := outMapSlots[i]
			if sl.skillOutputName == "" && sl.consumerProduct == "" && sl.consumerField == "" && sl.sourceToolID == "" {
				continue
			}
			out = append(out, SkillConsumerOutputMapping{
				SkillOutputName:       sl.skillOutputName,
				ConsumerProduct:       sl.consumerProduct,
				ConsumerField:         sl.consumerField,
				FunctionalType:        sl.functionalType,
				SourceToolID:          sl.sourceToolID,
				SourceToolVersion:     sl.sourceToolVersion,
				SourceToolOutputField: sl.sourceToolOutputField,
				Required:              sl.required,
				IsSensitive:           sl.isSensitive,
				Description:           sl.description,
			})
		}
		if len(out) > 0 {
			flat["consumer_output_mappings"] = out
		}
	}
	if len(subwfInSlots) > 0 {
		idxs := make([]int, 0, len(subwfInSlots))
		for i := range subwfInSlots {
			idxs = append(idxs, i)
		}
		sort.Ints(idxs)
		out := make([]SubworkflowInputMapping, 0, len(idxs))
		for _, i := range idxs {
			sl := subwfInSlots[i]
			if sl.targetInput == "" && sl.sourceRef == "" && sl.secretRefID == "" {
				continue
			}
			sk := SubworkflowSourceKind(sl.sourceKind)
			if sk == "" {
				if sl.secretRefID != "" {
					sk = SubworkflowSourceSecretRef
				} else {
					sk = SubworkflowSourceWorkflowInput
				}
			}
			out = append(out, SubworkflowInputMapping{
				ParentSourceKind:       sk,
				ParentSourceRef:        sl.sourceRef,
				ParentFunctionalType:   FunctionalType(sl.funcType),
				TargetSubworkflowInput: sl.targetInput,
				Required:               sl.required,
				Sensitive:              sl.sensitive,
				SecretRefID:            sl.secretRefID,
				Description:            sl.description,
			})
		}
		// Always emit explicit array (including empty []) when inmap_* slots were submitted so
		// clearing the last mapping in the browser editor is distinguished from an omitted update.
		flat["input_mappings"] = out
	}
	if len(subwfRetSlots) > 0 {
		idxs := make([]int, 0, len(subwfRetSlots))
		for i := range subwfRetSlots {
			idxs = append(idxs, i)
		}
		sort.Ints(idxs)
		out := make([]SubworkflowReturnMapping, 0, len(idxs))
		for _, i := range idxs {
			sl := subwfRetSlots[i]
			if sl.subOutput == "" && sl.parentRef == "" {
				continue
			}
			out = append(out, SubworkflowReturnMapping{
				SubworkflowOutputName:      sl.subOutput,
				SubworkflowFunctionalType:  FunctionalType(sl.subType),
				ParentTargetRef:            sl.parentRef,
				ParentTargetFunctionalType: FunctionalType(sl.parentType),
				Required:                   sl.required,
				Sensitive:                  sl.sensitive,
				Description:                sl.description,
			})
		}
		flat["return_mappings"] = out
	}
	if len(subwfFailSlots) > 0 {
		idxs := make([]int, 0, len(subwfFailSlots))
		for i := range subwfFailSlots {
			idxs = append(idxs, i)
		}
		sort.Ints(idxs)
		out := make([]SubworkflowFailureMapping, 0, len(idxs))
		for _, i := range idxs {
			sl := subwfFailSlots[i]
			if sl.failureMode == "" && sl.parentOutcome == "" {
				continue
			}
			out = append(out, SubworkflowFailureMapping{
				SubworkflowFailureMode: sl.failureMode,
				ParentOutcomeCode:      sl.parentOutcome,
				PropagateToParent:      sl.propagate,
				FallbackStepNodeID:     sl.fallbackNode,
				Note:                   sl.note,
			})
		}
		flat["failure_mappings"] = out
	}
	assembleContractParams := func(slots map[int]*formSubwfContractParamSlot) []SubworkflowParamSpec {
		if len(slots) == 0 {
			return nil
		}
		idxs := make([]int, 0, len(slots))
		for i := range slots {
			idxs = append(idxs, i)
		}
		sort.Ints(idxs)
		out := make([]SubworkflowParamSpec, 0, len(idxs))
		for _, i := range idxs {
			sl := slots[i]
			if sl.name == "" {
				continue
			}
			out = append(out, SubworkflowParamSpec{
				Name:               sl.name,
				FunctionalType:     FunctionalType(sl.funcType),
				Required:           sl.required,
				Sensitive:          sl.sensitive,
				HasExplicitDefault: sl.hasExplicitDefault,
				Description:        sl.description,
			})
		}
		return out
	}
	if cin := assembleContractParams(ioInSlots); len(cin) > 0 {
		flat["inputs"] = cin
	}
	if cout := assembleContractParams(ioOutSlots); len(cout) > 0 {
		flat["outputs"] = cout
	}
	encoded, mErr := json.Marshal(flat)
	if mErr != nil {
		return "", meta, "", http.StatusBadRequest
	}
	dec := json.NewDecoder(strings.NewReader(string(encoded)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return "", meta, "", http.StatusBadRequest
	}
	return csrfField, meta, "", http.StatusOK
}

func coerceFormLiteralBindingValue(funcType, raw string) (any, bool) {
	ft := strings.ToLower(strings.TrimSpace(funcType))
	if ft != "" {
		ft = string(NormalizeFunctionalType(ft))
	}
	switch ft {
	case string(FunctionalTypeInteger), "int":
		n, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
		if err != nil {
			return nil, false
		}
		return n, true
	case string(FunctionalTypeNumber), "float":
		f, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
		if err != nil {
			return nil, false
		}
		return f, true
	case string(FunctionalTypeBoolean), "bool":
		tr := strings.TrimSpace(raw)
		if strings.EqualFold(tr, "true") {
			return true, true
		}
		if strings.EqualFold(tr, "false") {
			return false, true
		}
		return nil, false
	case string(FunctionalTypeArray), string(FunctionalTypeObject), "json":
		var parsed any
		if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
			return nil, false
		}
		return parsed, true
	default:
		return raw, true
	}
}
