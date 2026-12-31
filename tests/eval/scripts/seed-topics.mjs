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

export function topicLabels(seed, parent, manifest, proof) {
  const heading = parent.heading;
  const receipt = { version: 1, schema: "v3", parent: parent.image, heading_sha256: hash(heading),
    identity: identity(seed, manifest.expected_headings), proof,
    worker: { revision: manifest.source_revision, image: manifest.image, model: manifest.model } };
  const labels = { [preparationLabel]: heading, [topicLabel]: JSON.stringify(receipt) };
  topicPreparation(labels, seed, manifest.expected_headings, true, parent.notice);
  return labels;
}

export function topicPreparation(labels, seed, headings, required, notice) {
  const raw = labels?.[topicLabel];
  if (raw === undefined && !required) return undefined;
  const invalid = () => new Error("Missing or inconsistent prepared Topic seed");
  if (!headings || typeof raw !== "string" || Buffer.byteLength(raw) > 4096 || typeof labels[preparationLabel] !== "string") throw invalid();
  const receipt = JSON.parse(raw);
  const { worker, proof } = receipt ?? {};
  if (!exact(receipt, "version schema parent heading_sha256 identity proof worker") ||
      receipt.version !== 1 || receipt.schema !== "v3" || !(seed.schema_version >= 20261226010001) ||
      receipt.heading_sha256 !== hash(labels[preparationLabel]) || !isDeepStrictEqual(receipt.identity, identity(seed, headings)) ||
      !/^ghcr\.io\/markhuangai\/dense-mem-eval-postgres@sha256:[0-9a-f]{64}$/.test(receipt.parent) ||
      !exact(worker, "revision image model") || !/^[a-f0-9]{40}$/.test(worker.revision) ||
      !/^ghcr\.io\/markhuangai\/dense-mem-preview(?::test-[1-9]\d*)?@sha256:[0-9a-f]{64}$/.test(worker.image) ||
      worker.model !== "dense-mem-testing" || !exact(proof, "version eligible assigned uncategorized digest policy_sha256 notice_sha256") ||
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
