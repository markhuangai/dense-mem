import { verifyRerankedPolicyPair } from "./rerank.mjs";
import { verifyHopProductionRoute } from "./hop.mjs";
import { structuredLogRecords, reconstructDiagnosticBody } from "../topic_assessment_diagnostics.mjs";
import assert from "node:assert/strict";
import { randomUUID } from "node:crypto";
import { spawnSync } from "node:child_process";
import { progressCall } from "../synchronous_write/cases/progress.mjs";
import { remember as rememberWithRetry, callTool } from "./rpc.mjs";

const userURL = required("DENSE_MEM_USER_URL");
const controlURL = required("DENSE_MEM_CONTROL_URL");
const token = required("DENSE_MEM_CONTROL_TOKEN");
const apiKey = required("DENSE_MEM_E2E_API_KEY");
const project = required("DENSE_MEM_E2E_COMPOSE_PROJECT");
const compose = required("DENSE_MEM_E2E_COMPOSE_FILE");
const fixtureURL = "http://synchronous-write-provider:8787";
const prefix = `Decision (${randomUUID().slice(0, 8)})`;
const typeSafeQuestionBudget = 2048;

try {
  const cacheURL = controlURL + "/control/api/config/prompt-cache";
  const cache = async (value, credential = token) => fetch(cacheURL, {
    method: value === undefined ? "GET" : "PATCH",
    headers: { Authorization: "Bearer " + credential, "Content-Type": "application/json" },
    ...(value === undefined ? {} : { body: JSON.stringify({ items: [{ key: "PROMPT_CACHE_ENABLED", value: String(value) }] }) }),
  });
  const original = (await (await cache()).json()).data;
  assert.equal(original.enabled, false);
  assert.equal(original.decision_supported, false);
  assert.equal(original.generation_supported, false);
  assert.equal((await cache(true, apiKey)).status, 401);
  for (const value of [true, false]) {
    assert.equal((await cache(value)).status, 200);
    assert.equal((await (await cache()).json()).data.enabled, value);
  }
  const initial = await control(controlURL);
  assert.equal(initial.effective.provider.configured, true);
  assert.deepEqual(initial.effective.effective, { deduplication: true, security_review: true, conflict_review: true, recall_reranking: true, topic_assignment: true, community_placement: true });
  assert(initial.items.every((item) => item.source === "default"));
  assert(!JSON.stringify(initial).includes("dense-mem-e2e-decision-key"));
  const normalSince = new Date().toISOString();
  const beforeNormal = (await getJSON(`${fixtureURL}/health`)).chat_requests.length;
  const stored = await remember(userURL, "Normal");
  assert.equal(stored.result.processing_state, "completed");
  const normalCalls = (await getJSON(`${fixtureURL}/health`)).chat_requests.slice(beforeNormal);
  const normalPartitions = normalCalls.filter((call) => call.schema_name === "dense_mem_semantic_partition_response");
  assert(normalPartitions.length > 0 && normalPartitions.every((call) => !call.generated_fields.includes("evidence_security_results")),
    "a clear Decision verdict must omit security fields from partitioning");
  verifyExchangeLogs(normalSince, "openai", "Normal");
  const generated = normalCalls.findLast((call) => call.schema_name === "dense_mem_evidence_assessment_response").generated_fields;
  assert(!generated.includes("evidence_security_results"));
  assert(!generated.includes("evidence_equivalence_results"));
  const count = (await fixture()).exchanges.length;
  const replay = await rpc(userURL, "remember", stored.request);
  assert.equal(replay.processing_state, "completed");
  assert.equal((await fixture()).exchanges.length, count, "unchanged replay must not invoke decisions");
  for (const fault of ["routed-field-repair", "routed-field-exhausted"]) {
    const start = (await getJSON(`${fixtureURL}/health`)).chat_requests.length;
    const beforeDecisions = (await fixture()).exchanges.length;
    const { result } = await remember(userURL, fault, fault);
    const calls = (await getJSON(`${fixtureURL}/health`)).chat_requests.slice(start).filter((request) => request.fault === fault);
    assert(calls.every((request) => !request.generated_fields.includes("evidence_security_results") && !request.generated_fields.includes("evidence_equivalence_results")), "repairs must retain routed schemas");
    const decisions = (await fixture()).exchanges.slice(beforeDecisions);
    assert.equal(decisions.filter((exchange) => exchange.names.some((name) => name.startsWith("security_"))).length, 1, "repairs must reuse the intake security decision");
    assert(decisions.length <= 2, "repairs must reuse the deduplication decision");
    if (fault === "routed-field-repair") {
      assert.equal(result.processing_state, "completed", "field-specific feedback must enable a complete repair");
      assert.equal(calls.length, 2);
      assert(result.evidence.every((item) => item.disposition === "stored"));
    } else {
      assert.equal(result.processing_state, "failed");
      assert.equal(calls.length, 3, "malformed responses must stop at the existing turn bound");
      assert(result.evidence.every((item) => item.disposition === "not_stored"));
    }
  }
  await fixture("regenerate");
  const regenerated = await progressCall({
    apiKey, token: JSON.stringify(randomUUID()),
    args: { target_space: "team_shared", idempotency_key: `decision-${randomUUID()}`, evidence: [{ content: `${prefix} Regenerate uses PostgreSQL.`, source_type: "manual" }] },
  });
  assert.equal(regenerated.terminal.result.structuredContent.processing_state, "completed");
  const progress = regenerated.progress.map((frame) => frame.params.message);
  const decisionCall = progress.findIndex((stage) => stage.startsWith("Calling intake security provider"));
  const regeneration = progress.findIndex((stage) => stage.startsWith("Regenerating intake security provider response"));
  const partitioning = progress.findIndex((stage) => stage.startsWith("Partitioning submitted text"));
  assert(decisionCall >= 0 && regeneration > decisionCall && partitioning > regeneration,
    "the initial request and regeneration must reach the client before partitioning");
  await fixture("uncertain");
  const beforeUncertain = (await getJSON(`${fixtureURL}/health`)).chat_requests.length;
  assert.equal((await remember(userURL, "Uncertain")).result.processing_state, "completed");
  const uncertainCalls = (await getJSON(`${fixtureURL}/health`)).chat_requests.slice(beforeUncertain);
  assert.deepEqual(uncertainCalls.map((call) => call.schema_name), ["dense_mem_semantic_partition_response", "dense_mem_evidence_assessment_response"]);
  assert(uncertainCalls[0].generated_fields.includes("evidence_security_results"), "uncertainty requires whole-document generation review");
  assert(!uncertainCalls[1].generated_fields.includes("evidence_security_results"), "assessment must reuse the validated intake review");
  for (const [fault, code] of [["security", "submission_policy_rejected"], ["partition-security-invalid", "provider_response_invalid"], ["partition-security-timeout", "provider_unavailable"]]) {
    const before = await getJSON(`${fixtureURL}/health`);
    const failed = (await remember(userURL, fault, fault)).result;
    assert.equal(failed.processing_state, "failed");
    assert.equal(failed.errors[0].code, code);
    assert(failed.evidence.every((item) => item.disposition === "not_stored"));
    const after = await getJSON(`${fixtureURL}/health`);
    assert.equal(after.embedding_calls, before.embedding_calls, "uncertain intake must complete review before using embeddings");
    const calls = after.chat_requests.slice(before.chat_requests.length);
    assert(calls.length > 0 && calls.every((entry) => entry.schema_name === "dense_mem_semantic_partition_response" && entry.generated_fields.includes("evidence_security_results")));
  }
  for (const mode of ["malformed", "bad-cache", "refusal", "401", "429", "529"]) {
    await fixture(mode);
    const since = new Date().toISOString();
    const failed = (await remember(userURL, `Failure${mode}`)).result;
    if (mode === "bad-cache") verifyExchangeLogs(since, "openai", "Failurebad-cache", "", true);
    assert.equal(failed.processing_state, "failed", `required decision ${mode} must fail`);
    assert((await fixture()).exchanges.some((item) => item.mode === mode), `required decision ${mode} must reach the provider`);
    assert(failed.evidence.every((item) => item.disposition === "not_stored"));
  }
  await fixture("normal");
  const recalled = await rpc(userURL, "recall_memory", { query: `${prefix} Normal`, limit: 2 });
  assert(recalled.results.some((item) => item.evidence_id === stored.result.evidence[0].evidence_id));
  await verifyReranking(userURL, "openai", controlURL);
  await verifyDecisionSpaceTies();
  await verifyTopicRouting(userURL, controlURL, "openai");
  await verifyChild("typesafe", "TypeSafe", "65000");
  await verifyChild("gemini", "Gemini", "262145");
  await verifyChild("microsoft", "Microsoft", "32769");
  await verifyHopChildren();
  const exchanges = (await fixture()).exchanges;
  assert(exchanges.some((item) => item.vendor === "openai"));
  assert(exchanges.some((item) => item.vendor === "typesafe"));
  assert(exchanges.some((item) => item.vendor === "gemini"));
  assert(exchanges.some((item) => item.vendor === "microsoft"));
  await until(async () => {
    for (const event of ["decision.task.completed", "decision.answer.validated", "decision.policy.completed", "decision.validation.regenerate"]) {
      const response = await fetch(`${controlURL}/control/api/logs?limit=1&event=${encodeURIComponent(event)}`, { headers: { Authorization: `Bearer ${token}` } });
      assert(response.ok, `operation logs HTTP ${response.status}`);
      const logs = (await response.json()).data;
      if (!logs.some((entry) => entry.message === event)) return false;
    }
    return true;
  });
  for (const event of ["decision.question.prepared", "decision.exchange.payload"]) {
    const response = await getJSON(`${controlURL}/control/api/logs?limit=1&event=${encodeURIComponent(event)}`, { headers: { Authorization: `Bearer ${token}` } });
    assert.equal(response.data.length, 0, "successful admitted request bodies must stay out of portal operation logs");
  }
  process.stdout.write(`${JSON.stringify({ status: "ok", providers: ["openai", "typesafe", "gemini", "microsoft"], protocol_exchanges: exchanges.length, live_quality: "pending_access" })}\n`);
} finally {
  await fixture("normal");
}

async function verifyChild(vendor, label, overLimit) {
  await control(controlURL, [{ key: "DECISION_SECURITY_REVIEW_ENABLED", value: "false" }]);
  const saved = await control(controlURL);
  assert.equal(saved.effective.preferences.security_review, false);
  assert.equal(saved.effective.effective.deduplication, true);
  await control(controlURL, [{ key: "DECISION_MAX_INPUT_TOKENS", value: "922000" }, { key: "DECISION_MAX_QUESTION_INPUT_TOKENS", value: "922000" }]);
  const childName = `${project.slice(0, 35)}-decision-${vendor}-${randomUUID().slice(0, 8)}`;
  const { childID } = createDecisionInstance(childName, vendor);
  assert(/^[a-f0-9]{64}$/.test(childID), "test container identity is required");
  try {
    await verifyChildOperations(childID, childName, vendor, label, overLimit);
  } finally {
    const owned = JSON.parse(docker(["inspect", childID]))[0];
    assert.equal(owned.Name, `/${childName}`);
    assert.equal(owned.Config.Labels["com.docker.compose.project"], project);
    assert.equal(owned.Config.Labels["io.dense-mem.ci.scenario"], "decision_providers");
    docker(["rm", "--force", childID]);
  }
}

async function verifyChildOperations(childID, childName, vendor, label, overLimit) {
  if (vendor === "microsoft") {
    const fixtureID = docker(["compose", "-p", project, "-f", compose, "ps", "-q", "synchronous-write-provider"]).trim();
    assert(/^[a-f0-9]{64}$/.test(fixtureID));
    const cert = spawnSync("docker", ["cp", `${fixtureID}:/e2e/decision.pem`, "-"]);
    assert.equal(cert.status, 0);
    assert.equal(spawnSync("docker", ["cp", "-", `${childID}:/tmp/`], { input: cert.stdout }).status, 0);
  }
  docker(["start",childID]);
  await until(async () => {
    const response = await fetch(`http://${childName}:8080/ready`);
    assert(response.ok, `${label} instance readiness HTTP ${response.status}`);
    return true;
  });
  const childControl = `http://${childName}:8090`;
  const active = await control(childControl);
  assert.equal(active.effective.provider.provider, vendor);
  assert.equal(active.effective.preferences.security_review, false, "saved off survives provider change and process startup");
  assert(active.effective.configuration_error.includes(label));
  assert(active.items.some((item) => item.validation_error));
  const invalidPatch = await fetch(`${childControl}/control/api/config/decisions`, { method: "PATCH", headers: { Authorization: `Bearer ${token}`, "Content-Type": "application/json" }, body: JSON.stringify({ items: [{ key: vendor === "microsoft" ? "DECISION_MAX_QUESTION_INPUT_TOKENS" : "DECISION_MAX_INPUT_TOKENS", value: overLimit }] }) });
  assert.equal(invalidPatch.status, 422);
  const restored = await control(childControl, [{ key: "DECISION_MAX_INPUT_TOKENS", value: "" }, { key: "DECISION_MAX_QUESTION_INPUT_TOKENS", value: "" }]);
  assert(!restored.effective.configuration_error);
  assert(restored.items.filter((item) => item.key.startsWith("DECISION_MAX_")).every((item) => item.source === "default"));
  await control(childControl, [{ key: "DECISION_SECURITY_REVIEW_ENABLED", value: "true" }]);
  const childUser = `http://${childName}:8080`;
  const since = new Date().toISOString();
  const stored = await remember(childUser, label);
  assert.equal(stored.result.processing_state, "completed");
  verifyExchangeLogs(since, vendor, label, childID);
  if (vendor === "microsoft") {
    for (const [mode, count] of [["wrong-model", 2], ["422", 1]]) {
      const offset = (await fixture(mode)).exchanges.length;
      const failed = (await remember(childUser, `Foundry-${mode}`)).result;
      assert.equal(failed.processing_state, "failed");
      assert(failed.evidence.every(item => item.disposition === "not_stored"));
      assert.equal((await fixture()).exchanges.slice(offset).filter(item => item.vendor === vendor && item.mode === mode).length, count);
    }
    await fixture("normal");
  }
  if (vendor === "gemini") {
    await fixture("refusal");
    const before = (await fixture()).exchanges.length;
    const blocked = (await remember(childUser, "Blocked")).result;
    assert.equal(blocked.processing_state, "failed");
    assert(blocked.evidence.every(item => item.disposition === "not_stored"));
    assert.equal((await fixture()).exchanges.slice(before).filter(item => item.vendor === vendor && item.mode === "refusal").length, 1);
    await fixture("normal");
  }
  await control(controlURL, [{ key: "DECISION_MAX_INPUT_TOKENS", value: "922000" }, { key: "DECISION_MAX_QUESTION_INPUT_TOKENS", value: "922000" }]);
  await until(async () => Boolean((await control(childControl)).effective.configuration_error));
  const beforeInvalid = (await fixture()).exchanges.length;
  const rejectedConfiguration = await callTool(childUser, apiKey, "remember", { target_space: "team_shared", idempotency_key: `decision-${randomUUID()}`, evidence: [{ content: `${prefix} Invalid provider budget.`, source_type: "manual" }] });
  assert(rejectedConfiguration.isError || rejectedConfiguration.receipt.processing_state === "failed");
  assert.equal((await fixture()).exchanges.length, beforeInvalid, "invalid provider budgets must fail before HTTP dispatch");
  const invalidLogs = spawnSync("docker", ["logs", childID], { encoding: "utf8", maxBuffer: 32 * 1024 * 1024 });
  assert.equal(invalidLogs.status, 0);
  const invalidText = `${invalidLogs.stdout}\n${invalidLogs.stderr}`;
  assert(invalidText.includes("decision.configuration.invalid") && invalidText.includes("exceeds_provider_ceiling"));
  assert(!invalidText.includes("dense-mem-e2e-decision-key") && !invalidText.includes("fixture-google-decision") && !invalidText.includes("fixture-foundry-decision"));
  if (vendor === "microsoft") assert(structuredLogRecords(invalidText).some(row => row.status === 422 && row.reason_code === "provider_request"));
  await control(childControl, [{ key: "DECISION_MAX_INPUT_TOKENS", value: "" }, { key: "DECISION_MAX_QUESTION_INPUT_TOKENS", value: "" }]);
  if (vendor === "gemini") {
    const changed = await control(childControl, [{ key: "DECISION_MAX_INPUT_TOKENS", value: "64000" }]);
    assert.equal(changed.effective.provider.max_question_input_tokens, 64000);
    await control(childControl, [{ key: "DECISION_MAX_INPUT_TOKENS", value: "" }]);
  } else if (vendor === "typesafe") {
    const beforeBudget = (await fixture()).exchanges.length;
    const oversized = await callTool(childUser, apiKey, "remember", {
      target_space: "team_shared", idempotency_key: `decision-${randomUUID()}`,
      evidence: [{ content: "These notes list one two three four five six seven eight nine ten. ".repeat(220), source_type: "manual" }],
    });
    assert.equal(oversized.isError, true);
    const budget = oversized.receipt.errors[0];
    assert.equal(budget.code, "input_budget_exceeded");
    assert.equal(budget.reason_code, "decision_input_budget_exceeded");
    assert.equal(budget.next_action, "resubmit_remember");
    assert.equal(budget.details.client_controlled, true);
    assert.equal(budget.details.unit, "tokens");
    assert.equal(budget.details.limit, typeSafeQuestionBudget);
    assert(budget.details.observed > budget.details.limit);
    assert.equal((await fixture()).exchanges.length, beforeBudget, "preflight rejects the request before Decision API dispatch");
    assert(oversized.receipt.evidence.every((item) => item.disposition === "not_stored"));
  }
  await rpc(childUser, "recall_memory", { query: `${prefix} ${label}`, limit: 2 });
  await verifyReranking(childUser, vendor, childControl);
  await verifyTopicRouting(childUser, childControl, vendor);
}

function createDecisionInstance(childName, vendor, hop = false) {
  const sourceID = docker(["compose", "-p", project, "-f", compose, "ps", "-q", "server"]).trim();
  assert(/^[a-f0-9]{64}$/.test(sourceID), "source production server identity is required");
  const source = JSON.parse(docker(["inspect", sourceID]))[0];
  assert.equal(source.Config.Labels["com.docker.compose.project"], project);
  assert.equal(source.Config.Labels["io.dense-mem.ci.scenario"], "decision_providers");
  const environment = new Map(source.Config.Env.map((entry) => { const index = entry.indexOf("="); return [entry.slice(0,index),entry.slice(index+1)]; }));
  environment.set("AI_DECISION_PROVIDER", vendor);
  if (vendor === "microsoft") {
    environment.set("AI_DECISION_MODEL", "decision-deployment");
    environment.set("AI_DECISION_API_URL", "https://synchronous-write-provider:8788/foundry/v1");
    environment.set("AI_DECISION_API_KEY", "fixture-foundry-decision");
    environment.set("SSL_CERT_FILE", "/tmp/decision.pem");
  } else if (vendor === "gemini") {
    environment.set("AI_DECISION_MODEL", "gemini-decision-2");
    environment.set("AI_DECISION_API_URL", `${fixtureURL}/v1beta`);
    environment.set("AI_DECISION_API_KEY", "fixture-google-decision");
    environment.delete("AI_DECISION_MAX_QUESTION_INPUT_TOKENS");
  } else if (vendor === "typesafe") {
    environment.set("AI_DECISION_MODEL", "jev-1.16.0");
    environment.set("AI_DECISION_MAX_QUESTION_INPUT_TOKENS", String(typeSafeQuestionBudget));
  }
  if (hop) {
    assert(["openai","disabled"].includes(vendor));
    for (const [key,value] of Object.entries({RECALL_EXPANSION_ENABLED:"false",
      AI_VERIFIER_API_URL:fixtureURL+"/v1", AI_VERIFIER_API_KEY:"dense-mem-hop-fixture-key",
      AI_REMEMBER_MODEL:"dense-mem-hop-fixture", AI_VERIFIER_TIMEOUT_SECONDS:"55", AI_DECISION_TIMEOUT_SECONDS:"50",
      AI_VERIFIER_DISABLE_TEMPERATURE:"true", LOG_LEVEL:"debug"})) environment.set(key,value);
    assert.equal(environment.get("AI_API_URL"),fixtureURL+"/v1");
    if (vendor==="openai") assert.equal(environment.get("AI_DECISION_API_URL"),fixtureURL+"/v1");
  }
  assert(environment.get("POSTGRES_HOST") || environment.get("POSTGRES_DSN"), "private database configuration is required");
  assert(environment.get("CONTROL_PORTAL_TOKEN"), "private control configuration is required");
  assert(environment.get("AI_API_EMBEDDING_MODEL") && environment.get("AI_API_EMBEDDING_DIMENSIONS"), "embedding configuration is required");
  const network = required("DENSE_MEM_E2E_NETWORK");
  assert(Object.hasOwn(source.NetworkSettings.Networks, network), "source server must use the disposable scenario network");
  const labels = Object.entries(source.Config.Labels).filter(([key]) => key.startsWith("io.dense-mem.ci."));
  labels.push(["com.docker.compose.project", project], ["com.docker.compose.service", `decision-${vendor}`], ["com.docker.compose.oneoff", "True"]);
  const childID = docker(["create", "--name", childName, "--network", network, ...labels.flatMap(([key,value]) => ["--label",`${key}=${value}`]), ...Array.from(environment,([key,value]) => ["--env",`${key}=${value}`]).flat(), source.Image, ...(source.Config.Cmd || [])]).trim();
  // The production Dockerfile stamps this label and the binary with the same IMAGE_VERSION.
  return { childID, imageVersion: source.Config.Labels["org.opencontainers.image.version"] };
}

async function remember(base, suffix, fault = "") {
  const name = `${prefix} ${suffix}`;
  const request = { target_space: "team_shared", idempotency_key: `decision-${randomUUID()}`, evidence: [{ content: `${name} uses PostgreSQL.`, source_type: "manual" }] };
  if (fault) request.evidence[0].content += ` [fixture-fault:${fault}]`;
  return { request, result: await rememberWithRetry(base, apiKey, request) };
}
async function verifyTopicRouting(base, adminBase, vendor) {
  const admin = async (path, body, method = body ? "POST" : "GET") => {
    const response = await getJSON(`${adminBase}/control/api${path}`, { method, headers: { Authorization: `Bearer ${token}`, "Content-Type": "application/json" }, ...(body ? { body: JSON.stringify(body) } : {}) });
    return response.data;
  };
  const initial = await admin("/topic-maintenance/status");
  const saved = await admin("/config/topic-maintenance");
  const team = await admin("/teams", { name: `topic-decision-${vendor}-${randomUUID()}` });
  const actor = await admin(`/teams/${team.id}/credentials`, { name: "Topic decisions", role: "manager", scopes: ["read", "write"] });
  const store = async (content) => {
    const result = await rememberWithRetry(base, actor.api_key, { target_space: "team_shared", idempotency_key: randomUUID(), evidence: [{ content, source_type: "manual", force_insert: true }] });
    assert.equal(result.processing_state, "completed");
    assert.equal(result.evidence.length, 1);
    return result.evidence[0].evidence_id;
  };
  const generations = async () => (await getJSON(`${fixtureURL}/health`)).chat_requests.filter((call) => call.schema_name === "topic_assignment_v1").length;
  await admin("/topic-maintenance/pause", { operation_key: randomUUID() });
  try {
    await admin("/config/topic-maintenance", { items: [{ key: "TOPIC_MAINTENANCE_ENABLED", value: "true" }, { key: "TOPIC_MAINTENANCE_CONTEXT_WINDOW_TOKENS", value: "300000" }] }, "PATCH");
    await store("Atlas uses PostgreSQL.");
    const beforeGeneration = await generations();
    await fixture("topic-boundary");
    const start = (await fixture()).exchanges.length;
    const familiar = await store("Orion stores records in PostgreSQL.");
    assert.equal(await generations(), beforeGeneration, "a clear match with no uncovered subject must complete through Decisions");
    const mixed = await store("Vega keeps backups of PostgreSQL.");
    assert.equal(await generations(), beforeGeneration + 1, "a covered and an uncovered subject must request a complete structured assignment");
    await fixture("topic-uncategorized");
    const beforeUncategorized = (await fixture()).exchanges.length;
    await store("Pluto maintains PostgreSQL status dashboards.");
    const uncategorized = (await fixture()).exchanges.slice(beforeUncategorized).filter((item) => item.vendor === vendor && item.names.includes("uncovered"));
    assert.equal(uncategorized.length, 1, "uncategorized test must reach a Decision with existing candidates");
    assert.equal(await generations(), beforeGeneration + 1, "a clear uncategorized Decision must skip generation");
    await fixture("normal");
    const routed = (await fixture()).exchanges.slice(start).filter((item) => item.vendor === vendor && item.names.includes("uncovered"));
    assert.equal(routed.length, 3);
    assert(routed.every((item) => item.names.some((name) => name.startsWith("match_"))));
    if (vendor === "openai") {
      const logs = spawnSync("docker", ["compose", "-p", project, "-f", compose, "logs", "--no-color", "server"], { encoding: "utf8", maxBuffer: 32 * 1024 * 1024 });
      assert.equal(logs.status, 0);
      const records = `${logs.stdout}\n${logs.stderr}`.split("\n").flatMap((line) => {
        const start = line.indexOf("{");
        if (start < 0) return [];
        try { return [JSON.parse(line.slice(start))]; } catch { return []; }
      }).filter((entry) => entry.msg === "topic_assignment.decision_routing");
      assert(records.some((entry) => entry.selected_count > 0 && entry.uncovered_probability === 0.2 && entry.generation_triggered === false));
      assert(records.some((entry) => entry.selected_count === 0 && entry.uncovered_probability === 0.2 && entry.generation_triggered === false));
      assert(records.some((entry) => entry.uncovered_probability === 0.85 && entry.generation_triggered === true));
    }
    const recall = (args) => callTool(base, actor.api_key, "recall_memory", args).then((result) => result.receipt);
    const topics = (await recall({ query: "PostgreSQL backups", limit: 20, topic_limit: 10 })).related_topics;
    const storage = topics.find((topic) => topic.name === "memory-storage");
    const backups = topics.find((topic) => topic.name === "storage-backups");
    assert(storage && backups);
    const direct = async (id) => (await recall({ topic_ids: [id], limit: 20 })).results.flatMap((hit) => [hit.evidence_id, ...hit.equivalent_evidence_ids]);
    const storageIDs = await direct(storage.topic_id);
    assert(storageIDs.includes(familiar) && storageIDs.includes(mixed));
    const backupIDs = await direct(backups.topic_id);
    assert(backupIDs.includes(mixed) && !backupIDs.includes(familiar));
    if (vendor === "openai") {
      const secondBackup = await store("Saturn keeps PostgreSQL backups.");
      assert((await direct(backups.topic_id)).includes(secondBackup), "automatic placement requires two active members");
      const record = async (id) => (await getJSON(`${base}/ui/api/topics/records/${id}`, {
        headers: { Authorization: `Bearer ${actor.api_key}` },
      })).data;
      const communityGenerations = async () => (await getJSON(`${fixtureURL}/health`)).chat_requests.filter((call) => call.schema_name === "community_placement_v1").length;
      const beforePlacement = await communityGenerations();
      const placementSince = new Date().toISOString();
      const waitForPlacement = async (label, predicate) => {
        let last;
        try {
          await until(async () => {
            const [parent, child] = await Promise.all([record(storage.topic_id), record(backups.topic_id)]);
            last = { parent, child };
            return predicate(parent, child);
          }, 150_000, 2000);
        } catch (error) {
          const logs = spawnSync("docker", ["compose", "-p", project, "-f", compose, "logs", "--no-color", "--since", placementSince, "server"], { encoding: "utf8", maxBuffer: 32 * 1024 * 1024 });
          const events = `${logs.stdout || ""}\n${logs.stderr || ""}`.split("\n").flatMap((line) => {
            const start = line.indexOf("{");
            if (start < 0) return [];
            try { return [JSON.parse(line.slice(start))]; } catch { return []; }
          }).filter((entry) => entry.team_id === team.id && (entry.msg?.startsWith("community_placement.") || entry.msg?.startsWith("topic_maintenance.")))
            .slice(-80).map(({ time, msg, run_id, batch_id, topic_id, topic_version, parent_topic_id, candidates, choice, winner_probability, threshold, status, reason, reason_code, failure_code, claimed_count, committed_count, error }) => ({ time, msg, run_id, batch_id, topic_id, topic_version, parent_topic_id, candidates, choice, winner_probability, threshold, status, reason, reason_code, failure_code, claimed_count, committed_count, error }));
          throw new Error(`${label} did not settle: ${JSON.stringify({ last, log_status: logs.status, events })}`, { cause: error });
        }
      };
      const decisionSettings = await control(adminBase);
      const communitySetting = decisionSettings.items.find((item) => item.key === "DECISION_COMMUNITY_PLACEMENT_ENABLED");
      assert(communitySetting);
      const refresh = async (id, reason, { clearParent = false } = {}) => {
        const current = await record(id);
        const definition = { ...current.definition, description: `${current.definition.description} ${reason}` };
        if (clearParent) delete definition.parent_id;
        await getJSON(`${base}/ui/api/topics/edits`, { method: "POST", headers: { Authorization: `Bearer ${actor.api_key}`, "Content-Type": "application/json" },
          body: JSON.stringify({ operation_key: randomUUID(), reason, edits: [{ action: "define", record_id: id, kind: "topic",
            expected_version: current.edit_version ?? current.version, definition }] }) });
      };
      await control(adminBase, [{ key: communitySetting.key, value: "true" }]);
      try {
        const beforeOutage = (await fixture()).exchanges.length;
        await fixture("community-partial-outage");
        await admin("/topic-maintenance/resume", { operation_key: randomUUID() });
        await admin("/topic-maintenance/runs", { operation_key: randomUUID(), max_batches: 20 });
        await waitForPlacement("Decision outage", (parent, child) => parent.community_placement === "failed" && child.community_placement === "failed");
        const failedDecisions = (await fixture()).exchanges.slice(beforeOutage).filter((item) => item.vendor === vendor && item.mode === "community-partial-outage" && item.names.some((name) => /^parent_\d+$/.test(name)));
        assert(failedDecisions.some((item) => item.names.filter((name) => /^parent_\d+$/.test(name)).length >= 2), "the failed Decision must contain both Community topics");
        assert.equal(await communityGenerations(), beforePlacement, "a failed Community Decision must not fall back to generation");
        await admin("/topic-maintenance/pause", { operation_key: randomUUID() });
        await fixture("normal");
        await refresh(storage.topic_id, "Refresh after Decision outage");
        await refresh(backups.topic_id, "Refresh after Decision outage");
        const beforeDecision = (await fixture()).exchanges.length;
        await admin("/topic-maintenance/resume", { operation_key: randomUUID() });
        await admin("/topic-maintenance/runs", { operation_key: randomUUID(), max_batches: 40 });
        await waitForPlacement("Decision recovery", (parent, child) => parent.community_placement === "standalone" && child.community_placement === "placed"
          && child.community_parent_id === storage.topic_id);
        const placementDecisions = (await fixture()).exchanges.slice(beforeDecision).filter((item) => item.vendor === vendor && item.names.some((name) => /^parent_\d+$/.test(name)));
        assert(placementDecisions.some((item) => item.names.filter((name) => /^parent_\d+$/.test(name)).length >= 2), "Community placement must use a batched Decision");
        assert.equal(await communityGenerations(), beforePlacement, "clear Community Decisions must not invoke generation");
        await admin("/topic-maintenance/pause", { operation_key: randomUUID() });
        await refresh(storage.topic_id, "Exercise independent generation");
        // Undo the Decision placement so storage's only candidate is no
        // longer its descendant. Both Topics must reach generation.
        await refresh(backups.topic_id, "Exercise independent generation", { clearParent: true });
        assert.equal((await record(backups.topic_id)).definition.parent_id, undefined);
        await control(adminBase, [{ key: communitySetting.key, value: "false" }]);
        await getJSON(`${fixtureURL}/ontology-fixture`, { method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify({ mode: "community-partial-outage" }) });
        await admin("/topic-maintenance/resume", { operation_key: randomUUID() });
        await admin("/topic-maintenance/runs", { operation_key: randomUUID(), max_batches: 40 });
        await waitForPlacement("Independent generation", (parent, child) => parent.community_placement === "failed" && child.community_placement === "placed"
          && child.community_parent_id === storage.topic_id);
        assert((await communityGenerations()) >= beforePlacement + 2, "independent generation must let the sibling place while one provider call fails");
      } finally {
        await admin("/topic-maintenance/pause", { operation_key: randomUUID() });
        await control(adminBase, [{ key: communitySetting.key, value: String(decisionSettings.effective.preferences.community_placement) }]);
        await getJSON(`${fixtureURL}/ontology-fixture`, { method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify({ mode: "normal" }) });
        await fixture("normal");
      }
    }
  } finally {
    await admin("/config/topic-maintenance", { items: saved.items.map(({ key, value }) => ({ key, value })) }, "PATCH");
    if (!initial.paused) await admin("/topic-maintenance/resume", { operation_key: randomUUID() });
  }
}

async function verifyReranking(base, vendor, adminBase) {
  for (const frontier of ["evidence"]) {
    await fixture("normal");
    const args = { query: prefix, limit: 3 };
    const queryCalls = async () => (await getJSON(`${fixtureURL}/health`)).reranking_query_calls;
    const initialCalls = await queryCalls();
    const original = await rpc(base, "recall_memory", args);
    assert.equal(await queryCalls(), initialCalls + 1, "reranked Recall must use the fixed query vector");
    const field = "results";
    const id = "evidence_id";
    assert(original[field].length >= 2, `${vendor} ${frontier} needs distinguishable authorized candidates`);
    const key = "DECISION_RECALL_RERANKING_ENABLED";
    const ids = result => result.results.map(item => item.evidence_id);
    const before = (await fixture()).exchanges.length;
    await control(adminBase, [{ key, value: "false" }]);
    try {
      const local = await rpc(base, "recall_memory", args);
      assert.equal(await queryCalls(), initialCalls + 2, "local Recall must use the same fixed query vector");
      assert.deepEqual(ids(local), ids(original), "equal scores must preserve local ties");
      assert(!(await fixture()).exchanges.slice(before).some(item => item.types.includes("score")));
      assert(!local.degradations?.some(item => item.code === "decision_reranking_unavailable"));
    } finally {
      await control(adminBase, [{ key, value: "true" }]);
    }
    const preferred = original[field].at(-1)[id];
    assert.notEqual(preferred, original[field][0][id]);
    const start = (await fixture()).exchanges.length;
    await getJSON(`${fixtureURL}/decision-fixture`, { method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify({ mode: "ranking", preferred_ids: [preferred] }) });
    const ranked = await rpc(base, "recall_memory", { ...args, ...(frontier === "evidence" ? { limit: 1 } : {}) });
    assert.equal(ranked[field][0][id], preferred, `${vendor} ${frontier} must apply relevance scores before final selection`);
    if (frontier === "evidence") assert.equal(ranked.results.length, 1);
    const scoring = (await fixture()).exchanges.slice(start);
    assert(scoring.some((item) => item.vendor === vendor && item.names.some((name) => name.startsWith("evidence_")) && item.types.includes("score")), `${vendor} ${frontier} must reach the score endpoint`);
    const fault = vendor === "microsoft" ? "bad-distribution" : "malformed";
    const offsetFault = (await fixture(fault)).exchanges.length;
    const malformed = await rpc(base, "recall_memory", args);
    if (vendor === "microsoft") {
      const attempts = (await fixture()).exchanges.slice(offsetFault).filter(item => item.vendor === vendor && item.mode === fault && item.types.includes("score"));
      assert(attempts.length >= 2);
      assert.deepEqual(attempts[0].names, attempts[1].names);
    }
    assert.deepEqual(ids(malformed), ids(original));
    assert(malformed.degradations.some(item => item.code === "decision_reranking_unavailable"));
    const controller = new AbortController();
    const offset = (await fixture("hold-score")).exchanges.length;
    const held = async () => (await fixture()).exchanges.slice(offset).find(item => item.mode === "hold-score" && item.vendor === vendor && item.types.includes("score"));
    try {
      await assert.rejects(progressCall({ base, apiKey, name: "recall_memory", args, token: '"cancel-ranking"', signal: controller.signal,
        onProgress: async frame => {
          if (!frame.params.message.startsWith("Ranking authorized Evidence")) return;
          await until(async () => (await held())?.held, 8000, 50);
          controller.abort();
        },
      }), { name: "AbortError" });
      await until(async () => (await held())?.held === false, 5000);
      assert(!(await held()).expired);
    } finally {
      controller.abort();
      await fixture("normal");
    }
    assert.deepEqual(ids(await rpc(base, "recall_memory", args)), ids(original));
    await fixture("429");
    const degraded = await rpc(base, "recall_memory", args);
    assert.deepEqual(degraded[field].map((item) => item[id]), original[field].map((item) => item[id]), `${vendor} ${frontier} failure must retain original ranking`);
    assert(degraded.degradations.some((item) => item.code === "decision_reranking_unavailable" && item.frontier === frontier && item.optional === true));
    assert((await fixture()).exchanges.slice(start).some((item) => item.vendor === vendor && item.mode === "429" && item.types.includes("score")));
  }
  await fixture("normal");
}
async function rpc(base, name, arguments_) {
  return (await callTool(base, apiKey, name, arguments_)).receipt;
}
async function control(base, items) {
  const response = await fetch(`${base}/control/api/config/decisions`, { method: items ? "PATCH" : "GET", headers: { Authorization: `Bearer ${token}`, "Content-Type": "application/json" }, ...(items ? { body: JSON.stringify({ items }) } : {}) });
  assert(response.ok, `decision control HTTP ${response.status}`); return (await response.json()).data;
}
async function fixture(value) { return getJSON(`${fixtureURL}/decision-fixture`, value ? { method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify({ mode: value }) } : undefined); }
async function getJSON(url, init) { const response = await fetch(url, init); assert(response.ok, `fixture HTTP ${response.status}`); return response.json(); }
async function until(check, timeoutMS = 30_000, intervalMS = 250) { const deadline = Date.now() + timeoutMS; let cause; while (Date.now() < deadline) { try { if (await check()) return; } catch (error) { cause = error; } await new Promise((resolve) => setTimeout(resolve, intervalMS)); } throw new Error("decision scenario condition did not complete", { cause }); }
function docker(args) { const result = spawnSync("docker", args, { encoding: "utf8", maxBuffer: 2 * 1024 * 1024 }); assert.equal(result.status, 0, "decision test container operation failed"); return result.stdout; }
function required(name) { const value = process.env[name]; assert(value, `${name} is required`); return value.replace(/\/$/, ""); }

async function verifyDecisionSpaceTies() {
  const create = async (path, body) => (await getJSON(`${controlURL}/control/api${path}`, {
    method: "POST", headers: { Authorization: `Bearer ${token}`, "Content-Type": "application/json" }, body: JSON.stringify(body),
  })).data;
  const team = async () => (await create("/teams", { name: "decision-ties-" + randomUUID() })).id;
  const member = async id => (await create(`/teams/${id}/credentials`, { name: randomUUID(), role: "member", scopes: ["read", "write"] })).api_key;
  const id = await team();
  const owner = await member(id), peer = await member(id), outsider = await member(await team());
  const query = "When does the Solstice archive open?";
  for (const target of ["team_shared", "private", "both"]) {
    const metadata_filter = { tie: randomUUID() };
    const ids = [];
    for (const space of ["private", "team_shared"]) {
      const text = target === "both" || target === space ? "opens in April" : "has a guest book";
      const result = await rememberWithRetry(userURL, owner, { target_space: space, idempotency_key: randomUUID(),
        evidence: [{ source_type: "manual", force_insert: true, metadata: metadata_filter,
          content: `The Solstice archive ${text} according to the ${space} register ${metadata_filter.tie}.` }] });
      ids.push(result.evidence[0].evidence_id);
    }
    for (const limit of [1, 2]) {
      const since = new Date().toISOString();
      const before = (await fixture()).exchanges.length;
      const read = async (key, extra = {}) => (await callTool(userURL, key, "recall_memory", { query, limit, metadata_filter, ...extra })).receipt;
      const result = await read(owner);
      const actual = result.results.map(hit => hit.evidence_id);
      assert.deepEqual(actual, ids.slice(0, limit));
      const scores = (await fixture()).exchanges.slice(before).filter(item => item.types.includes("score"));
      assert.equal(scores.length, 2);
      assert(scores.every(item => item.vendor === "openai" && item.names.length === 1));
      const logs = spawnSync("docker", ["compose", "-p", project, "-f", compose, "logs", "--no-color", "--since", since, "server"], { encoding: "utf8", maxBuffer: 16 * 1024 * 1024 });
      assert.equal(logs.status, 0);
      assert(!logs.stdout.includes(owner));
      const records = structuredLogRecords(logs.stdout);
      const selected = records.find(row => row.msg === "recall_selected" && row.recall_id === result.recall_id);
      assert(selected?.correlation_id);
      assert.deepEqual(selected.evidence_ids, actual);
      const rows = records.filter(row => row.correlation_id === selected.correlation_id);
      assert(rows.some(row => row.msg === "decision.reranking.selected" && row.recall_id === result.recall_id));
      const chunks = rows.filter(row => row.msg === "recall_ranked_candidates");
      const spaces = new Set(chunks.map(row => row.space_id));
      assert.equal(spaces.size, 2);
      assert.deepEqual([...spaces].flatMap(space => reconstructDiagnosticBody(chunks.filter(row => row.space_id === space)).selected).sort(), [...ids].sort());
      console.log(JSON.stringify({ target, limit, rank: actual.indexOf(ids[target === "team_shared" ? 1 : 0]) + 1, decisions: true, shortlist: scores.map(item => item.names.length) }));
      assert.deepEqual((await read(peer)).results.map(hit => hit.evidence_id), [ids[1]]);
      assert.deepEqual((await read(outsider)).results, []);
      assert.deepEqual((await read(owner, { known_evidence_ids: [ids[1]] })).results.map(hit => hit.evidence_id), [ids[0]]);
    }
  }
}

function verifyExchangeLogs(since, vendor, suffix, childID = "", malformed = false) {
  const args = childID ? ["logs", "--since", since, childID]
    : ["compose", "-p", project, "-f", compose, "logs", "--no-color", "--since", since, "server"];
  const logs = spawnSync("docker", args, { encoding: "utf8", maxBuffer: 32 * 1024 * 1024 });
  assert.equal(logs.status, 0, "decision console log collection must succeed");
  const output = `${logs.stdout}\n${logs.stderr}`;
  for (const secret of ["dense-mem-e2e-decision-key", "fixture-google-decision", "fixture-foundry-decision", apiKey, token]) {
    assert(!output.includes(secret), "credential reached console");
  }
  const records = structuredLogRecords(output).filter(row => row.provider === vendor && row.msg?.startsWith("decision."));
  const start = records.find(row => row.msg === "decision.task.started" && row.workload === "remember_assessment");
  assert(start?.operation_id && start.correlation_id && start.team_id && start.profile_id && start.settings_revision);
  const rows = records.filter(row => row.operation_id === start.operation_id && row.correlation_id === start.correlation_id &&
    row.team_id === start.team_id && row.profile_id === start.profile_id);
  const end = rows.findIndex(row => row.msg === "decision.task.completed");
  assert(end > 0);
  const task = rows.slice(0, end + 1);
  assert(task.some(row => row.msg === "decision.question.prepared" && row.level === "DEBUG"));
  const exchanges = task.filter(row => row.msg === "decision.exchange.completed");
  assert.equal(exchanges.length, malformed ? 2 : 1);
  for (const [index, exchange] of exchanges.entries()) {
    assert.equal(exchange.attempt, index + 1);
    assert.equal(exchange.status, 200);
    assert.equal(exchange.settings_revision, start.settings_revision);
    assert.equal(exchange.resolved_model_available, vendor !== "gemini");
    assert(exchange.diagnostics.http_ms >= 0 && exchange.diagnostics.queue_ms >= 0 && exchange.total_ms >= 0);
    const body = direction => reconstructDiagnosticBody(task.filter(row => row.msg === "decision.exchange.payload" &&
      row.batch === exchange.batch && row.attempt === exchange.attempt && row.direction === direction));
    const request = body("request");
    assert.equal(start.prompt_cache.mode, "provider_managed");
    assert.equal(request.prompt_cache_options, undefined);
    const state = vendor === "typesafe" || vendor === "microsoft" ? request.state : JSON.parse(request.input);
    assert.equal(state.evidence_0.submitted_content, `${prefix} ${suffix} uses PostgreSQL.`);
    assert.equal(request.model, start.configured_model);
    const response = body("response");
    assert.equal(Object.keys(response.answers).length, Object.keys(request.questions).length);
    if (vendor === "openai") {
      const details = response.usage.input_tokens_details;
      assert.equal(details.cache_write_tokens, 10);
      assert.equal(details.cache_write_tokens_details.ttl_30m_tokens, malformed ? 9 : 10);
    }
    if (vendor === "microsoft") {
      assert.equal(exchange.resolved_model, "Microsoft-Decision-1.1");
      assert.equal(exchange.usage.output_tokens, 3);
      assert.equal(exchange.auth_mode, "api_key");
    }
    if (vendor === "gemini") {
      assert.equal(response.answers.security_0_0.noul, 0.001);
      assert.equal(response.answers.security_0_0.confidence, 0.999);
      assert.equal(exchange.usage.output_tokens, 0);
    }
  }
  if (malformed) {
    assert(task.some(row => row.msg === "decision.validation.discrepancy" && row.error.includes("cache_write_tokens_details")));
    assert(task.some(row => row.msg === "decision.validation.regenerate" && row.level === "WARN"));
    assert.equal(task.at(-1).reason_code, "malformed_response");
    assert.equal(task.at(-1).level, "ERROR");
  } else {
    assert.equal(task.at(-1).action, "return_complete_answers");
    assert(rows.some(row => row.msg === "decision.policy.completed" && row.workload === "security_review" &&
      row.input_hash && row.policy_revision && row.action === "pass" && row.reason_code === "all_hazards_below_probability_gate"));
  }
}

// Keep disabled and configured Decisions on distinct instances of the exact
// production image. All requests, including synthetic Embeddings, stay local.
async function verifyHopChildren() {
  const settings = await control(controlURL);
  const preference = settings.items.find(item => item.key === "DECISION_RECALL_RERANKING_ENABLED");
  assert(preference, "the ordinary ranking preference must exist");
  await control(controlURL, [{key: preference.key, value: "false"}]);
  try {
    for (const [vendor,route] of [["disabled","generation"],["openai","decision"]]) {
      const childName = `${project.slice(0, 35)}-hop-${route}-${randomUUID().slice(0,8)}`;
      const { childID, imageVersion } = createDecisionInstance(childName,vendor,true);
      assert(/^[a-f0-9]{64}$/.test(childID), "isolated production child required");
      try {
        docker(["start",childID]);
        const base=`http://${childName}:8080`, admin=`http://${childName}:8090`;
        await until(async () => (await fetch(base+"/ready")).ok);
        const current=await control(admin);
        assert(current.effective.provider.configured===(route==="decision") && current.effective.effective.recall_reranking===false, "wrong controlled assessment route");
        await verifyHopProductionRoute({base,control:admin,ordinaryControl:controlURL,ordinaryBase:userURL,controlToken:token,fixtureURL,childID,route,imageVersion,
          verifyRerankedPolicyPair: route === "decision" ? verifyRerankedPolicyPair : null});
      } finally {
        const owned = JSON.parse(docker(["inspect",childID]))[0];
        assert(owned.Name==="/"+childName && owned.Config.Labels["com.docker.compose.project"]===project &&
          owned.Config.Labels["io.dense-mem.ci.scenario"]==="decision_providers", "refusing to remove an unowned child");
        docker(["rm","--force",childID]);
      }
    }
  } finally {
    await control(controlURL,[{key:preference.key,value:preference.source==="default"?"":String(settings.effective.preferences.recall_reranking)}]);
  }
}
