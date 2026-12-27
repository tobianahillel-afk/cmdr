import assert from "node:assert/strict";
import test from "node:test";

import {
  IntegrationValidationError,
  createEventSearchController,
  createExecutionRequest,
  normalizeTransportOutcome,
} from "./integration.mjs";
import {
  InspectionJourneyError,
  createEventInspectionJourney,
  normalizeInspection,
  renderEventInspection,
} from "./inspection.mjs";
import {
  SearchHTTPTransportError,
  createSearchHTTPTransport,
} from "./search-http.mjs";
import { createShellModel, renderEventSearchShell } from "./shell.mjs";
import * as stateMod from "./state.mjs";

const CONTEXT = Object.freeze({
  tenantId: "tenant-a",
  environmentId: "prod",
  from: "2026-12-21T10:00:00Z",
  to: "2026-12-21T11:00:00Z",
  sources: ["edr", "cloud"],
  query: "action=login",
});

function makeJob(overrides = {}) {
  return {
    kind: "job",
    jobId: "job-1",
    runId: "run-1",
    state: "completed",
    tenantRef: "tenant-a",
    environmentRef: "prod",
    timeStart: "2026-12-21T10:00:00.000Z",
    timeEnd: "2026-12-21T11:00:00.000Z",
    sources: ["cloud", "edr"],
    correlationId: "corr-1",
    queryVersion: "v1",
    resultRefs: [{ source: "edr", ref: "ev-secret-1" }],
    failedSources: [],
    projections: [{
      ref: "ev-secret-1",
      source: "edr",
      tenantRef: "tenant-a",
      environmentRef: "prod",
      eventTime: "2026-12-21T10:30:00Z",
      summary: { host: "wkst-secret-01" },
    }],
    ...overrides,
  };
}

function makeInspection(overrides = {}) {
  return {
    kind: "inspection",
    tenantRef: "tenant-a",
    environmentRef: "prod",
    eventRef: "ev-secret-1",
    correlationId: "corr-1",
    state: "available",
    source: { sourceRef: "edr", dataSourceRef: "ds-edr" },
    parser: { parserRef: "p-edr", version: "1.0", status: "ok" },
    sourceFields: { host: "wkst-secret-01", "sensitive.token": "SENSITIVE-TOKEN-999" },
    normalizedFields: { "host.name": "wkst-secret-01" },
    rawDerivedSensitive: { "raw.secret": "RAW-SECRET-XYZ" },
    missingFields: [],
    enrichments: [],
    raw: { access: "allowed", text: "RAW-PAYLOAD-SECRET-888" },
    rendered: { access: "allowed", text: "rendered login event" },
    ...overrides,
  };
}

class FakeElement {
  constructor(tag) {
    this.tagName = String(tag).toLowerCase();
    this.attributes = Object.create(null);
    this.children = [];
    this.textContent = "";
    this.value = "";
    this.disabled = false;
    this.handlers = Object.create(null);
  }
  setAttribute(name, value) { this.attributes[name] = String(value); }
  append(...nodes) { this.children.push(...nodes); }
  replaceChildren(...nodes) { this.children = [...nodes]; }
  addEventListener(type, fn) {
    if (!this.handlers[type]) this.handlers[type] = [];
    this.handlers[type].push(fn);
  }
}

class FakeDocument {
  createElement(tag) { return new FakeElement(tag); }
}

function walk(node, pred, out = []) {
  if (pred(node)) out.push(node);
  for (const child of node.children ?? []) walk(child, pred, out);
  return out;
}

function allText(node) {
  return walk(node, () => true).map((n) => n.textContent).join("\n");
}

// ============================================================================
// A01: Search result retention after revocation across all 5 Search operations
// ============================================================================

test("A01: re-executing same Search intent after 401/403/404/410 revocation scrubs prior protected results and job metadata", async () => {
  const cases = [
    { label: "401-session-revoked", err: new SearchHTTPTransportError("revoked", 401), wantShell: "permission-denied" },
    { label: "403-permission-revoked", err: new SearchHTTPTransportError("revoked", 403), wantShell: "permission-denied" },
    { label: "404-ambiguous-denial", err: new SearchHTTPTransportError("not-found-or-denied", 404), wantShell: "error" },
    { label: "410-expired-results", err: new SearchHTTPTransportError("expired", 410), wantShell: "expired" },
  ];
  for (const tc of cases) {
    let call = 0;
    const published = [];
    const ctrl = createEventSearchController({
      expectedContext: { tenantId: "tenant-a", environmentId: "prod" },
      onView: (v) => published.push(v),
      transport: {
        async execute(req) {
          call += 1;
          if (call === 1) {
            return makeJob({ correlationId: req.correlationId, queryVersion: req.queryVersion });
          }
          throw tc.err;
        },
        async retry() { throw tc.err; },
      },
    });
    await ctrl.execute(CONTEXT, { correlationId: "corr-1", queryVersion: "v1" });
    assert.equal(ctrl.getView().resultWindow.rows[0].ref, "ev-secret-1");

    // Re-run identical intent after authorization revocation -> MUST scrub all protected rows & job metadata!
    const denied = await ctrl.execute(CONTEXT, { correlationId: "corr-2", queryVersion: "v1" });
    const view = ctrl.getView();
    assert.equal(view.shellState.kind, tc.wantShell, `${tc.label}: unexpected shellState`);
    assert.equal(view.resultWindow, undefined, `${tc.label}: protected resultWindow MUST be cleared after revocation`);
    assert.equal(view.job, undefined, `${tc.label}: protected job metadata MUST be cleared after revocation`);
    assert.equal(JSON.stringify(view).includes("ev-secret-1"), false, `${tc.label}: leaked eventRef`);
    assert.equal(JSON.stringify(view).includes("wkst-secret-01"), false, `${tc.label}: leaked summary`);
    assert.equal(published.at(-1), view);
    assert.notEqual(denied.kind, "job");
    // Cannot retry revoked job afterward!
    await assert.rejects(() => ctrl.retry(), IntegrationValidationError);
  }
});

test("A01: revocation during retry, pollStatus, fetchResults, and cancelJob fails closed with zero retained protected data", async () => {
  // 1. retry revocation (403)
  let execCalls = 0;
  const retryCtrl = createEventSearchController({
    expectedContext: { tenantId: "tenant-a", environmentId: "prod" },
    transport: {
      async execute(req) {
        execCalls += 1;
        return makeJob({ correlationId: req.correlationId, queryVersion: req.queryVersion });
      },
      async retry() { throw new SearchHTTPTransportError("revoked", 403); },
    },
  });
  await retryCtrl.execute(CONTEXT, { correlationId: "corr-r1", queryVersion: "v1" });
  assert.equal(execCalls, 1);
  await retryCtrl.retry();
  assert.equal(retryCtrl.getView().shellState.kind, "permission-denied");
  assert.equal(retryCtrl.getView().resultWindow, undefined);
  assert.equal(retryCtrl.getView().job, undefined);

  // 2. fetchResults revocation (404 ambiguous)
  const resultsCtrl = createEventSearchController({
    expectedContext: { tenantId: "tenant-a", environmentId: "prod" },
    transport: {
      async execute(req) {
        return makeJob({ correlationId: req.correlationId, queryVersion: req.queryVersion });
      },
      async retry() { throw new Error("unused"); },
      async results() { throw new SearchHTTPTransportError("not-found-or-denied", 404); },
    },
  });
  await resultsCtrl.execute(CONTEXT, { correlationId: "corr-res1", queryVersion: "v1" });
  await resultsCtrl.fetchResults({ offset: 0, limit: 10 });
  assert.equal(resultsCtrl.getView().shellState.kind, "error");
  assert.equal(resultsCtrl.getView().resultWindow, undefined);
  assert.equal(resultsCtrl.getView().job, undefined, "fetchResults 404 must clear job metadata");

  // 3. pollStatus & cancelJob revocation (401/403)
  for (const op of ["status", "cancel"]) {
    const asyncCtrl = createEventSearchController({
      expectedContext: { tenantId: "tenant-a", environmentId: "prod" },
      transport: {
        async execute(req) {
          return makeJob({
            state: "running",
            correlationId: req.correlationId,
            queryVersion: req.queryVersion,
            resultRefs: [],
            projections: [],
          });
        },
        async retry() { throw new Error("unused"); },
        async status() { throw new SearchHTTPTransportError("revoked", 401); },
        async cancel() { throw new SearchHTTPTransportError("revoked", 403); },
      },
    });
    await asyncCtrl.execute(CONTEXT, { correlationId: `corr-${op}`, queryVersion: "v1" });
    assert.equal(asyncCtrl.getView().job.jobId, "job-1");
    if (op === "status") {
      await asyncCtrl.pollStatus();
    } else {
      await asyncCtrl.cancelJob();
    }
    assert.equal(asyncCtrl.getView().shellState.kind, "permission-denied", `${op}: expected permission-denied`);
    assert.equal(asyncCtrl.getView().resultWindow, undefined, `${op}: resultWindow must be cleared`);
    assert.equal(asyncCtrl.getView().job, undefined, `${op}: job metadata must be cleared`);
  }
});

test("A01: technical 503 error drops results unless authorizationVerified is demonstrably true, and single-source revocation clears revoked source", async () => {
  let step = 0;
  const ctrl = createEventSearchController({
    expectedContext: { tenantId: "tenant-a", environmentId: "prod" },
    transport: {
      async execute(req) {
        step += 1;
        if (step === 1) {
          return makeJob({ correlationId: req.correlationId, queryVersion: req.queryVersion });
        }
        if (step === 2) {
          const verified503 = new SearchHTTPTransportError("transport", 503);
          verified503.authorizationVerified = true;
          throw verified503;
        }
        // Step 3: unverified 503 (cannot prove authorization still holds!) -> MUST fail closed!
        throw new SearchHTTPTransportError("transport", 503);
      },
      async retry() { throw new Error("unused"); },
    },
  });
  await ctrl.execute(CONTEXT, { correlationId: "corr-t1", queryVersion: "v1" });
  // Demonstrably authorized technical transient 503 may keep same-intent authorized window:
  await ctrl.execute(CONTEXT, { correlationId: "corr-t2", queryVersion: "v1" });
  assert.equal(ctrl.getView().shellState.kind, "error");
  assert.equal(ctrl.getView().resultWindow.rows[0].ref, "ev-secret-1");
  // Unverified 503 MUST NOT retain protected rows:
  await ctrl.execute(CONTEXT, { correlationId: "corr-t3", queryVersion: "v1" });
  assert.equal(ctrl.getView().shellState.kind, "error");
  assert.equal(ctrl.getView().resultWindow, undefined);
  assert.equal(ctrl.getView().job, undefined);
});

test("A01: revocation during async in-flight execute prevents stale job publication and purges search-http cache", async () => {
  let fetchStep = 0;
  const fetchImpl = async (url) => {
    fetchStep += 1;
    if (fetchStep === 1 && url === "/investigate/event-search/execute") {
      return new Response(JSON.stringify({
        kind: "search-job", jobId: "job-http-1", runId: "run-http-1", state: "completed", functionalState: "completed",
        tenantRef: "tenant-a", environmentRef: "prod", timeStart: CONTEXT.from, timeEnd: CONTEXT.to,
        sources: ["cloud", "edr"], correlationId: "corr-h1", queryVersion: "v1",
        resultRefs: [{ source: "edr", ref: "ev-secret-1" }], failedSources: [],
        sourceFreshness: [{ source: "edr", status: "fresh", available: true, stale: false, checkedAt: "2026-12-21T10:59:00Z" }],
        totalMatches: 1,
      }), { status: 200, headers: { "content-type": "application/json" } });
    }
    if (fetchStep === 2 && url === "/investigate/event-search/results") {
      return new Response(JSON.stringify({
        kind: "search-results", jobId: "job-http-1", runId: "run-http-1", jobState: "completed", functionalState: "completed",
        expired: false, incomplete: false, missingResultCount: 0, readFailures: [],
        totalMatches: 1, offset: 0, limit: 100,
        rows: [{
          tenantRef: "tenant-a", environmentRef: "prod", eventRef: "ev-secret-1", source: "edr",
          occurredAt: "2026-12-21T10:30:00Z", ingestedAt: "2026-12-21T10:31:00Z", fields: { host: "wkst-secret-01" },
        }],
        aggregations: [], failedSources: [],
        sourceFreshness: [{ source: "edr", status: "fresh", available: true, stale: false, checkedAt: "2026-12-21T10:59:00Z" }],
      }), { status: 200, headers: { "content-type": "application/json" } });
    }
    // Subsequent call: authorization revoked!
    return new Response(JSON.stringify({ error: "request-unavailable" }), {
      status: 403, headers: { "content-type": "application/json" },
    });
  };
  const httpTransport = createSearchHTTPTransport({ fetchImpl });
  const ctrl = createEventSearchController({
    expectedContext: { tenantId: "tenant-a", environmentId: "prod" },
    transport: httpTransport,
  });
  await ctrl.execute(CONTEXT, { correlationId: "corr-h1", queryVersion: "v1" });
  assert.equal(ctrl.getView().resultWindow.rows[0].ref, "ev-secret-1");

  await ctrl.execute(CONTEXT, { correlationId: "corr-h2", queryVersion: "v1" });
  assert.equal(ctrl.getView().shellState.kind, "permission-denied");
  assert.equal(ctrl.getView().resultWindow, undefined);
  assert.equal(ctrl.getView().job, undefined);
});

// ============================================================================
// A02: Inspection action / pivot success MUST re-authorize & refresh projection
// ============================================================================

test("A02: succeeding ordinary inspection action (fieldCopy, caseLink, artifact, evidence, pivot) after raw/sensitive downgrade drops revoked raw & sensitive fields from state and DOM", async () => {
  const ctrl = createEventSearchController({
    expectedContext: { tenantId: "tenant-a", environmentId: "prod" },
    transport: {
      async execute(req) {
        return makeJob({ correlationId: req.correlationId, queryVersion: req.queryVersion });
      },
      async retry() { throw new Error("unused"); },
    },
  });
  await ctrl.execute(CONTEXT, { correlationId: "corr-1", queryVersion: "v1" });

  let rawRevoked = false;
  let sensitiveFieldRevoked = false;
  let fullAccessRevoked = false;

  const baseDraft = {
    draft_id: "d-1", tenant_ref: "tenant-a", environment_ref: "prod", case_ref: "case-42",
    event_ref: "ev-secret-1", source_ref: "edr", data_source_ref: "ds-edr", actor_ref: "alice",
    rationale: "ordinary action", correlation_id: "corr-1", prepared_at: "2026-12-21T10:40:00Z",
    expires_at: "2026-12-21T10:55:00Z", payload_digest: "sha256:abc", event_mutated: false,
  };

  const journey = createEventInspectionJourney({
    searchController: ctrl,
    transport: {
      async inspect() {
        if (fullAccessRevoked) {
          return { kind: "permission-denied" };
        }
        return makeInspection({
          state: (rawRevoked || sensitiveFieldRevoked) ? "restricted" : "available",
          sourceFields: sensitiveFieldRevoked
            ? { host: "wkst-secret-01" }
            : { host: "wkst-secret-01", "sensitive.token": "SENSITIVE-TOKEN-999" },
          rawDerivedSensitive: rawRevoked ? {} : { "raw.secret": "RAW-SECRET-XYZ" },
          raw: rawRevoked ? { access: "denied" } : { access: "allowed", text: "RAW-PAYLOAD-SECRET-888" },
        });
      },
      async draftPivot(req) {
        return {
          kind: "pivot-draft", targetCapability: "CAP-INV-002", auditRequired: true,
          tenantRef: req.tenantRef, environmentRef: req.environmentRef, eventRef: req.eventRef,
          correlationId: req.correlationId, jobId: req.jobId, runId: req.runId,
          timeRange: { start: req.timeStart, end: req.timeEnd },
          field: req.field, value: req.value, fieldOrigin: "source",
          sourceRef: "edr", dataSourceRef: "ds-edr",
          returnContext: {
            origin: "event-search", tenantRef: req.tenantRef, environmentRef: req.environmentRef,
            sourceRef: "edr", eventRef: req.eventRef, correlationId: req.correlationId,
          },
        };
      },
    },
    actionsTransport: {
      async fieldCopy(req) {
        return {
          kind: "field-copy", tenantRef: req.tenantRef, environmentRef: req.environmentRef,
          sourceRef: "edr", eventRef: req.eventRef, correlationId: req.correlationId,
          actorRef: "alice", field: req.field, value: req.field === "host" ? "wkst-secret-01" : "SENSITIVE-TOKEN-999",
          fieldOrigin: "source", classification: "ordinary", eventMutated: false, auditRequired: true,
        };
      },
      async caseLink() {
        return { kind: "case-link-draft", auditRequired: true, draft: { ...baseDraft, auto_promoted: false, open014_ref_only: true } };
      },
      async artifactProposal() {
        return { kind: "artifact-proposal-draft", auditRequired: true, draft: { ...baseDraft, artifact_auto_created: false, open014_reference_only: true } };
      },
      async evidenceCandidate() {
        return {
          kind: "evidence-candidate-draft", auditRequired: true,
          draft: { ...baseDraft, qualified: false, auto_promoted_to_evidence: false, requires_cap_inv_107: true, provenance_checklist: ["source"] },
        };
      },
    },
  });

  // 1. Open with full raw + sensitive access -> visible initially!
  const opened = await journey.open(CONTEXT, { eventRef: "ev-secret-1", source: "edr" });
  assert.equal(opened.inspection.raw.text, "RAW-PAYLOAD-SECRET-888");
  assert.equal(opened.inspection.sourceFields["sensitive.token"], "SENSITIVE-TOKEN-999");

  // Copy sensitive.token while allowed -> stored in lastFieldCopy.
  const copiedSens = await journey.copyField("sensitive.token");
  assert.equal(copiedSens.lastFieldCopy.value, "SENSITIVE-TOKEN-999");

  // 2. Server revokes raw access AND sensitive.token, while ordinary field "host" and case-link remain allowed!
  rawRevoked = true;
  sensitiveFieldRevoked = true;

  // Ordinary fieldCopy("host") SUCCEEDS -> MUST NOT republish stale raw payload, rawDerivedSensitive, sensitive.token, OR prior sensitive lastFieldCopy!
  const afterCopy = await journey.copyField("host");
  assert.equal(afterCopy.kind, "inspected");
  assert.equal(afterCopy.inspection.raw.access, "denied");
  assert.equal(afterCopy.inspection.raw.text, undefined);
  assert.equal(afterCopy.inspection.sourceFields["sensitive.token"], undefined);
  assert.equal(JSON.stringify(afterCopy).includes("RAW-PAYLOAD-SECRET-888"), false, "A02: revoked raw payload leaked after successful fieldCopy");
  assert.equal(JSON.stringify(afterCopy).includes("RAW-SECRET-XYZ"), false, "A02: revoked rawDerivedSensitive leaked after successful fieldCopy");
  assert.equal(JSON.stringify(afterCopy).includes("SENSITIVE-TOKEN-999"), false, "A02: revoked sensitive field leaked after successful fieldCopy");

  // Verify DOM rendering after downgrade contains ZERO revoked secrets!
  const doc = new FakeDocument();
  const mount = new FakeElement("div");
  renderEventInspection(doc, mount, afterCopy);
  const domText = allText(mount);
  assert.equal(domText.includes("RAW-PAYLOAD-SECRET-888"), false);
  assert.equal(domText.includes("RAW-SECRET-XYZ"), false);
  assert.equal(domText.includes("SENSITIVE-TOKEN-999"), false);

  // 3. Test pivot, caseLink, artifactProposal, evidenceCandidate after downgrade & full revocation!
  const afterPivot = await journey.draftPivot("host", "wkst-secret-01");
  assert.equal(afterPivot.kind, "inspected");
  assert.equal(afterPivot.inspection.raw.access, "denied");

  const afterLink = await journey.proposeCaseLink("case-42", "still allowed");
  assert.equal(afterLink.kind, "inspected");
  assert.equal(afterLink.inspection.raw.access, "denied");

  const afterArt = await journey.proposeArtifact("case-42", "still allowed");
  assert.equal(afterArt.kind, "inspected");
  assert.equal(afterArt.inspection.raw.access, "denied");

  const afterEv = await journey.proposeEvidenceCandidate("case-42", "still allowed");
  assert.equal(afterEv.kind, "inspected");
  assert.equal(afterEv.inspection.raw.access, "denied");

  // 4. Now revoke full inspection access while action endpoint still returned 200 -> re-auth MUST fail closed to unavailable!
  fullAccessRevoked = true;
  const revokedView = await journey.proposeCaseLink("case-42", "action raced full revocation");
  assert.equal(revokedView.kind, "unavailable");
  assert.equal(revokedView.inspection, undefined);
  assert.equal(journey.getView().kind, "unavailable");
});

// ============================================================================
// A03: Reject substituted Search Job/Run across status, cancel, retry, results
// ============================================================================

test("A03: normalizeTransportOutcome and controller reject substituted job-other/run-other on status, cancelJob, fetchResults, and retry", async () => {
  const req = createExecutionRequest(CONTEXT, { correlationId: "corr-1", queryVersion: "v1" }, {
    tenantId: "tenant-a", environmentId: "prod",
  });
  assert.throws(
    () => normalizeTransportOutcome(makeJob({ jobId: "job-other" }), req, { expectedJobId: "job-1", expectedRunId: "run-1" }),
    (err) => err instanceof IntegrationValidationError && err.code === "job-id-mismatch",
  );
  assert.throws(
    () => normalizeTransportOutcome(makeJob({ runId: "run-other" }), req, { expectedJobId: "job-1", expectedRunId: "run-1" }),
    (err) => err instanceof IntegrationValidationError && err.code === "run-id-mismatch",
  );

  // Controller pollStatus rejects substituted job-other / run-other without adopting it!
  const statusCtrl = createEventSearchController({
    expectedContext: { tenantId: "tenant-a", environmentId: "prod" },
    transport: {
      async execute(r) {
        return makeJob({
          jobId: "job-1", runId: "run-1", state: "running",
          correlationId: r.correlationId, queryVersion: r.queryVersion,
          resultRefs: [], projections: [],
        });
      },
      async retry() { throw new Error("unused"); },
      async status() {
        return makeJob({
          jobId: "job-other", runId: "run-other", state: "completed",
          correlationId: "corr-1", queryVersion: "v1",
        });
      },
    },
  });
  await statusCtrl.execute(CONTEXT, { correlationId: "corr-1", queryVersion: "v1" });
  const badStatus = await statusCtrl.pollStatus();
  assert.equal(badStatus.kind, "error");
  assert.equal(statusCtrl.getView().job, undefined);
  assert.equal(statusCtrl.getView().resultWindow, undefined);

  // Controller cancelJob rejects substituted job-other / run-other!
  const cancelCtrl = createEventSearchController({
    expectedContext: { tenantId: "tenant-a", environmentId: "prod" },
    transport: {
      async execute(r) {
        return makeJob({
          jobId: "job-1", runId: "run-1", state: "running",
          correlationId: r.correlationId, queryVersion: r.queryVersion,
          resultRefs: [], projections: [],
        });
      },
      async retry() { throw new Error("unused"); },
      async cancel() {
        return makeJob({
          jobId: "job-other", runId: "run-other", state: "cancelled",
          correlationId: "corr-1", queryVersion: "v1",
          resultRefs: [], projections: [],
        });
      },
    },
  });
  await cancelCtrl.execute(CONTEXT, { correlationId: "corr-1", queryVersion: "v1" });
  const badCancel = await cancelCtrl.cancelJob();
  assert.equal(badCancel.kind, "error");
  assert.equal(cancelCtrl.getView().job, undefined);

  // search-http MUST NOT fill missing server tenantRef/environmentRef/correlationId/queryVersion from client request!
  const missingServerFieldsFetch = async (url) => {
    if (url === "/investigate/event-search/execute") {
      return new Response(JSON.stringify({
        kind: "search-job", jobId: "job-1", runId: "run-1", state: "running", functionalState: "running",
        // Deliberately omit tenantRef, environmentRef, correlationId, queryVersion!
        timeStart: CONTEXT.from, timeEnd: CONTEXT.to, sources: ["cloud", "edr"],
        resultRefs: [], failedSources: [],
      }), { status: 200, headers: { "content-type": "application/json" } });
    }
    return new Response("{}", { status: 404, headers: { "content-type": "application/json" } });
  };
  const missingCtrl = createEventSearchController({
    expectedContext: { tenantId: "tenant-a", environmentId: "prod" },
    transport: createSearchHTTPTransport({ fetchImpl: missingServerFieldsFetch }),
  });
  const missingRes = await missingCtrl.execute(CONTEXT, { correlationId: "corr-1", queryVersion: "v1" });
  assert.equal(missingRes.kind, "error", "search-http must not mask missing server scope fields with request defaults");
  assert.equal(missingCtrl.getView().job, undefined);
});

// ============================================================================
// A04: Inspection rejects mismatched source (requested edr, returned cloud)
// ============================================================================

test("A04: normalizeInspection and createEventInspectionJourney reject mismatched sourceRef vs request.sourceHint", async () => {
  const req = {
    tenantRef: "tenant-a",
    environmentRef: "prod",
    eventRef: "ev-secret-1",
    correlationId: "corr-1",
    sourceHint: "edr",
  };
  assert.throws(
    () => normalizeInspection(makeInspection({ source: { sourceRef: "cloud", dataSourceRef: "ds-cloud" } }), req),
    (err) => err instanceof InspectionJourneyError && err.code === "inspection-source-mismatch",
  );
  // Missing sourceHint in request also fails closed!
  assert.throws(
    () => normalizeInspection(makeInspection(), { tenantRef: "tenant-a", environmentRef: "prod", eventRef: "ev-secret-1", correlationId: "corr-1" }),
    (err) => err instanceof InspectionJourneyError && err.code === "inspection-source-mismatch",
  );

  // Journey open rejects cloud payload when edr row was selected!
  const ctrl = createEventSearchController({
    expectedContext: { tenantId: "tenant-a", environmentId: "prod" },
    transport: {
      async execute(r) {
        return makeJob({ correlationId: r.correlationId, queryVersion: r.queryVersion });
      },
      async retry() { throw new Error("unused"); },
    },
  });
  await ctrl.execute(CONTEXT, { correlationId: "corr-1", queryVersion: "v1" });
  const journey = createEventInspectionJourney({
    searchController: ctrl,
    transport: {
      async inspect() {
        return makeInspection({ source: { sourceRef: "cloud", dataSourceRef: "ds-cloud" } });
      },
    },
  });
  const out = await journey.open(CONTEXT, { eventRef: "ev-secret-1", source: "edr" });
  assert.equal(out.kind, "unavailable");
  assert.equal(out.inspection, undefined);
});

// ============================================================================
// A06: Unmounted domain-surface-contract is NOT rendered as broken clickable <a>
// ============================================================================

test("A06: shell.mjs renders clickable <a> for mounted Investigate/Command HTTP routes and never for unmounted domain-surface-contract routes", () => {
  assert.equal(typeof stateMod.isMountedCMDRHTTPRoute, "function");
  assert.equal(stateMod.isMountedCMDRHTTPRoute("/investigate/event-search"), true);
  assert.equal(stateMod.isMountedCMDRHTTPRoute("/investigate/cases/case-42"), true);
  assert.equal(stateMod.isMountedCMDRHTTPRoute("/command/work-queue"), true);
  assert.equal(stateMod.isMountedCMDRHTTPRoute("/command/incidents/inc-1"), true);
  assert.equal(stateMod.isMountedCMDRHTTPRoute("/studio/library"), true);
  assert.equal(stateMod.isMountedCMDRHTTPRoute("/studio/library/tool/tl-1"), true);
  assert.equal(stateMod.isMountedCMDRHTTPRoute("/studio/tools/tl-1"), true);
  assert.equal(stateMod.isMountedCMDRHTTPRoute("/studio/tool-calls/call-1"), true);
  assert.equal(stateMod.isMountedCMDRHTTPRoute("/studio/control-room"), true);
  assert.equal(stateMod.isMountedCMDRHTTPRoute("/settings/context"), true);
  assert.equal(stateMod.isMountedCMDRHTTPRoute("/settings/secrets/sec-1"), true);
  assert.equal(stateMod.isMountedCMDRHTTPRoute("/settings/dependencies/dep-1"), true);
  assert.equal(stateMod.isMountedCMDRHTTPRoute("/studio/tools/invoke"), false);
  assert.equal(stateMod.isMountedCMDRHTTPRoute("/studio/tools/create"), false);
  assert.equal(stateMod.isMountedCMDRHTTPRoute("/studio/library/bogus/asset-1"), false);
  assert.equal(stateMod.isMountedCMDRHTTPRoute("/settings/secrets/register"), false);
  assert.equal(stateMod.isMountedCMDRHTTPRoute("/studio/builder"), false);
  assert.equal(stateMod.isMountedCMDRHTTPRoute("/settings/general"), false);

  // Unmounted domain-surface-contract route (/studio/builder) MUST NOT render as a clickable returnTo <a>!
  const doc = new FakeDocument();
  const mount = new FakeElement("div");
  const model = createShellModel(
    { ...CONTEXT, returnTo: "/studio/builder" },
    { kind: "empty" },
  );
  renderEventSearchShell(doc, mount, model);
  const links = walk(mount, (n) => n.tagName === "a");
  assert.equal(
    links.some((a) => a.attributes.href === "/investigate/event-search"),
    true,
    "A06: mounted /investigate/event-search must render as a clickable link",
  );
  assert.equal(
    links.some((a) => a.attributes.href === "/studio/builder"),
    false,
    "A06: must not render clickable returnTo link to unmounted domain-surface-contract /studio/builder",
  );

  // When a host restricts mountedRoutes, unmounted nav renders as non-link span[data-surface-kind=domain-surface-contract]!
  const unmountedMount = new FakeElement("div");
  renderEventSearchShell(doc, unmountedMount, model, {
    mountedRoutes: new Set(["/command/work-queue"]),
  });
  const unmountedLinks = walk(unmountedMount, (n) => n.tagName === "a");
  assert.equal(unmountedLinks.some((a) => a.attributes.href === "/investigate/event-search"), false);
  const contractNav = walk(unmountedMount, (n) => n.tagName === "span" && n.attributes["data-surface-kind"] === "domain-surface-contract");
  assert.ok(contractNav.length >= 1, "unmounted nav surface must be explicitly marked domain-surface-contract");

  // Mounted returnTo (/investigate/cases/case-42) renders clickable <a>!
  const mountedMount = new FakeElement("div");
  const mountedModel = createShellModel(
    { ...CONTEXT, returnTo: "/investigate/cases/case-42" },
    { kind: "empty" },
  );
  renderEventSearchShell(doc, mountedMount, mountedModel);
  const mountedLinks = walk(mountedMount, (n) => n.tagName === "a");
  assert.equal(mountedLinks.some((a) => a.attributes.href === "/investigate/event-search"), true);
  assert.equal(mountedLinks.some((a) => a.attributes.href === "/investigate/cases/case-42"), true);
});

// ============================================================================
// L2 Round 2 Regressions: P1-1 (A02 colliding key), P2-1/P2-2 (A01), P2-3 (A03)
// ============================================================================

test("A02 P1-1: colliding key in rawDerivedSensitive + sourceFields drops revoked raw value on carry-over AND raced copyField", async () => {
  const ctrl = createEventSearchController({
    expectedContext: { tenantId: "tenant-a", environmentId: "prod" },
    transport: {
      async execute(req) {
        return makeJob({ correlationId: req.correlationId, queryVersion: req.queryVersion });
      },
      async retry() { throw new Error("unused"); },
    },
  });
  await ctrl.execute(CONTEXT, { correlationId: "corr-1", queryVersion: "v1" });

  let rawAllowed = true;
  const baseDraft = {
    draft_id: "d-p1", tenant_ref: "tenant-a", environment_ref: "prod", case_ref: "case-42",
    event_ref: "ev-secret-1", source_ref: "edr", data_source_ref: "ds-edr", actor_ref: "alice",
    rationale: "ordinary action", correlation_id: "corr-1", prepared_at: "2026-12-21T10:40:00Z",
    expires_at: "2026-12-21T10:55:00Z", payload_digest: "sha256:abc", event_mutated: false,
  };
  const journey = createEventInspectionJourney({
    searchController: ctrl,
    transport: {
      async inspect() {
        return makeInspection({
          state: rawAllowed ? "available" : "restricted",
          sourceFields: { host: "wkst-secret-01", "shared.key": "SAFE-SOURCE-VALUE" },
          rawDerivedSensitive: rawAllowed ? { "shared.key": "RAW-COLLIDING-SECRET-777" } : {},
          raw: rawAllowed ? { access: "allowed", text: "RAW-BODY-777" } : { access: "denied" },
        });
      },
    },
    actionsTransport: {
      async fieldCopy(req) {
        // Simulate server returning raw-derived-sensitive copy (including raced revocation!).
        return {
          kind: "field-copy", tenantRef: req.tenantRef, environmentRef: req.environmentRef,
          sourceRef: "edr", eventRef: req.eventRef, correlationId: req.correlationId,
          actorRef: "alice", field: req.field, value: "RAW-COLLIDING-SECRET-777",
          fieldOrigin: "raw-derived-sensitive", classification: "raw-sensitive",
          eventMutated: false, auditRequired: true,
        };
      },
      async caseLink() {
        return { kind: "case-link-draft", auditRequired: true, draft: { ...baseDraft, auto_promoted: false, open014_ref_only: true } };
      },
    },
  });

  await journey.open(CONTEXT, { eventRef: "ev-secret-1", source: "edr" });
  const copied = await journey.copyField("shared.key");
  assert.equal(copied.lastFieldCopy.value, "RAW-COLLIDING-SECRET-777");
  assert.equal(copied.lastFieldCopy.fieldOrigin, "raw-derived-sensitive");

  // Revoke raw access: "shared.key" STILL exists in sourceFields ("SAFE-SOURCE-VALUE"),
  // so key-only checks would mistakenly preserve prior.lastFieldCopy!
  rawAllowed = false;
  const afterLink = await journey.proposeCaseLink("case-42", "ordinary link after raw downgrade");
  assert.equal(afterLink.kind, "inspected");
  assert.equal(afterLink.lastFieldCopy, undefined, "P1-1: revoked raw-derived lastFieldCopy MUST be dropped even when key exists in sourceFields");
  assert.equal(JSON.stringify(afterLink).includes("RAW-COLLIDING-SECRET-777"), false);

  // Raced copyField returning raw-derived value while transport.inspect returns raw-denied -> MUST NOT publish secret!
  const racedCopy = await journey.copyField("shared.key");
  assert.equal(racedCopy.kind, "inspected");
  assert.equal(racedCopy.actionStatus, "unavailable");
  assert.equal(racedCopy.lastFieldCopy, undefined);
  assert.equal(JSON.stringify(racedCopy).includes("RAW-COLLIDING-SECRET-777"), false);
});

test("A01 P2-1/P2-2 & A03 P2-3: HTTP 404 execute purges cache, async running clears stale closure state, and results enforces strict jobId/runId/410 and non-spoofable fetchResults", async () => {
  // 1. P2-1: Real Go anti-oracle HTTP 404 on re-execute scrubs controller & search-http scope cache; malformed execute skips /results (P3-4).
  let resultsCalls = 0;
  let step = 0;
  const httpTransport = createSearchHTTPTransport({
    fetchImpl: async (url) => {
      if (url === "/investigate/event-search/results") resultsCalls += 1;
      step += 1;
      if (step === 1 && url === "/investigate/event-search/execute") {
        return new Response(JSON.stringify({
          kind: "search-job", jobId: "job-404", runId: "run-404", state: "completed", functionalState: "completed",
          tenantRef: "tenant-a", environmentRef: "prod", timeStart: CONTEXT.from, timeEnd: CONTEXT.to,
          sources: ["cloud", "edr"], correlationId: "corr-404-1", queryVersion: "v1",
          resultRefs: [{ source: "edr", ref: "ev-secret-1" }], failedSources: [],
          sourceFreshness: [{ source: "edr", status: "fresh", available: true, stale: false, checkedAt: "2026-12-21T10:59:00Z" }],
          totalMatches: 1,
        }), { status: 200, headers: { "content-type": "application/json" } });
      }
      if (step === 2 && url === "/investigate/event-search/results") {
        return new Response(JSON.stringify({
          kind: "search-results", jobId: "job-404", runId: "run-404", jobState: "completed", functionalState: "completed",
          expired: false, incomplete: false, missingResultCount: 0, readFailures: [],
          totalMatches: 1, offset: 0, limit: 100,
          rows: [{
            tenantRef: "tenant-a", environmentRef: "prod", eventRef: "ev-secret-1", source: "edr",
            occurredAt: "2026-12-21T10:30:00Z", ingestedAt: "2026-12-21T10:31:00Z", fields: { host: "wkst-secret-01" },
          }],
          aggregations: [], failedSources: [],
          sourceFreshness: [{ source: "edr", status: "fresh", available: true, stale: false, checkedAt: "2026-12-21T10:59:00Z" }],
        }), { status: 200, headers: { "content-type": "application/json" } });
      }
      if (step === 3 && url === "/investigate/event-search/execute") {
        return new Response(JSON.stringify({ error: "request-unavailable" }), {
          status: 404, headers: { "content-type": "application/json" },
        });
      }
      // Step 4: malformed execute missing tenantRef -> must fail closed BEFORE calling /results (P3-4)!
      return new Response(JSON.stringify({
        kind: "search-job", jobId: "job-bad", runId: "run-bad", state: "completed",
        timeStart: CONTEXT.from, timeEnd: CONTEXT.to, sources: ["edr"],
      }), { status: 200, headers: { "content-type": "application/json" } });
    },
  });
  const ctrl404 = createEventSearchController({
    expectedContext: { tenantId: "tenant-a", environmentId: "prod" },
    transport: httpTransport,
  });
  await ctrl404.execute(CONTEXT, { correlationId: "corr-404-1", queryVersion: "v1" });
  assert.equal(ctrl404.getView().resultWindow.rows[0].ref, "ev-secret-1");
  await ctrl404.execute(CONTEXT, { correlationId: "corr-404-2", queryVersion: "v1" });
  assert.equal(ctrl404.getView().shellState.kind, "error");
  assert.equal(ctrl404.getView().resultWindow, undefined);
  assert.equal(ctrl404.getView().job, undefined);
  const resultsBeforeMalformed = resultsCalls;
  await ctrl404.execute(CONTEXT, { correlationId: "corr-404-3", queryVersion: "v1" });
  assert.equal(resultsCalls, resultsBeforeMalformed, "P3-4: malformed execute response must not call /results");

  // 2. P2-2: Async running transition scrubs stale resultWindow/windowOwnerJob/lastJob so fetchResults/retry reject and cannot resurrect job-1!
  let execN = 0;
  let seenResultsParams;
  const asyncCtrl = createEventSearchController({
    expectedContext: { tenantId: "tenant-a", environmentId: "prod" },
    transport: {
      async execute(r) {
        execN += 1;
        if (execN === 1) return makeJob({ jobId: "job-1", runId: "run-1", correlationId: r.correlationId, queryVersion: r.queryVersion });
        if (execN === 2) return makeJob({ jobId: "job-2", runId: "run-2", state: "running", correlationId: r.correlationId, queryVersion: r.queryVersion, resultRefs: [], projections: [] });
        return { kind: "offline", correlationId: r.correlationId, lastSync: "2026-12-21T10:55:00Z" };
      },
      async retry() { throw new Error("should not be reachable"); },
      async results(params) { seenResultsParams = params; return makeJob({ jobId: params.jobId, runId: params.runId }); },
      async cancel(params) { return { kind: "offline", correlationId: "corr-a2", lastSync: "2026-12-21T10:56:00Z" }; },
    },
  });
  await asyncCtrl.execute(CONTEXT, { correlationId: "corr-a1", queryVersion: "v1" });
  // Verify P2-3: fetchResults ignores spoofed jobId/runId/tenantRef in queryOptions!
  await asyncCtrl.fetchResults({ jobId: "job-spoof", runId: "run-spoof", tenantRef: "tenant-evil", limit: 25 });
  assert.equal(seenResultsParams.jobId, "job-1");
  assert.equal(seenResultsParams.runId, "run-1");
  assert.equal(seenResultsParams.tenantRef, "tenant-a");
  assert.equal(seenResultsParams.limit, 25);

  await asyncCtrl.execute(CONTEXT, { correlationId: "corr-a2", queryVersion: "v1" });
  assert.equal(asyncCtrl.getView().job.jobId, "job-2");
  assert.equal(asyncCtrl.getView().resultWindow, undefined);
  await assert.rejects(() => asyncCtrl.fetchResults(), IntegrationValidationError);
  await assert.rejects(() => asyncCtrl.retry(), IntegrationValidationError);
  // Subsequent offline execute MUST NOT resurrect job-1's window!
  await asyncCtrl.execute(CONTEXT, { correlationId: "corr-a3", queryVersion: "v1" });
  assert.equal(asyncCtrl.getView().shellState.kind, "offline");
  assert.equal(asyncCtrl.getView().resultWindow, undefined);
  assert.equal(asyncCtrl.getView().job, undefined);

  // 3. P2-3: search-http results() rejects payloads omitting jobId/runId AND handles bare HTTP 410 as expired!
  const makeResultsTransport = (resultsResp) => createSearchHTTPTransport({
    fetchImpl: async (url) => {
      if (url === "/investigate/event-search/status") {
        return new Response(JSON.stringify({
          kind: "search-job", jobId: "job-r1", runId: "run-r1", state: "completed", functionalState: "completed",
          tenantRef: "tenant-a", environmentRef: "prod", timeStart: CONTEXT.from, timeEnd: CONTEXT.to,
          sources: ["cloud", "edr"], correlationId: "corr-r1", queryVersion: "v1",
          resultRefs: [], failedSources: [],
        }), { status: 200, headers: { "content-type": "application/json" } });
      }
      return resultsResp();
    },
  });
  const omitIdTransport = makeResultsTransport(() => new Response(JSON.stringify({
    kind: "search-results", jobState: "completed", functionalState: "completed", rows: [],
  }), { status: 200, headers: { "content-type": "application/json" } }));
  await assert.rejects(
    () => omitIdTransport.results({ tenantRef: "tenant-a", environmentRef: "prod", jobId: "job-r1", runId: "run-r1" }),
    (e) => e instanceof SearchHTTPTransportError && e.code === "response-mismatch",
  );
  const bare410Transport = makeResultsTransport(() => new Response(JSON.stringify({
    kind: "search-results", jobId: "job-r1", runId: "run-r1", rows: [],
  }), { status: 410, headers: { "content-type": "application/json" } }));
  const expRes = await bare410Transport.results({ tenantRef: "tenant-a", environmentRef: "prod", jobId: "job-r1", runId: "run-r1" });
  assert.equal(expRes.expired, true);
  assert.equal(expRes.functionalState, "expired");
});

