import assert from "node:assert/strict";
import test from "node:test";

import {
  normalizeDeepLinkState,
  parseDeepLink,
  scrubContextOnScopeChange,
  serializeDeepLinkState,
  StateValidationError,
} from "./state.mjs";

function validState() {
  return {
    tenantId: "tenant-a",
    environmentId: "prod-eu",
    from: "2026-09-24T10:00:00+02:00",
    to: "2026-09-24T11:00:00+02:00",
    query: "opaque query / not a selected dialect",
    sources: ["edr", "firewall", "edr"],
    filters: {
      severity: ["high", "critical", "high"],
      "event.kind": "alert",
    },
    activeRef: "telemetry-event:evt-42",
    returnTo: "/investigate/case/42?tab=evidence#event",
  };
}

test("round-trip-is-deterministic", () => {
  const first = serializeDeepLinkState(validState());
  const parsed = parseDeepLink(first, { tenantId: "tenant-a", environmentId: "prod-eu" });
  const second = serializeDeepLinkState(parsed);
  assert.equal(second, first);
  assert.deepEqual(parsed.sources, ["edr", "firewall"]);
  assert.deepEqual(parsed.filters.severity, ["critical", "high"]);
});

test("refresh-reconstruction-preserves-deep-link-state", () => {
  const url = serializeDeepLinkState(validState());
  const reconstructed = parseDeepLink(url);
  assert.equal(reconstructed.tenantId, "tenant-a");
  assert.equal(reconstructed.environmentId, "prod-eu");
  assert.equal(reconstructed.from, "2026-09-24T08:00:00.000Z");
  assert.equal(reconstructed.to, "2026-09-24T09:00:00.000Z");
  assert.equal(reconstructed.query, validState().query);
  assert.equal(reconstructed.returnTo, validState().returnTo);
  assert.ok(Object.isFrozen(reconstructed));
  assert.ok(Object.isFrozen(reconstructed.filters));
});

test("tenant-mismatch-is-rejected", () => {
  const url = serializeDeepLinkState(validState());
  assert.throws(
    () => parseDeepLink(url, { tenantId: "tenant-b" }),
    (error) => error instanceof StateValidationError && error.code === "tenant-mismatch",
  );
});

test("tenant-wildcard-is-rejected", () => {
  const state = validState();
  state.tenantId = "*";
  assert.throws(
    () => normalizeDeepLinkState(state),
    (error) => error instanceof StateValidationError && error.code === "wildcard-scope",
  );
});

test("environment-mismatch-is-rejected", () => {
  const url = serializeDeepLinkState(validState());
  assert.throws(
    () => parseDeepLink(url, { environmentId: "prod-us" }),
    (error) => error instanceof StateValidationError && error.code === "environment-mismatch",
  );
});

test("authorization-state-cannot-be-deeplinked", () => {
  const safe = serializeDeepLinkState(validState());
  assert.throws(
    () => parseDeepLink(`${safe}&permission=perm.investigate.search.execute`),
    (error) => error instanceof StateValidationError && error.code === "unknown-url-field",
  );
  assert.throws(
    () => serializeDeepLinkState({ ...validState(), permission: "admin" }),
    (error) => error instanceof StateValidationError && error.code === "unknown-state-field",
  );
});

test("transient-state-is-excluded-from-url", () => {
  const safe = serializeDeepLinkState(validState());
  for (const value of ["request-123", "focus-row-9", "window-20-40"]) {
    assert.equal(safe.includes(value), false);
  }
  assert.throws(
    () => serializeDeepLinkState({ ...validState(), inFlightRequestId: "request-123" }),
    (error) => error instanceof StateValidationError && error.code === "unknown-state-field",
  );
});

test("source-wildcard-and-empty-sources-are-rejected", () => {
  assert.throws(() => normalizeDeepLinkState({ ...validState(), sources: [] }));
  assert.throws(() => normalizeDeepLinkState({ ...validState(), sources: ["*"] }));
});

test("time-range-must-be-ordered", () => {
  assert.throws(() =>
    normalizeDeepLinkState({
      ...validState(),
      from: "2026-09-24T11:00:00Z",
      to: "2026-09-24T10:00:00Z",
    }),
  );
});

test("duplicate-singleton-url-state-is-rejected", () => {
  const url = serializeDeepLinkState(validState());
  assert.throws(() => parseDeepLink(`${url}&tenant=tenant-a`));
});

test("external-return-url-is-rejected", () => {
  assert.throws(() =>
    normalizeDeepLinkState({ ...validState(), returnTo: "//evil.example/path" }),
  );
  assert.throws(() =>
    normalizeDeepLinkState({ ...validState(), returnTo: "https://evil.example/path" }),
  );
});

test("unsafe-filter-key-is-rejected", () => {
  const url = serializeDeepLinkState(validState());
  assert.throws(() => parseDeepLink(`${url}&filter.__proto__=polluted`));
});

test("query-and-filter-values-remain-opaque", () => {
  const state = normalizeDeepLinkState({
    ...validState(),
    query: "field:* AND raw=\"<value>\"",
    filters: { syntax: ["*", "a:b", "<literal>"] },
  });
  const roundTrip = parseDeepLink(serializeDeepLinkState(state));
  assert.equal(roundTrip.query, state.query);
  assert.deepEqual(roundTrip.filters.syntax, ["*", "<literal>", "a:b"]);
});

test("scope-change-scrubs-active-object-and-incompatible-return-path", () => {
  const base = validState();
  const same = scrubContextOnScopeChange(base, { tenantId: "tenant-a", environmentId: "prod-eu" });
  assert.equal(same.scrubbed, false);
  assert.equal(same.environmentChoiceRequired, false);
  assert.equal(same.state.activeRef, base.activeRef);

  // Tenant switch WITHOUT explicit environment MUST require environment choice and drop Tenant A's env/filters/sources/query!
  const tenantOnly = scrubContextOnScopeChange(base, { tenantId: "tenant-b" });
  assert.equal(tenantOnly.scrubbed, true);
  assert.equal(tenantOnly.reason, "tenant-changed");
  assert.equal(tenantOnly.environmentChoiceRequired, true);
  assert.equal(tenantOnly.tenantId, "tenant-b");
  assert.equal(tenantOnly.state, undefined);

  // Tenant switch WITH explicit environment, sources, and query clears Tenant A's filters, activeRef, and returnTo!
  const tenantExplicit = scrubContextOnScopeChange(base, {
    tenantId: "tenant-b",
    environmentId: "prod-us",
    sources: ["siem"],
    query: "tenant-b fresh query",
  });
  assert.equal(tenantExplicit.scrubbed, true);
  assert.equal(tenantExplicit.reason, "tenant-changed");
  assert.equal(tenantExplicit.environmentChoiceRequired, false);
  assert.equal(tenantExplicit.state.tenantId, "tenant-b");
  assert.equal(tenantExplicit.state.environmentId, "prod-us");
  assert.deepEqual(tenantExplicit.state.sources, ["siem"]);
  assert.equal(tenantExplicit.state.query, "tenant-b fresh query");
  assert.deepEqual(tenantExplicit.state.filters, Object.create(null));
  assert.equal(tenantExplicit.state.activeRef, undefined);
  assert.equal(tenantExplicit.state.returnTo, undefined);

  // Tenant switch WITH env but missing explicit query/sources MUST fail closed (never inherit Tenant A's query/sources)!
  assert.throws(
    () => scrubContextOnScopeChange(base, { tenantId: "tenant-b", environmentId: "prod-us" }),
    StateValidationError,
  );

  const envChanged = scrubContextOnScopeChange(base, { environmentId: "staging-eu" });
  assert.equal(envChanged.scrubbed, true);
  assert.equal(envChanged.reason, "environment-changed");
  assert.equal(envChanged.state.activeRef, undefined);
  assert.equal(envChanged.state.returnTo, undefined);

  // Only clean /settings or /settings/<safe-segment> survives env change; query/fragment/encoded/deep refs are scrubbed!
  const settingsRoot = scrubContextOnScopeChange(
    { ...base, returnTo: "/settings" },
    { environmentId: "staging-eu" },
  );
  assert.equal(settingsRoot.state.returnTo, "/settings");
  const settingsRetained = scrubContextOnScopeChange(
    { ...base, returnTo: "/settings/general" },
    { environmentId: "staging-eu" },
  );
  assert.equal(settingsRetained.scrubbed, true);
  assert.equal(settingsRetained.state.returnTo, "/settings/general");

  for (const unsafeReturn of [
    "/settings/secrets?ref=prod-sec-1#obj=42",
    "/settings/secrets#obj=42",
    "/settings/secrets/sec-prod-1",
  ]) {
    const scrubbed = scrubContextOnScopeChange(
      { ...base, returnTo: unsafeReturn },
      { environmentId: "staging-eu" },
    );
    assert.equal(scrubbed.state.returnTo, undefined, `must scrub ${unsafeReturn}`);
  }
  // CTX-02: traversal, encoded-slash, trailing-slash, and unregistered return routes fail closed upfront during deep-link normalization!
  for (const invalidReturn of ["/settings/..", "/settings/", "/settings/secrets%2Fsec-prod-1", "/admin/panel", "/debug/vars"]) {
    assert.throws(
      () => normalizeDeepLinkState({ ...base, returnTo: invalidReturn }),
      (error) => error instanceof StateValidationError && error.code === "unsafe-return-path",
      `must reject ${invalidReturn}`,
    );
  }

  // Unknown fields on nextScope and non-plain nextScope MUST fail closed!
  assert.throws(() => scrubContextOnScopeChange(base, null), StateValidationError);
  assert.throws(
    () => scrubContextOnScopeChange(base, { tenantId: "tenant-b", extra: "bad" }),
    (error) => error instanceof StateValidationError && error.code === "unknown-scope-field",
  );
});
