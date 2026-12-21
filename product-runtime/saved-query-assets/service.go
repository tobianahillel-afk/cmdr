package savedqueryassets

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	eventsearch "github.com/tobianahillel-afk/cmdr/product-runtime/event-search"
)

// Canonical CAP-INV-006 lifecycle states, sharing scopes, permissions, and errors.
type AssetLifecycleState string

const (
	LifecycleDraft        AssetLifecycleState = "draft"
	LifecycleValidated    AssetLifecycleState = "validated"
	LifecycleShared       AssetLifecycleState = "shared"
	LifecycleIncompatible AssetLifecycleState = "incompatible"
	LifecycleDeprecated   AssetLifecycleState = "deprecated"
	LifecycleSuperseded   AssetLifecycleState = "superseded"
	LifecycleArchived     AssetLifecycleState = "archived"
)

func (s AssetLifecycleState) IsValid() bool {
	switch s {
	case LifecycleDraft, LifecycleValidated, LifecycleShared, LifecycleIncompatible,
		LifecycleDeprecated, LifecycleSuperseded, LifecycleArchived:
		return true
	default:
		return false
	}
}

type SharingScope string

const (
	SharePersonal SharingScope = "personal"
	ShareTeam     SharingScope = "team"
	ShareTenant   SharingScope = "tenant"
)

func (s SharingScope) IsValid() bool {
	return s == SharePersonal || s == ShareTeam || s == ShareTenant
}

const (
	PermissionQueryRead   = "perm.shared-capabilities.query.read"
	PermissionQueryManage = "perm.shared-capabilities.query.manage"

	ErrorDetectionRuleConversionForbidden ErrorCode = "detection-rule-conversion-forbidden"
	ErrorSavedViewConflationForbidden     ErrorCode = "saved-view-conflation-forbidden"
	ErrorAssetNotFound                    ErrorCode = "asset-not-found"
	ErrorAssetAlreadyExists               ErrorCode = "asset-already-exists"
	ErrorImmutableVersion                 ErrorCode = "immutable-version"
	ErrorArchivedAssetReadOnly            ErrorCode = "archived-asset-read-only"
	ErrorSupersessionCycle                ErrorCode = "supersession-cycle"
	ErrorConcurrencyConflict              ErrorCode = "concurrency-conflict"
	ErrorInvalidQueryText                 ErrorCode = "invalid-query-text"
	ErrorSecretForbidden                  ErrorCode = "secret-forbidden"

	maxAssetSnapshotBytes = 16 << 20
)

var (
	ErrAssetStoreInvalid  = errors.New("invalid saved query asset store")
	ErrAssetStoreNotFound = errors.New("saved query asset not found")
	ErrAssetStoreExists   = errors.New("saved query asset already exists")
	ErrAssetStoreVersion  = errors.New("saved query asset immutable version conflict")
	ErrAssetStoreConflict = errors.New("saved query asset revision conflict")
	ErrAssetStoreCycle    = errors.New("saved query asset supersession cycle")
)

// CallerContext carries trusted caller identity, tenant/environment scope, teams, and permissions.
type CallerContext struct {
	PrincipalID            string
	ActiveTenantRef        string
	AuthorizedTenants      []string
	ActiveEnvironmentRef   string
	AuthorizedEnvironments []string
	Teams                  []string
	Permissions            []string
}

func (c CallerContext) hasPerm(p string) bool {
	for _, perm := range c.Permissions {
		if perm == p {
			return true
		}
	}
	return false
}

func (c CallerContext) inTeam(team string) bool {
	for _, t := range c.Teams {
		if t == team {
			return true
		}
	}
	return false
}

// ParameterSpec defines a functional parameter on a Saved Search or Query Asset.
type ParameterSpec struct {
	Name         string `json:"name"`
	Kind         string `json:"kind"` // string, integer, timestamp, identifier
	Required     bool   `json:"required"`
	DefaultValue string `json:"default_value,omitempty"`
}

// ValidationRecord records a dated compatibility evaluation against live Data Sources.
type ValidationRecord struct {
	CheckedAt   time.Time       `json:"checked_at"`
	State       ValidationState `json:"state"`
	Diagnostics []string        `json:"diagnostics,omitempty"`
}

// AssetAuditEntry records immutable governance provenance on every CAP-INV-006 lifecycle change.
type AssetAuditEntry struct {
	EventID       string    `json:"event_id"`
	At            time.Time `json:"at"`
	ActorRef      string    `json:"actor_ref"`
	TenantRef     string    `json:"tenant_ref"`
	Action        string    `json:"action"`
	AssetID       string    `json:"asset_id"`
	QueryVersion  string    `json:"query_version"`
	Reason        string    `json:"reason,omitempty"`
	CorrelationID string    `json:"correlation_id"`
}

// ExecutionRunLink records an immutable link to an Event Search execution launched from this asset.
type ExecutionRunLink struct {
	JobID          string               `json:"job_id"`
	RunID          string               `json:"run_id"`
	EnvironmentRef string               `json:"environment_ref"`
	QueryVersion   string               `json:"query_version"`
	ActorRef       string               `json:"actor_ref"`
	ExecutedAt     time.Time            `json:"executed_at"`
	State          eventsearch.JobState `json:"state"`
	CorrelationID  string               `json:"correlation_id"`
}

// SavedQueryAssetRecord is the canonical versioned Saved Search or Query Asset owned by Investigate.
// It explicitly separates itself from Shared Saved Views and Detection Rules.
type SavedQueryAssetRecord struct {
	AssetID                string              `json:"asset_id"`
	TenantRef              string              `json:"tenant_ref"`
	EnvironmentRef         string              `json:"environment_ref,omitempty"`
	AssetKind              AssetKind           `json:"asset_kind"`
	Name                   string              `json:"name"`
	Description            string              `json:"description,omitempty"`
	QueryRef               string              `json:"query_ref"`
	QueryVersion           string              `json:"query_version"`
	QueryText              string              `json:"query_text"`
	AuthorRef              string              `json:"author_ref"`
	LifecycleState         AssetLifecycleState `json:"lifecycle_state"`
	ValidationState        ValidationState     `json:"validation_state"`
	LastValidation         *ValidationRecord   `json:"last_validation,omitempty"`
	SharingScope           SharingScope        `json:"sharing_scope"`
	AllowedTeams           []string            `json:"allowed_teams,omitempty"`
	AllowedPrincipals      []string            `json:"allowed_principals,omitempty"`
	Parameters             []ParameterSpec     `json:"parameters,omitempty"`
	RequiredSourceIDs      []string            `json:"required_source_ids"`
	RequiredFieldsBySource map[string][]string `json:"required_fields_by_source"`
	LineageRef             string              `json:"lineage_ref,omitempty"`
	LineageVersion         string              `json:"lineage_version,omitempty"`
	DeprecationReason      string              `json:"deprecation_reason,omitempty"`
	ReplacementAssetRef    string              `json:"replacement_asset_ref,omitempty"`
	SupersedesAssetRef     string              `json:"supersedes_asset_ref,omitempty"`
	SupersededByAssetRef   string              `json:"superseded_by_asset_ref,omitempty"`
	LinkedHuntRefs         []string            `json:"linked_hunt_refs,omitempty"`
	LinkedCaseRefs         []string            `json:"linked_case_refs,omitempty"`
	Revision               uint64              `json:"revision"`
	CreatedAt              time.Time           `json:"created_at"`
	UpdatedAt              time.Time           `json:"updated_at"`
	AuditTrail             []AssetAuditEntry   `json:"audit_trail,omitempty"`
	IsSavedView            bool                `json:"is_saved_view"`
	IsDetectionRule        bool                `json:"is_detection_rule"`
}

// Clone returns an isolated deep copy of r.
func (r *SavedQueryAssetRecord) Clone() *SavedQueryAssetRecord {
	if r == nil {
		return nil
	}
	cp := *r
	if r.LastValidation != nil {
		lv := *r.LastValidation
		lv.Diagnostics = append([]string(nil), r.LastValidation.Diagnostics...)
		cp.LastValidation = &lv
	}
	cp.AllowedTeams = append([]string(nil), r.AllowedTeams...)
	cp.AllowedPrincipals = append([]string(nil), r.AllowedPrincipals...)
	cp.Parameters = append([]ParameterSpec(nil), r.Parameters...)
	cp.RequiredSourceIDs = append([]string(nil), r.RequiredSourceIDs...)
	if r.RequiredFieldsBySource != nil {
		cp.RequiredFieldsBySource = make(map[string][]string, len(r.RequiredFieldsBySource))
		for k, v := range r.RequiredFieldsBySource {
			cp.RequiredFieldsBySource[k] = append([]string(nil), v...)
		}
	}
	cp.LinkedHuntRefs = append([]string(nil), r.LinkedHuntRefs...)
	cp.LinkedCaseRefs = append([]string(nil), r.LinkedCaseRefs...)
	cp.AuditTrail = append([]AssetAuditEntry(nil), r.AuditTrail...)
	return &cp
}

func (r *SavedQueryAssetRecord) parameterNames() []string {
	out := make([]string, 0, len(r.Parameters))
	for _, p := range r.Parameters {
		out = append(out, p.Name)
	}
	return out
}

func (r *SavedQueryAssetRecord) visibleTo(caller CallerContext) bool {
	if r == nil || caller.PrincipalID == "" || !containsValidScope(caller.AuthorizedTenants, r.TenantRef) {
		return false
	}
	if caller.ActiveTenantRef != "" && caller.ActiveTenantRef != r.TenantRef {
		return false
	}
	if r.EnvironmentRef != "" {
		if !containsValidScope(caller.AuthorizedEnvironments, r.EnvironmentRef) {
			return false
		}
		if caller.ActiveEnvironmentRef != "" && caller.ActiveEnvironmentRef != r.EnvironmentRef {
			return false
		}
	}
	if r.AuthorRef == caller.PrincipalID {
		return true
	}
	switch r.SharingScope {
	case ShareTenant:
		return true
	case ShareTeam:
		for _, p := range r.AllowedPrincipals {
			if p == caller.PrincipalID {
				return true
			}
		}
		for _, team := range r.AllowedTeams {
			if caller.inTeam(team) {
				return true
			}
		}
		return false
	default:
		return false
	}
}

func (r *SavedQueryAssetRecord) canMutate(caller CallerContext) bool {
	return r != nil && r.visibleTo(caller) && validScopeRef(caller.PrincipalID) && r.AuthorRef == caller.PrincipalID
}

// SourceSchemaCatalog resolves live Platform Settings (CAP-SET-012) Data Source & field schemas.
type SourceSchemaCatalog interface {
	ResolveSourceSchema(ctx context.Context, tenantRef, sourceID string, fieldNames []string) (ResolvedSource, error)
}

// EnvironmentSourceSchemaCatalog extends SourceSchemaCatalog with environment-scoped
// Data Source & field schema resolution (INV-C08 / CAP-SET-012).
type EnvironmentSourceSchemaCatalog interface {
	SourceSchemaCatalog
	ResolveSourceSchemaForEnvironment(ctx context.Context, tenantRef, environmentRef, sourceID string, fieldNames []string) (ResolvedSource, error)
}

func resolveSourceSchemaWithEnv(ctx context.Context, catalog SourceSchemaCatalog, tenantRef, envRef, sourceID string, fieldNames []string) (ResolvedSource, error) {
	if isNilInterface(catalog) {
		return ResolvedSource{}, ErrAssetStoreInvalid
	}
	if envCat, ok := catalog.(EnvironmentSourceSchemaCatalog); ok && strings.TrimSpace(envRef) != "" {
		return envCat.ResolveSourceSchemaForEnvironment(ctx, tenantRef, envRef, sourceID, fieldNames)
	}
	return catalog.ResolveSourceSchema(ctx, tenantRef, sourceID, fieldNames)
}

// -------------------------------------------------------------------------
// Durable Atomic Versioned Store (InMemory & File)
// -------------------------------------------------------------------------

type SavedQueryAssetStore interface {
	Create(ctx context.Context, rec *SavedQueryAssetRecord) error
	Get(ctx context.Context, tenantRef, assetID string) (*SavedQueryAssetRecord, error)
	GetVersion(ctx context.Context, tenantRef, assetID, queryVersion string) (*SavedQueryAssetRecord, error)
	List(ctx context.Context, tenantRef string) ([]*SavedQueryAssetRecord, error)
	ListVersions(ctx context.Context, tenantRef, assetID string) ([]*SavedQueryAssetRecord, error)
	CompareAndSwap(ctx context.Context, expectedRevision uint64, rec *SavedQueryAssetRecord) error
	RegisterNewVersion(ctx context.Context, expectedRevision uint64, rec *SavedQueryAssetRecord) error
	RecordSupersessionAtomic(ctx context.Context, tenantRef, olderID, newerID string, mutate func(older, newer *SavedQueryAssetRecord) error) (*SavedQueryAssetRecord, *SavedQueryAssetRecord, error)
	AppendExecutionLink(ctx context.Context, tenantRef, assetID string, link ExecutionRunLink) error
	ListExecutionLinks(ctx context.Context, tenantRef, assetID string) ([]ExecutionRunLink, error)
}

type assetKey struct {
	tenantRef string
	assetID   string
}

type assetVerKey struct {
	tenantRef    string
	assetID      string
	queryVersion string
}

var (
	errAssetArchived       = errors.New("saved query asset is archived and read-only")
	errAssetMutationDenied = errors.New("saved query asset mutation denied")
	errReplacementDenied   = errors.New("replacement asset access denied")
)

type persistedAssetRuns struct {
	TenantRef string             `json:"tenant_ref"`
	AssetID   string             `json:"asset_id"`
	Links     []ExecutionRunLink `json:"links"`
}

func validateExecutionRunLink(link ExecutionRunLink) error {
	if !validScopeRef(link.JobID) || isWildcardScope(link.JobID) ||
		!validScopeRef(link.RunID) || isWildcardScope(link.RunID) ||
		!validScopeRef(link.EnvironmentRef) || isWildcardScope(link.EnvironmentRef) ||
		!validScopeRef(link.QueryVersion) || isWildcardScope(link.QueryVersion) ||
		!validScopeRef(link.ActorRef) || isWildcardScope(link.ActorRef) ||
		eventsearch.ContainsRawSecret(link.CorrelationID) {
		return ErrAssetStoreInvalid
	}
	return nil
}

type InMemorySavedQueryAssetStore struct {
	mu       sync.RWMutex
	latest   map[assetKey]*SavedQueryAssetRecord
	versions map[assetVerKey]*SavedQueryAssetRecord
	runs     map[assetKey][]ExecutionRunLink
	onCommit func([]*SavedQueryAssetRecord, []*SavedQueryAssetRecord, []persistedAssetRuns) error
}

func NewInMemorySavedQueryAssetStore() *InMemorySavedQueryAssetStore {
	return &InMemorySavedQueryAssetStore{
		latest:   make(map[assetKey]*SavedQueryAssetRecord),
		versions: make(map[assetVerKey]*SavedQueryAssetRecord),
		runs:     make(map[assetKey][]ExecutionRunLink),
	}
}

func validateAssetRecord(rec *SavedQueryAssetRecord) error {
	if rec == nil {
		return ErrAssetStoreInvalid
	}
	if !validScopeRef(rec.TenantRef) || isWildcardScope(rec.TenantRef) ||
		!validScopeRef(rec.AssetID) || isWildcardScope(rec.AssetID) ||
		(rec.AssetKind != AssetSavedSearch && rec.AssetKind != AssetQueryAsset) ||
		!validScopeRef(rec.QueryRef) || isWildcardScope(rec.QueryRef) ||
		!validScopeRef(rec.QueryVersion) || isWildcardScope(rec.QueryVersion) ||
		strings.TrimSpace(rec.AuthorRef) == "" || !validScopeRef(rec.AuthorRef) ||
		!rec.LifecycleState.IsValid() || !rec.SharingScope.IsValid() ||
		rec.Revision == 0 || rec.CreatedAt.IsZero() || rec.UpdatedAt.IsZero() {
		return ErrAssetStoreInvalid
	}
	if rec.EnvironmentRef != "" && (!validScopeRef(rec.EnvironmentRef) || isWildcardScope(rec.EnvironmentRef)) {
		return ErrAssetStoreInvalid
	}
	if rec.IsSavedView || rec.IsDetectionRule {
		return fmt.Errorf("%w: non-equivalence invariant violated", ErrAssetStoreInvalid)
	}
	if !eventsearch.ValidateQueryTemplateStructure(rec.QueryText) || eventsearch.ContainsRawSecret(rec.QueryText) {
		return ErrAssetStoreInvalid
	}
	if len(rec.RequiredSourceIDs) == 0 {
		return ErrAssetStoreInvalid
	}
	for _, s := range rec.RequiredSourceIDs {
		if !validScopeRef(s) || isWildcardScope(s) {
			return ErrAssetStoreInvalid
		}
	}
	return nil
}

func (s *InMemorySavedQueryAssetStore) snapshotLocked() ([]*SavedQueryAssetRecord, []*SavedQueryAssetRecord, []persistedAssetRuns) {
	lat := make([]*SavedQueryAssetRecord, 0, len(s.latest))
	for _, r := range s.latest {
		lat = append(lat, r.Clone())
	}
	sort.Slice(lat, func(i, j int) bool {
		if lat[i].TenantRef != lat[j].TenantRef {
			return lat[i].TenantRef < lat[j].TenantRef
		}
		return lat[i].AssetID < lat[j].AssetID
	})
	vers := make([]*SavedQueryAssetRecord, 0, len(s.versions))
	for _, r := range s.versions {
		vers = append(vers, r.Clone())
	}
	sort.Slice(vers, func(i, j int) bool {
		if vers[i].TenantRef != vers[j].TenantRef {
			return vers[i].TenantRef < vers[j].TenantRef
		}
		if vers[i].AssetID != vers[j].AssetID {
			return vers[i].AssetID < vers[j].AssetID
		}
		return vers[i].QueryVersion < vers[j].QueryVersion
	})
	runCopy := make([]persistedAssetRuns, 0, len(s.runs))
	for k, list := range s.runs {
		if len(list) == 0 {
			continue
		}
		runCopy = append(runCopy, persistedAssetRuns{
			TenantRef: k.tenantRef,
			AssetID:   k.assetID,
			Links:     append([]ExecutionRunLink(nil), list...),
		})
	}
	sort.Slice(runCopy, func(i, j int) bool {
		if runCopy[i].TenantRef != runCopy[j].TenantRef {
			return runCopy[i].TenantRef < runCopy[j].TenantRef
		}
		return runCopy[i].AssetID < runCopy[j].AssetID
	})
	return lat, vers, runCopy
}

func (s *InMemorySavedQueryAssetStore) Create(ctx context.Context, rec *SavedQueryAssetRecord) error {
	if s == nil {
		return ErrAssetStoreInvalid
	}
	if ctx == nil {
		return context.Canceled
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err := validateAssetRecord(rec); err != nil {
		return err
	}
	k := assetKey{tenantRef: rec.TenantRef, assetID: rec.AssetID}
	vk := assetVerKey{tenantRef: rec.TenantRef, assetID: rec.AssetID, queryVersion: rec.QueryVersion}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.latest[k]; exists {
		return ErrAssetStoreExists
	}
	// Enforce unique (TenantRef, QueryRef) so no user can shadow another user's QueryRef (P1-3).
	for _, existing := range s.latest {
		if existing.TenantRef == rec.TenantRef && existing.QueryRef == rec.QueryRef {
			return ErrAssetStoreExists
		}
	}
	if _, vExists := s.versions[vk]; vExists {
		return ErrAssetStoreVersion
	}
	cp := rec.Clone()
	s.latest[k] = cp
	s.versions[vk] = cp.Clone()
	if s.onCommit != nil {
		lat, vers, runs := s.snapshotLocked()
		if err := s.onCommit(lat, vers, runs); err != nil {
			delete(s.latest, k)
			delete(s.versions, vk)
			return fmt.Errorf("%w: persist create: %v", ErrAssetStoreInvalid, err)
		}
	}
	return nil
}

func (s *InMemorySavedQueryAssetStore) Get(ctx context.Context, tenantRef, assetID string) (*SavedQueryAssetRecord, error) {
	if s == nil {
		return nil, ErrAssetStoreInvalid
	}
	if ctx == nil {
		return nil, context.Canceled
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	r, ok := s.latest[assetKey{tenantRef: tenantRef, assetID: assetID}]
	if !ok {
		return nil, ErrAssetStoreNotFound
	}
	return r.Clone(), nil
}

func (s *InMemorySavedQueryAssetStore) GetVersion(ctx context.Context, tenantRef, assetID, queryVersion string) (*SavedQueryAssetRecord, error) {
	if s == nil {
		return nil, ErrAssetStoreInvalid
	}
	if ctx == nil {
		return nil, context.Canceled
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	r, ok := s.versions[assetVerKey{tenantRef: tenantRef, assetID: assetID, queryVersion: queryVersion}]
	if !ok {
		return nil, ErrAssetStoreNotFound
	}
	return r.Clone(), nil
}

func (s *InMemorySavedQueryAssetStore) List(ctx context.Context, tenantRef string) ([]*SavedQueryAssetRecord, error) {
	if s == nil {
		return nil, ErrAssetStoreInvalid
	}
	if ctx == nil {
		return nil, context.Canceled
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]*SavedQueryAssetRecord, 0)
	for _, r := range s.latest {
		if r.TenantRef == tenantRef {
			out = append(out, r.Clone())
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].AssetID < out[j].AssetID })
	return out, nil
}

func (s *InMemorySavedQueryAssetStore) ListVersions(ctx context.Context, tenantRef, assetID string) ([]*SavedQueryAssetRecord, error) {
	if s == nil {
		return nil, ErrAssetStoreInvalid
	}
	if ctx == nil {
		return nil, context.Canceled
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]*SavedQueryAssetRecord, 0)
	for vk, r := range s.versions {
		if vk.tenantRef == tenantRef && vk.assetID == assetID {
			out = append(out, r.Clone())
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].QueryVersion < out[j].QueryVersion })
	return out, nil
}

func (s *InMemorySavedQueryAssetStore) CompareAndSwap(ctx context.Context, expectedRevision uint64, rec *SavedQueryAssetRecord) error {
	if s == nil {
		return ErrAssetStoreInvalid
	}
	if ctx == nil {
		return context.Canceled
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err := validateAssetRecord(rec); err != nil {
		return err
	}
	k := assetKey{tenantRef: rec.TenantRef, assetID: rec.AssetID}
	s.mu.Lock()
	defer s.mu.Unlock()
	cur, ok := s.latest[k]
	if !ok {
		return ErrAssetStoreNotFound
	}
	if cur.LifecycleState == LifecycleArchived {
		return errAssetArchived
	}
	if cur.Revision != expectedRevision || rec.Revision != expectedRevision+1 {
		return ErrAssetStoreConflict
	}
	// Historical query version text, query_ref, ownership, scope & append-only audit remain immutable (P2-4).
	if rec.QueryVersion != cur.QueryVersion || rec.QueryText != cur.QueryText || rec.QueryRef != cur.QueryRef ||
		rec.EnvironmentRef != cur.EnvironmentRef || rec.AuthorRef != cur.AuthorRef || !rec.CreatedAt.Equal(cur.CreatedAt) ||
		len(rec.AuditTrail) < len(cur.AuditTrail) {
		return ErrAssetStoreVersion
	}
	prev := cur.Clone()
	vk := assetVerKey{tenantRef: rec.TenantRef, assetID: rec.AssetID, queryVersion: rec.QueryVersion}
	prevVer := s.versions[vk].Clone()
	cp := rec.Clone()
	s.latest[k] = cp
	// Keep historical version query text immutable; sync lifecycle/audit metadata on current version record.
	s.versions[vk] = cp.Clone()
	if s.onCommit != nil {
		lat, vers, runs := s.snapshotLocked()
		if err := s.onCommit(lat, vers, runs); err != nil {
			s.latest[k] = prev
			s.versions[vk] = prevVer
			return fmt.Errorf("%w: persist cas: %v", ErrAssetStoreInvalid, err)
		}
	}
	return nil
}

func (s *InMemorySavedQueryAssetStore) RegisterNewVersion(ctx context.Context, expectedRevision uint64, rec *SavedQueryAssetRecord) error {
	if s == nil {
		return ErrAssetStoreInvalid
	}
	if ctx == nil {
		return context.Canceled
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err := validateAssetRecord(rec); err != nil {
		return err
	}
	k := assetKey{tenantRef: rec.TenantRef, assetID: rec.AssetID}
	vk := assetVerKey{tenantRef: rec.TenantRef, assetID: rec.AssetID, queryVersion: rec.QueryVersion}
	s.mu.Lock()
	defer s.mu.Unlock()
	cur, ok := s.latest[k]
	if !ok {
		return ErrAssetStoreNotFound
	}
	if cur.LifecycleState == LifecycleArchived || cur.LifecycleState == LifecycleSuperseded {
		return errAssetArchived
	}
	if cur.Revision != expectedRevision || rec.Revision != expectedRevision+1 {
		return ErrAssetStoreConflict
	}
	if rec.QueryRef != cur.QueryRef || rec.EnvironmentRef != cur.EnvironmentRef || rec.AuthorRef != cur.AuthorRef ||
		!rec.CreatedAt.Equal(cur.CreatedAt) || len(rec.AuditTrail) < len(cur.AuditTrail) {
		return ErrAssetStoreVersion
	}
	if _, dupVer := s.versions[vk]; dupVer {
		return ErrAssetStoreVersion
	}
	prev := cur.Clone()
	cp := rec.Clone()
	s.latest[k] = cp
	s.versions[vk] = cp.Clone()
	if s.onCommit != nil {
		lat, vers, runs := s.snapshotLocked()
		if err := s.onCommit(lat, vers, runs); err != nil {
			s.latest[k] = prev
			delete(s.versions, vk)
			return fmt.Errorf("%w: persist new version: %v", ErrAssetStoreInvalid, err)
		}
	}
	return nil
}

func (s *InMemorySavedQueryAssetStore) RecordSupersessionAtomic(
	ctx context.Context,
	tenantRef, olderID, newerID string,
	mutate func(older, newer *SavedQueryAssetRecord) error,
) (*SavedQueryAssetRecord, *SavedQueryAssetRecord, error) {
	if s == nil || mutate == nil {
		return nil, nil, ErrAssetStoreInvalid
	}
	if ctx == nil {
		return nil, nil, context.Canceled
	}
	if ctx.Err() != nil {
		return nil, nil, ctx.Err()
	}
	if olderID == newerID {
		return nil, nil, ErrAssetStoreCycle
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	okKey := assetKey{tenantRef: tenantRef, assetID: olderID}
	nkKey := assetKey{tenantRef: tenantRef, assetID: newerID}
	olderCur, ok1 := s.latest[okKey]
	newerCur, ok2 := s.latest[nkKey]
	if !ok1 || !ok2 {
		return nil, nil, ErrAssetStoreNotFound
	}
	if olderCur.LifecycleState == LifecycleArchived || newerCur.LifecycleState == LifecycleArchived {
		return nil, nil, errAssetArchived
	}
	if olderCur.LifecycleState == LifecycleSuperseded || olderCur.SupersededByAssetRef != "" || newerCur.SupersedesAssetRef != "" {
		return nil, nil, ErrAssetStoreConflict
	}
	// Detect transitive cycle: walking newer -> SupersededBy chain must never reach older,
	// and walking older -> Supersedes chain must never reach newer.
	visited := make(map[string]bool)
	for curID := newerID; curID != ""; {
		if curID == olderID {
			return nil, nil, ErrAssetStoreCycle
		}
		if visited[curID] {
			return nil, nil, ErrAssetStoreCycle
		}
		visited[curID] = true
		node := s.latest[assetKey{tenantRef: tenantRef, assetID: curID}]
		if node == nil {
			break
		}
		curID = node.SupersededByAssetRef
	}
	visitedBack := make(map[string]bool)
	for curID := olderID; curID != ""; {
		if curID == newerID {
			return nil, nil, ErrAssetStoreCycle
		}
		if visitedBack[curID] {
			return nil, nil, ErrAssetStoreCycle
		}
		visitedBack[curID] = true
		node := s.latest[assetKey{tenantRef: tenantRef, assetID: curID}]
		if node == nil {
			break
		}
		curID = node.SupersedesAssetRef
	}

	olderNext := olderCur.Clone()
	newerNext := newerCur.Clone()
	if err := mutate(olderNext, newerNext); err != nil {
		return nil, nil, err
	}
	if err := validateAssetRecord(olderNext); err != nil {
		return nil, nil, err
	}
	if err := validateAssetRecord(newerNext); err != nil {
		return nil, nil, err
	}
	// Enforce immutable identity/query/scope/audit invariants on both sides of atomic supersession (P1-5).
	if olderNext.TenantRef != olderCur.TenantRef || olderNext.AssetID != olderCur.AssetID ||
		olderNext.EnvironmentRef != olderCur.EnvironmentRef || olderNext.AuthorRef != olderCur.AuthorRef ||
		olderNext.QueryRef != olderCur.QueryRef || olderNext.QueryVersion != olderCur.QueryVersion ||
		olderNext.QueryText != olderCur.QueryText || !olderNext.CreatedAt.Equal(olderCur.CreatedAt) ||
		len(olderNext.AuditTrail) < len(olderCur.AuditTrail) ||
		newerNext.TenantRef != newerCur.TenantRef || newerNext.AssetID != newerCur.AssetID ||
		newerNext.EnvironmentRef != newerCur.EnvironmentRef || newerNext.AuthorRef != newerCur.AuthorRef ||
		newerNext.QueryRef != newerCur.QueryRef || newerNext.QueryVersion != newerCur.QueryVersion ||
		newerNext.QueryText != newerCur.QueryText || !newerNext.CreatedAt.Equal(newerCur.CreatedAt) ||
		len(newerNext.AuditTrail) < len(newerCur.AuditTrail) {
		return nil, nil, ErrAssetStoreVersion
	}
	prevOlder := olderCur.Clone()
	prevNewer := newerCur.Clone()
	ovk := assetVerKey{tenantRef: tenantRef, assetID: olderID, queryVersion: olderNext.QueryVersion}
	nvk := assetVerKey{tenantRef: tenantRef, assetID: newerID, queryVersion: newerNext.QueryVersion}
	prevOlderVer, hadOlderVer := s.versions[ovk]
	if hadOlderVer {
		prevOlderVer = prevOlderVer.Clone()
	}
	prevNewerVer, hadNewerVer := s.versions[nvk]
	if hadNewerVer {
		prevNewerVer = prevNewerVer.Clone()
	}

	s.latest[okKey] = olderNext.Clone()
	s.latest[nkKey] = newerNext.Clone()
	s.versions[ovk] = olderNext.Clone()
	s.versions[nvk] = newerNext.Clone()

	if s.onCommit != nil {
		lat, vers, runs := s.snapshotLocked()
		if err := s.onCommit(lat, vers, runs); err != nil {
			s.latest[okKey] = prevOlder
			s.latest[nkKey] = prevNewer
			if hadOlderVer {
				s.versions[ovk] = prevOlderVer
			} else {
				delete(s.versions, ovk)
			}
			if hadNewerVer {
				s.versions[nvk] = prevNewerVer
			} else {
				delete(s.versions, nvk)
			}
			return nil, nil, fmt.Errorf("%w: persist supersession: %v", ErrAssetStoreInvalid, err)
		}
	}
	return olderNext.Clone(), newerNext.Clone(), nil
}

func (s *InMemorySavedQueryAssetStore) AppendExecutionLink(ctx context.Context, tenantRef, assetID string, link ExecutionRunLink) error {
	if s == nil {
		return ErrAssetStoreInvalid
	}
	if ctx == nil {
		return context.Canceled
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err := validateExecutionRunLink(link); err != nil {
		return err
	}
	k := assetKey{tenantRef: tenantRef, assetID: assetID}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.latest[k]; !exists {
		return ErrAssetStoreNotFound
	}
	// INV-C10 (Lot 3 P2-2): Match reloadLocked invariant on write — never persist an execution link referencing an unknown version.
	if _, verExists := s.versions[assetVerKey{tenantRef: tenantRef, assetID: assetID, queryVersion: link.QueryVersion}]; !verExists {
		return fmt.Errorf("%w: execution link references unknown query version %s", ErrAssetStoreInvalid, link.QueryVersion)
	}
	prev := append([]ExecutionRunLink(nil), s.runs[k]...)
	s.runs[k] = append(s.runs[k], link)
	if s.onCommit != nil {
		lat, vers, runs := s.snapshotLocked()
		if err := s.onCommit(lat, vers, runs); err != nil {
			s.runs[k] = prev
			return fmt.Errorf("%w: persist execution link: %v", ErrAssetStoreInvalid, err)
		}
	}
	return nil
}

func (s *InMemorySavedQueryAssetStore) ListExecutionLinks(ctx context.Context, tenantRef, assetID string) ([]ExecutionRunLink, error) {
	if s == nil {
		return nil, ErrAssetStoreInvalid
	}
	if ctx == nil {
		return nil, context.Canceled
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return append([]ExecutionRunLink(nil), s.runs[assetKey{tenantRef: tenantRef, assetID: assetID}]...), nil
}

// FileSavedQueryAssetStore persists SavedQueryAssetStore durably with cross-instance
// file locking (Option A: reload-before-read, reload-before-write, 0600 + dir fsync) and
// full INV-C10 orphan-version, supersession-graph, and execution-link integrity validation.
type FileSavedQueryAssetStore struct {
	*InMemorySavedQueryAssetStore
	fileMu   sync.Mutex
	path     string
	maxBytes int
}

type savedAssetSnapshot struct {
	SchemaVersion int                      `json:"schema_version"`
	Assets        []*SavedQueryAssetRecord `json:"assets"`
	Versions      []*SavedQueryAssetRecord `json:"versions"`
	Runs          []persistedAssetRuns     `json:"runs,omitempty"`
}

func (s *FileSavedQueryAssetStore) snapshotLimit() int {
	if s != nil && s.maxBytes > 0 {
		return s.maxBytes
	}
	return maxAssetSnapshotBytes
}

func NewFileSavedQueryAssetStore(path string) (*FileSavedQueryAssetStore, error) {
	clean := filepath.Clean(strings.TrimSpace(path))
	if clean == "" || clean == "." || !filepath.IsAbs(clean) {
		return nil, fmt.Errorf("%w: absolute snapshot path required", ErrAssetStoreInvalid)
	}
	mem := NewInMemorySavedQueryAssetStore()
	store := &FileSavedQueryAssetStore{InMemorySavedQueryAssetStore: mem, path: clean}
	mem.onCommit = store.writeSnapshotAtomic
	unlock, err := acquireSavedQueryFileLock(context.Background(), clean)
	if err != nil {
		return nil, fmt.Errorf("%w: acquire lock: %v", ErrAssetStoreInvalid, err)
	}
	defer unlock()
	if err := store.reloadLocked(); err != nil {
		return nil, err
	}
	return store, nil
}

func (s *FileSavedQueryAssetStore) reloadLocked() error {
	limit := s.snapshotLimit()
	info, err := os.Lstat(s.path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			s.InMemorySavedQueryAssetStore.mu.Lock()
			s.InMemorySavedQueryAssetStore.latest = make(map[assetKey]*SavedQueryAssetRecord)
			s.InMemorySavedQueryAssetStore.versions = make(map[assetVerKey]*SavedQueryAssetRecord)
			s.InMemorySavedQueryAssetStore.runs = make(map[assetKey][]ExecutionRunLink)
			s.InMemorySavedQueryAssetStore.mu.Unlock()
			return nil
		}
		return fmt.Errorf("%w: stat snapshot: %v", ErrAssetStoreInvalid, err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%w: snapshot must be regular file", ErrAssetStoreInvalid)
	}
	f, err := os.Open(s.path) // #nosec G304 -- validated absolute regular file path.
	if err != nil {
		return fmt.Errorf("%w: open snapshot: %v", ErrAssetStoreInvalid, err)
	}
	defer f.Close()
	fInfo, err := f.Stat()
	if err != nil || !fInfo.Mode().IsRegular() || !os.SameFile(info, fInfo) {
		return fmt.Errorf("%w: snapshot identity mismatch", ErrAssetStoreInvalid)
	}
	raw, err := io.ReadAll(io.LimitReader(f, int64(limit)+1))
	if err != nil {
		return fmt.Errorf("%w: read snapshot: %v", ErrAssetStoreInvalid, err)
	}
	if len(raw) > limit {
		return fmt.Errorf("%w: snapshot exceeds limit", ErrAssetStoreInvalid)
	}
	if len(strings.TrimSpace(string(raw))) == 0 {
		return fmt.Errorf("%w: empty or truncated snapshot", ErrAssetStoreInvalid)
	}
	var snap savedAssetSnapshot
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&snap); err != nil {
		return fmt.Errorf("%w: decode snapshot: %v", ErrAssetStoreInvalid, err)
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return fmt.Errorf("%w: trailing snapshot data", ErrAssetStoreInvalid)
	}
	if snap.SchemaVersion != 1 {
		return fmt.Errorf("%w: unsupported schema version %d", ErrAssetStoreInvalid, snap.SchemaVersion)
	}
	loadedLatest := make(map[assetKey]*SavedQueryAssetRecord, len(snap.Assets))
	loadedVersions := make(map[assetVerKey]*SavedQueryAssetRecord, len(snap.Versions)+len(snap.Assets))
	loadedRuns := make(map[assetKey][]ExecutionRunLink, len(snap.Runs))
	seenQueries := make(map[string]bool, len(snap.Assets))
	for _, a := range snap.Assets {
		if err := validateAssetRecord(a); err != nil {
			return fmt.Errorf("%w: invalid persisted asset: %v", ErrAssetStoreInvalid, err)
		}
		if a.UpdatedAt.Before(a.CreatedAt) {
			return fmt.Errorf("%w: persisted asset updated_at precedes created_at", ErrAssetStoreInvalid)
		}
		k := assetKey{tenantRef: a.TenantRef, assetID: a.AssetID}
		if _, dup := loadedLatest[k]; dup {
			return fmt.Errorf("%w: duplicate persisted asset %s", ErrAssetStoreInvalid, a.AssetID)
		}
		qKey := a.TenantRef + "\x00" + a.QueryRef
		if seenQueries[qKey] {
			return fmt.Errorf("%w: duplicate persisted query_ref %s", ErrAssetStoreInvalid, a.QueryRef)
		}
		seenQueries[qKey] = true
		loadedLatest[k] = a.Clone()
		vk := assetVerKey{tenantRef: a.TenantRef, assetID: a.AssetID, queryVersion: a.QueryVersion}
		loadedVersions[vk] = a.Clone()
	}
	seenVers := make(map[assetVerKey]bool, len(snap.Versions))
	for _, v := range snap.Versions {
		if err := validateAssetRecord(v); err != nil {
			return fmt.Errorf("%w: invalid persisted asset version: %v", ErrAssetStoreInvalid, err)
		}
		// INV-C10: Reject orphan historical versions with no parent asset or mismatched environment!
		parent, hasParent := loadedLatest[assetKey{tenantRef: v.TenantRef, assetID: v.AssetID}]
		if !hasParent {
			return fmt.Errorf("%w: orphan persisted asset version %s@%s without parent asset", ErrAssetStoreInvalid, v.AssetID, v.QueryVersion)
		}
		if parent.EnvironmentRef != v.EnvironmentRef || parent.QueryRef != v.QueryRef {
			return fmt.Errorf("%w: persisted asset version %s@%s metadata disagrees with parent", ErrAssetStoreInvalid, v.AssetID, v.QueryVersion)
		}
		vk := assetVerKey{tenantRef: v.TenantRef, assetID: v.AssetID, queryVersion: v.QueryVersion}
		if seenVers[vk] {
			return fmt.Errorf("%w: duplicate persisted asset version %s@%s", ErrAssetStoreInvalid, v.AssetID, v.QueryVersion)
		}
		seenVers[vk] = true
		if existing, exists := loadedVersions[vk]; exists && !reflect.DeepEqual(existing, v) {
			return fmt.Errorf("%w: conflicting latest and version record for %s@%s", ErrAssetStoreInvalid, v.AssetID, v.QueryVersion)
		}
		loadedVersions[vk] = v.Clone()
	}
	// INV-C10: Validate supersession graph integrity (existence, reciprocity, acyclicity, same environment).
	for ak, a := range loadedLatest {
		if a.SupersededByAssetRef != "" {
			if a.SupersededByAssetRef == a.AssetID {
				return fmt.Errorf("%w: self-superseding asset %s", ErrAssetStoreInvalid, a.AssetID)
			}
			newer, ok := loadedLatest[assetKey{tenantRef: ak.tenantRef, assetID: a.SupersededByAssetRef}]
			if !ok || newer.EnvironmentRef != a.EnvironmentRef || newer.SupersedesAssetRef != a.AssetID {
				return fmt.Errorf("%w: broken supersession link %s -> %s", ErrAssetStoreInvalid, a.AssetID, a.SupersededByAssetRef)
			}
		}
		if a.SupersedesAssetRef != "" {
			if a.SupersedesAssetRef == a.AssetID {
				return fmt.Errorf("%w: self-superseding asset %s", ErrAssetStoreInvalid, a.AssetID)
			}
			older, ok := loadedLatest[assetKey{tenantRef: ak.tenantRef, assetID: a.SupersedesAssetRef}]
			if !ok || older.EnvironmentRef != a.EnvironmentRef || older.SupersededByAssetRef != a.AssetID {
				return fmt.Errorf("%w: broken reverse supersession link %s <- %s", ErrAssetStoreInvalid, a.AssetID, a.SupersedesAssetRef)
			}
		}
		visited := map[string]bool{a.AssetID: true}
		for cur := a.SupersededByAssetRef; cur != ""; {
			if visited[cur] {
				return fmt.Errorf("%w: cyclic supersession chain involving %s", ErrAssetStoreInvalid, a.AssetID)
			}
			visited[cur] = true
			node := loadedLatest[assetKey{tenantRef: ak.tenantRef, assetID: cur}]
			if node == nil {
				break
			}
			cur = node.SupersededByAssetRef
		}
	}
	seenRuns := make(map[assetKey]bool, len(snap.Runs))
	for _, pr := range snap.Runs {
		if !validScopeRef(pr.TenantRef) || isWildcardScope(pr.TenantRef) ||
			!validScopeRef(pr.AssetID) || isWildcardScope(pr.AssetID) {
			return fmt.Errorf("%w: invalid persisted run scope", ErrAssetStoreInvalid)
		}
		ak := assetKey{tenantRef: pr.TenantRef, assetID: pr.AssetID}
		if seenRuns[ak] {
			return fmt.Errorf("%w: duplicate persisted run bucket", ErrAssetStoreInvalid)
		}
		if _, exists := loadedLatest[ak]; !exists {
			return fmt.Errorf("%w: persisted run bucket references unknown asset", ErrAssetStoreInvalid)
		}
		for _, link := range pr.Links {
			if err := validateExecutionRunLink(link); err != nil {
				return fmt.Errorf("%w: invalid persisted execution link", ErrAssetStoreInvalid)
			}
			if _, verExists := loadedVersions[assetVerKey{tenantRef: pr.TenantRef, assetID: pr.AssetID, queryVersion: link.QueryVersion}]; !verExists {
				return fmt.Errorf("%w: persisted execution link references unknown query version %s", ErrAssetStoreInvalid, link.QueryVersion)
			}
		}
		seenRuns[ak] = true
		loadedRuns[ak] = append([]ExecutionRunLink(nil), pr.Links...)
	}
	s.InMemorySavedQueryAssetStore.mu.Lock()
	s.InMemorySavedQueryAssetStore.latest = loadedLatest
	s.InMemorySavedQueryAssetStore.versions = loadedVersions
	s.InMemorySavedQueryAssetStore.runs = loadedRuns
	s.InMemorySavedQueryAssetStore.mu.Unlock()
	return nil
}

func (s *FileSavedQueryAssetStore) withFileLock(ctx context.Context, fn func() error) error {
	if s == nil || s.InMemorySavedQueryAssetStore == nil {
		return ErrAssetStoreInvalid
	}
	if ctx == nil {
		return context.Canceled
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	s.fileMu.Lock()
	defer s.fileMu.Unlock()
	unlock, err := acquireSavedQueryFileLock(ctx, s.path)
	if err != nil {
		return err
	}
	defer unlock()
	if err := s.reloadLocked(); err != nil {
		return err
	}
	return fn()
}

func (s *FileSavedQueryAssetStore) Create(ctx context.Context, rec *SavedQueryAssetRecord) error {
	return s.withFileLock(ctx, func() error { return s.InMemorySavedQueryAssetStore.Create(ctx, rec) })
}

func (s *FileSavedQueryAssetStore) Get(ctx context.Context, tenantRef, assetID string) (*SavedQueryAssetRecord, error) {
	var out *SavedQueryAssetRecord
	err := s.withFileLock(ctx, func() error {
		var e error
		out, e = s.InMemorySavedQueryAssetStore.Get(ctx, tenantRef, assetID)
		return e
	})
	return out, err
}

func (s *FileSavedQueryAssetStore) GetVersion(ctx context.Context, tenantRef, assetID, queryVersion string) (*SavedQueryAssetRecord, error) {
	var out *SavedQueryAssetRecord
	err := s.withFileLock(ctx, func() error {
		var e error
		out, e = s.InMemorySavedQueryAssetStore.GetVersion(ctx, tenantRef, assetID, queryVersion)
		return e
	})
	return out, err
}

func (s *FileSavedQueryAssetStore) List(ctx context.Context, tenantRef string) ([]*SavedQueryAssetRecord, error) {
	var out []*SavedQueryAssetRecord
	err := s.withFileLock(ctx, func() error {
		var e error
		out, e = s.InMemorySavedQueryAssetStore.List(ctx, tenantRef)
		return e
	})
	return out, err
}

func (s *FileSavedQueryAssetStore) ListVersions(ctx context.Context, tenantRef, assetID string) ([]*SavedQueryAssetRecord, error) {
	var out []*SavedQueryAssetRecord
	err := s.withFileLock(ctx, func() error {
		var e error
		out, e = s.InMemorySavedQueryAssetStore.ListVersions(ctx, tenantRef, assetID)
		return e
	})
	return out, err
}

func (s *FileSavedQueryAssetStore) CompareAndSwap(ctx context.Context, expectedRevision uint64, rec *SavedQueryAssetRecord) error {
	return s.withFileLock(ctx, func() error { return s.InMemorySavedQueryAssetStore.CompareAndSwap(ctx, expectedRevision, rec) })
}

func (s *FileSavedQueryAssetStore) RegisterNewVersion(ctx context.Context, expectedRevision uint64, rec *SavedQueryAssetRecord) error {
	return s.withFileLock(ctx, func() error { return s.InMemorySavedQueryAssetStore.RegisterNewVersion(ctx, expectedRevision, rec) })
}

func (s *FileSavedQueryAssetStore) RecordSupersessionAtomic(ctx context.Context, tenantRef, olderID, newerID string, mutate func(older, newer *SavedQueryAssetRecord) error) (*SavedQueryAssetRecord, *SavedQueryAssetRecord, error) {
	var o, n *SavedQueryAssetRecord
	err := s.withFileLock(ctx, func() error {
		var e error
		o, n, e = s.InMemorySavedQueryAssetStore.RecordSupersessionAtomic(ctx, tenantRef, olderID, newerID, mutate)
		return e
	})
	return o, n, err
}

func (s *FileSavedQueryAssetStore) AppendExecutionLink(ctx context.Context, tenantRef, assetID string, link ExecutionRunLink) error {
	return s.withFileLock(ctx, func() error { return s.InMemorySavedQueryAssetStore.AppendExecutionLink(ctx, tenantRef, assetID, link) })
}

func (s *FileSavedQueryAssetStore) ListExecutionLinks(ctx context.Context, tenantRef, assetID string) ([]ExecutionRunLink, error) {
	var out []ExecutionRunLink
	err := s.withFileLock(ctx, func() error {
		var e error
		out, e = s.InMemorySavedQueryAssetStore.ListExecutionLinks(ctx, tenantRef, assetID)
		return e
	})
	return out, err
}

func (s *FileSavedQueryAssetStore) writeSnapshotAtomic(assets, versions []*SavedQueryAssetRecord, runs []persistedAssetRuns) error {
	if info, err := os.Lstat(s.path); err == nil && !info.Mode().IsRegular() {
		return fmt.Errorf("%w: snapshot target is not regular file", ErrAssetStoreInvalid)
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	limit := s.snapshotLimit()
	raw, err := json.MarshalIndent(savedAssetSnapshot{
		SchemaVersion: 1,
		Assets:        assets,
		Versions:      versions,
		Runs:          runs,
	}, "", "  ")
	if err != nil {
		return err
	}
	payload := append(raw, '\n')
	if len(payload) > limit {
		return fmt.Errorf("%w: serialized snapshot exceeds %d bytes", ErrAssetStoreInvalid, limit)
	}
	dir := filepath.Dir(s.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".saved-query-assets-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := func() { _ = os.Remove(tmpPath) }
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		cleanup()
		return err
	}
	if _, err := tmp.Write(payload); err != nil {
		_ = tmp.Close()
		cleanup()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		cleanup()
		return err
	}
	if err := tmp.Close(); err != nil {
		cleanup()
		return err
	}
	if err := os.Rename(tmpPath, s.path); err != nil {
		cleanup()
		return err
	}
	return syncSavedQueryDir(dir)
}

// -------------------------------------------------------------------------
// Real CanonicalAssetOwnerResolver (implements AssetOwnerResolver)
// -------------------------------------------------------------------------

// CanonicalAssetOwnerResolver implements AssetOwnerResolver directly against a durable
// SavedQueryAssetStore + SourceSchemaCatalog + trusted CallerContext.
type CanonicalAssetOwnerResolver struct {
	store              SavedQueryAssetStore
	sources            SourceSchemaCatalog
	caller             CallerContext
	environmentRef     string
	pinnedQueryVersion string
}

func NewCanonicalAssetOwnerResolver(store SavedQueryAssetStore, sources SourceSchemaCatalog, caller CallerContext) *CanonicalAssetOwnerResolver {
	return &CanonicalAssetOwnerResolver{
		store:          store,
		sources:        sources,
		caller:         caller,
		environmentRef: caller.ActiveEnvironmentRef,
	}
}

// WithEnvironment binds an explicit target execution environment for environment-scoped
// schema catalog resolution (INV-C08).
func (r *CanonicalAssetOwnerResolver) WithEnvironment(envRef string) *CanonicalAssetOwnerResolver {
	if r != nil && strings.TrimSpace(envRef) != "" {
		r.environmentRef = envRef
	}
	return r
}

// WithQueryVersion binds an explicit immutable historical query version while preserving
// live latest ACL authorization (INV-C01 / INV-C02).
func (r *CanonicalAssetOwnerResolver) WithQueryVersion(version string) *CanonicalAssetOwnerResolver {
	if r != nil {
		r.pinnedQueryVersion = strings.TrimSpace(version)
	}
	return r
}

func (r *CanonicalAssetOwnerResolver) ResolveAsset(ctx context.Context, tenantRef, assetID string, kind AssetKind) (ResolvedAsset, error) {
	if r == nil || isNilInterface(r.store) {
		return ResolvedAsset{}, ErrAssetStoreInvalid
	}
	latest, err := r.store.Get(ctx, tenantRef, assetID)
	if err != nil {
		if errors.Is(err, ErrAssetStoreNotFound) {
			return ResolvedAsset{Exists: false}, nil
		}
		return ResolvedAsset{}, err
	}
	allowed := r.caller.hasPerm(PermissionQueryRead) && latest.visibleTo(r.caller)
	rec := latest
	if r.pinnedQueryVersion != "" && r.pinnedQueryVersion != latest.QueryVersion {
		verRec, vErr := r.store.GetVersion(ctx, tenantRef, assetID, r.pinnedQueryVersion)
		if vErr != nil {
			if errors.Is(vErr, ErrAssetStoreNotFound) {
				return ResolvedAsset{Exists: false}, nil
			}
			return ResolvedAsset{}, vErr
		}
		rec = verRec
	}
	return ResolvedAsset{
		Exists:                 true,
		Allowed:                allowed,
		TenantRef:              rec.TenantRef,
		Kind:                   rec.AssetKind,
		AuthorRef:              latest.AuthorRef,
		ValidationState:        rec.ValidationState,
		QueryRef:               rec.QueryRef,
		QueryVersion:           rec.QueryVersion,
		RequiredSourceIDs:      append([]string(nil), rec.RequiredSourceIDs...),
		RequiredFieldsBySource: cloneFieldsMap(rec.RequiredFieldsBySource),
		ParameterNames:         rec.parameterNames(),
		LineageRef:             latest.LineageRef,
		DeprecationReason:      latest.DeprecationReason,
		ReplacementAssetRef:    latest.ReplacementAssetRef,
	}, nil
}

func (r *CanonicalAssetOwnerResolver) ResolveQuery(ctx context.Context, tenantRef, queryRef, queryVersion string) (ResolvedQuery, error) {
	if r == nil || isNilInterface(r.store) {
		return ResolvedQuery{}, ErrAssetStoreInvalid
	}
	list, err := r.store.List(ctx, tenantRef)
	if err != nil {
		return ResolvedQuery{}, err
	}
	for _, latest := range list {
		if latest.QueryRef != queryRef {
			continue
		}
		verRec, gErr := r.store.GetVersion(ctx, tenantRef, latest.AssetID, queryVersion)
		if gErr != nil {
			continue
		}
		// Authorize against current latest ACL so revoking sharing revokes historical versions too (P1-3).
		allowed := r.caller.hasPerm(PermissionQueryRead) && latest.visibleTo(r.caller)
		return ResolvedQuery{
			Exists:                 true,
			Allowed:                allowed,
			TenantRef:              verRec.TenantRef,
			EnvironmentRef:         verRec.EnvironmentRef,
			Version:                verRec.QueryVersion,
			RequiredSourceIDs:      append([]string(nil), verRec.RequiredSourceIDs...),
			RequiredFieldsBySource: cloneFieldsMap(verRec.RequiredFieldsBySource),
		}, nil
	}
	return ResolvedQuery{Exists: false}, nil
}

func (r *CanonicalAssetOwnerResolver) ResolveSource(ctx context.Context, tenantRef, sourceID string, fieldNames []string) (ResolvedSource, error) {
	if r == nil || isNilInterface(r.sources) {
		return ResolvedSource{}, ErrAssetStoreInvalid
	}
	return resolveSourceSchemaWithEnv(ctx, r.sources, tenantRef, r.environmentRef, sourceID, fieldNames)
}

func (r *CanonicalAssetOwnerResolver) ResolveLinkedAsset(ctx context.Context, tenantRef, linkedAssetRef, _ string) (ResolvedLinkedAsset, error) {
	if r == nil || isNilInterface(r.store) {
		return ResolvedLinkedAsset{}, ErrAssetStoreInvalid
	}
	rec, err := r.store.Get(ctx, tenantRef, linkedAssetRef)
	if err != nil {
		if errors.Is(err, ErrAssetStoreNotFound) {
			return ResolvedLinkedAsset{Exists: false}, nil
		}
		return ResolvedLinkedAsset{}, err
	}
	return ResolvedLinkedAsset{
		Exists:    true,
		Allowed:   r.caller.hasPerm(PermissionQueryRead) && rec.visibleTo(r.caller),
		TenantRef: rec.TenantRef,
	}, nil
}

// -------------------------------------------------------------------------
// SavedQueryAssetService — Full CAP-INV-006 Lifecycle & Event Search Wiring
// -------------------------------------------------------------------------

type SavedQueryAssetService struct {
	store       SavedQueryAssetStore
	sources     SourceSchemaCatalog
	policy      eventsearch.Class2PolicyPort
	coordinator *eventsearch.SearchJobCoordinator
	execStore   eventsearch.QueryExecutionStore
	now         func() time.Time
	seq         uint64
}

func NewSavedQueryAssetService(
	store SavedQueryAssetStore,
	sources SourceSchemaCatalog,
	policy eventsearch.Class2PolicyPort,
	coordinator *eventsearch.SearchJobCoordinator,
) *SavedQueryAssetService {
	if isNilInterface(store) {
		store = NewInMemorySavedQueryAssetStore()
	}
	return &SavedQueryAssetService{
		store:       store,
		sources:     sources,
		policy:      policy,
		coordinator: coordinator,
		now:         func() time.Time { return time.Now().UTC() },
	}
}

func (s *SavedQueryAssetService) WithClock(fn func() time.Time) *SavedQueryAssetService {
	if fn != nil {
		s.now = fn
	}
	return s
}

// WithExecutionStore wires the optional QueryExecutionStore for additional run-binding verification on execution history.
func (s *SavedQueryAssetService) WithExecutionStore(es eventsearch.QueryExecutionStore) *SavedQueryAssetService {
	if s != nil && !isNilInterface(es) {
		s.execStore = es
	}
	return s
}

func (s *SavedQueryAssetService) nextID(prefix string) string {
	n := atomic.AddUint64(&s.seq, 1)
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("%s-%x-%d", prefix, time.Now().UTC().UnixNano(), n)
	}
	return fmt.Sprintf("%s-%s-%d", prefix, hex.EncodeToString(b[:]), n)
}

func (s *SavedQueryAssetService) authorizeClass2(ctx context.Context, caller CallerContext, tenantRef, action, targetRef, corr string) ErrorCode {
	if ctx == nil || ctx.Err() != nil {
		return ErrorMutationOpenDecision
	}
	if !validScopeRef(tenantRef) || isWildcardScope(tenantRef) {
		return ErrorWildcardTenant
	}
	if !containsValidScope(caller.AuthorizedTenants, tenantRef) || caller.ActiveTenantRef != tenantRef {
		return ErrorCrossTenant
	}
	if !validScopeRef(caller.PrincipalID) || !caller.hasPerm(PermissionQueryManage) {
		return ErrorAssetAccessDenied
	}
	if isNilInterface(s.policy) {
		return ErrorMutationOpenDecision
	}
	allowed, _, err := s.policy.CheckClass2Authority(ctx, eventsearch.Class2PolicyRequest{
		Capability:    "CAP-INV-006",
		Action:        action,
		TenantRef:     tenantRef,
		EnvironmentID: caller.ActiveEnvironmentRef,
		ActorRef:      caller.PrincipalID,
		TargetRef:     targetRef,
		CorrelationID: corr,
	})
	if err != nil || !allowed {
		return ErrorMutationOpenDecision
	}
	return ErrorNone
}

type CreateAssetRequest struct {
	TenantRef              string
	EnvironmentRef         string
	AssetID                string
	AssetKind              AssetKind
	Name                   string
	Description            string
	QueryRef               string
	QueryVersion           string
	QueryText              string
	Parameters             []ParameterSpec
	RequiredSourceIDs      []string
	RequiredFieldsBySource map[string][]string
	SharingScope           SharingScope
	CorrelationID          string
}

func (s *SavedQueryAssetService) CreateDraft(ctx context.Context, caller CallerContext, req CreateAssetRequest) (*SavedQueryAssetRecord, ErrorCode) {
	corr := resolveAssetCorr(req.CorrelationID, s.nextID("corr-inv006"))
	if code := s.authorizeClass2(ctx, caller, req.TenantRef, "saved-query-asset.create", req.AssetID, corr); code != ErrorNone {
		return nil, code
	}
	if req.AssetKind != AssetSavedSearch && req.AssetKind != AssetQueryAsset {
		return nil, ErrorInvalidAssetKind
	}
	assetID := strings.TrimSpace(req.AssetID)
	if assetID == "" {
		assetID = s.nextID("sqa")
	}
	if !validScopeRef(assetID) || isWildcardScope(assetID) {
		return nil, ErrorMissingAssetID
	}
	queryRef := strings.TrimSpace(req.QueryRef)
	if queryRef == "" {
		queryRef = "qry-" + assetID
	}
	if !validScopeRef(queryRef) || isWildcardScope(queryRef) {
		return nil, ErrorMissingQueryRef
	}
	queryVer := strings.TrimSpace(req.QueryVersion)
	if queryVer == "" {
		queryVer = "v1"
	}
	if !validScopeRef(queryVer) || isWildcardScope(queryVer) {
		return nil, ErrorMissingQueryVersion
	}
	if !eventsearch.ValidateQueryTemplateStructure(req.QueryText) {
		return nil, ErrorInvalidQueryText
	}
	if eventsearch.ContainsRawSecret(req.QueryText) || eventsearch.ContainsRawSecret(req.Description) || eventsearch.ContainsRawSecret(req.Name) {
		return nil, ErrorSecretForbidden
	}
	if req.EnvironmentRef != "" && (!validScopeRef(req.EnvironmentRef) || isWildcardScope(req.EnvironmentRef) || !containsValidScope(caller.AuthorizedEnvironments, req.EnvironmentRef)) {
		return nil, ErrorUnauthorizedEnvironment
	}
	if code := validateParamsAndSources(req.Parameters, req.RequiredSourceIDs, req.RequiredFieldsBySource); code != ErrorNone {
		return nil, code
	}
	scope := req.SharingScope
	if scope == "" {
		scope = SharePersonal
	}
	// CreateDraft only creates personal drafts; sharing beyond personal requires explicit Share (P1-2).
	if scope != SharePersonal {
		return nil, ErrorInvalidParameter
	}
	now := s.now().UTC()
	name := strings.TrimSpace(req.Name)
	if name == "" {
		name = assetID
	}
	fieldsBySource := cloneFieldsMap(req.RequiredFieldsBySource)
	if fieldsBySource == nil {
		fieldsBySource = make(map[string][]string, len(req.RequiredSourceIDs))
	}
	for _, srcID := range req.RequiredSourceIDs {
		if _, ok := fieldsBySource[srcID]; !ok {
			fieldsBySource[srcID] = []string{}
		}
	}
	rec := &SavedQueryAssetRecord{
		AssetID:                assetID,
		TenantRef:              req.TenantRef,
		EnvironmentRef:         req.EnvironmentRef,
		AssetKind:              req.AssetKind,
		Name:                   name,
		Description:            strings.TrimSpace(req.Description),
		QueryRef:               queryRef,
		QueryVersion:           queryVer,
		QueryText:              strings.TrimSpace(req.QueryText),
		AuthorRef:              caller.PrincipalID,
		LifecycleState:         LifecycleDraft,
		ValidationState:        ValidationStale,
		SharingScope:           scope,
		Parameters:             append([]ParameterSpec(nil), req.Parameters...),
		RequiredSourceIDs:      append([]string(nil), req.RequiredSourceIDs...),
		RequiredFieldsBySource: fieldsBySource,
		Revision:               1,
		CreatedAt:              now,
		UpdatedAt:              now,
		IsSavedView:            false,
		IsDetectionRule:        false,
		AuditTrail: []AssetAuditEntry{{
			EventID: s.nextID("aud-inv006"), At: now, ActorRef: caller.PrincipalID,
			TenantRef: req.TenantRef, Action: "create-draft", AssetID: assetID,
			QueryVersion: queryVer, CorrelationID: corr,
		}},
	}
	if err := s.store.Create(ctx, rec); err != nil {
		if errors.Is(err, ErrAssetStoreExists) {
			return nil, ErrorAssetAlreadyExists
		}
		return nil, ErrorOwnerResolutionFailed
	}
	return rec.Clone(), ErrorNone
}

type SaveNewVersionRequest struct {
	TenantRef              string
	AssetID                string
	ExpectedRevision       uint64
	NewQueryVersion        string
	QueryText              string
	Parameters             []ParameterSpec
	RequiredSourceIDs      []string
	RequiredFieldsBySource map[string][]string
	Reason                 string
	CorrelationID          string
}

func (s *SavedQueryAssetService) SaveNewVersion(ctx context.Context, caller CallerContext, req SaveNewVersionRequest) (*SavedQueryAssetRecord, ErrorCode) {
	corr := resolveAssetCorr(req.CorrelationID, s.nextID("corr-inv006"))
	if code := s.authorizeClass2(ctx, caller, req.TenantRef, "saved-query-asset.new-version", req.AssetID, corr); code != ErrorNone {
		return nil, code
	}
	cur, err := s.store.Get(ctx, req.TenantRef, req.AssetID)
	if err != nil {
		return nil, ErrorAssetNotFound
	}
	if !cur.canMutate(caller) {
		return nil, ErrorAssetAccessDenied
	}
	if cur.LifecycleState == LifecycleArchived || cur.LifecycleState == LifecycleSuperseded {
		return nil, ErrorArchivedAssetReadOnly
	}
	if !validScopeRef(req.NewQueryVersion) || isWildcardScope(req.NewQueryVersion) {
		return nil, ErrorMissingQueryVersion
	}
	if !eventsearch.ValidateQueryTemplateStructure(req.QueryText) {
		return nil, ErrorInvalidQueryText
	}
	if eventsearch.ContainsRawSecret(req.QueryText) || eventsearch.ContainsRawSecret(req.Reason) {
		return nil, ErrorSecretForbidden
	}
	if code := validateParamsAndSources(req.Parameters, req.RequiredSourceIDs, req.RequiredFieldsBySource); code != ErrorNone {
		return nil, code
	}
	now := s.now().UTC()
	next := cur.Clone()
	next.QueryVersion = req.NewQueryVersion
	next.QueryText = strings.TrimSpace(req.QueryText)
	next.Parameters = append([]ParameterSpec(nil), req.Parameters...)
	fieldsBySource := cloneFieldsMap(req.RequiredFieldsBySource)
	if fieldsBySource == nil {
		fieldsBySource = make(map[string][]string, len(req.RequiredSourceIDs))
	}
	for _, srcID := range req.RequiredSourceIDs {
		if _, ok := fieldsBySource[srcID]; !ok {
			fieldsBySource[srcID] = []string{}
		}
	}
	next.RequiredSourceIDs = append([]string(nil), req.RequiredSourceIDs...)
	next.RequiredFieldsBySource = fieldsBySource
	next.ValidationState = ValidationStale
	next.LastValidation = nil
	next.LifecycleState = LifecycleDraft
	next.Revision = req.ExpectedRevision + 1
	next.UpdatedAt = now
	next.AuditTrail = append(next.AuditTrail, AssetAuditEntry{
		EventID: s.nextID("aud-inv006"), At: now, ActorRef: caller.PrincipalID,
		TenantRef: req.TenantRef, Action: "save-new-version", AssetID: cur.AssetID,
		QueryVersion: req.NewQueryVersion, Reason: strings.TrimSpace(req.Reason), CorrelationID: corr,
	})
	if err := s.store.RegisterNewVersion(ctx, req.ExpectedRevision, next); err != nil {
		switch {
		case errors.Is(err, ErrAssetStoreVersion):
			return nil, ErrorImmutableVersion
		case errors.Is(err, ErrAssetStoreConflict):
			return nil, ErrorConcurrencyConflict
		default:
			return nil, ErrorOwnerResolutionFailed
		}
	}
	return next.Clone(), ErrorNone
}

func (s *SavedQueryAssetService) ValidateCompatibility(ctx context.Context, caller CallerContext, tenantRef, assetID, corr string) (*SavedQueryAssetRecord, ErrorCode) {
	corr = resolveAssetCorr(corr, s.nextID("corr-inv006"))
	if code := s.authorizeClass2(ctx, caller, tenantRef, "saved-query-asset.validate", assetID, corr); code != ErrorNone {
		return nil, code
	}
	if isNilInterface(s.sources) {
		return nil, ErrorOwnerResolverRequired
	}
	cur, err := s.store.Get(ctx, tenantRef, assetID)
	if err != nil {
		return nil, ErrorAssetNotFound
	}
	if !cur.canMutate(caller) {
		return nil, ErrorAssetAccessDenied
	}
	if cur.LifecycleState == LifecycleArchived {
		return nil, ErrorArchivedAssetReadOnly
	}
	incompatible := false
	stale := false
	diagnostics := make([]string, 0)
	envRef := cur.EnvironmentRef
	if envRef == "" {
		envRef = caller.ActiveEnvironmentRef
	}
	for _, srcID := range cur.RequiredSourceIDs {
		fields := cur.RequiredFieldsBySource[srcID]
		resSrc, sErr := resolveSourceSchemaWithEnv(ctx, s.sources, tenantRef, envRef, srcID, fields)
		if sErr != nil {
			return nil, ErrorOwnerResolutionFailed
		}
		if !resSrc.Exists || !resSrc.Allowed || resSrc.TenantRef != tenantRef ||
			(resSrc.EnvironmentRef != "" && cur.EnvironmentRef != "" && resSrc.EnvironmentRef != cur.EnvironmentRef) {
			incompatible = true
			diagnostics = append(diagnostics, "source:"+srcID+":unauthorized-or-missing")
			continue
		}
		switch resSrc.State {
		case SourceAvailable:
			// valid
		case SourceStale:
			stale = true
			diagnostics = append(diagnostics, "source:"+srcID+":stale")
		case SourceMissing:
			incompatible = true
			diagnostics = append(diagnostics, "source:"+srcID+":missing")
		default:
			incompatible = true
			diagnostics = append(diagnostics, "source:"+srcID+":invalid-state")
		}
		fieldMap := make(map[string]ResolvedField, len(resSrc.Fields))
		for _, f := range resSrc.Fields {
			fieldMap[f.Name] = f
		}
		for _, reqField := range fields {
			rf, ok := fieldMap[reqField]
			if !ok || !rf.Allowed {
				incompatible = true
				diagnostics = append(diagnostics, "field:"+srcID+"/"+reqField+":incompatible")
				continue
			}
			switch rf.State {
			case FieldAvailable:
				// valid
			case FieldStale:
				stale = true
				diagnostics = append(diagnostics, "field:"+srcID+"/"+reqField+":stale")
			default:
				incompatible = true
				diagnostics = append(diagnostics, "field:"+srcID+"/"+reqField+":incompatible")
			}
		}
	}
	sort.Strings(diagnostics)
	now := s.now().UTC()
	next := cur.Clone()
	switch {
	case incompatible:
		next.ValidationState = ValidationIncompatible
		if next.LifecycleState == LifecycleDraft || next.LifecycleState == LifecycleValidated || next.LifecycleState == LifecycleShared {
			next.LifecycleState = LifecycleIncompatible
		}
	case stale:
		next.ValidationState = ValidationStale
	default:
		next.ValidationState = ValidationValidated
		if next.LifecycleState == LifecycleDraft || next.LifecycleState == LifecycleIncompatible {
			if next.SharingScope != SharePersonal {
				next.LifecycleState = LifecycleShared
			} else {
				next.LifecycleState = LifecycleValidated
			}
		}
	}
	next.LastValidation = &ValidationRecord{CheckedAt: now, State: next.ValidationState, Diagnostics: diagnostics}
	next.Revision = cur.Revision + 1
	next.UpdatedAt = now
	next.AuditTrail = append(next.AuditTrail, AssetAuditEntry{
		EventID: s.nextID("aud-inv006"), At: now, ActorRef: caller.PrincipalID,
		TenantRef: tenantRef, Action: "validate-compatibility", AssetID: cur.AssetID,
		QueryVersion: cur.QueryVersion, Reason: string(next.ValidationState), CorrelationID: corr,
	})
	if err := s.store.CompareAndSwap(ctx, cur.Revision, next); err != nil {
		return nil, ErrorConcurrencyConflict
	}
	return next.Clone(), ErrorNone
}

type ShareAssetRequest struct {
	TenantRef         string
	AssetID           string
	ExpectedRevision  uint64
	SharingScope      SharingScope
	AllowedTeams      []string
	AllowedPrincipals []string
	CorrelationID     string
}

func (s *SavedQueryAssetService) Share(ctx context.Context, caller CallerContext, req ShareAssetRequest) (*SavedQueryAssetRecord, ErrorCode) {
	corr := resolveAssetCorr(req.CorrelationID, s.nextID("corr-inv006"))
	if code := s.authorizeClass2(ctx, caller, req.TenantRef, "saved-query-asset.share", req.AssetID, corr); code != ErrorNone {
		return nil, code
	}
	if !req.SharingScope.IsValid() {
		return nil, ErrorInvalidParameter
	}
	if req.SharingScope == ShareTeam && len(req.AllowedTeams) == 0 && len(req.AllowedPrincipals) == 0 {
		return nil, ErrorInvalidParameter
	}
	for _, t := range req.AllowedTeams {
		if !validScopeRef(t) || isWildcardScope(t) {
			return nil, ErrorInvalidParameter
		}
	}
	for _, p := range req.AllowedPrincipals {
		if !validScopeRef(p) || isWildcardScope(p) {
			return nil, ErrorInvalidParameter
		}
	}
	cur, err := s.store.Get(ctx, req.TenantRef, req.AssetID)
	if err != nil {
		return nil, ErrorAssetNotFound
	}
	if !cur.canMutate(caller) {
		return nil, ErrorAssetAccessDenied
	}
	if cur.LifecycleState == LifecycleArchived {
		return nil, ErrorArchivedAssetReadOnly
	}
	now := s.now().UTC()
	next := cur.Clone()
	next.SharingScope = req.SharingScope
	if req.SharingScope == SharePersonal {
		next.AllowedTeams = nil
		next.AllowedPrincipals = nil
		if next.LifecycleState == LifecycleShared {
			if next.ValidationState == ValidationValidated {
				next.LifecycleState = LifecycleValidated
			} else {
				next.LifecycleState = LifecycleDraft
			}
		}
	} else {
		next.AllowedTeams = append([]string(nil), req.AllowedTeams...)
		next.AllowedPrincipals = append([]string(nil), req.AllowedPrincipals...)
		if next.ValidationState == ValidationValidated && next.LifecycleState == LifecycleValidated {
			next.LifecycleState = LifecycleShared
		}
	}
	next.Revision = req.ExpectedRevision + 1
	next.UpdatedAt = now
	next.AuditTrail = append(next.AuditTrail, AssetAuditEntry{
		EventID: s.nextID("aud-inv006"), At: now, ActorRef: caller.PrincipalID,
		TenantRef: req.TenantRef, Action: "share:" + string(req.SharingScope), AssetID: cur.AssetID,
		QueryVersion: cur.QueryVersion, CorrelationID: corr,
	})
	if err := s.store.CompareAndSwap(ctx, req.ExpectedRevision, next); err != nil {
		return nil, ErrorConcurrencyConflict
	}
	return next.Clone(), ErrorNone
}

func (s *SavedQueryAssetService) Duplicate(ctx context.Context, caller CallerContext, tenantRef, sourceAssetID, newAssetID, newName, corr string) (*SavedQueryAssetRecord, ErrorCode) {
	corr = resolveAssetCorr(corr, s.nextID("corr-inv006"))
	if code := s.authorizeClass2(ctx, caller, tenantRef, "saved-query-asset.duplicate", sourceAssetID, corr); code != ErrorNone {
		return nil, code
	}
	src, err := s.store.Get(ctx, tenantRef, sourceAssetID)
	if err != nil {
		return nil, ErrorAssetNotFound
	}
	if !src.visibleTo(caller) {
		return nil, ErrorAssetAccessDenied
	}
	if strings.TrimSpace(newAssetID) == "" {
		newAssetID = s.nextID("sqa-dup")
	}
	if !validScopeRef(newAssetID) || isWildcardScope(newAssetID) {
		return nil, ErrorMissingAssetID
	}
	if eventsearch.ContainsRawSecret(newName) {
		return nil, ErrorSecretForbidden
	}
	now := s.now().UTC()
	dup := src.Clone()
	dup.AssetID = newAssetID
	if strings.TrimSpace(newName) != "" {
		dup.Name = strings.TrimSpace(newName)
	} else {
		dup.Name = src.Name + " (copy)"
	}
	dup.QueryRef = "qry-" + newAssetID
	dup.QueryVersion = "v1"
	dup.AuthorRef = caller.PrincipalID
	dup.LifecycleState = LifecycleDraft
	dup.ValidationState = ValidationStale
	dup.LastValidation = nil
	dup.SharingScope = SharePersonal
	dup.AllowedTeams = nil
	dup.AllowedPrincipals = nil
	dup.LineageRef = src.AssetID
	dup.LineageVersion = src.QueryVersion
	dup.DeprecationReason = ""
	dup.ReplacementAssetRef = ""
	dup.SupersedesAssetRef = ""
	dup.SupersededByAssetRef = ""
	dup.LinkedHuntRefs = nil
	dup.LinkedCaseRefs = nil
	dup.Revision = 1
	dup.CreatedAt = now
	dup.UpdatedAt = now
	dup.AuditTrail = []AssetAuditEntry{{
		EventID: s.nextID("aud-inv006"), At: now, ActorRef: caller.PrincipalID,
		TenantRef: tenantRef, Action: "duplicate-from:" + src.AssetID + "@" + src.QueryVersion,
		AssetID: newAssetID, QueryVersion: "v1", CorrelationID: corr,
	}}
	if err := s.store.Create(ctx, dup); err != nil {
		if errors.Is(err, ErrAssetStoreExists) {
			return nil, ErrorAssetAlreadyExists
		}
		return nil, ErrorOwnerResolutionFailed
	}
	return dup.Clone(), ErrorNone
}

func (s *SavedQueryAssetService) Deprecate(ctx context.Context, caller CallerContext, tenantRef, assetID string, expectedRev uint64, reason, replacementAssetRef, corr string) (*SavedQueryAssetRecord, ErrorCode) {
	corr = resolveAssetCorr(corr, s.nextID("corr-inv006"))
	if code := s.authorizeClass2(ctx, caller, tenantRef, "saved-query-asset.deprecate", assetID, corr); code != ErrorNone {
		return nil, code
	}
	reason = strings.TrimSpace(reason)
	if reason == "" || hasForbiddenControl(reason) || eventsearch.ContainsRawSecret(reason) {
		return nil, ErrorInvalidParameter
	}
	cur, err := s.store.Get(ctx, tenantRef, assetID)
	if err != nil {
		return nil, ErrorAssetNotFound
	}
	if !cur.canMutate(caller) {
		return nil, ErrorAssetAccessDenied
	}
	if cur.LifecycleState == LifecycleArchived {
		return nil, ErrorArchivedAssetReadOnly
	}
	if replacementAssetRef != "" {
		if !validScopeRef(replacementAssetRef) || replacementAssetRef == assetID {
			return nil, ErrorReplacementAccessDenied
		}
		repl, rErr := s.store.Get(ctx, tenantRef, replacementAssetRef)
		if rErr != nil || !repl.visibleTo(caller) {
			return nil, ErrorReplacementAccessDenied
		}
	}
	now := s.now().UTC()
	next := cur.Clone()
	next.LifecycleState = LifecycleDeprecated
	next.DeprecationReason = reason
	next.ReplacementAssetRef = replacementAssetRef
	next.Revision = expectedRev + 1
	next.UpdatedAt = now
	next.AuditTrail = append(next.AuditTrail, AssetAuditEntry{
		EventID: s.nextID("aud-inv006"), At: now, ActorRef: caller.PrincipalID,
		TenantRef: tenantRef, Action: "deprecate", AssetID: cur.AssetID,
		QueryVersion: cur.QueryVersion, Reason: reason, CorrelationID: corr,
	})
	if err := s.store.CompareAndSwap(ctx, expectedRev, next); err != nil {
		return nil, ErrorConcurrencyConflict
	}
	return next.Clone(), ErrorNone
}

func (s *SavedQueryAssetService) Supersede(ctx context.Context, caller CallerContext, tenantRef, olderID, newerID, reason, corr string) (*SavedQueryAssetRecord, *SavedQueryAssetRecord, ErrorCode) {
	corr = resolveAssetCorr(corr, s.nextID("corr-inv006"))
	if code := s.authorizeClass2(ctx, caller, tenantRef, "saved-query-asset.supersede", olderID, corr); code != ErrorNone {
		return nil, nil, code
	}
	reason = strings.TrimSpace(reason)
	if reason == "" || hasForbiddenControl(reason) || eventsearch.ContainsRawSecret(reason) {
		return nil, nil, ErrorInvalidParameter
	}
	older, err := s.store.Get(ctx, tenantRef, olderID)
	if err != nil || !older.canMutate(caller) {
		return nil, nil, ErrorAssetAccessDenied
	}
	newer, err := s.store.Get(ctx, tenantRef, newerID)
	if err != nil || !newer.canMutate(caller) {
		return nil, nil, ErrorReplacementAccessDenied
	}
	now := s.now().UTC()
	outOld, outNew, sErr := s.store.RecordSupersessionAtomic(ctx, tenantRef, olderID, newerID, func(o, n *SavedQueryAssetRecord) error {
		// Re-verify ownership & archived invariants under store lock to prevent TOCTOU (P1-2, P1-5).
		if !o.canMutate(caller) {
			return errAssetMutationDenied
		}
		if !n.canMutate(caller) {
			return errReplacementDenied
		}
		if o.LifecycleState == LifecycleArchived || n.LifecycleState == LifecycleArchived {
			return errAssetArchived
		}
		if o.LifecycleState == LifecycleSuperseded || o.SupersededByAssetRef != "" || n.SupersedesAssetRef != "" {
			return ErrAssetStoreConflict
		}
		o.LifecycleState = LifecycleSuperseded
		o.SupersededByAssetRef = n.AssetID
		o.ReplacementAssetRef = n.AssetID
		o.DeprecationReason = reason
		o.Revision++
		o.UpdatedAt = now
		o.AuditTrail = append(o.AuditTrail, AssetAuditEntry{
			EventID: s.nextID("aud-inv006"), At: now, ActorRef: caller.PrincipalID,
			TenantRef: tenantRef, Action: "superseded-by:" + n.AssetID, AssetID: o.AssetID,
			QueryVersion: o.QueryVersion, Reason: reason, CorrelationID: corr,
		})
		n.SupersedesAssetRef = o.AssetID
		n.Revision++
		n.UpdatedAt = now
		n.AuditTrail = append(n.AuditTrail, AssetAuditEntry{
			EventID: s.nextID("aud-inv006"), At: now, ActorRef: caller.PrincipalID,
			TenantRef: tenantRef, Action: "supersedes:" + o.AssetID, AssetID: n.AssetID,
			QueryVersion: n.QueryVersion, Reason: reason, CorrelationID: corr,
		})
		return nil
	})
	if sErr != nil {
		switch {
		case errors.Is(sErr, ErrAssetStoreCycle):
			return nil, nil, ErrorSupersessionCycle
		case errors.Is(sErr, errAssetArchived):
			return nil, nil, ErrorArchivedAssetReadOnly
		case errors.Is(sErr, errAssetMutationDenied):
			return nil, nil, ErrorAssetAccessDenied
		case errors.Is(sErr, errReplacementDenied):
			return nil, nil, ErrorReplacementAccessDenied
		default:
			return nil, nil, ErrorConcurrencyConflict
		}
	}
	return outOld, outNew, ErrorNone
}

func (s *SavedQueryAssetService) Archive(ctx context.Context, caller CallerContext, tenantRef, assetID string, expectedRev uint64, reason, corr string) (*SavedQueryAssetRecord, ErrorCode) {
	corr = resolveAssetCorr(corr, s.nextID("corr-inv006"))
	if code := s.authorizeClass2(ctx, caller, tenantRef, "saved-query-asset.archive", assetID, corr); code != ErrorNone {
		return nil, code
	}
	cur, err := s.store.Get(ctx, tenantRef, assetID)
	if err != nil {
		return nil, ErrorAssetNotFound
	}
	if !cur.canMutate(caller) {
		return nil, ErrorAssetAccessDenied
	}
	if cur.LifecycleState == LifecycleArchived {
		return cur.Clone(), ErrorNone
	}
	if eventsearch.ContainsRawSecret(reason) || hasForbiddenControl(reason) {
		return nil, ErrorSecretForbidden
	}
	now := s.now().UTC()
	next := cur.Clone()
	next.LifecycleState = LifecycleArchived
	next.Revision = expectedRev + 1
	next.UpdatedAt = now
	next.AuditTrail = append(next.AuditTrail, AssetAuditEntry{
		EventID: s.nextID("aud-inv006"), At: now, ActorRef: caller.PrincipalID,
		TenantRef: tenantRef, Action: "archive", AssetID: cur.AssetID,
		QueryVersion: cur.QueryVersion, Reason: strings.TrimSpace(reason), CorrelationID: corr,
	})
	if err := s.store.CompareAndSwap(ctx, expectedRev, next); err != nil {
		return nil, ErrorConcurrencyConflict
	}
	return next.Clone(), ErrorNone
}

// ConvertToDetectionRule permanently fails closed: CAP-INV-006 Saved Searches / Query Assets
// are NEVER Detection Rules and cannot be automatically converted.
func (s *SavedQueryAssetService) ConvertToDetectionRule(_ context.Context, _ CallerContext, _, _ string) ErrorCode {
	return ErrorDetectionRuleConversionForbidden
}

func (s *SavedQueryAssetService) Get(ctx context.Context, caller CallerContext, tenantRef, assetID string) (*SavedQueryAssetRecord, ErrorCode) {
	if !validScopeRef(tenantRef) || isWildcardScope(tenantRef) || !containsValidScope(caller.AuthorizedTenants, tenantRef) {
		return nil, ErrorCrossTenant
	}
	if !caller.hasPerm(PermissionQueryRead) {
		return nil, ErrorAssetAccessDenied
	}
	rec, err := s.store.Get(ctx, tenantRef, assetID)
	if err != nil {
		return nil, ErrorAssetNotFound
	}
	if !rec.visibleTo(caller) {
		return nil, ErrorAssetAccessDenied
	}
	return rec, ErrorNone
}

func (s *SavedQueryAssetService) GetVersion(ctx context.Context, caller CallerContext, tenantRef, assetID, queryVersion string) (*SavedQueryAssetRecord, ErrorCode) {
	if !validScopeRef(tenantRef) || isWildcardScope(tenantRef) || !containsValidScope(caller.AuthorizedTenants, tenantRef) {
		return nil, ErrorCrossTenant
	}
	if !caller.hasPerm(PermissionQueryRead) {
		return nil, ErrorAssetAccessDenied
	}
	latest, lErr := s.store.Get(ctx, tenantRef, assetID)
	if lErr != nil {
		return nil, ErrorAssetNotFound
	}
	if !latest.visibleTo(caller) {
		return nil, ErrorAssetAccessDenied
	}
	rec, err := s.store.GetVersion(ctx, tenantRef, assetID, queryVersion)
	if err != nil {
		return nil, ErrorAssetNotFound
	}
	return rec, ErrorNone
}

func (s *SavedQueryAssetService) ListVersions(ctx context.Context, caller CallerContext, tenantRef, assetID string) ([]*SavedQueryAssetRecord, ErrorCode) {
	if !validScopeRef(tenantRef) || isWildcardScope(tenantRef) || !containsValidScope(caller.AuthorizedTenants, tenantRef) {
		return nil, ErrorCrossTenant
	}
	if !caller.hasPerm(PermissionQueryRead) {
		return nil, ErrorAssetAccessDenied
	}
	latest, err := s.store.Get(ctx, tenantRef, assetID)
	if err != nil || !latest.visibleTo(caller) {
		return nil, ErrorAssetAccessDenied
	}
	vers, err := s.store.ListVersions(ctx, tenantRef, assetID)
	if err != nil {
		return nil, ErrorOwnerResolutionFailed
	}
	return vers, ErrorNone
}

// ResolveAuthorizedByQueryRef resolves a Saved Query Asset and optional historical QueryVersion
// through live canonical ownership, tenant/environment, and sharing ACL enforcement (INV-C01 / INV-C02).
func (s *SavedQueryAssetService) ResolveAuthorizedByQueryRef(
	ctx context.Context,
	caller CallerContext,
	tenantRef, envRef, queryRef, queryVersion string,
) (latest *SavedQueryAssetRecord, versionRec *SavedQueryAssetRecord, code ErrorCode) {
	if s == nil || ctx == nil || ctx.Err() != nil {
		return nil, nil, ErrorOwnerResolverRequired
	}
	if !validScopeRef(tenantRef) || isWildcardScope(tenantRef) ||
		!containsValidScope(caller.AuthorizedTenants, tenantRef) ||
		(caller.ActiveTenantRef != "" && caller.ActiveTenantRef != tenantRef) {
		return nil, nil, ErrorCrossTenant
	}
	if envRef != "" {
		if !validScopeRef(envRef) || isWildcardScope(envRef) ||
			!containsValidScope(caller.AuthorizedEnvironments, envRef) ||
			(caller.ActiveEnvironmentRef != "" && caller.ActiveEnvironmentRef != envRef) {
			return nil, nil, ErrorUnauthorizedEnvironment
		}
	}
	if !validScopeRef(queryRef) || isWildcardScope(queryRef) {
		return nil, nil, ErrorMissingQueryRef
	}
	if !caller.hasPerm(PermissionQueryRead) {
		return nil, nil, ErrorAssetAccessDenied
	}
	all, err := s.store.List(ctx, tenantRef)
	if err != nil {
		return nil, nil, ErrorOwnerResolutionFailed
	}
	for _, a := range all {
		if a.QueryRef != queryRef {
			continue
		}
		if !a.visibleTo(caller) {
			return nil, nil, ErrorAssetAccessDenied
		}
		if a.EnvironmentRef != "" && envRef != "" && a.EnvironmentRef != envRef {
			return nil, nil, ErrorUnauthorizedEnvironment
		}
		verRec := a
		if trimmedVer := strings.TrimSpace(queryVersion); trimmedVer != "" && trimmedVer != a.QueryVersion {
			v, vErr := s.store.GetVersion(ctx, tenantRef, a.AssetID, trimmedVer)
			if vErr != nil {
				return nil, nil, ErrorAssetNotFound
			}
			verRec = v
		}
		return a.Clone(), verRec.Clone(), ErrorNone
	}
	return nil, nil, ErrorAssetNotFound
}

// ExecuteAssetRequest executes a Saved Search / Query Asset via real Event Search SearchJobCoordinator
// with full live permission, sharing, source, and field re-evaluation (Class 0, immutable asset).
type ExecuteAssetRequest struct {
	TenantRef         string
	EnvironmentRef    string
	AssetID           string
	QueryVersion      string // optional: pin immutable historical version under live latest ACL (INV-C01)
	TimeStart         string
	TimeEnd           string
	AuthorizedSources []string
	ParameterValues   []ParameterValue
	Rationale         string
	CorrelationID     string
}

type ExecuteAssetResponse struct {
	Handoff HandoffResult
	Job     eventsearch.SearchJob
}

func (s *SavedQueryAssetService) ExecuteViaEventSearch(ctx context.Context, caller CallerContext, req ExecuteAssetRequest) (ExecuteAssetResponse, ErrorCode) {
	if ctx == nil || ctx.Err() != nil || isNilInterface(s.sources) || s.coordinator == nil {
		return ExecuteAssetResponse{}, ErrorOwnerResolverRequired
	}
	corr := resolveAssetCorr(req.CorrelationID, s.nextID("corr-inv006-exec"))
	latest, code := s.Get(ctx, caller, req.TenantRef, req.AssetID)
	if code != ErrorNone {
		return ExecuteAssetResponse{}, code
	}
	if latest.LifecycleState == LifecycleArchived {
		return ExecuteAssetResponse{}, ErrorArchivedAssetReadOnly
	}
	rec := latest
	pinnedVersion := strings.TrimSpace(req.QueryVersion)
	if pinnedVersion != "" && pinnedVersion != latest.QueryVersion {
		verRec, vCode := s.GetVersion(ctx, caller, req.TenantRef, req.AssetID, pinnedVersion)
		if vCode != ErrorNone {
			return ExecuteAssetResponse{}, vCode
		}
		rec = verRec
	}
	resolver := NewCanonicalAssetOwnerResolver(s.store, s.sources, caller).
		WithEnvironment(req.EnvironmentRef).
		WithQueryVersion(rec.QueryVersion)
	sourcesIn := make([]Source, 0, len(rec.RequiredSourceIDs))
	for _, srcID := range rec.RequiredSourceIDs {
		fieldsIn := make([]Field, 0, len(rec.RequiredFieldsBySource[srcID]))
		for _, fn := range rec.RequiredFieldsBySource[srcID] {
			fieldsIn = append(fieldsIn, Field{Name: fn, State: FieldAvailable, AccessDecision: AccessAllow})
		}
		sourcesIn = append(sourcesIn, Source{
			ID: srcID, TenantRef: rec.TenantRef, EnvironmentRef: rec.EnvironmentRef,
			AccessDecision: AccessAllow, State: SourceAvailable, Fields: fieldsIn,
		})
	}
	proj := ProjectAuthorized(ctx, Input{
		TenantRef:              req.TenantRef,
		AuthorizedTenants:      caller.AuthorizedTenants,
		EnvironmentRef:         req.EnvironmentRef,
		AuthorizedEnvironments: caller.AuthorizedEnvironments,
		AssetID:                rec.AssetID,
		AssetKind:              rec.AssetKind,
		AssetAccessDecision:    AccessAllow,
		QueryRef:               rec.QueryRef,
		QueryTenantRef:         rec.TenantRef,
		QueryEnvironmentRef:    rec.EnvironmentRef,
		QueryVersion:           rec.QueryVersion,
		QueryAccessDecision:    AccessAllow,
		AuthorRef:              latest.AuthorRef,
		ValidationState:        rec.ValidationState,
		ParameterNames:         rec.parameterNames(),
		Sources:                sourcesIn,
		LineageRef:             latest.LineageRef,
		DeprecationReason:      latest.DeprecationReason,
		ReplacementAssetRef:    latest.ReplacementAssetRef,
	}, resolver)
	if !proj.Allowed {
		return ExecuteAssetResponse{}, proj.ErrorCode
	}
	handoff := BuildExecutionHandoffAuthorized(ctx, proj, HandoffInput{
		TenantRef:              req.TenantRef,
		EnvironmentRef:         req.EnvironmentRef,
		AuthorizedEnvironments: caller.AuthorizedEnvironments,
		ParameterValues:        req.ParameterValues,
	}, resolver)
	if !handoff.Allowed || handoff.Draft == nil {
		return ExecuteAssetResponse{Handoff: handoff}, handoff.ErrorCode
	}

	resolvedQuery, qCode := bindQueryParameters(rec.QueryText, rec.Parameters, handoff.Draft.ParameterValues)
	if qCode != ErrorNone {
		return ExecuteAssetResponse{Handoff: handoff}, qCode
	}
	rationale := strings.TrimSpace(req.Rationale)
	if rationale == "" {
		rationale = "Execute Saved Query Asset " + rec.AssetID + "@" + rec.QueryVersion
	}
	if eventsearch.ContainsRawSecret(rationale) || hasForbiddenControl(rationale) {
		return ExecuteAssetResponse{Handoff: handoff}, ErrorSecretForbidden
	}
	audit := eventsearch.AuditContext{ActorRef: caller.PrincipalID, Rationale: rationale}
	job, err := s.coordinator.Create(ctx, eventsearch.Input{
		TenantRef:              req.TenantRef,
		AuthorizedTenants:      caller.AuthorizedTenants,
		EnvironmentRef:         req.EnvironmentRef,
		AuthorizedEnvironments: caller.AuthorizedEnvironments,
		TimeStart:              req.TimeStart,
		TimeEnd:                req.TimeEnd,
		Sources:                append([]string(nil), rec.RequiredSourceIDs...),
		AuthorizedSources:      req.AuthorizedSources,
		Permissions:            caller.Permissions,
		QueryPresent:           true,
		QueryValid:             true,
		QueryText:              resolvedQuery,
		RequireQueryText:       true,
		CorrelationID:          corr,
		QueryVersion:           rec.QueryVersion,
		QueryRef:               rec.QueryRef,
		SavedAssetID:           rec.AssetID,
	}, audit)
	if err != nil {
		return ExecuteAssetResponse{Handoff: handoff}, ErrorOwnerResolutionFailed
	}
	doneJob, execErr := s.coordinator.Execute(ctx, req.TenantRef, job.ID, audit)
	if execErr != nil {
		// Only terminal backend execution/result failures are reportable job outcomes;
		// coordinator conflicts, duplicate execution, auth, or store errors fail closed (P2-4).
		isTerminalBackendOutcome := (errors.Is(execErr, eventsearch.ErrBackendExecution) || errors.Is(execErr, eventsearch.ErrBackendResultInvalid)) &&
			doneJob.ID != "" && (doneJob.State == eventsearch.JobFailed || doneJob.State == eventsearch.JobPartial)
		if !isTerminalBackendOutcome {
			return ExecuteAssetResponse{Handoff: handoff}, ErrorOwnerResolutionFailed
		}
	}
	if err := s.store.AppendExecutionLink(ctx, req.TenantRef, rec.AssetID, ExecutionRunLink{
		JobID:          doneJob.ID,
		RunID:          doneJob.RunID,
		EnvironmentRef: req.EnvironmentRef,
		QueryVersion:   rec.QueryVersion,
		ActorRef:       caller.PrincipalID,
		ExecutedAt:     s.now().UTC(),
		State:          doneJob.State,
		CorrelationID:  corr,
	}); err != nil {
		return ExecuteAssetResponse{Handoff: handoff}, ErrorOwnerResolutionFailed
	}
	return ExecuteAssetResponse{Handoff: handoff, Job: doneJob}, ErrorNone
}

// ExecutionHistoryFilter optionally narrows authorized execution history links (INV-C06).
type ExecutionHistoryFilter struct {
	EnvironmentRef string
	ActorRef       string
	QueryVersion   string
}

func (s *SavedQueryAssetService) ListExecutionHistory(ctx context.Context, caller CallerContext, tenantRef, assetID string) ([]ExecutionRunLink, ErrorCode) {
	return s.ListExecutionHistoryFiltered(ctx, caller, tenantRef, assetID, ExecutionHistoryFilter{})
}

// ListExecutionHistoryFiltered verifies every historical run against the caller's live
// environment scope, Search Job read permissions, canonical SearchJobCoordinator, per-source
// read authorization, actor ownership, and correlation privacy (INV-C06).
func (s *SavedQueryAssetService) ListExecutionHistoryFiltered(
	ctx context.Context,
	caller CallerContext,
	tenantRef, assetID string,
	filter ExecutionHistoryFilter,
) ([]ExecutionRunLink, ErrorCode) {
	if s == nil || ctx == nil || ctx.Err() != nil {
		return nil, ErrorOwnerResolverRequired
	}
	asset, code := s.Get(ctx, caller, tenantRef, assetID)
	if code != ErrorNone {
		return nil, code
	}
	if !caller.hasPerm(eventsearch.PermissionSearchJobRead) {
		return nil, ErrorAssetAccessDenied
	}
	if s.coordinator == nil {
		return nil, ErrorOwnerResolverRequired
	}
	if filter.EnvironmentRef != "" {
		if !validScopeRef(filter.EnvironmentRef) || isWildcardScope(filter.EnvironmentRef) ||
			!containsValidScope(caller.AuthorizedEnvironments, filter.EnvironmentRef) ||
			(caller.ActiveEnvironmentRef != "" && caller.ActiveEnvironmentRef != filter.EnvironmentRef) {
			return nil, ErrorUnauthorizedEnvironment
		}
	}
	links, err := s.store.ListExecutionLinks(ctx, tenantRef, assetID)
	if err != nil {
		return nil, ErrorOwnerResolutionFailed
	}
	audit := eventsearch.AuditContext{
		ActorRef:  caller.PrincipalID,
		Rationale: "saved-query-asset-execution-history",
	}
	filtered := make([]ExecutionRunLink, 0, len(links))
	for _, link := range links {
		if !validScopeRef(link.EnvironmentRef) || !containsValidScope(caller.AuthorizedEnvironments, link.EnvironmentRef) {
			continue
		}
		if caller.ActiveEnvironmentRef != "" && caller.ActiveEnvironmentRef != link.EnvironmentRef {
			continue
		}
		if filter.EnvironmentRef != "" && link.EnvironmentRef != filter.EnvironmentRef {
			continue
		}
		if filter.ActorRef != "" && link.ActorRef != filter.ActorRef {
			continue
		}
		if filter.QueryVersion != "" && link.QueryVersion != filter.QueryVersion {
			continue
		}
		// Personal assets never expose runs created by another principal.
		if asset.SharingScope == SharePersonal && link.ActorRef != caller.PrincipalID {
			continue
		}
		// Verify canonical SearchJob existence, live OpJobRead authorization, and exact provenance binding.
		job, jErr := s.coordinator.Get(ctx, tenantRef, link.JobID, audit)
		if jErr != nil {
			continue
		}
		if job.Provenance.TenantRef != tenantRef ||
			job.Provenance.EnvironmentRef != link.EnvironmentRef ||
			job.RunID != link.RunID ||
			job.Provenance.QueryVersion != link.QueryVersion {
			continue
		}
		if job.Provenance.SavedAssetID != "" && job.Provenance.SavedAssetID != asset.AssetID {
			continue
		}
		if job.Provenance.QueryRef != "" && job.Provenance.QueryRef != asset.QueryRef {
			continue
		}
		if job.Provenance.ActorRef != "" && job.Provenance.ActorRef != link.ActorRef {
			continue
		}
		if job.Provenance.CorrelationID != "" && link.CorrelationID != "" && job.Provenance.CorrelationID != link.CorrelationID {
			continue
		}
		if len(job.Provenance.Sources) == 0 {
			continue
		}
		if err := s.coordinator.AuthorizeSourceRead(ctx, caller.PrincipalID, tenantRef, link.EnvironmentRef, job.Provenance.Sources); err != nil {
			continue
		}
		if !isNilInterface(s.execStore) && validScopeRef(job.RunID) {
			if execRec, eErr := s.execStore.GetExecution(ctx, tenantRef, job.RunID); eErr == nil {
				if err := eventsearch.ValidateExecutionBinding(job, execRec); err != nil {
					continue
				}
			}
		}
		outLink := link
		outLink.State = job.State
		// Protect cross-actor correlation IDs unless caller is the executing actor or asset owner.
		if outLink.ActorRef != caller.PrincipalID && asset.AuthorRef != caller.PrincipalID {
			outLink.CorrelationID = ""
		}
		filtered = append(filtered, outLink)
	}
	return filtered, ErrorNone
}

// validParameterLiteral enforces safe, single-token literal parameter values (P1-1 / P2-01),
// rejecting boolean/operator injection (whitespace, =, !=, ~, :, [, ], AND/OR/NOT),
// placeholder chaining ({, }), quoting/escapes, control chars, and raw secrets.
func validParameterLiteral(v string) bool {
	if len(v) == 0 || len(v) > 256 || !utf8.ValidString(v) || hasForbiddenControl(v) || eventsearch.ContainsRawSecret(v) {
		return false
	}
	switch v {
	case "AND", "OR", "NOT":
		return false
	}
	for _, r := range v {
		if unicode.IsSpace(r) {
			return false
		}
		switch r {
		case '"', '\'', '(', ')', '\\', ';', '=', '!', '~', '{', '}', ':', '[', ']':
			return false
		}
	}
	return true
}

func bindQueryParameters(template string, specs []ParameterSpec, provided []ParameterValue) (string, ErrorCode) {
	valMap := make(map[string]string, len(provided))
	for _, pv := range provided {
		if !utf8.Valid(pv.OpaqueValue) {
			return "", ErrorInvalidParameter
		}
		strVal := string(pv.OpaqueValue)
		if eventsearch.ContainsRawSecret(strVal) {
			return "", ErrorSecretForbidden
		}
		if strVal != "" && !validParameterLiteral(strVal) {
			return "", ErrorSecretForbidden
		}
		valMap[pv.Name] = strVal
	}
	replacerPairs := make([]string, 0, len(specs)*2)
	for _, sp := range specs {
		v, ok := valMap[sp.Name]
		if !ok || v == "" {
			if sp.DefaultValue != "" {
				if !validParameterLiteral(sp.DefaultValue) {
					return "", ErrorInvalidParameter
				}
				v = sp.DefaultValue
			} else if sp.Required {
				return "", ErrorInvalidParameter
			} else {
				v = ""
			}
		}
		replacerPairs = append(replacerPairs, "{{"+sp.Name+"}}", v)
	}
	// Single-pass substitution prevents parameter A from expanding {{B}} placeholders (P1-1).
	out := strings.NewReplacer(replacerPairs...).Replace(template)
	if !eventsearch.ValidateQueryStructure(out) {
		return "", ErrorInvalidQueryText
	}
	return out, ErrorNone
}

func validateParamsAndSources(params []ParameterSpec, sources []string, fieldsBySource map[string][]string) ErrorCode {
	seenP := make(map[string]bool, len(params))
	for _, p := range params {
		if !validScopeRef(p.Name) || isWildcardScope(p.Name) || seenP[p.Name] ||
			(p.DefaultValue != "" && !validParameterLiteral(p.DefaultValue)) {
			return ErrorInvalidParameter
		}
		seenP[p.Name] = true
	}
	if len(sources) == 0 {
		return ErrorMissingSourcePrerequisites
	}
	seenS := make(map[string]bool, len(sources))
	for _, s := range sources {
		if !validScopeRef(s) || isWildcardScope(s) || seenS[s] {
			return ErrorInvalidSource
		}
		seenS[s] = true
	}
	for srcID, fields := range fieldsBySource {
		if !seenS[srcID] {
			return ErrorInvalidSource
		}
		seenF := make(map[string]bool, len(fields))
		for _, f := range fields {
			if !validScopeRef(f) || isWildcardScope(f) || seenF[f] {
				return ErrorInvalidField
			}
			seenF[f] = true
		}
	}
	return ErrorNone
}

func cloneFieldsMap(in map[string][]string) map[string][]string {
	if in == nil {
		return nil
	}
	out := make(map[string][]string, len(in))
	for k, v := range in {
		out[k] = append([]string(nil), v...)
	}
	return out
}

func resolveAssetCorr(raw, fallback string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed != "" && validScopeRef(trimmed) && !eventsearch.ContainsRawSecret(trimmed) {
		return trimmed
	}
	return fallback
}

func hasForbiddenControl(s string) bool {
	if !utf8.ValidString(s) {
		return true
	}
	for _, r := range s {
		if unicode.IsControl(r) && r != '\t' && r != '\n' {
			return true
		}
	}
	return false
}
