import { createResultWindow, normalizeResultCollection } from "./results.mjs";
import { normalizeShellState } from "./shell.mjs";
import { normalizeDeepLinkState } from "./state.mjs";

const JOB_STATES = new Set(["queued", "running", "completed", "partial", "failed", "cancelled"]);
const TERMINAL_STATES = new Set(["completed", "partial", "failed", "cancelled"]);
const OPAQUE_REF = /^[A-Za-z0-9_.:/-]{1,256}$/u;
const MAX_FAILURES = 256;
const MAX_RESULTS = 10000;

export class IntegrationValidationError extends Error {
  constructor(code, message) {
    super(message);
    this.name = "IntegrationValidationError";
    this.code = code;
  }
}

export function createExecutionRequest(deepLinkInput, executionInput, expected = {}) {
  const deepLink = normalizeDeepLinkState(deepLinkInput, expected);
  if (!isPlainObject(executionInput)) {
    throw invalid("invalid-execution", "execution metadata must be a plain object");
  }
  rejectUnknown(executionInput, new Set(["correlationId", "queryVersion"]));
  return freezeDeep({
    tenantRef: deepLink.tenantId,
    environmentRef: deepLink.environmentId,
    timeStart: deepLink.from,
    timeEnd: deepLink.to,
    sources: Object.freeze([...deepLink.sources]),
    query: deepLink.query,
    filters: deepLink.filters ?? Object.freeze({}),
    correlationId: opaqueRef("correlation id", executionInput.correlationId),
    queryVersion: opaqueRef("query version", executionInput.queryVersion),
  });
}

export function normalizeTransportOutcome(input, request, options = {}) {
  validateRequest(request);
  if (!isPlainObject(options)) {
    throw invalid("invalid-options", "transport normalization options must be a plain object");
  }
  rejectUnknown(options, new Set(["retryOfRunId", "retryOfJobId", "expectedJobId", "expectedRunId"]));
  const retryOfRunId = optionalOpaqueRef("retry parent run id", options.retryOfRunId);
  const retryOfJobId = optionalOpaqueRef("retry parent job id", options.retryOfJobId);
  const expectedJobId = optionalOpaqueRef("expected job id", options.expectedJobId);
  const expectedRunId = optionalOpaqueRef("expected run id", options.expectedRunId);

  if (!isPlainObject(input)) {
    throw invalid("invalid-transport-outcome", "transport outcome must be a plain object");
  }
  const kind = requiredText("transport outcome kind", input.kind, 64);
  if (kind === "permission-denied") {
    rejectUnknown(input, new Set([
      "kind",
      "correlationId",
      "capability",
      "reasonCode",
      "requestAccessPath",
    ]));
    const correlationId = opaqueRef("permission correlation id", input.correlationId);
    if (correlationId !== request.correlationId) {
      throw invalid("correlation-mismatch", "permission denial correlation does not match request");
    }
    const shellState = normalizeShellState({
      kind: "permission-denied",
      capability: requiredText("denied capability", input.capability, 256),
      reasonCode: opaqueRef("deny reason code", input.reasonCode),
      requestAccessPath: input.requestAccessPath,
    });
    return freezeDeep({ kind, correlationId, shellState });
  }
  if (kind === "offline") {
    rejectUnknown(input, new Set(["kind", "correlationId", "lastSync", "message"]));
    const correlationId = opaqueRef("offline correlation id", input.correlationId);
    if (correlationId !== request.correlationId) {
      throw invalid("correlation-mismatch", "offline correlation does not match request");
    }
    const shellState = normalizeShellState({
      kind: "offline",
      lastSync: input.lastSync,
      ...(input.message === undefined ? {} : { message: input.message }),
    });
    return freezeDeep({ kind, correlationId, shellState });
  }
  if (kind !== "job") {
    throw invalid("unknown-transport-outcome", `unknown transport outcome: ${kind}`);
  }

  const allowed = new Set([
    "kind",
    "jobId",
    "runId",
    "state",
    "functionalState",
    "expired",
    "incomplete",
    "missingResultCount",
    "readFailures",
    "totalMatches",
    "offset",
    "limit",
    "hasMore",
    "tenantRef",
    "environmentRef",
    "timeStart",
    "timeEnd",
    "sources",
    "correlationId",
    "queryVersion",
    "parentRunId",
    "resultRefs",
    "failedSources",
    "projections",
    "freshness",
    "consequence",
    "stale",
    "staleSince",
  ]);
  rejectUnknown(input, allowed);

  const expired = input.expired === true || input.functionalState === "expired";
  if (input.expired !== undefined && typeof input.expired !== "boolean") {
    throw invalid("invalid-expired", "expired must be a boolean");
  }
  const incomplete = !expired && (input.incomplete === true || input.functionalState === "partial");
  if (input.incomplete !== undefined && typeof input.incomplete !== "boolean") {
    throw invalid("invalid-incomplete", "incomplete must be a boolean");
  }
  const missingResultCount = input.missingResultCount === undefined ? 0 : boundedInteger("missing result count", input.missingResultCount, 0, 100000);
  const readFailures = Array.isArray(input.readFailures)
    ? Object.freeze(input.readFailures.map((rf) => {
      if (!isPlainObject(rf)) throw invalid("invalid-read-failure", "read failure must be a plain object");
      rejectUnknown(rf, new Set(["source", "eventRef", "kind", "code"]));
      return freezeDeep({
        source: opaqueRef("read failure source", rf.source),
        ...(rf.eventRef === undefined ? {} : { eventRef: opaqueRef("read failure eventRef", rf.eventRef) }),
        kind: opaqueRef("read failure kind", rf.kind),
        code: opaqueRef("read failure code", rf.code),
      });
    }))
    : Object.freeze([]);
  const functionalState = optionalOpaqueRef("functional state", input.functionalState);
  const totalMatches = input.totalMatches === undefined ? undefined : boundedInteger("total matches", input.totalMatches, 0, 1000000);
  const offset = input.offset === undefined ? undefined : boundedInteger("result offset", input.offset, 0, 1000000);
  const limit = input.limit === undefined ? undefined : boundedInteger("result limit", input.limit, 0, 10000);
  if (input.hasMore !== undefined && typeof input.hasMore !== "boolean") {
    throw invalid("invalid-has-more", "hasMore must be a boolean");
  }

  const job = {
    jobId: opaqueRef("job id", input.jobId),
    runId: opaqueRef("run id", input.runId),
    state: requiredText("job state", input.state, 64),
    ...(functionalState === undefined ? {} : { functionalState }),
    ...(expired ? { expired: true } : {}),
    ...(incomplete ? { incomplete: true, missingResultCount, readFailures } : {}),
    ...(totalMatches === undefined ? {} : { totalMatches }),
    ...(offset === undefined ? {} : { offset }),
    ...(limit === undefined ? {} : { limit }),
    ...(input.hasMore === undefined ? {} : { hasMore: input.hasMore }),
    tenantRef: requiredText("job tenant", input.tenantRef, 256),
    environmentRef: requiredText("job environment", input.environmentRef, 256),
    timeStart: normalizeInstant("job time start", input.timeStart),
    timeEnd: normalizeInstant("job time end", input.timeEnd),
    sources: normalizeOpaqueList("job source", input.sources, 512),
    correlationId: opaqueRef("job correlation id", input.correlationId),
    queryVersion: opaqueRef("job query version", input.queryVersion),
    parentRunId: optionalOpaqueRef("job parent run id", input.parentRunId),
    resultRefs: normalizeResultRefs(input.resultRefs ?? []),
    failedSources: normalizeFailedSources(input.failedSources ?? []),
  };
  if (!JOB_STATES.has(job.state)) {
    throw invalid("unknown-job-state", `unknown Search Job state: ${job.state}`);
  }
  assertJobScopeMatchesRequest(job, request);
  assertJobDataSourcesAreRequested(job, request.sources);
  if (expectedJobId !== undefined && job.jobId !== expectedJobId) {
    throw invalid("job-id-mismatch", "server Search Job id does not match expected job");
  }
  if (expectedRunId !== undefined && job.runId !== expectedRunId) {
    throw invalid("run-id-mismatch", "server Search Run id does not match expected run");
  }
  if (retryOfJobId !== undefined && job.jobId === retryOfJobId) {
    throw invalid("retry-job-reuse", "retry must create a new job id");
  }
  if (retryOfRunId === undefined) {
    if (job.parentRunId !== undefined) {
      throw invalid("unexpected-parent-run", "initial execution must not claim a parent run");
    }
  } else {
    if (job.parentRunId !== retryOfRunId) {
      throw invalid("retry-parent-mismatch", "retry must identify the previous run as parent");
    }
    if (job.runId === retryOfRunId) {
      throw invalid("retry-run-reuse", "retry must create a new run id");
    }
  }

  const projections = normalizeResultCollection(input.projections ?? []);
  validateOutcomeCardinality(job, projections, expired);
  validateProjectionsMatchRefs(job.resultRefs, projections);

  let shellState = null;
  if (expired) {
    shellState = normalizeShellState({
      kind: "expired",
      message: "Search results expired. Re-run the search to obtain fresh authorized results.",
      correlationId: job.correlationId,
      retryable: true,
    });
  } else if (job.state === "partial" || incomplete) {
    const freshness = normalizeFreshness(input.freshness);
    const requested = new Set(request.sources);
    for (const item of freshness) {
      if (!requested.has(item.source)) {
        throw invalid("unexpected-freshness-source", "freshness names a source outside the request");
      }
    }
    const partialFailedSet = new Set(job.failedSources.map((failure) => failure.source));
    for (const rf of readFailures) {
      if (requested.has(rf.source)) {
        partialFailedSet.add(rf.source);
      }
    }
    const partialFailedSources = [...partialFailedSet];
    if (partialFailedSources.length === 0) {
      partialFailedSources.push(job.sources[0]);
    }
    shellState = normalizeShellState({
      kind: "partial",
      failedSources: partialFailedSources,
      freshness,
      consequence: requiredText("partial consequence", input.consequence, 1024),
      ...(input.stale === true ? { stale: true } : {}),
      ...(input.staleSince === undefined ? {} : { staleSince: input.staleSince }),
    });
  } else if (job.state === "completed" && input.stale === true) {
    const freshness = normalizeFreshness(input.freshness);
    const requested = new Set(request.sources);
    for (const item of freshness) {
      if (!requested.has(item.source)) {
        throw invalid("unexpected-freshness-source", "freshness names a source outside the request");
      }
    }
    shellState = normalizeShellState({
      kind: "stale",
      freshness,
      consequence: requiredText("stale consequence", input.consequence, 1024),
      ...(input.staleSince === undefined ? {} : { staleSince: input.staleSince }),
    });
  } else {
    if (input.freshness !== undefined || input.consequence !== undefined || input.stale !== undefined || input.staleSince !== undefined) {
      throw invalid("unexpected-partial-metadata", "freshness/consequence are only valid for partial or stale jobs");
    }
    if (job.state === "failed") {
      shellState = normalizeShellState({
        kind: "error",
        message: "Search failed. Retry creates a new Search Job.",
        correlationId: job.correlationId,
        retryable: true,
      });
    } else if (job.state === "completed" && projections.length === 0) {
      shellState = normalizeShellState({
        kind: "empty",
        reason: "No events match the current search scope.",
        adjustmentHint: "Adjust the time range, sources, or filters.",
      });
    }
  }

  return freezeDeep({
    kind,
    job: freezeDeep(job),
    projections,
    shellState,
    terminal: TERMINAL_STATES.has(job.state),
  });
}

export function createEventSearchController(options) {
  if (!isPlainObject(options)) {
    throw invalid("invalid-controller-options", "controller options must be a plain object");
  }
  rejectUnknown(options, new Set(["transport", "onView", "windowSize", "expectedContext"]));
  const transport = validateTransport(options.transport);
  const onView = options.onView ?? (() => {});
  if (typeof onView !== "function") {
    throw invalid("invalid-view-handler", "onView must be a function");
  }
  const windowSize = boundedInteger("result window size", options.windowSize ?? 50, 1, 200);
  const expectedContext = isPlainObject(options.expectedContext) ? options.expectedContext : {};
  let generation = 0;
  let activeAbort;
  let activeJob;
  let lastJob;
  let lastRequest;
  let resultWindow;
  let windowOwnerJob;
  let currentView = freezeDeep({ shellState: null, resultWindow: undefined, job: undefined });

  function windowMatchesJob(win, owner, job) {
    return win !== undefined && owner !== undefined && job !== undefined &&
      owner.jobId === job.jobId && owner.runId === job.runId &&
      owner.correlationId === job.correlationId && owner.queryVersion === job.queryVersion;
  }

  function publish(shellState, windowValue, job) {
    // INV-S09: Never pair a ResultWindow with a DIFFERENT Job/Run identity!
    const safeWindow = windowValue !== undefined && job !== undefined && !windowMatchesJob(windowValue, windowOwnerJob, job)
      ? undefined
      : windowValue;
    currentView = freezeDeep({
      shellState,
      resultWindow: safeWindow,
      job,
    });
    onView(currentView);
    return currentView;
  }

  function clearProtectedState(clearRequest = false) {
    activeJob = undefined;
    lastJob = undefined;
    resultWindow = undefined;
    windowOwnerJob = undefined;
    if (clearRequest) {
      lastRequest = undefined;
    }
  }

  function handleTransportFailure(error, request, preservedWindow, preservedJob, errorMessage, errorCode) {
    const cls = classifyTransportFailure(error);
    if (cls.kind === "permission-denied") {
      clearProtectedState(true);
      const denied = normalizeShellState({
        kind: "permission-denied",
        capability: "perm.investigate.search.execute",
        reasonCode: cls.reasonCode,
      });
      publish(denied, undefined, undefined);
      return freezeDeep({ kind: "permission-denied", code: "revoked" });
    }
    if (cls.kind === "expired") {
      clearProtectedState(false);
      const expiredState = normalizeShellState({
        kind: "expired",
        message: "Search results expired. Re-run the search to obtain fresh authorized results.",
        correlationId: request.correlationId,
        retryable: true,
      });
      publish(expiredState, undefined, undefined);
      return freezeDeep({ kind: "error", code: "expired" });
    }
    const canRetain = cls.kind === "technical-authorized" &&
      preservedWindow !== undefined &&
      preservedJob !== undefined &&
      windowMatchesJob(preservedWindow, windowOwnerJob, preservedJob);
    if (!canRetain) {
      clearProtectedState(false);
    }
    const safe = normalizeShellState({
      kind: "error",
      message: errorMessage,
      correlationId: request.correlationId,
      retryable: true,
    });
    publish(safe, canRetain ? preservedWindow : undefined, canRetain ? preservedJob : undefined);
    return freezeDeep({ kind: "error", code: errorCode });
  }

  async function execute(deepLinkInput, executionInput) {
    const request = createExecutionRequest(deepLinkInput, executionInput, expectedContext);
    const sameIntent = sameExecutionIntent(lastRequest, request);
    if (!sameIntent) {
      clearProtectedState(true);
    }
    const preserve = sameIntent ? resultWindow : undefined;
    return runOperation("execute", request, preserve, {});
  }

  async function retry() {
    if (lastJob === undefined || lastRequest === undefined || !lastJob.terminal) {
      throw invalid("retry-unavailable", "retry requires a terminal Search Job");
    }
    return runOperation("retry", lastRequest, resultWindow, {
      retryOfRunId: lastJob.job.runId,
      retryOfJobId: lastJob.job.jobId,
    });
  }

  async function pollStatus() {
    if (typeof transport.status !== "function" || activeJob === undefined || lastRequest === undefined) {
      throw invalid("status-unavailable", "status polling requires an active Search Job and status transport");
    }
    return runOperation("status", lastRequest, undefined, {
      retryOfRunId: activeJob.parentRunId,
      expectedJobId: activeJob.jobId,
      expectedRunId: activeJob.runId,
    });
  }

  async function fetchResults(queryOptions = {}) {
    if (typeof transport.results !== "function" || lastJob === undefined || lastRequest === undefined || !lastJob.terminal) {
      throw invalid("results-unavailable", "fetching results requires a terminal Search Job and results transport");
    }
    if (activeAbort !== undefined) {
      activeAbort.abort();
    }
    const token = ++generation;
    const controller = new AbortController();
    activeAbort = controller;
    const req = lastRequest;
    const expectedJob = lastJob.job;
    const safeOpts = isPlainObject(queryOptions) ? {
      ...(queryOptions.offset !== undefined ? { offset: queryOptions.offset } : {}),
      ...(queryOptions.limit !== undefined ? { limit: queryOptions.limit } : {}),
      ...(queryOptions.aggregateByField !== undefined ? { aggregateByField: queryOptions.aggregateByField } : {}),
      ...(queryOptions.rawAccessAllowed !== undefined ? { rawAccessAllowed: queryOptions.rawAccessAllowed } : {}),
      ...(queryOptions.renderedAccessAllowed !== undefined ? { renderedAccessAllowed: queryOptions.renderedAccessAllowed } : {}),
    } : {};
    try {
      const raw = await transport.results(
        freezeDeep({
          ...safeOpts,
          tenantRef: req.tenantRef,
          environmentRef: req.environmentRef,
          jobId: expectedJob.jobId,
          runId: expectedJob.runId,
        }),
        { signal: controller.signal },
      );
      if (token !== generation || controller.signal.aborted) {
        return freezeDeep({ kind: "superseded" });
      }
      const outcome = normalizeTransportOutcome(raw, req, {
        retryOfRunId: expectedJob.parentRunId,
        expectedJobId: expectedJob.jobId,
        expectedRunId: expectedJob.runId,
      });
      if (outcome.kind === "permission-denied") {
        clearProtectedState(true);
        publish(outcome.shellState, undefined, undefined);
        return outcome;
      }
      if (outcome.kind !== "job") {
        throw invalid("results-job-mismatch", "fetched results do not belong to the active Search Job");
      }
      lastJob = outcome;
      if (outcome.projections.length > 0 && !outcome.job.expired) {
        resultWindow = createResultWindow(outcome.projections, { size: windowSize });
        windowOwnerJob = outcome.job;
      } else {
        resultWindow = undefined;
        windowOwnerJob = undefined;
      }
      publish(outcome.shellState, resultWindow, outcome.job);
      return outcome;
    } catch (error) {
      if (token !== generation || controller.signal.aborted || isAbortError(error)) {
        return freezeDeep({ kind: "cancelled" });
      }
      return handleTransportFailure(
        error,
        req,
        undefined,
        undefined,
        "Search results unavailable. Re-run search when authorized.",
        "results-rejected",
      );
    } finally {
      if (token === generation) {
        activeAbort = undefined;
      }
    }
  }

  async function runOperation(mode, request, preservedWindow, normOptions = {}) {
    if (activeAbort !== undefined) {
      activeAbort.abort();
    }
    const token = ++generation;
    const controller = new AbortController();
    activeAbort = controller;
    const preservedJob = preservedWindow !== undefined ? windowOwnerJob : undefined;
    publish(normalizeShellState({ kind: "loading" }), preservedWindow, preservedJob);

    try {
      let raw;
      if (mode === "execute") {
        raw = await transport.execute(request, { signal: controller.signal });
      } else if (mode === "retry") {
        raw = await transport.retry(
          freezeDeep({
            tenantRef: request.tenantRef,
            environmentRef: request.environmentRef,
            jobId: lastJob.job.jobId,
            runId: lastJob.job.runId,
            correlationId: lastJob.job.correlationId,
            queryVersion: lastJob.job.queryVersion,
          }),
          { signal: controller.signal },
        );
      } else if (mode === "status") {
        raw = await transport.status(
          freezeDeep({
            tenantRef: request.tenantRef,
            environmentRef: request.environmentRef,
            jobId: activeJob.jobId,
            runId: activeJob.runId,
          }),
          { signal: controller.signal },
        );
      }

      if (token !== generation || controller.signal.aborted) {
        return freezeDeep({ kind: "superseded" });
      }
      const outcome = normalizeTransportOutcome(raw, request, normOptions);
      if (outcome.kind === "permission-denied") {
        clearProtectedState(true);
        publish(outcome.shellState, undefined, undefined);
        return outcome;
      }
      if (outcome.kind === "offline") {
        publish(outcome.shellState, preservedWindow, preservedJob);
        return outcome;
      }

      lastRequest = request;
      if (outcome.terminal) {
        activeJob = undefined;
        lastJob = outcome;
      } else {
        activeJob = outcome.job;
      }

      if (outcome.job.state === "cancelled") {
        // INV-S09: Never attach an old ResultWindow from a prior job to a newly cancelled job!
        const nextWin = windowMatchesJob(preservedWindow, windowOwnerJob, outcome.job) ? preservedWindow : undefined;
        if (nextWin === undefined) {
          resultWindow = undefined;
          windowOwnerJob = undefined;
        }
        publish(null, nextWin, outcome.job);
        return outcome;
      }
      if (outcome.job.state === "queued" || outcome.job.state === "running") {
        // INV-S09 / A01 P2-2: Never pair an old ResultWindow with a new queued/running Job ID,
        // and scrub stale closure state (resultWindow/windowOwnerJob/lastJob) so subsequent
        // execute/fetchResults/retry cannot resurrect prior job rows!
        const nextWin = windowMatchesJob(preservedWindow, windowOwnerJob, outcome.job) ? preservedWindow : undefined;
        if (nextWin === undefined) {
          resultWindow = undefined;
          windowOwnerJob = undefined;
          lastJob = undefined;
        }
        publish(normalizeShellState({ kind: "loading" }), nextWin, outcome.job);
        return outcome;
      }

      if (outcome.projections.length > 0 && !outcome.job.expired) {
        resultWindow = createResultWindow(outcome.projections, { size: windowSize });
        windowOwnerJob = outcome.job;
      } else {
        resultWindow = undefined;
        windowOwnerJob = undefined;
      }
      publish(outcome.shellState, resultWindow, outcome.job);
      return outcome;
    } catch (error) {
      if (token !== generation || controller.signal.aborted || isAbortError(error)) {
        return freezeDeep({ kind: "cancelled" });
      }
      return handleTransportFailure(
        error,
        request,
        preservedWindow,
        preservedJob,
        "Search failed. Retry when the service is available.",
        "transport-or-response-rejected",
      );
    } finally {
      if (token === generation) {
        activeAbort = undefined;
      }
    }
  }

  function cancel() {
    if (activeAbort === undefined) {
      return false;
    }
    generation += 1;
    activeAbort.abort();
    activeAbort = undefined;
    return true;
  }

  // INV-S09: Real server-side Search Job cancellation (never stops only the browser wait!).
  async function cancelJob() {
    const hadInFlight = cancel();
    if (typeof transport.cancel !== "function" || activeJob === undefined || lastRequest === undefined) {
      return freezeDeep({ kind: hadInFlight ? "cancelled" : "noop" });
    }
    const target = activeJob;
    const req = lastRequest;
    const token = ++generation;
    const controller = new AbortController();
    activeAbort = controller;
    try {
      const raw = await transport.cancel(
        freezeDeep({
          tenantRef: req.tenantRef,
          environmentRef: req.environmentRef,
          jobId: target.jobId,
          runId: target.runId,
        }),
        { signal: controller.signal },
      );
      if (token !== generation || controller.signal.aborted) {
        return freezeDeep({ kind: "superseded" });
      }
      const outcome = normalizeTransportOutcome(raw, req, {
        retryOfRunId: target.parentRunId,
        expectedJobId: target.jobId,
        expectedRunId: target.runId,
      });
      if (outcome.kind === "permission-denied") {
        clearProtectedState(true);
        publish(outcome.shellState, undefined, undefined);
        return outcome;
      }
      if (outcome.kind === "offline") {
        clearProtectedState(false);
        publish(outcome.shellState, undefined, undefined);
        return outcome;
      }
      if (outcome.kind !== "job") {
        clearProtectedState(false);
        const safe = normalizeShellState({
          kind: "error",
          message: "Search cancellation returned an unexpected outcome.",
          correlationId: req.correlationId,
          retryable: true,
        });
        publish(safe, undefined, undefined);
        return freezeDeep({ kind: "error", code: "cancel-rejected" });
      }
      if (outcome.terminal) {
        activeJob = undefined;
        lastJob = outcome;
      }
      if (outcome.projections.length > 0 && !outcome.job.expired) {
        resultWindow = createResultWindow(outcome.projections, { size: windowSize });
        windowOwnerJob = outcome.job;
      } else {
        resultWindow = undefined;
        windowOwnerJob = undefined;
      }
      publish(outcome.shellState, resultWindow, outcome.job);
      return outcome;
    } catch (error) {
      if (token !== generation || controller.signal.aborted || isAbortError(error)) {
        return freezeDeep({ kind: "cancelled" });
      }
      return handleTransportFailure(
        error,
        req,
        undefined,
        undefined,
        "Search cancellation was refused or failed on the server.",
        "cancel-rejected",
      );
    } finally {
      if (token === generation) {
        activeAbort = undefined;
      }
    }
  }

  return Object.freeze({
    execute,
    retry,
    pollStatus,
    fetchResults,
    cancel,
    cancelJob,
    getView() {
      return currentView;
    },
  });
}

function validateTransport(value) {
  if (!isPlainObject(value)) {
    throw invalid("invalid-transport", "transport must be a plain object");
  }
  rejectUnknown(value, new Set(["execute", "retry", "status", "cancel", "results"]));
  if (typeof value.execute !== "function" || typeof value.retry !== "function") {
    throw invalid("invalid-transport", "transport requires execute and retry functions");
  }
  for (const opt of ["status", "cancel", "results"]) {
    if (value[opt] !== undefined && typeof value[opt] !== "function") {
      throw invalid("invalid-transport", `transport ${opt} must be a function`);
    }
  }
  return value;
}

function validateRequest(request) {
  if (!isPlainObject(request)) {
    throw invalid("invalid-request", "normalized execution request is required");
  }
  for (const key of [
    "tenantRef",
    "environmentRef",
    "timeStart",
    "timeEnd",
    "sources",
    "query",
    "filters",
    "correlationId",
    "queryVersion",
  ]) {
    if (!(key in request)) {
      throw invalid("invalid-request", `normalized request is missing ${key}`);
    }
  }
}

function assertJobScopeMatchesRequest(job, request) {
  if (
    job.tenantRef !== request.tenantRef ||
    job.environmentRef !== request.environmentRef ||
    job.timeStart !== request.timeStart ||
    job.timeEnd !== request.timeEnd ||
    job.correlationId !== request.correlationId ||
    job.queryVersion !== request.queryVersion ||
    !sameStringArray(job.sources, request.sources)
  ) {
    throw invalid("job-scope-mismatch", "server Search Job scope/provenance does not match request");
  }
}

function assertJobDataSourcesAreRequested(job, requestedSources) {
  const requested = new Set(requestedSources);
  for (const item of job.resultRefs) {
    if (!requested.has(item.source)) {
      throw invalid("unexpected-result-source", "server result ref names a source outside the request");
    }
  }
  for (const item of job.failedSources) {
    if (!requested.has(item.source)) {
      throw invalid("unexpected-failed-source", "server failure names a source outside the request");
    }
  }
}

function validateOutcomeCardinality(job, projections, expired = false) {
  if (expired) {
    if (job.resultRefs.length !== 0 || projections.length !== 0) {
      throw invalid("expired-with-results", "expired search job cannot expose result projections");
    }
    return;
  }
  switch (job.state) {
    case "queued":
    case "running":
      if (job.resultRefs.length !== 0 || job.failedSources.length !== 0 || projections.length !== 0) {
        throw invalid("premature-results", "non-terminal jobs cannot expose terminal results");
      }
      break;
    case "completed":
      if (job.failedSources.length !== 0) {
        throw invalid("completed-with-failures", "completed job cannot name failed sources");
      }
      break;
    case "partial":
      // INV-S08: A partial job where healthy source(s) matched 0 events is valid as long as failedSources is non-empty!
      if (job.failedSources.length === 0) {
        throw invalid("invalid-partial", "partial job requires at least one failed source");
      }
      break;
    case "failed":
      if (job.resultRefs.length !== 0 || projections.length !== 0) {
        throw invalid("failed-with-results", "failed job cannot expose result projections");
      }
      break;
    case "cancelled":
      if (job.resultRefs.length !== 0 || job.failedSources.length !== 0 || projections.length !== 0) {
        throw invalid("cancelled-with-results", "cancelled job cannot expose result projections");
      }
      break;
  }
}

function validateProjectionsMatchRefs(refs, projections) {
  if (refs.length !== projections.length) {
    throw invalid("projection-ref-mismatch", "every server result ref requires exactly one authorized projection");
  }
  const expected = new Set(refs.map((item) => `${item.source}\u0000${item.ref}`));
  for (const projection of projections) {
    const key = `${projection.source}\u0000${projection.ref}`;
    if (!expected.delete(key)) {
      throw invalid("projection-ref-mismatch", "projection is not authorized by server result refs");
    }
  }
  if (expected.size !== 0) {
    throw invalid("projection-ref-mismatch", "server result refs are missing presentation projections");
  }
}

function normalizeResultRefs(value) {
  if (!Array.isArray(value) || value.length > MAX_RESULTS) {
    throw invalid("invalid-result-refs", "result refs must be a bounded array");
  }
  const seen = new Set();
  const out = value.map((item) => {
    if (!isPlainObject(item)) {
      throw invalid("invalid-result-ref", "result ref must be a plain object");
    }
    rejectUnknown(item, new Set(["source", "ref"]));
    const normalized = {
      source: opaqueRef("result source", item.source),
      ref: opaqueRef("result ref", item.ref),
    };
    const key = `${normalized.source}\u0000${normalized.ref}`;
    if (seen.has(key)) {
      throw invalid("duplicate-result-ref", "duplicate server result ref");
    }
    seen.add(key);
    return freezeDeep(normalized);
  });
  return Object.freeze(out);
}

function normalizeFailedSources(value) {
  if (!Array.isArray(value) || value.length > MAX_FAILURES) {
    throw invalid("invalid-failed-sources", "failed sources must be a bounded array");
  }
  const seen = new Set();
  const out = value.map((item) => {
    if (!isPlainObject(item)) {
      throw invalid("invalid-source-failure", "source failure must be a plain object");
    }
    rejectUnknown(item, new Set(["source", "code"]));
    const source = opaqueRef("failed source", item.source);
    if (seen.has(source)) {
      throw invalid("duplicate-failed-source", `duplicate failed source: ${source}`);
    }
    seen.add(source);
    return freezeDeep({ source, code: opaqueRef("failed source code", item.code) });
  });
  return Object.freeze(out);
}

function normalizeFreshness(value) {
  if (!Array.isArray(value) || value.length === 0) {
    throw invalid("invalid-freshness", "partial outcome requires freshness evidence");
  }
  const seen = new Set();
  const out = value.map((item) => {
    if (!isPlainObject(item)) {
      throw invalid("invalid-freshness", "freshness item must be a plain object");
    }
    rejectUnknown(item, new Set(["source", "observedAt", "status"]));
    const source = opaqueRef("freshness source", item.source);
    if (seen.has(source)) {
      throw invalid("duplicate-freshness-source", `duplicate freshness source: ${source}`);
    }
    seen.add(source);
    const status = optionalOpaqueRef("freshness status", item.status);
    if (item.observedAt === undefined) {
      if (status !== "unknown-freshness" && status !== "read-failed" && status !== "unavailable" && status !== "unauthorized") {
        throw invalid("invalid-freshness", "freshness observedAt is required unless status explicitly indicates unknown/unavailable freshness");
      }
      return freezeDeep({ source, status });
    }
    return freezeDeep({
      source,
      observedAt: normalizeInstant("freshness observedAt", item.observedAt),
      ...(status === undefined ? {} : { status }),
    });
  });
  return Object.freeze(out.sort((a, b) => a.source.localeCompare(b.source)));
}

function normalizeOpaqueList(label, value, maxItems) {
  if (!Array.isArray(value) || value.length === 0 || value.length > maxItems) {
    throw invalid("invalid-list", `${label} list must be non-empty and bounded`);
  }
  const seen = new Set();
  const out = [];
  for (const item of value) {
    const normalized = opaqueRef(label, item);
    if (seen.has(normalized)) {
      throw invalid("duplicate-list-value", `duplicate ${label}: ${normalized}`);
    }
    seen.add(normalized);
    out.push(normalized);
  }
  return Object.freeze(out.sort());
}

function sameExecutionIntent(left, right) {
  if (left === undefined || right === undefined) {
    return false;
  }
  return (
    left.tenantRef === right.tenantRef &&
    left.environmentRef === right.environmentRef &&
    left.timeStart === right.timeStart &&
    left.timeEnd === right.timeEnd &&
    left.query === right.query &&
    JSON.stringify(left.filters) === JSON.stringify(right.filters) &&
    sameStringArray(left.sources, right.sources)
  );
}

function sameStringArray(left, right) {
  return (
    Array.isArray(left) &&
    Array.isArray(right) &&
    left.length === right.length &&
    left.every((value, index) => value === right[index])
  );
}

function normalizeInstant(label, value) {
  const text = requiredText(label, value, 128);
  const millis = Date.parse(text);
  if (!Number.isFinite(millis)) {
    throw invalid("invalid-time", `${label} must be an RFC3339-compatible instant`);
  }
  return new Date(millis).toISOString();
}

function opaqueRef(label, value) {
  const text = requiredText(label, value, 256);
  if (!OPAQUE_REF.test(text)) {
    throw invalid("invalid-reference", `${label} is not a safe opaque reference`);
  }
  return text;
}

function optionalOpaqueRef(label, value) {
  if (value === undefined || value === null || value === "") {
    return undefined;
  }
  return opaqueRef(label, value);
}

function requiredText(label, value, maxLength) {
  if (typeof value !== "string") {
    throw invalid("invalid-text", `${label} must be a string`);
  }
  const normalized = value.trim();
  if (
    normalized === "" ||
    normalized.length > maxLength ||
    /[\u0000-\u001f\u007f]/u.test(normalized)
  ) {
    throw invalid("invalid-text", `${label} must be non-empty, bounded and control-free`);
  }
  return normalized;
}

function boundedInteger(label, value, min, max) {
  if (!Number.isSafeInteger(value) || value < min || value > max) {
    throw invalid("invalid-integer", `${label} must be an integer from ${min} to ${max}`);
  }
  return value;
}

function rejectUnknown(input, allowed) {
  for (const key of Object.keys(input)) {
    if (!allowed.has(key)) {
      throw invalid("unknown-field", `unknown field: ${key}`);
    }
  }
}

function isPlainObject(value) {
  if (value === null || typeof value !== "object" || Array.isArray(value)) {
    return false;
  }
  const prototype = Object.getPrototypeOf(value);
  return prototype === Object.prototype || prototype === null;
}

function isAbortError(error) {
  return (error instanceof Error && error.name === "AbortError") || error?.code === "aborted";
}

const AUTH_REVOCATION_CODES = new Set([
  "revoked",
  "permission-denied",
  "unauthorized",
  "forbidden",
]);

function classifyTransportFailure(error) {
  const code = typeof error?.code === "string" ? error.code : "";
  const status = typeof error?.status === "number" ? error.status : 0;
  if (AUTH_REVOCATION_CODES.has(code) || status === 401 || status === 403) {
    return {
      kind: "permission-denied",
      reasonCode: status === 401 ? "UNAUTHENTICATED" : "PERMISSION_DENIED",
    };
  }
  if (code === "expired" || status === 410) {
    return { kind: "expired" };
  }
  if (
    !(error instanceof IntegrationValidationError) &&
    code === "transport" &&
    (status === 0 || (status >= 500 && status < 600)) &&
    error?.authorizationVerified === true
  ) {
    return { kind: "technical-authorized" };
  }
  return { kind: "error-fail-closed" };
}

function freezeDeep(value) {
  if (value && typeof value === "object" && !Object.isFrozen(value)) {
    for (const child of Object.values(value)) {
      freezeDeep(child);
    }
    Object.freeze(value);
  }
  return value;
}

function invalid(code, message) {
  return new IntegrationValidationError(code, message);
}
