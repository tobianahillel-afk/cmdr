import assert from "node:assert/strict";
import test from "node:test";
import { spawn, execFile } from "node:child_process";
import { randomBytes } from "node:crypto";
import { mkdtemp, rm } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join, resolve } from "node:path";
import { fileURLToPath } from "node:url";
import { promisify } from "node:util";

import {
  createResultRenderer,
  createResultWindow,
  normalizeResultCollection,
  resultIdentityKey,
} from "./results.mjs";
import {
  createEventSearchController,
  normalizeTransportOutcome,
  createExecutionRequest,
} from "./integration.mjs";
import {
  createEventInspectionJourney,
  normalizeInspection,
} from "./inspection.mjs";
import { createInspectionHTTPTransport } from "./inspection-http.mjs";
import {
  createSearchHTTPTransport,
  createInspectionActionsHTTPTransport,
} from "./search-http.mjs";

const exec = promisify(execFile);
const hostDir = resolve(fileURLToPath(new URL("../event-inspection-host/", import.meta.url)));

async function startLiveGoStack(t) {
  const dir = await mkdtemp(join(tmpdir(), "cmdr-live-stack-"));
  const binary = join(dir, process.platform === "win32" ? "livefixture.exe" : "livefixture");
  t.after(async () => { await rm(dir, { recursive: true, force: true }); });
  await exec("go", ["build", "-o", binary, "./testdata/livefixture"], { cwd: hostDir, timeout: 120000 });
  const token = randomBytes(32).toString("hex");
  const adminSecret = randomBytes(32).toString("hex");
  const child = spawn(binary, [], {
    cwd: hostDir,
    env: { ...process.env, CMDR_TEST_BEARER: token, CMDR_LIVE_FIXTURE_ADMIN: adminSecret },
    stdio: ["ignore", "pipe", "pipe"],
  });
  t.after(() => { child.kill(); });
  const endpoint = await new Promise((accept, reject) => {
    let stdout = "";
    let stderr = "";
    const timer = setTimeout(() => {
      child.kill();
      reject(new Error("live Go stack timeout"));
    }, 10000);
    child.stderr.on("data", (chunk) => { stderr += String(chunk).slice(0, 4096); });
    child.once("error", (err) => { clearTimeout(timer); reject(err); });
    child.once("exit", (code) => { clearTimeout(timer); reject(new Error(`livefixture exited ${code}: ${stderr}`)); });
    child.stdout.on("data", (chunk) => {
      stdout += String(chunk);
      const m = stdout.match(/http:\/\/127\.0\.0\.1:\d+/u);
      if (m) {
        clearTimeout(timer);
        accept(m[0]);
      }
    });
  });
  const fetchImpl = (route, options) => fetch(new URL(route, endpoint), {
    ...options,
    headers: { ...options.headers, Authorization: `Bearer ${token}` },
  });
  const control = async (payload) => {
    const resp = await fetch(new URL("/__test/control", endpoint), {
      method: "POST",
      headers: { "Content-Type": "application/json", "X-Fixture-Admin": adminSecret },
      body: JSON.stringify(payload),
    });
    assert.equal(resp.status, 200);
  };
  return { endpoint, token, fetchImpl, control };
}

test("INV-S05: composite (tenant, env, source, ref) identity keeps colliding eventRefs distinct and rejects ambiguous bare selection", async () => {
  const items = [
    { ref: "ev-shared", source: "edr", tenantRef: "tenant-a", environmentRef: "prod", eventTime: "2026-12-21T11:45:00Z", summary: { host: "wkst-edr" } },
    { ref: "ev-shared", source: "cloud", tenantRef: "tenant-a", environmentRef: "prod", eventTime: "2026-12-21T11:50:00Z", summary: { host: "wkst-cloud" } },
  ];
  const col = normalizeResultCollection(items);
  assert.equal(col.length, 2);
  assert.notEqual(resultIdentityKey(col[0]), resultIdentityKey(col[1]));

  const fullWin = createResultWindow(items, { size: 10 });
  assert.equal(fullWin.rows.length, 2);

  const anchoredWin = createResultWindow(items, { size: 10, anchorRef: "ev-shared", anchorSource: "cloud", anchorOffset: 1 });
  assert.equal(anchoredWin.anchorSource, "cloud");
  assert.equal(anchoredWin.rows.length, 2);

  // Renderer preserves BOTH colliding rows in DOM keyed by composite identity!
  const doc = {
    createElement(tag) {
      const el = {
        tagName: tag, attributes: Object.create(null), children: [], textContent: "",
        setAttribute(k, v) { this.attributes[k] = String(v); },
        append(...nodes) { this.children.push(...nodes); },
        remove() {},
        addEventListener() {},
      };
      return el;
    },
  };
  const mount = doc.createElement("div");
  const renderer = createResultRenderer(doc, mount);
  renderer.render(anchoredWin);
  assert.equal(renderer.visibleIdentities().length, 2);
  assert.ok(renderer.getRowNode({ source: "edr", ref: "ev-shared" }));
  assert.ok(renderer.getRowNode({ source: "cloud", ref: "ev-shared" }));
  assert.equal(renderer.getRowNode("ev-shared"), undefined, "ambiguous bare ref must not resolve arbitrarily");

  // Inspection journey rejects bare string "ev-shared" when 2 sources collide, succeeds with explicit { eventRef, source }!
  const ctx = {
    tenantId: "tenant-a", environmentId: "prod",
    from: "2026-12-21T11:00:00Z", to: "2026-12-21T12:00:00Z",
    sources: ["edr", "cloud"], query: "action=login",
  };
  const ctrl = createEventSearchController({
    expectedContext: { tenantId: "tenant-a", environmentId: "prod" },
    transport: {
      async execute(req) {
        return {
          kind: "job", jobId: "job-c", runId: "run-c", state: "completed",
          tenantRef: req.tenantRef, environmentRef: req.environmentRef,
          timeStart: req.timeStart, timeEnd: req.timeEnd, sources: [...req.sources],
          correlationId: req.correlationId, queryVersion: req.queryVersion,
          resultRefs: [{ source: "edr", ref: "ev-shared" }, { source: "cloud", ref: "ev-shared" }],
          failedSources: [], projections: items,
        };
      },
      async retry() { throw new Error("unused"); },
    },
  });
  await ctrl.execute(ctx, { correlationId: "corr-c", queryVersion: "v1" });
  const journey = createEventInspectionJourney({
    searchController: ctrl,
    transport: {
      async inspect(req) {
        return {
          kind: "inspection", tenantRef: req.tenantRef, environmentRef: req.environmentRef,
          eventRef: req.eventRef, correlationId: req.correlationId, state: "available",
          source: { sourceRef: req.sourceHint, dataSourceRef: req.sourceHint },
          parser: { parserRef: "p", version: "1", status: "ok" },
          sourceFields: { host: req.sourceHint }, normalizedFields: {}, missingFields: [],
          enrichments: [], raw: { access: "denied" }, rendered: { access: "allowed", text: "ok" },
        };
      },
    },
  });
  await assert.rejects(() => journey.open(ctx, "ev-shared"), /ambiguous-event-ref/);
  const ok = await journey.open(ctx, { eventRef: "ev-shared", source: "cloud" });
  assert.equal(ok.kind, "inspected");
  assert.equal(ok.inspection.source.sourceRef, "cloud");
});

test("INV-S08 & INV-S09: partial zero-result, expired state, unknown-freshness, and async lifecycle never pair stale window with new job", async () => {
  const req = createExecutionRequest({
    tenantId: "tenant-a", environmentId: "prod",
    from: "2026-12-21T11:00:00Z", to: "2026-12-21T12:00:00Z",
    sources: ["edr", "firewall"], query: "action=nevermatch",
  }, { correlationId: "corr-s08", queryVersion: "v1" }, { tenantId: "tenant-a", environmentId: "prod" });

  // Partial with 0 resultRefs + unknown-freshness (no fabricated observedAt!) is VALID!
  const partialZero = normalizeTransportOutcome({
    kind: "job", jobId: "job-pz", runId: "run-pz", state: "partial",
    tenantRef: req.tenantRef, environmentRef: req.environmentRef,
    timeStart: req.timeStart, timeEnd: req.timeEnd, sources: [...req.sources],
    correlationId: req.correlationId, queryVersion: req.queryVersion,
    resultRefs: [], projections: [],
    failedSources: [{ source: "firewall", code: "upstream-timeout" }],
    freshness: [{ source: "edr", status: "unknown-freshness" }],
    consequence: "Firewall unavailable; healthy source returned 0 matching events.",
  }, req);
  assert.equal(partialZero.shellState.kind, "partial");
  assert.equal(partialZero.projections.length, 0);

  // Expired search job maps cleanly to shellState.kind === "expired"!
  const expiredOut = normalizeTransportOutcome({
    kind: "job", jobId: "job-exp", runId: "run-exp", state: "completed",
    functionalState: "expired", expired: true,
    tenantRef: req.tenantRef, environmentRef: req.environmentRef,
    timeStart: req.timeStart, timeEnd: req.timeEnd, sources: [...req.sources],
    correlationId: req.correlationId, queryVersion: req.queryVersion,
    resultRefs: [], projections: [], failedSources: [],
  }, req);
  assert.equal(expiredOut.shellState.kind, "expired");

  // Masked allowed payload with "" text normalizes cleanly!
  const maskedInsp = normalizeInspection({
    kind: "inspection", tenantRef: "tenant-a", environmentRef: "prod",
    eventRef: "ev-1", correlationId: "corr-1", state: "restricted",
    occurredAt: "2026-12-21T11:45:00Z", ingestedAt: "2026-12-21T11:46:00Z",
    freshnessStatus: "fresh",
    source: { sourceRef: "edr", dataSourceRef: "ds-edr" },
    parser: { parserRef: "p", version: "1", status: "ok" },
    sourceFields: {}, normalizedFields: {}, missingFields: [], enrichments: [],
    raw: { access: "allowed", text: "", masked: true },
    rendered: { access: "allowed", text: "", masked: true },
  }, { tenantRef: "tenant-a", environmentRef: "prod", eventRef: "ev-1", correlationId: "corr-1", sourceHint: "edr" });
  assert.equal(maskedInsp.raw.masked, true);
  assert.equal(maskedInsp.raw.text, "");
  assert.equal(maskedInsp.occurredAt, "2026-12-21T11:45:00Z");

  // Async lifecycle (queued -> pollStatus -> cancelJob): old window from Job 1 NEVER paired with Job 2!
  const dl = {
    tenantId: "tenant-a", environmentId: "prod",
    from: "2026-12-21T11:00:00Z", to: "2026-12-21T12:00:00Z",
    sources: ["edr"], query: "action=login",
  };
  let execCount = 0;
  let cancelCalled = 0;
  const ctrl = createEventSearchController({
    expectedContext: { tenantId: "tenant-a", environmentId: "prod" },
    transport: {
      async execute(r) {
        execCount += 1;
        if (execCount === 1) {
          return {
            kind: "job", jobId: "job-1", runId: "run-1", state: "completed",
            tenantRef: r.tenantRef, environmentRef: r.environmentRef,
            timeStart: r.timeStart, timeEnd: r.timeEnd, sources: [...r.sources],
            correlationId: r.correlationId, queryVersion: r.queryVersion,
            resultRefs: [{ source: "edr", ref: "ev-1" }], failedSources: [],
            projections: [{ ref: "ev-1", source: "edr", eventTime: "2026-12-21T11:30:00Z", summary: { a: "1" } }],
          };
        }
        return {
          kind: "job", jobId: "job-2", runId: "run-2", state: "running",
          tenantRef: r.tenantRef, environmentRef: r.environmentRef,
          timeStart: r.timeStart, timeEnd: r.timeEnd, sources: [...r.sources],
          correlationId: r.correlationId, queryVersion: r.queryVersion,
          resultRefs: [], failedSources: [], projections: [],
        };
      },
      async retry() { throw new Error("unused"); },
      async status(params) {
        return {
          kind: "job", jobId: params.jobId, runId: params.runId, state: "running",
          tenantRef: params.tenantRef, environmentRef: params.environmentRef,
          timeStart: "2026-12-21T11:00:00.000Z", timeEnd: "2026-12-21T12:00:00.000Z", sources: ["edr"],
          correlationId: "corr-2", queryVersion: "v1",
          resultRefs: [], failedSources: [], projections: [],
        };
      },
      async cancel(params) {
        cancelCalled += 1;
        return {
          kind: "job", jobId: params.jobId, runId: params.runId, state: "cancelled",
          tenantRef: params.tenantRef, environmentRef: params.environmentRef,
          timeStart: "2026-12-21T11:00:00.000Z", timeEnd: "2026-12-21T12:00:00.000Z", sources: ["edr"],
          correlationId: "corr-2", queryVersion: "v1",
          resultRefs: [], failedSources: [], projections: [],
        };
      },
    },
  });
  await ctrl.execute(dl, { correlationId: "corr-1", queryVersion: "v1" });
  assert.equal(ctrl.getView().resultWindow.rows.length, 1);
  // Start Job 2 with same search intent: old window from job-1 MUST NOT be paired with job-2!
  await ctrl.execute(dl, { correlationId: "corr-2", queryVersion: "v1" });
  assert.equal(ctrl.getView().job.jobId, "job-2");
  assert.equal(ctrl.getView().resultWindow, undefined, "INV-S09: stale job-1 ResultWindow MUST NOT pair with running job-2");
  await ctrl.pollStatus();
  assert.equal(ctrl.getView().job.state, "running");
  const cancelled = await ctrl.cancelJob();
  assert.equal(cancelCalled, 1, "cancelJob MUST invoke real server cancel transport");
  assert.equal(cancelled.job.state, "cancelled");
  assert.equal(ctrl.getView().resultWindow, undefined);
});

test("REAL durable Go stack end-to-end: INV-S05/S07/S08/S09/S12 (live Search, masked Inspection, live revocation without job change, Pivot, Actions, Expiry)", async (t) => {
  const { fetchImpl, control } = await startLiveGoStack(t);

  const searchTransport = createSearchHTTPTransport({ fetchImpl });
  const inspTransport = createInspectionHTTPTransport({ fetchImpl });
  const actionsTransport = createInspectionActionsHTTPTransport({ fetchImpl });

  const searchCtx = {
    tenantId: "tenant-a", environmentId: "prod",
    from: "2026-12-21T11:00:00Z", to: "2026-12-21T12:00:00Z",
    sources: ["edr", "cloud", "firewall"], query: "action=login",
  };
  const controller = createEventSearchController({
    expectedContext: { tenantId: "tenant-a", environmentId: "prod" },
    transport: searchTransport,
  });

  // 1. Real Go Search executes across edr (fresh, redacted), cloud (stale), firewall (down) -> partial + stale!
  const execOutcome = await controller.execute(searchCtx, { correlationId: "corr-live-1", queryVersion: "v1" });
  assert.equal(execOutcome.kind, "job");
  assert.equal(execOutcome.job.state, "partial");
  assert.equal(execOutcome.shellState.kind, "partial");
  assert.equal(execOutcome.shellState.stale, true);
  assert.equal(controller.getView().resultWindow.rows.length, 2, "both colliding ev-shared rows from edr & cloud survive!");

  // 2. Real Go Inspection on colliding { eventRef: "ev-shared", source: "edr" } -> masked payload + occurredAt/ingestedAt + no leaked secret!
  const journey = createEventInspectionJourney({ searchController: controller, transport: inspTransport });
  await assert.rejects(() => journey.open(searchCtx, "ev-shared"), /ambiguous-event-ref/);
  const opened = await journey.open(searchCtx, { eventRef: "ev-shared", source: "edr" });
  assert.equal(opened.kind, "inspected");
  assert.equal(opened.inspection.source.sourceRef, "edr");
  assert.equal(opened.inspection.raw.access, "allowed");
  assert.equal(opened.inspection.raw.text, "");
  assert.equal(opened.inspection.raw.masked, true);
  assert.ok(opened.inspection.occurredAt);
  assert.ok(opened.inspection.ingestedAt);
  assert.ok(!JSON.stringify(opened).includes("TOP-SECRET-VALUE"), "redacted field value must never leak");

  // 3. Real Go Inspection Action endpoints (INV-S12): field-copy + case-link + artifact-proposal + evidence-candidate!
  const baseReq = {
    tenantRef: "tenant-a", environmentRef: "prod", eventRef: "ev-shared",
    jobId: execOutcome.job.jobId, runId: execOutcome.job.runId,
    correlationId: "corr-live-1", sourceHint: "edr",
  };
  const copyOut = await actionsTransport.fieldCopy({ ...baseReq, field: "host" });
  assert.equal(copyOut.kind, "field-copy");
  assert.equal(copyOut.value, "wkst-edr-01");
  assert.equal(copyOut.sourceRef, "edr");

  const linkOut = await actionsTransport.caseLink({ ...baseReq, caseRef: "case-42", rationale: "Corroborates login" });
  assert.equal(linkOut.kind, "case-link-draft");
  assert.equal(linkOut.draft.auto_promoted, false);
  assert.equal(linkOut.draft.event_mutated, false);

  const artOut = await actionsTransport.artifactProposal({ ...baseReq, caseRef: "case-42", rationale: "Artifact proposal" });
  assert.equal(artOut.kind, "artifact-proposal-draft");
  assert.equal(artOut.draft.artifact_auto_created, false);

  const candOut = await actionsTransport.evidenceCandidate({ ...baseReq, caseRef: "case-42", rationale: "Evidence candidate" });
  assert.equal(candOut.kind, "evidence-candidate-draft");
  assert.equal(candOut.draft.qualified, false);
  assert.equal(candOut.draft.auto_promoted_to_evidence, false);

  // 4. Real Go Pivot succeeds while authorized, and carries returnContext.sourceRef!
  const pivOk = await journey.draftPivot("host", "wkst-edr-01");
  assert.equal(pivOk.kind, "inspected");
  assert.equal(pivOk.pivotDraft.returnContext.sourceRef, "edr");

  // 5. INV-S07 REAL LIVE REVOCATION WITHOUT CHANGING LOCAL SEARCH JOB:
  //    Revoke ONLY pivot permission first -> pivot fails, live re-auth succeeds -> Inspector stays safely open!
  await control({ action: "revoke-pivot" });
  const pivOnlyDenied = await journey.draftPivot("host", "wkst-edr-01");
  assert.equal(pivOnlyDenied.kind, "inspected");
  assert.equal(pivOnlyDenied.pivotStatus, "unavailable");
  assert.equal(pivOnlyDenied.pivotDraft, undefined);

  //    Now revoke read access to "edr" ON THE SERVER without touching the local Search controller/job!
  //    Attempt pivot -> server denies -> live transport.inspect re-auth fails -> MUST drop cached inspection immediately!
  await control({ action: "revoke-source", source: "edr" });
  const afterRevoke = await journey.draftPivot("host", "wkst-edr-01");
  assert.equal(afterRevoke.kind, "unavailable", "INV-S07: server revocation without local job change MUST NOT republish cached inspection!");
  assert.equal(afterRevoke.inspection, undefined);
  assert.equal(journey.getView().kind, "unavailable");
  assert.equal(journey.getView().inspection, undefined);

  // 6. Restore source & advance server clock past 15-minute execution TTL -> fetchResults returns expired state!
  await control({ action: "allow-source", source: "edr" });
  await control({ action: "allow-pivot" });
  await control({ action: "advance-clock", advanceMinutes: 20 });
  const expOutcome = await controller.fetchResults();
  assert.equal(expOutcome.kind, "job");
  assert.equal(expOutcome.shellState.kind, "expired");
  assert.equal(controller.getView().resultWindow, undefined);

  // 7. Codex P2: Real async execute dispatches background Go execution -> pollStatus reaches completed!
  const asyncTransport = createSearchHTTPTransport({ fetchImpl, asyncExecute: true });
  const asyncCtrl = createEventSearchController({
    expectedContext: { tenantId: "tenant-a", environmentId: "prod" },
    transport: asyncTransport,
  });
  const queued = await asyncCtrl.execute({ ...searchCtx, sources: ["edr"] }, { correlationId: "corr-async-1", queryVersion: "v1" });
  assert.equal(queued.job.state, "queued");
  let polled = await asyncCtrl.pollStatus();
  for (let i = 0; i < 40 && (polled.job.state === "queued" || polled.job.state === "running"); i += 1) {
    await new Promise((r) => setTimeout(r, 25));
    polled = await asyncCtrl.pollStatus();
  }
  assert.equal(polled.job.state, "completed", "Codex P2: async Go execute must dispatch and reach completed via pollStatus");
  assert.equal(polled.projections.length, 1);
  // Real server-side cancelJob on a cancellable job (verified on mock async transport below; live server completed fast).
  const cancelTransport = createSearchHTTPTransport({
    fetchImpl: async (url) => {
      if (url === "/investigate/event-search/execute") {
        return new Response(JSON.stringify({
          kind: "search-job", jobId: "job-can-1", runId: "run-can-1", state: "queued", functionalState: "queued",
          tenantRef: "tenant-a", environmentRef: "prod", timeStart: searchCtx.from, timeEnd: searchCtx.to,
          sources: ["edr"], correlationId: "corr-can-1", queryVersion: "v1", resultRefs: [], failedSources: [],
        }), { status: 200, headers: { "content-type": "application/json" } });
      }
      if (url === "/investigate/event-search/cancel") {
        return new Response(JSON.stringify({
          kind: "search-job", jobId: "job-can-1", runId: "run-can-1", state: "cancelled", functionalState: "cancelled",
          tenantRef: "tenant-a", environmentRef: "prod", timeStart: searchCtx.from, timeEnd: searchCtx.to,
          sources: ["edr"], correlationId: "corr-can-1", queryVersion: "v1", resultRefs: [], failedSources: [],
        }), { status: 200, headers: { "content-type": "application/json" } });
      }
      return new Response("{}", { status: 404, headers: { "content-type": "application/json" } });
    },
    asyncExecute: true,
  });
  const cancelCtrl = createEventSearchController({
    expectedContext: { tenantId: "tenant-a", environmentId: "prod" },
    transport: cancelTransport,
  });
  const qCan = await cancelCtrl.execute({ ...searchCtx, sources: ["edr"] }, { correlationId: "corr-can-1", queryVersion: "v1" });
  assert.equal(qCan.job.state, "queued");
  const serverCancelled = await cancelCtrl.cancelJob();
  assert.equal(serverCancelled.job.state, "cancelled");
});

test("search-http transport fail-closed abort, HTTP status, oversized, and malformed body guards", async () => {
  const { createSearchHTTPTransport, createInspectionActionsHTTPTransport } = await import("./search-http.mjs");
  const req = {
    tenantRef: "tenant-a", environmentRef: "prod",
    timeStart: "2026-12-21T10:00:00Z", timeEnd: "2026-12-21T11:00:00Z",
    sources: ["edr"], queryText: "action=login", queryVersion: "v1", correlationId: "corr-err-1",
  };
  const makeResp = (status, bodyStr, headersMap = { "content-type": "application/json" }) => ({
    status,
    redirected: false,
    type: "basic",
    headers: { get: (k) => headersMap[k.toLowerCase()] ?? null },
    body: bodyStr === null ? null : {
      getReader() {
        let sent = false;
        const encoded = new TextEncoder().encode(bodyStr);
        return {
          async read() {
            if (sent) return { done: true, value: undefined };
            sent = true;
            return { done: false, value: encoded };
          },
          async cancel() {},
          releaseLock() {},
        };
      },
    },
  });

  // AbortError -> code "aborted"; generic network error -> code "transport".
  const abortT = createSearchHTTPTransport({
    fetchImpl: async () => { const e = new Error("aborted"); e.name = "AbortError"; throw e; },
  });
  await assert.rejects(() => abortT.execute(req, {}), (e) => e.code === "aborted");
  const netT = createSearchHTTPTransport({ fetchImpl: async () => { throw new Error("ECONNRESET"); } });
  await assert.rejects(() => netT.execute(req, {}), (e) => e.code === "transport");

  // Status mapping: 401 -> revoked, 404 -> not-found-or-denied, 409 -> conflict, 410 -> expired, 500 -> transport.
  for (const [status, wantCode] of [[401, "revoked"], [404, "not-found-or-denied"], [409, "conflict"], [410, "expired"], [500, "transport"]]) {
    const stT = createSearchHTTPTransport({ fetchImpl: async () => makeResp(status, "{}") });
    await assert.rejects(() => stT.execute(req, {}), (e) => e.code === wantCode && e.status === status);
  }
  // Oversized Content-Length, missing body reader, invalid JSON body all fail closed with code "transport".
  const bigT = createSearchHTTPTransport({
    fetchImpl: async () => makeResp(200, "{}", { "content-type": "application/json", "content-length": "99999999" }),
  });
  await assert.rejects(() => bigT.execute(req, {}), (e) => e.code === "transport");
  const noBodyT = createSearchHTTPTransport({ fetchImpl: async () => makeResp(200, null) });
  await assert.rejects(() => noBodyT.execute(req, {}), (e) => e.code === "transport");
  const badJsonT = createSearchHTTPTransport({ fetchImpl: async () => makeResp(200, "{not-json") });
  await assert.rejects(() => badJsonT.execute(req, {}), (e) => e.code === "transport");
  // Actions transport also rejects non-OK status fail-closed.
  const actDeny = createInspectionActionsHTTPTransport({ fetchImpl: async () => makeResp(403, "{}") });
  await assert.rejects(() => actDeny.fieldCopy({ tenantRef: "tenant-a", environmentRef: "prod", eventRef: "ev-1", jobId: "j1", runId: "r1", correlationId: "c1", sourceHint: "edr", field: "host" }), (e) => e.code === "revoked");

  // P1-04 & R2-P2-01: HTTP 206 partial-read results (incomplete: true, missingResultCount, readFailures) MUST render
  // shellState.kind === "partial" AND >24-field / empty / multiline / unsafe-key ("http/method", "user name",
  // "constructor", "prototype", duplicate trimmed) Go fields MUST sanitize cleanly without crashing normalizeSummary!
  const wideFields = Object.assign(Object.create(null), {
    empty: "",
    multiline: "line1\nline2\tval",
    "http/method": "GET",
    "user name": "alice",
    constructor: "bad",
    prototype: "bad",
    __proto__: "bad",
    host: "ws-1",
    " host ": "ws-1-dup",
  });
  for (let i = 0; i < 30; i += 1) {
    wideFields[`f_${String(i).padStart(2, "0")}`] = `val-${i}`;
  }
  const partial206Fetch = async (url) => {
    if (url === "/investigate/event-search/execute") {
      return makeResp(200, JSON.stringify({
        kind: "search-job", jobId: "job-206", runId: "run-206", state: "completed", functionalState: "completed",
        tenantRef: "tenant-a", environmentRef: "prod", timeStart: req.timeStart, timeEnd: req.timeEnd,
        sources: ["edr"], correlationId: "corr-206", queryVersion: "v1",
        resultRefs: [{ source: "edr", ref: "ev-1" }], failedSources: [],
        sourceFreshness: [{ source: "edr", status: "fresh", available: true, stale: false, checkedAt: "2026-12-21T10:59:00Z" }],
        totalMatches: 1,
      }));
    }
    if (url === "/investigate/event-search/results") {
      return makeResp(206, JSON.stringify({
        kind: "search-results", jobId: "job-206", runId: "run-206", jobState: "completed", functionalState: "partial",
        expired: false, incomplete: true, missingResultCount: 1,
        readFailures: [{ source: "edr", eventRef: "ev-2", kind: "not_found", code: "event-not-found" }],
        totalMatches: 1, offset: 0, limit: 50,
        rows: [{
          tenantRef: "tenant-a", environmentRef: "prod", eventRef: "ev-1", source: "edr",
          occurredAt: "2026-12-21T10:30:00Z", ingestedAt: "2026-12-21T10:31:00Z", fields: wideFields,
        }],
        aggregations: [], failedSources: [],
        sourceFreshness: [{ source: "edr", status: "fresh", available: true, stale: false, checkedAt: "2026-12-21T10:59:00Z" }],
      }));
    }
    return makeResp(404, "{}");
  };
  const ctrl206 = createEventSearchController({
    expectedContext: { tenantId: "tenant-a", environmentId: "prod" },
    transport: createSearchHTTPTransport({ fetchImpl: partial206Fetch }),
  });
  const out206 = await ctrl206.execute(
    { tenantId: "tenant-a", environmentId: "prod", from: req.timeStart, to: req.timeEnd, sources: ["edr"], query: "action=login" },
    { correlationId: "corr-206", queryVersion: "v1" },
  );
  assert.equal(out206.shellState.kind, "partial", "P1-04: HTTP 206 incomplete results must surface partial shellState");
  assert.equal(out206.job.incomplete, true);
  assert.equal(out206.job.missingResultCount, 1);
  assert.equal(out206.projections.length, 1);
  assert.equal(Object.keys(out206.projections[0].summary).length, 24);
  assert.equal(out206.projections[0].summary.empty, undefined);
  assert.equal(Object.hasOwn(out206.projections[0].summary, "http/method"), false);
  assert.equal(Object.hasOwn(out206.projections[0].summary, "user name"), false);
  assert.equal(Object.hasOwn(out206.projections[0].summary, "constructor"), false);
  assert.equal(Object.hasOwn(out206.projections[0].summary, "prototype"), false);
  assert.equal(Object.hasOwn(out206.projections[0].summary, "__proto__"), false);

  // P2-02: Bare renderer.setSelected("ev-shared") on colliding sources MUST select NEITHER row;
  // composite { source, ref } selects ONLY the exact matching row!
  const createFakeEl = (tag) => {
    const el = {
      tagName: tag,
      attributes: Object.create(null),
      children: [],
      parent: undefined,
      textContent: "",
      scrollTop: 0,
      setAttribute(k, v) { this.attributes[k] = String(v); },
      getAttribute(k) { return this.attributes[k]; },
      addEventListener() {},
      focus() { this.focused = true; },
      append(...nodes) {
        for (const n of nodes) {
          if (n.parent) {
            const idx = n.parent.children.indexOf(n);
            if (idx >= 0) n.parent.children.splice(idx, 1);
          }
          n.parent = this;
          this.children.push(n);
        }
      },
      remove() {
        if (!this.parent) return;
        const idx = this.parent.children.indexOf(this);
        if (idx >= 0) this.parent.children.splice(idx, 1);
        this.parent = undefined;
      },
    };
    return el;
  };
  const doc = { createElement: (tag) => createFakeEl(tag) };
  const mount = doc.createElement("div");
  const renderer = createResultRenderer(doc, mount, { selectedRef: "ev-shared" });
  const win = createResultWindow([
    { ref: "ev-shared", source: "edr", tenantRef: "tenant-a", environmentRef: "prod", eventTime: "2026-12-21T10:10:00Z", summary: { host: "h1" } },
    { ref: "ev-shared", source: "cloud", tenantRef: "tenant-a", environmentRef: "prod", eventTime: "2026-12-21T10:11:00Z", summary: { host: "h2" } },
  ], { size: 10 });
  renderer.render(win);
  assert.equal(renderer.getRowNode({ source: "edr", ref: "ev-shared" }).getAttribute("aria-selected"), "false");
  assert.equal(renderer.getRowNode({ source: "cloud", ref: "ev-shared" }).getAttribute("aria-selected"), "false");
  renderer.setSelected("ev-shared");
  assert.equal(renderer.getRowNode({ source: "edr", ref: "ev-shared" }).getAttribute("aria-selected"), "false");
  assert.equal(renderer.getRowNode({ source: "cloud", ref: "ev-shared" }).getAttribute("aria-selected"), "false");
  renderer.setSelected({ source: "edr", ref: "ev-shared" });
  assert.equal(renderer.getRowNode({ source: "edr", ref: "ev-shared" }).getAttribute("aria-selected"), "true");
  assert.equal(renderer.getRowNode({ source: "cloud", ref: "ev-shared" }).getAttribute("aria-selected"), "false");

  // P2-02: Inspection journey MUST reject opening OR returning/pivoting when search shellState is "expired"!
  const expRow = { ref: "ev-exp", source: "edr", eventTime: "2026-12-21T10:10:00.000Z", summary: { host: "h1" } };
  const expWin = createResultWindow([expRow], { size: 10 });
  const expFrom = "2026-12-21T10:00:00.000Z";
  const expTo = "2026-12-21T11:00:00.000Z";
  let mockShellKind = "expired";
  const mockSearchCtrl = {
    getView: () => ({
      job: {
        jobId: "job-exp", runId: "run-exp", correlationId: "corr-exp",
        tenantRef: "tenant-a", environmentRef: "prod",
        timeStart: expFrom, timeEnd: expTo, queryVersion: "v1", sources: ["edr"],
      },
      resultWindow: expWin,
      shellState: { kind: mockShellKind },
    }),
  };
  const expJourney = createEventInspectionJourney({
    searchController: mockSearchCtrl,
    transport: {
      inspect: async () => ({
        kind: "inspection", eventRef: "ev-exp", tenantRef: "tenant-a", environmentRef: "prod",
        correlationId: "corr-exp", state: "available",
        source: { sourceRef: "edr", dataSourceRef: "edr-ds" },
        parser: { parserRef: "p1", version: "1", status: "ok" },
        sourceFields: { host: "h1" }, normalizedFields: {},
        raw: { access: "denied" }, rendered: { access: "allowed", text: "host=h1" },
      }),
      draftPivot: async () => ({ kind: "pivot-draft", query: "host=h1" }),
    },
  });
  const searchScope = {
    tenantId: "tenant-a", environmentId: "prod",
    from: expFrom, to: expTo, sources: ["edr"], query: "action=login",
  };
  await assert.rejects(
    () => expJourney.open(searchScope, { ref: "ev-exp", source: "edr" }),
    (err) => err.code === "not-authorized-result",
    "P2-02: open() must reject when search shellState is expired",
  );
  mockShellKind = "results";
  const openOk = await expJourney.open(searchScope, { ref: "ev-exp", source: "edr" });
  assert.equal(openOk.kind, "inspected");
  mockShellKind = "expired";
  await assert.rejects(
    () => expJourney.draftPivot("host", "h1"),
    (err) => err.code === "pivot-not-available",
    "P2-02: draftPivot() must fail closed once search shellState becomes expired",
  );

  // Codex P2: Multi-page server results (150 matches across pageSize=100) MUST hydrate all pages
  // AND preserve exact totalMatches/offset/limit/hasMore (and flag truncation when page cap hit)!
  const all150Rows = Array.from({ length: 150 }, (_, idx) => ({
    tenantRef: "tenant-a", environmentRef: "prod", eventRef: `ev-p-${String(idx).padStart(3, "0")}`, source: "edr",
    occurredAt: "2026-12-21T10:30:00Z", ingestedAt: "2026-12-21T10:31:00Z", fields: { host: `h-${idx}` },
  }));
  const pagedFetch = async (url, init) => {
    if (url === "/investigate/event-search/execute") {
      return makeResp(200, JSON.stringify({
        kind: "search-job", jobId: "job-150", runId: "run-150", state: "completed", functionalState: "completed",
        tenantRef: "tenant-a", environmentRef: "prod", timeStart: req.timeStart, timeEnd: req.timeEnd,
        sources: ["edr"], correlationId: "corr-150", queryVersion: "v1",
        resultRefs: all150Rows.map((r) => ({ source: r.source, ref: r.eventRef })), failedSources: [],
        sourceFreshness: [{ source: "edr", status: "fresh", available: true, stale: false, checkedAt: "2026-12-21T10:59:00Z" }],
        totalMatches: 150,
      }));
    }
    if (url === "/investigate/event-search/results") {
      const body = JSON.parse(init.body);
      const off = body.offset ?? 0;
      const lim = body.limit ?? 100;
      return makeResp(200, JSON.stringify({
        kind: "search-results", jobId: "job-150", runId: "run-150", jobState: "completed", functionalState: "completed",
        expired: false, incomplete: false, missingResultCount: 0, readFailures: [],
        totalMatches: 150, offset: off, limit: lim,
        rows: all150Rows.slice(off, off + lim),
        aggregations: [], failedSources: [],
        sourceFreshness: [{ source: "edr", status: "fresh", available: true, stale: false, checkedAt: "2026-12-21T10:59:00Z" }],
      }));
    }
    return makeResp(404, "{}");
  };
  const ctrl150 = createEventSearchController({
    expectedContext: { tenantId: "tenant-a", environmentId: "prod" },
    transport: createSearchHTTPTransport({ fetchImpl: pagedFetch, pageSize: 100 }),
  });
  const out150 = await ctrl150.execute(
    { tenantId: "tenant-a", environmentId: "prod", from: req.timeStart, to: req.timeEnd, sources: ["edr"], query: "action=login" },
    { correlationId: "corr-150", queryVersion: "v1" },
  );
  assert.equal(out150.shellState, null);
  assert.equal(out150.job.state, "completed");
  assert.equal(out150.projections.length, 150, "Codex P2: all 150 rows across 2 pages must be hydrated");
  assert.equal(ctrl150.getView().resultWindow.total, 150);
  assert.equal(out150.job.totalMatches, 150);
  assert.equal(out150.job.hasMore, false);

  // When capped to 1 page (100 of 150), frontend MUST NOT report complete: marks hasMore/incomplete/partial!
  const ctrlCapped = createEventSearchController({
    expectedContext: { tenantId: "tenant-a", environmentId: "prod" },
    transport: createSearchHTTPTransport({ fetchImpl: pagedFetch, pageSize: 100, maxHydratedPages: 1 }),
  });
  const outCapped = await ctrlCapped.execute(
    { tenantId: "tenant-a", environmentId: "prod", from: req.timeStart, to: req.timeEnd, sources: ["edr"], query: "action=login" },
    { correlationId: "corr-150", queryVersion: "v1" },
  );
  assert.equal(outCapped.shellState.kind, "partial", "Codex P2: truncated multi-page result must surface partial shellState");
  assert.equal(outCapped.projections.length, 100);
  assert.equal(outCapped.job.totalMatches, 150);
  assert.equal(outCapped.job.hasMore, true);
  assert.equal(outCapped.job.incomplete, true);
  assert.equal(outCapped.job.missingResultCount, 50);
});
