const MAX_RESULT_WINDOW = 200;
const MAX_SUMMARY_FIELDS = 24;
const MAX_TEXT_LENGTH = 4096;
const SAFE_FIELD = /^[A-Za-z0-9_.:-]{1,128}$/u;
const BLOCKED_FIELD_KEYS = new Set(["__proto__", "prototype", "constructor"]);

export class ResultValidationError extends Error {
  constructor(code, message) {
    super(message);
    this.name = "ResultValidationError";
    this.code = code;
  }
}

export function resultIdentityKey(item) {
  if (!isPlainObject(item)) {
    throw invalid("invalid-result", "result identity requires a plain object");
  }
  const tenant = typeof item.tenantRef === "string" ? item.tenantRef.trim() : "";
  const env = typeof item.environmentRef === "string" ? item.environmentRef.trim() : "";
  const source = requiredText("result source", item.source, 256);
  const ref = requiredText("result ref", item.ref, 512);
  return JSON.stringify([tenant, env, source, ref]);
}

export function normalizeResultProjection(input) {
  if (!isPlainObject(input)) {
    throw invalid("invalid-result", "result projection must be a plain object");
  }
  rejectUnknown(input, new Set(["ref", "eventTime", "ingestedTime", "source", "tenantRef", "environmentRef", "summary"]));
  const summary = normalizeSummary(input.summary ?? {});
  const out = {
    ref: requiredText("result ref", input.ref, 512),
    eventTime: normalizeInstant(input.eventTime),
    source: requiredText("result source", input.source, 256),
    summary,
  };
  if (input.tenantRef !== undefined) {
    out.tenantRef = requiredText("result tenantRef", input.tenantRef, 256);
  }
  if (input.environmentRef !== undefined) {
    out.environmentRef = requiredText("result environmentRef", input.environmentRef, 256);
  }
  if (input.ingestedTime !== undefined) {
    out.ingestedTime = normalizeInstant(input.ingestedTime);
  }
  return freezeDeep(out);
}

export function normalizeResultCollection(items) {
  if (!Array.isArray(items)) {
    throw invalid("invalid-results", "results must be an array");
  }
  const keys = new Set();
  const normalized = [];
  for (const item of items) {
    const result = normalizeResultProjection(item);
    const key = resultIdentityKey(result);
    if (keys.has(key)) {
      throw invalid("duplicate-result-ref", `duplicate result identity: ${result.source}/${result.ref}`);
    }
    keys.add(key);
    normalized.push(result);
  }
  return Object.freeze(normalized);
}

export function createResultWindow(items, options = {}) {
  const normalized = normalizeResultCollection(items);
  if (!isPlainObject(options)) {
    throw invalid("invalid-window", "window options must be a plain object");
  }
  rejectUnknown(options, new Set(["start", "size", "anchorRef", "anchorSource", "anchorOffset"]));
  const size = boundedInteger("window size", options.size ?? 50, 1, MAX_RESULT_WINDOW);
  let start = boundedInteger("window start", options.start ?? 0, 0, Number.MAX_SAFE_INTEGER);
  let anchorRef = optionalText(options.anchorRef, 512);
  let anchorSource = optionalText(options.anchorSource, 256);
  let anchorOffset = boundedInteger("anchor offset", options.anchorOffset ?? 0, 0, size - 1);

  const matchesAnchor = (item) =>
    item.ref === anchorRef && (anchorSource === undefined || item.source === anchorSource);

  if (anchorRef !== undefined) {
    const anchorIndex = normalized.findIndex(matchesAnchor);
    if (anchorIndex >= 0) {
      start = Math.max(0, anchorIndex - anchorOffset);
    } else {
      anchorRef = undefined;
      anchorSource = undefined;
      anchorOffset = 0;
    }
  }
  start = Math.min(start, normalized.length);
  const end = Math.min(normalized.length, start + size);
  const rows = Object.freeze(normalized.slice(start, end));
  if (anchorRef === undefined && rows.length > 0) {
    anchorRef = rows[0].ref;
    anchorSource = rows[0].source;
    anchorOffset = 0;
  } else if (anchorRef !== undefined) {
    const visibleIndex = rows.findIndex(matchesAnchor);
    if (visibleIndex < 0) {
      anchorRef = rows[0]?.ref;
      anchorSource = rows[0]?.source;
      anchorOffset = 0;
    } else {
      anchorOffset = visibleIndex;
      anchorSource = rows[visibleIndex].source;
    }
  }

  return freezeDeep({
    total: normalized.length,
    start,
    end,
    size,
    beforeCount: start,
    afterCount: normalized.length - end,
    anchorRef,
    anchorSource,
    anchorOffset,
    rows,
  });
}

export function anchorResultWindow(windowState, visibleOffset) {
  validateWindowState(windowState);
  if (windowState.rows.length === 0) {
    return windowState;
  }
  const offset = boundedInteger("visible anchor offset", visibleOffset, 0, windowState.rows.length - 1);
  return freezeDeep({
    ...windowState,
    anchorRef: windowState.rows[offset].ref,
    anchorSource: windowState.rows[offset].source,
    anchorOffset: offset,
  });
}

export function reconcileResultWindow(previousWindow, nextItems) {
  validateWindowState(previousWindow);
  return createResultWindow(nextItems, {
    start: previousWindow.start,
    size: previousWindow.size,
    anchorRef: previousWindow.anchorRef,
    anchorSource: previousWindow.anchorSource,
    anchorOffset: previousWindow.anchorOffset,
  });
}

export function createIncrementalScheduler(schedule = queueMicrotask) {
  if (typeof schedule !== "function") {
    throw invalid("invalid-scheduler", "schedule must be a function");
  }
  let pending = false;
  let latest;

  return Object.freeze({
    submit(task) {
      if (typeof task !== "function") {
        throw invalid("invalid-task", "scheduled update must be a function");
      }
      latest = task;
      if (pending) {
        return;
      }
      pending = true;
      schedule(() => {
        pending = false;
        const run = latest;
        latest = undefined;
        if (run !== undefined) {
          run();
        }
      });
    },
    cancel() {
      latest = undefined;
    },
    isPending() {
      return pending;
    },
  });
}

export function createResultRenderer(document, mount, options = {}) {
  if (!document || typeof document.createElement !== "function") {
    throw invalid("invalid-document", "a DOM-compatible document is required");
  }
  if (!mount || typeof mount.append !== "function") {
    throw invalid("invalid-mount", "a DOM-compatible mount point is required");
  }
  const opts = isPlainObject(options) ? options : {};
  const onSelect = typeof opts.onSelect === "function" ? opts.onSelect : undefined;
  let selectedRef = isPlainObject(opts.selectedRef) && typeof opts.selectedRef.ref === "string" && typeof opts.selectedRef.source === "string"
    ? { ref: opts.selectedRef.ref, source: opts.selectedRef.source }
    : (typeof opts.selectedRef === "string" && opts.selectedRef !== "" ? opts.selectedRef : undefined);

  const section = element(document, "section", { "aria-labelledby": "event-search-results-heading" });
  const heading = element(document, "h2", { id: "event-search-results-heading" }, "Search results");
  const status = element(document, "p", { "aria-live": "polite" });
  const table = element(document, "table", { role: "grid", "aria-label": "Event Search results" });
  const caption = element(document, "caption", {}, "Windowed telemetry result projections");
  const head = element(document, "thead");
  const headerRow = element(document, "tr");
  for (const label of ["Event time", "Source", "Event reference", "Summary"]) {
    headerRow.append(element(document, "th", { scope: "col" }, label));
  }
  head.append(headerRow);
  const body = element(document, "tbody");
  table.append(caption, head, body);
  section.append(heading, status, table);
  mount.append(section);

  const nodes = new Map(); // composite key -> { node, ref, source }
  let renderedOrder = []; // exact DOM row order matching current render(windowState)

  function focusRowAtIndex(nextIndex) {
    if (renderedOrder.length === 0) return false;
    const clamped = Math.max(0, Math.min(renderedOrder.length - 1, nextIndex));
    const target = renderedOrder[clamped]?.node;
    if (target && typeof target.focus === "function") {
      target.focus();
      return true;
    }
    return false;
  }

  function handleRowKeyNavigation(currentNode, event) {
    const key = event?.key;
    if (key !== "ArrowDown" && key !== "ArrowUp" && key !== "Home" && key !== "End") {
      return false;
    }
    const currentIndex = renderedOrder.findIndex((entry) => entry.node === currentNode);
    if (currentIndex < 0) return false;
    event.preventDefault?.();
    if (key === "ArrowDown") return focusRowAtIndex(currentIndex + 1);
    if (key === "ArrowUp") return focusRowAtIndex(currentIndex - 1);
    if (key === "Home") return focusRowAtIndex(0);
    if (key === "End") return focusRowAtIndex(renderedOrder.length - 1);
    return false;
  }

  function resolveKey(refOrSelector) {
    if (refOrSelector === undefined || refOrSelector === null) {
      return undefined;
    }
    if (isPlainObject(refOrSelector) && typeof refOrSelector.source === "string" && typeof refOrSelector.ref === "string") {
      const exactKey = resultIdentityKey(refOrSelector);
      if (nodes.has(exactKey)) {
        return exactKey;
      }
      if (refOrSelector.tenantRef === undefined && refOrSelector.environmentRef === undefined) {
        const matches = [];
        for (const [key, entry] of nodes.entries()) {
          if (entry.source === refOrSelector.source && entry.ref === refOrSelector.ref) {
            matches.push(key);
          }
        }
        return matches.length === 1 ? matches[0] : undefined;
      }
      return undefined;
    }
    if (typeof refOrSelector === "string") {
      if (nodes.has(refOrSelector)) {
        return refOrSelector;
      }
      const matches = [];
      for (const [key, entry] of nodes.entries()) {
        if (entry.ref === refOrSelector) {
          matches.push(key);
        }
      }
      return matches.length === 1 ? matches[0] : undefined;
    }
    return undefined;
  }

  function isSelectedEntry(key, entry) {
    if (selectedRef === undefined) {
      return false;
    }
    const resolved = resolveKey(selectedRef);
    return resolved !== undefined && resolved === key;
  }

  return Object.freeze({
    render(windowState) {
      validateWindowState(windowState);
      const scrollTop = Number.isFinite(mount.scrollTop) ? mount.scrollTop : undefined;
      table.setAttribute("aria-rowcount", String(windowState.total));
      status.textContent = windowState.total === 0
        ? "No result projections are available."
        : `Showing results ${windowState.start + 1}–${windowState.end} of ${windowState.total}.`;

      const desired = new Set();
      const nextOrder = [];
      for (let index = 0; index < windowState.rows.length; index += 1) {
        const result = windowState.rows[index];
        const key = resultIdentityKey(result);
        desired.add(key);
        let entry = nodes.get(key);
        if (entry === undefined) {
          const row = createResultRow(document, result, onSelect, handleRowKeyNavigation);
          entry = { node: row, ref: result.ref, source: result.source };
          nodes.set(key, entry);
        } else {
          updateResultRow(entry.node, result);
        }
        nextOrder.push(entry);
        entry.node.setAttribute("aria-rowindex", String(windowState.start + index + 1));
        body.append(entry.node);
      }
      renderedOrder = nextOrder;

      for (const [key, entry] of [...nodes.entries()]) {
        if (!desired.has(key)) {
          entry.node.remove();
          nodes.delete(key);
        }
      }
      const resolvedSelectedKey = resolveKey(selectedRef);
      for (const [key, entry] of nodes.entries()) {
        entry.node.setAttribute("aria-selected", resolvedSelectedKey !== undefined && resolvedSelectedKey === key ? "true" : "false");
      }
      if (scrollTop !== undefined) {
        mount.scrollTop = scrollTop;
      }
      return freezeDeep({
        rendered: windowState.rows.length,
        total: windowState.total,
        beforeCount: windowState.beforeCount,
        afterCount: windowState.afterCount,
      });
    },
    getRowNode(refOrSelector) {
      const key = resolveKey(refOrSelector);
      return key !== undefined ? nodes.get(key)?.node : undefined;
    },
    setSelected(refOrSelector) {
      if (isPlainObject(refOrSelector) && typeof refOrSelector.ref === "string" && typeof refOrSelector.source === "string") {
        selectedRef = { ref: refOrSelector.ref, source: refOrSelector.source };
      } else {
        selectedRef = typeof refOrSelector === "string" && refOrSelector !== "" ? refOrSelector : undefined;
      }
      for (const [key, entry] of nodes.entries()) {
        entry.node.setAttribute("aria-selected", isSelectedEntry(key, entry) ? "true" : "false");
      }
    },
    focusRow(refOrSelector) {
      const key = resolveKey(refOrSelector);
      const row = key !== undefined ? nodes.get(key)?.node : undefined;
      if (row && typeof row.focus === "function") {
        row.focus();
        return true;
      }
      return false;
    },
    visibleRefs() {
      return Object.freeze([...nodes.values()].map((entry) => entry.ref));
    },
    visibleIdentities() {
      return Object.freeze([...nodes.values()].map((entry) => Object.freeze({ source: entry.source, ref: entry.ref })));
    },
  });
}

function createResultRow(document, result, onSelect, onKeyNav) {
  const row = element(document, "tr", {
    "data-result-ref": result.ref,
    "data-result-source": result.source,
    tabindex: "0",
    "aria-selected": "false",
  });
  row.append(
    element(document, "td"),
    element(document, "td"),
    element(document, "td"),
    element(document, "td"),
  );
  updateResultRow(row, result);
  if (typeof row.addEventListener === "function") {
    if (typeof onSelect === "function") {
      row.addEventListener("click", () => onSelect(result.ref, row, { source: result.source, ref: result.ref }));
    }
    row.addEventListener("keydown", (event) => {
      if (typeof onKeyNav === "function" && onKeyNav(row, event)) {
        return;
      }
      if (typeof onSelect === "function" && (event?.key === "Enter" || event?.key === " ")) {
        event.preventDefault?.();
        onSelect(result.ref, row, { source: result.source, ref: result.ref });
      }
    });
  }
  return row;
}

function updateResultRow(row, result) {
  if (!Array.isArray(row.children) && typeof row.children?.length !== "number") {
    throw invalid("invalid-row", "result row must expose child cells");
  }
  const cells = [...row.children];
  if (cells.length !== 4) {
    throw invalid("invalid-row", "result row must contain four cells");
  }
  cells[0].textContent = result.eventTime;
  cells[1].textContent = result.source;
  cells[2].textContent = result.ref;
  cells[3].textContent = formatSummary(result.summary);
}

function formatSummary(summary) {
  return Object.entries(summary)
    .map(([key, value]) => `${key}=${value}`)
    .join(" · ");
}

function normalizeSummary(value) {
  if (!isPlainObject(value)) {
    throw invalid("invalid-summary", "result summary must be a plain object");
  }
  const entries = Object.entries(value);
  if (entries.length > MAX_SUMMARY_FIELDS) {
    throw invalid("summary-too-wide", `result summary exceeds ${MAX_SUMMARY_FIELDS} fields`);
  }
  const normalized = {};
  entries.sort(([left], [right]) => left.localeCompare(right));
  for (const [key, raw] of entries) {
    if (BLOCKED_FIELD_KEYS.has(key) || !SAFE_FIELD.test(key)) {
      throw invalid("unsafe-summary-key", `unsafe summary field: ${key}`);
    }
    normalized[key] = normalizeSummaryValue(raw);
  }
  return freezeDeep(normalized);
}

function normalizeSummaryValue(value) {
  if (value === null) {
    return "null";
  }
  if (typeof value === "string") {
    return requiredText("summary value", value, MAX_TEXT_LENGTH);
  }
  if (typeof value === "number" && Number.isFinite(value)) {
    return String(value);
  }
  if (typeof value === "boolean") {
    return String(value);
  }
  throw invalid("invalid-summary-value", "summary values must be scalar strings, finite numbers, booleans, or null");
}

function normalizeInstant(value) {
  const text = requiredText("event time", value, 128);
  const millis = Date.parse(text);
  if (!Number.isFinite(millis)) {
    throw invalid("invalid-event-time", "event time must be an RFC3339-compatible instant");
  }
  return new Date(millis).toISOString();
}

function optionalText(value, maxLength) {
  if (value === undefined || value === null || value === "") {
    return undefined;
  }
  return requiredText("text", value, maxLength);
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

function validateWindowState(value) {
  if (
    !value ||
    typeof value !== "object" ||
    !Array.isArray(value.rows) ||
    !Number.isSafeInteger(value.start) ||
    !Number.isSafeInteger(value.end) ||
    !Number.isSafeInteger(value.total) ||
    !Number.isSafeInteger(value.size)
  ) {
    throw invalid("invalid-window", "normalized result window is required");
  }
}

function rejectUnknown(input, allowed) {
  for (const key of Object.keys(input)) {
    if (!allowed.has(key)) {
      throw invalid("unknown-result-field", `unknown result field: ${key}`);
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

function freezeDeep(value) {
  if (value && typeof value === "object" && !Object.isFrozen(value)) {
    for (const child of Object.values(value)) {
      freezeDeep(child);
    }
    Object.freeze(value);
  }
  return value;
}

function element(document, tag, attributes = {}, text) {
  const node = document.createElement(tag);
  for (const [name, value] of Object.entries(attributes)) {
    node.setAttribute(name, String(value));
  }
  if (text !== undefined) {
    node.textContent = String(text);
  }
  return node;
}

function invalid(code, message) {
  return new ResultValidationError(code, message);
}
