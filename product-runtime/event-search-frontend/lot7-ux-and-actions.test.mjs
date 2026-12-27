import assert from "node:assert/strict";
import test from "node:test";
import { spawn, execFile } from "node:child_process";
import { randomBytes } from "node:crypto";
import { mkdtemp, rm } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join, resolve } from "node:path";
import { fileURLToPath } from "node:url";
import { promisify } from "node:util";

import { isMountedCMDRHTTPRoute, normalizeDeepLinkState, StateValidationError } from "./state.mjs";
import { createShellModel, renderEventSearchShell, ShellValidationError } from "./shell.mjs";
import { createResultRenderer, createResultWindow } from "./results.mjs";
import { createEventSearchController } from "./integration.mjs";
import {
  createEventInspectionJourney,
  normalizeArtifactProposalDraft,
  normalizeCaseLinkDraft,
  normalizeEvidenceCandidateDraft,
  normalizeFieldCopy,
  normalizeInspection,
  renderEventInspection,
} from "./inspection.mjs";
import { createInspectionHTTPTransport } from "./inspection-http.mjs";
import {
  createInspectionActionsHTTPTransport,
  createSearchHTTPTransport,
} from "./search-http.mjs";

const exec = promisify(execFile);
const hostDir = resolve(fileURLToPath(new URL("../event-inspection-host/", import.meta.url)));

class FakeElement {
  constructor(tag) {
    this.tagName = tag;
    this.children = [];
    this.textContent = "";
    this.value = "";
    this.disabled = false;
    this.focused = false;
    this.attributes = Object.create(null);
    this.handlers = Object.create(null);
    this.parent = null;
  }
  setAttribute(name, value) { this.attributes[name] = String(value); }
  append(...nodes) {
    for (const node of nodes) {
      node.parent = this;
      this.children.push(node);
    }
  }
  remove() {
    if (!this.parent) return;
    this.parent.children = this.parent.children.filter((child) => child !== this);
    this.parent = null;
  }
  replaceChildren(...nodes) {
    this.children = [];
    this.append(...nodes);
  }
  addEventListener(event, handler) {
    if (!this.handlers[event]) this.handlers[event] = [];
    this.handlers[event].push(handler);
  }
  dispatch(event, payload = {}) {
    for (const handler of this.handlers[event] ?? []) {
      handler(payload);
    }
  }
  focus() { this.focused = true; }
}

class FakeDocument {
  createElement(tag) { return new FakeElement(tag); }
}

function walk(root, predicate, out = []) {
  if (predicate(root)) out.push(root);
  for (const child of root.children ?? []) walk(child, predicate, out);
  return out;
}

function allText(root) {
  return walk(root, () => true).map((n) => n.textContent).join("\n");
}

async function startLiveGoStack(t) {
  const dir = await mkdtemp(join(tmpdir(), "cmdr-lot7-live-"));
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
  const fetchImpl = (route, init = {}) => fetch(`${endpoint}${route}`, {
    ...init,
    headers: { ...(init.headers ?? {}), Authorization: `Bearer ${token}` },
  });
  const control = async (payload) => {
    const res = await fetch(`${endpoint}/__test/control`, {
      method: "POST",
      headers: { "Content-Type": "application/json", "X-Fixture-Admin": adminSecret },
      body: JSON.stringify(payload),
    });
    assert.equal(res.status, 200);
    return res.json();
  };
  return { fetchImpl, control };
}

test("§73: Event Search shell renders all 7 canonical states plus coexisting partial+stale with staleSince and Refresh action", () => {
  const doc = new FakeDocument();
  const baseLink = {
    tenantId: "tenant-a",
    environmentId: "prod",
    from: "2026-12-21T11:00:00Z",
    to: "2026-12-21T12:00:00Z",
    sources: ["edr", "cloud"],
    query: "action=login",
  };
  const states = [
    { kind: "loading" },
    { kind: "empty" },
    { kind: "partial", failedSources: ["firewall"], freshness: [{ source: "edr", observedAt: "2026-12-21T11:55:00Z" }], consequence: "firewall down" },
    { kind: "stale", freshness: [{ source: "cloud", observedAt: "2026-12-21T10:00:00Z", status: "stale" }], consequence: "stale cache", staleSince: "2026-12-21T10:00:00Z" },
    { kind: "error", message: "backend unavailable", correlationId: "corr-e1", retryable: true },
    { kind: "offline", lastSync: "2026-12-21T11:50:00Z" },
    { kind: "permission-denied", capability: "perm.investigate.search.execute", reasonCode: "DENY" },
  ];
  for (const ui of states) {
    const mount = new FakeElement("div");
    const model = createShellModel(baseLink, ui);
    renderEventSearchShell(doc, mount, model);
    const region = walk(mount, (n) => n.attributes?.["data-ui-state"] === ui.kind);
    assert.equal(region.length, 1, `missing data-ui-state=${ui.kind}`);
  }
  // A06: Mounted /investigate/event-search renders as clickable <a>, while unmounted /investigate never does!
  const navMount = new FakeElement("div");
  renderEventSearchShell(doc, navMount, createShellModel(baseLink, { kind: "empty" }));
  const navLinks = walk(navMount, (n) => n.tagName === "a");
  assert.ok(navLinks.some((a) => a.attributes.href === "/investigate/event-search" && a.attributes["data-surface-kind"] === "mounted-http"));
  assert.ok(!navLinks.some((a) => a.attributes.href === "/investigate"));

  // Coexisting partial+stale MUST render data-ui-state="partial-stale", staleSince <time>, AND clickable Refresh search!
  let refreshed = 0;
  const psMount = new FakeElement("div");
  const psModel = createShellModel(baseLink, {
    kind: "partial",
    failedSources: ["firewall"],
    freshness: [
      { source: "edr", observedAt: "2026-12-21T11:55:00Z" },
      { source: "cloud", observedAt: "2026-12-21T10:00:00Z", status: "stale" },
    ],
    consequence: "firewall failed and cloud results are stale",
    stale: true,
    staleSince: "2026-12-21T10:00:00Z",
  });
  renderEventSearchShell(doc, psMount, psModel, { onRefresh() { refreshed += 1; } });
  assert.equal(walk(psMount, (n) => n.attributes?.["data-ui-state"] === "partial-stale").length, 1);
  const timeNodes = walk(psMount, (n) => n.tagName === "time");
  assert.equal(timeNodes.length, 1);
  assert.equal(timeNodes[0].attributes.datetime, "2026-12-21T10:00:00.000Z");
  const refreshBtn = walk(psMount, (n) => n.tagName === "button" && n.textContent === "Refresh search")[0];
  assert.ok(refreshBtn, "partial+stale must expose Refresh search button");
  refreshBtn.dispatch("click");
  assert.equal(refreshed, 1);
});

test("§73 & R-14: results.mjs role=grid supports ArrowDown, ArrowUp, Home, End, Enter, and Space keyboard navigation", () => {
  const doc = new FakeDocument();
  const mount = new FakeElement("div");
  const selected = [];
  const renderer = createResultRenderer(doc, mount, {
    onSelect(ref, _row, identity) { selected.push(`${identity.source}:${ref}`); },
  });
  const win = createResultWindow([
    { ref: "ev-1", source: "edr", eventTime: "2026-12-21T11:01:00Z", summary: { host: "h1" } },
    { ref: "ev-2", source: "edr", eventTime: "2026-12-21T11:02:00Z", summary: { host: "h2" } },
    { ref: "ev-3", source: "cloud", eventTime: "2026-12-21T11:03:00Z", summary: { host: "h3" } },
  ]);
  renderer.render(win);
  const r1 = renderer.getRowNode({ source: "edr", ref: "ev-1" });
  const r2 = renderer.getRowNode({ source: "edr", ref: "ev-2" });
  const r3 = renderer.getRowNode({ source: "cloud", ref: "ev-3" });
  assert.ok(r1 && r2 && r3);

  r1.dispatch("keydown", { key: "ArrowDown", preventDefault() {} });
  assert.equal(r2.focused, true);
  r2.dispatch("keydown", { key: "End", preventDefault() {} });
  assert.equal(r3.focused, true);
  r3.dispatch("keydown", { key: "ArrowUp", preventDefault() {} });
  r2.focused = false;
  r3.dispatch("keydown", { key: "ArrowUp", preventDefault() {} });
  assert.equal(r2.focused, true);
  r2.dispatch("keydown", { key: "Home", preventDefault() {} });
  assert.equal(r1.focused, true);
  r1.dispatch("keydown", { key: "Enter", preventDefault() {} });
  r3.dispatch("keydown", { key: " ", preventDefault() {} });
  assert.deepEqual(selected, ["edr:ev-1", "cloud:ev-3"]);
});

test("§73: renderEventInspection covers degraded states (loading, empty, offline, error, permission-denied, partial, partial-stale)", () => {
  const doc = new FakeDocument();
  for (const kind of ["loading", "empty", "offline", "error", "permission-denied", "unavailable"]) {
    const mount = new FakeElement("div");
    renderEventInspection(doc, mount, { kind });
    const root = mount.children[0];
    assert.equal(root.attributes["data-ui-state"], kind);
    if (kind === "error" || kind === "permission-denied" || kind === "unavailable") {
      assert.ok(walk(mount, (n) => n.attributes?.role === "alert").length >= 1);
    }
  }
  const req = { tenantRef: "tenant-a", environmentRef: "prod", eventRef: "ev-1", correlationId: "corr-1", sourceHint: "edr" };
  const partialStale = normalizeInspection({
    kind: "inspection", ...req, state: "partial", freshnessStatus: "stale",
    source: { sourceRef: "edr", dataSourceRef: "edr-prod" },
    parser: { parserRef: "p1", version: "1.0", status: "ok" },
    sourceFields: { host: "ws-1" },
    enrichments: [{ producer: "ti", version: "1", freshness: "expired", stale: true, values: { risk: "high" } }],
    raw: { access: "denied" },
    rendered: { access: "allowed", text: "rendered" },
  }, req);
  const psMount = new FakeElement("div");
  renderEventInspection(doc, psMount, { kind: "inspected", inspection: partialStale });
  assert.equal(psMount.children[0].attributes["data-ui-state"], "partial-stale");
  assert.ok(allText(psMount).includes("Partial and stale inspection projection"));
});

test("INV-S12: normalizers reject forged eventMutated/auto_promoted/qualified flags fail-closed", () => {
  const req = { tenantRef: "tenant-a", environmentRef: "prod", eventRef: "ev-1", correlationId: "corr-1", sourceHint: "edr", field: "host", caseRef: "case-42" };
  const inspected = normalizeInspection({
    kind: "inspection", tenantRef: "tenant-a", environmentRef: "prod", eventRef: "ev-1", correlationId: "corr-1",
    state: "available", source: { sourceRef: "edr", dataSourceRef: "edr-prod" },
    parser: { parserRef: "p1", version: "1.0", status: "ok" },
    sourceFields: { host: "ws-1" }, raw: { access: "denied" }, rendered: { access: "allowed", text: "ok" },
  }, req);
  assert.throws(() => normalizeFieldCopy({
    kind: "field-copy", ...req, sourceRef: "edr", actorRef: "a1", value: "ws-1",
    fieldOrigin: "source", classification: "safe", eventMutated: true, auditRequired: true,
  }, req, inspected), /invalid-field-copy/);
  const baseDraft = {
    draft_id: "d-1", tenant_ref: "tenant-a", environment_ref: "prod", case_ref: "case-42",
    event_ref: "ev-1", source_ref: "edr", data_source_ref: "edr-prod", actor_ref: "a1",
    rationale: "why", correlation_id: "corr-1", prepared_at: "2026-12-21T12:00:00Z",
    expires_at: "2026-12-21T12:15:00Z", payload_digest: "abc123", event_mutated: false,
  };
  assert.throws(() => normalizeCaseLinkDraft({
    kind: "case-link-draft", auditRequired: true,
    draft: { ...baseDraft, auto_promoted: true, open014_ref_only: true },
  }, req, inspected), /invalid-case-link-draft/);
  assert.throws(() => normalizeArtifactProposalDraft({
    kind: "artifact-proposal-draft", auditRequired: true,
    draft: { ...baseDraft, artifact_auto_created: true, open014_reference_only: true },
  }, req, inspected), /invalid-artifact-proposal-draft/);
  assert.throws(() => normalizeEvidenceCandidateDraft({
    kind: "evidence-candidate-draft", auditRequired: true,
    draft: { ...baseDraft, qualified: true, auto_promoted_to_evidence: false, requires_cap_inv_107: true, provenance_checklist: ["source"] },
  }, req, inspected), /invalid-evidence-candidate-draft/);
});

test("REAL durable Go stack end-to-end (INV-S12 + §73 + INV-S07): Inspection journey wires all 4 actions, renders DOM controls, preserves staleSince, and scrubs on live revocation", async (t) => {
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

  // 1. Live Go search returns coexisting partial + stale WITH server-derived staleSince!
  const execOutcome = await controller.execute(searchCtx, { correlationId: "corr-lot7-1", queryVersion: "v1" });
  assert.equal(execOutcome.shellState.kind, "partial");
  assert.equal(execOutcome.shellState.stale, true);
  assert.ok(execOutcome.shellState.staleSince, "search-http must derive staleSince from stale source freshness");

  // 2. Open inspection journey wired to actionsTransport!
  const journey = createEventInspectionJourney({
    searchController: controller,
    transport: inspTransport,
    actionsTransport,
  });
  const opened = await journey.open(searchCtx, { eventRef: "ev-shared", source: "edr" });
  assert.equal(opened.kind, "inspected");

  // 3. Execute all 4 INV-S12 actions through journey methods & verify live DOM rendering!
  const doc = new FakeDocument();
  const mount = new FakeElement("div");
  const clicked = [];
  renderEventInspection(doc, mount, opened, {
    onCopyField(field) { clicked.push(`copy:${field}`); },
    onProposeCaseLink() { clicked.push("case-link"); },
    onProposeArtifact() { clicked.push("artifact"); },
    onProposeEvidenceCandidate() { clicked.push("evidence"); },
  });
  const copyBtn = walk(mount, (n) => n.attributes?.["data-action"] === "field-copy" && n.textContent.includes("host"))[0];
  assert.ok(copyBtn, "must render field-copy action button");
  copyBtn.dispatch("click");
  walk(mount, (n) => n.attributes?.["data-action"] === "case-link")[0].dispatch("click");
  walk(mount, (n) => n.attributes?.["data-action"] === "artifact-proposal")[0].dispatch("click");
  walk(mount, (n) => n.attributes?.["data-action"] === "evidence-candidate")[0].dispatch("click");
  assert.deepEqual(clicked, ["copy:host", "case-link", "artifact", "evidence"]);

  const copied = await journey.copyField("host");
  assert.equal(copied.kind, "inspected");
  assert.equal(copied.lastFieldCopy.value, "wkst-edr-01");
  assert.equal(copied.lastFieldCopy.eventMutated, false);
  assert.equal(copied.lastFieldCopy.auditRequired, true);

  const linked = await journey.proposeCaseLink("case-42", "Corroborates host login");
  assert.equal(linked.kind, "inspected");
  assert.equal(linked.caseLinkDraft.draft.autoPromoted, false);
  assert.equal(linked.caseLinkDraft.draft.open014RefOnly, true);

  const art = await journey.proposeArtifact("case-42", "Preserve login event artifact proposal");
  assert.equal(art.kind, "inspected");
  assert.equal(art.artifactProposalDraft.draft.artifactAutoCreated, false);

  const evCand = await journey.proposeEvidenceCandidate("case-42", "Candidate for CAP-INV-107 qualification");
  assert.equal(evCand.kind, "inspected");
  assert.equal(evCand.evidenceCandidateDraft.draft.qualified, false);
  assert.equal(evCand.evidenceCandidateDraft.draft.autoPromotedToEvidence, false);
  assert.equal(evCand.evidenceCandidateDraft.draft.requiresCapInv107, true);

  // Render final inspection state with all 4 server-authorized action disclosures!
  const outMount = new FakeElement("div");
  renderEventInspection(doc, outMount, evCand);
  for (const attr of ["field-copy", "case-link", "artifact-proposal", "evidence-candidate"]) {
    assert.equal(
      walk(outMount, (n) => n.attributes?.["data-action-result"] === attr).length,
      1,
      `missing rendered action result for ${attr}`,
    );
  }
  const renderedTxt = allText(outMount);
  assert.ok(renderedTxt.includes("eventMutated=false"));
  assert.ok(renderedTxt.includes("autoPromoted=false"));
  assert.ok(renderedTxt.includes("artifactAutoCreated=false"));
  assert.ok(renderedTxt.includes("qualified=false"));
  assert.ok(renderedTxt.includes("requires CAP-INV-107"));

  // 4. Reject invalid client inputs upfront before any network call!
  await assert.rejects(() => journey.copyField("nonexistent.field"), /action-not-available/);
  await assert.rejects(() => journey.proposeCaseLink("*", "wildcard"), /invalid-action-request/);
  await assert.rejects(() => journey.proposeArtifact("case-42", "   "), /invalid-action-request/);

  // 5. INV-S07: Ambiguous action denial (unknown Case) triggers live server re-auth; since source is still
  //    authorized, inspection remains open with actionStatus="unavailable" & actionError="case-link"!
  const badCase = await journey.proposeCaseLink("case-does-not-exist", "invalid case ref");
  assert.equal(badCase.kind, "inspected");
  assert.equal(badCase.actionStatus, "unavailable");
  assert.equal(badCase.actionError, "case-link");

  // 6. INV-S07: Live server revocation of source "edr" during an action MUST scrub cached inspection immediately!
  await control({ action: "revoke-source", source: "edr" });
  const scrubbed = await journey.copyField("host");
  assert.equal(scrubbed.kind, "unavailable");
  assert.equal(scrubbed.inspection, undefined);
  assert.equal(journey.getView().kind, "unavailable");
});

test("P2-2: state.mjs and shell.mjs reject unregistered ghost routes, /govern/*, and .. path traversal", () => {
  const base = {
    tenantId: "tenant-a", environmentId: "prod",
    from: "2026-12-21T11:00:00Z", to: "2026-12-21T12:00:00Z",
    sources: ["edr"], query: "action=login",
  };
  for (const ghost of [
    "/investigate/case-timeline",
    "/investigate/nonexistent",
    "/govern/decisions",
    "/command",
    "/command/incident-detail/inc-1",
    "/studio/nonexistent",
    "/settings/unknown",
    "/investigate/cases/c1/extra",
  ]) {
    assert.throws(
      () => normalizeDeepLinkState({ ...base, returnTo: ghost }),
      (e) => e instanceof StateValidationError && e.code === "unsafe-return-path",
      `state.mjs must reject ghost/unregistered route ${ghost}`,
    );
  }
  for (const badInternal of ["/evil/../admin", "/admin", "/govern/decisions", "/investigate/nonexistent"]) {
    assert.throws(
      () => createShellModel(base, {
        kind: "permission-denied",
        capability: "event-search",
        reasonCode: "forbidden",
        requestAccessPath: badInternal,
      }),
      (e) => e instanceof ShellValidationError && e.code === "unsafe-internal-path",
      `shell.mjs must reject unsafe requestAccessPath ${badInternal}`,
    );
  }
});

test("P2-4: results.mjs role=grid keyboard navigation tracks DOM row order after prepend and reorder", () => {
  const doc = new FakeDocument();
  const mount = new FakeElement("div");
  const list = createResultRenderer(doc, mount, {});
  const rowA = { ref: "ev-a", source: "edr", tenantRef: "tenant-a", environmentRef: "prod", eventTime: "2026-12-21T11:00:00Z", summary: { host: "A" } };
  const rowB = { ref: "ev-b", source: "edr", tenantRef: "tenant-a", environmentRef: "prod", eventTime: "2026-12-21T11:01:00Z", summary: { host: "B" } };
  const rowC = { ref: "ev-c", source: "edr", tenantRef: "tenant-a", environmentRef: "prod", eventTime: "2026-12-21T11:02:00Z", summary: { host: "C" } };

  // Initial render: [A, B]
  list.render(createResultWindow([rowA, rowB]));
  // Re-render prepending C and reversing A/B: [C, B, A]
  list.render(createResultWindow([rowC, rowB, rowA]));

  const nodeC = list.getRowNode({ source: "edr", ref: "ev-c" });
  const nodeB = list.getRowNode({ source: "edr", ref: "ev-b" });
  const nodeA = list.getRowNode({ source: "edr", ref: "ev-a" });
  nodeC.focused = false;
  nodeB.focused = false;
  nodeA.focused = false;
  nodeC.dispatch("keydown", { key: "ArrowDown", preventDefault() {} });
  assert.equal(nodeB.focused, true, "ArrowDown from prepended row C must focus B");
  nodeB.dispatch("keydown", { key: "ArrowDown", preventDefault() {} });
  assert.equal(nodeA.focused, true, "ArrowDown from B must focus reordered row A");
  nodeC.focused = false;
  nodeA.dispatch("keydown", { key: "Home", preventDefault() {} });
  assert.equal(nodeC.focused, true, "Home must focus prepended first row C");
  nodeA.focused = false;
  nodeC.dispatch("keydown", { key: "End", preventDefault() {} });
  assert.equal(nodeA.focused, true, "End must focus reordered last row A");
  assert.deepEqual(list.visibleRefs(), ["ev-c", "ev-b", "ev-a"]);
  assert.deepEqual(list.visibleIdentities().map((i) => i.ref), ["ev-c", "ev-b", "ev-a"]);
});

test("CAP-STD-010: state.mjs accepts mounted /studio/skills and /studio/skills/{id} return routes while rejecting POST-only actions and execution verbs", () => {
  const base = {
    tenantId: "tenant-a", environmentId: "prod",
    from: "2026-12-21T11:00:00Z", to: "2026-12-21T12:00:00Z",
    sources: ["edr"], query: "action=login",
  };
  assert.equal(isMountedCMDRHTTPRoute("/studio/skills"), true);
  assert.equal(isMountedCMDRHTTPRoute("/studio/skills/sk-triage-01"), true);
  for (const okPath of ["/studio/skills", "/studio/skills/sk-triage-01", "/studio/skills/sk-triage-01?version=1.0.0"]) {
    const norm = normalizeDeepLinkState({ ...base, returnTo: okPath });
    assert.equal(norm.returnTo, okPath);
  }
  for (const postOnly of [
    "/studio/skills/create",
    "/studio/skills/update",
    "/studio/skills/version",
    "/studio/skills/validate",
    "/studio/skills/lifecycle",
    "/studio/skills/consumer-ref",
  ]) {
    assert.equal(isMountedCMDRHTTPRoute(postOnly), false, `POST-only route ${postOnly} must not be clickable GET`);
    assert.throws(
      () => normalizeDeepLinkState({ ...base, returnTo: postOnly }),
      (e) => e instanceof StateValidationError && e.code === "unsafe-return-path",
      `state.mjs must reject POST-only return route ${postOnly}`,
    );
  }
  for (const badPath of [
    "/studio/skills/invoke",
    "/studio/skills/execute",
    "/studio/skills/run",
    "/studio/skills/call",
    "/studio/skills/trigger",
    "/studio/skills/sk-triage-01/invoke",
    "/studio/skills/sk-triage-01/execute",
    "/studio/skills/",
  ]) {
    assert.equal(isMountedCMDRHTTPRoute(badPath), false, `isMountedCMDRHTTPRoute must reject ${badPath}`);
    assert.throws(
      () => normalizeDeepLinkState({ ...base, returnTo: badPath }),
      (e) => e instanceof StateValidationError && e.code === "unsafe-return-path",
      `state.mjs must reject ${badPath}`,
    );
  }
});
