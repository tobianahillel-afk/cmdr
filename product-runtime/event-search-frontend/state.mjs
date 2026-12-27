const VERSION = 1;
const CONTROL = /[\u0000-\u001f\u007f]/u;
const FILTER_KEY = /^[A-Za-z0-9_.:-]{1,96}$/u;
const DANGEROUS_FILTER_KEYS = new Set(["__proto__", "prototype", "constructor"]);
const DEEP_LINK_KEYS = new Set([
  "version",
  "tenantId",
  "environmentId",
  "from",
  "to",
  "query",
  "sources",
  "filters",
  "activeRef",
  "returnTo",
]);
const URL_SINGLETON_KEYS = new Set([
  "v",
  "tenant",
  "environment",
  "from",
  "to",
  "q",
  "object",
  "return",
]);

export class StateValidationError extends Error {
  constructor(code, message) {
    super(message);
    this.name = "StateValidationError";
    this.code = code;
  }
}

export function normalizeDeepLinkState(input, expected = {}) {
  if (!isPlainObject(input)) {
    throw invalid("invalid-state", "deep-link state must be a plain object");
  }
  for (const key of Object.keys(input)) {
    if (!DEEP_LINK_KEYS.has(key)) {
      throw invalid("unknown-state-field", `unknown deep-link state field: ${key}`);
    }
  }
  if (input.version !== undefined && input.version !== VERSION) {
    throw invalid("unsupported-version", "unsupported deep-link state version");
  }

  const tenantId = requiredScope("tenant", input.tenantId);
  const environmentId = requiredScope("environment", input.environmentId);
  if (expected.tenantId !== undefined && tenantId !== requiredScope("expected tenant", expected.tenantId)) {
    throw invalid("tenant-mismatch", "deep link tenant does not match the selected tenant");
  }
  if (
    expected.environmentId !== undefined &&
    environmentId !== requiredScope("expected environment", expected.environmentId)
  ) {
    throw invalid("environment-mismatch", "deep link environment does not match the selected environment");
  }

  const from = normalizeInstant("from", input.from);
  const to = normalizeInstant("to", input.to);
  if (Date.parse(from) >= Date.parse(to)) {
    throw invalid("invalid-time-range", "deep-link time range must be ordered");
  }

  const query = requiredText("query", input.query);
  const sources = normalizeSources(input.sources);
  const filters = normalizeFilters(input.filters ?? Object.create(null));
  const activeRef = optionalOpaque("active object", input.activeRef);
  const returnTo = normalizeReturnPath(input.returnTo);

  return deepFreeze({
    version: VERSION,
    tenantId,
    environmentId,
    from,
    to,
    query,
    sources,
    filters,
    ...(activeRef === undefined ? {} : { activeRef }),
    ...(returnTo === undefined ? {} : { returnTo }),
  });
}

export function serializeDeepLinkState(input, expected = {}) {
  const state = normalizeDeepLinkState(input, expected);
  const params = new URLSearchParams();
  params.set("v", String(VERSION));
  params.set("tenant", state.tenantId);
  params.set("environment", state.environmentId);
  params.set("from", state.from);
  params.set("to", state.to);
  params.set("q", state.query);
  for (const source of state.sources) {
    params.append("source", source);
  }
  for (const key of Object.keys(state.filters).sort()) {
    for (const value of state.filters[key]) {
      params.append(`filter.${key}`, value);
    }
  }
  if (state.activeRef !== undefined) {
    params.set("object", state.activeRef);
  }
  if (state.returnTo !== undefined) {
    params.set("return", state.returnTo);
  }
  return `?${params.toString()}`;
}

export function parseDeepLink(search, expected = {}) {
  if (typeof search !== "string") {
    throw invalid("invalid-url-state", "deep-link query must be a string");
  }
  const raw = search.startsWith("?") ? search.slice(1) : search;
  const params = new URLSearchParams(raw);
  const seenSingleton = new Set();
  const sources = [];
  const filters = Object.create(null);
  const input = { version: VERSION, sources, filters };

  for (const [key, value] of params) {
    if (URL_SINGLETON_KEYS.has(key)) {
      if (seenSingleton.has(key)) {
        throw invalid("duplicate-url-field", `duplicate deep-link field: ${key}`);
      }
      seenSingleton.add(key);
      switch (key) {
        case "v":
          if (value !== String(VERSION)) {
            throw invalid("unsupported-version", "unsupported deep-link URL version");
          }
          break;
        case "tenant":
          input.tenantId = value;
          break;
        case "environment":
          input.environmentId = value;
          break;
        case "from":
          input.from = value;
          break;
        case "to":
          input.to = value;
          break;
        case "q":
          input.query = value;
          break;
        case "object":
          input.activeRef = value;
          break;
        case "return":
          input.returnTo = value;
          break;
      }
      continue;
    }
    if (key === "source") {
      sources.push(value);
      continue;
    }
    if (key.startsWith("filter.")) {
      const filterKey = key.slice("filter.".length);
      if (!Object.hasOwn(filters, filterKey)) {
        filters[filterKey] = [];
      }
      filters[filterKey].push(value);
      continue;
    }
    throw invalid("unknown-url-field", `unknown deep-link URL field: ${key}`);
  }
  return normalizeDeepLinkState(input, expected);
}

const SCOPE_CHANGE_KEYS = new Set([
  "tenantId",
  "environmentId",
  "sources",
  "query",
  "filters",
]);
const SAFE_SETTINGS_RETURN_PATH = /^\/settings(?:\/[A-Za-z0-9._-]+)?$/u;

function isSafeSettingsCollectionReturn(path) {
  if (typeof path !== "string" || !SAFE_SETTINGS_RETURN_PATH.test(path)) {
    return false;
  }
  const suffix = path.slice("/settings".length);
  return suffix === "" || (suffix !== "/." && suffix !== "/.." && !suffix.includes(".."));
}

// CAP-SET-004 client-side scope-change scrubber: changing tenant or environment
// clears protected active object references and incompatible return paths, and
// tenant switches never silently inherit prior-tenant environment, filters, sources, or query.
export function scrubContextOnScopeChange(currentState, nextScope) {
  const current = normalizeDeepLinkState(currentState);
  if (!isPlainObject(nextScope)) {
    throw invalid("invalid-scope-change", "next scope must be a plain object");
  }
  for (const key of Object.keys(nextScope)) {
    if (!SCOPE_CHANGE_KEYS.has(key)) {
      throw invalid("unknown-scope-field", `unknown scope-change field: ${key}`);
    }
  }
  const nextTenant = nextScope.tenantId !== undefined
    ? requiredScope("next tenant", nextScope.tenantId)
    : current.tenantId;
  const tenantChanged = nextTenant !== current.tenantId;
  if (tenantChanged) {
    if (nextScope.environmentId === undefined) {
      return deepFreeze({
        state: undefined,
        tenantId: nextTenant,
        environmentChoiceRequired: true,
        scrubbed: true,
        reason: "tenant-changed",
      });
    }
    const nextEnv = requiredScope("next environment", nextScope.environmentId);
    const nextInput = {
      version: current.version,
      tenantId: nextTenant,
      environmentId: nextEnv,
      from: current.from,
      to: current.to,
      query: nextScope.query,
      sources: nextScope.sources,
      filters: nextScope.filters ?? Object.create(null),
    };
    return deepFreeze({
      state: normalizeDeepLinkState(nextInput),
      environmentChoiceRequired: false,
      scrubbed: true,
      reason: "tenant-changed",
    });
  }

  const nextEnv = nextScope.environmentId !== undefined
    ? requiredScope("next environment", nextScope.environmentId)
    : current.environmentId;
  const envChanged = nextEnv !== current.environmentId;
  if (!envChanged) {
    return deepFreeze({
      state: current,
      environmentChoiceRequired: false,
      scrubbed: false,
      reason: "",
    });
  }
  const returnTo = isSafeSettingsCollectionReturn(current.returnTo) ? current.returnTo : undefined;
  const nextInput = {
    version: current.version,
    tenantId: nextTenant,
    environmentId: nextEnv,
    from: current.from,
    to: current.to,
    query: nextScope.query ?? current.query,
    sources: nextScope.sources ?? [...current.sources],
    filters: nextScope.filters ?? Object.fromEntries(Object.entries(current.filters).map(([k, v]) => [k, [...v]])),
    ...(returnTo === undefined ? {} : { returnTo }),
  };
  return deepFreeze({
    state: normalizeDeepLinkState(nextInput),
    environmentChoiceRequired: false,
    scrubbed: true,
    reason: "environment-changed",
  });
}

function normalizeSources(value) {
  if (!Array.isArray(value) || value.length === 0) {
    throw invalid("empty-sources", "at least one explicit source is required");
  }
  const sources = new Set();
  for (const item of value) {
    const source = requiredText("source", item);
    if (source === "*") {
      throw invalid("wildcard-source", "wildcard source scope is forbidden");
    }
    sources.add(source);
  }
  return Object.freeze([...sources].sort());
}

function normalizeFilters(value) {
  if (!isPlainObject(value)) {
    throw invalid("invalid-filters", "filters must be a plain object");
  }
  const out = Object.create(null);
  for (const key of Object.keys(value).sort()) {
    if (DANGEROUS_FILTER_KEYS.has(key) || !FILTER_KEY.test(key)) {
      throw invalid("invalid-filter-key", `invalid filter key: ${key}`);
    }
    const rawValues = Array.isArray(value[key]) ? value[key] : [value[key]];
    if (rawValues.length === 0) {
      throw invalid("empty-filter", `filter ${key} has no values`);
    }
    const normalized = new Set();
    for (const raw of rawValues) {
      normalized.add(requiredText(`filter ${key}`, raw));
    }
    out[key] = Object.freeze([...normalized].sort());
  }
  return Object.freeze(out);
}

function requiredScope(label, value) {
  const result = requiredText(label, value);
  if (result === "*") {
    throw invalid("wildcard-scope", `${label} wildcard is forbidden`);
  }
  return result;
}

function requiredText(label, value) {
  if (typeof value !== "string") {
    throw invalid("invalid-text", `${label} must be a string`);
  }
  const normalized = value.trim();
  if (normalized === "" || CONTROL.test(normalized)) {
    throw invalid("invalid-text", `${label} must be non-empty and control-free`);
  }
  return normalized;
}

function optionalOpaque(label, value) {
  if (value === undefined || value === null || value === "") {
    return undefined;
  }
  return requiredText(label, value);
}

function normalizeInstant(label, value) {
  const text = requiredText(label, value);
  const milliseconds = Date.parse(text);
  if (!Number.isFinite(milliseconds)) {
    throw invalid("invalid-time", `${label} must be an RFC3339-compatible instant`);
  }
  return new Date(milliseconds).toISOString();
}

// Exact mounted GET/HTML HTTP routes currently served by first-party Go hosts (A06):
// Domain-surface-contract routes remain valid in returnTo contracts, but MUST NOT
// be rendered as broken clickable <a> links until actually mounted on a Go HTTP host.
const MOUNTED_HTTP_RETURN_ROUTES = new Set([
  "/command/work-queue",
  "/command/incident-detail",
  "/command/incidents",
  "/command/tasks",
  "/command/bulk",
  "/command/escalations",
  "/case-timeline",
  "/investigate/timeline",
  "/investigate/event-search",
  "/investigate/jobs",
  "/investigate/hunts",
  "/investigate/saved-queries",
  "/investigate/cases",
  "/studio/library",
  "/studio/tools",
  "/studio/skills",
  "/studio/tool-calls",
  "/studio/control-room",
  "/settings/context",
  "/settings/secrets",
  "/settings/dependencies",
]);

const MOUNTED_HTTP_OBJECT_ROUTE_PREFIXES = new Map([
  ["/command/incidents/", 1],
  ["/command/tasks/", 1],
  ["/investigate/cases/", 1],
  ["/investigate/hunts/", 1],
  ["/investigate/saved-queries/", 1],
  ["/investigate/jobs/", 1],
  ["/studio/library/", 2],
  ["/studio/tools/", 1],
  ["/studio/skills/", 1],
  ["/studio/tool-calls/", 1],
  ["/settings/secrets/", 1],
  ["/settings/dependencies/", 1],
]);

const STUDIO_BLOCKED_EXECUTION_VERBS = new Set(["invoke", "execute", "run", "call", "trigger"]);
const STUDIO_VALID_ASSET_KINDS = new Set(["tool", "skill", "workflow", "automation-agent", "agent-team"]);
const MOUNTED_POST_ONLY_ACTION_SEGMENTS = new Map([
  ["/studio/library/", new Set(["validate-metadata", "metadata", "assign-owner", "supersede", "clone-prep"])],
  ["/studio/tools/", new Set(["create", "update", "validate", "runtime-availability", "inputs", "outputs", "eligibility", "dependencies"])],
  ["/studio/skills/", new Set(["create", "update", "version", "validate", "lifecycle", "consumer-ref"])],
  ["/studio/tool-calls/", new Set(["prepare", "submit", "cancel", "handoff"])],
  ["/settings/secrets/", new Set(["register", "validate", "transition", "handoff", "external-outcome"])],
  ["/settings/dependencies/", new Set(["upsert", "health", "consumers", "revoke"])],
  ["/investigate/hunts/", new Set(["create", "transition", "contributors", "link-reference", "launch-search", "promote-case", "reuse"])],
  ["/investigate/saved-queries/", new Set(["create", "version", "validate", "share", "duplicate", "deprecate", "supersede", "archive", "execute"])],
  ["/investigate/cases/", new Set(["create", "update", "assign", "transition", "link-incident", "accept-hunt", "accept-search-link", "accept-inspection-link", "views", "hypotheses", "entities", "artifacts", "evidence", "findings"])],
  ["/command/incidents/", new Set(["ingest-alert", "create", "transition", "link-case", "link-govern-result", "action-request", "reconcile-outbox"])],
  ["/command/tasks/", new Set(["create", "dependency", "transition", "close", "invalidate-relation"])],
]);

export function isMountedCMDRHTTPRoute(pathname) {
  if (typeof pathname !== "string" || !pathname.startsWith("/") || pathname.includes("..")) {
    return false;
  }
  if (pathname.startsWith("/studio/")) {
    const trimmed = pathname.endsWith("/") ? pathname.slice(0, -1) : pathname;
    const lastSeg = trimmed.slice(trimmed.lastIndexOf("/") + 1).toLowerCase();
    if (STUDIO_BLOCKED_EXECUTION_VERBS.has(lastSeg)) {
      return false;
    }
  }
  if (MOUNTED_HTTP_RETURN_ROUTES.has(pathname)) {
    return true;
  }
  for (const [prefix, maxSegments] of MOUNTED_HTTP_OBJECT_ROUTE_PREFIXES.entries()) {
    if (pathname.startsWith(prefix)) {
      const rest = pathname.slice(prefix.length);
      if (rest.length === 0 || rest.endsWith("/")) {
        return false;
      }
      const segments = rest.split("/");
      if (segments.length <= maxSegments && segments.every((s) => s.length > 0 && !s.includes("%"))) {
        const postOnly = MOUNTED_POST_ONLY_ACTION_SEGMENTS.get(prefix);
        if (postOnly && postOnly.has(segments[0].toLowerCase())) {
          return false;
        }
        if (prefix === "/studio/library/" && segments.length === 2 && !STUDIO_VALID_ASSET_KINDS.has(segments[0])) {
          return false;
        }
        return true;
      }
      return false;
    }
  }
  return false;
}

// Exact canonical CMDR route registry alignment (CTX-02 / R-15):
// distinguishes registered mounted HTTP routes & domain surface contracts from ghost/unregistered routes.
const REGISTERED_EXACT_RETURN_ROUTES = new Set([
  "/command/work-queue",
  "/command/incident-detail",
  "/command/incidents",
  "/command/tasks",
  "/command/bulk",
  "/command/escalations",
  "/case-timeline",
  "/investigate/timeline",
  "/investigate/event-search",
  "/investigate/event-search/execute",
  "/investigate/event-search/status",
  "/investigate/event-search/cancel",
  "/investigate/event-search/retry",
  "/investigate/event-search/results",
  "/investigate/event-inspection",
  "/investigate/event-inspection/pivot",
  "/investigate/event-inspection/field-copy",
  "/investigate/event-inspection/case-link",
  "/investigate/event-inspection/artifact-proposal",
  "/investigate/event-inspection/evidence-candidate",
  "/investigate/cases",
  "/investigate/hunts",
  "/investigate/saved-queries",
  "/investigate/jobs",
  "/studio",
  "/studio/library",
  "/studio/tools",
  "/studio/skills",
  "/studio/tool-calls",
  "/studio/builder",
  "/studio/control-room",
  "/settings",
  "/settings/general",
  "/settings/context",
  "/settings/tenants",
  "/settings/environments",
  "/settings/secrets",
  "/settings/dependencies",
]);

const REGISTERED_OBJECT_ROUTE_PREFIXES = new Map([
  ["/command/incidents/", 1],
  ["/command/tasks/", 1],
  ["/investigate/cases/", 1],
  ["/investigate/case/", 1],
  ["/investigate/hunts/", 1],
  ["/investigate/saved-queries/", 1],
  ["/investigate/jobs/", 1],
  ["/studio/library/", 2],
  ["/studio/tools/", 1],
  ["/studio/skills/", 1],
  ["/studio/tool-calls/", 1],
  ["/settings/secrets/", 1],
  ["/settings/dependencies/", 1],
]);

export function isRegisteredCMDRReturnPathname(pathname) {
  if (typeof pathname !== "string" || !pathname.startsWith("/") || pathname.includes("..")) {
    return false;
  }
  if (pathname.startsWith("/studio/")) {
    const trimmed = pathname.endsWith("/") ? pathname.slice(0, -1) : pathname;
    const lastSeg = trimmed.slice(trimmed.lastIndexOf("/") + 1).toLowerCase();
    if (STUDIO_BLOCKED_EXECUTION_VERBS.has(lastSeg)) {
      return false;
    }
  }
  if (REGISTERED_EXACT_RETURN_ROUTES.has(pathname)) {
    return true;
  }
  for (const [prefix, maxSegments] of REGISTERED_OBJECT_ROUTE_PREFIXES.entries()) {
    if (pathname.startsWith(prefix)) {
      const rest = pathname.slice(prefix.length);
      if (rest.length === 0 || rest.endsWith("/")) {
        return false;
      }
      const segments = rest.split("/");
      if (segments.length <= maxSegments && segments.every((s) => s.length > 0 && !s.includes("%"))) {
        const postOnly = MOUNTED_POST_ONLY_ACTION_SEGMENTS.get(prefix);
        if (postOnly && postOnly.has(segments[0].toLowerCase())) {
          return false;
        }
        return true;
      }
      return false;
    }
  }
  return false;
}

function normalizeReturnPath(value) {
  if (value === undefined || value === null || value === "") {
    return undefined;
  }
  const path = requiredText("return path", value);
  if (!path.startsWith("/") || path.startsWith("//") || path.includes("\\") || path.includes("..")) {
    throw invalid("unsafe-return-path", "return path must stay inside registered CMDR surface routes");
  }
  const resolved = new URL(path, "https://cmdr.invalid");
  if (resolved.origin !== "https://cmdr.invalid" || !isRegisteredCMDRReturnPathname(resolved.pathname)) {
    throw invalid("unsafe-return-path", "return path must match a registered CMDR route contract");
  }
  return `${resolved.pathname}${resolved.search}${resolved.hash}`;
}

function isPlainObject(value) {
  if (value === null || typeof value !== "object" || Array.isArray(value)) {
    return false;
  }
  const prototype = Object.getPrototypeOf(value);
  return prototype === Object.prototype || prototype === null;
}

function deepFreeze(value) {
  if (value && typeof value === "object" && !Object.isFrozen(value)) {
    for (const item of Object.values(value)) {
      deepFreeze(item);
    }
    Object.freeze(value);
  }
  return value;
}

function invalid(code, message) {
  return new StateValidationError(code, message);
}
