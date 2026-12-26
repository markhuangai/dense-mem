import assert from "node:assert/strict";

const controlURL = process.env.DENSE_MEM_CONTROL_URL;
const controlToken = process.env.DENSE_MEM_CONTROL_TOKEN;
assert(controlURL && controlToken, "ontology upgrade requires the control endpoint");

async function control(path, body, method = body ? "POST" : "GET") {
  const response = await fetch(`${controlURL}/control/api${path}`, {
    method,
    headers: { Authorization: `Bearer ${controlToken}`, "Content-Type": "application/json" },
    body: body ? JSON.stringify(body) : undefined,
    signal: AbortSignal.timeout(10000),
  });
  assert.equal(response.status, 200, `control request failed: ${path}`);
  return (await response.json()).data;
}

const initial = await control("/topic-maintenance/status");
assert.equal(initial.paused, false, "offline upgrade must retain maintenance admission");
assert.equal(initial.usage.unreconciled_attempts, 0);
const items = [];
for (let offset = 0; offset <= 200; offset += 50) {
  const page = await control(`/topic-maintenance/work?stage=community&state=failed&limit=50&offset=${offset}`);
  assert.equal(page.more, offset < 200);
  items.push(...page.items);
}
assert.equal(items.length, 210);
assert.equal(new Set(items.map(item => item.id)).size, 210);
const linked = items.filter(item => item.run_id);
assert.equal(linked.length, 1);
assert.equal(linked[0].retry_scope.community, 1);
for (const item of items) {
  if (!item.run_id) {
    assert.equal(item.retry_scope, undefined);
    assert.equal(item.conflict_parent, undefined);
    assert.match(item.remedy, /team manager.*material correction.*leave the hold/);
  } else {
    assert.doesNotMatch(item.remedy, /No local retry run/);
  }
  assert.equal(item.next_at, undefined, "upgrade cannot enroll historical failures for automatic retry");
  assert.equal(item.attempts, undefined, "historical assessments remain unknown");
  assert.ok(item.remedy);
}
const provider = await fetch("http://synchronous-write-provider:8787/health", { signal: AbortSignal.timeout(10000) });
assert.equal(provider.status, 200);
const upgradeUsage = await provider.json();
assert.equal(upgradeUsage.assessment_calls, 0, "upgrade must not call an assessor");
assert.equal(upgradeUsage.embedding_calls, upgradeUsage.upgrade_search_calls, "only the seeded Evidence may be indexed by Search after startup");
await control("/config/topic-maintenance", { items: [
  { key: "TOPIC_MAINTENANCE_ENABLED", value: "true" },
  { key: "TOPIC_MAINTENANCE_CONTEXT_WINDOW_TOKENS", value: "300000" },
] }, "PATCH");
const retryPath = `/topic-maintenance/runs/${linked[0].run_id}/retry`;
const command = { operation_key: crypto.randomUUID(), max_batches: 1 };
const retry = await control(retryPath, command);
assert.equal(retry.max_batches, 1);
assert.equal((await control(retryPath, command)).id, retry.id);
let finalRun;
for (let attempt = 0; attempt < 120; attempt++) {
  finalRun = (await control("/topic-maintenance/runs")).runs.find(run => run.id === retry.id);
  if (finalRun && !["pending", "running"].includes(finalRun.status)) break;
  await new Promise(resolve => setTimeout(resolve, 500));
}
assert.equal(finalRun?.completed_batches, 1);
assert.deepEqual(finalRun.stages.map(stage => stage.stage), ["community"]);
const remaining = [];
for (let offset = 0; offset <= 200; offset += 50) {
  const page = await control(`/topic-maintenance/work?stage=community&state=failed&limit=50&offset=${offset}`);
  remaining.push(...page.items);
}
assert.deepEqual(new Set(remaining.filter(item => !item.run_id).map(item => item.id)),
  new Set(items.filter(item => !item.run_id).map(item => item.id)));
for (const item of remaining.filter(item => item.run_id)) {
  assert.equal(item.id, linked[0].id);
  assert.equal(item.run_id, retry.id);
  assert.equal(item.next_at, undefined);
}
console.log(JSON.stringify({ scenario: "ontology_upgrade", status: "ok", control_available: true, unreconciled_attempts: 0 }));
