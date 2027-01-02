import assert from "node:assert/strict";
import { createHash } from "node:crypto";
import { spawnSync } from "node:child_process";
import { chmodSync, mkdirSync, writeFileSync } from "node:fs";
import { join } from "node:path";

export function structuredLogRecords(window) {
  return window.split(/\r?\n/).flatMap((line) => {
    const offset = line.indexOf("{");
    if (offset < 0) return [];
    try { const record = JSON.parse(line.slice(offset)); return record && typeof record === "object" ? [record] : []; }
    catch { return []; }
  });
}

export function reconstructDiagnosticText(records, maximumBytes = Infinity) {
  assert(records.length > 0, "required diagnostic body is missing");
  const first = records[0].payload_chunk;
  assert.equal(records.length, first.count, "diagnostic body is incomplete");
  let totalBytes = 0;
  const body = records.map((record, index) => {
    const chunk = record.payload_chunk;
    assert.equal(record.level, "DEBUG");
    assert.equal(chunk.state, "captured", "diagnostic body is unavailable");
    assert.equal(chunk.index, index, "diagnostic chunks are missing, duplicated or reordered");
    assert.equal(chunk.count, first.count);
    assert.equal(chunk.sha256, first.sha256);
    const bytes = Buffer.byteLength(chunk.body);
    assert(bytes <= 2048, "diagnostic chunk exceeds the byte budget");
    totalBytes += bytes;
    assert(totalBytes <= maximumBytes, "joined diagnostic body exceeds the byte budget");
    return chunk.body;
  }).join("");
  assert.equal(createHash("sha256").update(body).digest("hex"), first.sha256, "diagnostic hash mismatch");
  return body;
}

export function reconstructDiagnosticBody(records) {
  return JSON.parse(reconstructDiagnosticText(records));
}

export function captureSemanticAssessmentWindow({ project, composeFile, since, directory }) {
  const result = spawnSync("docker", ["compose", "-p", project, "-f", composeFile, "logs", "--no-color", "--no-log-prefix", "--since", since, "server"], { encoding: "utf8", maxBuffer: 256 * 1024 * 1024 });
  assert(!result.error && result.status === 0, "complete Compose assessment log window is unavailable");
  mkdirSync(directory, { recursive: true, mode: 0o700 }); chmodSync(directory, 0o700);
  writeFileSync(join(directory, "complete-assessment-window.private.jsonl"), result.stdout, { mode: 0o600 });
  return result.stdout;
}
