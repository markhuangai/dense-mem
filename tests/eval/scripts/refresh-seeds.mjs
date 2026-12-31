import { topicLabel } from "./seed-topics.mjs";
import { preparationLabel } from "./seed-headings.mjs";
import { guardSeedVerification } from "./heading-admission.mjs";
import fs from "node:fs";
import path from "node:path";
import { isDeepStrictEqual } from "node:util";
import { buildBootableSeed, dumpSeed, hashFile, sealSeed } from "../../../.github/scripts/evaluation-seeds.mjs";
import { ownedResource, requireRunner, sha256 } from "../../../.github/scripts/evaluation-policy.mjs";
import { cleanup, diagnostics, docker, location, runBinary, saveRuntimeJSON, seedSecrets, setup } from "./workflow.mjs";

const read = file => JSON.parse(fs.readFileSync(file, "utf8"));

export function migrationHistory(postgres, topicParent) {
  const result = docker(["exec", "--user", "postgres", postgres, "psql", "-XAt", "-v", "ON_ERROR_STOP=1", "-U", "densemem", "-d", "densemem", "-c",
    `SELECT json_build_object('rows', json_agg(g ORDER BY id), 'version',
       (SELECT max(version_id) FROM (SELECT DISTINCT ON (version_id) version_id,is_applied FROM goose_db_version ORDER BY version_id,id DESC) latest WHERE is_applied))
     FROM goose_db_version g`]);
  const journal = JSON.parse(result);
  const history = summarizeHistory(journal);
  if (topicParent !== undefined) {
    const entries = topicParent?.entries;
    if (history.version < 20261226010001 || !Number.isSafeInteger(entries) || entries < 1 ||
        entries > history.entries || sha256(JSON.stringify(journal.rows.slice(0, entries))) !== topicParent.hash) {
      throw new Error("Topic migration changed parent history");
    }
  }
  return history;
}

export function summarizeHistory({ rows, version }) {
  if (!Number.isSafeInteger(version) || version <= 0 || !rows?.length) throw new Error("Missing applied migration history");
  const steps = rows.map(({ version_id, is_applied }) => [version_id, is_applied]);
  return { version, entries: rows.length, steps: sha256(JSON.stringify(steps)), hash: sha256(JSON.stringify(rows)) };
}

export function verifyHistory(expected, observed) {
  if (!isDeepStrictEqual(expected, observed)) throw new Error("Migration history changed on the fresh boot " + JSON.stringify({ expected, observed }));
}

export function refreshLabels(batch, dataset, history, preparation, topics) {
  return {
    ...(topics === undefined ? {} : { [topicLabel]: topics }),
    ...(preparation === undefined ? {} : { [preparationLabel]: preparation }),
    "io.dense-mem.eval.refresh": JSON.stringify(batch),
    "io.dense-mem.eval.dataset": dataset,
    "io.dense-mem.eval.parent": batch.parents[dataset].image,
    "io.dense-mem.eval.history": JSON.stringify(history),
  };
}

export function verifyImport(original, refreshed) {
  const provenance = ({ schema_version, dump_bytes, dump_sha256, ...rest }) => rest;
  if (!isDeepStrictEqual(provenance(original), provenance(refreshed))) throw new Error("Refreshed seed differs from original import");
}

async function boot(env, image, apiKey, log, verify) {
  const job = { ...env, EVAL_REFRESH_IMAGE: image };
  const paths = location(job);
  fs.mkdirSync(paths.directory, { recursive: true, mode: 0o700 });
  const seedDirectory = fs.mkdtempSync(path.join(paths.directory, "verified-seed-"));
  let before;
  const started = Date.now();
  try {
    const runtime = await setup(job, { operation: "verify-seed", seedImage: image, apiKey, seedDirectory,
      beforeStartup(postgres) { before = migrationHistory(postgres); } });
    await runBinary("verify-seed", runtime, job);
    const { state, manifest } = runtime;
    const server = state.environment.EVAL_SERVER_CONTAINER;
    const actual = JSON.parse(docker(["container", "inspect", server]))[0];
    ownedResource({ Labels: actual.Config.Labels }, paths.runID);
    docker(["container", "stop", "--timeout=60", actual.Id], { timeout: 120_000 });
    const postgres = "densemem-eval-" + paths.runID + "-postgres";
    guardSeedVerification(docker, postgres, true);
    const after = migrationHistory(postgres);
    log("seed_verified", { image, before, after, timings_ms: { ...manifest.timings_ms, total: Date.now() - started } });
    const { [preparationLabel]: preparation, [topicLabel]: topics } = JSON.parse(docker(["image", "inspect", image]))[0].Config.Labels;
    return await verify({ postgres, state, before, after, preparation, topics, metadata: read(path.join(seedDirectory, "seed.json")),
      notice: await hashFile(path.join(seedDirectory, "NOTICE.md")), seedDirectory });
  } catch (error) {
    if (fs.existsSync(paths.stateFile)) {
      saveRuntimeJSON(path.join(paths.directory, "seed-failure.log"), { message: error.message, diagnostic: error.diagnostic });
      await diagnostics(job);
    }
    throw error;
  } finally {
    await cleanup(job);
    fs.rmSync(seedDirectory, { recursive: true });
    log("seed_cleanup", { image, outcome: "success" });
  }
}

export async function refreshSeed(env, batch, existing, log, apiKey) {
  requireRunner(env);
  const dataset = env.EVAL_DATASET;
  const parent = batch.parents[dataset].image;
  const source = await boot(env, parent, apiKey, log, async ({ postgres, state, before, after, metadata, notice, seedDirectory, preparation, topics }) => {
    if (before.version !== metadata.schema_version) throw new Error("Parent schema differs from its metadata");
    if (existing) return { image: existing, after, before, metadata, notice, preparation, topics };
    const labels = refreshLabels(batch, dataset, after, preparation, topics);
    saveRuntimeJSON(path.join(seedDirectory, "seed.json"), { ...metadata, version: 1, schema_version: after.version });
    dumpSeed(docker, postgres, seedDirectory, { peer: true });
    await sealSeed(seedDirectory);
    const image = await buildBootableSeed(docker, postgres, seedDirectory, seedSecrets(state), labels);
    return { image, after, before, metadata, notice, preparation, topics };
  });
  return boot(env, source.image, apiKey, log, ({ before, after, metadata, notice, preparation, topics }) => {
    if (topics !== source.topics || preparation !== source.preparation) throw new Error("Refreshed heading preparation differs from its parent");
    // Replaying the original parent on recovery produces new Goose timestamps.
    if (existing) verifyHistory({ ...source.after, hash: before.hash }, before);
    else verifyHistory(source.after, before);
    verifyHistory(before, after);
    verifyImport(source.metadata, metadata);
    if (source.notice !== notice || metadata.schema_version !== after.version) throw new Error("Refreshed notice or schema differs");
    const inspected = JSON.parse(docker(["image", "inspect", source.image]))[0];
    for (const [key, value] of Object.entries(refreshLabels(batch, dataset, before, preparation, topics))) {
      if (inspected.Config.Labels[key] !== value) throw new Error("Refreshed image lineage differs at " + key);
    }
    return { dataset, batch, image: inspected.Id, existing, original: source.before, history: after, preparation, topics };
  });
}

export async function saveCandidate(env, batch, existing, log) {
  const receipt = await refreshSeed(env, batch, existing, log);
  const directory = path.join(env.RUNNER_TEMP, "candidate");
  fs.mkdirSync(directory, { mode: 0o700 });
  if (!existing) {
    const archive = path.join(directory, "image.tar");
    docker(["save", "--output", archive, receipt.image], { timeout: 20 * 60_000 });
    receipt.checksum = await hashFile(archive);
  }
  saveRuntimeJSON(path.join(directory, "receipt.json"), { ...receipt, run: env.GITHUB_RUN_ID, attempt: env.GITHUB_RUN_ATTEMPT });
}
