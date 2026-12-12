import assert from "node:assert/strict";
import { createInterface } from "node:readline";

const password = process.env.DENSE_MEM_CI_IDENTITY_POSTGRES_PASSWORD;
assert.ok(password, "the fixture database credential must be available for the protection check");
let conflict;
let started = false;
const listenerEvents = new Set(["starting server", "starting control portal", "starting telemetry scrape server"]);
for await (const line of createInterface({ input: process.stdin, crlfDelay: Infinity })) {
  assert.ok(!line.includes(password) && !line.includes("public-url-fixture.invalid"),
    "migration stdout exposed a credential or a configured URL");
  let event;
  try {
    event = JSON.parse(line);
  } catch {
    continue;
  }
  if (listenerEvents.has(event?.msg)) started = true;
  if (event?.stage === "public_base_url_cutover" && event.reason_code === "public_base_url_conflict") {
    assert.ok(!conflict, "one server startup must produce one public URL conflict");
    conflict = event;
  }
}
assert.ok(conflict, "missing structured public URL conflict in production server stdout");
assert.ok(!started, "a listener started before the public URL configuration was repaired");
assert.equal(conflict.msg, "postgres migrations failed");
assert.equal(conflict.level, "ERROR");
assert.equal(conflict.direction, "up");
assert.equal(conflict.migration_version, 20261211010000);
assert.equal(conflict.setting, "SSO_PUBLIC_BASE_URL");
for (const instruction of ["Drain traffic", "set SSO_PUBLIC_BASE_URL to the existing MCP_PUBLIC_BASE_URL",
  "PATCH /control/api/config/sso", "on the old release"]) {
  assert.ok(conflict.repair?.includes(instruction), "the startup log must identify the operator's repair");
}
const { stage, reason_code, migration_version, setting, repair } = conflict;
process.stdout.write(`${JSON.stringify({ scenario: "mcp_oauth", stage, reason_code, migration_version, setting, repair })}\n`);
