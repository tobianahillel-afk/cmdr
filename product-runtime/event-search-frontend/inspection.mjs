import { normalizeDeepLinkState } from "./state.mjs";

const REF = /^[A-Za-z0-9_.:/-]{1,256}$/u;
const FIELD = /^[A-Za-z0-9_.:-]{1,128}$/u;
const STATES = new Set(["available", "partial", "restricted", "source-unavailable", "tombstone"]);
const MAX_FIELDS = 256;

export class InspectionJourneyError extends Error {
  constructor(code) {
    super(code);
    this.name = "InspectionJourneyError";
    this.code = code;
  }
}

const fail = (code) => { throw new InspectionJourneyError(code); };
const record = (v) => v !== null && typeof v === "object" &&
  !Array.isArray(v) && (Object.getPrototypeOf(v) === Object.prototype || Object.getPrototypeOf(v) === null);
const ref = (v) => typeof v === "string" && REF.test(v);
const text = (v, max = 4096) => typeof v === "string" && v.length <= max &&
  !v.includes("\u0000");
const immutable = (value) => {
  if (value !== null && typeof value === "object" && !Object.isFrozen(value)) {
    for (const item of Object.values(value)) immutable(item);
    Object.freeze(value);
  }
  return value;
};

function fields(value) {
  if (!record(value) || Object.keys(value).length > MAX_FIELDS) fail("invalid-fields");
  const out = Object.create(null);
  for (const [key, val] of Object.entries(value)) {
    if (!FIELD.test(key) || ["__proto__", "constructor", "prototype"].includes(key) || !text(val)) {
      fail("invalid-field-value");
    }
    out[key] = val;
  }
  return out;
}

function payload(input) {
  if (!record(input) || !["allowed", "denied"].includes(input.access)) fail("invalid-payload");
  if (input.access === "denied") {
    if (Object.hasOwn(input, "text")) fail("denied-payload-present");
    return { access: "denied" };
  }
  const masked = input.masked === true;
  if (input.masked !== undefined && typeof input.masked !== "boolean") fail("invalid-payload");
  const rawText = input.text === undefined && masked ? "" : input.text;
  if (!text(rawText, 65536)) fail("invalid-payload-text");
  return masked ? { access: "allowed", text: rawText, masked: true } : { access: "allowed", text: rawText };
}

// Only the host's already-authorized projection can be displayed. Nothing in
// the browser response or search URL is a proof of access; reauthorization
// and sensitive-field classification belong to the server adapter.
export function normalizeInspection(input, request) {
  if (!record(input) || input.kind !== "inspection") fail("invalid-inspection");
  for (const key of ["tenantRef", "environmentRef", "eventRef", "correlationId"]) {
    if (!ref(input[key]) || input[key] !== request[key]) fail("inspection-scope-mismatch");
  }
  if (!STATES.has(input.state)) fail("invalid-event-state");
  if (input.occurredAt !== undefined && exactInstant(input.occurredAt) === null) fail("invalid-timestamp");
  if (input.ingestedAt !== undefined && exactInstant(input.ingestedAt) === null) fail("invalid-timestamp");
  if (input.freshnessStatus !== undefined && !text(input.freshnessStatus, 64)) fail("invalid-freshness-status");
  if (!record(input.source) || !ref(input.source.sourceRef) ||
      !text(input.source.dataSourceRef ?? "", 256) || !record(input.parser)) fail("invalid-provenance");
  for (const key of ["parserRef", "version", "status"]) {
    if (!text(input.parser[key] ?? "", 256)) fail("invalid-parser");
  }
  const raw = payload(input.raw);
  const rendered = payload(input.rendered);
  if (raw.access === "denied" && input.rawDerivedSensitive !== undefined &&
      Object.keys(fields(input.rawDerivedSensitive)).length !== 0) {
    fail("raw-derived-without-access");
  }
  const enrichments = input.enrichments ?? [];
  if (!Array.isArray(enrichments) || enrichments.length > 64) fail("invalid-enrichments");
  const normalized = enrichments.map((enrichment) => {
    if (!record(enrichment) || !ref(enrichment.producer) ||
        !text(enrichment.version, 256) || !text(enrichment.freshness, 256) ||
        typeof enrichment.stale !== "boolean" || enrichment.presentedAsSource === true) {
      fail("invalid-enrichment-provenance");
    }
    return {
      producer: enrichment.producer,
      version: enrichment.version,
      freshness: enrichment.freshness,
      stale: enrichment.stale,
      values: fields(enrichment.values ?? {}),
    };
  });
  const missingFields = input.missingFields ?? [];
  if (!Array.isArray(missingFields) || missingFields.length > MAX_FIELDS ||
      !missingFields.every((x) => typeof x === "string" && FIELD.test(x))) {
    fail("invalid-missing-fields");
  }
  return immutable({
    kind: "inspected", tenantRef: request.tenantRef,
    environmentRef: request.environmentRef, eventRef: request.eventRef,
    ...(input.occurredAt !== undefined ? { occurredAt: input.occurredAt } : {}),
    ...(input.ingestedAt !== undefined ? { ingestedAt: input.ingestedAt } : {}),
    ...(input.freshnessStatus !== undefined ? { freshnessStatus: input.freshnessStatus } : {}),
    correlationId: request.correlationId, state: input.state,
    source: { sourceRef: input.source.sourceRef, dataSourceRef: input.source.dataSourceRef ?? "" },
    parser: { parserRef: input.parser.parserRef ?? "", version: input.parser.version ?? "",
      status: input.parser.status ?? "" },
    sourceFields: fields(input.sourceFields ?? {}),
    normalizedFields: fields(input.normalizedFields ?? {}),
    rawDerivedSensitive: raw.access === "allowed" ? fields(input.rawDerivedSensitive ?? {}) : fields({}),
    missingFields: [...missingFields], enrichments: normalized, raw, rendered,
  });
}

// A chosen field must exist in the authorized visible Inspector projection.
function pivotOrigins(inspected, field, value) {
  const result = [];
  for (const [name, values] of [["source", inspected.sourceFields],
    ["normalized", inspected.normalizedFields],
    ["raw-derived-sensitive", inspected.rawDerivedSensitive]]) {
    if (Object.hasOwn(values, field) && values[field] === value) result.push(name);
  }
  for (const enrichment of inspected.enrichments) {
    if (Object.hasOwn(enrichment.values, field) && enrichment.values[field] === value) {
      result.push(`enrichment:${enrichment.producer}@${enrichment.version}`);
    }
  }
  return result;
}

// Go normalizes RFC3339 UTC dates ("Z"), while JS commonly serializes
// the same instant with ".000Z". Compare exact nanoseconds, not text or
// lossy millisecond-only Date objects; never widen the chosen Search range.
const RFC3339_TIME = /^(\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2})(?:\.(\d{1,9}))?(Z|[+-]\d{2}:\d{2})$/u;
function exactInstant(value) {
  if (!text(value, 64)) return null;
  const parts = RFC3339_TIME.exec(value);
  if (!parts) return null;
  const seconds = Date.parse(parts[1] + parts[3]);
  if (!Number.isFinite(seconds)) return null;
  const fraction = BigInt((parts[2] ?? "").padEnd(9, "0") || "0");
  return BigInt(seconds) * 1_000_000n + fraction;
}
function sameInstant(first, second) {
  const left = exactInstant(first);
  return left !== null && left === exactInstant(second);
}

// A draft is not a Query execution or permission token. Trust remains on Go.
export function normalizePivotDraft(input, request, inspected) {
  if (!record(input) || input.kind !== "pivot-draft" ||
      input.targetCapability !== "CAP-INV-002" || input.auditRequired !== true ||
      !FIELD.test(input.field ?? "") || input.field !== request.field ||
      !text(input.value) || input.value !== request.value ||
      input.jobId !== request.jobId || input.runId !== request.runId ||
      !sameInstant(input.timeRange?.start, request.timeStart) ||
      !sameInstant(input.timeRange?.end, request.timeEnd)) fail("invalid-pivot-draft");
  for (const key of ["tenantRef", "environmentRef", "eventRef", "correlationId"]) {
    if (input[key] !== request[key]) fail("pivot-scope-mismatch");
  }
  if (!record(input.returnContext) || input.returnContext.origin !== "event-search" ||
      ["tenantRef", "environmentRef", "eventRef", "correlationId"].some(
        key => input.returnContext[key] !== request[key])) fail("invalid-pivot-return");
  if (input.returnContext.sourceRef !== undefined && input.returnContext.sourceRef !== inspected.source.sourceRef) {
    fail("invalid-pivot-return");
  }
  if (input.sourceRef !== inspected.source.sourceRef ||
      input.dataSourceRef !== inspected.source.dataSourceRef) fail("invalid-pivot-source");
  const origins = pivotOrigins(inspected, request.field, request.value);
  if (origins.length !== 1 || origins[0] !== input.fieldOrigin) fail("ambiguous-pivot-provenance");
  return immutable({
    kind: "pivot-draft", targetCapability: input.targetCapability,
    field: input.field, value: input.value, fieldOrigin: input.fieldOrigin,
    tenantRef: input.tenantRef, environmentRef: input.environmentRef,
    eventRef: input.eventRef, jobId: input.jobId, runId: input.runId,
    correlationId: input.correlationId,
    sourceRef: input.sourceRef, dataSourceRef: input.dataSourceRef,
    timeRange: { start: input.timeRange.start, end: input.timeRange.end },
    returnContext: {
      tenantRef: input.returnContext.tenantRef,
      environmentRef: input.returnContext.environmentRef,
      sourceRef: input.returnContext.sourceRef ?? inspected.source.sourceRef,
      eventRef: input.returnContext.eventRef,
      correlationId: input.returnContext.correlationId,
      origin: "event-search",
    }, auditRequired: true,
  });
}

export function createEventInspectionJourney({ searchController, transport, onView = () => {} }) {
  if (typeof searchController?.getView !== "function" || typeof transport?.inspect !== "function" ||
      typeof onView !== "function") fail("invalid-journey");
  let sequence = 0;
  let abort;
  let view = immutable({ kind: "search" });
  let openedFrom;
  let retainedSearchStart;

  function publish(next, authorizedSearchStart) {
    // A cached Search result window is a view, never a durable grant. Preserve
    // the exact original Search Job and selected row for per-read invalidation.
    retainedSearchStart = next.kind === "search" &&
      (next.resultWindow || next.searchState) ? authorizedSearchStart : undefined;
    view = immutable(next);
    onView(view);
    return view;
  }

  // A repeated opaque job/run/correlation tuple is not by itself evidence
  // that the originally authorized Search scope or selected projection survived.
  // These browser checks are defense-in-depth; the server still owns all grants.
  function sameSources(left, right) {
    return Array.isArray(left) && Array.isArray(right) &&
      left.length === right.length && left.every((source, index) => source === right[index]);
  }

  function matchesSearchScope(scope, job) {
    return scope.from === job?.timeStart && scope.to === job?.timeEnd &&
      sameSources(scope.sources, job?.sources);
  }

  function validSearch(start) {
    const now = searchController.getView();
    // Reusing only the selected row is unsafe: other rows or paging metadata
    // may have been revoked while the Event and opaque Job IDs stayed the same.
    // Event Search publishes deeply frozen windows; identity proves this is
    // precisely the authorized original window, not a regenerated projection.
    return now.resultWindow === start.resultWindow &&
      now.job?.jobId === start.job.jobId && now.job?.runId === start.job.runId &&
      now.job?.correlationId === start.job.correlationId &&
      now.job?.tenantRef === start.job.tenantRef &&
      now.job?.environmentRef === start.job.environmentRef &&
      now.job?.timeStart === start.job.timeStart &&
      now.job?.timeEnd === start.job.timeEnd &&
      now.job?.queryVersion === start.job.queryVersion &&
      sameSources(now.job?.sources, start.job.sources) &&
      !["permission-denied", "loading", "error", "offline", "expired"].includes(now.shellState?.kind) &&
      now.resultWindow?.rows.some((row) => row.ref === start.row.ref &&
        row.source === start.row.source && row.eventTime === start.row.eventTime &&
        JSON.stringify(row.summary) === JSON.stringify(start.row.summary));
  }

  async function open(searchState, selection) {
    const scope = normalizeDeepLinkState(searchState);
    const snapshot = searchController.getView();
    let eventRef;
    let sourceHint;
    if (record(selection)) {
      eventRef = selection.eventRef ?? selection.ref;
      sourceHint = selection.source ?? selection.sourceHint;
    } else {
      eventRef = selection;
    }
    const rows = snapshot.resultWindow?.rows ?? [];
    let row;
    if (sourceHint !== undefined) {
      row = rows.find((item) => item.ref === eventRef && item.source === sourceHint);
    } else {
      const matches = rows.filter((item) => item.ref === eventRef);
      if (matches.length > 1) {
        fail("ambiguous-event-ref");
      }
      row = matches[0];
    }
    if (!row || !snapshot.job || !ref(eventRef) || !ref(snapshot.job.jobId) ||
        !ref(snapshot.job.runId) || !ref(snapshot.job.correlationId) ||
        snapshot.job.tenantRef !== scope.tenantId ||
        snapshot.job.environmentRef !== scope.environmentId ||
        !matchesSearchScope(scope, snapshot.job) ||
        ["permission-denied", "loading", "error", "offline", "expired"].includes(snapshot.shellState?.kind)) fail("not-authorized-result");
    abort?.abort();
    const generation = ++sequence;
    const control = new AbortController();
    abort = control;
    const request = immutable({
      tenantRef: scope.tenantId, environmentRef: scope.environmentId,
      eventRef, correlationId: snapshot.job.correlationId,
      jobId: snapshot.job.jobId, runId: snapshot.job.runId,
      sourceHint: row.source,
    });
    const start = { job: snapshot.job, row, resultWindow: snapshot.resultWindow };
    openedFrom = undefined;
    publish({ kind: "loading" });
    try {
      const response = await transport.inspect(request, { signal: control.signal });
      if (generation !== sequence || control.signal.aborted) return { kind: "superseded" };
      if (!validSearch(start)) return publish({ kind: "unavailable" });
      if (record(response) && response.kind === "permission-denied") return publish({ kind: "unavailable" });
      const inspected = normalizeInspection(response, request);
      openedFrom = { start, request, searchState: scope, resultWindow: snapshot.resultWindow };
      return publish({ kind: "inspected", inspection: inspected });
    } catch {
      if (generation !== sequence || control.signal.aborted) return { kind: "superseded" };
      openedFrom = undefined;
      return publish({ kind: "unavailable" });
    } finally {
      if (generation === sequence) abort = undefined;
    }
  }

  async function draftPivot(field, value) {
    const prior = view;
    const origin = openedFrom;
    if (prior.kind !== "inspected" || !origin ||
        typeof transport.draftPivot !== "function" ||
        !FIELD.test(field ?? "") || !text(value) ||
        pivotOrigins(prior.inspection, field, value).length !== 1 ||
        !validSearch(origin.start)) fail("pivot-not-available");
    const job = origin.start.job;
    if (!text(job.timeStart, 64) || !text(job.timeEnd, 64)) fail("pivot-invalid-time");
    abort?.abort();
    const generation = ++sequence;
    const control = new AbortController();
    abort = control;
    const request = immutable({
      ...origin.request, field, value, valuePresent: true,
      timeStart: job.timeStart, timeEnd: job.timeEnd,
    });
    publish({ ...prior, pivotStatus: "loading", pivotDraft: undefined });
    try {
      const response = await transport.draftPivot(request, { signal: control.signal });
      if (generation !== sequence || control.signal.aborted) return { kind: "superseded" };
      if (!validSearch(origin.start)) {
        openedFrom = undefined;
        return publish({ kind: "unavailable" });
      }
      const draft = normalizePivotDraft(response, request, prior.inspection);
      return publish({ kind: "inspected", inspection: prior.inspection, pivotDraft: draft });
    } catch (error) {
      if (generation !== sequence || control.signal.aborted) return { kind: "superseded" };
      if (!validSearch(origin.start)) {
        openedFrom = undefined;
        return publish({ kind: "unavailable" });
      }
      // INV-S07: NEVER blindly republish cached prior.inspection after a pivot denial/error!
      // Explicit auth revocation drops cached inspection immediately; ambiguous 404/transport/
      // refusal MUST perform a live server re-authorization via transport.inspect before any
      // inspected data may remain visible.
      if (error?.code === "revoked" || error?.code === "inspection-denied") {
        openedFrom = undefined;
        return publish({ kind: "unavailable" });
      }
      try {
        const reauth = await transport.inspect(origin.request, { signal: control.signal });
        if (generation !== sequence || control.signal.aborted) return { kind: "superseded" };
        if (!validSearch(origin.start) || (record(reauth) && reauth.kind === "permission-denied")) {
          openedFrom = undefined;
          return publish({ kind: "unavailable" });
        }
        const freshInspection = normalizeInspection(reauth, origin.request);
        return publish({ kind: "inspected", inspection: freshInspection, pivotStatus: "unavailable" });
      } catch {
        if (generation !== sequence || control.signal.aborted) return { kind: "superseded" };
        openedFrom = undefined;
        return publish({ kind: "unavailable" });
      }
    } finally {
      if (generation === sequence) abort = undefined;
    }
  }

  // Crossing Inspector -> Event Search is an explicit user action. A previously
  // authorized draft is not a permission token: obtain a fresh independently
  // host-authorized pivot projection immediately before handing it to Search.
  // The consumer receives structured draft data; it must never auto-execute
  // a Query or treat this view as a Shared Query Engine authorization.
  async function continuePivotInSearch() {
    const current = getView();
    const origin = openedFrom;
    if (current.kind !== "inspected" || !current.pivotDraft || !origin ||
        !validSearch(origin.start)) fail("pivot-not-available");
    const latest = await draftPivot(current.pivotDraft.field, current.pivotDraft.value);
    if (latest.kind !== "inspected" || !latest.pivotDraft) return latest;
    const stillCurrent = getView();
    if (stillCurrent !== latest || openedFrom !== origin || !validSearch(origin.start)) {
      return stillCurrent.kind === "unavailable" ? stillCurrent : { kind: "superseded" };
    }
    sequence += 1;
    abort?.abort();
    abort = undefined;
    return publish({ kind: "search", searchState: origin.searchState,
      resultWindow: origin.resultWindow, queryDraft: latest.pivotDraft }, origin.start);
  }

  // CAP-INV-004 §17 requires returning to the same Event after a pivot.
  // Never replay a cached Inspector projection: resolving the return calls the
  // Telemetry owner again via the existing independently authorized host.
  async function returnToInspectedEvent() {
    const current = getView();
    const origin = openedFrom;
    if (current.kind !== "search" || !current.queryDraft || !origin ||
        current.queryDraft.returnContext.eventRef !== origin.request.eventRef ||
        !validSearch(origin.start)) fail("event-return-not-available");
    // A missing/denied Event does not revoke an independently authorized
    // Search Job. Restore the original Search result window, but drop the
    // draft and all cached Inspector data. Never restore after Search revocation
    // or after another navigation supersedes this request.
    const generation = sequence + 1;
    const response = await open(origin.searchState, {
      eventRef: origin.request.eventRef,
      source: origin.request.sourceHint,
    });
    if (response.kind === "unavailable" && view === response &&
        sequence === generation && validSearch(origin.start)) {
      // HTTP 404 deliberately conceals which owner rejected the request:
      // SearchOwner, TelemetryOwner or the session. A stale browser Search
      // snapshot cannot independently prove Search access still exists.
      // Preserve only the caller's own query/scope, never protected rows.
      return publish({ kind: "search", searchState: origin.searchState,
        returnError: "event-unavailable" }, origin.start);
    }
    return response;
  }

  function back() {
    sequence += 1;
    abort?.abort();
    abort = undefined;
    const previous = openedFrom;
    openedFrom = undefined;
    if (!previous || !validSearch(previous.start)) return publish({ kind: "unavailable" });
    return publish({ kind: "search", searchState: previous.searchState,
      resultWindow: previous.resultWindow }, previous.start);
  }

  function close() {
    sequence += 1;
    abort?.abort();
    abort = undefined;
    openedFrom = undefined;
    return publish({ kind: "search" });
  }

  // A previously displayed inspector must not be re-exported after its
  // selected Search Job/run is revoked or replaced. Re-check on every read,
  // even when no pivot/open transport is currently pending. A renderer must
  // read the current journey view rather than retain a prior projection.
  function getView() {
    // A Search view may retain only the caller-supplied context after an
    // ambiguous owner denial. Invalidate even this shell on a changed job.
    if (view.kind === "search" && (view.resultWindow || view.searchState) &&
        (!retainedSearchStart || !validSearch(retainedSearchStart))) {
      sequence += 1;
      abort?.abort();
      abort = undefined;
      openedFrom = undefined;
      return publish({ kind: "unavailable" });
    }
    if ((view.kind === "inspected" || (view.kind === "search" && view.queryDraft)) &&
        (!openedFrom || !validSearch(openedFrom.start))) {
      sequence += 1;
      abort?.abort();
      abort = undefined;
      openedFrom = undefined;
      return publish({ kind: "unavailable" });
    }
    return view;
  }

  return Object.freeze({ open, draftPivot, continuePivotInSearch,
    returnToInspectedEvent, back, close, getView });
}

// Render with native DOM text-only sinks. This is a view of server-authorized
// content, never an authorization mechanism or a parser/decoding engine.
export function renderEventInspection(document, mount, current,
  { onDraftPivot, onContinuePivotInSearch, onReturnToInspectedEvent, onClose } = {}) {
  if (typeof document?.createElement !== "function" ||
      typeof mount?.replaceChildren !== "function") fail("invalid-dom");
  const make = (tag, value = "", attrs = {}) => {
    const el = document.createElement(tag);
    for (const [k, v] of Object.entries(attrs)) {
      if (typeof el.setAttribute === "function") el.setAttribute(k, String(v));
    }
    el.textContent = value;
    return el;
  };
  const section = make("section", "", {
    role: "region",
    "aria-label": "Event inspection",
    ...(current.kind === "loading" ? { "aria-busy": "true" } : {}),
  });
  const heading = make("h2", current.kind === "inspected" ? "Event inspection" :
    current.kind === "search" ? "Event Search" :
    current.kind === "loading" ? "Loading event inspection" : "Event inspection unavailable", {
    id: "event-inspection-heading",
    tabindex: "-1",
  });
  section.append(heading);
  const statusRole = current.kind === "unavailable" ? "alert" : "status";
  const statusLive = statusRole === "alert" ? "assertive" : "polite";
  if (current.kind === "loading" || current.kind === "unavailable") {
    section.append(make("p", current.kind === "loading"
      ? "Loading authorized event inspection projection."
      : "Event inspection unavailable under current authorization or source state.", {
      role: statusRole,
      "aria-live": statusLive,
    }));
  }
  if (typeof onClose === "function") {
    const closeBtn = make("button", "Close inspection", { type: "button", "aria-label": "Close event inspection" });
    closeBtn.type = "button";
    closeBtn.addEventListener("click", () => onClose());
    section.append(closeBtn);
    if (typeof section.addEventListener === "function") {
      section.addEventListener("keydown", (event) => {
        if (event?.key === "Escape") {
          event.preventDefault?.();
          onClose();
        }
      });
    }
  }
  if (current.kind === "inspected") {
    const p = current.inspection;
    section.append(make("p", `Event: ${p.eventRef} | State: ${p.state}`, {
      role: "status",
      "aria-live": "polite",
    }));
    if (p.enrichments.some((e) => e.stale === true)) {
      section.append(make("p",
        "Stale enrichment data — freshness expired; do not treat as current source truth.",
        { role: "status", "aria-live": "polite" }));
    }
    section.append(make("p", `Source: ${p.source.sourceRef} | Parser: ${p.parser.parserRef} ${p.parser.version}`));
    for (const [label, source] of [["Source fields", p.sourceFields],
      ["Normalized fields", p.normalizedFields],
      ["Raw-derived fields", p.rawDerivedSensitive]]) {
      const group = make("section");
      group.append(make("h3", label));
      for (const [field, value] of Object.entries(source)) {
        group.append(make("p", `${field}: ${value}`));
      }
      section.append(group);
    }
    const missing = make("section");
    missing.append(make("h3", "Missing fields"));
    for (const name of p.missingFields) missing.append(make("p", name));
    section.append(missing);
    for (const enrichment of p.enrichments) {
      const group = make("section");
      group.append(make("h3", `Enrichment: ${enrichment.producer}@${enrichment.version} (${enrichment.freshness})`));
      for (const [field, value] of Object.entries(enrichment.values)) {
        group.append(make("p", `${field}: ${value}`));
      }
      section.append(group);
    }
    if (typeof onDraftPivot === "function") {
      const pivot = make("section");
      pivot.append(make("h3", "Prepare an authorized, unexecuted Search pivot draft"));
      const choices = [
        ...Object.entries(p.sourceFields),
        ...Object.entries(p.normalizedFields),
        ...Object.entries(p.rawDerivedSensitive),
        ...p.enrichments.flatMap(e => Object.entries(e.values)),
      ];
      for (const [field, value] of choices) {
        if (pivotOrigins(p, field, value).length !== 1) continue;
        const button = make("button", `Prepare pivot: ${field} = ${value}`);
        button.type = "button";
        button.addEventListener("click", () => onDraftPivot(field, value));
        pivot.append(button);
      }
      section.append(pivot);
    }
    if (current.pivotDraft) {
      section.append(make("p", `Read-only draft, not executed: ${current.pivotDraft.field} = ${current.pivotDraft.value} | origin ${current.pivotDraft.fieldOrigin}`));
      if (typeof onContinuePivotInSearch === "function") {
        const action = make("button", "Continue with draft in Event Search");
        action.type = "button";
        action.addEventListener("click", () => onContinuePivotInSearch());
        section.append(action);
      }
    } else if (current.pivotStatus === "unavailable") {
      section.append(make("p", "Pivot draft unavailable; no search was executed"));
    }
    for (const [label, item] of [["Raw", p.raw], ["Rendered", p.rendered]]) {
      section.append(make("h3", label));
      section.append(make("pre", item.access === "allowed" ? item.text : `${label} unavailable`));
    }
  } else if (current.kind === "search" && current.queryDraft) {
    const draft = current.queryDraft;
    section.append(make("p", "Event Search — unexecuted Query draft; no Search Job created"));
    section.append(make("p", `Field: ${draft.field} = ${draft.value} | origin: ${draft.fieldOrigin}`));
    section.append(make("p", `Scope: ${draft.tenantRef} / ${draft.environmentRef} | period: ${draft.timeRange.start} — ${draft.timeRange.end}`));
    section.append(make("p", `Return Event: ${draft.returnContext.eventRef} | job/run: ${draft.jobId} / ${draft.runId}`));
    if (typeof onReturnToInspectedEvent === "function") {
      const action = make("button", "Return to inspected Event");
      action.type = "button";
      action.addEventListener("click", () => onReturnToInspectedEvent());
      section.append(action);
    }
  } else if (current.kind === "search" && current.returnError === "event-unavailable") {
    section.append(make("p", "Event inspection unavailable; Search results hidden pending fresh authorization"));
  }
  mount.replaceChildren(section);
}
