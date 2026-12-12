const required = (name) => {
  const value = process.env[name];
  if (!value) throw new Error(`missing ${name}`);
  return value;
};

export async function forwardEmbedding(payload, response, onUpstreamBody) {
  let baseURL, apiKey, model, dimensions, maxBatchItems;
  try {
    baseURL = required("DENSE_MEM_E2E_EMBEDDING_BASE_URL").replace(/\/$/, "");
    apiKey = required("DENSE_MEM_E2E_EMBEDDING_API_KEY");
    model = required("DENSE_MEM_E2E_EMBEDDING_MODEL");
    dimensions = Number(required("DENSE_MEM_E2E_EMBEDDING_DIMENSIONS"));
    maxBatchItems = Number(required("DENSE_MEM_E2E_EMBEDDING_MAX_BATCH_ITEMS"));
  } catch {
    return { status: 503, body: { error: { message: "embedding upstream is not configured" } } };
  }
  const input = payload?.input;
  if (!Number.isSafeInteger(dimensions) || dimensions < 1 ||
      !Number.isSafeInteger(maxBatchItems) || maxBatchItems < 1 ||
      payload?.model !== model ||
      (process.env.DENSE_MEM_E2E_EMBEDDING_OMIT_DIMENSIONS === "true"
        ? Object.hasOwn(payload, "dimensions") : payload?.dimensions !== dimensions) ||
      !Array.isArray(input) || input.length < 1 || input.length > maxBatchItems ||
      input.some((item) => typeof item !== "string")) {
    return { status: 400, body: { error: { message: "invalid embedding fixture request" } } };
  }

  const controller = new AbortController();
  const started = performance.now();
  const timing = { phase: "upstream_headers" };
  const abort = () => {
    timing.client_close_ms = performance.now() - started;
    controller.abort();
  };
  response.once("close", abort);
  try {
    const upstream = await fetch(`${baseURL}/embeddings`, {
      method: "POST",
      headers: { authorization: `Bearer ${apiKey}`, "content-type": "application/json" },
      body: JSON.stringify({ model, input }),
      signal: AbortSignal.any([controller.signal, AbortSignal.timeout(60_000)]),
    });
    timing.headers_ms = performance.now() - started;
    if (!upstream.ok) {
      return { status: upstream.status, body: { error: { message: `embedding upstream returned status ${upstream.status}` } }, timing };
    }
    timing.phase = "upstream_body";
    onUpstreamBody?.();
    const body = await upstream.json();
    timing.body_ms = performance.now() - started - timing.headers_ms;
    timing.phase = "complete";
    return { status: 200, body, timing };
  } catch {
    timing.outcome = controller.signal.aborted ? "client_closed" : "upstream_unavailable";
    return { status: 502, body: { error: { message: "embedding upstream unavailable" } }, timing };
  } finally {
    timing.elapsed_ms = performance.now() - started;
    response.off("close", abort);
  }
}
