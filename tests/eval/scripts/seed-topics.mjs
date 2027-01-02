import { isDeepStrictEqual } from "node:util";
import { createHash } from "node:crypto";
import { preparationLabel } from "./seed-headings.mjs";

export const topicLabel = "io.dense-mem.eval.topics";
const hash = value => createHash("sha256").update(value).digest("hex");
const digest = /^[0-9a-f]{64}$/;
const identity = (seed, headings) => ({
  dataset: seed.dataset, registry: seed.registry_sha256, canonical: seed.canonical_sha256,
  mapping: seed.mapping_sha256, search: seed.search_sha256, heading: headings.digest,
  source: seed.source_revision, release: seed.base_release,
});
const exact = (value, keys) => value && isDeepStrictEqual(Object.keys(value).sort(), keys.split(" ").sort());
const validWorker = worker => exact(worker, "revision image model") && /^[a-f0-9]{40}$/.test(worker.revision) &&
  /^ghcr\.io\/markhuangai\/dense-mem-preview(?::test-[1-9]\d*)?@sha256:[0-9a-f]{64}$/.test(worker.image) &&
  worker.model === "dense-mem-testing";

// A continuation is a separately owned private build. Keep the old checkpoint
// and its capture file frozen. The active capture grows on every successful drain.
export function topicContinuation({ transition, previous, current, priorCapture, capture, build, dataset }) {
  const fail = () => { throw new Error("Private Topic continuation does not match the frozen checkpoint"); };
  if (build.private_local_build !== true || build.publication_authorized !== false || hash(transition) !== build.transition_sha256) fail();
  const t = JSON.parse(transition);
  const before = JSON.parse(previous);
  const from = t.prior_worker, to = t.current_worker;
  const worker = ({ revision, image, model }) => ({ revision, image, model });
  const sourceRun = t.source_build + "-" + dataset, targetRun = build.build_id + "-" + dataset;
  if (t.version !== 1 || t.publication_authorized !== false || dataset !== "hotpotqa" || t.dataset !== dataset ||
      !/^local-[a-f0-9]{32}$/.test(t.source_build) || !/^local-[a-f0-9]{32}$/.test(build.build_id) ||
      t.destination_build !== build.build_id || sourceRun === targetRun ||
      !from || !to || !validWorker(worker(from)) || !validWorker(worker(to)) ||
      from.revision === to.revision || from.image.split("@")[1] === to.image.split("@")[1] ||
      to.revision !== build.source_revision || to.image !== build.image ||
      before.version !== 3 || before.operation !== "prepare-topics" || before.run_id !== sourceRun ||
      before.volume !== "densemem-eval-" + sourceRun + "-postgres" || before.image !== from.image ||
      before.source_revision !== from.revision || before.model !== from.model || before.policy !== "remember.heading.v1" ||
      !before.scope || before.skip_ai_security_review !== false || !digest.test(before.registry_sha256) ||
      before.registry_sha256 !== build.registry_sha256 || before.bootstrap_image !== build.heading_parents[dataset].image ||
      before.topic_workers !== build.workers || before.base_release !== build.parent_release ||
      !isDeepStrictEqual(current, { ...before, run_id: targetRun, volume: "densemem-eval-" + targetRun + "-postgres",
        source_revision: to.revision, image: to.image }) ||
      hash(previous) !== t.previous_checkpoint_sha256 || hash(priorCapture) !== t.capture_sha256) fail();
  const batches = Object.entries(JSON.parse(priorCapture));
  if (!batches.length || batches.length !== t.prior_batches ||
      batches.some(([id, value]) => !digest.test(value) || capture[id] !== value)) fail();
  return { worker: worker(to), parent: before.bootstrap_image, history: { previous: worker(from),
    batches: batches.length, capture_sha256: t.capture_sha256, transition_sha256: build.transition_sha256 } };
}

export function topicLabels(seed, parent, manifest, proof, continuation) {
  const heading = parent.heading;
  const receipt = { version: continuation ? 2 : 1, schema: "v3", parent: parent.image, heading_sha256: hash(heading),
    identity: identity(seed, manifest.expected_headings), proof,
    worker: { revision: manifest.source_revision, image: manifest.image, model: manifest.model } };
  if (continuation) receipt.private_history = continuation.history;
  const labels = { [preparationLabel]: heading, [topicLabel]: JSON.stringify(receipt) };
  topicPreparation(labels, seed, manifest.expected_headings, true, parent.notice, continuation);
  return labels;
}

export function topicPreparation(labels, seed, headings, required, notice, continuation) {
  const raw = labels?.[topicLabel];
  if (raw === undefined && !required && !continuation) return undefined;
  const invalid = () => new Error("Missing or inconsistent prepared Topic seed");
  if (!headings || typeof raw !== "string" || Buffer.byteLength(raw) > 4096 || typeof labels[preparationLabel] !== "string") throw invalid();
  const receipt = JSON.parse(raw);
  const { worker, proof } = receipt ?? {};
  // Only the local builder supplies an independently verified continuation.
  // Ordinary reads, refresh and the queued publisher require a single worker.
  const keys = "version schema parent heading_sha256 identity proof worker";
  if (!exact(receipt, continuation ? keys + " private_history" : keys) ||
      receipt.version !== (continuation ? 2 : 1) || receipt.schema !== "v3" || !(seed.schema_version >= 20261226010001) ||
      (continuation && (!isDeepStrictEqual(receipt.private_history, continuation.history) ||
        !isDeepStrictEqual(worker, continuation.worker) || receipt.parent !== continuation.parent)) ||
      receipt.heading_sha256 !== hash(labels[preparationLabel]) || !isDeepStrictEqual(receipt.identity, identity(seed, headings)) ||
      !/^ghcr\.io\/markhuangai\/dense-mem-eval-postgres@sha256:[0-9a-f]{64}$/.test(receipt.parent) ||
      !validWorker(worker) || !exact(proof, "version eligible assigned uncategorized digest policy_sha256 notice_sha256") ||
      !digest.test(notice) || proof.notice_sha256 !== notice || proof.version !== 1 || !digest.test(proof.digest) || !digest.test(proof.policy_sha256) ||
      ![proof.eligible, proof.assigned, proof.uncategorized].every(n => Number.isSafeInteger(n) && n >= 0) ||
      !proof.eligible || proof.assigned + proof.uncategorized !== proof.eligible ||
      proof.uncategorized > Math.floor(proof.eligible / 50)) throw invalid();
  return proof;
}

// The scheduler runs immediately at boot. Inspect the stopped, job-owned
// database before connecting the service. Only private checkpoints may be
// returned to a paused state. Never silently repair a published seed.
export function reserveTopicStartup(docker, container, resume) {
  docker(["exec", "-i", "--user", "postgres", container, "psql", "-XAtq", "-v", "ON_ERROR_STOP=1",
    "-U", "densemem", "-d", "densemem"], { input: `BEGIN;
SET LOCAL app.tx_mode='system';
DO $$ DECLARE state_table regclass; setting text; paused_now boolean;
BEGIN
 state_table := to_regclass('public.topic_maintenance_state');
 setting := 'TOPIC_MAINTENANCE_ENABLED';
 IF state_table IS NULL THEN
   state_table := to_regclass('public.ontology_maintenance_state');
   setting := 'ONTOLOGY_MAINTENANCE_ENABLED';
 END IF;
 IF state_table IS NULL THEN RAISE EXCEPTION 'Missing maintenance admission'; END IF;
 ${resume ? `EXECUTE format('UPDATE %s SET paused=true WHERE singleton',state_table);
 UPDATE app_config SET value='false' WHERE key=setting;` : ""}
 EXECUTE format('SELECT paused FROM %s WHERE singleton', state_table) INTO STRICT paused_now;
 IF paused_now IS DISTINCT FROM true OR (SELECT value FROM app_config WHERE key=setting) IS DISTINCT FROM 'false'
 THEN RAISE EXCEPTION 'Seed must be disabled and paused before startup'; END IF;
END $$;
COMMIT;` });
}
