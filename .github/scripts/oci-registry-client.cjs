"use strict";

const { execFile } = require("node:child_process");
const { createHash } = require("node:crypto");
const { performance } = require("node:perf_hooks");
const { setTimeout: delay } = require("node:timers/promises");
const { isPreviewTag } = require("./image-release-policy.cjs");

const DIGEST_PATTERN = /^sha256:[0-9a-f]{64}$/;
const TAG_PATTERN = /^[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}$/;
const REPO_PATH_PATTERN = /^[a-z0-9]+(?:[._-][a-z0-9]+)*(?:\/[a-z0-9]+(?:[._-][a-z0-9]+)*)*$/;
const OCI_ERROR_CODE_PATTERN = /^[A-Z0-9_]{1,64}$/;
const TEST_TAG_PATTERN = /^test-([1-9][0-9]*)$/;
const PREVIEW_LABELS = Object.freeze([
  "io.dense-mem.preview.pr",
  "io.dense-mem.preview.head",
  "io.dense-mem.preview.main",
  "io.dense-mem.preview.run-id",
  "io.dense-mem.preview.run-attempt",
]);
const MANIFEST_ACCEPT = [
  "application/vnd.oci.image.index.v1+json",
  "application/vnd.docker.distribution.manifest.list.v2+json",
  "application/vnd.oci.image.manifest.v1+json",
  "application/vnd.docker.distribution.manifest.v2+json",
].join(", ");
const CONFIG_ACCEPT = [
  "application/vnd.oci.image.config.v1+json",
  "application/vnd.docker.container.image.v1+json",
  "application/octet-stream",
].join(", ");
const LEAF_MANIFEST_MEDIA_TYPES = new Set([
  "application/vnd.oci.image.manifest.v1+json",
  "application/vnd.docker.distribution.manifest.v2+json",
]);
const EMPTY_CONFIG_MEDIA_TYPE = "application/vnd.oci.empty.v1+json";
const MAX_MANIFEST_BYTES = 4 * 1024 * 1024;
const MAX_CONFIG_BYTES = 1 * 1024 * 1024;
const MAX_TOKEN_BYTES = 1 * 1024 * 1024;
const MAX_ERROR_BODY_BYTES = 64 * 1024;
const MAX_REDIRECTS = 5;
const REDIRECT_STATUSES = new Set([301, 302, 303, 307, 308]);
const TRANSIENT_STATUSES = new Set([429, 500, 502, 503, 504]);
const TRANSIENT_TRANSPORT_CODES = new Set([
  "ECONNRESET", "ECONNREFUSED", "ETIMEDOUT", "EAI_AGAIN", "ENETUNREACH", "EPIPE",
  "UND_ERR_SOCKET", "UND_ERR_CONNECT_TIMEOUT", "UND_ERR_HEADERS_TIMEOUT", "UND_ERR_BODY_TIMEOUT", "TIMEOUT",
]);

function testPrFromTag(tag) {
  const match = TEST_TAG_PATTERN.exec(tag || "");
  return match ? Number(match[1]) : null;
}

function labelsPreviewPr(labels) {
  const value = labels?.["io.dense-mem.preview.pr"];
  const pr = testPrFromTag(`test-${value}`);
  if (pr === null) return null;
  for (const label of PREVIEW_LABELS) {
    if (typeof labels[label] !== "string" || labels[label].trim() === "") return null;
  }
  return pr;
}

async function mapWithConcurrency(values, concurrency, mapper) {
  const results = new Array(values.length);
  let next = 0;
  const worker = async () => {
    while (next < values.length) {
      const index = next;
      next += 1;
      results[index] = await mapper(values[index], index);
    }
  };
  await Promise.all(Array.from({ length: Math.min(Math.max(1, concurrency), values.length) }, worker));
  return results;
}

function isLoopbackHost(hostname) {
  const normalized = String(hostname || "").toLowerCase();
  return normalized === "127.0.0.1" || normalized === "localhost" || normalized === "::1" || normalized === "[::1]";
}

function parseImageLocation(image, schemeOption) {
  if (typeof image !== "string" || !image || image.trim() !== image || /[\s\x00-\x1f\x7f?#]/.test(image)) {
    throw new Error("registry image reference is invalid");
  }
  const slash = image.indexOf("/");
  if (slash <= 0 || slash === image.length - 1) {
    throw new Error("registry image must include host and repository path");
  }
  const host = image.slice(0, slash);
  const repoPath = image.slice(slash + 1);
  if (host.includes("@") || !REPO_PATH_PATTERN.test(repoPath)) {
    throw new Error("registry image host or repository path is invalid");
  }
  let parsed;
  try {
    parsed = new URL(`http://${host}`);
  } catch {
    throw new Error("registry host is invalid");
  }
  if (parsed.username || parsed.password || parsed.pathname !== "/" || parsed.host !== host) {
    throw new Error("registry host is invalid");
  }
  const loopback = isLoopbackHost(parsed.hostname);
  const scheme = schemeOption || (loopback ? "http:" : "https:");
  if (scheme !== "https:" && !(scheme === "http:" && loopback)) {
    throw new Error("non-loopback registry requires HTTPS");
  }
  return {
    host,
    hostname: parsed.hostname.toLowerCase(),
    repoPath,
    loopback,
    scheme,
    registryOrigin: `${scheme}//${host}`,
  };
}

function parseBearerChallenge(header) {
  if (typeof header !== "string") return null;
  const trimmed = header.trim();
  if (!/^bearer\s+/i.test(trimmed)) return null;
  const rest = trimmed.replace(/^bearer\s+/i, "");
  const params = {};
  const pattern = /([A-Za-z][A-Za-z0-9_-]*)=(?:"([^"\\]*(?:\\.[^"\\]*)*)"|([^,\s]+))/g;
  let match;
  while ((match = pattern.exec(rest)) !== null) {
    const key = match[1].toLowerCase();
    const rawValue = match[2] !== undefined ? match[2].replace(/\\(.)/g, "$1") : match[3];
    params[key] = rawValue;
  }
  return params.realm ? params : null;
}

function parseRetryAfterMilliseconds(header) {
  if (header === null || header === undefined) return null;
  const milliseconds = /^\d+(\.\d+)?$/.test(header)
    ? Number(header) * 1_000
    : Math.max(0, Date.parse(header) - Date.now());
  return Number.isNaN(milliseconds) ? null : milliseconds;
}

async function readBoundedBytes(response, maxBytes, label) {
  const lengthHeader = response.headers.get("content-length");
  if (lengthHeader !== null && /^\d+$/.test(lengthHeader) && Number(lengthHeader) > maxBytes) {
    await response.body?.cancel();
    throw new Error(`OCI ${label} exceeded the ${maxBytes}-byte size limit`);
  }
  if (!response.body || typeof response.body.getReader !== "function") {
    const buffer = Buffer.from(await response.arrayBuffer());
    if (buffer.length > maxBytes) {
      throw new Error(`OCI ${label} exceeded the ${maxBytes}-byte size limit`);
    }
    return buffer;
  }
  const reader = response.body.getReader();
  const chunks = [];
  let total = 0;
  try {
    for (;;) {
      const { done, value } = await reader.read();
      if (done) break;
      total += value.byteLength;
      if (total > maxBytes) {
        await reader.cancel();
        throw new Error(`OCI ${label} exceeded the ${maxBytes}-byte size limit`);
      }
      chunks.push(Buffer.from(value.buffer, value.byteOffset, value.byteLength));
    }
  } finally {
    reader.releaseLock();
  }
  return Buffer.concat(chunks, total);
}

async function extractOciErrorCode(response) {
  const contentType = response.headers.get("content-type") || "";
  if (!contentType.toLowerCase().includes("json")) {
    await response.body?.cancel();
    return null;
  }
  try {
    const bytes = await readBoundedBytes(response, MAX_ERROR_BODY_BYTES, "error");
    const body = JSON.parse(bytes.toString("utf8"));
    const code = body?.errors?.[0]?.code;
    return typeof code === "string" && OCI_ERROR_CODE_PATTERN.test(code) ? code : null;
  } catch {
    return null;
  }
}

function isAttestationOrEmpty(manifestBody, descriptor, platform) {
  if (manifestBody?.config?.mediaType === EMPTY_CONFIG_MEDIA_TYPE) return true;
  if (manifestBody?.annotations?.["vnd.docker.reference.type"] === "attestation-manifest") return true;
  if (descriptor?.annotations?.["vnd.docker.reference.type"] === "attestation-manifest") return true;
  if (descriptor?.platform?.os === "unknown") return true;
  if (platform === "unknown/unknown") return true;
  return false;
}

function platformString(platform) {
  if (!platform?.os || !platform?.architecture) return "";
  return platform.variant
    ? `${platform.os}/${platform.architecture}/${platform.variant}`
    : `${platform.os}/${platform.architecture}`;
}

function matchesPlatform(descriptor, requested) {
  if (!requested || !descriptor?.platform?.os || !descriptor?.platform?.architecture) return false;
  const base = `${descriptor.platform.os}/${descriptor.platform.architecture}`;
  const full = platformString(descriptor.platform);
  return requested === full || requested === base;
}

class RegistryClient {
  constructor({
    image,
    username = "",
    token = "",
    binary = process.env.REGCTL_BIN || "regctl",
    scheme = null,
    concurrency = 8,
    requestTimeoutMilliseconds = 30_000,
    detachTimeoutMilliseconds = 60_000,
    logger = null,
    fetchImpl = null,
  }) {
    const location = parseImageLocation(image, scheme);
    if (typeof username !== "string" || /[\r\n]/.test(username)) {
      throw new Error("registry username is invalid");
    }
    if (typeof token !== "string" || /[\r\n]/.test(token)) {
      throw new Error("registry token is invalid");
    }
    this.image = image;
    this.host = location.host;
    this.hostname = location.hostname;
    this.repoPath = location.repoPath;
    this.loopback = location.loopback;
    this.scheme = location.scheme;
    this.registryOrigin = location.registryOrigin;
    this.username = token ? (username || "x-access-token") : username;
    this.token = token;
    this.binary = binary;
    this.concurrency = concurrency;
    this.requestTimeoutMilliseconds = requestTimeoutMilliseconds;
    this.detachTimeoutMilliseconds = detachTimeoutMilliseconds;
    this.logger = logger;
    this.fetchImpl = fetchImpl;
    this.lockedScope = `repository:${this.repoPath}:pull`;
    this.manifestPromises = new Map();
    this.blobPromises = new Map();
    this.tokenCache = new Map();
    this.tokenRefreshes = new Map();
    this.tokenGeneration = 0;
    this.diagnostics = {
      tokenExchanges: 0,
      tokenCoalesced: 0,
      unauthorizedRefreshes: 0,
      manifestGets: 0,
      manifestHeads: 0,
      blobGets: 0,
      cacheHits: 0,
      redirectsFollowed: 0,
      retries: 0,
      regctlDetachCalls: 0,
    };
  }

  emit(level, event, fields = {}) {
    if (typeof this.logger === "function") {
      this.logger(level, event, fields);
    }
  }

  getFetch() {
    return this.fetchImpl || globalThis.fetch;
  }

  parseRef(ref) {
    if (typeof ref !== "string" || !ref || /[\s\x00-\x1f\x7f?#]/.test(ref)) {
      throw new Error("OCI reference is invalid");
    }
    if (ref.startsWith(`${this.image}@`)) {
      const digest = ref.slice(this.image.length + 1);
      if (!DIGEST_PATTERN.test(digest)) throw new Error("OCI digest reference is invalid");
      return { type: "digest", value: digest };
    }
    if (ref.startsWith(`${this.image}:`)) {
      const rest = ref.slice(this.image.length + 1);
      const at = rest.indexOf("@");
      const tag = at === -1 ? rest : rest.slice(0, at);
      if (!TAG_PATTERN.test(tag)) throw new Error("OCI tag reference is invalid");
      if (at !== -1) {
        const digest = rest.slice(at + 1);
        if (!DIGEST_PATTERN.test(digest)) throw new Error("OCI digest reference is invalid");
        return { type: "digest", value: digest, tag };
      }
      return { type: "tag", value: tag };
    }
    throw new Error("OCI reference does not match configured image repository");
  }

  validateRealmUrl(realm) {
    let url;
    try {
      url = new URL(realm);
    } catch {
      throw new Error("OCI authentication realm URL is invalid");
    }
    if (url.username || url.password || url.hash) {
      throw new Error("OCI authentication realm URL contains forbidden components");
    }
    if (this.scheme === "https:" && url.protocol !== "https:") {
      throw new Error("OCI authentication realm must use HTTPS");
    }
    if (this.loopback) {
      if ((url.protocol !== "https:" && url.protocol !== "http:") || !isLoopbackHost(url.hostname) || url.hostname.toLowerCase() !== this.hostname) {
        throw new Error("OCI authentication realm host does not match loopback registry");
      }
      return url;
    }
    if (url.protocol !== "https:" || url.origin !== this.registryOrigin) {
      throw new Error("OCI authentication realm origin does not match configured registry");
    }
    return url;
  }

  validateRedirectUrl(location, currentUrl) {
    let nextUrl;
    try {
      nextUrl = new URL(location, currentUrl);
    } catch {
      throw new Error("OCI redirect target URL is invalid");
    }
    if (nextUrl.username || nextUrl.password) {
      throw new Error("OCI redirect target must not contain credentials");
    }
    if (this.scheme === "https:") {
      if (nextUrl.protocol !== "https:") {
        throw new Error("OCI redirect must not downgrade from HTTPS");
      }
      return nextUrl;
    }
    if (nextUrl.protocol === "https:") return nextUrl;
    if (nextUrl.protocol === "http:" && this.loopback && isLoopbackHost(nextUrl.hostname)) {
      return nextUrl;
    }
    throw new Error("OCI redirect protocol is not permitted");
  }

  getCachedToken() {
    const entry = this.tokenCache.get(this.lockedScope);
    if (entry && entry.expiresAt > Date.now()) return entry;
    return null;
  }

  async refreshToken(challengeHeader, failedGeneration, signal) {
    const challenge = parseBearerChallenge(challengeHeader);
    if (!challenge) {
      const error = new Error("OCI registry returned 401 without a valid Bearer challenge");
      error.status = 401;
      throw error;
    }
    const existing = this.getCachedToken();
    if (existing && existing.generation > failedGeneration) {
      this.diagnostics.tokenCoalesced += 1;
      return existing;
    }
    const realmUrl = this.validateRealmUrl(challenge.realm);
    const service = typeof challenge.service === "string" && !/[\r\n\x00-\x1f\x7f]/.test(challenge.service) && challenge.service.length <= 256
      ? challenge.service : "";
    const refreshKey = `${realmUrl.origin}${realmUrl.pathname}|${service}|${this.lockedScope}`;
    const inflight = this.tokenRefreshes.get(refreshKey);
    if (inflight) {
      inflight.waiters += 1;
      this.diagnostics.tokenCoalesced += 1;
      return inflight.promise;
    }

    const tokenUrl = new URL(realmUrl.toString());
    tokenUrl.searchParams.set("scope", this.lockedScope);
    if (service) tokenUrl.searchParams.set("service", service);
    const targetLabel = `${tokenUrl.origin}${tokenUrl.pathname}`;
    const state = { waiters: 0, promise: null };
    const started = performance.now();

    state.promise = (async () => {
      const headers = { Accept: "application/json" };
      if (this.token) {
        headers.Authorization = `Basic ${Buffer.from(`${this.username}:${this.token}`, "utf8").toString("base64")}`;
      }
      const { response, bytes } = await this.fetchWithRetry({
        url: tokenUrl.toString(),
        method: "GET",
        headers,
        operation: "token_exchange",
        targetLabel,
        followRedirects: false,
        maxBytes: MAX_TOKEN_BYTES,
        bodyLabel: "token response",
        signal,
      });
      let payload;
      try {
        payload = JSON.parse(bytes.toString("utf8"));
      } catch {
        throw new Error(`OCI token exchange at ${targetLabel} returned invalid JSON`);
      }
      const bearer = typeof payload?.token === "string" && payload.token
        ? payload.token
        : (typeof payload?.access_token === "string" && payload.access_token ? payload.access_token : "");
      if (!bearer || /[\r\n]/.test(bearer)) {
        throw new Error(`OCI token exchange at ${targetLabel} returned no usable Bearer token`);
      }
      const rawExpires = Number(payload?.expires_in);
      const expiresInSec = Number.isFinite(rawExpires) && rawExpires > 0 ? rawExpires : 60;
      const ttlMilliseconds = Math.max(5, expiresInSec - 30) * 1_000;
      this.tokenGeneration += 1;
      const entry = {
        token: bearer,
        expiresAt: Date.now() + ttlMilliseconds,
        generation: this.tokenGeneration,
      };
      this.tokenCache.set(this.lockedScope, entry);
      this.diagnostics.tokenExchanges += 1;
      this.emit("INFO", "token_refresh", {
        scope: this.lockedScope,
        coalescedWaiters: state.waiters,
        durationMs: Math.round(performance.now() - started),
        expiresInSec,
        outcome: "success",
        status: response.status,
      });
      return entry;
    })().catch((error) => {
      this.emit("WARN", "token_refresh", {
        scope: this.lockedScope,
        coalescedWaiters: state.waiters,
        durationMs: Math.round(performance.now() - started),
        expiresInSec: null,
        outcome: "failure",
        status: error.status ?? null,
      });
      throw error;
    }).finally(() => {
      this.tokenRefreshes.delete(refreshKey);
    });

    this.tokenRefreshes.set(refreshKey, state);
    return state.promise;
  }

  async fetchWithRetry({
    url,
    method,
    headers,
    operation,
    targetLabel,
    followRedirects,
    maxBytes = null,
    bodyLabel = "",
    signal,
  }) {
    const fetchFn = this.getFetch();
    const attempts = 3;
    for (let attempt = 1; attempt <= attempts; attempt += 1) {
      const timeout = AbortSignal.timeout(this.requestTimeoutMilliseconds);
      const combinedSignal = signal ? AbortSignal.any([signal, timeout]) : timeout;
      let retryAfter = null;
      let responseStatus;
      let ociErrorCode = null;
      try {
        let currentUrl = new URL(url);
        let response;
        for (let hop = 0; ; hop += 1) {
          const requestHeaders = { ...headers };
          if (operation !== "token_exchange" && currentUrl.origin !== this.registryOrigin) {
            delete requestHeaders.Authorization;
          }
          response = await fetchFn(currentUrl.toString(), {
            method,
            headers: requestHeaders,
            redirect: followRedirects ? "manual" : "error",
            signal: combinedSignal,
          });
          if (followRedirects && REDIRECT_STATUSES.has(response.status)) {
            if (method !== "GET" && method !== "HEAD") {
              await response.body?.cancel();
              throw new Error(`OCI redirect is not permitted for ${method}`);
            }
            const location = response.headers.get("location");
            await response.body?.cancel();
            if (!location) {
              throw new Error(`OCI redirect ${response.status} for ${targetLabel} is missing Location`);
            }
            if (hop >= MAX_REDIRECTS) {
              throw new Error(`OCI redirect limit (${MAX_REDIRECTS}) exceeded for ${targetLabel}`);
            }
            currentUrl = this.validateRedirectUrl(location, currentUrl);
            this.diagnostics.redirectsFollowed += 1;
            continue;
          }
          break;
        }
        if (response.status === 401 && operation !== "token_exchange") {
          return { response, bytes: null };
        }
        if (!response.ok) {
          responseStatus = response.status;
          retryAfter = parseRetryAfterMilliseconds(response.headers.get("retry-after"));
          ociErrorCode = await extractOciErrorCode(response);
          const error = new Error("OCI registry returned a failure status");
          error.status = response.status;
          error.oci_error_code = ociErrorCode;
          throw error;
        }
        const bytes = maxBytes !== null ? await readBoundedBytes(response, maxBytes, bodyLabel) : null;
        return { response, bytes };
      } catch (cause) {
        if (cause.status === undefined && cause.message?.startsWith("OCI ")) {
          throw cause;
        }
        const code = signal?.aborted ? "ABORTED"
          : timeout.aborted ? "TIMEOUT" : cause.cause?.code || cause.code;
        const transport = typeof code === "string" && /^[A-Z][A-Z0-9_]{0,63}$/.test(code)
          ? code : "INVALID_RESPONSE";
        const status = responseStatus || cause.status;
        const ociCode = ociErrorCode || cause.oci_error_code || null;
        const prefix = status ? `OCI registry ${status}` : "OCI registry transport failure";
        const error = new Error(
          `${prefix} for ${method} ${targetLabel} failed after ${attempt} attempt(s); transport=${transport}` +
          (ociCode ? `; oci_code=${ociCode}` : ""),
        );
        error.status = status;
        error.transport_code = transport;
        error.oci_error_code = ociCode;
        error.attempts = attempt;
        const transient = status ? TRANSIENT_STATUSES.has(status) : TRANSIENT_TRANSPORT_CODES.has(transport);
        if (retryAfter !== null && retryAfter > 30_000) {
          error.message += "; Retry-After exceeds the 30-second retry limit";
          throw error;
        }
        if (!transient || signal?.aborted || attempt === attempts) throw error;
        const backoffMs = Math.max(1_000 * attempt, retryAfter || 0);
        this.diagnostics.retries += 1;
        this.emit("WARN", "retry", {
          component: "oci_registry",
          operation,
          method,
          target: targetLabel,
          status: status ?? null,
          ociErrorCode: ociCode,
          transportCode: transport,
          attempt,
          maxAttempts: attempts,
          retryAfterMs: retryAfter,
          backoffMs,
        });
        try {
          await delay(backoffMs, undefined, { signal });
        } catch {
          const cancelled = new Error(`OCI registry request for ${method} ${targetLabel} cancelled during retry delay after ${attempt} attempt(s); transport=ABORTED`);
          cancelled.transport_code = "ABORTED";
          cancelled.attempts = attempt;
          throw cancelled;
        }
      }
    }
  }

  async registryRequest({ path, method, accept, operation, targetLabel, maxBytes = null, bodyLabel = "", signal }) {
    const url = `${this.registryOrigin}${path}`;
    for (let authAttempt = 0; authAttempt < 2; authAttempt += 1) {
      const cached = this.getCachedToken();
      const headers = {};
      if (accept) headers.Accept = accept;
      if (cached) headers.Authorization = `Bearer ${cached.token}`;
      const result = await this.fetchWithRetry({
        url,
        method,
        headers,
        operation,
        targetLabel,
        followRedirects: true,
        maxBytes,
        bodyLabel,
        signal,
      });
      const { response } = result;
      if (response.status !== 401) return result;
      const challenge = response.headers.get("www-authenticate");
      const ociCode = await extractOciErrorCode(response);
      if (authAttempt === 1 || !parseBearerChallenge(challenge)) {
        const error = new Error(
          `OCI registry 401 for ${method} ${targetLabel} failed after ${authAttempt + 1} auth attempt(s)` +
          (ociCode ? `; oci_code=${ociCode}` : ""),
        );
        error.status = 401;
        error.oci_error_code = ociCode;
        error.attempts = authAttempt + 1;
        throw error;
      }
      if (cached) this.diagnostics.unauthorizedRefreshes += 1;
      await this.refreshToken(challenge, cached ? cached.generation : 0, signal);
    }
  }

  async head(ref, options = {}) {
    const parsed = this.parseRef(ref);
    const targetLabel = `${this.repoPath}:${parsed.value}`;
    const { response } = await this.registryRequest({
      path: `/v2/${this.repoPath}/manifests/${parsed.value}`,
      method: "HEAD",
      accept: MANIFEST_ACCEPT,
      operation: "manifest_head",
      targetLabel,
      signal: options.signal,
    });
    await response.body?.cancel();
    this.diagnostics.manifestHeads += 1;
    const digest = response.headers.get("docker-content-digest") || "";
    if (!DIGEST_PATTERN.test(digest)) {
      throw new Error(`OCI manifest HEAD for ${targetLabel} returned an invalid digest`);
    }
    if (parsed.type === "digest" && digest !== parsed.value) {
      throw new Error(`OCI manifest HEAD digest mismatch for ${targetLabel}`);
    }
    return digest;
  }

  async manifest(ref, options = {}) {
    const parsed = this.parseRef(ref);
    if (parsed.type === "digest" && this.manifestPromises.has(parsed.value)) {
      this.diagnostics.cacheHits += 1;
      return this.manifestPromises.get(parsed.value);
    }
    const fetchManifest = (async () => {
      const targetLabel = `${this.repoPath}@${parsed.value}`;
      const { response, bytes } = await this.registryRequest({
        path: `/v2/${this.repoPath}/manifests/${parsed.value}`,
        method: "GET",
        accept: MANIFEST_ACCEPT,
        operation: "manifest_get",
        targetLabel,
        maxBytes: MAX_MANIFEST_BYTES,
        bodyLabel: "manifest",
        signal: options.signal,
      });
      const actualDigest = `sha256:${createHash("sha256").update(bytes).digest("hex")}`;
      if (parsed.type === "digest" && actualDigest !== parsed.value) {
        throw new Error(`OCI manifest digest mismatch for ${targetLabel}`);
      }
      const headerDigest = response.headers.get("docker-content-digest");
      if (headerDigest && headerDigest !== actualDigest) {
        throw new Error(`OCI manifest header digest mismatch for ${targetLabel}`);
      }
      this.diagnostics.manifestGets += 1;
      try {
        return JSON.parse(bytes.toString("utf8"));
      } catch {
        throw new Error(`OCI manifest for ${targetLabel} is not valid JSON`);
      }
    })();

    if (parsed.type === "digest") {
      this.manifestPromises.set(parsed.value, fetchManifest);
      fetchManifest.catch(() => {
        if (this.manifestPromises.get(parsed.value) === fetchManifest) {
          this.manifestPromises.delete(parsed.value);
        }
      });
    }
    return fetchManifest;
  }

  async configBlob(digest, options = {}) {
    if (!DIGEST_PATTERN.test(digest || "")) {
      throw new Error("OCI config digest is invalid");
    }
    if (this.blobPromises.has(digest)) {
      this.diagnostics.cacheHits += 1;
      return this.blobPromises.get(digest);
    }
    const fetchBlob = (async () => {
      const targetLabel = `${this.repoPath}/blobs/${digest}`;
      const { bytes } = await this.registryRequest({
        path: `/v2/${this.repoPath}/blobs/${digest}`,
        method: "GET",
        accept: CONFIG_ACCEPT,
        operation: "blob_get",
        targetLabel,
        maxBytes: MAX_CONFIG_BYTES,
        bodyLabel: "config blob",
        signal: options.signal,
      });
      const actualDigest = `sha256:${createHash("sha256").update(bytes).digest("hex")}`;
      if (actualDigest !== digest) {
        throw new Error(`OCI config blob digest mismatch for ${targetLabel}`);
      }
      this.diagnostics.blobGets += 1;
      try {
        return JSON.parse(bytes.toString("utf8"));
      } catch {
        throw new Error(`OCI config blob for ${targetLabel} is not valid JSON`);
      }
    })();

    this.blobPromises.set(digest, fetchBlob);
    fetchBlob.catch(() => {
      if (this.blobPromises.get(digest) === fetchBlob) {
        this.blobPromises.delete(digest);
      }
    });
    return fetchBlob;
  }

  async labels(ref, platform, options = {}) {
    const manifestBody = await this.manifest(ref, options);
    if (Array.isArray(manifestBody?.manifests) && manifestBody.manifests.length > 0) {
      const descriptor = manifestBody.manifests.find((child) => matchesPlatform(child, platform));
      if (!descriptor || !DIGEST_PATTERN.test(descriptor.digest || "")) {
        throw new Error(`OCI manifest index has no matching platform ${platform || "(unspecified)"}`);
      }
      return this.labels(`${this.image}@${descriptor.digest}`, platformString(descriptor.platform) || platform, {
        ...options,
        descriptor,
      });
    }
    if (isAttestationOrEmpty(manifestBody, options.descriptor, platform)) {
      return {};
    }
    const configDigest = manifestBody?.config?.digest;
    if (!DIGEST_PATTERN.test(configDigest || "")) {
      throw new Error("OCI image manifest is missing a valid config digest");
    }
    const config = await this.configBlob(configDigest, options);
    return config?.config?.Labels || {};
  }

  runRegctl(args) {
    return new Promise((resolve, reject) => {
      execFile(
        this.binary,
        args,
        { encoding: "utf8", timeout: this.detachTimeoutMilliseconds, maxBuffer: 4 * 1024 * 1024 },
        (error, stdout) => {
          if (error) {
            const detail = error.killed ? "timed out" : `exit code ${error.code ?? "unknown"}`;
            reject(new Error(`regctl ${args.slice(0, 2).join(" ")} failed (${detail})`));
            return;
          }
          resolve((stdout || "").trim());
        },
      );
    });
  }

  async detachTag(digest, tag, suffix) {
    const target = `${this.image}:${tag}`;
    const source = `${this.image}@${digest}`;
    const previewPr = testPrFromTag(tag);
    if (previewPr === null) throw new Error(`cannot detach a non-preview tag: ${tag}`);
    const labels = [
      "--label", `io.dense-mem.preview.pr=${previewPr}`,
      "--label", `io.dense-mem.preview.head=cleanup-${suffix}`,
      "--label", `io.dense-mem.preview.main=cleanup-${suffix}`,
      "--label", `io.dense-mem.preview.run-id=${suffix}`,
      "--label", "io.dense-mem.preview.run-attempt=1",
      "--label", `org.opencontainers.image.version=cleanup-${suffix}`,
    ];
    await this.runRegctl(["image", "mod", source, "--create", target, ...labels]);
    this.diagnostics.regctlDetachCalls += 1;
    const newDigest = await this.head(target);
    if (!DIGEST_PATTERN.test(newDigest) || newDigest === digest) {
      throw new Error(`detaching ${target} did not create a new manifest`);
    }
    return newDigest;
  }

  async scanVersions(versions, roots = versions, { skipProtectedConfig = false, isProtectedRoot = null } = {}) {
    const byDigest = new Map(versions.map((version) => [version.digest, version]));
    const descriptors = new Map();
    const fetchedManifests = new Set();
    const protectedDigests = new Set();
    const unprotectedReachable = new Set();
    const protectedCheck = isProtectedRoot || ((version) => (version.tags || []).some((tag) => !isPreviewTag(tag)));

    const walkManifestFrontier = async (initialDigests, { markProtected = false, pruneProtectedLeaves = false } = {}) => {
      let frontier = [...new Set(initialDigests)].filter((digest) => byDigest.has(digest) && !fetchedManifests.has(digest));
      while (frontier.length > 0) {
        const nextSet = new Set();
        await mapWithConcurrency(frontier, this.concurrency, async (digest) => {
          if (fetchedManifests.has(digest)) return;
          fetchedManifests.add(digest);
          if (markProtected) protectedDigests.add(digest);
          else unprotectedReachable.add(digest);
          const version = byDigest.get(digest);
          const body = await this.manifest(`${this.image}@${digest}`);
          const children = [...new Set((body.manifests || []).map((child) => child.digest).filter(Boolean))];
          version.children = children;
          for (const child of body.manifests || []) {
            if (!child?.digest) continue;
            if (!descriptors.has(child.digest)) descriptors.set(child.digest, child);
            if (markProtected) protectedDigests.add(child.digest);
            else unprotectedReachable.add(child.digest);
            if (pruneProtectedLeaves && typeof child.mediaType === "string" && LEAF_MANIFEST_MEDIA_TYPES.has(child.mediaType)) {
              const childVersion = byDigest.get(child.digest);
              if (childVersion && !Array.isArray(childVersion.children)) childVersion.children = [];
              continue;
            }
            if (byDigest.has(child.digest) && !fetchedManifests.has(child.digest)) {
              nextSet.add(child.digest);
            }
          }
        });
        frontier = [...nextSet];
      }
    };

    if (skipProtectedConfig) {
      const protectedRoots = roots.filter((version) => protectedCheck(version)).map((version) => version.digest);
      await walkManifestFrontier(protectedRoots, { markProtected: true, pruneProtectedLeaves: true });
      const remainingRoots = roots
        .filter((version) => !protectedDigests.has(version.digest))
        .map((version) => version.digest);
      await walkManifestFrontier(remainingRoots, { markProtected: false, pruneProtectedLeaves: false });
      const queue = [...unprotectedReachable];
      while (queue.length > 0) {
        const current = queue.shift();
        for (const childDigest of byDigest.get(current)?.children || []) {
          if (!unprotectedReachable.has(childDigest)) {
            unprotectedReachable.add(childDigest);
            queue.push(childDigest);
          }
        }
      }
      const unfetchedShared = [...unprotectedReachable].filter((digest) => byDigest.has(digest) && !fetchedManifests.has(digest));
      if (unfetchedShared.length > 0) {
        await walkManifestFrontier(unfetchedShared, { markProtected: false, pruneProtectedLeaves: false });
      }
    } else {
      await walkManifestFrontier(roots.map((version) => version.digest), { markProtected: false, pruneProtectedLeaves: false });
    }

    const leavesToInspect = [];
    for (const digest of fetchedManifests) {
      if (skipProtectedConfig && protectedDigests.has(digest) && !unprotectedReachable.has(digest)) continue;
      const version = byDigest.get(digest);
      if (version && (version.children || []).length === 0) {
        leavesToInspect.push(version);
      }
    }

    await mapWithConcurrency(leavesToInspect, this.concurrency, async (version) => {
      const descriptor = descriptors.get(version.digest);
      const platform = platformString(descriptor?.platform);
      const labels = await this.labels(`${this.image}@${version.digest}`, platform || undefined, { descriptor });
      version.previewPr = version.previewPr ?? labelsPreviewPr(labels);
      version.imageRevision = version.imageRevision ?? labels["org.opencontainers.image.revision"] ?? null;
    });

    const propagated = new Set();
    const propagate = (digest) => {
      if (propagated.has(digest)) return;
      propagated.add(digest);
      const version = byDigest.get(digest);
      if (!version || (version.children || []).length === 0) return;
      for (const childDigest of version.children) propagate(childDigest);
      const childVersions = version.children.map((childDigest) => byDigest.get(childDigest)).filter(Boolean);
      const previewOwners = [...new Set(childVersions.map((child) => child.previewPr).filter((value) => value !== null && value !== undefined))];
      const revisions = [...new Set(childVersions.map((child) => child.imageRevision).filter(Boolean))];
      if (previewOwners.length === 1) version.previewPr = version.previewPr ?? previewOwners[0];
      if (revisions.length === 1) version.imageRevision = version.imageRevision ?? revisions[0];
    };
    for (const version of roots) propagate(version.digest);
    return versions;
  }
}

module.exports = {
  CONFIG_ACCEPT,
  DIGEST_PATTERN,
  EMPTY_CONFIG_MEDIA_TYPE,
  LEAF_MANIFEST_MEDIA_TYPES,
  MANIFEST_ACCEPT,
  MAX_CONFIG_BYTES,
  MAX_MANIFEST_BYTES,
  MAX_REDIRECTS,
  PREVIEW_LABELS,
  RegistryClient,
  TEST_TAG_PATTERN,
  isAttestationOrEmpty,
  isLoopbackHost,
  labelsPreviewPr,
  mapWithConcurrency,
  parseBearerChallenge,
  testPrFromTag,
};
