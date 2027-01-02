import assert from "node:assert/strict";
import { createHash } from "node:crypto";
import { execFileSync } from "node:child_process";
import { createServer } from "node:net";
import { createServer as createHTTPServer } from "node:http";
import { mkdir, mkdtemp, readFile, rm, writeFile } from "node:fs/promises";
import { join } from "node:path";
import { tmpdir } from "node:os";
import { test } from "node:test";
import { fileURLToPath } from "node:url";
import { GitHubApi, cleanupImages } from "../../.github/scripts/pr-image-cleanup.cjs";
import { RegistryClient } from "../../.github/scripts/oci-registry-client.cjs";
import { cleanupDevelopmentImages } from "../../.github/scripts/development-e2e-cleanup.cjs";

function runDocker(args, timeout = 60_000) {
  return execFileSync("docker", args, { encoding: "utf8", timeout }).trim();
}

async function freePort() {
  const server = createServer();
  await new Promise((resolve, reject) => {
    server.once("error", reject);
    server.listen(0, "127.0.0.1", resolve);
  });
  const port = server.address().port;
  await new Promise((resolve) => server.close(resolve));
  return port;
}

function digest(body) {
  return `sha256:${createHash("sha256").update(body).digest("hex")}`;
}

async function request(url, options = {}) {
  const response = await fetch(url, options);
  if (!response.ok) {
    throw new Error(`${options.method || "GET"} ${url} returned ${response.status}: ${(await response.text()).slice(0, 200)}`);
  }
  return response;
}

async function pushBlob(base, repository, body) {
  const blob = Buffer.from(body);
  const blobDigest = digest(blob);
  const start = await request(`${base}/v2/${repository}/blobs/uploads/`, { method: "POST" });
  const location = new URL(start.headers.get("location"), base);
  location.searchParams.set("digest", blobDigest);
  await request(location, {
    method: "PUT",
    headers: { "Content-Type": "application/octet-stream", "Content-Length": String(blob.length) },
    body: blob,
  });
  return { digest: blobDigest, size: blob.length };
}

async function pushManifest(base, repository, reference, manifest) {
  const body = Buffer.from(JSON.stringify(manifest));
  await request(`${base}/v2/${repository}/manifests/${reference}`, {
    method: "PUT",
    headers: { "Content-Type": manifest.mediaType, "Content-Length": String(body.length) },
    body,
  });
}

async function readManifest(base, repository, reference) {
  const response = await request(`${base}/v2/${repository}/manifests/${reference}`, {
    headers: {
      Accept: "application/vnd.oci.image.index.v1+json, application/vnd.oci.image.manifest.v1+json",
    },
  });
  return response.json();
}

test("real OCI registry keeps a prerelease tag when its shared test alias is replaced", { timeout: 120000 }, async () => {
  runDocker(["info"]);
  const port = await freePort();
  const container = runDocker(["run", "--rm", "-d", "-p", `127.0.0.1:${port}:5000`, "registry:2"]);
  const temporary = await mkdtemp(join(tmpdir(), "dense-mem-pr-cleanup-"));
  const previousConfig = process.env.REGCTL_CONFIG;
  try {
    const base = `http://127.0.0.1:${port}`;
    let ready = false;
    for (let attempt = 0; attempt < 120; attempt += 1) {
      try {
        await request(`${base}/v2/`);
        ready = true;
        break;
      } catch {
        await new Promise((resolve) => setTimeout(resolve, 250));
      }
    }
    assert.equal(ready, true, "registry did not become ready");

    const repository = "cleanup-test";
    const labels = {
      "io.dense-mem.preview.pr": "42",
      "io.dense-mem.preview.head": "a".repeat(40),
      "io.dense-mem.preview.main": "b".repeat(40),
      "io.dense-mem.preview.run-id": "123",
      "io.dense-mem.preview.run-attempt": "1",
      "org.opencontainers.image.version": "test-42",
    };
    const config = Buffer.from(JSON.stringify({ architecture: "amd64", os: "linux", config: { Labels: labels }, rootfs: { type: "layers", diff_ids: [] } }));
    const layer = await pushBlob(base, repository, "");
    const originalConfig = await pushBlob(base, repository, config);
    const original = {
      schemaVersion: 2,
      mediaType: "application/vnd.oci.image.manifest.v1+json",
      config: { mediaType: "application/vnd.oci.image.config.v1+json", digest: originalConfig.digest, size: originalConfig.size },
      layers: [{ mediaType: "application/vnd.oci.image.layer.v1.tar", digest: layer.digest, size: layer.size }],
    };
    await pushManifest(base, repository, "test-42", original);
    await pushManifest(base, repository, "v2.6.4-rc.9", original);
    const retainedBefore = await readManifest(base, repository, "v2.6.4-rc.9");

    const binary = join(temporary, "regctl");
    const configPath = join(temporary, "regctl.json");
    const installer = fileURLToPath(new URL("../../.github/scripts/install-regctl.sh", import.meta.url));
    execFileSync("bash", [installer, binary, configPath], { env: { ...process.env, GITHUB_ENV: "" }, timeout: 30000, stdio: "pipe" });
    process.env.REGCTL_CONFIG = configPath;
    const host = `127.0.0.1:${port}`;
    execFileSync(binary, ["registry", "set", host, "--tls", "disabled"], { stdio: "pipe" });
    const image = `${host}/${repository}`;
    const registry = new RegistryClient({ image, binary });
    const originalDigest = await registry.head(`${image}:test-42`);
    const detachedDigest = await registry.detachTag(originalDigest, "test-42", "42-fixture");

    const retainedAfter = await readManifest(base, repository, "v2.6.4-rc.9");
    const testAfter = await readManifest(base, repository, "test-42");
    assert.equal(await registry.head(`${image}:v2.6.4-rc.9`), originalDigest);
    assert.equal(await registry.head(`${image}:test-42`), detachedDigest);
    assert.notEqual(detachedDigest, originalDigest);
    assert.deepEqual(retainedAfter, retainedBefore);
    assert.notDeepEqual(testAfter.config.digest, original.config.digest);
    assert.equal(testAfter.layers[0].digest, original.layers[0].digest);
  } finally {
    if (previousConfig === undefined) delete process.env.REGCTL_CONFIG;
    else process.env.REGCTL_CONFIG = previousConfig;
    try {
      runDocker(["rm", "-f", container]);
    } finally {
      if (temporary) await rm(temporary, { recursive: true, force: true });
    }
  }
});

test("development cleanup verifies real image ownership and preserves active or changed versions", { timeout: 180000 }, async (t) => {
  const temporary = await mkdtemp(join(tmpdir(), "dense-mem-development-cleanup-"));
  const port = await freePort();
  const container = runDocker(["run", "--rm", "-d", "-e", "REGISTRY_STORAGE_DELETE_ENABLED=true", "-p", `127.0.0.1:${port}:5000`, "registry:2"]);
  const base = `http://127.0.0.1:${port}`;
  const repository = "markhuangai/dense-mem";
  const imageRepository = `${repository}-e2e`;
  const image = `127.0.0.1:${port}/${imageRepository}`;
  const binary = join(temporary, "regctl");
  const previousConfig = process.env.REGCTL_CONFIG;
  const revision = "a".repeat(40);
  let versions = [];
  let runs = new Map();
  let deletions = [];
  let loseDeleteResponse = false;
  let beforeRefresh = null;
  let beforeInventory = null;
  let inventoryReads = 0;
  let deleteFailure = null;
  let runReads = 0;
  let restartRun = false;
  let nextVersion = 1;
  const missingAttempts = new Set();
  const runFailures = new Map();
  const runRequests = [];
  const workflowRun = (id, attempt = 1, status = "completed") => ({
    id, run_attempt: attempt, status, event: "workflow_dispatch", head_branch: "main",
    head_sha: "b".repeat(40), repository: { full_name: repository }, path: ".github/workflows/development-e2e.yml",
  });
  const apiServer = createHTTPServer(async (incoming, response) => {
    try {
      const url = new URL(incoming.url, "http://fixture");
      let status = 200;
      let body;
      if (url.pathname.includes("/actions/runs/")) {
        const match = /\/runs\/(\d+)(?:\/attempts\/(\d+))?$/.exec(url.pathname);
        const run = runs.get(Number(match[1]));
        runReads += 1;
        runRequests.push(url.pathname);
        status = runFailures.get(Number(match[1])) || (!run || missingAttempts.has(`${match[1]}/${match[2]}`) ? 404 : 200);
        if (status !== 200) body = { message: "fixture failure" };
        else {
          body = { ...run, ...(match[2] ? { run_attempt: Number(match[2]) } : {}) };
          if (restartRun && runReads >= 2) body.status = "in_progress";
        }
      } else {
        assert.match(url.pathname, /^\/orgs\/markhuangai\/packages\/container\/dense-mem-e2e\/versions/);
        const id = Number(url.pathname.split("/").at(-1));
        const found = versions.find((version) => version.id === id);
        if (incoming.method === "DELETE") {
          deletions.push(id);
          if (!found) { status = 404; body = {}; }
          else if (deleteFailure !== null) { status = deleteFailure; body = { message: "fixture deletion failure" }; }
          else if (versions.length === 1) {
            status = 400;
            body = { message: "You cannot delete the last version of a package. You must delete the package instead." };
          }
          else {
            await request(`${base}/v2/${imageRepository}/manifests/${found.name}`, { method: "DELETE" });
            versions = versions.filter((version) => version.id !== id);
            if (loseDeleteResponse) { loseDeleteResponse = false; return incoming.socket.destroy(); }
            status = 204;
          }
        } else if (Number.isNaN(id)) {
          inventoryReads += 1;
          if (beforeInventory && inventoryReads > 1) {
            const change = beforeInventory; beforeInventory = null; await change();
          }
          body = versions;
        }
        else if (!found) { status = 404; body = {}; }
        else {
          if (beforeRefresh) { const change = beforeRefresh; beforeRefresh = null; await change(found); }
          body = found;
        }
      }
      response.writeHead(status, { "Content-Type": "application/json" });
      response.end(status === 204 ? undefined : JSON.stringify(body));
    } catch (error) {
      response.writeHead(500, { "Content-Type": "application/json" });
      response.end(JSON.stringify({ message: error.message }));
    }
  });
  const addImage = async (id, attempt = 1, extraTags = [], extraLabels = {}) => {
    const tag = `run-${id}-${attempt}`;
    const labels = {
      "org.opencontainers.image.variant": "production", "org.opencontainers.image.source": `https://github.com/${repository}`,
      "org.opencontainers.image.revision": revision, "org.opencontainers.image.version": tag,
      "io.dense-mem.e2e.repository": repository, "io.dense-mem.e2e.run-id": String(id), "io.dense-mem.e2e.run-attempt": String(attempt),
      ...extraLabels,
    };
    const config = await pushBlob(base, imageRepository, JSON.stringify({ architecture: "amd64", os: "linux", config: { Labels: labels }, rootfs: { type: "layers", diff_ids: [] } }));
    const layer = await pushBlob(base, imageRepository, "");
    const manifest = { schemaVersion: 2, mediaType: "application/vnd.oci.image.manifest.v1+json",
      config: { mediaType: "application/vnd.oci.image.config.v1+json", digest: config.digest, size: config.size },
      layers: [{ mediaType: "application/vnd.oci.image.layer.v1.tar", digest: layer.digest, size: layer.size }] };
    const manifestDigest = digest(JSON.stringify(manifest));
    for (const value of [tag, ...extraTags]) await pushManifest(base, imageRepository, value, manifest);
    const version = { id: nextVersion++, name: manifestDigest, metadata: { container: { tags: [tag, ...extraTags] } } };
    versions.push(version);
    runs.set(id, workflowRun(id, attempt));
    return { version, manifest };
  };
  try {
    const installer = fileURLToPath(new URL("../../.github/scripts/install-regctl.sh", import.meta.url));
    const config = join(temporary, "regctl.json");
    execFileSync("bash", [installer, binary, config], { env: { ...process.env, GITHUB_ENV: "" }, timeout: 30000, stdio: "pipe" });
    process.env.REGCTL_CONFIG = config;
    execFileSync(binary, ["registry", "set", `127.0.0.1:${port}`, "--tls", "disabled"], { stdio: "pipe" });
    let ready = false;
    for (let attempt = 0; attempt < 120; attempt += 1) {
      try { await request(`${base}/v2/`); ready = true; break; }
      catch { await new Promise((resolve) => setTimeout(resolve, 250)); }
    }
    assert.equal(ready, true);
    await new Promise((resolve) => apiServer.listen(0, "127.0.0.1", resolve));
    const api = new GitHubApi({ apiUrl: `http://127.0.0.1:${apiServer.address().port}`, token: "fixture", repository });
    const cleanup = (run = null, dryRun = false) => cleanupDevelopmentImages({ api, repository, run, dryRun, registry: new RegistryClient({ image, binary }) });

    await t.test("completed image is removed while active and foreign-labelled images remain", async () => {
      const completed = await addImage(42);
      const active = await addImage(43);
      const retained = await addImage(44, 1, ["keep"]);
      const foreign = await addImage(45, 1, [], { "io.dense-mem.e2e.repository": "other/repository" });
      runs.set(43, workflowRun(43, 1, "in_progress"));
      const result = await cleanup();
      assert.deepEqual(result.deleted.map(({ version_id }) => version_id), [completed.version.id]);
      assert.equal(result.retained.length, 3);
      assert.equal(result.diagnostics.ociRegistry.manifestGets, 3);
      assert.equal(result.diagnostics.ociRegistry.blobGets, 3);
      await assert.rejects(readManifest(base, imageRepository, completed.version.name), /404/);
      for (const value of [active, retained, foreign]) await readManifest(base, imageRepository, value.version.name);
      assert.deepEqual(deletions, [completed.version.id]);
    });

    await t.test("lost DELETE response retries the same version and accepts its disappearance", async () => {
      versions = []; deletions = [];
      const owned = await addImage(46);
      await addImage(146);
      loseDeleteResponse = true;
      const result = await cleanup(workflowRun(46));
      assert.deepEqual(result.already_deleted, [owned.version.id]);
      assert.deepEqual(deletions, [owned.version.id, owned.version.id]);
      await assert.rejects(readManifest(base, imageRepository, owned.version.name), /404/);
      assert.deepEqual((await cleanup(workflowRun(46))).deleted, []);
    });

    await t.test("a retained tag added during revalidation prevents deletion", async () => {
      versions = []; deletions = [];
      const owned = await addImage(47);
      beforeRefresh = async (version) => {
        await pushManifest(base, imageRepository, "retained", owned.manifest);
        version.metadata.container.tags.push("retained");
      };
      assert.match((await cleanup()).retained[0].reason, /changed before deletion/);
      assert.deepEqual(deletions, []);
      await readManifest(base, imageRepository, "retained");
    });

    await t.test("a newly active run prevents deletion immediately before mutation", async () => {
      versions = []; deletions = []; runReads = 0;
      const owned = await addImage(48);
      restartRun = true;
      const result = await cleanup();
      assert.match(result.retained[0].reason, /still active/);
      assert.deepEqual(deletions, []);
      await readManifest(base, imageRepository, owned.version.name);
      restartRun = false;
    });

    await t.test("completed reruns clean older owned attempts through the recovery sweep", async () => {
      versions = []; deletions = [];
      const older = await addImage(49, 1);
      const newer = await addImage(49, 2);
      const result = await cleanup();
      assert.deepEqual(result.deleted.map(({ version_id }) => version_id), [older.version.id]);
      assert.deepEqual(result.retained, [{ version_id: newer.version.id, digest: newer.version.name,
        run_id: 49, run_attempt: 2, reason: "final package version retained" }]);
      await assert.rejects(readManifest(base, imageRepository, older.version.name), /404/);
      await readManifest(base, imageRepository, newer.version.name);
    });

    await t.test("a verified final version is retained on repeated completion and sweep cleanup", async () => {
      versions = []; deletions = [];
      const owned = await addImage(72);
      for (const event of [workflowRun(72), null, workflowRun(72)]) {
        const result = await cleanup(event);
        assert.deepEqual(result.deleted, []);
        assert.deepEqual(result.retained, [{ version_id: owned.version.id, digest: owned.version.name,
          run_id: 72, run_attempt: 1, reason: "final package version retained" }]);
      }
      assert.deepEqual(deletions, []);
      await readManifest(base, imageRepository, owned.version.name);
    });

    await t.test("a recovery sweep deletes multiple versions down to one verified completed image", async () => {
      versions = []; deletions = [];
      const first = await addImage(73);
      const second = await addImage(74);
      const last = await addImage(75);
      const result = await cleanup();
      assert.deepEqual(result.deleted.map(({ version_id }) => version_id), [first.version.id, second.version.id]);
      assert.deepEqual(result.retained, [{ version_id: last.version.id, digest: last.version.name,
        run_id: 75, run_attempt: 1, reason: "final package version retained" }]);
      assert.deepEqual(deletions, [first.version.id, second.version.id]);
      for (const value of [first, second]) await assert.rejects(readManifest(base, imageRepository, value.version.name), /404/);
      await readManifest(base, imageRepository, last.version.name);
      assert.deepEqual((await cleanup()).deleted, []);
    });

    await t.test("inventory is refreshed before deleting a version that has become the last image", async () => {
      versions = []; deletions = []; inventoryReads = 0;
      const owned = await addImage(76);
      const other = await addImage(77);
      beforeInventory = async () => {
        await request(`${base}/v2/${imageRepository}/manifests/${other.version.name}`, { method: "DELETE" });
        versions = versions.filter(({ id }) => id !== other.version.id);
      };
      const result = await cleanup(workflowRun(76));
      assert.equal(result.retained[0].version_id, owned.version.id);
      assert.equal(result.retained[0].reason, "final package version retained");
      assert.deepEqual(deletions, []);
      await readManifest(base, imageRepository, owned.version.name);
    });

    await t.test("changed ownership in the final inventory prevents deletion", async () => {
      versions = []; deletions = []; inventoryReads = 0;
      const owned = await addImage(78);
      await addImage(79);
      beforeInventory = async () => {
        await pushManifest(base, imageRepository, "keep-final-inventory", owned.manifest);
        owned.version.metadata.container.tags.push("keep-final-inventory");
      };
      const result = await cleanup(workflowRun(78));
      assert.match(result.retained[0].reason, /identity changed/);
      assert.deepEqual(deletions, []);
      await readManifest(base, imageRepository, "keep-final-inventory");
    });

    for (const status of [400, 403, 503]) {
      await t.test(`unrelated deletion HTTP ${status} remains a required failure`, async () => {
        versions = []; deletions = [];
        const owned = await addImage(80);
        const other = await addImage(81);
        deleteFailure = status;
        try {
          await assert.rejects(cleanup(workflowRun(80)), (error) => error.status === status && error.attempts === (status === 503 ? 3 : 1));
          assert.equal(deletions.length, status === 503 ? 3 : 1);
          assert.ok(deletions.every((id) => id === owned.version.id));
          for (const value of [owned, other]) await readManifest(base, imageRepository, value.version.name);
        } finally {
          deleteFailure = null;
        }
      });
    }

    for (const lookup of ["run", "attempt"]) {
      for (const stage of ["initial verification", "pre-delete revalidation"]) {
        await t.test(`missing ${lookup} during ${stage} retains its image and permits later cleanup`, async () => {
          versions = []; deletions = []; runRequests.length = 0;
          missingAttempts.clear();
          const stale = await addImage(60);
          const completed = await addImage(61);
          if (lookup === "attempt") runs.set(60, workflowRun(60, 2));
          const removeRecord = () => {
            if (lookup === "run") runs.delete(60);
            else missingAttempts.add("60/1");
          };
          if (stage === "initial verification") removeRecord();
          else beforeRefresh = removeRecord;
          const result = await cleanup();
          assert.deepEqual(result.retained, [{ version_id: stale.version.id, reason: "development run or attempt was not found" }]);
          assert.deepEqual(result.deleted.map(({ version_id }) => version_id), [completed.version.id]);
          assert.deepEqual(result.already_deleted, []);
          assert.deepEqual(deletions, [completed.version.id]);
          await readManifest(base, imageRepository, stale.version.name);
          await assert.rejects(readManifest(base, imageRepository, completed.version.name), /404/);
          assert.equal(runRequests.filter((path) => path.endsWith("/runs/60")).length,
            stage === "initial verification" ? 1 : 2);
          if (lookup === "attempt") assert.equal(runRequests.filter((path) => path.endsWith("/runs/60/attempts/1")).length,
            stage === "initial verification" ? 1 : 2);
        });
      }
    }

    for (const status of [401, 403, 503]) {
      await t.test(`run lookup HTTP ${status} remains a required failure`, async () => {
        versions = []; deletions = []; runRequests.length = 0;
        missingAttempts.clear();
        const blocked = await addImage(62);
        const completed = await addImage(63);
        runFailures.set(62, status);
        try {
          await assert.rejects(cleanup(), (error) => error.status === status && error.attempts === (status === 503 ? 3 : 1));
          assert.deepEqual(deletions, []);
          assert.equal(runRequests.length, status === 503 ? 3 : 1);
          for (const value of [blocked, completed]) await readManifest(base, imageRepository, value.version.name);
        } finally {
          runFailures.clear();
        }
      });
    }

    await t.test("untrusted run validation remains a required failure", async () => {
      versions = []; deletions = [];
      const untrusted = await addImage(64);
      const completed = await addImage(65);
      runs.set(64, { ...workflowRun(64), head_branch: "feature" });
      await assert.rejects(cleanup(), /trusted main/);
      assert.deepEqual(deletions, []);
      for (const value of [untrusted, completed]) await readManifest(base, imageRepository, value.version.name);
    });

    await t.test("registry inspection failure remains a required failure", async () => {
      versions = []; deletions = [];
      const missing = await addImage(66);
      const completed = await addImage(67);
      await request(`${base}/v2/${imageRepository}/manifests/${missing.version.name}`, { method: "DELETE" });
      await assert.rejects(cleanup());
      assert.deepEqual(deletions, []);
      await readManifest(base, imageRepository, completed.version.name);
    });

    await t.test("completion filtering skips unrelated missing runs and retains a missing event owner", async () => {
      versions = []; deletions = []; runRequests.length = 0;
      const stale = await addImage(68);
      const completed = await addImage(69);
      runs.delete(68);
      const result = await cleanup(workflowRun(69));
      assert.deepEqual(result.deleted.map(({ version_id }) => version_id), [completed.version.id]);
      assert.deepEqual(result.retained, []);
      assert.equal(runRequests.some((path) => path.includes("/runs/68")), false);
      assert.deepEqual((await cleanup(workflowRun(68))).retained,
        [{ version_id: stale.version.id, reason: "development run or attempt was not found" }]);
      assert.deepEqual(deletions, [completed.version.id]);
      await readManifest(base, imageRepository, stale.version.name);
    });

    await t.test("cancelled completions clean only their own event image", async () => {
      versions = []; deletions = [];
      const cancelled = await addImage(50);
      const other = await addImage(51);
      const event = { ...workflowRun(50), conclusion: "cancelled" };
      const result = await cleanup(event);
      assert.deepEqual(result.deleted.map(({ version_id }) => version_id), [cancelled.version.id]);
      await readManifest(base, imageRepository, other.version.name);
      await assert.rejects(cleanup({ ...event, head_branch: "feature" }), /trusted main/);
      await assert.rejects(cleanup({ ...event, path: ".github/workflows/untrusted.yml" }), /trusted main/);
    });

    await t.test("dry run retains a completed owned image", async () => {
      versions = []; deletions = [];
      const owned = await addImage(52);
      assert.equal((await cleanup(null, true)).retained[0].reason, "final package version retained");
      assert.deepEqual(deletions, []);
      await readManifest(base, imageRepository, owned.version.name);
    });

    await t.test("dry run retains missing-run and completed images without deletion", async () => {
      versions = []; deletions = [];
      const stale = await addImage(70);
      const completed = await addImage(71);
      runs.delete(70);
      const result = await cleanup(null, true);
      assert.deepEqual(result.deleted, []);
      assert.deepEqual(result.retained.map(({ version_id, reason }) => ({ version_id, reason })), [
        { version_id: stale.version.id, reason: "development run or attempt was not found" },
        { version_id: completed.version.id, reason: "dry run" },
      ]);
      assert.deepEqual(deletions, []);
      for (const value of [stale, completed]) await readManifest(base, imageRepository, value.version.name);
    });
  } finally {
    apiServer.closeAllConnections();
    await new Promise((resolve) => apiServer.close(resolve));
    if (previousConfig === undefined) delete process.env.REGCTL_CONFIG;
    else process.env.REGCTL_CONFIG = previousConfig;
    runDocker(["rm", "-f", container]);
    await rm(temporary, { recursive: true });
  }
});

test("real OCI registry preview cleanup topologically deletes multi-arch previews and retains one untagged leaf", { timeout: 120000 }, async () => {
  runDocker(["info"]);
  const port = await freePort();
  const container = runDocker(["run", "--rm", "-d", "-e", "REGISTRY_STORAGE_DELETE_ENABLED=true", "-p", `127.0.0.1:${port}:5000`, "registry:2"]);
  const base = `http://127.0.0.1:${port}`;
  const repository = "markhuangai/dense-mem";
  const previewRepo = `${repository}-preview`;
  const packageName = "dense-mem-preview";
  let versions = [];
  let nextVersionId = 1;
  const deletions = [];
  const pulls = new Map();

  const apiServer = createHTTPServer(async (incoming, response) => {
    try {
      const url = new URL(incoming.url, "http://fixture");
      let status = 200;
      let body;
      if (url.pathname.startsWith(`/repos/${repository}/pulls/`)) {
        const prNumber = Number(url.pathname.split("/").at(-1));
        body = pulls.get(prNumber);
        if (!body) { status = 404; body = { message: "not found" }; }
      } else if (url.pathname.includes("/actions/workflows/")) {
        body = { total_count: 0, workflow_runs: [] };
      } else if (url.pathname.startsWith(`/orgs/markhuangai/packages/container/${packageName}/versions`)) {
        const id = Number(url.pathname.split("/").at(-1));
        const found = versions.find((v) => v.id === id);
        if (incoming.method === "DELETE") {
          deletions.push(id);
          if (!found) { status = 404; body = {}; }
          else if (versions.length === 1) {
            status = 400;
            body = { message: "You cannot delete the last version of a package. You must delete the package instead." };
          } else {
            await request(`${base}/v2/${previewRepo}/manifests/${found.name}`, { method: "DELETE" });
            versions = versions.filter((v) => v.id !== id);
            status = 204;
          }
        } else {
          // Return children before parent index to verify topological sorting end-to-end.
          body = [...versions].reverse();
        }
      } else {
        status = 404;
        body = { message: `unexpected path ${url.pathname}` };
      }
      response.writeHead(status, { "Content-Type": "application/json" });
      response.end(status === 204 ? undefined : JSON.stringify(body));
    } catch (error) {
      response.writeHead(500, { "Content-Type": "application/json" });
      response.end(JSON.stringify({ message: error.message }));
    }
  });

  const pushMultiArchPreview = async (prNumber) => {
    const tag = `test-${prNumber}`;
    const labels = {
      "io.dense-mem.preview.pr": String(prNumber),
      "io.dense-mem.preview.head": "a".repeat(40),
      "io.dense-mem.preview.main": "b".repeat(40),
      "io.dense-mem.preview.run-id": "123",
      "io.dense-mem.preview.run-attempt": "1",
      "org.opencontainers.image.version": tag,
      "org.opencontainers.image.revision": "a".repeat(40),
      "org.opencontainers.image.variant": "production",
    };
    const descriptors = [];
    const childVersions = [];
    for (const arch of ["amd64", "arm64"]) {
      const layer = await pushBlob(base, previewRepo, `layer-${prNumber}-${arch}`);
      const config = await pushBlob(base, previewRepo, JSON.stringify({
        architecture: arch,
        os: "linux",
        config: { Labels: labels },
        rootfs: { type: "layers", diff_ids: [layer.digest] },
      }));
      const manifest = {
        schemaVersion: 2,
        mediaType: "application/vnd.oci.image.manifest.v1+json",
        config: { mediaType: "application/vnd.oci.image.config.v1+json", digest: config.digest, size: config.size },
        layers: [{ mediaType: "application/vnd.oci.image.layer.v1.tar", digest: layer.digest, size: layer.size }],
      };
      const manifestBytes = Buffer.from(JSON.stringify(manifest));
      const manifestDigest = digest(manifestBytes);
      await pushManifest(base, previewRepo, manifestDigest, manifest);
      descriptors.push({
        mediaType: manifest.mediaType,
        digest: manifestDigest,
        size: manifestBytes.length,
        platform: { os: "linux", architecture: arch },
      });
      childVersions.push({ id: nextVersionId++, name: manifestDigest, metadata: { container: { tags: [] } } });
    }
    const index = {
      schemaVersion: 2,
      mediaType: "application/vnd.oci.image.index.v1+json",
      manifests: descriptors,
    };
    const indexDigest = digest(JSON.stringify(index));
    await pushManifest(base, previewRepo, tag, index);
    const indexVersion = { id: nextVersionId++, name: indexDigest, metadata: { container: { tags: [tag] } } };
    versions.push(indexVersion, ...childVersions);
    return { indexVersion, childVersions, tag };
  };

  try {
    let ready = false;
    for (let attempt = 0; attempt < 120; attempt += 1) {
      try { await request(`${base}/v2/`); ready = true; break; }
      catch { await new Promise((resolve) => setTimeout(resolve, 250)); }
    }
    assert.equal(ready, true, "registry did not become ready");
    await new Promise((resolve) => apiServer.listen(0, "127.0.0.1", resolve));

    const pr42 = await pushMultiArchPreview(42);
    pulls.set(42, { number: 42, state: "closed", merged_at: null });
    const api = new GitHubApi({ apiUrl: `http://127.0.0.1:${apiServer.address().port}`, token: "fixture", repository });
    const registry = new RegistryClient({ image: `127.0.0.1:${port}/${previewRepo}` });
    const indexBefore = await readManifest(base, previewRepo, pr42.indexVersion.name);
    assert.equal(indexBefore.manifests.length, 2, "index manifest must be readable before cleanup");

    const [first] = await cleanupImages({
      api, registry, packageName, environment: { GITHUB_EVENT_NAME: "schedule" },
    });
    assert.equal(first.status, "partially_cleaned");
    assert.equal(first.reason, "final package version retained");
    assert.equal(versions.length, 1);
    assert.equal(deletions[0], pr42.indexVersion.id, "tagged parent index must be deleted first");
    assert.equal(versions[0].id, first.retainedFinalVersion.versionId);
    assert.deepEqual(versions[0].metadata.container.tags, [], "retained final version must be an untagged leaf");
    await assert.rejects(readManifest(base, previewRepo, pr42.indexVersion.name), /404/);
    await readManifest(base, previewRepo, versions[0].name);

    // Next sweep is idempotent with zero DELETE requests and zero HTTP 400 errors.
    const deletionsBeforeSecond = deletions.length;
    const [second] = await cleanupImages({
      api, registry, packageName, environment: { GITHUB_EVENT_NAME: "schedule" },
    });
    assert.equal(second.status, "retained");
    assert.equal(second.reason, "final package version retained");
    assert.equal(deletions.length, deletionsBeforeSecond);

    // Once PR 43 publishes, PR 42's retained leaf is cleaned while PR 43 stays intact.
    const pr43 = await pushMultiArchPreview(43);
    pulls.set(43, { number: 43, state: "open", merged_at: null });
    const [cleaned42, kept43] = await cleanupImages({
      api, registry, packageName, environment: { GITHUB_EVENT_NAME: "schedule" },
    });
    assert.equal(cleaned42.pr, 42);
    assert.equal(cleaned42.status, "cleaned");
    assert.equal(kept43.pr, 43);
    assert.equal(kept43.status, "retained");
    assert.equal(versions.length, 3);
    assert.ok(versions.some((v) => v.id === pr43.indexVersion.id));
  } finally {
    apiServer.closeAllConnections();
    await new Promise((resolve) => apiServer.close(resolve));
    runDocker(["rm", "-f", container]);
  }
});

test("real OCI registry promotes a multi-arch preview across repositories with regctl v0.11.5", { timeout: 120000 }, async () => {
  runDocker(["info"]);
  const port = await freePort();
  const container = runDocker(["run", "--rm", "-d", "-p", `127.0.0.1:${port}:5000`, "registry:2"]);
  let temporary = "";
  const previousConfig = process.env.REGCTL_CONFIG;
  try {
    temporary = await mkdtemp(join(tmpdir(), "dense-mem-cross-repo-promote-"));
    const base = `http://127.0.0.1:${port}`;
    let ready = false;
    for (let attempt = 0; attempt < 120; attempt += 1) {
      try { await request(`${base}/v2/`); ready = true; break; }
      catch { await new Promise((resolve) => setTimeout(resolve, 250)); }
    }
    assert.equal(ready, true, "registry did not become ready");

    const sourceRepo = "markhuangai/dense-mem-preview";
    const targetRepo = "markhuangai/dense-mem";
    const headSha = "a".repeat(40);
    const mainSha = "b".repeat(40);
    const mergeSha = "c".repeat(40);
    const rcTag = "v2.9.0-rc.1";
    const rcCreated = "2026-12-10T00:00:00Z";
    const sourceLabels = {
      "io.dense-mem.preview.pr": "42",
      "io.dense-mem.preview.head": headSha,
      "io.dense-mem.preview.main": mainSha,
      "io.dense-mem.preview.run-id": "123",
      "io.dense-mem.preview.run-attempt": "1",
      "org.opencontainers.image.version": "test-42",
      "org.opencontainers.image.revision": headSha,
      "org.opencontainers.image.variant": "production",
    };

    const expectedLayers = new Map();
    const descriptors = [];
    for (const [arch, payload] of [["amd64", "amd64-layer-bytes-v1"], ["arm64", "arm64-layer-bytes-v1"]]) {
      const layer = await pushBlob(base, sourceRepo, payload);
      expectedLayers.set(arch, { digest: layer.digest, payload });
      const config = await pushBlob(base, sourceRepo, JSON.stringify({
        architecture: arch,
        os: "linux",
        config: { Labels: sourceLabels },
        rootfs: { type: "layers", diff_ids: [layer.digest] },
      }));
      const manifest = {
        schemaVersion: 2,
        mediaType: "application/vnd.oci.image.manifest.v1+json",
        config: { mediaType: "application/vnd.oci.image.config.v1+json", digest: config.digest, size: config.size },
        layers: [{ mediaType: "application/vnd.oci.image.layer.v1.tar", digest: layer.digest, size: layer.size }],
      };
      const manifestBytes = Buffer.from(JSON.stringify(manifest));
      const manifestDigest = digest(manifestBytes);
      await pushManifest(base, sourceRepo, manifestDigest, manifest);
      descriptors.push({
        mediaType: manifest.mediaType,
        digest: manifestDigest,
        size: manifestBytes.length,
        platform: { os: "linux", architecture: arch },
      });
    }
    const sourceIndex = {
      schemaVersion: 2,
      mediaType: "application/vnd.oci.image.index.v1+json",
      manifests: descriptors,
    };
    const sourceIndexDigest = digest(JSON.stringify(sourceIndex));
    await pushManifest(base, sourceRepo, "test-42", sourceIndex);

    const binary = join(temporary, "regctl");
    const configPath = join(temporary, "regctl.json");
    const installer = fileURLToPath(new URL("../../.github/scripts/install-regctl.sh", import.meta.url));
    const ociImageScript = fileURLToPath(new URL("../../.github/scripts/oci-image.sh", import.meta.url));
    execFileSync("bash", [installer, binary, configPath], { env: { ...process.env, GITHUB_ENV: "" }, timeout: 30000, stdio: "pipe" });
    process.env.REGCTL_CONFIG = configPath;
    const host = `127.0.0.1:${port}`;
    execFileSync(binary, ["registry", "set", host, "--tls", "disabled"], { stdio: "pipe" });

    const sourceImage = `${host}/${sourceRepo}:test-42`;
    const sourcePinned = `${sourceImage}@${sourceIndexDigest}`;
    const targetImage = `${host}/${targetRepo}:${rcTag}`;
    const regctlEnv = { ...process.env, REGCTL_BIN: binary, REGCTL_CONFIG: configPath };
    execFileSync("bash", [
      ociImageScript, "validate-preview", sourcePinned,
      "42", headSha, mainSha, "123", "1",
    ], { env: regctlEnv, encoding: "utf8", timeout: 60000 });
    const promotedOutput = execFileSync("bash", [
      ociImageScript, "promote-preview", sourcePinned, targetImage,
      rcTag, mergeSha, rcCreated,
    ], {
      env: regctlEnv,
      encoding: "utf8",
      timeout: 60000,
    }).trim();
    const promotedDigest = promotedOutput.split("\n").at(-1);
    assert.match(promotedDigest, /^sha256:[0-9a-f]{64}$/);

    // Verify promoted multi-arch index, stripped preview labels, RC labels, and target blob reachability.
    const targetRegistry = new RegistryClient({ image: `${host}/${targetRepo}` });
    assert.equal(await targetRegistry.head(targetImage), promotedDigest);
    const targetIndex = await targetRegistry.manifest(`${host}/${targetRepo}@${promotedDigest}`);
    assert.equal(targetIndex.manifests.length, 2);
    for (const arch of ["amd64", "arm64"]) {
      const childDesc = targetIndex.manifests.find((entry) => entry.platform?.architecture === arch);
      assert.ok(childDesc, `missing ${arch} child in promoted index`);
      const childManifest = await targetRegistry.manifest(`${host}/${targetRepo}@${childDesc.digest}`);
      const expected = expectedLayers.get(arch);
      assert.equal(childManifest.layers[0].digest, expected.digest);

      // Explicitly verify every layer blob is readable via HTTP GET from the target repository!
      const blobResp = await request(`${base}/v2/${targetRepo}/blobs/${expected.digest}`);
      assert.equal(await blobResp.text(), expected.payload);

      const childLabels = await targetRegistry.labels(`${host}/${targetRepo}@${childDesc.digest}`, `linux/${arch}`);
      assert.equal(childLabels["org.opencontainers.image.version"], rcTag);
      assert.equal(childLabels["org.opencontainers.image.revision"], mergeSha);
      assert.equal(childLabels["org.opencontainers.image.created"], rcCreated);
      assert.equal(childLabels["org.opencontainers.image.variant"], "production");
      for (const key of Object.keys(childLabels)) {
        assert.doesNotMatch(key, /^io\.dense-mem\.preview\./, `promoted image must strip ${key}`);
      }
    }

    // Source preview image must remain completely unchanged.
    const sourceRegistry = new RegistryClient({ image: `${host}/${sourceRepo}` });
    assert.equal(await sourceRegistry.head(sourceImage), sourceIndexDigest);
    const sourceAmd64Labels = await sourceRegistry.labels(sourceImage, "linux/amd64");
    assert.equal(sourceAmd64Labels["io.dense-mem.preview.pr"], "42");
    assert.equal(sourceAmd64Labels["org.opencontainers.image.version"], "test-42");
  } finally {
    if (previousConfig === undefined) delete process.env.REGCTL_CONFIG;
    else process.env.REGCTL_CONFIG = previousConfig;
    try {
      runDocker(["rm", "-f", container]);
    } finally {
      if (temporary) await rm(temporary, { recursive: true, force: true });
    }
  }
});

test('real candidate OCI load and publication preserve OCI and Docker runtime identity', { timeout: 180000 }, async t => {
  const temporary = await mkdtemp(join(tmpdir(), 'dense-mem-candidate-'));
  t.after(() => rm(temporary, { recursive: true, force: true }));
  const layout = join(temporary, 'oci');
  await mkdir(join(layout, 'blobs', 'sha256'), { recursive: true });
  const blob = async object => {
    const bytes = Buffer.from(JSON.stringify(object));
    const id = digest(bytes);
    await writeFile(join(layout, 'blobs', 'sha256', id.slice(7)), bytes);
    return { mediaType: object.mediaType || 'application/vnd.oci.image.config.v1+json', digest: id, size: bytes.length };
  };
  const revision = 'a'.repeat(40), tag = 'v2.9.5-rc.3';
  const manifests = [], configs = [];
  for (const architecture of ['amd64', 'arm64']) {
    const config = await blob({ architecture, os: 'linux', config: { Labels: {
      'org.opencontainers.image.version': tag, 'org.opencontainers.image.revision': revision,
      'org.opencontainers.image.variant': 'production', 'io.dense-mem.release.run-id': '999901', 'io.dense-mem.release.run-attempt': '1',
    } }, rootfs: { type: 'layers', diff_ids: [] } });
    configs.push(config.digest);
    const manifest = await blob({ schemaVersion: 2, mediaType: 'application/vnd.oci.image.manifest.v1+json', config, layers: [] });
    manifests.push({ ...manifest, platform: { architecture, os: 'linux' } });
  }
  const index = await blob({ schemaVersion: 2, mediaType: 'application/vnd.oci.image.index.v1+json', manifests });
  await writeFile(join(layout, 'oci-layout'), JSON.stringify({ imageLayoutVersion: '1.0.0' }));
  await writeFile(join(layout, 'index.json'), JSON.stringify({ schemaVersion: 2, manifests: [{ ...index, annotations: { 'org.opencontainers.image.ref.name': 'production' } }] }));
  const installer = fileURLToPath(new URL('../../.github/scripts/install-regctl.sh', import.meta.url));
  const helper = fileURLToPath(new URL('../../.github/scripts/oci-image.sh', import.meta.url));
  const binary = join(temporary, 'regctl');
  const env = { ...process.env, REGCTL_BIN: binary, REGCTL_CONFIG: join(temporary, 'regctl.json'), GITHUB_ENV: join(temporary, 'env'), RUNNER_TEMP: temporary };
  execFileSync('bash', [installer, binary, env.REGCTL_CONFIG], { env });
  const invoke = (...args) => execFileSync('bash', [helper, ...args], { env, encoding: 'utf8' }).trim();
  const port = await freePort();
  const container = runDocker(['run', '--rm', '-d', '-p', `127.0.0.1:${port}:5000`, 'registry:2']);
  t.after(() => runDocker(['rm', '-f', container]));
  const alias = 'dense-mem-candidate-999901-1:production';
  let candidateContainer;
  t.after(() => {
    if (candidateContainer) runDocker(['rm', '-f', candidateContainer]);
    if (runDocker(['image', 'ls', '-q', alias])) runDocker(['image', 'rm', alias]);
  });
  {
    for (let attempt = 0; ; attempt++) {
      try { await request(`http://127.0.0.1:${port}/v2/`); break; }
      catch (error) { if (attempt >= 120) throw error; await new Promise(resolve => setTimeout(resolve, 250)); }
    }
    execFileSync(binary, ['registry', 'set', '--tls', 'disabled', `127.0.0.1:${port}`], { env });
    const receipt = JSON.parse(invoke('candidate-receipt', layout, tag, revision, 'production', '999901', '1'));
    await writeFile(join(layout, 'candidate.json'), JSON.stringify(receipt));
    assert.equal(receipt.digest, index.digest);
    assert.deepEqual(receipt.platforms.map(value => value.config), configs);
    assert.deepEqual(JSON.parse(invoke('load-candidate', layout, tag, revision, 'production', '999901', '1', index.digest)), receipt);
    const imageId = runDocker(['image', 'inspect', alias, '--format', '{{.Id}}']);
    assert.ok([configs[0], manifests[0].digest].includes(imageId));
    candidateContainer = runDocker(['create', alias, '/not-executed']);
    assert.equal(runDocker(['inspect', candidateContainer, '--format', '{{.Image}}']), imageId);
    const target = `127.0.0.1:${port}/candidate:${tag}`;
    assert.equal(invoke('publish-candidate', layout, target, tag, revision, 'production', '999901', '1', index.digest), index.digest);
    assert.equal(invoke('publish-candidate', layout, target, tag, revision, 'production', '999901', '1', index.digest), index.digest);
    const wrongManifest = JSON.parse(await readFile(join(layout, 'blobs', 'sha256', manifests[0].digest.slice(7)), 'utf8'));
    await pushManifest(`http://127.0.0.1:${port}`, 'candidate', tag, wrongManifest);
    assert.throws(() => invoke('publish-candidate', layout, target, tag, revision, 'production', '999901', '1', index.digest), /existing candidate target has different bytes/);
    assert.equal(execFileSync(binary, ['manifest', 'head', target], { env, encoding: 'utf8' }).trim(), manifests[0].digest);

    assert.throws(() => invoke('load-candidate', layout, tag, revision, 'demo', '999901', '1', index.digest), /invalid candidate variant/);
    for (const [field, value] of [[1, 'v2.9.5-rc.4'], [2, 'b'.repeat(40)], [6, `sha256:${'0'.repeat(64)}`]]) {
      const args = [layout, tag, revision, 'production', '999901', '1', index.digest];
      args[field] = value;
      assert.throws(() => invoke('load-candidate', ...args));
    }
    assert.match(await readFile(env.GITHUB_ENV, 'utf8'), new RegExp('^DENSE_MEM_CI_CANDIDATE_IMAGE_ID=' + imageId + '$', 'm'));
  }
});
