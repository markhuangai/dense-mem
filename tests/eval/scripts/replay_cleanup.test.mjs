import assert from "node:assert/strict";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import test from "node:test";
import { location, retrievalCampaign } from "./workflow.mjs";

for (const outcome of ["success", "interrupted", "failure"]) {
  test("retrieval reference cleanup on " + outcome, async t => {
    const root = fs.mkdtempSync(path.join(os.tmpdir(), "eval-replay-"));
    t.after(() => fs.rmSync(root, { recursive: true }));
    const env = { RUNNER_TEMP: root, GITHUB_RUN_ID: "123", EVAL_PHASE: "retrieval", EVAL_DATASET: "hotpotqa" };
    const base = location({ ...env, EVAL_RETRIEVAL_PASS: "b-live-1" }, true);
    fs.mkdirSync(base.directory);
    for (const file of ["vectors.json", "replay-l-fixed-1.json", ".replay-123", "replay-unrelated.json"]) {
      fs.writeFileSync(path.join(base.directory, file), "{}");
    }
    if (outcome === "success") {
      await retrievalCampaign("cleanup", env);
    } else if (outcome === "interrupted") {
      await assert.rejects(retrievalCampaign("run", env, AbortSignal.abort()), { name: "AbortError" });
    } else {
      fs.writeFileSync(base.stateFile, "{");
      fs.mkdirSync(path.join(base.directory, "public"));
      fs.writeFileSync(path.join(base.directory, "public", "cleanup.json"), "{");
      await assert.rejects(retrievalCampaign("cleanup", env), AggregateError);
    }
    assert.deepEqual(fs.readdirSync(base.directory).filter(name => /replay|vectors/.test(name)), ["replay-unrelated.json"]);
  });
}
