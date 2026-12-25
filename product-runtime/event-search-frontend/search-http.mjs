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

function mapJobAndResultsToOutcome(jobData, resultsData) {
  if (!jobData || typeof jobData !== "object") {
    throw new SearchHTTPTransportError("response-mismatch", 502);
  }
  if (resultsData !== null && resultsData !== undefined) {
    if (resultsData.jobId !== jobData.jobId || resultsData.runId !== jobData.runId) {
      throw new SearchHTTPTransportError("response-mismatch", 502);
    }
  }
  const expired = jobData.expired === true || jobData.functionalState === "expired" ||
    resultsData?.expired === true || resultsData?.functionalState === "expired";
  const rows = expired ? [] : (resultsData?.rows ?? []);
  for (const row of rows) {
    if (row.tenantRef !== jobData.tenantRef || row.environmentRef !== jobData.environmentRef) {
      throw new SearchHTTPTransportError("response-mismatch", 502);
    }
  }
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
  const totalMatches = typeof resultsData?.totalMatches === "number"
    ? resultsData.totalMatches
    : (typeof jobData.totalMatches === "number" ? jobData.totalMatches : rows.length);
  const offset = typeof resultsData?.offset === "number" ? resultsData.offset : 0;
  const limit = typeof resultsData?.limit === "number" ? resultsData.limit : rows.length;
  const hasMore = !expired && resultsData !== null && resultsData !== undefined && (
    resultsData.hasMore === true || rows.length < totalMatches
  );
  const unhydratedCount = hasMore && totalMatches > rows.length ? (totalMatches - rows.length) : 0;
  const baseMissing = typeof resultsData?.missingResultCount === "number" ? resultsData.missingResultCount : 0;
  const missingResultCount = baseMissing + unhydratedCount;
  const incomplete = !expired && (
    resultsData?.incomplete === true ||
    resultsData?.functionalState === "partial" ||
    hasMore ||
    missingResultCount > 0 ||
    readFailures.length > 0
  );
  const effectiveFunctionalState = incomplete && (resultsData?.functionalState ?? jobData.functionalState) === "completed"
    ? "partial"
    : (resultsData?.functionalState ?? jobData.functionalState);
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
    ...(resultsData ? { totalMatches, offset, limit, hasMore } : {}),
    tenantRef: jobData.tenantRef,
    environmentRef: jobData.environmentRef,
    timeStart: jobData.timeStart,
    timeEnd: jobData.timeEnd,
    sources: Array.isArray(jobData.sources) ? [...jobData.sources] : jobData.sources,
    correlationId: jobData.correlationId,
    queryVersion: jobData.queryVersion,
    ...(jobData.parentRunId ? { parentRunId: jobData.parentRunId } : {}),
    resultRefs,
    failedSources,
    projections,
  };
  if (!expired && (state === "partial" || incomplete || (state === "completed" && hasStale))) {
    out.freshness = freshness.length > 0
      ? freshness
      : (Array.isArray(out.sources) ? out.sources.map((s) => ({ source: s, status: "unknown-freshness" })) : []);
    out.consequence = (state === "partial" || incomplete)
      ? (hasMore
        ? `Showing ${rows.length} of ${totalMatches} matched results; additional server pages remain unhydrated.`
        : "One or more telemetry sources failed or returned incomplete data.")
      : "One or more telemetry sources returned stale data.";
    if (hasStale) {
      out.stale = true;
      const staleTimestamps = rawFreshness
        .filter((fr) => (fr.stale === true || fr.status === "stale") && typeof fr.checkedAt === "string" && Number.isFinite(Date.parse(fr.checkedAt)))
        .map((fr) => new Date(Date.parse(fr.checkedAt)).toISOString())
        .sort();
      if (staleTimestamps.length > 0) {
        out.staleSince = staleTimestamps[0];
      }
    }
  }
  return out;
}

export function createSearchHTTPTransport({
  fetchImpl = globalThis.fetch,
  asyncExecute = false,
  pageSize = 100,
  maxHydratedPages = 20,
} = {}) {
  if (typeof fetchImpl !== "function") throw new TypeError("fetch unavailable");
  const safePageSize = Number.isInteger(pageSize) && pageSize >= 1 && pageSize <= 500 ? pageSize : 100;
  const safeMaxPages = Number.isInteger(maxHydratedPages) && maxHydratedPages >= 1 && maxHydratedPages <= 50 ? maxHydratedPages : 20;
  // A01 P2-1: Store ONLY minimal non-sensitive (tenantRef, environmentRef) fallback scope
  // (NEVER resultRefs, projections, or queries), and purge fail-closed on auth/404/410/5xx/mismatch.
  const jobScopeById = new Map();

  function handleTransportErr(err, jobId) {
    if (err?.code === "revoked" || err?.status === 401 || err?.status === 403 || jobId === undefined) {
      jobScopeById.clear();
    } else {
      jobScopeById.delete(jobId);
    }
    throw err;
  }

  async function postChecked(route, body, signal, allowStatuses = [200], jobId = undefined) {
    try {
      return await postBoundedJSON(fetchImpl, route, body, signal, allowStatuses);
    } catch (err) {
      handleTransportErr(err, jobId);
    }
  }

  async function hydrateResults(jobData, signal) {
    if (jobData.state !== "completed" && jobData.state !== "partial") {
      return mapJobAndResultsToOutcome(jobData, null);
    }
    if (jobData.expired || jobData.functionalState === "expired") {
      jobScopeById.delete(jobData.jobId);
      return mapJobAndResultsToOutcome(jobData, {
        jobId: jobData.jobId,
        runId: jobData.runId,
        expired: true,
        functionalState: "expired",
      });
    }
    // Codex P2: Hydrate all server pages up to safeMaxPages and preserve exact pagination metadata
    // (totalMatches, offset, limit, hasMore) so multi-page searches never silently truncate at page 1.
    let merged = null;
    const allRows = [];
    const seenRowKeys = new Set();
    const allReadFailures = [];
    const seenFailureKeys = new Set();
    let offset = 0;
    for (let pageIndex = 0; pageIndex < safeMaxPages; pageIndex += 1) {
      const res = await postChecked(
        SEARCH_RESULTS_ROUTE,
        {
          tenantRef: jobData.tenantRef,
          environmentRef: jobData.environmentRef,
          jobId: jobData.jobId,
          ...(jobData.runId ? { runId: jobData.runId } : {}),
          offset,
          limit: safePageSize,
        },
        signal,
        [200, 206, 410],
        jobData.jobId,
      );
      const pageData = res.data;
      if (pageData?.jobId !== jobData.jobId || pageData?.runId !== jobData.runId) {
        jobScopeById.delete(jobData.jobId);
        throw new SearchHTTPTransportError("response-mismatch", 502);
      }
      if (pageData?.expired === true || pageData?.functionalState === "expired" || res.status === 410) {
        jobScopeById.delete(jobData.jobId);
        return mapJobAndResultsToOutcome(jobData, {
          ...pageData,
          jobId: jobData.jobId,
          runId: jobData.runId,
          expired: true,
          functionalState: "expired",
        });
      }
      const pageRows = Array.isArray(pageData?.rows) ? pageData.rows : [];
      for (const row of pageRows) {
        if (row.tenantRef !== jobData.tenantRef || row.environmentRef !== jobData.environmentRef) {
          jobScopeById.delete(jobData.jobId);
          throw new SearchHTTPTransportError("response-mismatch", 502);
        }
        const key = `${row.source}\u0000${row.eventRef}`;
        if (!seenRowKeys.has(key)) {
          seenRowKeys.add(key);
          allRows.push(row);
        }
      }
      for (const rf of (pageData?.readFailures ?? [])) {
        const fk = `${rf.source}\u0000${rf.eventRef ?? ""}\u0000${rf.kind}\u0000${rf.code}`;
        if (!seenFailureKeys.has(fk)) {
          seenFailureKeys.add(fk);
          allReadFailures.push(rf);
        }
      }
      if (merged === null) {
        merged = {
          ...pageData,
          rows: allRows,
          readFailures: allReadFailures,
          offset: 0,
          limit: typeof pageData?.limit === "number" ? pageData.limit : safePageSize,
        };
      } else {
        merged.incomplete = merged.incomplete === true || pageData?.incomplete === true;
        if (pageData?.functionalState === "partial") {
          merged.functionalState = "partial";
        }
        if (typeof pageData?.missingResultCount === "number" && pageData.missingResultCount > (merged.missingResultCount ?? 0)) {
          merged.missingResultCount = pageData.missingResultCount;
        }
        if (typeof pageData?.totalMatches === "number" && pageData.totalMatches > (merged.totalMatches ?? 0)) {
          merged.totalMatches = pageData.totalMatches;
        }
      }
      const serverTotal = typeof merged.totalMatches === "number" ? merged.totalMatches : allRows.length;
      if (pageRows.length === 0 || allRows.length >= serverTotal) {
        break;
      }
      offset = allRows.length;
    }
    const finalTotal = typeof merged?.totalMatches === "number" ? merged.totalMatches : allRows.length;
    merged.hasMore = allRows.length < finalTotal;
    return mapJobAndResultsToOutcome(jobData, merged);
  }

  return Object.freeze({
    async execute(request, { signal } = {}) {
      const { data: jobData } = await postChecked(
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
      if (
        jobData?.tenantRef !== request.tenantRef ||
        jobData?.environmentRef !== request.environmentRef ||
        typeof jobData?.jobId !== "string" || jobData.jobId === "" ||
        typeof jobData?.runId !== "string" || jobData.runId === ""
      ) {
        jobScopeById.clear();
        throw new SearchHTTPTransportError("response-mismatch", 502);
      }
      jobScopeById.set(jobData.jobId, { tenantRef: jobData.tenantRef, environmentRef: jobData.environmentRef });
      return hydrateResults(jobData, signal);
    },
    async status(params, { signal } = {}) {
      const { data: jobData } = await postChecked(
        SEARCH_STATUS_ROUTE,
        {
          tenantRef: params.tenantRef,
          environmentRef: params.environmentRef,
          jobId: params.jobId,
          ...(params.runId ? { runId: params.runId } : {}),
        },
        signal,
        [200],
        params.jobId,
      );
      if (jobData?.jobId !== params.jobId || (params.runId && jobData?.runId !== params.runId) ||
          jobData?.tenantRef !== params.tenantRef || jobData?.environmentRef !== params.environmentRef) {
        jobScopeById.delete(params.jobId);
        throw new SearchHTTPTransportError("response-mismatch", 502);
      }
      jobScopeById.set(jobData.jobId, { tenantRef: jobData.tenantRef, environmentRef: jobData.environmentRef });
      return hydrateResults(jobData, signal);
    },
    async cancel(params, { signal } = {}) {
      const { data: jobData } = await postChecked(
        SEARCH_CANCEL_ROUTE,
        {
          tenantRef: params.tenantRef,
          environmentRef: params.environmentRef,
          jobId: params.jobId,
          ...(params.runId ? { runId: params.runId } : {}),
        },
        signal,
        [200],
        params.jobId,
      );
      if (jobData?.jobId !== params.jobId || (params.runId && jobData?.runId !== params.runId) ||
          jobData?.tenantRef !== params.tenantRef || jobData?.environmentRef !== params.environmentRef) {
        jobScopeById.delete(params.jobId);
        throw new SearchHTTPTransportError("response-mismatch", 502);
      }
      jobScopeById.delete(params.jobId);
      return mapJobAndResultsToOutcome(jobData, null);
    },
    async retry(params, { signal } = {}) {
      const cached = jobScopeById.get(params.jobId);
      const tenantRef = params.tenantRef ?? cached?.tenantRef;
      const environmentRef = params.environmentRef ?? cached?.environmentRef;
      const { data: jobData } = await postChecked(
        SEARCH_RETRY_ROUTE,
        {
          tenantRef,
          environmentRef,
          jobId: params.jobId,
          ...(params.runId ? { runId: params.runId } : {}),
          async: asyncExecute,
        },
        signal,
        [200],
        params.jobId,
      );
      if (jobData?.jobId === params.jobId || (params.runId && (jobData?.runId === params.runId || jobData?.parentRunId !== params.runId)) ||
          jobData?.tenantRef !== tenantRef || jobData?.environmentRef !== environmentRef ||
          typeof jobData?.jobId !== "string" || jobData.jobId === "" ||
          typeof jobData?.runId !== "string" || jobData.runId === "") {
        jobScopeById.delete(params.jobId);
        throw new SearchHTTPTransportError("response-mismatch", 502);
      }
      jobScopeById.set(jobData.jobId, { tenantRef: jobData.tenantRef, environmentRef: jobData.environmentRef });
      return hydrateResults(jobData, signal);
    },
    async results(params, { signal } = {}) {
      const { data: jobData } = await postChecked(
        SEARCH_STATUS_ROUTE,
        {
          tenantRef: params.tenantRef,
          environmentRef: params.environmentRef,
          jobId: params.jobId,
          ...(params.runId ? { runId: params.runId } : {}),
        },
        signal,
        [200],
        params.jobId,
      );
      if (jobData?.jobId !== params.jobId || (params.runId && jobData?.runId !== params.runId) ||
          jobData?.tenantRef !== params.tenantRef || jobData?.environmentRef !== params.environmentRef) {
        jobScopeById.delete(params.jobId);
        throw new SearchHTTPTransportError("response-mismatch", 502);
      }
      const res = await postChecked(
        SEARCH_RESULTS_ROUTE,
        {
          tenantRef: params.tenantRef,
          environmentRef: params.environmentRef,
          jobId: params.jobId,
          ...(params.runId ? { runId: params.runId } : {}),
          ...(params.offset !== undefined ? { offset: params.offset } : {}),
          ...(params.limit !== undefined ? { limit: params.limit } : {}),
          ...(params.aggregateByField !== undefined ? { aggregateByField: params.aggregateByField } : {}),
          ...(params.rawAccessAllowed !== undefined ? { rawAccessAllowed: params.rawAccessAllowed } : {}),
          ...(params.renderedAccessAllowed !== undefined ? { renderedAccessAllowed: params.renderedAccessAllowed } : {}),
        },
        signal,
        [200, 206, 410],
        params.jobId,
      );
      const pageData = res.data;
      if (pageData?.jobId !== jobData.jobId || pageData?.runId !== jobData.runId) {
        jobScopeById.delete(params.jobId);
        throw new SearchHTTPTransportError("response-mismatch", 502);
      }
      if (res.status === 410 || pageData?.expired === true || pageData?.functionalState === "expired") {
        jobScopeById.delete(params.jobId);
        return mapJobAndResultsToOutcome(jobData, {
          ...pageData,
          jobId: jobData.jobId,
          runId: jobData.runId,
          expired: true,
          functionalState: "expired",
        });
      }
      return mapJobAndResultsToOutcome(jobData, pageData);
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
