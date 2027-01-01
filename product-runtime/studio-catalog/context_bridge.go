package studiocatalog

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	contextenvelope "github.com/tobianahillel-afk/cmdr/product-runtime/context-envelope"
)

// -------------------------------------------------------------------------
// First-Party Fail-Closed OPEN-013 Open013PolicyPort (§49)
// -------------------------------------------------------------------------

type open013ScopeKey struct {
	tenantID    string
	envID       string
	toolID      string
	actionClass ActionClass
}

// DefaultOpen013PolicyPort is a first-party revocable OPEN-013 policy port for CAP-STD-007.
// It fails CLOSED by default, rejects wildcard selectors, and ONLY authorizes ActionClass2Preparation
// (never Class 3/4 governed actions belonging to GovernAuthorityPort).
type DefaultOpen013PolicyPort struct {
	mu      sync.RWMutex
	allowed map[open013ScopeKey]bool
}

// NewDefaultOpen013PolicyPort constructs a fail-closed OPEN-013 policy port.
func NewDefaultOpen013PolicyPort() *DefaultOpen013PolicyPort {
	return &DefaultOpen013PolicyPort{allowed: make(map[open013ScopeKey]bool)}
}

// AllowToolScope explicitly authorizes a non-wildcard Class-2 tool scope under OPEN-013.
func (p *DefaultOpen013PolicyPort) AllowToolScope(tenantID, envID, toolID string, actionClass ActionClass) {
	if p == nil || actionClass != ActionClass2Preparation ||
		validateStoreIdentifier(tenantID, "tenant_id") != nil || isWildcardScopeSelector(tenantID) ||
		validateStoreIdentifier(toolID, "tool_id") != nil || isWildcardScopeSelector(toolID) {
		return
	}
	if envID != "" && (validateStoreIdentifier(envID, "environment_id") != nil || isWildcardScopeSelector(envID)) {
		return
	}
	p.mu.Lock()
	p.allowed[open013ScopeKey{tenantID: tenantID, envID: envID, toolID: toolID, actionClass: actionClass}] = true
	p.mu.Unlock()
}

// RevokeToolScope immediately revokes a previously authorized OPEN-013 scope.
func (p *DefaultOpen013PolicyPort) RevokeToolScope(tenantID, envID, toolID string, actionClass ActionClass) {
	if p == nil {
		return
	}
	p.mu.Lock()
	delete(p.allowed, open013ScopeKey{tenantID: tenantID, envID: envID, toolID: toolID, actionClass: actionClass})
	p.mu.Unlock()
}

// CheckClass2Authority implements Open013PolicyPort fail-closed strictly for ActionClass2Preparation.
func (p *DefaultOpen013PolicyPort) CheckClass2Authority(ctx context.Context, req Open013PolicyRequest) (bool, string, error) {
	if p == nil || ctx == nil || ctx.Err() != nil {
		return false, "open-013-context-unavailable", ErrInvalidInput
	}
	if req.ActionClass != ActionClass2Preparation {
		return false, "open-013-non-class2-action-forbidden", nil
	}
	if validateStoreIdentifier(req.TenantID, "tenant_id") != nil || isWildcardScopeSelector(req.TenantID) ||
		validateStoreIdentifier(req.ActorPrincipalID, "actor_principal_id") != nil || isWildcardScopeSelector(req.ActorPrincipalID) ||
		validateStoreIdentifier(req.ToolID, "tool_id") != nil || isWildcardScopeSelector(req.ToolID) ||
		!isPinnedToolVersion(strings.TrimSpace(req.ToolVersion)) {
		return false, "open-013-invalid-request", nil
	}
	if req.EnvironmentID != "" && (validateStoreIdentifier(req.EnvironmentID, "environment_id") != nil || isWildcardScopeSelector(req.EnvironmentID)) {
		return false, "open-013-invalid-environment", nil
	}
	p.mu.RLock()
	ok := p.allowed[open013ScopeKey{
		tenantID:    req.TenantID,
		envID:       req.EnvironmentID,
		toolID:      req.ToolID,
		actionClass: req.ActionClass,
	}]
	p.mu.RUnlock()
	if !ok {
		return false, "OPEN-013: Class-2 tool authority not granted for scope", nil
	}
	return true, "open-013-authorized", nil
}

// -------------------------------------------------------------------------
// Durable Atomic FileToolOutputContractStore (CAP-STD-005, §49)
// -------------------------------------------------------------------------

type toolOutputLatestPointer struct {
	TenantID    string `json:"tenant_id"`
	ToolID      string `json:"tool_id"`
	ToolVersion string `json:"tool_version"`
}

type toolOutputContractFileSnapshot struct {
	SchemaVersion int                       `json:"schema_version"`
	Contracts     []ToolOutputContract      `json:"contracts"`
	Latest        []toolOutputLatestPointer `json:"latest,omitempty"`
}

func validateDurableOutputContract(c ToolOutputContract) error {
	if err := validateStoreIdentifier(c.TenantID, "tenant_id"); err != nil || isWildcardScopeSelector(c.TenantID) {
		return ErrInvalidOutputContract
	}
	if err := validateStoreIdentifier(c.ToolID, "tool_id"); err != nil || isWildcardScopeSelector(c.ToolID) {
		return ErrInvalidOutputContract
	}
	if !isPinnedToolVersion(strings.TrimSpace(c.ToolVersion)) {
		return ErrInvalidOutputContract
	}
	if c.EnvironmentID != "" {
		if err := validateStoreIdentifier(c.EnvironmentID, "environment_id"); err != nil || isWildcardScopeSelector(c.EnvironmentID) {
			return ErrInvalidOutputContract
		}
	}
	return nil
}

// FileToolOutputContractStore provides durable atomic JSON persistence implementing
// both ToolOutputContractStore and VersionedToolOutputContractStore with 0o600 permissions,
// 16 MiB bounded snapshots, strict identifier/JSON validation, and permanent per-version immutability (AUDIT-G).
type FileToolOutputContractStore struct {
	mu               sync.Mutex
	path             string
	maxSnapshotBytes int
	mem              *InMemoryToolOutputContractStore
}

// NewFileToolOutputContractStore opens or initializes a multi-instance durable FileToolOutputContractStore (STD-02 / STD-10 / R-07).
func NewFileToolOutputContractStore(path string) (*FileToolOutputContractStore, error) {
	if strings.TrimSpace(path) == "" {
		return nil, ErrInvalidIdentifier
	}
	cleaned := filepath.Clean(path)
	s := &FileToolOutputContractStore{
		path:             cleaned,
		maxSnapshotBytes: maxStudioSnapshotBytes,
		mem:              NewInMemoryToolOutputContractStore(),
	}
	unlock, err := acquireStudioFileLock(context.Background(), cleaned)
	if err != nil {
		return nil, err
	}
	defer unlock()
	if err := s.loadLocked(); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *FileToolOutputContractStore) snapshotLimit() int {
	if s.maxSnapshotBytes <= 0 {
		return maxStudioSnapshotBytes
	}
	return s.maxSnapshotBytes
}

func (s *FileToolOutputContractStore) loadLocked() error {
	data, exists, err := readBoundedStudioSnapshot(s.path, s.snapshotLimit())
	if err != nil {
		return err
	}
	if !exists {
		s.mem = NewInMemoryToolOutputContractStore()
		return nil
	}
	if len(data) == 0 {
		return fmt.Errorf("%w: truncated empty output contract snapshot", ErrStudioCorruptSnapshot)
	}
	var snap toolOutputContractFileSnapshot
	if err := unmarshalStrictStudioJSON(data, &snap); err != nil {
		return fmt.Errorf("%w: %v", ErrStudioCorruptSnapshot, err)
	}
	if snap.SchemaVersion != 1 {
		return fmt.Errorf("%w: unsupported schema_version %d", ErrStudioCorruptSnapshot, snap.SchemaVersion)
	}
	nextMem := NewInMemoryToolOutputContractStore()
	for _, c := range snap.Contracts {
		if err := validateDurableOutputContract(c); err != nil {
			return fmt.Errorf("%w: invalid contract identifier: %v", ErrStudioCorruptSnapshot, err)
		}
		if err := nextMem.Put(context.Background(), c); err != nil {
			return fmt.Errorf("%w: invalid or conflicting contract entry: %v", ErrStudioCorruptSnapshot, err)
		}
	}
	// STD-10: Never arbitrarily reconstruct Latest when contracts are present without an authoritative Latest pointer list!
	if len(snap.Contracts) > 0 && len(snap.Latest) == 0 {
		return fmt.Errorf("%w: missing authoritative latest pointers for stored output contracts", ErrStudioCorruptSnapshot)
	}
	if len(snap.Contracts) == 0 && len(snap.Latest) > 0 {
		return fmt.Errorf("%w: latest pointers present without stored contracts", ErrStudioCorruptSnapshot)
	}
	if len(snap.Latest) > 0 {
		seenLatest := make(map[toolOutputStoreKey]string, len(snap.Latest))
		for _, ptr := range snap.Latest {
			if err := validateStoreIdentifier(ptr.TenantID, "tenant_id"); err != nil || isWildcardScopeSelector(ptr.TenantID) {
				return fmt.Errorf("%w: invalid latest pointer tenant_id", ErrStudioCorruptSnapshot)
			}
			if err := validateStoreIdentifier(ptr.ToolID, "tool_id"); err != nil || isWildcardScopeSelector(ptr.ToolID) {
				return fmt.Errorf("%w: invalid latest pointer tool_id", ErrStudioCorruptSnapshot)
			}
			if !isPinnedToolVersion(strings.TrimSpace(ptr.ToolVersion)) {
				return fmt.Errorf("%w: invalid latest pointer tool_version", ErrStudioCorruptSnapshot)
			}
			lKey := toolOutputStoreKey{tenantID: ptr.TenantID, toolID: ptr.ToolID}
			if _, dup := seenLatest[lKey]; dup {
				return fmt.Errorf("%w: duplicate latest pointer for (%s,%s)", ErrStudioCorruptSnapshot, ptr.TenantID, ptr.ToolID)
			}
			vKey := toolOutputVersionKey{tenantID: ptr.TenantID, toolID: ptr.ToolID, toolVersion: ptr.ToolVersion}
			if _, exists := nextMem.versions[vKey]; !exists {
				return fmt.Errorf("%w: latest pointer references unknown contract version", ErrStudioCorruptSnapshot)
			}
			seenLatest[lKey] = ptr.ToolVersion
		}
		if len(seenLatest) != len(nextMem.latest) {
			return fmt.Errorf("%w: latest pointers do not match stored tools", ErrStudioCorruptSnapshot)
		}
		nextMem.mu.Lock()
		for lKey, ver := range seenLatest {
			nextMem.latest[lKey] = ver
		}
		nextMem.mu.Unlock()
	}
	s.mem = nextMem
	return nil
}

func (s *FileToolOutputContractStore) cloneMemLocked() *InMemoryToolOutputContractStore {
	cp := NewInMemoryToolOutputContractStore()
	s.mem.mu.RLock()
	defer s.mem.mu.RUnlock()
	for k, ver := range s.mem.latest {
		cp.latest[k] = ver
	}
	for k, c := range s.mem.versions {
		cp.versions[k] = c.Clone()
	}
	return cp
}

func (s *FileToolOutputContractStore) persistCandidateLocked(candidate *InMemoryToolOutputContractStore) error {
	candidate.mu.RLock()
	items := make([]ToolOutputContract, 0, len(candidate.versions))
	for _, c := range candidate.versions {
		items = append(items, c.Clone())
	}
	latestPtrs := make([]toolOutputLatestPointer, 0, len(candidate.latest))
	for k, ver := range candidate.latest {
		latestPtrs = append(latestPtrs, toolOutputLatestPointer{
			TenantID:    k.tenantID,
			ToolID:      k.toolID,
			ToolVersion: ver,
		})
	}
	candidate.mu.RUnlock()

	sort.Slice(items, func(i, j int) bool {
		if items[i].TenantID != items[j].TenantID {
			return items[i].TenantID < items[j].TenantID
		}
		if items[i].ToolID != items[j].ToolID {
			return items[i].ToolID < items[j].ToolID
		}
		return compareVersionStrings(items[i].ToolVersion, items[j].ToolVersion) < 0
	})
	sort.Slice(latestPtrs, func(i, j int) bool {
		if latestPtrs[i].TenantID != latestPtrs[j].TenantID {
			return latestPtrs[i].TenantID < latestPtrs[j].TenantID
		}
		return latestPtrs[i].ToolID < latestPtrs[j].ToolID
	})
	payload, err := json.MarshalIndent(toolOutputContractFileSnapshot{
		SchemaVersion: 1,
		Contracts:     items,
		Latest:        latestPtrs,
	}, "", "  ")
	if err != nil {
		return err
	}
	payload = append(payload, '\n')
	return writeStudioSnapshotAtomic(s.path, payload, s.snapshotLimit())
}

// Put durably inserts an immutable ToolOutputContract version under cross-instance file locking without partial mutation on disk failure.
func (s *FileToolOutputContractStore) Put(ctx context.Context, contract ToolOutputContract) error {
	if s == nil {
		return ErrInvalidOutputContract
	}
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	if err := validateDurableOutputContract(contract); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	unlock, err := acquireStudioFileLock(ctx, s.path)
	if err != nil {
		return err
	}
	defer unlock()
	if err := s.loadLocked(); err != nil {
		return err
	}
	candidate := s.cloneMemLocked()
	if err := candidate.Put(ctx, contract); err != nil {
		return err
	}
	if err := s.persistCandidateLocked(candidate); err != nil {
		return err
	}
	s.mem = candidate
	return nil
}

// Get returns a deep copy of the latest registered contract for (tenantID, toolID) after authoritative reload.
func (s *FileToolOutputContractStore) Get(ctx context.Context, tenantID, toolID string) (*ToolOutputContract, error) {
	if s == nil {
		return nil, ErrOutputContractNotFound
	}
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	unlock, err := acquireStudioFileLock(ctx, s.path)
	if err != nil {
		return nil, err
	}
	defer unlock()
	if err := s.loadLocked(); err != nil {
		return nil, err
	}
	return s.mem.Get(ctx, tenantID, toolID)
}

// GetByVersion returns a deep copy of the exact versioned contract for (tenantID, toolID, toolVersion) after authoritative reload.
func (s *FileToolOutputContractStore) GetByVersion(ctx context.Context, tenantID, toolID, toolVersion string) (*ToolOutputContract, error) {
	if s == nil {
		return nil, ErrOutputContractNotFound
	}
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	unlock, err := acquireStudioFileLock(ctx, s.path)
	if err != nil {
		return nil, err
	}
	defer unlock()
	if err := s.loadLocked(); err != nil {
		return nil, err
	}
	return s.mem.GetByVersion(ctx, tenantID, toolID, toolVersion)
}

// ListVersions returns all versions registered for (tenantID, toolID) in deterministic sorted order after authoritative reload.
func (s *FileToolOutputContractStore) ListVersions(ctx context.Context, tenantID, toolID string) ([]*ToolOutputContract, error) {
	if s == nil {
		return nil, ErrOutputContractNotFound
	}
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	unlock, err := acquireStudioFileLock(ctx, s.path)
	if err != nil {
		return nil, err
	}
	defer unlock()
	if err := s.loadLocked(); err != nil {
		return nil, err
	}
	return s.mem.ListVersions(ctx, tenantID, toolID)
}

// -------------------------------------------------------------------------
// CAP-SET-004 — CMDR Studio ReturnRouteAuthorizer & Context Envelope Bridge
// -------------------------------------------------------------------------

// StudioReturnRouteAuthorizer implements contextenvelope.ReturnRouteAuthorizer over
// live CMDR Studio Catalog, Tool, and ToolCall stores and verified caller AuthContext.
type StudioReturnRouteAuthorizer struct {
	auth           AuthContext
	catalog        Store
	tools          ToolStore
	calls          ToolCallStore
	skills         SkillStore
	workflowGraphs WorkflowGraphStore
}

// NewStudioReturnRouteAuthorizer constructs a live fail-closed Studio ReturnRouteAuthorizer.
func NewStudioReturnRouteAuthorizer(auth AuthContext, catalog Store, tools ToolStore, calls ToolCallStore) *StudioReturnRouteAuthorizer {
	return &StudioReturnRouteAuthorizer{auth: auth, catalog: catalog, tools: tools, calls: calls}
}

// WithSkillStore binds a live SkillStore for CAP-STD-010 /studio/skills/{skill_id} return-route re-authorization.
func (a *StudioReturnRouteAuthorizer) WithSkillStore(skills SkillStore) *StudioReturnRouteAuthorizer {
	if a != nil {
		a.skills = skills
	}
	return a
}

// WithWorkflowGraphStore binds a live WorkflowGraphStore for CAP-STD-020 /studio/workflows/{workflow_id} return-route re-authorization.
func (a *StudioReturnRouteAuthorizer) WithWorkflowGraphStore(wf WorkflowGraphStore) *StudioReturnRouteAuthorizer {
	if a != nil {
		a.workflowGraphs = wf
	}
	return a
}

func authorizeStudioCallerScope(auth AuthContext, tenantRef, envRef string) bool {
	if validateStoreIdentifier(auth.PrincipalID, "principal_id") != nil || isWildcardScopeSelector(auth.PrincipalID) {
		return false
	}
	if ValidateTenantScope(auth, tenantRef, "ctx-scope") != nil {
		return false
	}
	if ValidateEnvironmentContext(auth, "ctx-scope") != nil {
		return false
	}
	if envRef != "" {
		if validateStoreIdentifier(envRef, "environment_id") != nil || isWildcardScopeSelector(envRef) {
			return false
		}
		if !EnvironmentVisibleToCaller(auth, envRef) {
			return false
		}
	}
	return true
}

func (a *StudioReturnRouteAuthorizer) safeStudioFallback() string {
	if a.auth.HasPermission(PermStudioLibraryRead) {
		return "/studio/library"
	}
	return ""
}

// AuthorizeReturnRoute re-authorizes CMDR Studio return routes and embedded Asset, Tool,
// or Tool Call identifiers against live stores and live caller permissions (CAP-SET-004).
func (a *StudioReturnRouteAuthorizer) AuthorizeReturnRoute(ctx context.Context, req contextenvelope.ReturnRouteAuthRequest) (contextenvelope.ReturnRouteAuthDecision, error) {
	if a == nil || ctx == nil || ctx.Err() != nil {
		return contextenvelope.ReturnRouteAuthDecision{Allowed: false}, nil
	}
	if !authorizeStudioCallerScope(a.auth, req.TenantRef, req.EnvironmentRef) {
		return contextenvelope.ReturnRouteAuthDecision{Allowed: false}, nil
	}
	if req.ProductRoot != "studio" {
		return contextenvelope.ReturnRouteAuthDecision{Allowed: false}, nil
	}

	switch req.Collection {
	case "", "library":
		if !a.auth.HasPermission(PermStudioLibraryRead) {
			return contextenvelope.ReturnRouteAuthDecision{Allowed: false}, nil
		}
		if len(req.EmbeddedObjectRefs) == 0 {
			return contextenvelope.ReturnRouteAuthDecision{Allowed: true}, nil
		}
		var assetID string
		switch len(req.EmbeddedObjectRefs) {
		case 1:
			assetID = req.EmbeddedObjectRefs[0]
		case 2:
			if !IsValidAssetKind(AssetKind(req.EmbeddedObjectRefs[0])) {
				return contextenvelope.ReturnRouteAuthDecision{Allowed: false, SafeFallbackRoute: "/studio/library"}, nil
			}
			assetID = req.EmbeddedObjectRefs[1]
		default:
			return contextenvelope.ReturnRouteAuthDecision{Allowed: false, SafeFallbackRoute: "/studio/library"}, nil
		}
		if a.catalog == nil {
			return contextenvelope.ReturnRouteAuthDecision{Allowed: false, SafeFallbackRoute: "/studio/library"}, nil
		}
		asset, err := a.catalog.Get(ctx, req.TenantRef, assetID)
		if err != nil || asset == nil || asset.LifecycleState == LifecycleStateArchived || !a.auth.CanReadAssetKind(asset.Type) {
			return contextenvelope.ReturnRouteAuthDecision{Allowed: false, SafeFallbackRoute: "/studio/library"}, nil
		}
		if len(req.EmbeddedObjectRefs) == 2 && string(asset.Type) != req.EmbeddedObjectRefs[0] {
			return contextenvelope.ReturnRouteAuthDecision{Allowed: false, SafeFallbackRoute: "/studio/library"}, nil
		}
		if asset.EnvironmentID != "" && asset.EnvironmentID != req.EnvironmentRef {
			return contextenvelope.ReturnRouteAuthDecision{Allowed: false, SafeFallbackRoute: "/studio/library"}, nil
		}
		return contextenvelope.ReturnRouteAuthDecision{Allowed: true}, nil

	case "tools":
		if !a.auth.HasPermission(PermStudioLibraryRead) {
			return contextenvelope.ReturnRouteAuthDecision{Allowed: false}, nil
		}
		if len(req.EmbeddedObjectRefs) == 0 {
			return contextenvelope.ReturnRouteAuthDecision{Allowed: true}, nil
		}
		if len(req.EmbeddedObjectRefs) != 1 || a.tools == nil {
			return contextenvelope.ReturnRouteAuthDecision{Allowed: false, SafeFallbackRoute: "/studio/tools"}, nil
		}
		tool, err := a.tools.Get(ctx, req.TenantRef, req.EmbeddedObjectRefs[0])
		if err != nil || tool == nil || tool.FunctionalState == ToolStateDisabled {
			return contextenvelope.ReturnRouteAuthDecision{Allowed: false, SafeFallbackRoute: "/studio/tools"}, nil
		}
		if tool.EnvironmentID != "" && tool.EnvironmentID != req.EnvironmentRef {
			return contextenvelope.ReturnRouteAuthDecision{Allowed: false, SafeFallbackRoute: "/studio/tools"}, nil
		}
		return contextenvelope.ReturnRouteAuthDecision{Allowed: true}, nil

	case "tool-calls":
		if !a.auth.HasPermission(PermStudioControlRoomRead) {
			return contextenvelope.ReturnRouteAuthDecision{Allowed: false, SafeFallbackRoute: a.safeStudioFallback()}, nil
		}
		if len(req.EmbeddedObjectRefs) == 0 {
			return contextenvelope.ReturnRouteAuthDecision{Allowed: true}, nil
		}
		if len(req.EmbeddedObjectRefs) != 1 || a.calls == nil {
			return contextenvelope.ReturnRouteAuthDecision{Allowed: false, SafeFallbackRoute: "/studio/tool-calls"}, nil
		}
		call, err := a.calls.Get(ctx, req.TenantRef, req.EmbeddedObjectRefs[0])
		if err != nil || call == nil {
			return contextenvelope.ReturnRouteAuthDecision{Allowed: false, SafeFallbackRoute: "/studio/tool-calls"}, nil
		}
		if call.EnvironmentID != "" && call.EnvironmentID != req.EnvironmentRef {
			return contextenvelope.ReturnRouteAuthDecision{Allowed: false, SafeFallbackRoute: "/studio/tool-calls"}, nil
		}
		return contextenvelope.ReturnRouteAuthDecision{Allowed: true}, nil

	case "skills":
		if !a.auth.HasPermission(PermStudioLibraryRead) || !a.auth.HasPermission(PermStudioSkillRead) {
			return contextenvelope.ReturnRouteAuthDecision{Allowed: false, SafeFallbackRoute: a.safeStudioFallback()}, nil
		}
		if len(req.EmbeddedObjectRefs) == 0 {
			return contextenvelope.ReturnRouteAuthDecision{Allowed: true}, nil
		}
		if len(req.EmbeddedObjectRefs) != 1 || a.skills == nil {
			return contextenvelope.ReturnRouteAuthDecision{Allowed: false, SafeFallbackRoute: "/studio/skills"}, nil
		}
		skill, err := a.skills.Get(ctx, req.TenantRef, req.EmbeddedObjectRefs[0])
		if err != nil || skill == nil || skill.FunctionalState == SkillStateDisabled {
			return contextenvelope.ReturnRouteAuthDecision{Allowed: false, SafeFallbackRoute: "/studio/skills"}, nil
		}
		if skill.EnvironmentID != "" && skill.EnvironmentID != req.EnvironmentRef {
			return contextenvelope.ReturnRouteAuthDecision{Allowed: false, SafeFallbackRoute: "/studio/skills"}, nil
		}
		return contextenvelope.ReturnRouteAuthDecision{Allowed: true}, nil

	case "workflows":
		if !a.auth.HasPermission(PermStudioLibraryRead) || !a.auth.HasPermission(PermStudioWorkflowRead) {
			return contextenvelope.ReturnRouteAuthDecision{Allowed: false, SafeFallbackRoute: a.safeStudioFallback()}, nil
		}
		if len(req.EmbeddedObjectRefs) == 0 {
			return contextenvelope.ReturnRouteAuthDecision{Allowed: true}, nil
		}
		if len(req.EmbeddedObjectRefs) > 2 || a.workflowGraphs == nil {
			return contextenvelope.ReturnRouteAuthDecision{Allowed: false, SafeFallbackRoute: "/studio/workflows"}, nil
		}
		var (
			wf  *WorkflowGraphRecord
			err error
		)
		if len(req.EmbeddedObjectRefs) == 2 {
			if !isStrictPinnedSkillSemVer(req.EmbeddedObjectRefs[1]) {
				return contextenvelope.ReturnRouteAuthDecision{Allowed: false, SafeFallbackRoute: "/studio/workflows"}, nil
			}
			wf, err = a.workflowGraphs.GetByVersion(ctx, req.TenantRef, req.EmbeddedObjectRefs[0], req.EmbeddedObjectRefs[1])
		} else {
			wf, err = a.workflowGraphs.Get(ctx, req.TenantRef, req.EmbeddedObjectRefs[0])
		}
		if err != nil || wf == nil {
			return contextenvelope.ReturnRouteAuthDecision{Allowed: false, SafeFallbackRoute: "/studio/workflows"}, nil
		}
		if wf.EnvironmentID != "" && wf.EnvironmentID != req.EnvironmentRef {
			return contextenvelope.ReturnRouteAuthDecision{Allowed: false, SafeFallbackRoute: "/studio/workflows"}, nil
		}
		return contextenvelope.ReturnRouteAuthDecision{Allowed: true}, nil

	case "builder":
		if len(req.EmbeddedObjectRefs) == 0 && a.auth.HasPermission(PermStudioBuilderRead) {
			return contextenvelope.ReturnRouteAuthDecision{Allowed: true}, nil
		}
		return contextenvelope.ReturnRouteAuthDecision{Allowed: false, SafeFallbackRoute: a.safeStudioFallback()}, nil

	case "control-room":
		if len(req.EmbeddedObjectRefs) == 0 && a.auth.HasPermission(PermStudioControlRoomRead) {
			return contextenvelope.ReturnRouteAuthDecision{Allowed: true}, nil
		}
		return contextenvelope.ReturnRouteAuthDecision{Allowed: false, SafeFallbackRoute: a.safeStudioFallback()}, nil

	default:
		return contextenvelope.ReturnRouteAuthDecision{Allowed: false, SafeFallbackRoute: a.safeStudioFallback()}, nil
	}
}

// StudioMountedRoutes returns the exact HTTP routes genuinely mounted by NewStudioHTTPHandler (CTX-02 / R-15).
func StudioMountedRoutes() []contextenvelope.RouteEntry {
	return []contextenvelope.RouteEntry{
		{Path: "/studio/library", OwnerModule: "studio-catalog", Product: "studio", SurfaceKind: contextenvelope.SurfaceMountedHTTP, Methods: []string{"GET"}, AllowedQueryParams: []string{"q", "kind", "return"}, AllowObjectSuffix: true, MaxObjectSegments: 2, RequiredPermissions: []string{PermStudioLibraryRead}},
		{Path: "/studio/library/validate-metadata", OwnerModule: "studio-catalog", Product: "studio", SurfaceKind: contextenvelope.SurfaceMountedHTTP, Methods: []string{"POST"}, RequiredPermissions: []string{PermStudioLibraryRead}},
		{Path: "/studio/library/metadata", OwnerModule: "studio-catalog", Product: "studio", SurfaceKind: contextenvelope.SurfaceMountedHTTP, Methods: []string{"POST"}, RequiredPermissions: []string{PermStudioArtifactManage}},
		{Path: "/studio/library/assign-owner", OwnerModule: "studio-catalog", Product: "studio", SurfaceKind: contextenvelope.SurfaceMountedHTTP, Methods: []string{"POST"}, RequiredPermissions: []string{PermStudioArtifactManage}},
		{Path: "/studio/library/supersede", OwnerModule: "studio-catalog", Product: "studio", SurfaceKind: contextenvelope.SurfaceMountedHTTP, Methods: []string{"POST"}, RequiredPermissions: []string{PermStudioArtifactManage}},
		{Path: "/studio/library/clone-prep", OwnerModule: "studio-catalog", Product: "studio", SurfaceKind: contextenvelope.SurfaceMountedHTTP, Methods: []string{"POST"}, RequiredPermissions: []string{PermStudioLibraryRead}},
		{Path: "/studio/tools", OwnerModule: "studio-catalog", Product: "studio", SurfaceKind: contextenvelope.SurfaceMountedHTTP, Methods: []string{"GET"}, AllowedQueryParams: []string{"version", "compare_with", "return"}, AllowObjectSuffix: true, MaxObjectSegments: 1, RequiredPermissions: []string{PermStudioLibraryRead}},
		{Path: "/studio/tools/create", OwnerModule: "studio-catalog", Product: "studio", SurfaceKind: contextenvelope.SurfaceMountedHTTP, Methods: []string{"POST"}, RequiredPermissions: []string{PermStudioArtifactManage}},
		{Path: "/studio/tools/update", OwnerModule: "studio-catalog", Product: "studio", SurfaceKind: contextenvelope.SurfaceMountedHTTP, Methods: []string{"POST"}, RequiredPermissions: []string{PermStudioArtifactManage}},
		{Path: "/studio/tools/validate", OwnerModule: "studio-catalog", Product: "studio", SurfaceKind: contextenvelope.SurfaceMountedHTTP, Methods: []string{"POST"}, RequiredPermissions: []string{PermStudioLibraryRead}},
		{Path: "/studio/tools/runtime-availability", OwnerModule: "studio-catalog", Product: "studio", SurfaceKind: contextenvelope.SurfaceMountedHTTP, Methods: []string{"POST"}, RequiredPermissions: []string{PermStudioArtifactManage}},
		{Path: "/studio/tools/versions/create", OwnerModule: "studio-catalog", Product: "studio", SurfaceKind: contextenvelope.SurfaceMountedHTTP, Methods: []string{"POST"}, RequiredPermissions: []string{PermStudioArtifactManage, PermCmdrStudioVersionManage}},
		{Path: "/studio/tools/versions/compare", OwnerModule: "studio-catalog", Product: "studio", SurfaceKind: contextenvelope.SurfaceMountedHTTP, Methods: []string{"POST"}, RequiredPermissions: []string{PermStudioLibraryRead, PermCmdrStudioVersionRead}},
		{Path: "/studio/tools/versions/compatibility", OwnerModule: "studio-catalog", Product: "studio", SurfaceKind: contextenvelope.SurfaceMountedHTTP, Methods: []string{"POST"}, RequiredPermissions: []string{PermStudioLibraryRead, PermCmdrStudioVersionRead}},
		{Path: "/studio/tools/versions/deprecate", OwnerModule: "studio-catalog", Product: "studio", SurfaceKind: contextenvelope.SurfaceMountedHTTP, Methods: []string{"POST"}, RequiredPermissions: []string{PermStudioArtifactManage, PermCmdrStudioVersionManage}},
		{Path: "/studio/tools/versions/supersede", OwnerModule: "studio-catalog", Product: "studio", SurfaceKind: contextenvelope.SurfaceMountedHTTP, Methods: []string{"POST"}, RequiredPermissions: []string{PermStudioArtifactManage, PermCmdrStudioVersionManage}},
		{Path: "/studio/tools/versions/disable", OwnerModule: "studio-catalog", Product: "studio", SurfaceKind: contextenvelope.SurfaceMountedHTTP, Methods: []string{"POST"}, RequiredPermissions: []string{PermStudioArtifactManage, PermCmdrStudioVersionManage}},
		{Path: "/studio/tools/versions/retire", OwnerModule: "studio-catalog", Product: "studio", SurfaceKind: contextenvelope.SurfaceMountedHTTP, Methods: []string{"POST"}, RequiredPermissions: []string{PermStudioArtifactManage, PermCmdrStudioVersionManage}},
		{Path: "/studio/tools/inputs/validate", OwnerModule: "studio-catalog", Product: "studio", SurfaceKind: contextenvelope.SurfaceMountedHTTP, Methods: []string{"POST"}, RequiredPermissions: []string{PermStudioLibraryRead}},
		{Path: "/studio/tools/inputs/prepare", OwnerModule: "studio-catalog", Product: "studio", SurfaceKind: contextenvelope.SurfaceMountedHTTP, Methods: []string{"POST"}, RequiredPermissions: []string{PermStudioArtifactManage}},
		{Path: "/studio/tools/outputs/register", OwnerModule: "studio-catalog", Product: "studio", SurfaceKind: contextenvelope.SurfaceMountedHTTP, Methods: []string{"POST"}, RequiredPermissions: []string{PermStudioArtifactManage}},
		{Path: "/studio/tools/outputs/evaluate", OwnerModule: "studio-catalog", Product: "studio", SurfaceKind: contextenvelope.SurfaceMountedHTTP, Methods: []string{"POST"}, RequiredPermissions: []string{PermStudioLibraryRead}},
		{Path: "/studio/tools/outputs/explain-error", OwnerModule: "studio-catalog", Product: "studio", SurfaceKind: contextenvelope.SurfaceMountedHTTP, Methods: []string{"POST"}, RequiredPermissions: []string{PermStudioLibraryRead}},
		{Path: "/studio/tools/outputs/consumer-link", OwnerModule: "studio-catalog", Product: "studio", SurfaceKind: contextenvelope.SurfaceMountedHTTP, Methods: []string{"POST"}, RequiredPermissions: []string{PermStudioArtifactManage}},
		{Path: "/studio/tools/eligibility", OwnerModule: "studio-catalog", Product: "studio", SurfaceKind: contextenvelope.SurfaceMountedHTTP, Methods: []string{"POST"}, RequiredPermissions: []string{PermStudioLibraryRead}},
		{Path: "/studio/tools/dependencies/validate", OwnerModule: "studio-catalog", Product: "studio", SurfaceKind: contextenvelope.SurfaceMountedHTTP, Methods: []string{"POST"}, RequiredPermissions: []string{PermStudioLibraryRead}},
		{Path: "/studio/tools/dependencies/bind", OwnerModule: "studio-catalog", Product: "studio", SurfaceKind: contextenvelope.SurfaceMountedHTTP, Methods: []string{"POST"}, RequiredPermissions: []string{PermStudioArtifactManage}},
		{Path: "/studio/tools/dependencies/refresh", OwnerModule: "studio-catalog", Product: "studio", SurfaceKind: contextenvelope.SurfaceMountedHTTP, Methods: []string{"POST"}, RequiredPermissions: []string{PermStudioLibraryRead}},
		{Path: "/studio/tool-calls", OwnerModule: "studio-catalog", Product: "studio", SurfaceKind: contextenvelope.SurfaceMountedHTTP, Methods: []string{"GET"}, AllowedQueryParams: []string{"return"}, AllowObjectSuffix: true, MaxObjectSegments: 1, RequiredPermissions: []string{PermStudioControlRoomRead}},
		{Path: "/studio/tool-calls/prepare", OwnerModule: "studio-catalog", Product: "studio", SurfaceKind: contextenvelope.SurfaceMountedHTTP, Methods: []string{"POST"}, RequiredPermissions: []string{PermStudioControlRoomRead}},
		{Path: "/studio/tool-calls/submit", OwnerModule: "studio-catalog", Product: "studio", SurfaceKind: contextenvelope.SurfaceMountedHTTP, Methods: []string{"POST"}, RequiredPermissions: []string{PermStudioControlRoomRead}},
		{Path: "/studio/tool-calls/cancel", OwnerModule: "studio-catalog", Product: "studio", SurfaceKind: contextenvelope.SurfaceMountedHTTP, Methods: []string{"POST"}, RequiredPermissions: []string{PermStudioControlRoomRead}},
		{Path: "/studio/tool-calls/handoff", OwnerModule: "studio-catalog", Product: "studio", SurfaceKind: contextenvelope.SurfaceMountedHTTP, Methods: []string{"POST"}, RequiredPermissions: []string{PermStudioControlRoomRead}},
		{Path: "/studio/control-room", OwnerModule: "studio-catalog", Product: "studio", SurfaceKind: contextenvelope.SurfaceMountedHTTP, Methods: []string{"GET"}, AllowedQueryParams: []string{"return"}, RequiredPermissions: []string{PermStudioControlRoomRead}},
		{Path: "/studio/control-room/reconcile", OwnerModule: "studio-catalog", Product: "studio", SurfaceKind: contextenvelope.SurfaceMountedHTTP, Methods: []string{"POST"}, RequiredPermissions: []string{PermStudioControlRoomRead}},
		{Path: "/studio/skills", OwnerModule: "studio-catalog", Product: "studio", SurfaceKind: contextenvelope.SurfaceMountedHTTP, Methods: []string{"GET"}, AllowedQueryParams: []string{"version", "compare_with", "state", "discovery_state", "pinned_version", "q", "owner", "consumer", "risk", "availability", "has_non_ai_fallback_only", "include_deprecated", "return"}, AllowObjectSuffix: true, MaxObjectSegments: 1, RequiredPermissions: []string{PermStudioLibraryRead, PermStudioSkillRead}},
		{Path: "/studio/skills/create", OwnerModule: "studio-catalog", Product: "studio", SurfaceKind: contextenvelope.SurfaceMountedHTTP, Methods: []string{"POST"}, RequiredPermissions: []string{PermStudioSkillManage}},
		{Path: "/studio/skills/update", OwnerModule: "studio-catalog", Product: "studio", SurfaceKind: contextenvelope.SurfaceMountedHTTP, Methods: []string{"POST"}, RequiredPermissions: []string{PermStudioSkillManage}},
		{Path: "/studio/skills/version", OwnerModule: "studio-catalog", Product: "studio", SurfaceKind: contextenvelope.SurfaceMountedHTTP, Methods: []string{"POST"}, RequiredPermissions: []string{PermStudioSkillManage}},
		{Path: "/studio/skills/validate", OwnerModule: "studio-catalog", Product: "studio", SurfaceKind: contextenvelope.SurfaceMountedHTTP, Methods: []string{"POST"}, RequiredPermissions: []string{PermStudioLibraryRead, PermStudioSkillRead}},
		{Path: "/studio/skills/lifecycle", OwnerModule: "studio-catalog", Product: "studio", SurfaceKind: contextenvelope.SurfaceMountedHTTP, Methods: []string{"POST"}, RequiredPermissions: []string{PermStudioSkillManage}},
		{Path: "/studio/skills/consumer-ref", OwnerModule: "studio-catalog", Product: "studio", SurfaceKind: contextenvelope.SurfaceMountedHTTP, Methods: []string{"POST"}, RequiredPermissions: []string{PermStudioLibraryRead, PermStudioSkillRead}},
		{Path: "/studio/skills/composition/inspect", OwnerModule: "studio-catalog", Product: "studio", SurfaceKind: contextenvelope.SurfaceMountedHTTP, Methods: []string{"POST"}, RequiredPermissions: []string{PermStudioLibraryRead, PermStudioSkillRead}},
		{Path: "/studio/skills/composition/validate", OwnerModule: "studio-catalog", Product: "studio", SurfaceKind: contextenvelope.SurfaceMountedHTTP, Methods: []string{"POST"}, RequiredPermissions: []string{PermStudioLibraryRead, PermStudioSkillRead}},
		{Path: "/studio/skills/composition/update", OwnerModule: "studio-catalog", Product: "studio", SurfaceKind: contextenvelope.SurfaceMountedHTTP, Methods: []string{"POST"}, RequiredPermissions: []string{PermStudioSkillManage}},
		{Path: "/studio/skills/io/inspect", OwnerModule: "studio-catalog", Product: "studio", SurfaceKind: contextenvelope.SurfaceMountedHTTP, Methods: []string{"POST"}, RequiredPermissions: []string{PermStudioLibraryRead, PermStudioSkillRead}},
		{Path: "/studio/skills/io/validate", OwnerModule: "studio-catalog", Product: "studio", SurfaceKind: contextenvelope.SurfaceMountedHTTP, Methods: []string{"POST"}, RequiredPermissions: []string{PermStudioLibraryRead, PermStudioSkillRead}},
		{Path: "/studio/skills/io/suggest", OwnerModule: "studio-catalog", Product: "studio", SurfaceKind: contextenvelope.SurfaceMountedHTTP, Methods: []string{"POST"}, RequiredPermissions: []string{PermStudioLibraryRead, PermStudioSkillRead}},
		{Path: "/studio/skills/io/update", OwnerModule: "studio-catalog", Product: "studio", SurfaceKind: contextenvelope.SurfaceMountedHTTP, Methods: []string{"POST"}, RequiredPermissions: []string{PermStudioSkillManage}},
		{Path: "/studio/skills/versions/create", OwnerModule: "studio-catalog", Product: "studio", SurfaceKind: contextenvelope.SurfaceMountedHTTP, Methods: []string{"POST"}, RequiredPermissions: []string{PermStudioSkillManage, PermCmdrStudioVersionManage}},
		{Path: "/studio/skills/versions/compare", OwnerModule: "studio-catalog", Product: "studio", SurfaceKind: contextenvelope.SurfaceMountedHTTP, Methods: []string{"POST"}, RequiredPermissions: []string{PermStudioLibraryRead, PermStudioSkillRead, PermCmdrStudioVersionRead}},
		{Path: "/studio/skills/versions/compatibility", OwnerModule: "studio-catalog", Product: "studio", SurfaceKind: contextenvelope.SurfaceMountedHTTP, Methods: []string{"POST"}, RequiredPermissions: []string{PermStudioLibraryRead, PermStudioSkillRead, PermCmdrStudioVersionRead}},
		{Path: "/studio/skills/versions/deprecate", OwnerModule: "studio-catalog", Product: "studio", SurfaceKind: contextenvelope.SurfaceMountedHTTP, Methods: []string{"POST"}, RequiredPermissions: []string{PermStudioSkillManage, PermCmdrStudioVersionManage}},
		{Path: "/studio/skills/versions/supersede", OwnerModule: "studio-catalog", Product: "studio", SurfaceKind: contextenvelope.SurfaceMountedHTTP, Methods: []string{"POST"}, RequiredPermissions: []string{PermStudioSkillManage, PermCmdrStudioVersionManage}},
		{Path: "/studio/skills/versions/disable", OwnerModule: "studio-catalog", Product: "studio", SurfaceKind: contextenvelope.SurfaceMountedHTTP, Methods: []string{"POST"}, RequiredPermissions: []string{PermStudioSkillManage, PermCmdrStudioVersionManage}},
		{Path: "/studio/skills/versions/retire", OwnerModule: "studio-catalog", Product: "studio", SurfaceKind: contextenvelope.SurfaceMountedHTTP, Methods: []string{"POST"}, RequiredPermissions: []string{PermStudioSkillManage, PermCmdrStudioVersionManage}},
		{Path: "/studio/skills/discovery/search", OwnerModule: "studio-catalog", Product: "studio", SurfaceKind: contextenvelope.SurfaceMountedHTTP, Methods: []string{"POST"}, RequiredPermissions: []string{PermStudioLibraryRead}},
		{Path: "/studio/skills/discovery/compatibility", OwnerModule: "studio-catalog", Product: "studio", SurfaceKind: contextenvelope.SurfaceMountedHTTP, Methods: []string{"POST"}, RequiredPermissions: []string{PermStudioLibraryRead, PermStudioSkillRead}},
		{Path: "/studio/skills/links/list", OwnerModule: "studio-catalog", Product: "studio", SurfaceKind: contextenvelope.SurfaceMountedHTTP, Methods: []string{"POST"}, RequiredPermissions: []string{PermStudioLibraryRead, PermStudioSkillRead}},
		{Path: "/studio/skills/links/create", OwnerModule: "studio-catalog", Product: "studio", SurfaceKind: contextenvelope.SurfaceMountedHTTP, Methods: []string{"POST"}, RequiredPermissions: []string{PermStudioLibraryRead, PermStudioSkillRead, PermStudioSkillManage}},
		{Path: "/studio/skills/links/revoke", OwnerModule: "studio-catalog", Product: "studio", SurfaceKind: contextenvelope.SurfaceMountedHTTP, Methods: []string{"POST"}, RequiredPermissions: []string{PermStudioLibraryRead, PermStudioSkillRead, PermStudioSkillManage}},
		{Path: "/studio/workflows", OwnerModule: "studio-catalog", Product: "studio", SurfaceKind: contextenvelope.SurfaceMountedHTTP, Methods: []string{"GET"}, AllowedQueryParams: []string{"version", "state", "q", "return"}, AllowObjectSuffix: true, MaxObjectSegments: 2, RequiredPermissions: []string{PermStudioLibraryRead, PermStudioWorkflowRead}},
		{Path: "/studio/workflows/graphs/validate", OwnerModule: "studio-catalog", Product: "studio", SurfaceKind: contextenvelope.SurfaceMountedHTTP, Methods: []string{"POST"}, RequiredPermissions: []string{PermStudioLibraryRead, PermStudioWorkflowRead}},
		{Path: "/studio/workflows/graphs/open-ref", OwnerModule: "studio-catalog", Product: "studio", SurfaceKind: contextenvelope.SurfaceMountedHTTP, Methods: []string{"POST"}, RequiredPermissions: []string{PermStudioLibraryRead, PermStudioWorkflowRead}},
		{Path: "/studio/workflows/graphs/create", OwnerModule: "studio-catalog", Product: "studio", SurfaceKind: contextenvelope.SurfaceMountedHTTP, Methods: []string{"POST"}, RequiredPermissions: []string{PermStudioWorkflowManage}},
		{Path: "/studio/workflows/graphs/update", OwnerModule: "studio-catalog", Product: "studio", SurfaceKind: contextenvelope.SurfaceMountedHTTP, Methods: []string{"POST"}, RequiredPermissions: []string{PermStudioWorkflowManage}},
		{Path: "/studio/workflows/graphs/nodes/add", OwnerModule: "studio-catalog", Product: "studio", SurfaceKind: contextenvelope.SurfaceMountedHTTP, Methods: []string{"POST"}, RequiredPermissions: []string{PermStudioWorkflowManage}},
		{Path: "/studio/workflows/graphs/nodes/remove", OwnerModule: "studio-catalog", Product: "studio", SurfaceKind: contextenvelope.SurfaceMountedHTTP, Methods: []string{"POST"}, RequiredPermissions: []string{PermStudioWorkflowManage}},
		{Path: "/studio/workflows/graphs/nodes/disable", OwnerModule: "studio-catalog", Product: "studio", SurfaceKind: contextenvelope.SurfaceMountedHTTP, Methods: []string{"POST"}, RequiredPermissions: []string{PermStudioWorkflowManage}},
		{Path: "/studio/workflows/graphs/edges/add", OwnerModule: "studio-catalog", Product: "studio", SurfaceKind: contextenvelope.SurfaceMountedHTTP, Methods: []string{"POST"}, RequiredPermissions: []string{PermStudioWorkflowManage}},
		{Path: "/studio/workflows/graphs/edges/remove", OwnerModule: "studio-catalog", Product: "studio", SurfaceKind: contextenvelope.SurfaceMountedHTTP, Methods: []string{"POST"}, RequiredPermissions: []string{PermStudioWorkflowManage}},
		{Path: "/studio/workflows/graphs/reorder", OwnerModule: "studio-catalog", Product: "studio", SurfaceKind: contextenvelope.SurfaceMountedHTTP, Methods: []string{"POST"}, RequiredPermissions: []string{PermStudioWorkflowManage}},
		{Path: "/studio/workflows/graphs/supersede", OwnerModule: "studio-catalog", Product: "studio", SurfaceKind: contextenvelope.SurfaceMountedHTTP, Methods: []string{"POST"}, RequiredPermissions: []string{PermStudioWorkflowManage}},
		{Path: "/studio/workflows/subworkflows/inspect", OwnerModule: "studio-catalog", Product: "studio", SurfaceKind: contextenvelope.SurfaceMountedHTTP, Methods: []string{"POST"}, RequiredPermissions: []string{PermStudioLibraryRead, PermStudioWorkflowRead}},
		{Path: "/studio/workflows/subworkflows/list", OwnerModule: "studio-catalog", Product: "studio", SurfaceKind: contextenvelope.SurfaceMountedHTTP, Methods: []string{"POST"}, RequiredPermissions: []string{PermStudioLibraryRead, PermStudioWorkflowRead}},
		{Path: "/studio/workflows/subworkflows/candidates", OwnerModule: "studio-catalog", Product: "studio", SurfaceKind: contextenvelope.SurfaceMountedHTTP, Methods: []string{"POST"}, RequiredPermissions: []string{PermStudioLibraryRead, PermStudioWorkflowRead}},
		{Path: "/studio/workflows/subworkflows/validate", OwnerModule: "studio-catalog", Product: "studio", SurfaceKind: contextenvelope.SurfaceMountedHTTP, Methods: []string{"POST"}, RequiredPermissions: []string{PermStudioLibraryRead, PermStudioWorkflowRead}},
		{Path: "/studio/workflows/subworkflows/open-ref", OwnerModule: "studio-catalog", Product: "studio", SurfaceKind: contextenvelope.SurfaceMountedHTTP, Methods: []string{"POST"}, RequiredPermissions: []string{PermStudioLibraryRead, PermStudioWorkflowRead}},
		{Path: "/studio/workflows/subworkflows/add", OwnerModule: "studio-catalog", Product: "studio", SurfaceKind: contextenvelope.SurfaceMountedHTTP, Methods: []string{"POST"}, RequiredPermissions: []string{PermStudioWorkflowManage}},
		{Path: "/studio/workflows/subworkflows/update", OwnerModule: "studio-catalog", Product: "studio", SurfaceKind: contextenvelope.SurfaceMountedHTTP, Methods: []string{"POST"}, RequiredPermissions: []string{PermStudioWorkflowManage}},
		{Path: "/studio/workflows/subworkflows/remove", OwnerModule: "studio-catalog", Product: "studio", SurfaceKind: contextenvelope.SurfaceMountedHTTP, Methods: []string{"POST"}, RequiredPermissions: []string{PermStudioWorkflowManage}},
		{Path: "/studio/workflows/subworkflows/contracts/register", OwnerModule: "studio-catalog", Product: "studio", SurfaceKind: contextenvelope.SurfaceMountedHTTP, Methods: []string{"POST"}, RequiredPermissions: []string{PermStudioWorkflowManage}},
		{Path: "/studio/workflows/subworkflows/contracts/deprecate", OwnerModule: "studio-catalog", Product: "studio", SurfaceKind: contextenvelope.SurfaceMountedHTTP, Methods: []string{"POST"}, RequiredPermissions: []string{PermStudioWorkflowManage, PermCmdrStudioVersionManage}},
	}
}

// StudioRouteRegistry binds mounted CMDR Studio HTTP routes (SurfaceMountedHTTP) separately from
// still-unmounted domain surface contracts (/studio, /studio/builder, CTX-02 / R-15).
func StudioRouteRegistry() *contextenvelope.RouteRegistry {
	entries := append(StudioMountedRoutes(),
		contextenvelope.RouteEntry{Path: "/studio", OwnerModule: "studio-catalog", Product: "studio", SurfaceKind: contextenvelope.SurfaceDomainContract, RequiredPermissions: []string{PermStudioLibraryRead}},
		contextenvelope.RouteEntry{Path: "/studio/builder", OwnerModule: "studio-catalog", Product: "studio", SurfaceKind: contextenvelope.SurfaceDomainContract, RequiredPermissions: []string{PermStudioBuilderRead}},
	)
	reg, err := contextenvelope.NewRouteRegistry(entries...)
	if err != nil {
		panic("invalid StudioRouteRegistry: " + err.Error())
	}
	return reg
}

var studioRegistry = StudioRouteRegistry()

// RouteRegistry implements contextenvelope.RouteRegistryProvider (CTX-02 / R-15).
func (a *StudioReturnRouteAuthorizer) RouteRegistry() *contextenvelope.RouteRegistry {
	return studioRegistry
}

func isStudioDestinationProduct(dest string) bool {
	switch strings.ToLower(strings.TrimSpace(dest)) {
	case "", "studio", "cmdr studio", "cmdr-studio":
		return true
	default:
		return false
	}
}

// AuthorizeDestinationContext computes destination authorization, freshness, and environment
// compatibility strictly server-side from live Studio AuthContext (even when ReturnOrigin == "", CTX-01).
// StudioReturnRouteAuthorizer authorizes ONLY Studio destinations — foreign DestinationProduct
// transitions MUST supply the destination product's own DestinationContextAuthorizer.
func (a *StudioReturnRouteAuthorizer) AuthorizeDestinationContext(ctx context.Context, req contextenvelope.DestinationContextAuthRequest) (contextenvelope.DestinationContextAuthDecision, error) {
	if a == nil || ctx == nil || ctx.Err() != nil {
		return contextenvelope.DestinationContextAuthDecision{Allowed: false}, nil
	}
	if !isStudioDestinationProduct(req.DestinationProduct) {
		return contextenvelope.DestinationContextAuthDecision{Allowed: false}, nil
	}
	if !authorizeStudioCallerScope(a.auth, req.DestinationTenantRef, req.EnvironmentRef) {
		return contextenvelope.DestinationContextAuthDecision{Allowed: false}, nil
	}
	hasStudioRead := a.auth.HasPermission(PermStudioLibraryRead) ||
		a.auth.HasPermission(PermStudioBuilderRead) ||
		a.auth.HasPermission(PermStudioControlRoomRead) ||
		a.auth.HasPermission(PermStudioWorkflowRead)
	if !hasStudioRead {
		return contextenvelope.DestinationContextAuthDecision{Allowed: false}, nil
	}
	now := time.Now().UTC()
	exp := now.Add(15 * time.Minute)
	envCompat := req.EnvironmentRef == "" || (req.EnvironmentTenantRef == req.DestinationTenantRef && EnvironmentVisibleToCaller(a.auth, req.EnvironmentRef))
	return contextenvelope.DestinationContextAuthDecision{
		Allowed:                        true,
		ContextFresh:                   true,
		DestinationRequiresEnvironment: req.EnvironmentRef != "",
		EnvironmentCompatible:          envCompat,
		IssuedAt:                       &now,
		ExpiresAt:                      &exp,
	}, nil
}

func firstSkillStore(skills ...SkillStore) SkillStore {
	for _, s := range skills {
		if s != nil {
			return s
		}
	}
	return nil
}

// ProjectStudioContext computes destination authorization, freshness, environment compatibility,
// and return-route authorization strictly server-side via StudioReturnRouteAuthorizer & StudioRouteRegistry (CTX-01 / CTX-02).
// Optional skills binds a live SkillStore for /studio/skills/{skill_id} return-route re-authorization (STD-SKL-001).
// For cross-product transitions targeting a foreign DestinationProduct, use ProjectStudioCrossProductContext
// with the destination product's own DestinationContextAuthorizer.
func ProjectStudioContext(
	ctx context.Context,
	auth AuthContext,
	catalog Store,
	tools ToolStore,
	calls ToolCallStore,
	in contextenvelope.Input,
	skills ...SkillStore,
) contextenvelope.Result {
	authz := NewStudioReturnRouteAuthorizer(auth, catalog, tools, calls).WithSkillStore(firstSkillStore(skills...))
	return contextenvelope.ProjectServerAuthorized(ctx, in, authz, authz, studioRegistry)
}

// ProjectStudioCrossProductContext projects a Studio context envelope to a foreign destination product
// using an explicit destination-owned DestinationContextAuthorizer while preserving live Studio
// return-route authorization against StudioRouteRegistry (CTX-01 / CTX-02 / STD-SKL-001).
func ProjectStudioCrossProductContext(
	ctx context.Context,
	auth AuthContext,
	catalog Store,
	tools ToolStore,
	calls ToolCallStore,
	destAuth contextenvelope.DestinationContextAuthorizer,
	in contextenvelope.Input,
	skills ...SkillStore,
) contextenvelope.Result {
	if !authorizeStudioCallerScope(auth, in.SourceTenantRef, in.EnvironmentRef) {
		return contextenvelope.ProjectServerAuthorized(ctx, in, nil, nil, nil)
	}
	returnAuth := NewStudioReturnRouteAuthorizer(auth, catalog, tools, calls).WithSkillStore(firstSkillStore(skills...))
	return contextenvelope.ProjectServerAuthorized(ctx, in, destAuth, returnAuth, studioRegistry)
}

// EvaluateStudioReturn re-authorizes a previously projected Studio Context Envelope on return
// without ever resurrecting a tenant revoked from AuthorizedTenantSet or synthesizing revoked environments (CTX-04 / STD-SKL-001).
func EvaluateStudioReturn(
	ctx context.Context,
	auth AuthContext,
	catalog Store,
	tools ToolStore,
	calls ToolCallStore,
	envelope contextenvelope.Result,
	skills ...SkillStore,
) contextenvelope.ReturnEvaluation {
	explicitATS := auth.ExplicitAuthorizedTenants || auth.AuthorizedTenantSet != nil
	var authTenants []string
	if explicitATS {
		authTenants = cloneStringsPreserveEmpty(auth.AuthorizedTenantSet)
		if authTenants == nil {
			authTenants = []string{}
		}
	} else if auth.TenantID != "" {
		authTenants = []string{auth.TenantID}
	}
	var authEnvs []string
	if auth.ExplicitAuthorizedEnvironments || auth.AuthorizedEnvironments != nil {
		authEnvs = cloneStringsPreserveEmpty(auth.AuthorizedEnvironments)
		if authEnvs == nil {
			authEnvs = []string{}
		}
	}
	scope := contextenvelope.ReturnScope{
		TenantRef:              auth.TenantID,
		EnvironmentRef:         auth.EnvironmentID,
		AuthorizedTenants:      authTenants,
		AuthorizedEnvironments: authEnvs,
	}
	returnAuth := NewStudioReturnRouteAuthorizer(auth, catalog, tools, calls).WithSkillStore(firstSkillStore(skills...))
	return contextenvelope.EvaluateReturn(ctx, envelope, scope, returnAuth)
}

// ContextualOwnerSurfaceNavigationLink pairs a validated CAP-STD-001 OwnerSurfaceNavigationLink
// with its authoritative CAP-SET-004 Context Envelope projection.
type ContextualOwnerSurfaceNavigationLink struct {
	OwnerSurfaceNavigationLink
	ContextEnvelope *contextenvelope.Result `json:"context_envelope,omitempty"`
}

// OpenOwningSurfaceWithContext resolves an authorized Studio Library asset into a validated
// ContextualOwnerSurfaceNavigationLink backed by a live CAP-SET-004 contextenvelope.ProjectAuthorized projection.
func (f *LibraryCatalogFacade) OpenOwningSurfaceWithContext(
	ctx context.Context,
	auth AuthContext,
	catalog Store,
	tools ToolStore,
	calls ToolCallStore,
	tenantRef, assetID, returnOrigin string,
	filters map[string]string,
	correlationID string,
	skills ...SkillStore,
) (*ContextualOwnerSurfaceNavigationLink, *ErrorEnvelope) {
	link, errEnv := f.OpenOwningSurface(ctx, auth, tenantRef, assetID, returnOrigin, filters, correlationID)
	if errEnv != nil {
		return nil, errEnv
	}
	envRef := link.EnvironmentID
	if envRef == "" {
		envRef = auth.EnvironmentID
	}
	// CTX-01: Enforce exact destination surface permission server-side BEFORE projecting context!
	requiredPerm := PermStudioLibraryRead
	if strings.HasPrefix(link.OwningSurface, "/studio/builder") {
		requiredPerm = PermStudioBuilderRead
	} else if strings.HasPrefix(link.OwningSurface, "/studio/control-room") || strings.HasPrefix(link.OwningSurface, "/studio/tool-calls") {
		requiredPerm = PermStudioControlRoomRead
	} else if strings.HasPrefix(link.OwningSurface, "/studio/skills") {
		requiredPerm = PermStudioSkillRead
	}
	if !auth.HasPermission(requiredPerm) {
		return nil, NewPermissionDeniedError(requiredPerm, link.CorrelationID)
	}
	proj := ProjectStudioContext(ctx, auth, catalog, tools, calls, contextenvelope.Input{
		SourceProduct:        "Studio",
		DestinationProduct:   "Studio",
		SourceTenantRef:      auth.TenantID,
		DestinationTenantRef: link.TenantID,
		EnvironmentRef:       envRef,
		EnvironmentTenantRef: link.TenantID,
		ReturnOrigin:         link.ReturnOrigin,
	}, skills...)
	if proj.Error != "" {
		return nil, NewError(ErrorCodeInvalidInput, "context envelope rejected navigation parameters", link.CorrelationID, 400, false)
	}
	if !proj.ProtectedRefsVisible {
		return nil, NewPermissionDeniedError(requiredPerm, link.CorrelationID)
	}
	link.ReturnOrigin = proj.ReturnOrigin
	return &ContextualOwnerSurfaceNavigationLink{
		OwnerSurfaceNavigationLink: *link,
		ContextEnvelope:            &proj,
	}, nil
}
