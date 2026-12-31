#!/usr/bin/env node

import { progressCall } from "./synchronous_write/cases/progress.mjs";
import { spawnSync } from "node:child_process";
import { reconstructDiagnosticBody } from "./topic_assessment_diagnostics.mjs";

const userURL = requiredEnv("DENSE_MEM_USER_URL").replace(/\/$/, "");
const controlURL = requiredEnv("DENSE_MEM_CONTROL_URL").replace(/\/$/, "");
const controlToken = requiredEnv("DENSE_MEM_CONTROL_TOKEN");
const telemetryToken = requiredEnv("DENSE_MEM_E2E_TELEMETRY_TOKEN");
const teamID = requiredEnv("DENSE_MEM_E2E_TEAM_ID");
const apiKey = requiredEnv("DENSE_MEM_E2E_API_KEY");
const scenario = process.env.DENSE_MEM_E2E_MEMORY_SCENARIO || "credential_memory_binding";
let rpcID = 0;

const created = [];
const privateRead = await createCredential(teamID, "E2E private read", { scopes: ["read"] });
const sharedRead = await createCredential(teamID, "E2E shared read", { scopes: ["read"] });
const sharedWrite = await createCredential(teamID, "E2E shared write", { scopes: ["read", "write"] });
const privateWrite = await createCredential(teamID, "E2E private write", { scopes: ["read", "write"] });
created.push(privateRead, sharedRead, sharedWrite, privateWrite);

const listedBeforeLifecycle = await controlJSON(`/teams/${teamID}/credentials?limit=100&offset=0`);
const listedIDs = new Set((listedBeforeLifecycle.data ?? []).map((item) => item.id));
for (const item of [privateRead, sharedRead, privateWrite]) {
  assert(listedIDs.has(item.credential.id), `created credential ${item.credential.id} was missing from the team collection`);
}
assert(new Set([privateRead.credential.id, sharedRead.credential.id, privateWrite.credential.id]).size === 3, "multiple credentials did not retain distinct IDs");

for (const item of created) {
  assert(item.credential.memory_access.private.read && item.credential.memory_access.private.write, "credential lacks inherent private access");
  assert(item.credential.memory_access.team_shared.write === item.credential.scopes.includes("write"), "shared capability differs from current scopes");
}

if (scenario === "credential_memory_binding") {
  const expired = await createCredential(teamID, "expired credential", {
    role: "member", scopes: ["read", "write"], expires_at: new Date(Date.now() - 3600000).toISOString(),
  });
  assert(Object.values(expired.credential.memory_access).every((access) => !access.read && !access.write), "expired creation returned enabled access");
  const renewed = await rotateCredential(teamID, expired.credential.id);
  assert(renewed.credential.id === expired.credential.id, "expired rotation changed credential identity");
  assert(Object.values(renewed.credential.memory_access).every((access) => access.read && access.write), "expired rotation returned disabled access");
  const renewedCatalog = await httpJSON(`${userURL}/mcp`, {
    method: "POST",
    headers: { Authorization: `Bearer ${renewed.apiKey}`, Accept: "application/json", "Content-Type": "application/json" },
    body: JSON.stringify({ jsonrpc: "2.0", id: ++rpcID, method: "tools/list", params: {} }),
  });
  assert(Array.isArray(renewedCatalog.result?.tools), "renewed credential could not authenticate");
  for (const [patch, sharedWritable] of [
    [{ scopes: ["read"] }, false],
    [{ scopes: ["read", "write"] }, true],
    [{ scopes: ["read"] }, false],
    [{ role: "manager" }, true],
    [{ role: "member" }, true],
  ]) {
    const updated = await controlJSON(`/teams/${teamID}/credentials/${sharedWrite.credential.id}`, {
      method: "PATCH", body: JSON.stringify(patch),
    });
    assert(updated.data.memory_access.private.write, "scope/role update lost private access");
    assert(updated.data.memory_access.team_shared.write === sharedWritable, "scope/role PATCH returned stale shared-write access");
  }
  await assertTeamReadOnlyPrivateWrite(privateRead.apiKey, sharedRead.apiKey);
  for (const binding of [null, "", "credential_private", "profile_private", "shared_only"]) {
    const rejected = await fetch(`${controlURL}/control/api/teams/${teamID}/credentials`, {
      method: "POST", headers: { Authorization: `Bearer ${controlToken}`, "Content-Type": "application/json" },
      body: JSON.stringify({ name: "obsolete-binding", scopes: ["read"], memory_binding: binding }),
    });
    assert(rejected.status >= 400 && rejected.status < 500, "obsolete memory_binding was accepted");
    assert((await rejected.text()).includes("memory_binding"), "obsolete binding error was not actionable");
  }
  const beforeRotation = rememberInput("Writable key privately remembers a workflow detail.", "writable key", "remembers", "workflow detail", "private");
  const remembered = await mcpSuccess("remember", beforeRotation, privateWrite.apiKey);
  assert(remembered.space_kind === "private", "explicit private target was not honored");
  const conflict = await mcpCall("remember", { ...beforeRotation, target_space: "team_shared" }, privateWrite.apiKey);
  assert(conflict.error || conflict.result?.isError, "changed target reused an idempotency key");
  const rotated = await rotateCurrentCredential(privateWrite.apiKey);
  assert(rotated.credential.id === privateWrite.credential.id, "rotation changed credential identity");
  assert(rotated.credential.memory_access.private.write, "rotation lost private access");
  const oldCredentialAccess = await fetch(`${userURL}/mcp`, {
    method: "POST",
    headers: { Authorization: `Bearer ${privateWrite.apiKey}`, Accept: "application/json", "Content-Type": "application/json" },
    body: JSON.stringify({ jsonrpc: "2.0", id: ++rpcID, method: "tools/list", params: {} }),
  });
  assert(oldCredentialAccess.status >= 401 && oldCredentialAccess.status < 500, "old secret remained valid after current-key rotation");
  await waitForRecall("workflow detail", beforeRotation.evidence[0].content, rotated.apiKey);
  await revokeCredential(teamID, privateWrite.credential.id);
  const listedAfterRevoke = await controlJSON(`/teams/${teamID}/credentials?limit=100&offset=0`);
  const afterRevokeIDs = new Set((listedAfterRevoke.data ?? []).map((item) => item.id));
  assert(afterRevokeIDs.has(privateRead.credential.id), "revoking one credential removed another credential from the collection");
  assert(afterRevokeIDs.has(sharedRead.credential.id), "revoking one credential removed the shared-only credential from the collection");
  const denied = await fetch(`${userURL}/mcp`, {
    method: "POST",
    headers: { Authorization: `Bearer ${rotated.apiKey}`, Accept: "application/json", "Content-Type": "application/json" },
    body: JSON.stringify({ jsonrpc: "2.0", id: 99, method: "tools/list", params: {} }),
  });
  assert(denied.status >= 401 && denied.status < 500, "revoked credential remained usable");
} else if (scenario === "space_aware_recall") {
  const expired = await createCredential(teamID, "expired historical reader", {
    role: "member", scopes: ["read"], expires_at: new Date(Date.now() - 3600000).toISOString(),
  });
  const denied = await fetch(userURL + "/mcp", {
    method: "POST",
    headers: { Authorization: "Bearer " + expired.apiKey, Accept: "application/json", "Content-Type": "application/json" },
    body: JSON.stringify({ jsonrpc: "2.0", id: ++rpcID, method: "tools/call",
      params: { name: "recall_memory", arguments: { query: "archive", known_at: "2020-01-01T00:00:00Z" } } }),
  });
  assert([401, 403].includes(denied.status), "historical Recall accepted an expired credential");
  const sharedNeedle = "memory space e2e mentions team shared evidence sentinel";
  const sharedSubmission = await mcpSuccess("remember", rememberInput(sharedNeedle, "memory space e2e", "mentions", "sentinel"), sharedWrite.apiKey);
  assert(sharedSubmission.processing_state === "completed", `shared Remember did not complete: ${JSON.stringify(sharedSubmission)}`);
  const metricsBeforeRecall = await readPrometheusMetrics();
  const recall = await waitForRecall(sharedNeedle, sharedNeedle, sharedWrite.apiKey);
  const metricsAfterRecall = await readPrometheusMetrics();
  for (const [operation, stage] of [
    ["search_contract", "contract"],
    ["evidence_recall", "full_text"],
    ["evidence_recall", "total"],
  ]) {
    const labels = { operation, stage, outcome: "success" };
    assert(
      readReadStageCount(metricsAfterRecall, labels) > readReadStageCount(metricsBeforeRecall, labels),
      `${operation}/${stage} read metrics did not increase after production Recall`,
    );
  }
  assert(!metricsAfterRecall.includes(sharedNeedle), "Prometheus exposition contained Recall query text");
  assert((recall.results ?? []).some((item) => item.context?.includes(sharedNeedle)), "team-shared recall positive control did not return the seeded evidence");
  for (const item of recall.results ?? []) assert(item.space_kind === "team_shared", `team-shared result lacked its space label: ${JSON.stringify(item)}`);
  const privateRecall = await waitForRecall(sharedNeedle, sharedNeedle, privateRead.apiKey);
  assert((privateRecall.results ?? []).some((item) => item.context?.includes(sharedNeedle)), "credential-private recall did not retain the authorized team-shared branch");
  for (const item of privateRecall.results ?? []) assert(item.space_kind === "team_shared", "private-bound read-only recall exposed an unexpected private result");
  const beforeRepeat = await readPrometheusMetrics();
  const repeat = await mcpSuccess("recall_memory", { query: sharedNeedle, limit: 20 }, privateRead.apiKey);
  assert(JSON.stringify(privateRecall.results ?? []) === JSON.stringify(repeat.results ?? []), "space-aware recall was not deterministic");
  const afterRepeat = await readPrometheusMetrics();
  for (const [stage, expected] of [["", 1], ["candidate_fetch", 2], ["space_merge", 1]]) {
    const labels = { tool: "recall_memory", outcome: "success", ...(stage ? { stage } : {}) };
    const metric = stage ? "densemem_mcp_stage_duration_seconds_count" : "densemem_mcp_tool_duration_seconds_count";
    assert(readReadStageCount(afterRepeat, labels, metric) - readReadStageCount(beforeRepeat, labels, metric) === expected, `wrong Recall count for ${stage || "tool"}`);
  }
  await verifyEvidenceInventory(sharedSubmission);
  await verifyRecallMetadata(sharedWrite.apiKey, privateWrite.apiKey, privateRead.apiKey);
  await verifyExpandedRecallLogs(sharedWrite.apiKey, privateWrite.apiKey);
  await verifySpaceTies();
} else if (scenario === "memory_space_isolation") {
  const needle = "Caldera Marigold";
  const put = async (text, key, space) => {
    const input = rememberInput(text, "", "", "", space);
    input.evidence[0].force_insert = true;
    return (await mcpSuccess("remember", input, key)).evidence[0].evidence_id;
  };
  const shared = await put(`${needle} was born in April.`, sharedWrite.apiKey, "team_shared");
  const hidden = await put(`${needle} holds a private diary.`, privateWrite.apiKey, "private");
  const find = async extra => (await mcpSuccess("recall_memory", { query: `Which month was ${needle} born?`, limit: 10, ...extra }, sharedRead.apiKey)).results.map(hit => hit.evidence_id);
  const local = await observedRecall(sharedRead.apiKey, `Which month was ${needle} born?`, [privateWrite.apiKey, sharedWrite.apiKey]);
  assert(local.receipt.results.some(item => item.evidence_id === shared), "multi-word progress read missed authorized Evidence");
  assert(!JSON.stringify(local.records).includes(hidden), "private candidate leaked into local diagnostics");
  const first = await find({});
  assert(first.includes(shared) && !first.includes(hidden), "name recovery violated scope");
  assert(JSON.stringify(first) === JSON.stringify(await find({})), "unstable local ordering");
  assert(!(await find({ known_evidence_ids: [shared] })).includes(shared), "known name returned");
  const otherTeam = await createTeam("E2E isolated team");
  const other = await createCredential(otherTeam.id, "isolated key", { scopes: ["read", "write"] });
  created.push(other);
  const isolatedNeedle = "isolated team mentions sentinel";
  const isolatedSubmission = await mcpSuccess("remember", rememberInput(isolatedNeedle, "isolated team", "mentions", "sentinel", "private"), other.apiKey);
  assert(isolatedSubmission.processing_state === "completed", `isolated Remember did not complete: ${JSON.stringify(isolatedSubmission)}`);
  await waitForRecall("isolated team sentinel", isolatedNeedle, other.apiKey);
  const recall = await mcpSuccess("recall_memory", { query: "isolated team sentinel", limit: 20 }, apiKey);
  assert(!(recall.results ?? []).some((item) => item.context?.includes(isolatedNeedle)), "cross-team evidence leaked into recall");
} else if (scenario === "memory_space_backfill") {
  const readiness = await fetch(`${userURL}/ready`);
  assert(readiness.ok, "memory-space migration did not leave the server ready");
  const listed = await controlJSON(`/teams/${teamID}/credentials?limit=100&offset=0`);
  assert((listed.data ?? []).every((item) => item.memory_access?.private?.write), "private capabilities were missing after migration");
  const same = rememberInput("Three clients independently recorded the same private observation.", "client", "recorded", "observation", "private");
  const receipts = new Set();
  for (const actor of [privateRead, sharedRead, privateWrite]) {
    const receipt = await mcpSuccess("remember", same, actor.apiKey);
    const replay = await mcpSuccess("remember", same, actor.apiKey);
    const id = receipt.evidence[0].evidence_id;
    assert(id && replay.evidence[0].evidence_id === id && !receipts.has(id), "replay crossed a private writer boundary");
    receipts.add(id);
    const own = await mcpSuccess("list_evidence", { space: "private" }, actor.apiKey);
    assert(own.evidence.some(entry => entry.evidence_id === id) &&
      !own.evidence.some(entry => receipts.has(entry.evidence_id) && entry.evidence_id !== id), "a credential listed another writer’s submission");
  }
} else {
  throw new Error(`unknown memory-space scenario ${scenario}`);
}

console.log(JSON.stringify({ status: "ok", scenario, explicit_destinations: true, labels_and_isolation: true }, null, 2));

async function verifyRecallMetadata(sharedKey, privateKey, readerKey) {
  const text = "The metadatacompass label identifies the eastern archive.";
  const metadata = { "π.dot/[]": "  Café 🧭  ", collection: "east" };
  const input = rememberInput(text, "", "", "", "team_shared");
  input.evidence[0].metadata = metadata;
  input.evidence[0].force_insert = true;
  const stored = await mcpSuccess("remember", input, sharedKey);
  const id = stored.evidence[0].evidence_id;
  const privateInput = rememberInput("A private metadatacompass label identifies a sealed archive.", "", "", "", "private");
  privateInput.evidence[0].metadata = { ...metadata, collection: "sealed" };
  const privateStored = await mcpSuccess("remember", privateInput, privateKey);
  const privateID = privateStored.evidence[0].evidence_id;
  const since = new Date().toISOString();
  const matched = await mcpSuccess("recall_memory", { query: "metadatacompass", metadata_filter: metadata, limit: 1 }, readerKey);
  assert(matched.results.length === 1 && matched.results[0].evidence_id === id, "literal metadata equality failed through authenticated MCP");
  const empty = await mcpSuccess("recall_memory", { query: "metadatacompass", metadata_filter: { collection: "sealed" } }, readerKey);
  assert(empty.results.length === 0 && !JSON.stringify(empty).includes(privateID), "metadata exposed another credential's private occurrence");
  const wrongType = await mcpCall("recall_memory", { query: "metadatacompass", metadata_filter: { collection: 1 } }, readerKey);
  assert(wrongType.result?.isError || wrongType.error, "non-string metadata equality was accepted");
  const logs = spawnSync("docker", ["compose", "-p", requiredEnv("DENSE_MEM_E2E_COMPOSE_PROJECT"), "-f", requiredEnv("DENSE_MEM_E2E_COMPOSE_FILE"), "logs", "--no-color", "--no-log-prefix", "--since", since, "server"], { encoding: "utf8", maxBuffer: 8 * 1024 * 1024 });
  assert(logs.status === 0, "metadata decision log capture failed");
  for (const secret of [controlToken, sharedKey, privateKey, readerKey]) assert(!logs.stdout.includes(secret), "metadata decision logging exposed authentication");
  const records = logs.stdout.split(/\r?\n/).filter(Boolean).map(JSON.parse);
  for (const result of [matched, empty]) {
    const decision = records.find((row) => row.msg === "recall_metadata_selected" && row.recall_id === result.recall_id);
    assert(decision?.correlation_id && decision.metadata_filter_count > 0, "metadata outcome lacks structured correlated decision evidence");
    assert(JSON.stringify(decision.evidence_ids) === JSON.stringify(result.results.map((item) => item.evidence_id)), "metadata decision differs from the final result");
  }
}

async function verifyEvidenceInventory(sharedSubmission) {
  const catalog = await httpJSON(`${userURL}/mcp`, {
    method: "POST",
    headers: { Authorization: `Bearer ${privateRead.apiKey}`, Accept: "application/json", "Content-Type": "application/json" },
    body: JSON.stringify({ jsonrpc: "2.0", id: ++rpcID, method: "tools/list", params: {} }),
  });
  const tool = catalog.result?.tools?.find((item) => item.name === "list_evidence");
  assert(tool?.inputSchema?.additionalProperties === false, "read-only catalog must advertise closed list_evidence input");
  assert(tool.inputSchema.required.includes("space"), "list_evidence catalog must require an explicit space");
  const list = (key, args = {}) => mcpSuccess("list_evidence", { space: "private", page_size: 2, ...args }, key);
  const beforeList = await readPrometheusMetrics();
  const empty = await list(privateRead.apiKey);
  const afterList = await readPrometheusMetrics();
  const labels = { tool: "list_evidence", stage: "page_read", outcome: "success" };
  const metric = "densemem_mcp_stage_duration_seconds_count";
  assert(readReadStageCount(afterList, labels, metric) - readReadStageCount(beforeList, labels, metric) === 1, "missing inventory read timing");
  assert(empty.space === "private" && empty.evidence.length === 0 && !Object.hasOwn(empty, "next_cursor"), "fresh private inventory must be empty and exhausted");

  async function store(content, key) {
    const input = rememberInput(content, "", "", "", "private");
    input.evidence[0].force_insert = true;
    const receipt = await mcpSuccess("remember", input, key);
    assert(receipt.processing_state === "completed" && receipt.evidence.length === 1, "inventory fixture must publish one exact Evidence");
    return receipt.evidence[0].evidence_id;
  }
  const prefix = "The inventory clerk recorded the label ";
  const boundary = prefix + "é".repeat(255 - Array.from(prefix).length) + "🧭";
  const contents = [
    "A copper lantern rests beside the northern inventory shelf.",
    "The inventory drawer holds a folded violet map.",
    "A ceramic owl marks the inventory cabinet.",
    boundary,
    boundary + "界",
  ];
  const expected = new Map();
  for (const content of contents) expected.set(await store(content, privateRead.apiKey), content);
  const foreignID = await store("Another credential keeps a silver inventory bell privately.", privateWrite.apiKey);
  const otherTeam = await createTeam("E2E inventory isolated team");
  const other = await createCredential(otherTeam.id, "inventory isolated reader", { scopes: ["read"] });
  created.push(other);
  const crossTeamID = await store("Another team keeps a jade inventory compass privately.", other.apiKey);

  const seen = new Set();
  let cursor;
  let firstCursor;
  let lastID;
  let pages = 0;
  do {
    const page = await list(privateRead.apiKey, cursor ? { cursor } : {});
    pages += 1;
    assert(page.space === "private" && page.evidence.length === (pages < 3 ? 2 : 1), "inventory page did not honor the selected bound");
    for (const entry of page.evidence) {
      assert(expected.has(entry.evidence_id) && !seen.has(entry.evidence_id), "inventory omitted actor scope or repeated an Evidence ID");
      assert(entry.evidence_id !== foreignID && entry.evidence_id !== crossTeamID, "inventory exposed another actor's private Evidence");
      const content = expected.get(entry.evidence_id);
      assert(entry.preview === Array.from(content).slice(0, 256).join(""), "inventory preview did not preserve the first 256 Unicode code points");
      assert(entry.preview_truncated === (Array.from(content).length > 256), "inventory preview truncation flag is incorrect");
      assert(typeof entry.created_at === "string" && Number.isFinite(Date.parse(entry.created_at)), "inventory creation time is missing or invalid");
      const trace = await mcpSuccess("trace_memory", { evidence_id: entry.evidence_id }, privateRead.apiKey);
      assert(trace.evidence.content === content, "inventory Evidence ID did not Trace to exact original content");
      seen.add(entry.evidence_id);
      lastID = entry.evidence_id;
    }
    if (pages < 3) {
      assert(page.next_cursor === lastID, "inventory continuation must identify the exclusive page boundary");
    } else {
      assert(!Object.hasOwn(page, "next_cursor"), "exhausted inventory must omit continuation");
    }
    cursor = page.next_cursor;
    firstCursor ??= cursor;
    assert(pages <= 3, "inventory traversal did not terminate within the fixture bound");
  } while (cursor);
  assert(pages === 3 && seen.size === expected.size, "inventory traversal did not cover the complete private collection");
  const exhausted = await list(privateRead.apiKey, { cursor: lastID });
  assert(exhausted.evidence.length === 0 && !Object.hasOwn(exhausted, "next_cursor"), "exclusive final boundary must yield an empty page");

  const ownForeign = await list(privateWrite.apiKey);
  assert(ownForeign.evidence.length === 1 && ownForeign.evidence[0].evidence_id === foreignID, "another actor's own inventory positive control failed");
  const continuation = await list(privateWrite.apiKey, { cursor: firstCursor });
  const allowedAfterBoundary = ownForeign.evidence.filter((entry) => entry.evidence_id > firstCursor).map((entry) => entry.evidence_id);
  assert(JSON.stringify(continuation.evidence.map((entry) => entry.evidence_id)) === JSON.stringify(allowedAfterBoundary), "cross-actor cursor carried rights instead of only an ordering boundary");
  const ownIsolated = await list(other.apiKey);
  assert(ownIsolated.evidence.length === 1 && ownIsolated.evidence[0].evidence_id === crossTeamID, "cross-team inventory positive control failed");
  const isolated = await list(other.apiKey, { cursor: firstCursor });
  const isolatedAfterBoundary = ownIsolated.evidence.filter((entry) => entry.evidence_id > firstCursor).map((entry) => entry.evidence_id);
  assert(JSON.stringify(isolated.evidence.map((entry) => entry.evidence_id)) === JSON.stringify(isolatedAfterBoundary), "cross-team continuation escaped the freshly authorized collection");
  const shared = await list(privateRead.apiKey, { space: "team_shared", page_size: 50 });
  assert(shared.space === "team_shared" && shared.evidence.some((entry) => sharedSubmission.evidence.some((item) => item.evidence_id === entry.evidence_id)), "read-only inventory could not browse authorized shared Evidence");
  assert(shared.evidence.every((entry) => !expected.has(entry.evidence_id) && entry.evidence_id !== foreignID && entry.evidence_id !== crossTeamID), "shared inventory included private Evidence");
  for (const args of [
    { page_size: 2 },
    { space: "private", page_size: 0 },
    { space: "private", page_size: 51 },
    { space: "private", cursor: "00000000-0000-0000-0000-000000000000" },
    { space: "private", cursor: "invalid" },
    { space: "private", team_id: otherTeam.id },
  ]) {
    const denied = await mcpCall("list_evidence", args, privateRead.apiKey);
    assert(denied.error || denied.result?.isError, "invalid inventory input was accepted");
  }

  const revoked = await createCredential(teamID, "E2E inventory revocation", { scopes: ["read"] });
  created.push(revoked);
  await store("The revocation fixture keeps a brass inventory key.", revoked.apiKey);
  await store("The revocation fixture keeps a linen inventory pouch.", revoked.apiKey);
  const beforeRevoke = await list(revoked.apiKey, { page_size: 1 });
  assert(beforeRevoke.evidence.length === 1 && beforeRevoke.next_cursor, "revocation fixture must have a real continuation");
  await revokeCredential(teamID, revoked.credential.id);
  const denied = await fetch(`${userURL}/mcp`, {
    method: "POST",
    headers: { Authorization: `Bearer ${revoked.apiKey}`, Accept: "application/json", "Content-Type": "application/json" },
    body: JSON.stringify({ jsonrpc: "2.0", id: ++rpcID, method: "tools/call", params: { name: "list_evidence", arguments: { space: "private", page_size: 1, cursor: beforeRevoke.next_cursor } } }),
  });
  assert(denied.status >= 401 && denied.status < 500, "inventory continuation retained revoked authentication");
  console.log(JSON.stringify({ scenario, evidence_inventory_catalog: true, evidence_inventory_three_pages: true, evidence_inventory_unicode_trace: true, evidence_inventory_actor_isolation: true, evidence_inventory_fresh_authorization: true }));
}

async function observedRecall(key, query, secrets, options) {
  const since = new Date().toISOString();
  const call = await progressCall({ apiKey: key, name: "recall_memory", args: { query, limit: 10, ...options }, token: '"scoped-recall"' });
  for (const stage of ["Preparing query embedding", "Searching authorized Evidence", "Reading authorized Evidence", "Reading Evidence conflicts", "Preparing result"]) {
    assert(call.progress.some(frame => frame.params.message.startsWith(stage)), "missing Recall progress " + stage);
  }
  assert(!call.terminal.error && !call.terminal.result.isError, "progress Recall failed");
  const receipt = call.terminal.result.structuredContent;
  // Compose can expose the server's final DEBUG records after the MCP response arrives.
  for (let attempt = 0; attempt < 10; attempt++) {
    if (attempt > 0) await new Promise(resolve => setTimeout(resolve, 250));
    const logs = spawnSync("docker", [
      "compose", "-p", requiredEnv("DENSE_MEM_E2E_COMPOSE_PROJECT"), "-f", requiredEnv("DENSE_MEM_E2E_COMPOSE_FILE"),
      "logs", "--no-color", "--no-log-prefix", "--since", since, "server",
    ], { encoding: "utf8", maxBuffer: 8 * 1024 * 1024 });
    assert(logs.status === 0, "Recall console log capture failed");
    for (const secret of [controlToken, key, ...secrets]) assert(!logs.stdout.includes(secret), "credential in Recall diagnostics");
    const records = logs.stdout.split(/\r?\n/).filter(Boolean).map(JSON.parse).filter(row => row.correlation_id === call.correlationID);
    if (!records.some(row => row.msg === "recall_selected" && row.recall_id === receipt.recall_id)) continue;
    const rankings = records.filter(row => row.msg === "recall_ranking");
    assert(rankings.length > 0, "missing space ranking");
    for (const summary of rankings) {
      const chunks = records.filter(row => row.msg === "recall_ranked_candidates" && row.diagnostic_capture_id === summary.diagnostic_capture_id);
      const packet = reconstructDiagnosticBody(chunks);
      const usable = (packet.vector ?? []).some(hit => hit.SourceKind === "evidence" && hit.SourceID && !packet.known?.includes(hit.SourceID));
      assert(packet.space_id === summary.space_id && packet.relaxed_weight === summary.relaxed_weight, "space ranking mismatch");
      assert(summary.relaxed_weight === (usable ? 1/8 : 1) && summary.weight_reason === (usable ? "usable_vector" : "no_usable_vector"), "incorrect relaxed vote");
    }
    if (!options) assert(records.some(row => row.msg === "recall_ranking" && row.text > row.strict), "expected relaxed text recovery");
    return { receipt, records };
  }
  throw new Error("missing correlated selection after 10 Compose log reads");
}

async function verifyExpandedRecallLogs(sharedKey, privateKey) {
  const bridge = "zirconograph";
  async function store(text, key, space) {
    const input = rememberInput(text, "", "", "", space);
    input.evidence[0].force_insert = true;
    const receipt = await mcpSuccess("remember", input, key);
    assert(receipt.processing_state === "completed" && receipt.evidence.length === 1, "expansion fixture must store exact Evidence");
    return receipt.evidence[0].evidence_id;
  }
  const passages = [
    "The Lighthouse Ledger lists a zirconograph under internationalization.",
    "A brass crate contains the zirconograph.",
    "A clerk sealed the zirconograph.",
    "The zirconograph manual has a torn page.",
    "A guide checks the zirconograph at dusk.",
    "The zirconograph rests on a glass shelf.",
  ];
  const shared = [];
  for (const passage of passages) shared.push(await store(passage, sharedKey, "team_shared"));
  assert(new Set(shared).size === passages.length, "expansion fixture must exceed the five-seed cap");
  for (let i = 0; i < 14; i++) await store(`Internationalization appears in unrelated archive ${i}.`, sharedKey, "team_shared");
  const recovered = await observedRecall(sharedKey, "Which Lighthouse Ledger mentions the missing object?", [privateKey]);
  assert(recovered.receipt.results.some(item => item.evidence_id === shared[0]), "missing multi-word seed");
  const privateID = await store("A private log describes the zirconograph.", privateKey, "private");
  const since = new Date().toISOString();
  const receipt = await mcpSuccess("recall_memory", { query: "lighthouse", limit: 10 }, sharedKey);
  const resultIDs = receipt.results.map((item) => item.evidence_id);
  const logs = spawnSync("docker", [
    "compose", "-p", requiredEnv("DENSE_MEM_E2E_COMPOSE_PROJECT"), "-f", requiredEnv("DENSE_MEM_E2E_COMPOSE_FILE"),
    "logs", "--no-color", "--no-log-prefix", "--since", since, "server",
  ], { encoding: "utf8", maxBuffer: 8 * 1024 * 1024 });
  assert(logs.status === 0, "Recall console log capture failed");
  for (const secret of [controlToken, sharedKey, privateKey]) {
    assert(!logs.stdout.includes(secret), "Recall console diagnostics exposed a credential");
  }
  const records = logs.stdout.split(/\r?\n/).filter(Boolean).map(JSON.parse);
  assert(records.some(row => row.msg === "recall_timing" && row.statements > 0 && row.elapsed_us > 0), "missing scoped SQL timings");
  assert(records.some(row => row.msg === "recall_ranking" && row.strict > 0 && !row.overlap), "missing strict snapshot ranking");
  const selected = records.find((row) => row.msg === "recall_expansion_selected" && row.recall_id === receipt.recall_id);
  assert(selected?.correlation_id && selected.level === "DEBUG" && selected.method === "hybrid_rrf_one_hop", "Recall selection must carry the hybrid method and correlation");
  assert(JSON.stringify(selected.evidence_ids) === JSON.stringify(resultIDs), "Recall stdout must identify the exact final ranking");
  const captures = new Map();
  for (const row of records.filter((item) => item.msg === "recall_expansion_candidates" && item.correlation_id === selected.correlation_id)) {
    assert(row.team_id === teamID && row.space_id && row.diagnostic_capture_id, "Recall candidate capture must carry authenticated scope and a capture ID");
    const chunks = captures.get(row.diagnostic_capture_id) || [];
    chunks.push(row);
    captures.set(row.diagnostic_capture_id, chunks);
  }
  const candidates = Array.from(captures.values(), (chunks) => reconstructDiagnosticBody(chunks.sort((left, right) => left.payload_chunk.index - right.payload_chunk.index)));
  const selection = candidates.find((item) => item.paths?.some((path) => path.Term === bridge && resultIDs.includes(path.EvidenceID)));
  assert(selection?.seed_ids.includes(shared[0]) && selection.seed_ids.length <= 5, "protected stdout must explain a returned bridge from the bounded seed set");
  assert(selection.probes.some(probe => probe.Term === "internationalization" && probe.Reason === "high_fanout" && probe.Fanout === 9), "missing noise rejection");
  assert(!selection.paths.some(path => path.Term === "internationalization"), "high-fanout noise admitted as a bridge");
  assert(selection.ranked_peers.some((item) => resultIDs.includes(item.SourceID)), "Recall stdout must show a ranked peer retained after hydration");
  assert(!resultIDs.includes(privateID) && !JSON.stringify(candidates).includes(privateID), "another credential's private Evidence appeared in Recall diagnostics");
  console.log(JSON.stringify({ scenario, recall_id: receipt.recall_id, correlation_id: selected.correlation_id, protected_expansion_diagnostics: true }));
}

async function assertTeamReadOnlyPrivateWrite(key, otherKey) {
  const request = rememberInput("Automation privately remembers an encountered workflow failure.", "automation", "remembers", "workflow failure", "private");
  const result = await mcpSuccess("remember", request, key);
  assert(result.processing_state === "completed" && result.space_kind === "private", "team-read-only key could not remember privately");
  await waitForRecall("workflow failure", request.evidence[0].content, key);
  const foreign = await mcpSuccess("recall_memory", { query: "workflow failure", limit: 20 }, otherKey);
  assert(!(foreign.results ?? []).some((item) => item.context?.includes(request.evidence[0].content)), "private automation memory leaked to another credential");
  const since = new Date().toISOString();
  const denied = await mcpCall("remember", { ...request, idempotency_key: "denied-shared:" + Date.now(), target_space: "team_shared" }, key);
  assert(denied.result?.isError || denied.error, "team-read-only key wrote shared memory");
  const logs = spawnSync("docker", ["compose", "-p", requiredEnv("DENSE_MEM_E2E_COMPOSE_PROJECT"),
    "-f", requiredEnv("DENSE_MEM_E2E_COMPOSE_FILE"), "logs", "--no-color", "--no-log-prefix", "--since", since, "server"],
    { encoding: "utf8", maxBuffer: 8 * 1024 * 1024 });
  assert(logs.status === 0 && !logs.stdout.includes(key), "private key reached write diagnostics or logs unavailable");
  const decisions = logs.stdout.split(/\r?\n/).filter(Boolean).map(JSON.parse);
  assert(decisions.some(event => event.msg === "remember_authorization_denied" && event.team_id === teamID &&
    event.space_kind === "team_shared" && event.reason === "write_denied" && event.key_revision > 0 &&
    event.read_revision > 0 && event.next_action === "check_current_grants_and_space"), "shared denial missing revision or remedy");
  const missing = { ...request, idempotency_key: "missing-target:" + Date.now() };
  delete missing.target_space;
  const missingResult = await mcpCall("remember", missing, key);
  assert(missingResult.result?.isError || missingResult.error, "missing destination was silently selected");
}

async function readPrometheusMetrics() {
  const response = await fetch(`${controlURL}/metrics`, { headers: { Authorization: `Bearer ${telemetryToken}` } });
  assert(response.status === 200, `authenticated Prometheus scrape returned ${response.status}`);
  return response.text();
}

function readReadStageCount(body, expected, metric = "densemem_read_stage_duration_seconds_count") {
  for (const line of body.split("\n")) {
    if (!line.startsWith(metric + "{")) continue;
    const labelsText = line.slice(line.indexOf("{") + 1, line.indexOf("}"));
    const labels = Object.fromEntries([...labelsText.matchAll(/([a-z_]+)="([^"]*)"/g)].map((match) => [match[1], match[2]]));
    if (Object.entries(expected).every(([key, value]) => labels[key] === value)) {
      return Number(line.slice(line.indexOf("}") + 1).trim());
    }
  }
  return 0;
}

async function createTeam(name) {
  return controlJSON("/teams", { method: "POST", body: JSON.stringify({ name, description: "memory-space e2e" }) }).then((body) => body.data);
}

async function createCredential(team, name, extra) {
  const body = await controlJSON(`/teams/${team}/credentials`, { method: "POST", body: JSON.stringify({ name, rate_limit: 300, ...extra }) });
  return { apiKey: body.data.api_key, credential: body.data.credential };
}

async function rotateCredential(team, id) {
  const body = await controlJSON(`/teams/${team}/credentials/${id}/rotate`, { method: "POST", body: JSON.stringify({}) });
  return { apiKey: body.data.api_key, credential: body.data.credential };
}

async function rotateCurrentCredential(key) {
  const body = await httpJSON(`${userURL}/ui/api/credential/rotate`, {
    method: "POST",
    headers: { Authorization: `Bearer ${key}`, "Content-Type": "application/json" },
    body: JSON.stringify({}),
  });
  return { apiKey: body.data.api_key, credential: body.data.credential };
}

async function revokeCredential(team, id) {
  await controlJSON(`/teams/${team}/credentials/${id}`, { method: "DELETE" });
}

async function mcpSuccess(name, args, key) {
  const response = await mcpCall(name, args, key);
  if (response.error || response.result?.isError) {
    throw new Error(`MCP ${name} returned an error: ${JSON.stringify(response.error ?? response.result)}`);
  }
  const text = response.result?.content?.[0]?.text;
  if (typeof text !== "string") throw new Error(`MCP ${name} did not return JSON content`);
  return JSON.parse(text);
}

async function mcpCall(name, args, key = apiKey, httpOptions = {}) {
  return httpJSON(`${userURL}/mcp`, {
    method: "POST",
    headers: { Authorization: `Bearer ${key}`, Accept: "application/json", "Content-Type": "application/json" },
    body: JSON.stringify({ jsonrpc: "2.0", id: ++rpcID, method: "tools/call", params: { name, arguments: args } }),
  }, httpOptions);
}

async function controlJSON(path, options = {}) {
  return httpJSON(`${controlURL}/control/api${path}`, {
    ...options,
    headers: { Authorization: `Bearer ${controlToken}`, "Content-Type": "application/json", ...(options.headers ?? {}) },
  });
}

async function httpJSON(url, options, { allowStatus = false } = {}) {
  const response = await fetch(url, options);
  const text = await response.text();
  let body = {};
  try { body = text ? JSON.parse(text) : {}; } catch { body = { raw: text }; }
  if (!response.ok && !allowStatus) throw new Error(`HTTP ${response.status} ${url}: ${text.slice(0, 400)}`);
  return body;
}

async function waitForRecall(query, needle, key, attempts = 30, delayMs = 1000) {
  for (let attempt = 0; attempt < attempts; attempt += 1) {
    const recall = await mcpSuccess("recall_memory", { query, limit: 20 }, key);
    if ((recall.results ?? []).some((item) => item.context?.includes(needle))) return recall;
    if (attempt + 1 < attempts) await new Promise((resolve) => setTimeout(resolve, delayMs));
  }
  throw new Error(`recall never returned seeded evidence: ${needle}`);
}

function requiredEnv(name) { const value = process.env[name]; if (!value) throw new Error(`${name} is required`); return value; }
function assert(condition, message) { if (!condition) throw new Error(message); }

function rememberInput(content, subject, predicate, object, targetSpace = "team_shared") {
  return {
    target_space: targetSpace,
    idempotency_key: `memory-space-e2e:${Date.now()}:${Math.random()}`,
    evidence: [{ content, source_type: "document", source: "memory-space-e2e", source_group: "memory-space-e2e" }],

  };
}

async function verifySpaceTies() {
  const outsider = await createCredential((await createTeam("E2E tie outsider")).id, "outsider", { scopes: ["read"] });
  const owner = privateWrite.apiKey;
  const peer = sharedRead.apiKey;
  const query = "When does the Solstice archive open?";
  for (const target of ["team_shared", "private", "both"]) {
    const metadata_filter = { tie: target + Date.now() };
    const ids = [];
    for (const space of ["private", "team_shared"]) {
      const relevant = target === "both" || target === space;
      const text = relevant ? "opens in April" : "has a guest book";
      const input = rememberInput(`The Solstice archive ${text} according to the ${space} register ${metadata_filter.tie}.`, "", "", "", space);
      Object.assign(input.evidence[0], { metadata: metadata_filter, force_insert: true });
      ids.push((await mcpSuccess("remember", input, owner)).evidence[0].evidence_id);
    }
    for (const limit of [1, 2]) {
      const options = { limit, metadata_filter };
      const { receipt, records } = await observedRecall(owner, query, [peer, outsider.apiKey], options);
      const actual = receipt.results.map(item => item.evidence_id);
      assert(JSON.stringify(actual) === JSON.stringify(ids.slice(0, limit)), "unexpected cross-space tie order");
      assert(records.filter(row => row.msg === "recall_ranking" && row.returned === 1).length === 2, "expected two singleton branches");
      assert(!records.some(row => row.msg === "decision.reranking.selected"), "unexpected reranking");
      const chunks = records.filter(row => row.msg === "recall_ranked_candidates");
      const spaces = new Set(chunks.map(row => row.space_id));
      assert(spaces.size === 2 && !spaces.has(undefined), "missing branch identity");
      const selected = [...spaces].flatMap(space => reconstructDiagnosticBody(chunks.filter(row => row.space_id === space)).selected);
      assert(selected.length === ids.length && ids.every(id => selected.includes(id)), "both candidates must reach fusion");
      const rank = actual.indexOf(ids[target === "team_shared" ? 1 : 0]) + 1;
      console.log(JSON.stringify({ target, limit, rank, decisions: false, shortlist: [1, 1] }));
      for (const [key, expected, extra] of [[peer, [ids[1]], {}], [outsider.apiKey, [], {}], [owner, [ids[0]], { known_evidence_ids: [ids[1]] }]]) {
        const result = await mcpSuccess("recall_memory", { query, ...options, ...extra }, key);
        assert(JSON.stringify(result.results.map(hit => hit.evidence_id)) === JSON.stringify(expected), "single-space or empty control failed");
      }
    }
  }
}
