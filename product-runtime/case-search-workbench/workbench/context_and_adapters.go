package workbench

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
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

	casequeue "github.com/tobianahillel-afk/cmdr/product-runtime/case-queue"
	contextenvelope "github.com/tobianahillel-afk/cmdr/product-runtime/context-envelope"
	inspectionhost "github.com/tobianahillel-afk/cmdr/product-runtime/event-inspection-host"
	search "github.com/tobianahillel-afk/cmdr/product-runtime/event-search"
	hunt "github.com/tobianahillel-afk/cmdr/product-runtime/hunt-management"
	timeline "github.com/tobianahillel-afk/cmdr/product-runtime/investigation-timeline"
	savedquery "github.com/tobianahillel-afk/cmdr/product-runtime/saved-query-assets"
	workqueue "github.com/tobianahillel-afk/cmdr/product-runtime/work-queue"
)

const maxSchemaCatalogSnapshotBytes = 1 << 20

func validWorkbenchRef(v string) bool {
	if len(v) == 0 || len(v) > 128 || strings.TrimSpace(v) != v || !utf8.ValidString(v) {
		return false
	}
	if strings.EqualFold(v, "all") {
		return false
	}
	for _, r := range v {
		if r == '*' || r == '%' || r == '/' || r == '\\' || unicode.IsSpace(r) || unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return false
		}
	}
	return true
}

// -------------------------------------------------------------------------
// First-Party WorkspaceOperationAuthorizer (event-search.OperationAuthorizer, §49)
// -------------------------------------------------------------------------

type opGrantKey struct {
	actor  string
	tenant string
	env    string
	op     search.Operation
}

type opSourceKey struct {
	actor  string
	tenant string
	env    string
	source string
}

// WorkspaceOperationAuthorizer is a first-party, fail-closed, revocable server-side
// implementation of eventsearch.OperationAuthorizer enforcing exact operation and
// per-source telemetry grants within (actor, tenant, environment).
type WorkspaceOperationAuthorizer struct {
	mu      sync.RWMutex
	ops     map[opGrantKey]bool
	sources map[opSourceKey]bool
}

// NewWorkspaceOperationAuthorizer constructs a fail-closed WorkspaceOperationAuthorizer.
func NewWorkspaceOperationAuthorizer() *WorkspaceOperationAuthorizer {
	return &WorkspaceOperationAuthorizer{
		ops:     make(map[opGrantKey]bool),
		sources: make(map[opSourceKey]bool),
	}
}

// GrantOperation authorizes one or more Search Job lifecycle operations for (actor, tenant, env).
func (a *WorkspaceOperationAuthorizer) GrantOperation(actor, tenant, env string, ops ...search.Operation) {
	if a == nil {
		return
	}
	a.mu.Lock()
	for _, op := range ops {
		a.ops[opGrantKey{actor: actor, tenant: tenant, env: env, op: op}] = true
	}
	a.mu.Unlock()
}

// RevokeOperation revokes a Search Job lifecycle operation for (actor, tenant, env).
func (a *WorkspaceOperationAuthorizer) RevokeOperation(actor, tenant, env string, op search.Operation) {
	if a == nil {
		return
	}
	a.mu.Lock()
	delete(a.ops, opGrantKey{actor: actor, tenant: tenant, env: env, op: op})
	a.mu.Unlock()
}

// AllowSource grants telemetry source access for Search Job operations in (actor, tenant, env).
func (a *WorkspaceOperationAuthorizer) AllowSource(actor, tenant, env string, sources ...string) {
	if a == nil {
		return
	}
	a.mu.Lock()
	for _, src := range sources {
		a.sources[opSourceKey{actor: actor, tenant: tenant, env: env, source: src}] = true
	}
	a.mu.Unlock()
}

// RevokeSource revokes telemetry source access in (actor, tenant, env).
func (a *WorkspaceOperationAuthorizer) RevokeSource(actor, tenant, env, source string) {
	if a == nil {
		return
	}
	a.mu.Lock()
	delete(a.sources, opSourceKey{actor: actor, tenant: tenant, env: env, source: source})
	a.mu.Unlock()
}

// AuthorizeSource checks whether actor has live access to a specific telemetry source in (tenant, env).
func (a *WorkspaceOperationAuthorizer) AuthorizeSource(ctx context.Context, actor, tenant, env, source string) bool {
	if a == nil || ctx == nil || ctx.Err() != nil {
		return false
	}
	if !validWorkbenchRef(actor) || !validWorkbenchRef(tenant) || !validWorkbenchRef(env) || !validWorkbenchRef(source) {
		return false
	}
	a.mu.RLock()
	allowed := a.sources[opSourceKey{actor: actor, tenant: tenant, env: env, source: source}]
	a.mu.RUnlock()
	return allowed
}

// AuthorizeOperation implements search.OperationAuthorizer fail-closed.
func (a *WorkspaceOperationAuthorizer) AuthorizeOperation(ctx context.Context, req search.OperationAuthRequest) error {
	if a == nil || ctx == nil || ctx.Err() != nil {
		return search.ErrOperationUnauthorized
	}
	if !validWorkbenchRef(req.ActorRef) || req.Operation == "" {
		return search.ErrOperationUnauthorized
	}
	// R2-P1-01 / INV-S11: Allow the exact upfront recovery capability probe (OpJobRecover with both
	// TenantRef and EnvironmentRef empty and zero Sources) iff ActorRef holds OpJobRecover in at least
	// one (tenant, env) grant. Per-job recovery STILL enforces exact (tenant, env, sources) scope.
	if req.Operation == search.OpJobRecover && req.TenantRef == "" && req.EnvironmentRef == "" && len(req.Sources) == 0 {
		a.mu.RLock()
		defer a.mu.RUnlock()
		for k, granted := range a.ops {
			if granted && k.actor == req.ActorRef && k.op == search.OpJobRecover {
				return nil
			}
		}
		return search.ErrOperationUnauthorized
	}
	if !validWorkbenchRef(req.TenantRef) || !validWorkbenchRef(req.EnvironmentRef) {
		return search.ErrOperationUnauthorized
	}
	a.mu.RLock()
	defer a.mu.RUnlock()
	if !a.ops[opGrantKey{actor: req.ActorRef, tenant: req.TenantRef, env: req.EnvironmentRef, op: req.Operation}] {
		return search.ErrOperationUnauthorized
	}
	for _, src := range req.Sources {
		if !validWorkbenchRef(src) || !a.sources[opSourceKey{actor: req.ActorRef, tenant: req.TenantRef, env: req.EnvironmentRef, source: src}] {
			return search.ErrOperationUnauthorized
		}
	}
	return nil
}

// -------------------------------------------------------------------------
// First-Party Durable FileSourceSchemaCatalog (saved-query-assets.SourceSchemaCatalog, §49)
// -------------------------------------------------------------------------

// SourceFieldSpec describes a Data Source field's availability and access status.
type SourceFieldSpec struct {
	Name    string                `json:"name"`
	Allowed bool                  `json:"allowed"`
	State   savedquery.FieldState `json:"state"`
}

// SourceSchemaEntry is a durable tenant-scoped Data Source & field schema record.
type SourceSchemaEntry struct {
	TenantRef      string                 `json:"tenant_ref"`
	EnvironmentRef string                 `json:"environment_ref,omitempty"`
	SourceID       string                 `json:"source_id"`
	Allowed        bool                   `json:"allowed"`
	State          savedquery.SourceState `json:"state"`
	Fields         []SourceFieldSpec      `json:"fields,omitempty"`
}

type schemaCatalogSnapshot struct {
	SchemaVersion int                 `json:"schema_version"`
	Sources       []SourceSchemaEntry `json:"sources,omitempty"`
}

type schemaSourceKey struct {
	tenantRef string
	envRef    string
	sourceID  string
}

// FileSourceSchemaCatalog provides durable atomic JSON persistence implementing
// savedquery.SourceSchemaCatalog with 0o600 permissions and 1 MiB bounded snapshots.
type FileSourceSchemaCatalog struct {
	mu               sync.RWMutex
	path             string
	maxSnapshotBytes int
	sources          map[schemaSourceKey]SourceSchemaEntry
}

// NewFileSourceSchemaCatalog opens or initializes a multi-instance durable FileSourceSchemaCatalog at an absolute path.
func NewFileSourceSchemaCatalog(path string) (*FileSourceSchemaCatalog, error) {
	if !filepath.IsAbs(path) {
		return nil, errors.New("source schema catalog path must be absolute")
	}
	cleaned := filepath.Clean(path)
	c := &FileSourceSchemaCatalog{
		path:             cleaned,
		maxSnapshotBytes: maxSchemaCatalogSnapshotBytes,
		sources:          make(map[schemaSourceKey]SourceSchemaEntry),
	}
	if _, statErr := os.Lstat(filepath.Dir(cleaned)); statErr == nil {
		unlock, err := acquireWorkbenchFileLock(context.Background(), cleaned)
		if err != nil {
			return nil, err
		}
		defer unlock()
		if err := c.reloadLocked(); err != nil {
			return nil, err
		}
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return nil, statErr
	}
	return c, nil
}

func (c *FileSourceSchemaCatalog) reloadLocked() error {
	limit := c.maxSnapshotBytes
	if limit <= 0 {
		limit = maxSchemaCatalogSnapshotBytes
	}
	info, err := os.Lstat(c.path)
	if errors.Is(err, os.ErrNotExist) {
		c.sources = make(map[schemaSourceKey]SourceSchemaEntry)
		return nil
	}
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return errors.New("source schema catalog must be regular file")
	}
	f, err := os.Open(c.path) // #nosec G304 -- validated absolute regular file path
	if err != nil {
		return err
	}
	defer f.Close()
	fInfo, err := f.Stat()
	if err != nil || !fInfo.Mode().IsRegular() || !os.SameFile(info, fInfo) {
		return errors.New("source schema catalog file changed during open")
	}
	raw, err := io.ReadAll(io.LimitReader(f, int64(limit)+1))
	if err != nil {
		return err
	}
	if len(raw) == 0 || len(raw) > limit {
		return errors.New("source schema catalog snapshot empty or exceeds size limit")
	}
	var snap schemaCatalogSnapshot
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&snap); err != nil || (snap.SchemaVersion != 1 && snap.SchemaVersion != 2) {
		return errors.New("corrupt source schema catalog snapshot")
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return errors.New("corrupt source schema catalog snapshot: trailing data")
	}
	loaded := make(map[schemaSourceKey]SourceSchemaEntry, len(snap.Sources))
	for _, entry := range snap.Sources {
		if err := validateSourceSchemaEntry(entry); err != nil {
			return err
		}
		k := schemaSourceKey{tenantRef: entry.TenantRef, envRef: entry.EnvironmentRef, sourceID: entry.SourceID}
		if _, dup := loaded[k]; dup {
			return errors.New("duplicate source schema entry in snapshot")
		}
		loaded[k] = cloneSchemaEntry(entry)
	}
	c.sources = loaded
	return nil
}

func validSchemaFieldName(v string) bool {
	if len(v) == 0 || len(v) > 128 || strings.TrimSpace(v) != v || !utf8.ValidString(v) {
		return false
	}
	for _, r := range v {
		if r == '*' || r == '/' || r == '\\' || unicode.IsSpace(r) || unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return false
		}
	}
	return true
}

func validateSourceSchemaEntry(entry SourceSchemaEntry) error {
	if !validWorkbenchRef(entry.TenantRef) || !validWorkbenchRef(entry.SourceID) {
		return errors.New("invalid source schema identifier")
	}
	if entry.EnvironmentRef != "" && !validWorkbenchRef(entry.EnvironmentRef) {
		return errors.New("invalid source schema environment identifier")
	}
	switch entry.State {
	case savedquery.SourceAvailable, savedquery.SourceStale, savedquery.SourceMissing:
	default:
		return errors.New("invalid source schema state")
	}
	seenFields := make(map[string]struct{}, len(entry.Fields))
	for _, f := range entry.Fields {
		if !validSchemaFieldName(f.Name) {
			return errors.New("invalid source schema field name")
		}
		if _, dup := seenFields[f.Name]; dup {
			return errors.New("duplicate source schema field")
		}
		seenFields[f.Name] = struct{}{}
		switch f.State {
		case savedquery.FieldAvailable, savedquery.FieldStale, savedquery.FieldMissing, savedquery.FieldRemoved:
		default:
			return errors.New("invalid source schema field state")
		}
	}
	return nil
}

func cloneSchemaEntry(in SourceSchemaEntry) SourceSchemaEntry {
	cp := in
	if in.Fields != nil {
		cp.Fields = append([]SourceFieldSpec(nil), in.Fields...)
	}
	return cp
}

func (c *FileSourceSchemaCatalog) persistLocked() error {
	items := make([]SourceSchemaEntry, 0, len(c.sources))
	for _, e := range c.sources {
		items = append(items, cloneSchemaEntry(e))
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].TenantRef != items[j].TenantRef {
			return items[i].TenantRef < items[j].TenantRef
		}
		if items[i].EnvironmentRef != items[j].EnvironmentRef {
			return items[i].EnvironmentRef < items[j].EnvironmentRef
		}
		return items[i].SourceID < items[j].SourceID
	})
	raw, err := json.MarshalIndent(schemaCatalogSnapshot{SchemaVersion: 2, Sources: items}, "", "  ")
	if err != nil {
		return err
	}
	payload := append(raw, '\n')
	limit := c.maxSnapshotBytes
	if limit <= 0 {
		limit = maxSchemaCatalogSnapshotBytes
	}
	if len(payload) > limit {
		return errors.New("source schema catalog exceeds size limit")
	}
	dir := filepath.Dir(c.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".cmdr-schema-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	err = func() error {
		if e := tmp.Chmod(0o600); e != nil {
			return e
		}
		if _, e := tmp.Write(payload); e != nil {
			return e
		}
		if e := tmp.Sync(); e != nil {
			return e
		}
		return tmp.Close()
	}()
	if err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, c.path); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return syncWorkbenchDir(dir)
}

// RegisterSource durably registers or updates a tenant-scoped Data Source schema entry under cross-instance file lock.
func (c *FileSourceSchemaCatalog) RegisterSource(ctx context.Context, entry SourceSchemaEntry) error {
	if c == nil || ctx == nil || ctx.Err() != nil {
		return errors.New("source schema catalog unavailable")
	}
	if err := validateSourceSchemaEntry(entry); err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	unlock, err := acquireWorkbenchFileLock(ctx, c.path)
	if err != nil {
		return err
	}
	defer unlock()
	if err := c.reloadLocked(); err != nil {
		return err
	}
	k := schemaSourceKey{tenantRef: entry.TenantRef, envRef: entry.EnvironmentRef, sourceID: entry.SourceID}
	prev, had := c.sources[k]
	c.sources[k] = cloneSchemaEntry(entry)
	if err := c.persistLocked(); err != nil {
		if had {
			c.sources[k] = prev
		} else {
			delete(c.sources, k)
		}
		return err
	}
	return nil
}

// RevokeSourceForEnvironment marks an environment-scoped (or tenant-scoped when envRef=="") Data Source
// as unauthorized durably under cross-instance file lock (INV-C08).
func (c *FileSourceSchemaCatalog) RevokeSourceForEnvironment(ctx context.Context, tenantRef, envRef, sourceID string) error {
	if c == nil || ctx == nil || ctx.Err() != nil {
		return errors.New("source schema catalog unavailable")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	unlock, err := acquireWorkbenchFileLock(ctx, c.path)
	if err != nil {
		return err
	}
	defer unlock()
	if err := c.reloadLocked(); err != nil {
		return err
	}
	k := schemaSourceKey{tenantRef: tenantRef, envRef: envRef, sourceID: sourceID}
	prev, ok := c.sources[k]
	if !ok {
		return errors.New("source not found")
	}
	updated := cloneSchemaEntry(prev)
	updated.Allowed = false
	c.sources[k] = updated
	if err := c.persistLocked(); err != nil {
		c.sources[k] = prev
		return err
	}
	return nil
}

// RevokeSource marks a tenant-scoped (or unambiguous single-environment) Data Source as unauthorized
// durably under cross-instance file lock. Fails closed on multi-environment collision unless
// RevokeSourceForEnvironment is used (INV-C08).
func (c *FileSourceSchemaCatalog) RevokeSource(ctx context.Context, tenantRef, sourceID string) error {
	if c == nil || ctx == nil || ctx.Err() != nil {
		return errors.New("source schema catalog unavailable")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	unlock, err := acquireWorkbenchFileLock(ctx, c.path)
	if err != nil {
		return err
	}
	defer unlock()
	if err := c.reloadLocked(); err != nil {
		return err
	}
	k := schemaSourceKey{tenantRef: tenantRef, envRef: "", sourceID: sourceID}
	prev, ok := c.sources[k]
	if !ok {
		var matchedKey schemaSourceKey
		matches := 0
		for candKey, cand := range c.sources {
			if candKey.tenantRef == tenantRef && candKey.sourceID == sourceID {
				matchedKey = candKey
				prev = cand
				matches++
			}
		}
		if matches != 1 {
			return errors.New("source not found or ambiguous across environments")
		}
		k = matchedKey
	}
	updated := cloneSchemaEntry(prev)
	updated.Allowed = false
	c.sources[k] = updated
	if err := c.persistLocked(); err != nil {
		c.sources[k] = prev
		return err
	}
	return nil
}

func formatResolvedSchema(entry SourceSchemaEntry, fieldNames []string) savedquery.ResolvedSource {
	if !entry.Allowed {
		return savedquery.ResolvedSource{
			Exists: true, Allowed: false, TenantRef: entry.TenantRef,
			EnvironmentRef: entry.EnvironmentRef, State: entry.State,
		}
	}
	fieldMap := make(map[string]SourceFieldSpec, len(entry.Fields))
	for _, f := range entry.Fields {
		fieldMap[f.Name] = f
	}
	resolved := make([]savedquery.ResolvedField, 0, len(fieldNames))
	for _, name := range fieldNames {
		if spec, found := fieldMap[name]; found {
			resolved = append(resolved, savedquery.ResolvedField{
				Name: spec.Name, Allowed: spec.Allowed, State: spec.State,
			})
		} else {
			resolved = append(resolved, savedquery.ResolvedField{
				Name: name, Allowed: true, State: savedquery.FieldRemoved,
			})
		}
	}
	return savedquery.ResolvedSource{
		Exists:         true,
		Allowed:        true,
		TenantRef:      entry.TenantRef,
		EnvironmentRef: entry.EnvironmentRef,
		State:          entry.State,
		Fields:         resolved,
	}
}

// ResolveSourceSchemaForEnvironment implements savedquery.EnvironmentSourceSchemaCatalog (INV-C08):
// resolves the exact (tenantRef, environmentRef, sourceID) projection first, falling back to an
// explicit tenant-scoped definition (envRef=="") only when no environment projection overrides it.
func (c *FileSourceSchemaCatalog) ResolveSourceSchemaForEnvironment(ctx context.Context, tenantRef, environmentRef, sourceID string, fieldNames []string) (savedquery.ResolvedSource, error) {
	if c == nil || ctx == nil || ctx.Err() != nil {
		return savedquery.ResolvedSource{}, errors.New("source schema catalog unavailable")
	}
	c.mu.Lock()
	unlock, err := acquireWorkbenchFileLock(ctx, c.path)
	if err != nil {
		c.mu.Unlock()
		return savedquery.ResolvedSource{}, err
	}
	reloadErr := c.reloadLocked()
	var entry SourceSchemaEntry
	var ok bool
	if reloadErr == nil {
		if environmentRef != "" {
			entry, ok = c.sources[schemaSourceKey{tenantRef: tenantRef, envRef: environmentRef, sourceID: sourceID}]
		}
		if !ok {
			entry, ok = c.sources[schemaSourceKey{tenantRef: tenantRef, envRef: "", sourceID: sourceID}]
		}
	}
	unlock()
	c.mu.Unlock()
	if reloadErr != nil {
		return savedquery.ResolvedSource{}, reloadErr
	}
	if !ok {
		return savedquery.ResolvedSource{Exists: false, Allowed: false, State: savedquery.SourceMissing}, nil
	}
	return formatResolvedSchema(entry, fieldNames), nil
}

// ResolveSourceSchema implements savedquery.SourceSchemaCatalog against live durable schema records
// after reload. Fails closed if the same sourceID collides across multiple environments without
// an explicit tenant-scoped definition (INV-C08).
func (c *FileSourceSchemaCatalog) ResolveSourceSchema(ctx context.Context, tenantRef, sourceID string, fieldNames []string) (savedquery.ResolvedSource, error) {
	if c == nil || ctx == nil || ctx.Err() != nil {
		return savedquery.ResolvedSource{}, errors.New("source schema catalog unavailable")
	}
	c.mu.Lock()
	unlock, err := acquireWorkbenchFileLock(ctx, c.path)
	if err != nil {
		c.mu.Unlock()
		return savedquery.ResolvedSource{}, err
	}
	reloadErr := c.reloadLocked()
	var entry SourceSchemaEntry
	var ok bool
	if reloadErr == nil {
		entry, ok = c.sources[schemaSourceKey{tenantRef: tenantRef, envRef: "", sourceID: sourceID}]
		if !ok {
			matches := 0
			for candKey, cand := range c.sources {
				if candKey.tenantRef == tenantRef && candKey.sourceID == sourceID {
					entry = cand
					matches++
				}
			}
			ok = matches == 1
		}
	}
	unlock()
	c.mu.Unlock()
	if reloadErr != nil {
		return savedquery.ResolvedSource{}, reloadErr
	}
	if !ok {
		return savedquery.ResolvedSource{Exists: false, Allowed: false, State: savedquery.SourceMissing}, nil
	}
	return formatResolvedSchema(entry, fieldNames), nil
}

// -------------------------------------------------------------------------
// First-Party CommandStoreIncidentReadAdapter (case-queue.IncidentReadPort, §49)
// -------------------------------------------------------------------------

type commandIncidentPrincipalCtxKey struct{}

// WithCommandIncidentPrincipal binds the live verified requesting actor onto ctx
// so CommandStoreIncidentReadAdapter always enforces per-caller Command ACLs.
func WithCommandIncidentPrincipal(ctx context.Context, principal string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, commandIncidentPrincipalCtxKey{}, principal)
}

// CommandIncidentPrincipalFromContext extracts the live requesting principal from ctx.
func CommandIncidentPrincipalFromContext(ctx context.Context) (string, bool) {
	if ctx == nil {
		return "", false
	}
	p, ok := ctx.Value(commandIncidentPrincipalCtxKey{}).(string)
	if !ok || !validWorkbenchRef(p) {
		return "", false
	}
	return p, true
}

// CommandStoreIncidentReadAdapter implements casequeue.IncidentReadPort read-only against
// live Command FileCommandStore + CanonicalCommandOwner using the live context-bound caller
// principal, never a static construction-time identity.
type CommandStoreIncidentReadAdapter struct {
	store *workqueue.FileCommandStore
	owner *workqueue.CanonicalCommandOwner
}

// NewCommandStoreIncidentReadAdapter constructs a fail-closed read-only bridge from Investigate Cases to Command Incidents.
func NewCommandStoreIncidentReadAdapter(store *workqueue.FileCommandStore, owner *workqueue.CanonicalCommandOwner) (*CommandStoreIncidentReadAdapter, error) {
	if store == nil || owner == nil {
		return nil, errors.New("command incident read adapter requires command store and canonical owner")
	}
	return &CommandStoreIncidentReadAdapter{store: store, owner: owner}, nil
}

// ResolveIncidentReadOnly authorizes Incident read for the live context-bound caller via
// CanonicalCommandOwner BEFORE reading FileCommandStore, preventing confused-deputy access
// and cross-tenant or unauthorized existence oracles.
func (a *CommandStoreIncidentReadAdapter) ResolveIncidentReadOnly(ctx context.Context, tenantRef, environmentRef, incidentID string) (casequeue.ResolvedIncident, error) {
	if a == nil || a.store == nil || a.owner == nil || ctx == nil || ctx.Err() != nil {
		return casequeue.ResolvedIncident{}, errors.New("incident read port unavailable")
	}
	principal, ok := CommandIncidentPrincipalFromContext(ctx)
	if !ok || !validWorkbenchRef(tenantRef) || !validWorkbenchRef(environmentRef) || !validWorkbenchRef(incidentID) {
		return casequeue.ResolvedIncident{Exists: false, Allowed: false}, nil
	}
	canRead, err := a.owner.CanRead(ctx, principal, tenantRef, environmentRef, workqueue.Incident, incidentID)
	if err != nil {
		return casequeue.ResolvedIncident{}, err
	}
	if !canRead {
		return casequeue.ResolvedIncident{Exists: false, Allowed: false}, nil
	}
	inc, exists := a.store.GetIncident(tenantRef, environmentRef, incidentID)
	if !exists {
		return casequeue.ResolvedIncident{Exists: false, Allowed: false}, nil
	}
	priority := ""
	if inc.Factors.Priority != nil {
		priority = inc.Factors.Priority.Value
	}
	impact := ""
	if inc.Factors.Impact != nil {
		impact = inc.Factors.Impact.Value
	}
	return casequeue.ResolvedIncident{
		Exists:         true,
		Allowed:        true,
		TenantRef:      inc.TenantRef,
		EnvironmentRef: inc.EnvironmentRef,
		State:          string(inc.State),
		Priority:       priority,
		Impact:         impact,
		Owner:          inc.OwnerRef,
		UpdatedAt:      inc.UpdatedAt.UTC().Format(time.RFC3339Nano),
		LinkedCaseIDs:  append([]string(nil), inc.LinkedCaseIDs...),
	}, nil
}

// -------------------------------------------------------------------------
// CAP-SET-004 — Investigate Context Envelope Integration & Pivot HTTP Wiring
// -------------------------------------------------------------------------

// InvestigateLivePermissionAuthorizer provides live server-side permission & scope
// verification so Investigate context projections and return checks never rely solely
// on stale client/caller permission slices (CTX-01 / CTX-03).
type InvestigateLivePermissionAuthorizer interface {
	HasPermission(ctx context.Context, actor, tenant, env, permission string) (bool, error)
	AuthorizeScope(ctx context.Context, actor, tenant, env string) (bool, error)
}

// InvestigateSourceAuthorizer verifies live per-source telemetry read access for Search Job return routes.
type InvestigateSourceAuthorizer interface {
	AuthorizeSource(ctx context.Context, actor, tenant, env, source string) bool
}

// InvestigateCallerScope captures live verified caller permissions, teams, and source access
// for Investigate ReturnOrigin checks.
type InvestigateCallerScope struct {
	PrincipalID            string
	TenantRef              string
	AuthorizedTenants      []string
	EnvironmentRef         string
	AuthorizedEnvironments []string
	AuthorizedSources      []string
	Teams                  []string
	Permissions            []string
	SourceAuthorizer       InvestigateSourceAuthorizer
	LiveAuthorizer         InvestigateLivePermissionAuthorizer
}

// InvestigateRouteRegistry binds Investigate context transitions to the exact mounted HTTP routes
// across event-inspection-host, case-search-workbench, and investigation-timeline (CTX-02 / R-15).
func InvestigateRouteRegistry() *contextenvelope.RouteRegistry {
	entries := append(inspectionhost.MountedRoutes(),
		contextenvelope.RouteEntry{
			Path:                "/case-timeline",
			OwnerModule:         "command-investigate-host",
			Product:             "investigate",
			SurfaceKind:         contextenvelope.SurfaceMountedHTTP,
			Methods:             []string{"GET"},
			AllowedQueryParams:  []string{"case_id", "kind", "q", "from", "to", "limit", "offset", "origin_incident", "origin_view", "return_view", "return_status", "return_owner", "return_group", "return_sort"},
			RequiredPermissions: []string{casequeue.PermCaseRead},
		},
		contextenvelope.RouteEntry{
			Path:                "/investigate/timeline",
			OwnerModule:         "case-search-workbench",
			Product:             "investigate",
			SurfaceKind:         contextenvelope.SurfaceMountedHTTP,
			Methods:             []string{"GET"},
			AllowedQueryParams:  []string{"case_id", "kind", "q", "from", "to", "limit", "offset", "return"},
			RequiredPermissions: []string{casequeue.PermCaseRead},
		},
		contextenvelope.RouteEntry{
			Path:                "/investigate/cases",
			OwnerModule:         "case-search-workbench",
			Product:             "investigate",
			SurfaceKind:         contextenvelope.SurfaceMountedHTTP,
			Methods:             []string{"GET"},
			AllowedQueryParams:  []string{"tab", "view", "status", "selected", "scroll", "return", "return_token"},
			AllowObjectSuffix:   true,
			MaxObjectSegments:   1,
			RequiredPermissions: []string{casequeue.PermCaseRead},
		},
		contextenvelope.RouteEntry{
			Path:                "/investigate/hunts",
			OwnerModule:         "case-search-workbench",
			Product:             "investigate",
			SurfaceKind:         contextenvelope.SurfaceMountedHTTP,
			Methods:             []string{"GET"},
			AllowedQueryParams:  []string{"return"},
			AllowObjectSuffix:   true,
			MaxObjectSegments:   1,
			RequiredPermissions: []string{hunt.PermissionHypothesisRead, hunt.PermissionQueryRead, hunt.PermissionCaseRead},
		},
		contextenvelope.RouteEntry{
			Path:                "/investigate/saved-queries",
			OwnerModule:         "case-search-workbench",
			Product:             "investigate",
			SurfaceKind:         contextenvelope.SurfaceMountedHTTP,
			Methods:             []string{"GET"},
			AllowedQueryParams:  []string{"return"},
			AllowObjectSuffix:   true,
			MaxObjectSegments:   1,
			RequiredPermissions: []string{savedquery.PermissionQueryRead},
		},
	)
	invPosts := []struct {
		path  string
		perms []string
	}{
		{"/investigate/timeline/entries", []string{timeline.PermTimelineManage}},
		{"/investigate/timeline/entries/correct", []string{timeline.PermTimelineManage}},
		{"/investigate/timeline/entries/dispute", []string{timeline.PermTimelineManage}},
		{"/investigate/hunts/create", []string{hunt.PermissionHypothesisManage}},
		{"/investigate/hunts/transition", []string{hunt.PermissionHypothesisManage}},
		{"/investigate/hunts/contributors", []string{hunt.PermissionHypothesisManage}},
		{"/investigate/hunts/link-reference", []string{hunt.PermissionHypothesisManage}},
		{"/investigate/hunts/launch-search", []string{search.PermissionSearchExecute}},
		{"/investigate/hunts/promote-case", []string{casequeue.PermCaseCreate}},
		{"/investigate/hunts/reuse", []string{hunt.PermissionHypothesisManage}},
		{"/investigate/saved-queries/create", []string{savedquery.PermissionQueryManage}},
		{"/investigate/saved-queries/version", []string{savedquery.PermissionQueryManage}},
		{"/investigate/saved-queries/validate", []string{savedquery.PermissionQueryManage}},
		{"/investigate/saved-queries/share", []string{savedquery.PermissionQueryManage}},
		{"/investigate/saved-queries/duplicate", []string{savedquery.PermissionQueryManage}},
		{"/investigate/saved-queries/deprecate", []string{savedquery.PermissionQueryManage}},
		{"/investigate/saved-queries/supersede", []string{savedquery.PermissionQueryManage}},
		{"/investigate/saved-queries/archive", []string{savedquery.PermissionQueryManage}},
		{"/investigate/saved-queries/execute", []string{search.PermissionSearchExecute}},
		{"/investigate/cases/create", []string{casequeue.PermCaseCreate}},
		{"/investigate/cases/update", []string{casequeue.PermCaseManage}},
		{"/investigate/cases/assign", []string{casequeue.PermCaseManage}},
		{"/investigate/cases/transition", []string{casequeue.PermCaseManage}},
		{"/investigate/cases/link-incident", []string{casequeue.PermCaseManage}},
		{"/investigate/cases/accept-hunt", []string{casequeue.PermCaseCreate}},
		{"/investigate/cases/accept-search-link", []string{casequeue.PermCaseManage}},
		{"/investigate/cases/accept-inspection-link", []string{casequeue.PermCaseManage}},
		{"/investigate/cases/views/save", []string{casequeue.PermSavedViewManage}},
		{"/investigate/cases/views/revoke", []string{casequeue.PermSavedViewManage}},
		{"/investigate/cases/hypotheses/propose", []string{casequeue.PermHypothesisManage}},
		{"/investigate/cases/hypotheses/link-evidence", []string{casequeue.PermHypothesisManage}},
		{"/investigate/cases/hypotheses/transition", []string{casequeue.PermHypothesisManage}},
		{"/investigate/cases/hypotheses/supersede", []string{casequeue.PermHypothesisManage}},
		{"/investigate/cases/entities/register", []string{casequeue.PermCaseManage}},
		{"/investigate/cases/entities/annotate", []string{casequeue.PermCaseManage}},
		{"/investigate/cases/entities/pivot", []string{casequeue.PermCaseRead}},
		{"/investigate/cases/entities/link", []string{casequeue.PermCaseManage}},
		{"/investigate/cases/entities/flag-conflict", []string{casequeue.PermCaseManage}},
		{"/investigate/cases/entities/propose-merge", []string{casequeue.PermCaseManage}},
		{"/investigate/cases/entities/approve-merge", []string{casequeue.PermSharedEntityManage}},
		{"/investigate/cases/artifacts/register", []string{casequeue.PermArtifactManage}},
		{"/investigate/cases/artifacts/accept-proposal", []string{casequeue.PermArtifactManage}},
		{"/investigate/cases/artifacts/promote-attachment", []string{casequeue.PermArtifactManage}},
		{"/investigate/cases/artifacts/derivative", []string{casequeue.PermArtifactManage}},
		{"/investigate/cases/artifacts/mark-candidate", []string{casequeue.PermArtifactManage}},
		{"/investigate/cases/artifacts/retire", []string{casequeue.PermArtifactManage}},
		{"/investigate/cases/artifacts/export-prep", []string{casequeue.PermArtifactRead}},
		{"/investigate/cases/evidence/create", []string{casequeue.PermEvidenceManage}},
		{"/investigate/cases/evidence/accept-candidate", []string{casequeue.PermEvidenceManage}},
		{"/investigate/cases/evidence/qualify", []string{casequeue.PermEvidenceManage}},
		{"/investigate/cases/evidence/contest", []string{casequeue.PermEvidenceManage}},
		{"/investigate/cases/evidence/resolve-contest", []string{casequeue.PermEvidenceManage}},
		{"/investigate/cases/evidence/supersede", []string{casequeue.PermEvidenceManage}},
		{"/investigate/cases/evidence/withdraw", []string{casequeue.PermEvidenceManage}},
		{"/investigate/cases/evidence/export-prep", []string{casequeue.PermEvidenceRead}},
		{"/investigate/cases/findings/author", []string{casequeue.PermFindingManage}},
		{"/investigate/cases/findings/submit-review", []string{casequeue.PermFindingManage}},
		{"/investigate/cases/findings/confirm", []string{casequeue.PermFindingApprove}},
		{"/investigate/cases/findings/dispute", []string{casequeue.PermFindingManage}},
		{"/investigate/cases/findings/supersede", []string{casequeue.PermFindingManage}},
		{"/investigate/cases/findings/withdraw", []string{casequeue.PermFindingManage}},
		{"/investigate/cases/findings/action-request-prep", []string{casequeue.PermFindingRead}},
	}
	for _, p := range invPosts {
		entries = append(entries, contextenvelope.RouteEntry{
			Path:                p.path,
			OwnerModule:         "case-search-workbench",
			Product:             "investigate",
			SurfaceKind:         contextenvelope.SurfaceMountedHTTP,
			Methods:             []string{"POST"},
			RequiredPermissions: p.perms,
		})
	}
	reg, err := contextenvelope.NewRouteRegistry(entries...)
	if err != nil {
		panic("invalid InvestigateRouteRegistry: " + err.Error())
	}
	return reg
}

var investigateRegistry = InvestigateRouteRegistry()

// InvestigateReturnRouteAuthorizer implements contextenvelope.ReturnRouteAuthorizer,
// DestinationContextAuthorizer, and RouteRegistryProvider across Investigate surfaces.
type InvestigateReturnRouteAuthorizer struct {
	caller InvestigateCallerScope
	ws     *InvestigateWorkspace
	now    func() time.Time
}

// NewInvestigateReturnRouteAuthorizer constructs a fail-closed ReturnRouteAuthorizer for InvestigateWorkspace.
func NewInvestigateReturnRouteAuthorizer(caller InvestigateCallerScope, ws *InvestigateWorkspace) *InvestigateReturnRouteAuthorizer {
	return &InvestigateReturnRouteAuthorizer{
		caller: caller,
		ws:     ws,
		now:    func() time.Time { return time.Now().UTC() },
	}
}

// RouteRegistry implements contextenvelope.RouteRegistryProvider (CTX-02 / R-15).
func (a *InvestigateReturnRouteAuthorizer) RouteRegistry() *contextenvelope.RouteRegistry {
	return investigateRegistry
}

func (a *InvestigateReturnRouteAuthorizer) hasPerm(ctx context.Context, tenantRef, envRef, want string) bool {
	if a.caller.LiveAuthorizer == nil || !principalHasPerm(a.caller.Permissions, want) {
		return false
	}
	ok, err := a.caller.LiveAuthorizer.HasPermission(ctx, a.caller.PrincipalID, tenantRef, envRef, want)
	return err == nil && ok
}

func (a *InvestigateReturnRouteAuthorizer) hasAnyAuthorizedSource(ctx context.Context, tenantRef, envRef string) bool {
	for _, src := range a.caller.AuthorizedSources {
		if a.callerHasSource(ctx, tenantRef, envRef, src) {
			return true
		}
	}
	return false
}

func (a *InvestigateReturnRouteAuthorizer) callerHasSource(ctx context.Context, tenantRef, envRef, src string) bool {
	if !validWorkbenchRef(src) {
		return false
	}
	inList := false
	for _, s := range a.caller.AuthorizedSources {
		if s == src {
			inList = true
			break
		}
	}
	if !inList {
		return false
	}
	// CTX-03: Require a live source authorizer (caller-supplied OR workspace SourceAuth) — NEVER trust static slice alone!
	liveChecked := false
	if a.caller.SourceAuthorizer != nil {
		liveChecked = true
		if !a.caller.SourceAuthorizer.AuthorizeSource(ctx, a.caller.PrincipalID, tenantRef, envRef, src) {
			return false
		}
	}
	if a.ws != nil && a.ws.SourceAuth != nil {
		liveChecked = true
		if !a.ws.SourceAuth.AuthorizeSource(ctx, a.caller.PrincipalID, tenantRef, envRef, src) {
			return false
		}
	}
	return liveChecked
}

func (a *InvestigateReturnRouteAuthorizer) inAuthorizedScope(ctx context.Context, tenantRef, envRef string) bool {
	if !validWorkbenchRef(a.caller.PrincipalID) || !validWorkbenchRef(tenantRef) || a.caller.TenantRef != tenantRef {
		return false
	}
	tenantOK := false
	for _, t := range a.caller.AuthorizedTenants {
		if t == tenantRef {
			tenantOK = true
			break
		}
	}
	if !tenantOK {
		return false
	}
	if envRef != "" {
		if !validWorkbenchRef(envRef) || a.caller.EnvironmentRef != envRef {
			return false
		}
		envOK := false
		for _, e := range a.caller.AuthorizedEnvironments {
			if e == envRef {
				envOK = true
				break
			}
		}
		if !envOK {
			return false
		}
	}
	if a.caller.LiveAuthorizer == nil {
		return false
	}
	scopeEnv := envRef
	if scopeEnv == "" {
		scopeEnv = a.caller.EnvironmentRef
	}
	if ok, err := a.caller.LiveAuthorizer.AuthorizeScope(ctx, a.caller.PrincipalID, tenantRef, scopeEnv); err != nil || !ok {
		return false
	}
	return true
}

func (a *InvestigateReturnRouteAuthorizer) safeInvestigateFallback(ctx context.Context, tenantRef, envRef string) string {
	if a.hasPerm(ctx, tenantRef, envRef, search.PermissionSearchExecute) || a.hasPerm(ctx, tenantRef, envRef, search.PermissionSearchJobRead) {
		return "/investigate/event-search"
	}
	if a.hasPerm(ctx, tenantRef, envRef, casequeue.PermCaseRead) {
		return "/investigate/cases"
	}
	if a.hasPerm(ctx, tenantRef, envRef, savedquery.PermissionQueryRead) {
		return "/investigate/saved-queries"
	}
	if a.hasPerm(ctx, tenantRef, envRef, hunt.PermissionHypothesisRead) {
		return "/investigate/hunts"
	}
	return ""
}

// AuthorizeDestinationContext computes destination authorization, freshness, and environment
// compatibility strictly server-side (even when ReturnOrigin == "", CTX-01).
func (a *InvestigateReturnRouteAuthorizer) AuthorizeDestinationContext(ctx context.Context, req contextenvelope.DestinationContextAuthRequest) (contextenvelope.DestinationContextAuthDecision, error) {
	if a == nil || a.ws == nil || ctx == nil || ctx.Err() != nil {
		return contextenvelope.DestinationContextAuthDecision{Allowed: false}, nil
	}
	if !a.inAuthorizedScope(ctx, req.DestinationTenantRef, req.EnvironmentRef) {
		return contextenvelope.DestinationContextAuthDecision{Allowed: false}, nil
	}
	checkEnv := req.EnvironmentRef
	if checkEnv == "" {
		checkEnv = a.caller.EnvironmentRef
	}
	destProd := strings.ToLower(strings.TrimSpace(req.DestinationProduct))
	if destProd != "" && destProd != "investigate" {
		return contextenvelope.DestinationContextAuthDecision{Allowed: false}, nil
	}
	allowed := a.hasPerm(ctx, req.DestinationTenantRef, checkEnv, search.PermissionSearchExecute) ||
		a.hasPerm(ctx, req.DestinationTenantRef, checkEnv, search.PermissionSearchJobRead) ||
		a.hasPerm(ctx, req.DestinationTenantRef, checkEnv, search.PermissionTelemetryRead) ||
		a.hasPerm(ctx, req.DestinationTenantRef, checkEnv, casequeue.PermCaseRead) ||
		a.hasPerm(ctx, req.DestinationTenantRef, checkEnv, hunt.PermissionHypothesisRead) ||
		a.hasPerm(ctx, req.DestinationTenantRef, checkEnv, hunt.PermissionQueryRead) ||
		a.hasPerm(ctx, req.DestinationTenantRef, checkEnv, savedquery.PermissionQueryRead)
	if !allowed {
		return contextenvelope.DestinationContextAuthDecision{Allowed: false}, nil
	}
	now := time.Now().UTC()
	if a.now != nil {
		now = a.now().UTC()
	}
	exp := now.Add(15 * time.Minute)
	envCompat := req.EnvironmentRef != "" && req.EnvironmentRef == a.caller.EnvironmentRef && req.EnvironmentTenantRef == req.DestinationTenantRef
	return contextenvelope.DestinationContextAuthDecision{
		Allowed:                        true,
		ContextFresh:                   true,
		DestinationRequiresEnvironment: true,
		EnvironmentCompatible:          envCompat,
		IssuedAt:                       &now,
		ExpiresAt:                      &exp,
	}, nil
}

// AuthorizeReturnRoute re-authorizes Investigate return routes and embedded Case, Hunt,
// Saved Query Asset, or Search Job references against live canonical services and durable stores (CTX-02 / CTX-03).
func (a *InvestigateReturnRouteAuthorizer) AuthorizeReturnRoute(ctx context.Context, req contextenvelope.ReturnRouteAuthRequest) (contextenvelope.ReturnRouteAuthDecision, error) {
	if a == nil || a.ws == nil || ctx == nil || ctx.Err() != nil || req.EnvironmentRef == "" {
		return contextenvelope.ReturnRouteAuthDecision{Allowed: false}, nil
	}
	if !a.inAuthorizedScope(ctx, req.TenantRef, req.EnvironmentRef) {
		return contextenvelope.ReturnRouteAuthDecision{Allowed: false}, nil
	}
	canSearch := a.hasPerm(ctx, req.TenantRef, req.EnvironmentRef, search.PermissionSearchExecute) || a.hasPerm(ctx, req.TenantRef, req.EnvironmentRef, search.PermissionSearchJobRead)
	canJobRead := a.hasPerm(ctx, req.TenantRef, req.EnvironmentRef, search.PermissionSearchJobRead)
	canTelemetry := a.hasPerm(ctx, req.TenantRef, req.EnvironmentRef, search.PermissionTelemetryRead)
	canCase := a.hasPerm(ctx, req.TenantRef, req.EnvironmentRef, casequeue.PermCaseRead)
	canHunt := a.hasPerm(ctx, req.TenantRef, req.EnvironmentRef, hunt.PermissionQueryRead) || a.hasPerm(ctx, req.TenantRef, req.EnvironmentRef, hunt.PermissionHypothesisRead) || a.hasPerm(ctx, req.TenantRef, req.EnvironmentRef, hunt.PermissionCaseRead)
	canAsset := a.hasPerm(ctx, req.TenantRef, req.EnvironmentRef, savedquery.PermissionQueryRead)
	fb := a.safeInvestigateFallback(ctx, req.TenantRef, req.EnvironmentRef)

	if req.ProductRoot == "case-timeline" {
		if len(req.EmbeddedObjectRefs) == 0 && canCase {
			return contextenvelope.ReturnRouteAuthDecision{Allowed: true}, nil
		}
		return contextenvelope.ReturnRouteAuthDecision{Allowed: false, SafeFallbackRoute: fb}, nil
	}
	if req.ProductRoot != "investigate" {
		return contextenvelope.ReturnRouteAuthDecision{Allowed: false}, nil
	}

	switch req.Collection {
	case "event-search":
		hasSrc := a.hasAnyAuthorizedSource(ctx, req.TenantRef, req.EnvironmentRef)
		if len(req.EmbeddedObjectRefs) == 0 && canSearch {
			return contextenvelope.ReturnRouteAuthDecision{Allowed: true}, nil
		}
		if len(req.EmbeddedObjectRefs) == 1 && hasSrc {
			canExec := a.hasPerm(ctx, req.TenantRef, req.EnvironmentRef, search.PermissionSearchExecute)
			canManage := a.hasPerm(ctx, req.TenantRef, req.EnvironmentRef, search.PermissionSearchManage)
			switch req.EmbeddedObjectRefs[0] {
			case "execute":
				if canExec {
					return contextenvelope.ReturnRouteAuthDecision{Allowed: true}, nil
				}
			case "cancel":
				if canManage && canJobRead {
					return contextenvelope.ReturnRouteAuthDecision{Allowed: true}, nil
				}
			case "retry":
				if canExec && canJobRead {
					return contextenvelope.ReturnRouteAuthDecision{Allowed: true}, nil
				}
			case "status":
				if canJobRead {
					return contextenvelope.ReturnRouteAuthDecision{Allowed: true}, nil
				}
			case "results":
				if canJobRead && canTelemetry {
					return contextenvelope.ReturnRouteAuthDecision{Allowed: true}, nil
				}
			}
		}
		return contextenvelope.ReturnRouteAuthDecision{Allowed: false, SafeFallbackRoute: fb}, nil

	case "event-inspection":
		if len(req.EmbeddedObjectRefs) == 0 && canJobRead && canTelemetry && a.hasAnyAuthorizedSource(ctx, req.TenantRef, req.EnvironmentRef) {
			return contextenvelope.ReturnRouteAuthDecision{Allowed: true}, nil
		}
		return contextenvelope.ReturnRouteAuthDecision{Allowed: false, SafeFallbackRoute: fb}, nil

	case "timeline":
		if canCase && len(req.EmbeddedObjectRefs) == 0 {
			return contextenvelope.ReturnRouteAuthDecision{Allowed: true}, nil
		}
		return contextenvelope.ReturnRouteAuthDecision{Allowed: false, SafeFallbackRoute: fb}, nil

	case "cases":
		if !canCase {
			return contextenvelope.ReturnRouteAuthDecision{Allowed: false, SafeFallbackRoute: fb}, nil
		}
		if len(req.EmbeddedObjectRefs) == 0 {
			return contextenvelope.ReturnRouteAuthDecision{Allowed: true}, nil
		}
		if len(req.EmbeddedObjectRefs) != 1 || a.ws.CaseAuthority == nil {
			return contextenvelope.ReturnRouteAuthDecision{Allowed: false, SafeFallbackRoute: "/investigate/cases"}, nil
		}
		verdict, err := a.ws.CaseAuthority.AuthorizeCaseRead(ctx, timeline.PrincipalIdentity{
			ActorRef:       a.caller.PrincipalID,
			TenantRef:      req.TenantRef,
			EnvironmentRef: req.EnvironmentRef,
			Permissions:    a.caller.Permissions,
		}, req.EmbeddedObjectRefs[0])
		if err != nil || verdict != "allow" {
			return contextenvelope.ReturnRouteAuthDecision{Allowed: false, SafeFallbackRoute: "/investigate/cases"}, nil
		}
		return contextenvelope.ReturnRouteAuthDecision{Allowed: true}, nil

	case "hunts":
		if !canHunt {
			return contextenvelope.ReturnRouteAuthDecision{Allowed: false, SafeFallbackRoute: fb}, nil
		}
		if len(req.EmbeddedObjectRefs) == 0 {
			return contextenvelope.ReturnRouteAuthDecision{Allowed: true}, nil
		}
		if len(req.EmbeddedObjectRefs) != 1 || a.ws.Hunts == nil {
			return contextenvelope.ReturnRouteAuthDecision{Allowed: false, SafeFallbackRoute: "/investigate/hunts"}, nil
		}
		if a.ws.SourceAuthority != nil && a.ws.SourceAuthority.IsObjectRevoked(req.TenantRef, req.EnvironmentRef, "hunt", req.EmbeddedObjectRefs[0]) {
			return contextenvelope.ReturnRouteAuthDecision{Allowed: false, SafeFallbackRoute: "/investigate/hunts"}, nil
		}
		h, code := a.ws.Hunts.Get(ctx, hunt.CallerContext{
			PrincipalID:            a.caller.PrincipalID,
			ActiveTenantRef:        req.TenantRef,
			AuthorizedTenants:      a.caller.AuthorizedTenants,
			ActiveEnvironmentRef:   req.EnvironmentRef,
			AuthorizedEnvironments: a.caller.AuthorizedEnvironments,
			Teams:                  a.caller.Teams,
			Permissions:            a.caller.Permissions,
		}, req.TenantRef, req.EnvironmentRef, req.EmbeddedObjectRefs[0])
		if code != hunt.ErrorNone || h == nil || h.TenantRef != req.TenantRef || h.EnvironmentRef != req.EnvironmentRef || h.State == hunt.HuntStateArchived {
			return contextenvelope.ReturnRouteAuthDecision{Allowed: false, SafeFallbackRoute: "/investigate/hunts"}, nil
		}
		return contextenvelope.ReturnRouteAuthDecision{Allowed: true}, nil

	case "saved-queries":
		if !canAsset {
			return contextenvelope.ReturnRouteAuthDecision{Allowed: false, SafeFallbackRoute: fb}, nil
		}
		if len(req.EmbeddedObjectRefs) == 0 {
			return contextenvelope.ReturnRouteAuthDecision{Allowed: true}, nil
		}
		if len(req.EmbeddedObjectRefs) != 1 || a.ws.QueryAssets == nil {
			return contextenvelope.ReturnRouteAuthDecision{Allowed: false, SafeFallbackRoute: "/investigate/saved-queries"}, nil
		}
		isQueryRevoked := func(id string) bool {
			if a.ws.SourceAuthority == nil || strings.TrimSpace(id) == "" {
				return false
			}
			return a.ws.SourceAuthority.IsObjectRevoked(req.TenantRef, req.EnvironmentRef, "saved-query", id) ||
				a.ws.SourceAuthority.IsObjectRevoked(req.TenantRef, req.EnvironmentRef, "query", id)
		}
		if isQueryRevoked(req.EmbeddedObjectRefs[0]) {
			return contextenvelope.ReturnRouteAuthDecision{Allowed: false, SafeFallbackRoute: "/investigate/saved-queries"}, nil
		}
		asset, code := a.ws.QueryAssets.Get(ctx, savedquery.CallerContext{
			PrincipalID:            a.caller.PrincipalID,
			ActiveTenantRef:        req.TenantRef,
			AuthorizedTenants:      a.caller.AuthorizedTenants,
			ActiveEnvironmentRef:   req.EnvironmentRef,
			AuthorizedEnvironments: a.caller.AuthorizedEnvironments,
			Teams:                  a.caller.Teams,
			Permissions:            a.caller.Permissions,
		}, req.TenantRef, req.EmbeddedObjectRefs[0])
		if code != savedquery.ErrorNone || asset == nil || asset.TenantRef != req.TenantRef || asset.LifecycleState == savedquery.LifecycleArchived ||
			isQueryRevoked(asset.AssetID) || isQueryRevoked(asset.QueryRef) {
			return contextenvelope.ReturnRouteAuthDecision{Allowed: false, SafeFallbackRoute: "/investigate/saved-queries"}, nil
		}
		if asset.EnvironmentRef != "" && asset.EnvironmentRef != req.EnvironmentRef {
			return contextenvelope.ReturnRouteAuthDecision{Allowed: false, SafeFallbackRoute: "/investigate/saved-queries"}, nil
		}
		return contextenvelope.ReturnRouteAuthDecision{Allowed: true}, nil

	case "jobs":
		// CTX-03: Search Job return MUST require BOTH PermissionSearchJobRead AND PermissionTelemetryRead,
		// valid completed/partial job state, durable ExecutionStore binding + non-expired TTL,
		// ReferenceAuthorized state from RefResolver (fail-closed if nil!), and live source authorization
		// across EVERY provenance source AND result reference!
		if !canJobRead || !canTelemetry {
			return contextenvelope.ReturnRouteAuthDecision{Allowed: false, SafeFallbackRoute: fb}, nil
		}
		if len(req.EmbeddedObjectRefs) == 0 {
			return contextenvelope.ReturnRouteAuthDecision{Allowed: true}, nil
		}
		if len(req.EmbeddedObjectRefs) != 1 || a.ws.JobStore == nil || a.ws.ExecutionStore == nil || a.ws.RefResolver == nil {
			return contextenvelope.ReturnRouteAuthDecision{Allowed: false, SafeFallbackRoute: fb}, nil
		}
		job, err := a.ws.JobStore.Get(ctx, req.TenantRef, req.EmbeddedObjectRefs[0])
		if err != nil || job.Provenance.TenantRef != req.TenantRef || job.Provenance.EnvironmentRef != req.EnvironmentRef || len(job.Provenance.Sources) == 0 {
			return contextenvelope.ReturnRouteAuthDecision{Allowed: false, SafeFallbackRoute: fb}, nil
		}
		if job.State != search.JobCompleted && job.State != search.JobPartial {
			return contextenvelope.ReturnRouteAuthDecision{Allowed: false, SafeFallbackRoute: fb}, nil
		}
		execRec, eErr := a.ws.ExecutionStore.GetExecution(ctx, req.TenantRef, job.RunID)
		now := time.Now().UTC()
		if a.now != nil {
			now = a.now().UTC()
		}
		if eErr != nil || search.ValidateExecutionBinding(job, execRec) != nil || execRec.ExpiresAt.IsZero() || !now.Before(execRec.ExpiresAt.UTC()) {
			return contextenvelope.ReturnRouteAuthDecision{Allowed: false, SafeFallbackRoute: fb}, nil
		}
		huntCaller := hunt.CallerContext{
			PrincipalID:            a.caller.PrincipalID,
			ActiveTenantRef:        req.TenantRef,
			AuthorizedTenants:      a.caller.AuthorizedTenants,
			ActiveEnvironmentRef:   req.EnvironmentRef,
			AuthorizedEnvironments: a.caller.AuthorizedEnvironments,
			Teams:                  a.caller.Teams,
			Permissions:            a.caller.Permissions,
		}
		res, rErr := a.ws.RefResolver.ResolveReference(ctx, hunt.ReferenceResolutionRequest{
			TenantRef:      req.TenantRef,
			EnvironmentRef: req.EnvironmentRef,
			Kind:           hunt.ReferenceSearchJob,
			ID:             req.EmbeddedObjectRefs[0],
			Caller:         &huntCaller,
		})
		if rErr != nil || !res.Exists || !res.Allowed ||
			res.State == hunt.ReferenceUnavailable ||
			res.TenantRef != req.TenantRef || res.EnvironmentRef != req.EnvironmentRef {
			return contextenvelope.ReturnRouteAuthDecision{Allowed: false, SafeFallbackRoute: fb}, nil
		}
		if a.ws.TelemetryStore == nil {
			return contextenvelope.ReturnRouteAuthDecision{Allowed: false, SafeFallbackRoute: fb}, nil
		}
		for _, src := range job.Provenance.Sources {
			if !a.callerHasSource(ctx, req.TenantRef, req.EnvironmentRef, src) {
				return contextenvelope.ReturnRouteAuthDecision{Allowed: false, SafeFallbackRoute: fb}, nil
			}
			if a.ws.SourceAuthority != nil && a.ws.SourceAuthority.IsObjectRevoked(req.TenantRef, req.EnvironmentRef, "telemetry-source", src) {
				return contextenvelope.ReturnRouteAuthDecision{Allowed: false, SafeFallbackRoute: fb}, nil
			}
			if fr, found, fErr := a.ws.TelemetryStore.GetSourceFreshness(ctx, req.TenantRef, req.EnvironmentRef, src); fErr != nil || (found && fr.Status == search.FreshnessUnauthorized) {
				return contextenvelope.ReturnRouteAuthDecision{Allowed: false, SafeFallbackRoute: fb}, nil
			}
		}
		for _, rr := range job.ResultRefs {
			if !a.callerHasSource(ctx, req.TenantRef, req.EnvironmentRef, rr.Source) {
				return contextenvelope.ReturnRouteAuthDecision{Allowed: false, SafeFallbackRoute: fb}, nil
			}
			if a.ws.SourceAuthority != nil && (a.ws.SourceAuthority.IsObjectRevoked(req.TenantRef, req.EnvironmentRef, "telemetry-source", rr.Source) ||
				a.ws.SourceAuthority.IsObjectRevoked(req.TenantRef, req.EnvironmentRef, "telemetry-event", rr.Source+"@"+rr.Ref) ||
				a.ws.SourceAuthority.IsObjectRevoked(req.TenantRef, req.EnvironmentRef, "telemetry-event", rr.Ref)) {
				return contextenvelope.ReturnRouteAuthDecision{Allowed: false, SafeFallbackRoute: fb}, nil
			}
			if _, tErr := a.ws.TelemetryStore.GetEvent(ctx, req.TenantRef, req.EnvironmentRef, rr.Source, rr.Ref); tErr != nil {
				return contextenvelope.ReturnRouteAuthDecision{Allowed: false, SafeFallbackRoute: fb}, nil
			}
		}
		return contextenvelope.ReturnRouteAuthDecision{Allowed: true}, nil

	default:
		return contextenvelope.ReturnRouteAuthDecision{Allowed: false, SafeFallbackRoute: fb}, nil
	}
}

// ProjectInvestigateContext computes destination authorization, freshness, environment compatibility,
// and return-route authorization strictly server-side via InvestigateReturnRouteAuthorizer & RouteRegistry (CTX-01 / CTX-02).
// For transitions targeting a foreign product (e.g. Command), use ProjectInvestigateCrossProductContext
// with the destination product's own DestinationContextAuthorizer.
func (w *InvestigateWorkspace) ProjectInvestigateContext(ctx context.Context, caller InvestigateCallerScope, in contextenvelope.Input) contextenvelope.Result {
	if w == nil {
		return contextenvelope.ProjectAuthorized(ctx, in, nil)
	}
	authz := NewInvestigateReturnRouteAuthorizer(caller, w)
	return contextenvelope.ProjectServerAuthorized(ctx, in, authz, authz, investigateRegistry)
}

// ProjectInvestigateCrossProductContext projects an Investigate context envelope to a foreign destination
// product using an explicit destination-owned DestinationContextAuthorizer while enforcing live
// Investigate return-route authorization against InvestigateRouteRegistry (CTX-01 / CTX-02).
func (w *InvestigateWorkspace) ProjectInvestigateCrossProductContext(
	ctx context.Context,
	caller InvestigateCallerScope,
	destAuth contextenvelope.DestinationContextAuthorizer,
	in contextenvelope.Input,
) contextenvelope.Result {
	if w == nil {
		return contextenvelope.ProjectServerAuthorized(ctx, in, nil, nil, nil)
	}
	authz := NewInvestigateReturnRouteAuthorizer(caller, w)
	if !authz.inAuthorizedScope(ctx, in.SourceTenantRef, in.EnvironmentRef) {
		return contextenvelope.ProjectServerAuthorized(ctx, in, nil, nil, nil)
	}
	return contextenvelope.ProjectServerAuthorized(ctx, in, destAuth, authz, investigateRegistry)
}

// EvaluateInvestigateReturn re-authorizes a projected Investigate Context Envelope on return.
func (w *InvestigateWorkspace) EvaluateInvestigateReturn(ctx context.Context, caller InvestigateCallerScope, envelope contextenvelope.Result) contextenvelope.ReturnEvaluation {
	if w == nil {
		return contextenvelope.EvaluateReturn(ctx, envelope, contextenvelope.ReturnScope{}, nil)
	}
	scope := contextenvelope.ReturnScope{
		TenantRef:              caller.TenantRef,
		EnvironmentRef:         caller.EnvironmentRef,
		AuthorizedTenants:      append([]string(nil), caller.AuthorizedTenants...),
		AuthorizedEnvironments: append([]string(nil), caller.AuthorizedEnvironments...),
	}
	return contextenvelope.EvaluateReturn(ctx, envelope, scope, NewInvestigateReturnRouteAuthorizer(caller, w))
}

// NewInspectionHTTPHandlerWithPivot wires CAP-INV-004 Event Inspection + Pivot HTTP host
// to durable SearchJobStore, TelemetryEventStore, and first-party VerifiedSessionResolver +
// CanonicalInspectionAccessPolicy.
func (w *InvestigateWorkspace) NewInspectionHTTPHandlerWithPivot(
	sessions inspectionhost.SessionResolver,
	searchPol inspectionhost.SearchResultAccessPolicy,
	telPol inspectionhost.TelemetryAccessPolicy,
	pivotAuth inspectionhost.PivotAuthorizer,
) (http.Handler, error) {
	if w == nil {
		return nil, errors.New("investigate workspace unavailable")
	}
	searchOwner, err := inspectionhost.NewSearchJobStoreOwner(w.JobStore, searchPol)
	if err != nil {
		return nil, err
	}
	searchOwner.WithExecutionStore(w.ExecutionStore)
	telOwner, err := inspectionhost.NewTelemetryStoreOwner(w.TelemetryStore, telPol)
	if err != nil {
		return nil, err
	}
	return inspectionhost.NewHandlerWithPivotAuthorizer(sessions, searchOwner, telOwner, pivotAuth)
}

// WorkspaceCaseTargetVerifier verifies canonical Case target existence, environment binding,
// active lifecycle state, and live revocation for Event Inspection Class-2 action routes (INV-S12).
type WorkspaceCaseTargetVerifier struct {
	ws *InvestigateWorkspace
}

func (w *InvestigateWorkspace) NewCaseTargetVerifier() *WorkspaceCaseTargetVerifier {
	return &WorkspaceCaseTargetVerifier{ws: w}
}

func (v *WorkspaceCaseTargetVerifier) VerifyCaseTarget(ctx context.Context, tenantRef, envRef, caseRef, actorRef string) (bool, error) {
	if v == nil || v.ws == nil || v.ws.CaseStore == nil || ctx == nil || ctx.Err() != nil {
		return false, nil
	}
	if !validWorkbenchRef(tenantRef) || !validWorkbenchRef(envRef) || !validWorkbenchRef(caseRef) || !validWorkbenchRef(actorRef) {
		return false, nil
	}
	if v.ws.CaseAuthority != nil && v.ws.CaseAuthority.IsRevoked(tenantRef, envRef, caseRef) {
		return false, nil
	}
	c, ok := v.ws.CaseStore.GetCase(tenantRef, caseRef)
	if !ok || c.EnvironmentRef != envRef || c.State == casequeue.CaseClosed {
		return false, nil
	}
	return true, nil
}

type inspectionAuditSnapshot struct {
	SchemaVersion int                                    `json:"schema_version"`
	Events        []inspectionhost.InspectionActionAudit `json:"events"`
}

// FileInspectionActionAuditStore durably persists Event Inspection action audit records across restarts (INV-S12).
type FileInspectionActionAuditStore struct {
	mu     sync.RWMutex
	path   string
	events []inspectionhost.InspectionActionAudit
}

func NewFileInspectionActionAuditStore(path string) (*FileInspectionActionAuditStore, error) {
	clean := filepath.Clean(strings.TrimSpace(path))
	if clean == "" || clean == "." || !filepath.IsAbs(clean) {
		return nil, errors.New("inspection audit store requires absolute path")
	}
	s := &FileInspectionActionAuditStore{path: clean}
	unlock, err := acquireWorkbenchFileLock(context.Background(), clean)
	if err != nil {
		return nil, err
	}
	defer unlock()
	if err := s.reloadLocked(); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *FileInspectionActionAuditStore) reloadLocked() error {
	lstat, err := os.Lstat(s.path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			s.events = nil
			return nil
		}
		return err
	}
	if !lstat.Mode().IsRegular() || lstat.Size() == 0 || lstat.Size() > maxSchemaCatalogSnapshotBytes {
		return errors.New("invalid inspection audit snapshot regular file or size")
	}
	f, err := os.Open(s.path) // #nosec G304 -- validated absolute regular file path.
	if err != nil {
		return err
	}
	defer f.Close()
	fstat, err := f.Stat()
	if err != nil || !os.SameFile(lstat, fstat) || !fstat.Mode().IsRegular() {
		return errors.New("inspection audit snapshot replaced during open")
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxSchemaCatalogSnapshotBytes+1))
	if err != nil || len(raw) == 0 || len(raw) > maxSchemaCatalogSnapshotBytes {
		return errors.New("invalid inspection audit snapshot size")
	}
	var snap inspectionAuditSnapshot
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&snap); err != nil {
		return err
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return errors.New("trailing data in inspection audit snapshot")
	}
	if snap.SchemaVersion != 1 {
		return errors.New("unsupported inspection audit schema version")
	}
	for _, ev := range snap.Events {
		if strings.TrimSpace(ev.Action) == "" || !validWorkbenchRef(ev.ActorRef) ||
			!validWorkbenchRef(ev.TenantRef) || !validWorkbenchRef(ev.EnvironmentRef) ||
			ev.At.IsZero() {
			return errors.New("invalid inspection audit entry in snapshot")
		}
	}
	s.events = append([]inspectionhost.InspectionActionAudit(nil), snap.Events...)
	return nil
}

func (s *FileInspectionActionAuditStore) persistLocked() error {
	raw, err := json.MarshalIndent(inspectionAuditSnapshot{SchemaVersion: 1, Events: s.events}, "", "  ")
	if err != nil {
		return err
	}
	payload := append(raw, '\n')
	if len(payload) > maxSchemaCatalogSnapshotBytes {
		return errors.New("inspection audit store exceeds size limit")
	}
	dir := filepath.Dir(s.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".cmdr-insp-audit-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	err = func() error {
		if e := tmp.Chmod(0o600); e != nil {
			return e
		}
		if _, e := tmp.Write(payload); e != nil {
			return e
		}
		if e := tmp.Sync(); e != nil {
			return e
		}
		return tmp.Close()
	}()
	if err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, s.path); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return syncWorkbenchDir(dir)
}

func (s *FileInspectionActionAuditStore) RecordInspectionActionAudit(ctx context.Context, ev inspectionhost.InspectionActionAudit) error {
	if s == nil || ctx == nil || ctx.Err() != nil {
		return errors.New("inspection audit store unavailable")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	unlock, err := acquireWorkbenchFileLock(ctx, s.path)
	if err != nil {
		return err
	}
	defer unlock()
	if err := s.reloadLocked(); err != nil {
		return err
	}
	prev := append([]inspectionhost.InspectionActionAudit(nil), s.events...)
	s.events = append(s.events, ev)
	if err := s.persistLocked(); err != nil {
		s.events = prev
		return err
	}
	return nil
}

func (s *FileInspectionActionAuditStore) List() []inspectionhost.InspectionActionAudit {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	unlock, err := acquireWorkbenchFileLock(context.Background(), s.path)
	if err == nil {
		defer unlock()
		_ = s.reloadLocked()
	}
	return append([]inspectionhost.InspectionActionAudit(nil), s.events...)
}

// NewUnifiedInvestigateHTTPHandler exposes ALL authenticated Investigate HTTP routes
// (/investigate/event-search/*, /investigate/event-inspection, /investigate/event-inspection/pivot,
// and /investigate/event-inspection/{field-copy,case-link,artifact-proposal,evidence-candidate})
// wired directly to durable workspace stores, ExecutionStore TTL checks, CaseVerifier, AuditStore,
// and InspectionHandoffStore (INV-S09 / INV-S12 / INV-C03).
func (w *InvestigateWorkspace) NewUnifiedInvestigateHTTPHandler(
	sessions inspectionhost.SessionResolver,
	accessPol *inspectionhost.CanonicalInspectionAccessPolicy,
	readPolicy search.TelemetryReadPolicy,
	caseVerifier inspectionhost.CaseTargetVerifier,
	auditRecorder inspectionhost.ActionAuditRecorder,
) (http.Handler, error) {
	if w == nil || accessPol == nil || readPolicy == nil {
		return nil, errors.New("investigate workspace, canonical access policy, and read policy required")
	}
	// P1-01 / INV-S01: Wire readPolicy directly onto DeterministicQueryBackend so search predicate
	// evaluation enforces identical field-redaction boundaries as result projection!
	if w.Backend != nil {
		w.Backend.WithReadPolicy(readPolicy)
	}
	if caseVerifier == nil {
		caseVerifier = w.NewCaseTargetVerifier()
	}
	if auditRecorder == nil {
		auditRecorder = w.InspectionAuditStore
	}
	// Codex P1 / INV-S01: Intersect canonical readPolicy with accessPol across ALL Inspector,
	// Pivot, and Inspection Action owners so Search and Inspector enforce one unified redaction
	// and source-revocation boundary.
	intersectedPol, err := inspectionhost.NewIntersectedInspectionAccessPolicy(accessPol, readPolicy)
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
	inspHandler, err := inspectionhost.NewHandlerWithPivotAuthorizer(sessions, searchOwner, telOwner, intersectedPol)
	if err != nil {
		return nil, err
	}
	searchHandler, err := inspectionhost.NewSearchHandler(inspectionhost.SearchHTTPConfig{
		Sessions:    sessions,
		Coordinator: w.SearchCoordinator,
		JobStore:    w.JobStore,
		ExecStore:   w.ExecutionStore,
		Events:      w.TelemetryStore,
		ReadPolicy:  readPolicy,
		Policy:      accessPol,
	})
	if err != nil {
		return nil, err
	}
	actionsHandler, err := inspectionhost.NewActionsHandler(inspectionhost.InspectionActionsConfig{
		Sessions:      sessions,
		Search:        searchOwner,
		Events:        telOwner,
		Policy:        accessPol,
		Class2Policy:  inspectionPolicyAdapter{base: w.Policy},
		CaseVerifier:  caseVerifier,
		HandoffStore:  w.InspectionHandoffStore,
		AuditRecorder: auditRecorder,
	})
	if err != nil {
		return nil, err
	}
	return inspectionhost.NewUnifiedInvestigateHandler(inspHandler, searchHandler, actionsHandler), nil
}
