import assert from "node:assert/strict";
import { createHash } from "node:crypto";
import test from "node:test";
import { assertNoCredentials, assertPublicOnboarding, decodeOnboardingDiagnosticBody, maximumOnboardingBodyBytes } from "./onboarding-diagnostics.mjs";
import { reconstructDiagnosticBody } from "./topic_assessment_diagnostics.mjs";

function parts(raw) {
  const sha = createHash("sha256").update(raw).digest("hex");
  const chunks = raw.match(/.{1,2}/gs);
  return chunks.map((body, index) => ({ level: "DEBUG", transport_capture_state: "captured", payload_chunk: {
    index, count: chunks.length, sha256: sha, body, state: "captured", original_bytes: Buffer.byteLength(raw),
  } }));
}

test("onboarding requires complete, ordered protected diagnostic bytes before decoding", () => {
  const entries = parts('{"secret":"benign admitted label"}');
  assert.equal(reconstructDiagnosticBody(entries).secret, "benign admitted label");
  assert.equal(decodeOnboardingDiagnosticBody(entries, []).secret, "benign admitted label");
  assert.throws(() => decodeOnboardingDiagnosticBody(entries.slice(0, -1), []), /incomplete/);
  const interrupted = structuredClone(entries);
  interrupted[1].transport_capture_state = "interrupted";
  assert.throws(() => decodeOnboardingDiagnosticBody(interrupted, []), /interrupted/);
  assert.throws(() => reconstructDiagnosticBody(entries.slice(0, -1)), /incomplete/);
  const duplicate = structuredClone(entries);
  duplicate[2] = duplicate[1];
  assert.throws(() => reconstructDiagnosticBody(duplicate), /duplicated or reordered/);
  const unknown = structuredClone(entries);
  unknown[1].payload_chunk.state = "unavailable";
  assert.throws(() => reconstructDiagnosticBody(unknown), /unavailable/);
  const oversized = structuredClone(entries);
  oversized[1].payload_chunk.body = "x".repeat(2049);
  assert.throws(() => reconstructDiagnosticBody(oversized));
  const malformed = parts('not-json');
  assert.throws(() => reconstructDiagnosticBody(malformed), SyntaxError);
  malformed[1].payload_chunk.body = "ej";
  assert.throws(() => reconstructDiagnosticBody(malformed), /hash mismatch/);
});

test("onboarding rejects joined bytes over 16 MiB even when parsing would discard them", () => {
  const spaces = " ".repeat(2048);
  const fragments = ["{}", ...Array(maximumOnboardingBodyBytes / spaces.length).fill(spaces)];
  const hash = createHash("sha256");
  for (const fragment of fragments) hash.update(fragment);
  const digest = hash.digest("hex");
  const records = fragments.map((body, index) => ({
    level: "DEBUG", transport_capture_state: "captured",
    payload_chunk: { index, count: fragments.length, body, state: "captured", sha256: digest, original_bytes: 2 },
  }));
  // This is valid JSON with whitespace, not a syntax error. An underreported
  // manifest cannot make the actual oversized joined text pass.
  assert.throws(() => decodeOnboardingDiagnosticBody(records, []), /joined diagnostic body exceeds the byte budget/);
  records.forEach((record) => { record.payload_chunk.original_bytes = maximumOnboardingBodyBytes + 2; });
  assert.throws(() => decodeOnboardingDiagnosticBody(records, []), /original diagnostic body length.*byte budget/);
});

test("onboarding scans private reconstructed chunks and the decoded envelope", () => {
  const canary = "fixture-only-joined-canary";
  const fragments = parts(JSON.stringify({ secret: canary }));
  const outer = fragments.map((record) => JSON.stringify(record)).join("\n");
  assert.doesNotThrow(() => assertNoCredentials(outer, [canary]));
  assert.throws(() => decodeOnboardingDiagnosticBody(fragments, [canary]), /protected credential/);

  const escaped = parts('{"secret":"fixture-only-joined-\\u0063anary"}');
  assert.throws(() => decodeOnboardingDiagnosticBody(escaped, [canary]), /protected credential/);
  assert.throws(() => decodeOnboardingDiagnosticBody(parts('not-json'), []), /not a valid JSON envelope/);
});

test("onboarding scans protected encodings and separates private logs from public evidence", () => {
  const canary = "fixture-only!+/?token";
  for (const value of [canary, encodeURIComponent(canary), Buffer.from(canary).toString("base64"), Buffer.from(canary).toString("base64url")]) {
    assert.throws(() => assertNoCredentials(value,[canary]), /protected credential/);
  }
  assert.doesNotThrow(() => assertPublicOnboarding('{"secret":"benign admitted label"}',[canary]));
  assert.throws(() => assertPublicOnboarding('{"payload_chunk":{"index":0}}',[canary]), /private exchange/);
});
