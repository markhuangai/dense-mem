"use strict";

const { createHash } = require("node:crypto");

function workflowEvents({ context, core, env = process.env, now = Date.now }) {
  const started = now();
  const secrets = [env.GITHUB_TOKEN, env.GH_TOKEN, env.CLOUDFLARE_API_TOKEN].filter(Boolean);
  const identity = { repository: `${context.repo.owner}/${context.repo.repo}`, workflow_sha: env.GITHUB_WORKFLOW_SHA,
    run_id: context.runId, attempt: Number(context.runAttempt), actor: context.actor,
    job: env.GITHUB_JOB, authorization_policy: context.eventName === "workflow_run" ? "successful_main_push" : "repository_permission_and_current_pr", retry: Number(context.runAttempt) > 1 };
  return (event, fields = {}) => {
    if (event && typeof event === 'object') {
      const { event: name, ...metadata } = event;
      event = name;
      fields = { ...metadata, ...fields };
    }
    if (typeof event !== 'string' || !event) throw new Error('workflow event name is required');
    fields = { ...fields };
    if (fields.run_id !== undefined && fields.run_id !== context.runId) {
      fields.related_run_id = fields.run_id;
      delete fields.run_id;
    }
    if (fields.attempt !== undefined && fields.attempt !== Number(context.runAttempt)) {
      fields.related_attempt = fields.attempt;
      delete fields.attempt;
    }
    let encoded = JSON.stringify({ ...identity, event, elapsed_ms: now() - started, ...fields });
    for (const secret of secrets) encoded = encoded.replaceAll(secret, "[REDACTED]");
    if (Buffer.byteLength(encoded) > 256 * 1024) {
      core.error(JSON.stringify({ ...identity, event: "diagnostic_capture_unavailable", reason: "event_size_limit", outcome: "failure" }));
      throw new Error("required workflow diagnostics exceed the bounded event size");
    }
    if (encoded.length <= 12000) {
      if (fields.outcome === "failure" && core.error) core.error(encoded); else core.info(encoded);
      return;
    }
    const digest = createHash("sha256").update(encoded).digest("hex");
    const count = Math.ceil(encoded.length / 12000);
    for (let index = 0; index < count; index++) core.info(JSON.stringify({ ...identity,
      event: "diagnostic_chunk", digest, index, count, payload: encoded.slice(index * 12000, (index + 1) * 12000) }));
  };
}

async function loggedGate({ context, core, env, name, fields = {}, operation }) {
  const log = workflowEvents({ context, core, env });
  log(name, { ...fields, outcome: "started" });
  try {
    const result = await operation(log);
    log(name, { ...fields, outcome: "success" });
    return result;
  } catch (error) {
    if (!error.workflowGateLogged) {
      log(name, { ...fields, outcome: "failure", reason: String(error.message).slice(0, 4096), error_type: error.name });
      error.workflowGateLogged = true;
    }
    throw error;
  }
}

module.exports = { workflowEvents, loggedGate };
