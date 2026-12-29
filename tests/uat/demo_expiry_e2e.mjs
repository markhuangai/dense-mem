// Invoked only by scripts/e2e-demo-expiry.sh, never against an existing deployment.
import { execFileSync, spawn } from "node:child_process";
import { randomUUID } from "node:crypto";
import { once } from "node:events";
import { createRequire } from "node:module";
import { setTimeout as delay } from "node:timers/promises";
import { readFileSync } from "node:fs";

const { chromium } = createRequire(new URL("../../web/package.json", import.meta.url))("playwright");
const [project, path] = process.argv.slice(2);
const expect = (value, message) => { if (!value) throw new Error(message); };
expect(/^demo-expiry-[0-9a-f-]{36}$/.test(project) && JSON.parse(readFileSync(path)).name === project,
  "expected a disposable demo project");
const args = ["compose", "--env-file", "/dev/null", "-p", project, "-f", path];
function compose(command, input) {
  try {
    return execFileSync("docker", [...args, ...command], {
      encoding: "utf8", input, stdio: ["pipe", "pipe", "pipe"], timeout: 150000, maxBuffer: 64 * 1024 * 1024,
    }).trim();
  } catch {
    // Avoid echoing request content, credentials, SQL, or provider bodies.
    throw new Error(`compose ${command[0]} failed`);
  }
}
const psql = ["exec", "-T", "postgres", "psql", "-XqAt", "-v", "ON_ERROR_STOP=1", "-U", "densemem", "-d", "densemem_demo"];
const sql = text => compose(psql, "SET app.tx_mode='system';\n" + text + "\n");
const check = (expression, message) => expect(sql(`SELECT ${expression}`) === "t", message);
const logs = () => compose(["logs", "--no-color", "demo", "sweeper"]);
const address = (name, port) => {
  const value = compose(["port", name, String(port)]);
  expect(/^127\.0\.0\.1:\d+$/.test(value), "loopback port required");
  return "http://" + value;
};
const base = address("demo", 8080);
const provider = address("provider", 8787);
const headers = { "Content-Type": "application/json", Accept: "application/json" };
// Compose can block this client longer than the fixture's keep-alive timeout.
// Close each control connection before starting the next worker.
async function providerJSON(pathname, body) {
  const response = await fetch(provider + pathname, {
    headers: { ...headers, Connection: "close" },
    ...(body ? { method: "POST", body: JSON.stringify(body) } : {}),
  });
  expect(response.ok, `provider fixture ${pathname} returned HTTP ${response.status}`);
  return response.json();
}
const health = () => providerJSON("/health");
const bearer = trial => ({ ...headers, Authorization: "Bearer " + trial.api_key });
async function until(condition, description, timeout = 60000) {
  const end = Date.now() + timeout;
  do {
    if (await condition()) return;
    await delay(250);
  } while (Date.now() < end);
  throw new Error(`timeout waiting for ${description}`);
}
function rpc(trial, name, input) {
  return fetch(base + "/mcp", {
    method: "POST", headers: bearer(trial), signal: AbortSignal.timeout(45000),
    body: JSON.stringify({ jsonrpc: "2.0", id: randomUUID(), method: name ? "tools/call" : "tools/list",
      params: name ? { name, arguments: input } : {} }),
  });
}
async function call(trial, name, input, failure = false) {
  const response = await rpc(trial, name, input);
  expect(response.ok, `${name} returned HTTP ${response.status}`);
  const { result, error } = await response.json();
  const value = result?.structuredContent ?? (result?.content?.[0]?.text && JSON.parse(result.content[0].text));
  expect(Boolean(error || result?.isError) === failure, `unexpected ${name} outcome (${value?.reason_code ?? error?.code ?? "result"})`);
  return value;
}
const note = (space, content) => ({
  target_space: space, idempotency_key: randomUUID(), evidence: [{ content, source_type: "manual" }],
});
const recall = async (trial, query) => (await call(trial, "recall_memory", { query, limit: 20 })).results.map(row => row.context).join("\n");
async function browserTrial() {
  const browser = await chromium.launch();
  try {
    const page = await browser.newPage();
    let issued = 0;
    page.on("request", request => { if (request.url().endsWith("/ui/api/demo/session")) issued++; });
    const start = Date.now();
    await page.goto(base);
    await page.waitForFunction(() => sessionStorage.getItem("denseMem.demoSession") !== null);
    const trial = await page.evaluate(() => JSON.parse(sessionStorage.getItem("denseMem.demoSession")));
    expect(trial.quotas.session_hours === 24 && Date.parse(trial.expires_at) >= start + 86400000 - 1000 &&
      Date.parse(trial.expires_at) <= Date.now() + 86400000 + 1000, "expected a 24-hour key");
    await page.reload();
    expect(issued === 1 && await page.locator("#apiKey").inputValue() === trial.api_key, "reload replaced the key");
    expect((await page.locator(".notice").innerText()).includes("disposable"), "disposable warning missing");
    return trial;
  } finally { await browser.close(); }
}
async function failedSignIns() {
  // Fail persistence once, then let the same IP reach enforcement. No fixture
  // DDL remains when the second worker checks the installed catalog.
  const ip = "192.0.2.75";
  sql(`INSERT INTO security_settings(id,enabled,failure_threshold) VALUES(true,true,1)
    ON CONFLICT(id) DO UPDATE SET enabled=true, failure_threshold=1;
    ALTER TABLE security_ip_bans ADD CONSTRAINT demo_ban_failure CHECK(ip<>'${ip}');`);
  const attempt = () => fetch(base + "/mcp?note=demoRequestQuery", {
    method:"POST", headers: {...headers, "X-Forwarded-For":ip, "X-Diagnostic":"demoRequestHeader",
      "X-Correlation-ID":"demoRequestCorrelation", Authorization:"Bearer invalid-demo-fixture"},
    body:JSON.stringify({jsonrpc:"2.0",id:"demoRequestBody",method:"tools/list",params:{}}),
  });
  expect((await attempt()).status === 401, "failed sign-in fault changed access");
  check(`NOT EXISTS(SELECT FROM security_ip_bans WHERE ip='${ip}')`, "ban fault did not run");
  sql("ALTER TABLE security_ip_bans DROP CONSTRAINT demo_ban_failure");
  expect((await attempt()).status === 401 && (await attempt()).status === 403, "ban was not enforced");
  check(`EXISTS(SELECT FROM security_ip_bans WHERE ip='${ip}' AND failure_count>=1 AND NOT metadata ? 'last_request')
    AND (SELECT count(*) FROM audit_log WHERE operation='AUTH_FAILURE' AND client_ip='${ip}' AND pg_input_is_valid(correlation_id,'uuid'))>=2`,
    "ban or safe audit receipt missing");
  const log = logs();
  for (const event of ["security.auth_failure.persistence_failed", "security.auto_ban"]) {
    expect(log.split("\n").some(line => line.includes(event) && line.includes("omitted_by_policy")), `missing ${event} omission`);
  }
}
function checkOmissions() {
  for (const table of ["security_ip_bans", "security_ip_failures", "audit_log", "operation_logs"]) {
    check(`NOT EXISTS(SELECT FROM ${table} r WHERE to_jsonb(r)::text LIKE '%demoRequest%')`, `request contents persisted in ${table}`);
  }
  expect(!logs().includes("demoRequest"), "request contents reached console");
}

function seedOlderTeams() {
  // Deliberately similar metadata never establishes disposal authority.
  for (const name of ["ordinary", "previous"]) {
    const id = randomUUID(), owner = randomUUID();
    sql(`BEGIN;
      INSERT INTO teams(id,name,metadata,config) VALUES ('${id}','${name}',
        '{"demo":true,"demo_expires_at":"2001-01-01T00:00:00Z"}','{"demo":true}');
      INSERT INTO actor_identities(id,kind,team_id) VALUES ('${owner}','api_client','${id}');
      INSERT INTO team_memberships(team_id,actor_identity_id,status,maximum_grants) VALUES ('${id}','${owner}','active',ARRAY['read','write']);
      INSERT INTO ownership_aliases(team_id,legacy_owner_id,canonical_identity_id) VALUES ('${id}','${owner}','${owner}');
      INSERT INTO knowledge_ingests(team_id,ingest_id,owner_profile_id,request_hash,source_summary,status,space_id)
         SELECT team_id,gen_random_uuid(),'${owner}','synthetic','${name} history','queued',id
           FROM memory_spaces WHERE team_id='${id}' AND kind='team_shared';
      ${name === "previous" ? `UPDATE teams SET status='deleted',deleted_at=now() WHERE id='${id}';
        UPDATE team_memberships SET status='revoked' WHERE team_id='${id}';
        UPDATE actor_identities SET active=false WHERE team_id='${id}';` : ""}
      COMMIT;`);
  }
}
async function shortTrial() {
  sql(`CREATE FUNCTION fixture_deadline() RETURNS trigger LANGUAGE plpgsql AS $$
    BEGIN
      IF TG_TABLE_NAME='demo_trials' THEN
        NEW.expires_at:=clock_timestamp()+interval '75 seconds';
        NEW.next_check_at:=NEW.expires_at;
      ELSE
        SELECT expires_at INTO NEW.expires_at FROM demo_trials WHERE team_id=NEW.team_id;
      END IF;
      RETURN NEW;
    END $$;
    CREATE TRIGGER fixture_deadline BEFORE INSERT ON demo_trials FOR EACH ROW EXECUTE FUNCTION fixture_deadline();
    CREATE TRIGGER fixture_deadline BEFORE INSERT ON credentials FOR EACH ROW EXECUTE FUNCTION fixture_deadline();`);
  const response = await fetch(base + "/ui/api/demo/session", {method:"POST"});
  expect(response.status === 201, "short trial issuance failed");
  const trial = await response.json();
  sql(`DROP TRIGGER fixture_deadline ON demo_trials; DROP TRIGGER fixture_deadline ON credentials;
    DROP FUNCTION fixture_deadline();`);
  return trial;
}
function trialID(trial) {
  expect(/^[a-f0-9-]{36}$/.test(trial.team_id), "missing team identifier");
  return `'${trial.team_id}'::uuid`;
}
async function signIn(trial) {
  const response = await fetch(base + "/ui/api/session", {
    method:"POST",headers:bearer(trial),body:JSON.stringify({remember:true}),
  });
  expect(response.ok, `portal sign-in failed (${response.status})`);
  const cookie = response.headers.getSetCookie().map(value => value.split(";")[0]).join("; ");
  expect(cookie && (await fetch(base + "/ui/api/session", {headers:{cookie}})).ok, "portal session unavailable");
  return cookie;
}

const b = await browserTrial();
const idB = trialID(b);
check(`EXISTS (SELECT FROM demo_trials d JOIN credentials c USING(team_id)
  WHERE d.team_id=${idB} AND c.expires_at=d.expires_at AND d.status='pending'
  AND d.expires_at BETWEEN now()+interval '23 hours 59 minutes' AND now()+interval '24 hours')`, "key deadline mismatch");
const survivingText = "Harbor team uses a blue binder for hardware orders.";
await call(b, "remember", note("team_shared", survivingText));
seedOlderTeams();
await failedSignIns();
console.log("demo expiry: browser, 24-hour issuance and protected sign-in failures checked");

const a = await shortTrial();
const id = trialID(a);
const cookie = await signIn(a);
check(`EXISTS(SELECT FROM demo_trials d JOIN credentials c USING(team_id) JOIN user_portal_sessions s ON s.key_id=c.id
  WHERE d.team_id=${id} AND d.expires_at=c.expires_at AND s.expires_at=d.expires_at)`, "portal exceeded the key lifetime");
const privateText = "Juniper trial uses a violet binder for stock orders.";
const sharedText = "Juniper trial stores order forms on the oak shelf.";
const failedText = "Juniper trial discarded a defective binder. [fixture-fault:embedding-count]";
const notes = [["private",privateText],["team_shared",sharedText]];
for (const [space, text] of notes) {
  const input = note(space, text);
  const result = await call(a, "remember", input);
  const replay = await call(a, "remember", input);
  expect(result.processing_state === "completed" && replay.submission_id === result.submission_id, "missing replay receipt");
  expect((await recall(a,text)).includes(text), `${space} recall failed`);
}
expect(!(await recall(b,"order forms and stock orders")).includes("Juniper trial"), "team B saw another trial");
const session = await call(a, "ingest_session", {idempotency_key:randomUUID(),framework:"generic",
  app_name:"demo-expiry",user_id:"fixture",session_id:randomUUID(),events:[{event_id:"one",text:"Ari uses Go."}]});
expect(session.processing_state === "completed", "session did not complete");
await call(a,"remember",note("private",failedText),true);
sql(`INSERT INTO historical_organization_assessments(team_id,shared_space_id,space_generation,operation_key,assessment_id,input_hash,batch_hash,body,created_at)
  SELECT team_id,id,generation,'fixture',gen_random_uuid(),'sha256:'||repeat('a',64),'sha256:'||repeat('b',64),'{"label":"Juniper trial topic"}',now()
  FROM memory_spaces WHERE team_id=${id} AND kind='team_shared';
  INSERT INTO private_memory_legal_holds(team_id,space_id,reason_code,actor_class)
    SELECT team_id,id,'demo_hold','control' FROM memory_spaces WHERE team_id=${id} AND kind='private';`);
function originalsPresent() {
  for (const [table, field] of [["remember_submitted_items","content"],["evidence_fragments","content"],
    ["evidence_occurrences","content"],["search_documents","document_text"]]) {
    check(`(SELECT count(DISTINCT space_id) FROM ${table} WHERE team_id=${id} AND ${field} LIKE '%Juniper trial%')=2`,
      `missing private or shared original in ${table}`);
  }
  check(`EXISTS(SELECT FROM session_events WHERE team_id=${id} AND body::text LIKE '%Ari uses Go%')
    AND EXISTS(SELECT FROM historical_organization_assessments WHERE team_id=${id} AND body::text LIKE '%Juniper trial%')
    AND EXISTS(SELECT FROM search_documents WHERE team_id=${id} AND embedding IS NOT NULL)
    AND EXISTS(SELECT FROM remember_attempts WHERE team_id=${id} AND public_result IS NOT NULL)
    AND (EXISTS(SELECT FROM remember_failure_artifacts WHERE team_id=${id} AND position(convert_to('defective binder','UTF8') in content_bytes)>0)
      OR EXISTS(SELECT FROM remember_attempt_diagnostics WHERE team_id=${id} AND position(convert_to('defective binder','UTF8') in request_bytes)>0)
      OR EXISTS(SELECT FROM remember_invocation_diagnostics WHERE team_id=${id} AND position(convert_to('defective binder','UTF8') in request_bytes)>0))`,
    "session, Topic, vector, replay or diagnostic bytes missing");
}
originalsPresent();
const remaining = Number(sql(`SELECT extract(epoch FROM expires_at-clock_timestamp())*1000 FROM demo_trials WHERE team_id=${id}`));
expect(remaining > 18000, "insufficient time for the in-flight check");
await delay(remaining - 16000);
await providerJSON("/admission-fixture", { mode: "hold" });
const pending = rpc(a,"remember",note("private","Juniper trial late form. [fixture-fault:admission-hold]"))
  .then(async response => !response.ok || (await response.json()).result?.isError === true)
  .catch(error => error.name === "TypeError");
await until(async () => (await health()).held_admission_requests > 0, "blocked provider", 9000);
function startSweep() {
  compose(["up","-d","--no-deps","--wait","--wait-timeout","90","sweeper"]);
}
function stopSweep() { compose(["stop","-t","30","sweeper"]); }
function state() { return sql(`SELECT status FROM demo_trials WHERE team_id=${id}`); }
startSweep();
expect((await health()).held_admission_requests > 0, "second demo worker missed the blocked provider");
await until(() => sql(`SELECT expires_at<=clock_timestamp() FROM demo_trials WHERE team_id=${id}`) === "t", "credential deadline");
await until(async () => (await health()).held_admission_requests === 0, "expired request cancellation", 5000);
expect((await health()).admission_timing.events.some(e => e.event === "released" && e.reason === "client_closed"),
  "provider request was not cancelled by expiry");
await providerJSON("/admission-fixture", { mode: "normal" });
expect(await pending, "late write succeeded");
expect((await rpc(a)).status === 401 && (await fetch(base + "/ui/api/session", {headers:{cookie}})).status === 401,
  "expired key or cookie retained access");
check(`EXISTS(SELECT FROM teams WHERE id=${id} AND deleted_at IS NULL)
  AND NOT EXISTS(SELECT FROM evidence_fragments WHERE team_id=${id} AND content LIKE '%late form%')`, "access check missed the pre-sweep interval");
stopSweep();
startSweep();
await until(() => state() === "held", "post-revocation hold");
check(`EXISTS(SELECT FROM teams WHERE id=${id} AND status='deleted')
  AND NOT EXISTS(SELECT FROM team_memberships WHERE team_id=${id} AND status='active')
  AND NOT EXISTS(SELECT FROM credentials WHERE team_id=${id} AND status='active')
  AND EXISTS(SELECT FROM audit_log WHERE team_id=${id} AND operation='DELETE')`, "revocation incomplete");
originalsPresent();
stopSweep();
console.log("demo expiry: isolation, cancellation, expiry before sweep and held revocation checked");

// Force an A-only lock timeout after revocation. This leaves the installed
// catalog unchanged and releases every lock even if an assertion fails.
sql(`UPDATE private_memory_legal_holds SET released_at=now() WHERE team_id=${id};
  UPDATE demo_trials SET next_check_at=now() WHERE team_id=${id};`);
const lock = spawn("docker",[...args,...psql],{stdio:["pipe","pipe","ignore"]});
const closed = once(lock,"close");
try {
  lock.stdin.write(`BEGIN; SET LOCAL app.tx_mode='system'; SET LOCAL idle_in_transaction_session_timeout='100s';
    SELECT 'locked' FROM knowledge_ingests WHERE team_id=${id} LIMIT 1 FOR UPDATE;\n`);
  const [line] = await once(lock.stdout,"data",{signal:AbortSignal.timeout(10000)});
  expect(line.toString().includes("locked"),"trial fault lock missing");
  startSweep();
  await until(() => state() === "failed","recoverable purge failure");
  originalsPresent();
  expect(logs().split("\n").some(line => line.includes("demo_trial_cleanup") && line.includes(a.team_id)
    && line.includes("erase") && line.includes("timeout") && line.includes("retry") && line.includes("duration_ms")),
    "missing cleanup timeout diagnosis");
  expect((await recall(b,survivingText)).includes(survivingText),"unrelated trial failed during retry");
} finally {
  lock.stdin.end("ROLLBACK;\n");
  const [code] = await closed;
  expect(code === 0,"fault lock cleanup failed");
}
stopSweep();
sql(`UPDATE demo_trials SET next_check_at=now() WHERE team_id=${id}`);
startSweep();
await until(() => state() === "completed","recovery after restart");
stopSweep();
startSweep();
expect((await rpc(a)).status === 401 && (await recall(b,survivingText)).includes(survivingText),
  "access or isolation changed on repeated startup");
stopSweep();
compose(["stop","-t","30","demo"]); // join writers and drain both operation-log queues
for (const table of ["credentials","knowledge_ingests","remember_submitted_items","remember_item_partitions",
  "evidence_sources","evidence_source_revisions","evidence_fragments","evidence_occurrences","search_documents",
  "remember_attempts","remember_attempt_diagnostics","remember_invocation_diagnostics","remember_failure_artifacts",
  "session_submissions","session_events","session_submission_receipts","session_submission_diagnostics",
  "session_extraction_checkpoints","recall_feedback_events","topic_maintenance_markers","topics",
  "historical_organization_assessments","operation_logs"]) {
  check(`NOT EXISTS(SELECT FROM ${table} WHERE team_id=${id})`, `residual rows in ${table}`);
}
check(`(SELECT count(*) FROM audit_log WHERE team_id=${id} AND operation='ERASE')=1
  AND NOT EXISTS(SELECT FROM audit_log WHERE team_id=${id} AND (after_payload IS NOT NULL OR before_payload IS NOT NULL))
  AND EXISTS(SELECT FROM private_memory_erased_operations WHERE team_id=${id})
  AND EXISTS(SELECT FROM demo_trials WHERE team_id=${idB} AND status='pending')
  AND (SELECT count(*) FROM knowledge_ingests k JOIN teams t ON k.team_id=t.id WHERE
   (t.name='ordinary' AND t.status='active' OR t.name='previous' AND t.status='deleted')
    AND k.source_summary=t.name||' history')=2`, "receipts or older teams changed");
check(`NOT EXISTS(SELECT FROM operation_logs r WHERE to_jsonb(r)::text LIKE '%Juniper trial%')`,
  "unattributed operation-log copy survived");
checkOmissions();
console.log("demo expiry: timeout, retry, restart, repeat, audit and flushed database content checked");
