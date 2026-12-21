// First-party same-origin HTTP transports for Event Search lifecycle (INV-S09)
// and Event Inspection Class-0/Class-2 actions (INV-S12). Fixed server routes only.
const SEARCH_EXECUTE_ROUTE = "/investigate/event-search/execute";
const SEARCH_STATUS_ROUTE = "/investigate/event-search/status";
const SEARCH_CANCEL_ROUTE = "/investigate/event-search/cancel";
const SEARCH_RETRY_ROUTE = "/investigate/event-search/retry";
const SEARCH_RESULTS_ROUTE = "/investigate/event-search/results";

const ACTION_FIELD_COPY_ROUTE = "/investigate/event-inspection/field-copy";
const ACTION_CASE_LINK_ROUTE = "/investigate/event-inspection/case-link";
const ACTION_ARTIFACT_PROPOSAL_ROUTE = "/investigate/event-inspection/artifact-proposal";
const ACTION_EVIDENCE_CANDIDATE_ROUTE = "/investigate/event-inspection/evidence-candidate";

const MAX_RESPONSE_BYTES = 2 * 1024 * 1024;

export class SearchHTTPTransportError extends Error {
  constructor(code, status = 0) {
    super("search-transport-unavailable");
    this.name = "SearchHTTPTransportError";
    this.code = code;
    this.status = status;
  }
}

async function postBoundedJSON(fetchImpl, route, body, signal, allowStatuses = [200]) {
  let response;
  try {
    response = await fetchImpl(route, {
      method: "POST",
      headers: { "Content-Type": "application/json", "Accept": "application/json" },
      credentials: "same-origin",
      redirect: "error",
      cache: "no-store",
      body: JSON.stringify(body),
      signal,
    });
  } catch (err) {
    if (err instanceof Error && err.name === "AbortError") {
      throw new SearchHTTPTransportError("aborted", 0);
    }
    throw new SearchHTTPTransportError("transport", 0);
  }
  const status = typeof response?.status === "number" ? response.status : 0;
  if (!allowStatuses.includes(status) || response.redirected === true ||
      response.type === "opaque" || response.type === "opaqueredirect" ||
      response.headers?.get("content-type")?.split(";", 1)[0].trim().toLowerCase() !== "application/json") {
    if (status === 401 || status === 403) {
      throw new SearchHTTPTransportError("revoked", status);
    }
    if (status === 404) {
      throw new SearchHTTPTransportError("not-found-or-denied", status);
    }
    if (status === 409) {
      throw new SearchHTTPTransportError("conflict", status);
    }
    if (status === 410) {
      throw new SearchHTTPTransportError("expired", status);
    }
    throw new SearchHTTPTransportError("transport", status);
  }
  const declaredLength = response.headers.get("content-length");
  if (declaredLength !== null && (!/^\d+$/.test(declaredLength) || Number(declaredLength) > MAX_RESPONSE_BYTES)) {
    throw new SearchHTTPTransportError("transport", status);
  }
  if (typeof response.body?.getReader !== "function") {
    throw new SearchHTTPTransportError("transport", status);
  }
  const reader = response.body.getReader();
  const chunks = [];
  let received = 0;
  try {
    while (true) {
      const { done, value } = await reader.read();
      if (done) break;
      if (!(value instanceof Uint8Array) || received + value.length > MAX_RESPONSE_BYTES) {
        await reader.cancel();
        throw new SearchHTTPTransportError("transport", status);
      }
      chunks.push(value);
      received += value.length;
    }
  } finally {
    reader.releaseLock();
  }
  const bytes = new Uint8Array(received);
  let offset = 0;
  for (const chunk of chunks) {
    bytes.set(chunk, offset);
    offset += chunk.length;
  }
  try {
    return { status, data: JSON.parse(new TextDecoder("utf-8", { fatal: true }).decode(bytes)) };
  } catch {
    throw new SearchHTTPTransportError("transport", status);
  }
}

const SAFE_SUMMARY_KEY = /^[A-Za-z0-9_.:-]{1,128}$/u;
const BLOCKED_SUMMARY_KEYS = new Set(["__proto__", "prototype", "constructor"]);

function sanitizeSummaryFields(rawFields) {
  if (!rawFields || typeof rawFields !== "object" || Array.isArray(rawFields)) {
    return {};
  }
  const out = {};
  let count = 0;
  for (const key of Object.keys(rawFields).sort()) {
    if (count >= 24) break;
    const normKey = key.trim();
    if (!SAFE_SUMMARY_KEY.test(normKey) || BLOCKED_SUMMARY_KEYS.has(normKey) || Object.hasOwn(out, normKey)) {
      continue;
    }
    const rawVal = rawFields[key];
    if (typeof rawVal !== "string") continue;
    const cleaned = rawVal.replace(/[\r\n\t]+/g, " ").replace(/[\u0000-\u001f\u007f-\u009f]/g, "").trim();
    if (!cleaned) continue;
    out[normKey] = cleaned.length > 256 ? cleaned.slice(0, 256) : cleaned;
    count += 1;
  }
  return out;
}

function mapJobAndResultsToOutcome(jobData, resultsData, request) {
  const expired = jobData.expired === true || jobData.functionalState === "expired" ||
    resultsData?.expired === true || resultsData?.functionalState === "expired";
  const rows = expired ? [] : (resultsData?.rows ?? []);
  const projections = rows.map((row) => ({
    ref: row.eventRef,
    source: row.source,
    tenantRef: row.tenantRef,
    environmentRef: row.environmentRef,
    eventTime: row.occurredAt,
    ...(row.ingestedAt ? { ingestedTime: row.ingestedAt } : {}),
    summary: sanitizeSummaryFields(row.fields),
  }));
  const resultRefs = expired
    ? []
    : (resultsData ? rows.map((r) => ({ source: r.source, ref: r.eventRef })) : (jobData.resultRefs ?? []));
  const failedSources = (resultsData?.failedSources ?? jobData.failedSources ?? []).map((f) => ({
    source: f.source,
    code: f.code,
  }));
  const readFailures = (resultsData?.readFailures ?? []).map((rf) => ({
    source: rf.source,
    ...(rf.eventRef ? { eventRef: rf.eventRef } : {}),
    kind: rf.kind,
    code: rf.code,
  }));
  const missingResultCount = typeof resultsData?.missingResultCount === "number" ? resultsData.missingResultCount : 0;
  const incomplete = !expired && (
    resultsData?.incomplete === true ||
    resultsData?.functionalState === "partial" ||
    missingResultCount > 0 ||
    readFailures.length > 0
  );
  const effectiveFunctionalState = resultsData?.functionalState ?? jobData.functionalState;
  const rawFreshness = resultsData?.sourceFreshness ?? jobData.sourceFreshness ?? [];
  const hasStale = rawFreshness.some((fr) => fr.stale === true || fr.status === "stale");
  const freshness = rawFreshness.map((fr) => ({
    source: fr.source,
    ...(fr.checkedAt ? { observedAt: fr.checkedAt } : {}),
    ...(fr.status ? { status: fr.status } : {}),
  }));
  const state = jobData.state;
  const out = {
    kind: "job",
    jobId: jobData.jobId,
    runId: jobData.runId,
    state,
    ...(effectiveFunctionalState ? { functionalState: effectiveFunctionalState } : {}),
    ...(expired ? { expired: true } : {}),
    ...(incomplete ? { incomplete: true, missingResultCount, readFailures } : {}),
    tenantRef: jobData.tenantRef ?? request.tenantRef,
    environmentRef: jobData.environmentRef ?? request.environmentRef,
    timeStart: jobData.timeStart ?? request.timeStart,
    timeEnd: jobData.timeEnd ?? request.timeEnd,
    sources: jobData.sources ?? [...request.sources],
    correlationId: jobData.correlationId ?? request.correlationId,
    queryVersion: jobData.queryVersion ?? request.queryVersion,
    ...(jobData.parentRunId ? { parentRunId: jobData.parentRunId } : {}),
    resultRefs,
    failedSources,
    projections,
  };
  if (!expired && (state === "partial" || incomplete || (state === "completed" && hasStale))) {
    out.freshness = freshness.length > 0
      ? freshness
      : (out.sources.map((s) => ({ source: s, status: "unknown-freshness" })));
    out.consequence = (state === "partial" || incomplete)
      ? "One or more telemetry sources failed or returned incomplete data."
      : "One or more telemetry sources returned stale data.";
    if (hasStale) {
      out.stale = true;
    }
  }
  return out;
}

export function createSearchHTTPTransport({ fetchImpl = globalThis.fetch, asyncExecute = false } = {}) {
  if (typeof fetchImpl !== "function") throw new TypeError("fetch unavailable");
  const jobMetaById = new Map();

  async function hydrateResults(jobData, request, signal) {
    if (jobData.state !== "completed" && jobData.state !== "partial") {
      return mapJobAndResultsToOutcome(jobData, null, request);
    }
    if (jobData.expired || jobData.functionalState === "expired") {
      return mapJobAndResultsToOutcome(jobData, { expired: true, functionalState: "expired" }, request);
    }
    const res = await postBoundedJSON(
      fetchImpl,
      SEARCH_RESULTS_ROUTE,
      {
        tenantRef: jobData.tenantRef,
        environmentRef: jobData.environmentRef,
        jobId: jobData.jobId,
      },
      signal,
      [200, 206, 410],
    );
    return mapJobAndResultsToOutcome(jobData, res.data, request);
  }

  return Object.freeze({
    async execute(request, { signal } = {}) {
      const { data: jobData } = await postBoundedJSON(
        fetchImpl,
        SEARCH_EXECUTE_ROUTE,
        {
          tenantRef: request.tenantRef,
          environmentRef: request.environmentRef,
          timeStart: request.timeStart,
          timeEnd: request.timeEnd,
          sources: [...request.sources],
          queryText: request.query,
          queryVersion: request.queryVersion,
          correlationId: request.correlationId,
          async: asyncExecute,
        },
        signal,
      );
      jobMetaById.set(jobData.jobId, { jobData, request });
      return hydrateResults(jobData, request, signal);
    },
    async status(params, { signal } = {}) {
      const { data: jobData } = await postBoundedJSON(
        fetchImpl,
        SEARCH_STATUS_ROUTE,
        {
          tenantRef: params.tenantRef,
          environmentRef: params.environmentRef,
          jobId: params.jobId,
        },
        signal,
      );
      const cached = jobMetaById.get(params.jobId);
      const req = cached?.request ?? params;
      jobMetaById.set(jobData.jobId, { jobData, request: req });
      return hydrateResults(jobData, req, signal);
    },
    async cancel(params, { signal } = {}) {
      const { data: jobData } = await postBoundedJSON(
        fetchImpl,
        SEARCH_CANCEL_ROUTE,
        {
          tenantRef: params.tenantRef,
          environmentRef: params.environmentRef,
          jobId: params.jobId,
        },
        signal,
      );
      const cached = jobMetaById.get(params.jobId);
      const req = cached?.request ?? params;
      jobMetaById.set(jobData.jobId, { jobData, request: req });
      return mapJobAndResultsToOutcome(jobData, null, req);
    },
    async retry(params, { signal } = {}) {
      const cached = jobMetaById.get(params.jobId);
      const tenantRef = params.tenantRef ?? cached?.jobData?.tenantRef;
      const environmentRef = params.environmentRef ?? cached?.jobData?.environmentRef;
      const { data: jobData } = await postBoundedJSON(
        fetchImpl,
        SEARCH_RETRY_ROUTE,
        {
          tenantRef,
          environmentRef,
          jobId: params.jobId,
          async: asyncExecute,
        },
        signal,
      );
      const req = cached?.request ?? params;
      jobMetaById.set(jobData.jobId, { jobData, request: req });
      return hydrateResults(jobData, req, signal);
    },
    async results(params, { signal } = {}) {
      const cached = jobMetaById.get(params.jobId);
      const req = cached?.request ?? params;
      const { data: jobData } = await postBoundedJSON(
        fetchImpl,
        SEARCH_STATUS_ROUTE,
        {
          tenantRef: params.tenantRef,
          environmentRef: params.environmentRef,
          jobId: params.jobId,
        },
        signal,
      );
      const res = await postBoundedJSON(
        fetchImpl,
        SEARCH_RESULTS_ROUTE,
        {
          tenantRef: params.tenantRef,
          environmentRef: params.environmentRef,
          jobId: params.jobId,
          ...(params.offset !== undefined ? { offset: params.offset } : {}),
          ...(params.limit !== undefined ? { limit: params.limit } : {}),
          ...(params.aggregateByField !== undefined ? { aggregateByField: params.aggregateByField } : {}),
          ...(params.rawAccessAllowed !== undefined ? { rawAccessAllowed: params.rawAccessAllowed } : {}),
          ...(params.renderedAccessAllowed !== undefined ? { renderedAccessAllowed: params.renderedAccessAllowed } : {}),
        },
        signal,
        [200, 206, 410],
      );
      return mapJobAndResultsToOutcome(jobData, res.data, req);
    },
  });
}

export function createInspectionActionsHTTPTransport({ fetchImpl = globalThis.fetch } = {}) {
  if (typeof fetchImpl !== "function") throw new TypeError("fetch unavailable");
  return Object.freeze({
    fieldCopy: async (request, { signal } = {}) =>
      (await postBoundedJSON(fetchImpl, ACTION_FIELD_COPY_ROUTE, request, signal)).data,
    caseLink: async (request, { signal } = {}) =>
      (await postBoundedJSON(fetchImpl, ACTION_CASE_LINK_ROUTE, request, signal)).data,
    artifactProposal: async (request, { signal } = {}) =>
      (await postBoundedJSON(fetchImpl, ACTION_ARTIFACT_PROPOSAL_ROUTE, request, signal)).data,
    evidenceCandidate: async (request, { signal } = {}) =>
      (await postBoundedJSON(fetchImpl, ACTION_EVIDENCE_CANDIDATE_ROUTE, request, signal)).data,
  });
}
