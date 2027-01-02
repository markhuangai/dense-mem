import assert from "node:assert/strict";
import { execFileSync, spawnSync } from "node:child_process";
import { randomBytes, randomUUID } from "node:crypto";
import fs from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";
import test from "node:test";
import { setTimeout as delay } from "node:timers/promises";
import { buildBootableSeed, dumpSeed, excludedSeedData, extractSeed, hashFile, postgresImage, sealSeed, verifySeedFiles } from "../../../.github/scripts/evaluation-seeds.mjs";
import { guardSeedVerification, reserveHeadingStartup } from "./heading-admission.mjs";
import { migrationHistory, refreshLabels, verifyHistory, verifyImport } from "./refresh-seeds.mjs";
import { preparationLabel, preparationLabels, verifiedPreparation } from "./seed-headings.mjs";
import { docker, saveRuntimeJSON, verifyMaintenancePaused } from "./workflow.mjs";

test("provider-free prepared seed boots, migrates once and rejects independent heading corruption", { timeout: 850_000 }, async t => {
  const root = fs.mkdtempSync(path.join(tmpdir(), "seed-roundtrip-"));
  const run = randomUUID(), secret = () => randomBytes(32).toString("base64url");
  const password = secret(), canary = secret(), envFile = path.join(root, "pg.env");
  const resources = [], images = [];
  t.after(() => {
    for (const id of resources) {
      const labels = JSON.parse(docker(["container", "inspect", id]))[0].Config.Labels;
      assert.equal(labels["io.dense-mem.eval.run"], run);
      docker(["rm", "--force", "--volumes", id]);
    }
    for (const id of images) docker(["image", "rm", id]);
    fs.rmSync(root, { recursive: true });
  });
  fs.writeFileSync(envFile, "POSTGRES_USER=densemem\nPOSTGRES_DB=densemem\nPOSTGRES_PASSWORD=" + password + "\n", { mode: 0o600 });
  const probe = path.join(root, "measure");
  execFileSync("go", ["build", "-tags=integration", "-o", probe, "./tests/eval/scripts/testdata/heading-measure.go"]);
  async function boot(image) {
    const id = docker(["run", "--detach", "--label", "io.dense-mem.eval.run=" + run, "--publish", "127.0.0.1::5432",
      "--env-file", envFile, image, "postgres", "-c", "max_connections=100"]);
    resources.push(id);
    const deadline = Date.now() + 60_000;
    while (spawnSync("docker", ["exec", id, "pg_isready", "-h", "127.0.0.1", "-U", "densemem"], { stdio: "ignore" }).status !== 0) {
      assert.ok(Date.now() < deadline, "fresh seed failed to boot");
      await delay(200);
    }
    return id;
  }
  const sql = (id, input) => docker(["exec", "-i", "--user", "postgres", id, "psql", "-XAtq", "-v", "ON_ERROR_STOP=1", "-U", "densemem", "-d", "densemem"], { input });
  const measure = (id, runtime, proof) => JSON.parse(execFileSync(probe, [], {
    input: JSON.stringify(proof), stdio: ["pipe","pipe","pipe"], encoding: "utf8",
    env: { TEST_PORT: docker(["port", id, "5432/tcp"]).split(":")[1], TEST_PASSWORD: password, TEST_RUNTIME: runtime ?? "" },
  }));
  const pg = await boot(postgresImage);
  sql(pg, fs.readFileSync(new URL("testdata/heading-seed.sql", import.meta.url), "utf8"));
  sql(pg, `CREATE TABLE equivalence_maintenance_state(singleton boolean, paused boolean);
    INSERT INTO equivalence_maintenance_state VALUES(true,false);
    CREATE TABLE app_config(key text PRIMARY KEY,value text);
    INSERT INTO app_config VALUES ('EQUIVALENCE_MAINTENANCE_ENABLED','true');`);
  assert.throws(() => verifyMaintenancePaused(docker, pg));
  assert.equal(sql(pg, "SELECT paused FROM equivalence_maintenance_state"), "f");
  sql(pg, "UPDATE equivalence_maintenance_state SET paused=true; UPDATE app_config SET value='false'");
  verifyMaintenancePaused(docker, pg);
  assert.equal(sql(pg, "SELECT paused FROM equivalence_maintenance_state"), "t");
  // Keep the admission state through both bootable image exports.
  // Keep the original boot fixture intact. Exercise the production query
  // with a maintenance receipt inserted after a higher ordinary version.
  const entry = 20261226010001;
  const integrity = 20261228010000;
  const histories = [];
  for (const earlier of [[], [20261223120001]]) {
    const versions = [0, ...earlier, entry, integrity, integrity + 1];
    sql(pg, "TRUNCATE goose_db_version RESTART IDENTITY; INSERT INTO goose_db_version(version_id,is_applied) VALUES " +
      versions.map(version => "(" + version + ",true)").join(","));
    const before = migrationHistory(pg);
    assert.equal(before.version, integrity + 1);
    assert.equal(before.entries, versions.length);
    sql(pg, "INSERT INTO goose_db_version(version_id,is_applied) VALUES (20261226010000,true)");
    const retired = migrationHistory(pg);
    assert.equal(retired.version, integrity + 1);
    assert.equal(retired.entries, before.entries + 1);
    assert.notEqual(retired.steps, before.steps);
    assert.throws(() => verifyHistory(before, retired), /history changed/);
    verifyHistory(retired, migrationHistory(pg));
    // A changed earlier row must block resume even if the latest version matches.
    sql(pg, "UPDATE goose_db_version SET is_applied=false WHERE id=1");
    assert.throws(() => verifyHistory(retired, migrationHistory(pg)), /history changed/);
    assert.equal(sql(pg, "SELECT paused FROM equivalence_maintenance_state"), "t");
    histories.push(retired);
  }
  assert.notEqual(histories[0].steps, histories[1].steps);
  sql(pg, "TRUNCATE goose_db_version RESTART IDENTITY; INSERT INTO goose_db_version(version_id,is_applied) VALUES (1,true)");
  for (const table of excludedSeedData) sql(pg, "CREATE TABLE " + table + " (payload text); INSERT INTO " + table + " VALUES ('" + canary + "')");
  const proof = measure(pg);
  const worker = { revision: "a".repeat(40), image: "ghcr.io/markhuangai/dense-mem-preview@sha256:" + "b".repeat(64), model: "fixture" };
  const source = fs.mkdtempSync(path.join(root, "original-"));
  fs.writeFileSync(path.join(source, "mapping.json"), "{}\n");
  fs.writeFileSync(path.join(source, "NOTICE.md"), "Synthetic PostgreSQL seed\n");
  const seed = { dataset: "popqa", corpus_rows: 1, base_release: "v2.9.8", source_revision: worker.revision, postgres_image: postgresImage,
    scope: { team_id: run, credential_id: run, space_id: run, owner_id: run, generation: 1 }, embedding_model: "text-embedding-3-small", embedding_dimensions: 1536,
    registry_sha256: "d".repeat(64), canonical_sha256: "e".repeat(64), mapping_sha256: await hashFile(path.join(source, "mapping.json")), search_sha256: "f".repeat(64) };
  const initialLabels = preparationLabels(seed, proof, worker);
  async function exportImage(id, directory, labels, secrets) {
    const history = migrationHistory(id);
    saveRuntimeJSON(path.join(directory, "seed.json"), { ...seed, version: 1, schema_version: history.version });
    dumpSeed(docker, id, directory, { peer: true });
    await sealSeed(directory);
    const image = await buildBootableSeed(docker, id, directory, [canary, password, ...secrets], labels);
    images.push(image);
    return { image, history };
  }
  let current = await exportImage(pg, source, initialLabels, []);
  let metadata;
  for (let pass = 0; pass < 2; ++pass) {
    const dir = fs.mkdtempSync(path.join(root, "verified-"));
    extractSeed(docker, current.image, dir, "verify-" + run, run, { bootable: true, allowLocal: true });
    const actual = await verifySeedFiles(dir, seed.dataset, seed.registry_sha256, 1, { bootable: true });
    if (metadata) verifyImport(metadata, actual);
    metadata = actual;
    const labels = JSON.parse(docker(["image", "inspect", current.image]))[0].Config.Labels;
    assert.equal(labels[preparationLabel], initialLabels[preparationLabel]);
    assert.deepEqual(verifiedPreparation(labels, actual, proof.policy).proof, proof);
    const id = await boot(current.image);
    verifyMaintenancePaused(docker, id);
    verifyHistory(current.history, migrationHistory(id));
    assert.equal(sql(id, "SELECT NOT EXISTS(SELECT FROM pg_roles WHERE rolname='eval_runtime') AND to_regnamespace('eval_guard') IS NULL AND NOT EXISTS(SELECT FROM pg_event_trigger WHERE evtname='eval_heading_install')"), "t");
    for (const table of excludedSeedData) assert.equal(sql(id, "SELECT count(*) FROM " + table), "0");
    const runtime = secret();
    await reserveHeadingStartup(docker, id, runtime);
    if (!pass) sql(id, "ALTER TABLE memory_spaces ADD COLUMN marker integer; INSERT INTO goose_db_version(version_id,is_applied) VALUES (2,true)");
    else verifyHistory(current.history, migrationHistory(id));
    assert.throws(() => sql(id, "UPDATE heading_maintenance SET assessments=assessments+1"));
    assert.deepEqual(measure(id, runtime, proof), proof);
    assert.equal(sql(id, "SELECT assessments FROM heading_maintenance"), "1");
    if (!pass) {
      guardSeedVerification(docker, id, true);
      const batch = { parents: { popqa: { image: current.image } } };
      current = await exportImage(id, dir, refreshLabels(batch, seed.dataset, migrationHistory(id), labels[preparationLabel]), [runtime]);
      continue;
    }
    const contract = sql(id, "SELECT embedding_contract_id FROM search_index_generations");
    assert.ok(!JSON.stringify(proof).includes(contract));
    for (const [mutate, restore, reason] of [
      ["UPDATE recall_heading_vectors SET embedding='[9,2,3]'", "UPDATE recall_heading_vectors SET embedding='[1,2,3]'", /differ from pinned/],
      ["UPDATE search_index_generations SET embedding_contract_id=gen_random_uuid()", "UPDATE search_index_generations SET embedding_contract_id='" + contract + "'", /missing heading link/],
      ["DELETE FROM recall_heading_vectors", "", /no frozen heading coverage/],
    ]) {
      const rotated = secret();
      await reserveHeadingStartup(docker, id, rotated, undefined, true);
      sql(id, mutate);
      assert.throws(() => measure(id, rotated, proof), error => reason.test(String(error.stderr)));
      if (restore) sql(id, restore);
    }
  }
});
