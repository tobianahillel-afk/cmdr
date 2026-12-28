package platformsettings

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
	maxSettingsHTTPBodyBytes     = 64 << 10
	maxSettingsSessionStoreBytes = 4 << 20
)

var (
	// ErrSettingsSessionUnauthorized signals missing, malformed, revoked, or conflicting session credentials.
	ErrSettingsSessionUnauthorized = errors.New("settings-session-unauthorized")
	// ErrSettingsSessionExpired signals an expired session credential.
	ErrSettingsSessionExpired = errors.New("settings-session-expired")
)

// SettingsSessionResolver authenticates an HTTP request strictly server-side and returns
// the verified Platform Settings AuthContext (including server-verified StepUp evidence).
type SettingsSessionResolver interface {
	ResolveSettingsSession(r *http.Request) (context.Context, AuthContext, error)
}

type registeredSettingsSession struct {
	auth      AuthContext
	expiresAt time.Time
	revoked   bool
}

type durableSettingsSessionRecord struct {
	TokenSHA256 string      `json:"token_sha256"`
	Auth        AuthContext `json:"auth"`
	ExpiresAt   time.Time   `json:"expires_at"`
	Revoked     bool        `json:"revoked"`
}

type durableSettingsPermissionOverride struct {
	PrincipalID string   `json:"principal_id"`
	TenantID    string   `json:"tenant_id"`
	Revoked     []string `json:"revoked,omitempty"`
	Granted     []string `json:"granted,omitempty"`
}

type durableSettingsSessionSnapshot struct {
	SchemaVersion       int                                 `json:"schema_version"`
	Sessions            []durableSettingsSessionRecord      `json:"sessions"`
	PermissionOverrides []durableSettingsPermissionOverride `json:"permission_overrides,omitempty"`
}

type principalScopeKey struct {
	principalID string
	tenantID    string
}

type stepUpState struct {
	verified    bool
	verifiedAt  time.Time
	evidenceRef string
}

// VerifiedSettingsSessionResolver is a first-party, fail-closed server-side SettingsSessionResolver.
// Sessions are keyed exclusively by SHA-256 token digests, identity bindings are immutable,
// revoked tokens cannot be resurrected, duplicate or dual Authorization/cookie credentials fail closed,
// and Step-Up authentication state is strictly server-resolved (never client-supplied).
type VerifiedSettingsSessionResolver struct {
	mu                    sync.RWMutex
	sessions              map[[32]byte]registeredSettingsSession
	localRevoked          map[[32]byte]bool
	revokedPerms          map[principalScopeKey]map[string]bool
	failedLocalRevokedPrm map[principalScopeKey]map[string]bool
	grantedPerms          map[principalScopeKey]map[string]bool
	stepUpOverrides       map[principalScopeKey]stepUpState
	offlineOverride       map[principalScopeKey]bool
	now                   func() time.Time
	storePath             string
}

// NewVerifiedSettingsSessionResolver constructs an in-memory, fail-closed VerifiedSettingsSessionResolver.
func NewVerifiedSettingsSessionResolver() *VerifiedSettingsSessionResolver {
	return &VerifiedSettingsSessionResolver{
		sessions:              make(map[[32]byte]registeredSettingsSession),
		localRevoked:          make(map[[32]byte]bool),
		revokedPerms:          make(map[principalScopeKey]map[string]bool),
		failedLocalRevokedPrm: make(map[principalScopeKey]map[string]bool),
		grantedPerms:          make(map[principalScopeKey]map[string]bool),
		stepUpOverrides:       make(map[principalScopeKey]stepUpState),
		offlineOverride:       make(map[principalScopeKey]bool),
		now:                   func() time.Time { return time.Now().UTC() },
	}
}

// NewDurableVerifiedSettingsSessionResolver opens or initializes a file-backed VerifiedSettingsSessionResolver
// persisting ONLY SHA-256 token digests, validated AuthContext scopes, expiries, and permanent revocations (0600, atomic).
func NewDurableVerifiedSettingsSessionResolver(path string) (*VerifiedSettingsSessionResolver, error) {
	if strings.TrimSpace(path) == "" {
		return nil, ErrInvalidIdentifier
	}
	clean := filepath.Clean(path)
	r := NewVerifiedSettingsSessionResolver()
	r.storePath = clean
	unlock, err := acquireFileLock(context.Background(), clean)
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
func (r *VerifiedSettingsSessionResolver) WithClock(fn func() time.Time) *VerifiedSettingsSessionResolver {
	if r != nil && fn != nil {
		r.mu.Lock()
		r.now = fn
		r.mu.Unlock()
	}
	return r
}

// IsDurable reports whether sessions and revocations persist atomically to disk.
func (r *VerifiedSettingsSessionResolver) IsDurable() bool {
	if r == nil {
		return false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.storePath != ""
}

func cloneSettingsAuthContext(a AuthContext) AuthContext {
	cp := a
	if a.AuthorizedTenants != nil {
		cp.AuthorizedTenants = append([]string(nil), a.AuthorizedTenants...)
	}
	if a.AuthorizedEnvironments != nil {
		cp.AuthorizedEnvironments = append([]string(nil), a.AuthorizedEnvironments...)
	}
	if a.Permissions != nil {
		cp.Permissions = make(map[string]bool, len(a.Permissions))
		for k, v := range a.Permissions {
			cp.Permissions[k] = v
		}
	}
	return cp
}

func validateSettingsSessionAuth(auth AuthContext) error {
	if !validIdentifier(auth.PrincipalID) || isWildcardScope(auth.PrincipalID) {
		return ErrSettingsSessionUnauthorized
	}
	if !validIdentifier(auth.TenantID) || isWildcardScope(auth.TenantID) {
		return ErrSettingsSessionUnauthorized
	}
	if auth.EnvironmentID != "" && (!validIdentifier(auth.EnvironmentID) || isWildcardScope(auth.EnvironmentID)) {
		return ErrSettingsSessionUnauthorized
	}
	if auth.ExplicitAuthorizedTenants || auth.AuthorizedTenants != nil {
		for _, t := range auth.AuthorizedTenants {
			if !validIdentifier(t) || isWildcardScope(t) {
				return ErrSettingsSessionUnauthorized
			}
		}
	}
	if auth.ExplicitAuthorizedEnvironments || auth.AuthorizedEnvironments != nil {
		for _, e := range auth.AuthorizedEnvironments {
			if !validIdentifier(e) || isWildcardScope(e) {
				return ErrSettingsSessionUnauthorized
			}
		}
	}
	if err := validateCallerScope(auth, auth.TenantID, auth.EnvironmentID); err != nil {
		return ErrSettingsSessionUnauthorized
	}
	return nil
}

func settingsPermissionAliases(perm string) []string {
	p := strings.TrimSpace(perm)
	if p == "" {
		return nil
	}
	out := []string{p}
	var alias string
	switch p {
	case PermPlatformSettingsTenantRead:
		alias = PermSettingsTenantRead
	case PermSettingsTenantRead:
		alias = PermPlatformSettingsTenantRead
	case PermPlatformSettingsTenantManage:
		alias = PermSettingsTenantManage
	case PermSettingsTenantManage:
		alias = PermPlatformSettingsTenantManage
	case PermPlatformSettingsSecretRefRead:
		alias = PermSettingsSecretReadMetadata
	case PermSettingsSecretReadMetadata:
		alias = PermPlatformSettingsSecretRefRead
	case PermPlatformSettingsSecretRefManage:
		alias = PermSettingsSecretManage
	case PermSettingsSecretManage:
		alias = PermPlatformSettingsSecretRefManage
	case PermPlatformSettingsModelProviderRead:
		alias = PermSettingsModelRead
	case PermSettingsModelRead:
		alias = PermPlatformSettingsModelProviderRead
	case PermPlatformSettingsModelProviderManage:
		alias = PermSettingsModelManage
	case PermSettingsModelManage:
		alias = PermPlatformSettingsModelProviderManage
	case PermPlatformSettingsIntegrationRead:
		alias = PermSettingsSourceRead
	case PermSettingsSourceRead:
		alias = PermPlatformSettingsIntegrationRead
	case PermPlatformSettingsIntegrationManage:
		alias = PermSettingsSourceManage
	case PermSettingsSourceManage:
		alias = PermPlatformSettingsIntegrationManage
	case PermPlatformSettingsSandboxRead:
		alias = PermSettingsSandboxRead
	case PermSettingsSandboxRead:
		alias = PermPlatformSettingsSandboxRead
	case PermPlatformSettingsSandboxManage:
		alias = PermSettingsSandboxManage
	case PermSettingsSandboxManage:
		alias = PermPlatformSettingsSandboxManage
	}
	if alias != "" && alias != p {
		out = append(out, alias)
	}
	return out
}

func (r *VerifiedSettingsSessionResolver) loadLocked() error {
	if r.storePath == "" {
		return nil
	}
	data, exists, err := readBoundedSnapshotFile(r.storePath, maxSettingsSessionStoreBytes)
	if err != nil {
		return err
	}
	if !exists {
		r.sessions = make(map[[32]byte]registeredSettingsSession)
		r.revokedPerms = make(map[principalScopeKey]map[string]bool)
		r.grantedPerms = make(map[principalScopeKey]map[string]bool)
		return nil
	}
	if len(data) == 0 {
		return fmt.Errorf("%w: truncated empty settings session store", ErrCorruptSnapshot)
	}
	var snap durableSettingsSessionSnapshot
	if err := unmarshalStrictJSON(data, &snap); err != nil {
		return fmt.Errorf("%w: %v", ErrCorruptSnapshot, err)
	}
	if snap.SchemaVersion != 1 {
		return fmt.Errorf("%w: unsupported session schema_version %d", ErrCorruptSnapshot, snap.SchemaVersion)
	}
	loaded := make(map[[32]byte]registeredSettingsSession, len(snap.Sessions))
	for _, rec := range snap.Sessions {
		rawDigest, dErr := hex.DecodeString(rec.TokenSHA256)
		if dErr != nil || len(rawDigest) != 32 || rec.ExpiresAt.IsZero() {
			return fmt.Errorf("%w: invalid session digest or expiry", ErrCorruptSnapshot)
		}
		if err := validateSettingsSessionAuth(rec.Auth); err != nil {
			return fmt.Errorf("%w: invalid session auth scope", ErrCorruptSnapshot)
		}
		var d [32]byte
		copy(d[:], rawDigest)
		if _, dup := loaded[d]; dup {
			return fmt.Errorf("%w: duplicate session digest", ErrCorruptSnapshot)
		}
		loaded[d] = registeredSettingsSession{
			auth:      cloneSettingsAuthContext(rec.Auth),
			expiresAt: rec.ExpiresAt.UTC(),
			revoked:   rec.Revoked,
		}
	}
	loadedRevoked := make(map[principalScopeKey]map[string]bool, len(snap.PermissionOverrides))
	loadedGranted := make(map[principalScopeKey]map[string]bool, len(snap.PermissionOverrides))
	seenOverrideKeys := make(map[principalScopeKey]bool, len(snap.PermissionOverrides))
	for _, ov := range snap.PermissionOverrides {
		if !validIdentifier(ov.PrincipalID) || isWildcardScope(ov.PrincipalID) ||
			!validIdentifier(ov.TenantID) || isWildcardScope(ov.TenantID) {
			return fmt.Errorf("%w: invalid permission override scope", ErrCorruptSnapshot)
		}
		k := principalScopeKey{principalID: ov.PrincipalID, tenantID: ov.TenantID}
		if seenOverrideKeys[k] {
			return fmt.Errorf("%w: duplicate permission override scope", ErrCorruptSnapshot)
		}
		seenOverrideKeys[k] = true
		if len(ov.Revoked) > 0 {
			loadedRevoked[k] = make(map[string]bool, len(ov.Revoked))
			for _, p := range ov.Revoked {
				if strings.TrimSpace(p) == "" {
					return fmt.Errorf("%w: empty revoked permission entry", ErrCorruptSnapshot)
				}
				for _, a := range settingsPermissionAliases(p) {
					loadedRevoked[k][a] = true
				}
			}
		}
		if len(ov.Granted) > 0 {
			loadedGranted[k] = make(map[string]bool, len(ov.Granted))
			for _, p := range ov.Granted {
				if strings.TrimSpace(p) == "" {
					return fmt.Errorf("%w: empty granted permission entry", ErrCorruptSnapshot)
				}
				for _, a := range settingsPermissionAliases(p) {
					if loadedRevoked[k][a] {
						return fmt.Errorf("%w: conflicting granted and revoked permission %q", ErrCorruptSnapshot, a)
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

func cloneSettingsPermOverrideMap(src map[principalScopeKey]map[string]bool) map[principalScopeKey]map[string]bool {
	dst := make(map[principalScopeKey]map[string]bool, len(src))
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

func (r *VerifiedSettingsSessionResolver) persistCandidateLocked(
	candidate map[[32]byte]registeredSettingsSession,
	revoked map[principalScopeKey]map[string]bool,
	granted map[principalScopeKey]map[string]bool,
) error {
	if r.storePath == "" {
		return nil
	}
	recs := make([]durableSettingsSessionRecord, 0, len(candidate))
	for d, s := range candidate {
		recs = append(recs, durableSettingsSessionRecord{
			TokenSHA256: hex.EncodeToString(d[:]),
			Auth:        cloneSettingsAuthContext(s.auth),
			ExpiresAt:   s.expiresAt.UTC(),
			Revoked:     s.revoked,
		})
	}
	sort.Slice(recs, func(i, j int) bool { return recs[i].TokenSHA256 < recs[j].TokenSHA256 })

	scopeKeys := make(map[principalScopeKey]bool)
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
	overrides := make([]durableSettingsPermissionOverride, 0, len(scopeKeys))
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
			overrides = append(overrides, durableSettingsPermissionOverride{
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

	payload, err := json.MarshalIndent(durableSettingsSessionSnapshot{
		SchemaVersion:       1,
		Sessions:            recs,
		PermissionOverrides: overrides,
	}, "", "  ")
	if err != nil {
		return err
	}
	payload = append(payload, '\n')
	return writeSnapshotFileAtomic(r.storePath, payload, maxSettingsSessionStoreBytes)
}

func cloneSettingsSessionMap(src map[[32]byte]registeredSettingsSession) map[[32]byte]registeredSettingsSession {
	dst := make(map[[32]byte]registeredSettingsSession, len(src))
	for k, v := range src {
		dst[k] = registeredSettingsSession{
			auth:      cloneSettingsAuthContext(v.auth),
			expiresAt: v.expiresAt,
			revoked:   v.revoked,
		}
	}
	return dst
}

func (r *VerifiedSettingsSessionResolver) lockAndReload(ctx context.Context) (func(), error) {
	r.mu.Lock()
	if r.storePath == "" {
		return func() { r.mu.Unlock() }, nil
	}
	unlockFile, err := acquireFileLock(ctx, r.storePath)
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
func (r *VerifiedSettingsSessionResolver) RegisterSession(token string, auth AuthContext, expiresAt time.Time) error {
	if r == nil || len(strings.TrimSpace(token)) < 8 || strings.TrimSpace(token) != token || expiresAt.IsZero() {
		return ErrSettingsSessionUnauthorized
	}
	if err := validateSettingsSessionAuth(auth); err != nil {
		return err
	}
	unlock, err := r.lockAndReload(context.Background())
	if err != nil {
		return err
	}
	defer unlock()
	digest := sha256.Sum256([]byte(token))
	if r.localRevoked[digest] {
		return ErrSettingsSessionUnauthorized
	}
	if _, exists := r.sessions[digest]; exists {
		return ErrSettingsSessionUnauthorized
	}
	candidate := cloneSettingsSessionMap(r.sessions)
	candidate[digest] = registeredSettingsSession{
		auth:      cloneSettingsAuthContext(auth),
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
func (r *VerifiedSettingsSessionResolver) RevokeSession(token string) error {
	if r == nil || strings.TrimSpace(token) == "" {
		return nil
	}
	digest := sha256.Sum256([]byte(token))
	// Record monotonic in-process revocation BEFORE any disk/lock I/O (fail-closed P1-3).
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
		candidate := cloneSettingsSessionMap(r.sessions)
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
func (r *VerifiedSettingsSessionResolver) RevokePermission(principalID, tenantID, perm string) {
	if r == nil {
		return
	}
	aliases := settingsPermissionAliases(perm)
	if len(aliases) == 0 {
		return
	}
	k := principalScopeKey{principalID: principalID, tenantID: tenantID}
	// Apply fail-closed in-process revocation BEFORE any disk/lock I/O.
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
	if !validIdentifier(principalID) || isWildcardScope(principalID) ||
		!validIdentifier(tenantID) || isWildcardScope(tenantID) {
		return
	}
	unlock, err := r.lockAndReload(context.Background())
	if err != nil {
		return
	}
	defer unlock()
	candRevoked := cloneSettingsPermOverrideMap(r.revokedPerms)
	candGranted := cloneSettingsPermOverrideMap(r.grantedPerms)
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
func (r *VerifiedSettingsSessionResolver) GrantPermission(principalID, tenantID, perm string) {
	if r == nil {
		return
	}
	aliases := settingsPermissionAliases(perm)
	if len(aliases) == 0 {
		return
	}
	k := principalScopeKey{principalID: principalID, tenantID: tenantID}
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
	if !validIdentifier(principalID) || isWildcardScope(principalID) ||
		!validIdentifier(tenantID) || isWildcardScope(tenantID) {
		return
	}
	unlock, err := r.lockAndReload(context.Background())
	if err != nil {
		return
	}
	defer unlock()
	candRevoked := cloneSettingsPermOverrideMap(r.revokedPerms)
	candGranted := cloneSettingsPermOverrideMap(r.grantedPerms)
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

// SetStepUp records server-verified step-up authentication state for (principalID, tenantID).
func (r *VerifiedSettingsSessionResolver) SetStepUp(principalID, tenantID string, verified bool, verifiedAt time.Time, evidenceRef string) {
	if r == nil {
		return
	}
	k := principalScopeKey{principalID: principalID, tenantID: tenantID}
	r.mu.Lock()
	r.stepUpOverrides[k] = stepUpState{
		verified:    verified,
		verifiedAt:  verifiedAt.UTC(),
		evidenceRef: evidenceRef,
	}
	r.mu.Unlock()
}

// SetOffline toggles server-side offline read-only mode for (principalID, tenantID).
func (r *VerifiedSettingsSessionResolver) SetOffline(principalID, tenantID string, offline bool) {
	if r == nil {
		return
	}
	k := principalScopeKey{principalID: principalID, tenantID: tenantID}
	r.mu.Lock()
	r.offlineOverride[k] = offline
	r.mu.Unlock()
}

func extractSettingsRequestToken(r *http.Request) (string, bool) {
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

func settingsRequestCredentialDigest(r *http.Request) string {
	tok, ok := extractSettingsRequestToken(r)
	if !ok {
		return ""
	}
	sum := sha256.Sum256([]byte(tok))
	return hex.EncodeToString(sum[:])
}

// ResolveSettingsSession validates the single-channel Bearer or cmdr_session credential
// against the durable session registry and applies live server-side permission/step-up/offline state.
func (r *VerifiedSettingsSessionResolver) ResolveSettingsSession(req *http.Request) (context.Context, AuthContext, error) {
	if r == nil || req == nil {
		return nil, AuthContext{}, ErrSettingsSessionUnauthorized
	}
	tok, ok := extractSettingsRequestToken(req)
	if !ok {
		return nil, AuthContext{}, ErrSettingsSessionUnauthorized
	}
	unlock, err := r.lockAndReload(req.Context())
	if err != nil {
		return nil, AuthContext{}, ErrSettingsSessionUnauthorized
	}
	defer unlock()
	digest := sha256.Sum256([]byte(tok))
	if r.localRevoked[digest] {
		return nil, AuthContext{}, ErrSettingsSessionUnauthorized
	}
	rec, exists := r.sessions[digest]
	if !exists || rec.revoked {
		return nil, AuthContext{}, ErrSettingsSessionUnauthorized
	}
	now := r.now().UTC()
	if !now.Before(rec.expiresAt) {
		return nil, AuthContext{}, ErrSettingsSessionExpired
	}
	auth := cloneSettingsAuthContext(rec.auth)
	if auth.Permissions == nil {
		auth.Permissions = make(map[string]bool)
	}
	k := principalScopeKey{principalID: auth.PrincipalID, tenantID: auth.TenantID}
	for p := range r.grantedPerms[k] {
		for _, a := range settingsPermissionAliases(p) {
			auth.Permissions[a] = true
		}
	}
	for p := range r.revokedPerms[k] {
		for _, a := range settingsPermissionAliases(p) {
			delete(auth.Permissions, a)
		}
	}
	for p := range r.failedLocalRevokedPrm[k] {
		for _, a := range settingsPermissionAliases(p) {
			delete(auth.Permissions, a)
		}
	}
	if su, hasSU := r.stepUpOverrides[k]; hasSU {
		auth.StepUpVerified = su.verified
		auth.StepUpVerifiedAt = su.verifiedAt
		auth.StepUpEvidenceRef = su.evidenceRef
	}
	if off, hasOff := r.offlineOverride[k]; hasOff {
		auth.Offline = off
	}
	if err := validateSettingsSessionAuth(auth); err != nil {
		return nil, AuthContext{}, ErrSettingsSessionUnauthorized
	}
	return req.Context(), auth, nil
}

// ApplyLiveOverrides reloads durable permission/step-up/offline overrides and applies them to a base Settings AuthContext (fail-closed on error).
func (r *VerifiedSettingsSessionResolver) ApplyLiveOverrides(ctx context.Context, base AuthContext) (AuthContext, error) {
	if r == nil {
		return AuthContext{}, ErrSettingsSessionUnauthorized
	}
	if ctx == nil {
		ctx = context.Background()
	}
	unlock, err := r.lockAndReload(ctx)
	if err != nil {
		return AuthContext{}, ErrSettingsSessionUnauthorized
	}
	defer unlock()
	auth := cloneSettingsAuthContext(base)
	if auth.Permissions == nil {
		auth.Permissions = make(map[string]bool)
	}
	k := principalScopeKey{principalID: auth.PrincipalID, tenantID: auth.TenantID}
	for p := range r.grantedPerms[k] {
		for _, a := range settingsPermissionAliases(p) {
			auth.Permissions[a] = true
		}
	}
	for p := range r.revokedPerms[k] {
		for _, a := range settingsPermissionAliases(p) {
			delete(auth.Permissions, a)
		}
	}
	for p := range r.failedLocalRevokedPrm[k] {
		for _, a := range settingsPermissionAliases(p) {
			delete(auth.Permissions, a)
		}
	}
	if su, hasSU := r.stepUpOverrides[k]; hasSU {
		auth.StepUpVerified = su.verified
		auth.StepUpVerifiedAt = su.verifiedAt
		auth.StepUpEvidenceRef = su.evidenceRef
	}
	if off, hasOff := r.offlineOverride[k]; hasOff {
		auth.Offline = off
	}
	if err := validateSettingsSessionAuth(auth); err != nil {
		return AuthContext{}, ErrSettingsSessionUnauthorized
	}
	return auth, nil
}

// ResolveActiveAuthForScope reloads durable sessions and returns the active, live-override-adjusted
// Settings AuthContext for (principalID, tenantID, envID). Multiple active sessions intersect base
// permissions (fail-closed, never escalating a narrower session).
func (r *VerifiedSettingsSessionResolver) ResolveActiveAuthForScope(ctx context.Context, principalID, tenantID, envID string) (AuthContext, bool) {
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
		rec registeredSettingsSession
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
	auth := cloneSettingsAuthContext(matched[0].rec.auth)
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
	k := principalScopeKey{principalID: auth.PrincipalID, tenantID: auth.TenantID}
	for p := range r.grantedPerms[k] {
		for _, a := range settingsPermissionAliases(p) {
			auth.Permissions[a] = true
		}
	}
	for p := range r.revokedPerms[k] {
		for _, a := range settingsPermissionAliases(p) {
			delete(auth.Permissions, a)
		}
	}
	for p := range r.failedLocalRevokedPrm[k] {
		for _, a := range settingsPermissionAliases(p) {
			delete(auth.Permissions, a)
		}
	}
	if su, hasSU := r.stepUpOverrides[k]; hasSU {
		auth.StepUpVerified = su.verified
		auth.StepUpVerifiedAt = su.verifiedAt
		auth.StepUpEvidenceRef = su.evidenceRef
	}
	if off, hasOff := r.offlineOverride[k]; hasOff {
		auth.Offline = off
	}
	if err := validateSettingsSessionAuth(auth); err != nil {
		return AuthContext{}, false
	}
	return auth, true
}

// ComputeSettingsCSRFTokenForRequest derives a session- and credential-digest-bound HMAC-SHA256 CSRF token.
func ComputeSettingsCSRFTokenForRequest(secret []byte, auth AuthContext, r *http.Request) string {
	mac := hmac.New(sha256.New, secret)
	credDigest := settingsRequestCredentialDigest(r)
	parts := []string{"cmdr-settings-csrf-v2", auth.PrincipalID, auth.TenantID, auth.EnvironmentID, credDigest}
	for _, p := range parts {
		_, _ = mac.Write([]byte(fmt.Sprintf("%d:%s|", len(p), p)))
	}
	return hex.EncodeToString(mac.Sum(nil))
}

// VerifySettingsCSRFTokenForRequest verifies a request-bound CSRF token in constant time.
func VerifySettingsCSRFTokenForRequest(secret []byte, auth AuthContext, r *http.Request, candidate string) bool {
	if len(secret) < 32 || len(candidate) != 64 {
		return false
	}
	expected := ComputeSettingsCSRFTokenForRequest(secret, auth, r)
	return subtle.ConstantTimeCompare([]byte(expected), []byte(candidate)) == 1
}

func checkSettingsSameOrigin(r *http.Request) bool {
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

func setSettingsSecurityHeaders(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; base-uri 'none'; form-action 'self'; frame-ancestors 'none'")
	w.Header().Del("Access-Control-Allow-Origin")
}

func writeSettingsJSON(w http.ResponseWriter, status int, payload any) {
	setSettingsSecurityHeaders(w)
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	raw, err := json.Marshal(payload)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":"internal-error"}` + "\n"))
		return
	}
	w.WriteHeader(status)
	_, _ = w.Write(append(raw, '\n'))
}

func writeSettingsHTML(w http.ResponseWriter, status int, body string) {
	setSettingsSecurityHeaders(w)
	w.Header().Set("Content-Security-Policy", "default-src 'none'; base-uri 'none'; form-action 'self'; frame-ancestors 'none'")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(body)) // #nosec G705 -- every dynamic interpolation is escaped with html.EscapeString under CSP default-src 'none'
}

type settingsFormMeta struct {
	uiFlow  string
	retPath string
	kind    string
}

func decodeSettingsPostBody(w http.ResponseWriter, r *http.Request, dst any) (string, settingsFormMeta, int) {
	if r.URL.RawQuery != "" || r.Body == nil {
		return "", settingsFormMeta{}, http.StatusBadRequest
	}
	media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || (media != "application/json" && media != "application/x-www-form-urlencoded") {
		return "", settingsFormMeta{}, http.StatusUnsupportedMediaType
	}
	if media == "application/json" {
		raw, rErr := io.ReadAll(http.MaxBytesReader(w, r.Body, maxSettingsHTTPBodyBytes))
		if rErr != nil || len(raw) == 0 {
			return "", settingsFormMeta{}, http.StatusBadRequest
		}
		var top map[string]json.RawMessage
		decTop := json.NewDecoder(strings.NewReader(string(raw)))
		if err := decTop.Decode(&top); err != nil || top == nil {
			return "", settingsFormMeta{}, http.StatusBadRequest
		}
		var trailing any
		if err := decTop.Decode(&trailing); err != io.EOF {
			return "", settingsFormMeta{}, http.StatusBadRequest
		}
		var csrfField string
		if rawCSRF, ok := top["_csrf"]; ok {
			if err := json.Unmarshal(rawCSRF, &csrfField); err != nil {
				return "", settingsFormMeta{}, http.StatusBadRequest
			}
			delete(top, "_csrf")
		}
		cleaned, mErr := json.Marshal(top)
		if mErr != nil {
			return "", settingsFormMeta{}, http.StatusBadRequest
		}
		dec := json.NewDecoder(strings.NewReader(string(cleaned)))
		dec.DisallowUnknownFields()
		if err := dec.Decode(dst); err != nil {
			return "", settingsFormMeta{}, http.StatusBadRequest
		}
		return strings.TrimSpace(csrfField), settingsFormMeta{}, http.StatusOK
	}
	raw, rErr := io.ReadAll(http.MaxBytesReader(w, r.Body, maxSettingsHTTPBodyBytes))
	if rErr != nil {
		return "", settingsFormMeta{}, http.StatusBadRequest
	}
	vals, pErr := url.ParseQuery(string(raw))
	if pErr != nil {
		return "", settingsFormMeta{}, http.StatusBadRequest
	}
	flat := make(map[string]any, len(vals))
	var csrfField string
	var meta settingsFormMeta
	// Pre-extract HTML PRG metadata deterministically before parsing payload fields so
	// Go map iteration order never alters HTML error negotiation or return context (L2 P2-6).
	if vs := vals["_ui_flow"]; len(vs) == 1 && len(vs[0]) <= 2048 && !strings.ContainsAny(vs[0], "\x00\r\n") {
		v := strings.TrimSpace(vs[0])
		if v == "" || v == "prg" {
			meta.uiFlow = v
		}
	}
	if vs := vals["_return"]; len(vs) == 1 && len(vs[0]) <= 2048 && !strings.ContainsAny(vs[0], "\x00\r\n") {
		if isSyntacticallySafeSettingsReturnPath(vs[0]) {
			meta.retPath = strings.TrimSpace(vs[0])
		}
	}
	if vs := vals["_kind"]; len(vs) == 1 && len(vs[0]) <= 2048 && !strings.ContainsAny(vs[0], "\x00\r\n") {
		v := strings.TrimSpace(vs[0])
		if v != "" && DependencyKind(v).IsValid() {
			meta.kind = v
		}
	}
	for k, vs := range vals {
		if len(vs) != 1 || len(vs[0]) > 2048 || strings.ContainsAny(vs[0], "\x00\r\n") {
			return "", meta, http.StatusBadRequest
		}
		switch k {
		case "_csrf":
			csrfField = strings.TrimSpace(vs[0])
			continue
		case "_ui_flow":
			v := strings.TrimSpace(vs[0])
			if v != "" && v != "prg" {
				return "", meta, http.StatusBadRequest
			}
			continue
		case "_return":
			continue
		case "_kind":
			v := strings.TrimSpace(vs[0])
			if v != "" && !DependencyKind(v).IsValid() {
				return "", meta, http.StatusBadRequest
			}
			continue
		}
		switch k {
		case "expected_version":
			num, sErr := strconv.ParseUint(strings.TrimSpace(vs[0]), 10, 64)
			if sErr != nil {
				return "", meta, http.StatusBadRequest
			}
			flat[k] = num
		case "revoked":
			tr := strings.TrimSpace(vs[0])
			switch {
			case strings.EqualFold(tr, "true"):
				flat[k] = true
			case strings.EqualFold(tr, "false"):
				flat[k] = false
			default:
				return "", meta, http.StatusBadRequest
			}
		case "allowed_consumers", "allowed_scopes", "compatible_asset_kinds", "constraints":
			parts := make([]string, 0)
			for _, p := range strings.Split(vs[0], ",") {
				if tr := strings.TrimSpace(p); tr != "" {
					parts = append(parts, tr)
				}
			}
			flat[k] = parts
		default:
			flat[k] = vs[0]
		}
	}
	encoded, mErr := json.Marshal(flat)
	if mErr != nil {
		return "", meta, http.StatusBadRequest
	}
	dec := json.NewDecoder(strings.NewReader(string(encoded)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return "", meta, http.StatusBadRequest
	}
	return csrfField, meta, http.StatusOK
}
