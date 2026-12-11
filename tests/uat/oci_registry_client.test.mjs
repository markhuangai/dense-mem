import assert from "node:assert/strict";
import { createHash } from "node:crypto";
import { createServer } from "node:http";
import { test } from "node:test";
import {
  EMPTY_CONFIG_MEDIA_TYPE,
  MAX_CONFIG_BYTES,
  MAX_MANIFEST_BYTES,
  RegistryClient,
  parseBearerChallenge,
} from "../../.github/scripts/oci-registry-client.cjs";

function sha256(bytes) {
  return `sha256:${createHash("sha256").update(bytes).digest("hex")}`;
}

function makeBlob(value) {
  const bytes = Buffer.from(typeof value === "string" ? value : JSON.stringify(value), "utf8");
  return { bytes, digest: sha256(bytes), size: bytes.length };
}

function makeImageManifest(configBlob, extra = {}) {
  const manifest = {
    schemaVersion: 2,
    mediaType: "application/vnd.oci.image.manifest.v1+json",
    config: {
      mediaType: "application/vnd.oci.image.config.v1+json",
      digest: configBlob.digest,
      size: configBlob.size,
    },
    layers: [],
    ...extra,
  };
  return makeBlob(manifest);
}

function makeIndexManifest(descriptors) {
  return makeBlob({
    schemaVersion: 2,
    mediaType: "application/vnd.oci.image.index.v1+json",
    manifests: descriptors,
  });
}

async function listenServer(handler) {
  const server = createServer(handler);
  await new Promise((resolve) => server.listen(0, "127.0.0.1", resolve));
  const { port } = server.address();
  return {
    server,
    port,
    origin: `http://127.0.0.1:${port}`,
    close: async () => {
      server.closeAllConnections();
      await new Promise((resolve) => server.close(resolve));
    },
  };
}

test("constructor enforces HTTPS for non-loopback registries and rejects CR/LF credentials", () => {
  assert.throws(
    () => new RegistryClient({ image: "ghcr.io/markhuangai/dense-mem-preview", scheme: "http:" }),
    /non-loopback registry requires HTTPS/,
  );
  assert.throws(
    () => new RegistryClient({ image: "ghcr.io/markhuangai/dense-mem-preview", username: "bad\r\nuser", token: "tok" }),
    /registry username is invalid/,
  );
  assert.throws(
    () => new RegistryClient({ image: "ghcr.io/markhuangai/dense-mem-preview", token: "tok\nnext" }),
    /registry token is invalid/,
  );
  const client = new RegistryClient({ image: "ghcr.io/markhuangai/dense-mem-preview", token: "ghs_secret_token" });
  assert.equal(client.username, "x-access-token");
  assert.equal(client.scheme, "https:");
  assert.equal(client.lockedScope, "repository:markhuangai/dense-mem-preview:pull");
  assert.deepEqual(
    parseBearerChallenge('Bearer realm="https://ghcr.io/token",service="ghcr.io",scope="repository:a/b:pull"'),
    { realm: "https://ghcr.io/token", service: "ghcr.io", scope: "repository:a/b:pull" },
  );
});

test("Bearer token exchange coalesces 8 concurrent workers, refreshes once on 401 expiry, and locks pull scope", async (t) => {
  const secretToken = "ghs_SUPER_SECRET_CREDENTIAL_CANARY";
  const bearer1 = "bearer_token_gen_1_CANARY";
  const bearer2 = "bearer_token_gen_2_CANARY";
  const repo = "markhuangai/dense-mem-preview";
  const manifests = new Map();
  const blobs = new Map();
  for (let i = 0; i < 8; i += 1) {
    const config = makeBlob({
      config: {
        Labels: {
          "io.dense-mem.preview.pr": String(40 + i),
          "io.dense-mem.preview.head": "a".repeat(40),
          "io.dense-mem.preview.main": "b".repeat(40),
          "io.dense-mem.preview.run-id": "100",
          "io.dense-mem.preview.run-attempt": "1",
          "org.opencontainers.image.revision": "c".repeat(40),
        },
      },
    });
    const manifest = makeImageManifest(config);
    blobs.set(config.digest, config);
    manifests.set(manifest.digest, manifest);
  }

  let tokenCalls = 0;
  let activeBearer = bearer1;
  let forceExpireOnce = false;
  const tokenScopes = [];
  const tokenAuthHeaders = [];
  const events = [];

  const registryServer = await listenServer(async (req, res) => {
    const url = new URL(req.url, "http://127.0.0.1");
    if (url.pathname === "/token") {
      tokenCalls += 1;
      tokenScopes.push(url.searchParams.get("scope"));
      tokenAuthHeaders.push(req.headers.authorization || "");
      await new Promise((resolve) => setTimeout(resolve, 25));
      const issued = tokenCalls === 1 ? bearer1 : bearer2;
      activeBearer = issued;
      res.writeHead(200, { "Content-Type": "application/json" });
      res.end(JSON.stringify({ token: issued, expires_in: 300 }));
      return;
    }
    const auth = req.headers.authorization || "";
    const expiredTrigger = forceExpireOnce && auth === `Bearer ${bearer1}`;
    if (auth !== `Bearer ${activeBearer}` || expiredTrigger) {
      res.writeHead(401, {
        "Content-Type": "application/json",
        // Maliciously attempt to widen scope; client must ignore and lock to repository:<repo>:pull.
        "WWW-Authenticate": `Bearer realm="${registryServer.origin}/token",service="127.0.0.1",scope="repository:evil/other:push,pull"`,
      });
      res.end(JSON.stringify({ errors: [{ code: "UNAUTHORIZED", message: "auth required" }] }));
      return;
    }
    if (url.pathname.startsWith(`/v2/${repo}/manifests/`)) {
      const ref = url.pathname.split("/").at(-1);
      const entry = manifests.get(ref);
      if (!entry) {
        res.writeHead(404);
        res.end();
        return;
      }
      res.writeHead(200, {
        "Content-Type": "application/vnd.oci.image.manifest.v1+json",
        "Docker-Content-Digest": entry.digest,
      });
      res.end(req.method === "HEAD" ? undefined : entry.bytes);
      return;
    }
    if (url.pathname.startsWith(`/v2/${repo}/blobs/`)) {
      const ref = url.pathname.split("/").at(-1);
      const entry = blobs.get(ref);
      if (!entry) {
        res.writeHead(404);
        res.end();
        return;
      }
      res.writeHead(200, { "Content-Type": "application/vnd.oci.image.config.v1+json" });
      res.end(entry.bytes);
      return;
    }
    res.writeHead(404);
    res.end();
  });
  t.after(() => registryServer.close());

  const client = new RegistryClient({
    image: `127.0.0.1:${registryServer.port}/${repo}`,
    token: secretToken,
    concurrency: 8,
    logger: (level, event, fields) => events.push({ level, event, ...fields }),
  });

  const digests = [...manifests.keys()];
  const versions = digests.map((digest, idx) => ({ id: idx + 1, digest, tags: [] }));
  await client.scanVersions(versions);

  assert.equal(tokenCalls, 1, "cold startup must coalesce 8 workers into 1 token exchange");
  assert.deepEqual(tokenScopes, [`repository:${repo}:pull`]);
  assert.equal(
    tokenAuthHeaders[0],
    `Basic ${Buffer.from(`x-access-token:${secretToken}`, "utf8").toString("base64")}`,
  );
  assert.equal(client.diagnostics.tokenExchanges, 1);
  assert.ok(client.diagnostics.tokenCoalesced >= 1);
  assert.equal(client.diagnostics.manifestGets, 8);
  assert.equal(client.diagnostics.blobGets, 8);
  for (let i = 0; i < 8; i += 1) {
    assert.equal(versions[i].previewPr, 40 + i);
  }

  // Trigger mid-scan 401 expiry across 8 concurrent uncached HEAD calls (HEAD is never cached).
  forceExpireOnce = true;
  const headResults = await Promise.all(digests.map((digest) => client.head(`${client.image}@${digest}`)));
  assert.deepEqual(headResults, digests);
  assert.equal(tokenCalls, 2, "mid-scan 401 expiry across 8 concurrent calls must coalesce into 1 refresh");
  assert.equal(client.diagnostics.tokenExchanges, 2);
  assert.ok(client.diagnostics.unauthorizedRefreshes >= 1);

  const serializedLogs = JSON.stringify(events);
  assert.doesNotMatch(serializedLogs, new RegExp(secretToken));
  assert.doesNotMatch(serializedLogs, new RegExp(bearer1));
  assert.doesNotMatch(serializedLogs, new RegExp(bearer2));
  assert.ok(events.some((entry) => entry.event === "token_refresh" && entry.outcome === "success"));
});

test("permanent 401 fails fast after one refresh retry without leaking tokens", async (t) => {
  const secretToken = "ghs_PERM_401_CANARY";
  const bearer = "bearer_rejected_CANARY";
  let tokenCalls = 0;
  let manifestCalls = 0;

  const server = await listenServer((req, res) => {
    const url = new URL(req.url, "http://127.0.0.1");
    if (url.pathname === "/token") {
      tokenCalls += 1;
      res.writeHead(200, { "Content-Type": "application/json" });
      res.end(JSON.stringify({ token: bearer, expires_in: 60 }));
      return;
    }
    manifestCalls += 1;
    res.writeHead(401, {
      "Content-Type": "application/json",
      "WWW-Authenticate": `Bearer realm="${server.origin}/token",service="127.0.0.1"`,
    });
    res.end(JSON.stringify({ errors: [{ code: "UNAUTHORIZED", message: "denied" }] }));
  });
  t.after(() => server.close());

  const client = new RegistryClient({
    image: `127.0.0.1:${server.port}/markhuangai/dense-mem-preview`,
    token: secretToken,
  });
  await assert.rejects(
    client.manifest(`${client.image}:test-42`),
    (error) => error.status === 401 && error.oci_error_code === "UNAUTHORIZED" &&
      !error.message.includes(secretToken) && !error.message.includes(bearer),
  );
  assert.equal(tokenCalls, 1);
  assert.equal(manifestCalls, 2);
});

test("cross-origin 307 blob redirect strips Authorization, verifies SHA-256, and redacts SAS query strings", async (t) => {
  const sasSecret = "SUPER_SECRET_SAS_SIGNATURE_12345";
  const bearer = "bearer_redirect_CANARY";
  const config = makeBlob({ config: { Labels: { "org.opencontainers.image.revision": "a".repeat(40) } } });
  const manifest = makeImageManifest(config);
  const blobAuthHeaders = [];
  let failBlobServer = false;

  const blobServer = await listenServer((req, res) => {
    blobAuthHeaders.push(req.headers.authorization || null);
    if (failBlobServer) {
      res.writeHead(403, { "Content-Type": "text/plain" });
      res.end("forbidden");
      return;
    }
    res.writeHead(200, { "Content-Type": "application/octet-stream" });
    res.end(config.bytes);
  });
  t.after(() => blobServer.close());

  const registryServer = await listenServer((req, res) => {
    const url = new URL(req.url, "http://127.0.0.1");
    if (url.pathname === "/token") {
      res.writeHead(200, { "Content-Type": "application/json" });
      res.end(JSON.stringify({ token: bearer, expires_in: 300 }));
      return;
    }
    if (req.headers.authorization !== `Bearer ${bearer}`) {
      res.writeHead(401, {
        "WWW-Authenticate": `Bearer realm="${registryServer.origin}/token",service="127.0.0.1"`,
      });
      res.end();
      return;
    }
    if (url.pathname.endsWith(`/manifests/${manifest.digest}`)) {
      res.writeHead(200, {
        "Content-Type": "application/vnd.oci.image.manifest.v1+json",
        "Docker-Content-Digest": manifest.digest,
      });
      res.end(manifest.bytes);
      return;
    }
    if (url.pathname.includes("/blobs/")) {
      res.writeHead(307, {
        Location: `${blobServer.origin}/storage/blob?sig=${sasSecret}&se=2099-01-01`,
      });
      res.end();
      return;
    }
    if (url.pathname.endsWith("/manifests/loop")) {
      res.writeHead(307, { Location: `${registryServer.origin}${url.pathname}?sig=${sasSecret}` });
      res.end();
      return;
    }
    res.writeHead(404);
    res.end();
  });
  t.after(() => registryServer.close());

  const client = new RegistryClient({
    image: `127.0.0.1:${registryServer.port}/markhuangai/dense-mem-preview`,
    token: "ghs_redirect_test",
  });
  const labels = await client.labels(`${client.image}@${manifest.digest}`);
  assert.equal(labels["org.opencontainers.image.revision"], "a".repeat(40));
  assert.deepEqual(blobAuthHeaders, [null], "cross-origin redirect must strip Authorization");
  assert.equal(client.diagnostics.redirectsFollowed, 1);

  // Redirect loop fails closed without exposing query string.
  await assert.rejects(
    client.head(`${client.image}:loop`),
    (error) => /redirect limit \(5\) exceeded/.test(error.message) && !error.message.includes(sasSecret),
  );

  // Failed redirected blob request must not leak SAS query string in error message.
  failBlobServer = true;
  await assert.rejects(
    client.configBlob(`sha256:${"f".repeat(64)}`),
    (error) => error.status === 403 && !error.message.includes(sasSecret) && !error.message.includes(bearer),
  );
});

test("foreign realm, token-exchange redirect, and HTTPS-to-HTTP redirect downgrade fail closed", async () => {
  // Foreign realm on non-loopback HTTPS registry.
  const foreignRealmClient = new RegistryClient({
    image: "ghcr.io/markhuangai/dense-mem-preview",
    token: "ghs_secret_foreign",
    fetchImpl: async () => new Response(null, {
      status: 401,
      headers: {
        "WWW-Authenticate": 'Bearer realm="https://attacker.example/token",service="ghcr.io"',
      },
    }),
  });
  await assert.rejects(
    foreignRealmClient.head(`${foreignRealmClient.image}:test-42`),
    /realm origin does not match configured registry/,
  );

  // Token exchange receiving redirect fails closed (redirect: "error").
  let seenRedirectMode = null;
  const redirectTokenClient = new RegistryClient({
    image: "ghcr.io/markhuangai/dense-mem-preview",
    token: "ghs_secret_redirect_tok",
    fetchImpl: async (url, init) => {
      if (url.includes("/token")) {
        seenRedirectMode = init.redirect;
        throw new TypeError("fetch failed", { cause: new Error("unexpected redirect") });
      }
      return new Response(null, {
        status: 401,
        headers: {
          "WWW-Authenticate": 'Bearer realm="https://ghcr.io/token",service="ghcr.io"',
        },
      });
    },
  });
  await assert.rejects(redirectTokenClient.head(`${redirectTokenClient.image}:test-42`));
  assert.equal(seenRedirectMode, "error");

  // HTTPS-to-HTTP downgrade blocked even when targeting loopback.
  for (const target of ["http://127.0.0.1:5000/blob", "http://cdn.example/blob"]) {
    const downgradeClient = new RegistryClient({
      image: "ghcr.io/markhuangai/dense-mem-preview",
      fetchImpl: async () => new Response(null, { status: 307, headers: { Location: target } }),
    });
    await assert.rejects(
      downgradeClient.head(`${downgradeClient.image}:test-42`),
      /must not downgrade from HTTPS/,
    );
  }
});

test("digest mismatch, size caps, and missing config digest fail closed while explicit empty/attestation manifests return {}", async (t) => {
  const repo = "markhuangai/dense-mem-preview";
  const goodConfig = makeBlob({ config: { Labels: { "org.opencontainers.image.revision": "a".repeat(40) } } });
  const badDigestManifest = makeImageManifest(goodConfig);
  const wrongConfigDigest = `sha256:${"e".repeat(64)}`;
  const manifestPointingToWrongConfig = makeBlob({
    schemaVersion: 2,
    mediaType: "application/vnd.oci.image.manifest.v1+json",
    config: { mediaType: "application/vnd.oci.image.config.v1+json", digest: wrongConfigDigest, size: 10 },
    layers: [],
  });
  const missingConfigManifest = makeBlob({
    schemaVersion: 2,
    mediaType: "application/vnd.oci.image.manifest.v1+json",
    layers: [],
  });
  const emptyConfigManifest = makeBlob({
    schemaVersion: 2,
    mediaType: "application/vnd.oci.image.manifest.v1+json",
    config: { mediaType: EMPTY_CONFIG_MEDIA_TYPE, digest: `sha256:${"1".repeat(64)}`, size: 2 },
    layers: [],
  });
  const attestationManifest = makeBlob({
    schemaVersion: 2,
    mediaType: "application/vnd.oci.image.manifest.v1+json",
    annotations: { "vnd.docker.reference.type": "attestation-manifest" },
    layers: [],
  });
  const oversizedManifestDigest = `sha256:${"2".repeat(64)}`;
  const oversizedConfigDigest = `sha256:${"3".repeat(64)}`;
  const manifestPointingToOversizedConfig = makeBlob({
    schemaVersion: 2,
    mediaType: "application/vnd.oci.image.manifest.v1+json",
    config: { mediaType: "application/vnd.oci.image.config.v1+json", digest: oversizedConfigDigest, size: MAX_CONFIG_BYTES + 10 },
    layers: [],
  });

  const server = await listenServer((req, res) => {
    const url = new URL(req.url, "http://127.0.0.1");
    if (url.pathname.endsWith(`/manifests/${badDigestManifest.digest}`)) {
      res.writeHead(200, { "Content-Type": "application/vnd.oci.image.manifest.v1+json" });
      res.end(Buffer.from('{"corrupted":true}'));
      return;
    }
    if (url.pathname.endsWith(`/manifests/${oversizedManifestDigest}`)) {
      // Stream oversized payload without Content-Length to test streaming cap enforcement.
      res.writeHead(200, { "Content-Type": "application/vnd.oci.image.manifest.v1+json" });
      res.end(Buffer.alloc(MAX_MANIFEST_BYTES + 128, 0x20));
      return;
    }
    for (const item of [
      manifestPointingToWrongConfig,
      missingConfigManifest,
      emptyConfigManifest,
      attestationManifest,
      manifestPointingToOversizedConfig,
    ]) {
      if (url.pathname.endsWith(`/manifests/${item.digest}`)) {
        res.writeHead(200, {
          "Content-Type": "application/vnd.oci.image.manifest.v1+json",
          "Docker-Content-Digest": item.digest,
        });
        res.end(item.bytes);
        return;
      }
    }
    if (url.pathname.endsWith(`/blobs/${wrongConfigDigest}`)) {
      res.writeHead(200, { "Content-Type": "application/octet-stream" });
      res.end(Buffer.from('{"config":{"Labels":{}}}'));
      return;
    }
    if (url.pathname.endsWith(`/blobs/${oversizedConfigDigest}`)) {
      res.writeHead(200, {
        "Content-Type": "application/octet-stream",
        "Content-Length": String(MAX_CONFIG_BYTES + 10),
      });
      res.end(Buffer.alloc(MAX_CONFIG_BYTES + 10, 0x20));
      return;
    }
    res.writeHead(404);
    res.end();
  });
  t.after(() => server.close());

  const client = new RegistryClient({ image: `127.0.0.1:${server.port}/${repo}` });

  await assert.rejects(client.manifest(`${client.image}@${badDigestManifest.digest}`), /manifest digest mismatch/);
  await assert.rejects(client.manifest(`${client.image}@${oversizedManifestDigest}`), /exceeded the .* size limit/);
  await assert.rejects(client.labels(`${client.image}@${manifestPointingToWrongConfig.digest}`), /config blob digest mismatch/);
  await assert.rejects(client.labels(`${client.image}@${manifestPointingToOversizedConfig.digest}`), /exceeded the .* size limit/);
  await assert.rejects(client.labels(`${client.image}@${missingConfigManifest.digest}`), /missing a valid config digest/);

  assert.deepEqual(await client.labels(`${client.image}@${emptyConfigManifest.digest}`), {});
  assert.deepEqual(await client.labels(`${client.image}@${attestationManifest.digest}`), {});
  assert.deepEqual(
    await client.labels(`${client.image}@${missingConfigManifest.digest}`, "unknown/unknown", {
      descriptor: { platform: { os: "unknown", architecture: "unknown" } },
    }),
    {},
  );
});

test("transient 503/429 and socket resets retry with structured diagnostics, while Retry-After > 30s and AbortSignal fail fast", async (t) => {
  const repo = "markhuangai/dense-mem-preview";
  const config = makeBlob({ config: { Labels: { "org.opencontainers.image.revision": "d".repeat(40) } } });
  const manifest = makeImageManifest(config);
  const events = [];
  let mode = "transient";
  let attempts = 0;
  let onRetry = null;

  const server = await listenServer((req, res) => {
    attempts += 1;
    if (mode === "transient") {
      if (attempts === 1) {
        req.socket.destroy();
        return;
      }
      if (attempts === 2) {
        res.writeHead(503, { "Content-Type": "application/json", "Retry-After": "0" });
        res.end(JSON.stringify({ errors: [{ code: "TOOMANYREQUESTS" }] }));
        return;
      }
      res.writeHead(200, {
        "Content-Type": "application/vnd.oci.image.manifest.v1+json",
        "Docker-Content-Digest": manifest.digest,
      });
      res.end(req.method === "HEAD" ? undefined : manifest.bytes);
      return;
    }
    if (mode === "body_drop") {
      if (attempts === 1) {
        res.writeHead(200, {
          "Content-Type": "application/vnd.oci.image.manifest.v1+json",
          "Content-Length": String(manifest.bytes.length),
          "Docker-Content-Digest": manifest.digest,
        });
        res.write(manifest.bytes.subarray(0, 10));
        setTimeout(() => res.destroy(), 10);
        return;
      }
      res.writeHead(200, {
        "Content-Type": "application/vnd.oci.image.manifest.v1+json",
        "Docker-Content-Digest": manifest.digest,
      });
      res.end(manifest.bytes);
      return;
    }
    if (mode === "head_digest_mismatch") {
      res.writeHead(200, {
        "Content-Type": "application/vnd.oci.image.manifest.v1+json",
        "Docker-Content-Digest": `sha256:${"f".repeat(64)}`,
      });
      res.end();
      return;
    }
    if (mode === "long_retry_after") {
      res.writeHead(429, { "Retry-After": "31" });
      res.end();
      return;
    }
    if (mode === "abort_during_backoff") {
      res.writeHead(503, { "Retry-After": "5" });
      res.end();
      return;
    }
    res.writeHead(404);
    res.end();
  });
  t.after(() => server.close());

  const client = new RegistryClient({
    image: `127.0.0.1:${server.port}/${repo}`,
    logger: (level, event, fields) => {
      events.push({ level, event, ...fields });
      if (event === "retry" && typeof onRetry === "function") onRetry(fields);
    },
  });

  const body = await client.manifest(`${client.image}@${manifest.digest}`);
  assert.equal(body.config.digest, config.digest);
  assert.equal(attempts, 3);
  assert.equal(client.diagnostics.retries, 2);
  assert.equal(events.filter((e) => e.event === "retry").length, 2);
  assert.equal(events[1].ociErrorCode, "TOOMANYREQUESTS");

  // Mid-body socket drop after HTTP 200 headers is retried inside fetchWithRetry.
  mode = "body_drop";
  attempts = 0;
  client.manifestPromises.clear();
  const retriedBody = await client.manifest(`${client.image}@${manifest.digest}`);
  assert.equal(retriedBody.config.digest, config.digest);
  assert.equal(attempts, 2);

  // Digest-addressed HEAD must reject a mismatched Docker-Content-Digest.
  mode = "head_digest_mismatch";
  attempts = 0;
  await assert.rejects(
    client.head(`${client.image}@${manifest.digest}`),
    /manifest HEAD digest mismatch/,
  );

  mode = "long_retry_after";
  attempts = 0;
  await assert.rejects(
    client.head(`${client.image}:test-42`),
    /Retry-After exceeds the 30-second retry limit/,
  );
  assert.equal(attempts, 1);

  // Trigger abort deterministically from the retry event to prove delay() itself is cancelled.
  mode = "abort_during_backoff";
  attempts = 0;
  const controller = new AbortController();
  onRetry = () => controller.abort();
  const abortStarted = Date.now();
  await assert.rejects(
    client.head(`${client.image}:test-42`, { signal: controller.signal }),
    (error) => error.transport_code === "ABORTED" && /cancelled during retry delay/.test(error.message),
  );
  onRetry = null;
  assert.equal(attempts, 1);
  assert.ok(Date.now() - abortStarted < 2_000, "abort must interrupt retry delay promptly");
});

test("skipProtectedConfig prunes protected leaf fetches while recursing fail-closed into nested indexes and unknown mediaTypes", async (t) => {
  const repo = "markhuangai/dense-mem";
  const releaseLeafConfig = makeBlob({ config: { Labels: { "org.opencontainers.image.revision": "1".repeat(40) } } });
  const releaseLeaf = makeImageManifest(releaseLeafConfig);

  const nestedChildConfig = makeBlob({ config: { Labels: { "org.opencontainers.image.revision": "2".repeat(40) } } });
  const nestedChild = makeImageManifest(nestedChildConfig);
  const nestedIndex = makeIndexManifest([
    { mediaType: "application/vnd.oci.image.manifest.v1+json", digest: nestedChild.digest, platform: { os: "linux", architecture: "arm64" } },
  ]);

  const unknownMediaChildConfig = makeBlob({ config: { Labels: { "org.opencontainers.image.revision": "3".repeat(40) } } });
  const unknownMediaChild = makeImageManifest(unknownMediaChildConfig);
  const unknownMediaParent = makeIndexManifest([
    // No mediaType on child descriptor: must recurse fail-closed.
    { digest: unknownMediaChild.digest, platform: { os: "linux", architecture: "amd64" } },
  ]);

  const sharedPreviewConfig = makeBlob({
    config: {
      Labels: {
        "io.dense-mem.preview.pr": "88",
        "io.dense-mem.preview.head": "a".repeat(40),
        "io.dense-mem.preview.main": "b".repeat(40),
        "io.dense-mem.preview.run-id": "101",
        "io.dense-mem.preview.run-attempt": "1",
        "org.opencontainers.image.revision": "a".repeat(40),
      },
    },
  });
  const sharedLeaf = makeImageManifest(sharedPreviewConfig);
  const sharedOrphanIndex = makeIndexManifest([
    { mediaType: "application/vnd.oci.image.manifest.v1+json", digest: sharedLeaf.digest, platform: { os: "linux", architecture: "amd64" } },
  ]);

  const releaseRoot = makeIndexManifest([
    { mediaType: "application/vnd.oci.image.manifest.v1+json", digest: releaseLeaf.digest, platform: { os: "linux", architecture: "amd64" } },
    { mediaType: "application/vnd.oci.image.manifest.v1+json", digest: sharedLeaf.digest, platform: { os: "linux", architecture: "arm64" } },
    { mediaType: "application/vnd.oci.image.index.v1+json", digest: nestedIndex.digest },
    { digest: unknownMediaParent.digest },
  ]);

  const previewConfig = makeBlob({
    config: {
      Labels: {
        "io.dense-mem.preview.pr": "77",
        "io.dense-mem.preview.head": "a".repeat(40),
        "io.dense-mem.preview.main": "b".repeat(40),
        "io.dense-mem.preview.run-id": "99",
        "io.dense-mem.preview.run-attempt": "1",
        "org.opencontainers.image.revision": "a".repeat(40),
      },
    },
  });
  const previewLeaf = makeImageManifest(previewConfig);
  const previewRoot = makeIndexManifest([
    { mediaType: "application/vnd.oci.image.manifest.v1+json", digest: previewLeaf.digest, platform: { os: "linux", architecture: "amd64" } },
  ]);

  const allManifests = new Map([
    releaseLeaf, sharedLeaf, sharedOrphanIndex, nestedChild, nestedIndex, unknownMediaChild, unknownMediaParent, releaseRoot, previewLeaf, previewRoot,
  ].map((item) => [item.digest, item]));
  const allBlobs = new Map([
    releaseLeafConfig, sharedPreviewConfig, nestedChildConfig, unknownMediaChildConfig, previewConfig,
  ].map((item) => [item.digest, item]));
  const fetchedManifestDigests = [];
  const fetchedBlobDigests = [];

  const server = await listenServer((req, res) => {
    const url = new URL(req.url, "http://127.0.0.1");
    if (url.pathname.includes("/manifests/")) {
      const digest = url.pathname.split("/").at(-1);
      fetchedManifestDigests.push(digest);
      const item = allManifests.get(digest);
      res.writeHead(200, { "Content-Type": "application/vnd.oci.image.index.v1+json", "Docker-Content-Digest": item.digest });
      res.end(item.bytes);
      return;
    }
    if (url.pathname.includes("/blobs/")) {
      const digest = url.pathname.split("/").at(-1);
      fetchedBlobDigests.push(digest);
      const item = allBlobs.get(digest);
      res.writeHead(200, { "Content-Type": "application/octet-stream" });
      res.end(item.bytes);
      return;
    }
    res.writeHead(404);
    res.end();
  });
  t.after(() => server.close());

  const client = new RegistryClient({ image: `127.0.0.1:${server.port}/${repo}` });
  const versions = [
    { id: 1, digest: releaseRoot.digest, tags: ["v2.8.1"] },
    { id: 2, digest: releaseLeaf.digest, tags: [] },
    { id: 3, digest: nestedIndex.digest, tags: [] },
    { id: 4, digest: nestedChild.digest, tags: [] },
    { id: 5, digest: unknownMediaParent.digest, tags: [] },
    { id: 6, digest: unknownMediaChild.digest, tags: [] },
    { id: 7, digest: previewRoot.digest, tags: ["test-77"] },
    { id: 8, digest: previewLeaf.digest, tags: [] },
    { id: 9, digest: sharedOrphanIndex.digest, tags: [] },
    { id: 10, digest: sharedLeaf.digest, tags: [] },
  ];

  await client.scanVersions(versions, versions, { skipProtectedConfig: true });

  // Protected-only leaf manifests with explicit leaf mediaType were pruned; nested index and missing-mediaType descriptor were traversed fail-closed!
  assert.equal(fetchedManifestDigests.includes(releaseLeaf.digest), false, "explicit protected-only leaf manifest must be pruned");
  assert.equal(fetchedManifestDigests.includes(nestedIndex.digest), true, "nested index must be traversed");
  assert.equal(fetchedManifestDigests.includes(nestedChild.digest), false, "nested protected-only leaf manifest must be pruned");
  assert.equal(fetchedManifestDigests.includes(unknownMediaParent.digest), true, "descriptor without mediaType must be traversed fail-closed");
  assert.equal(fetchedManifestDigests.includes(unknownMediaChild.digest), true, "child descriptor without mediaType must be traversed fail-closed");

  // Unprotected preview leaf and leaf shared with an unprotected orphan index had config blobs fetched; protected-only leaves did not.
  assert.deepEqual(new Set(fetchedBlobDigests), new Set([previewConfig.digest, sharedPreviewConfig.digest]));

  // Complete child graph is preserved for protected roots, and preview ownership propagates even through shared leaves.
  assert.deepEqual(
    new Set(versions[0].children),
    new Set([releaseLeaf.digest, sharedLeaf.digest, nestedIndex.digest, unknownMediaParent.digest]),
  );
  assert.deepEqual(versions[2].children, [nestedChild.digest]);
  assert.deepEqual(versions[4].children, [unknownMediaChild.digest]);
  assert.equal(versions[6].previewPr, 77);
  assert.equal(versions[7].previewPr, 77);
  assert.equal(versions[8].previewPr, 88, "untagged orphan index must inherit previewPr from shared leaf");
  assert.equal(versions[9].previewPr, 88);
});
