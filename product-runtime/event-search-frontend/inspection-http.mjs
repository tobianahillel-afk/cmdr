// A single first-party, same-origin, bounded transport for read inspection and
// separately host-authorized *unexecuted* pivot drafts. No URL from the caller.
const INSPECT_ROUTE = "/investigate/event-inspection";
const PIVOT_ROUTE = "/investigate/event-inspection/pivot";
const MAX_RESPONSE_BYTES = 2 * 1024 * 1024;

// Typed transport error classifying HTTP/network outcomes without ever trusting
// ambiguous 404 responses as proof that read authorization still holds (INV-S07).
export class InspectionTransportError extends Error {
  constructor(code, status = 0) {
    super("inspection-unavailable");
    this.name = "InspectionTransportError";
    this.code = code;
    this.status = status;
  }
}

async function postAuthorizedJSON(fetchImpl, route, request, signal) {
  let response;
  try {
    response = await fetchImpl(route, {
      method: "POST",
      headers: { "Content-Type": "application/json", "Accept": "application/json" },
      credentials: "same-origin",
      redirect: "error",
      cache: "no-store",
      body: JSON.stringify(request),
      signal,
    });
  } catch (err) {
    if (err instanceof Error && err.name === "AbortError") {
      throw new InspectionTransportError("aborted", 0);
    }
    throw new InspectionTransportError("transport", 0);
  }
  // Distinguish explicit auth revocation (401/403) vs ambiguous anti-oracle denial (404)
  // vs transport/server errors while preserving uniform "inspection-unavailable" message.
  if (response?.status !== 200 || response.redirected === true ||
      response.type === "opaque" || response.type === "opaqueredirect" ||
      response.headers?.get("content-type")?.split(";", 1)[0].trim().toLowerCase() !== "application/json") {
    const status = typeof response?.status === "number" ? response.status : 0;
    if (status === 401 || status === 403) {
      throw new InspectionTransportError("revoked", status);
    }
    if (status === 404) {
      throw new InspectionTransportError("ambiguous-refusal", status);
    }
    throw new InspectionTransportError("transport", status);
  }
  const declaredLength = response.headers.get("content-length");
  if (declaredLength !== null && (!/^\d+$/.test(declaredLength) ||
      Number(declaredLength) > MAX_RESPONSE_BYTES)) {
    throw new InspectionTransportError("transport", response.status);
  }
  if (typeof response.body?.getReader !== "function") {
    throw new InspectionTransportError("transport", response.status);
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
        throw new InspectionTransportError("transport", response.status);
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
    return JSON.parse(new TextDecoder("utf-8", { fatal: true }).decode(bytes));
  } catch {
    throw new InspectionTransportError("transport", response.status);
  }
}

export function createInspectionHTTPTransport({ fetchImpl = globalThis.fetch } = {}) {
  if (typeof fetchImpl !== "function") throw new TypeError("fetch unavailable");
  return Object.freeze({
    inspect: (request, { signal } = {}) =>
      postAuthorizedJSON(fetchImpl, INSPECT_ROUTE, request, signal),
    // Callers cannot select an endpoint, permission, return origin or executor.
    draftPivot: (request, { signal } = {}) =>
      postAuthorizedJSON(fetchImpl, PIVOT_ROUTE, request, signal),
  });
}
