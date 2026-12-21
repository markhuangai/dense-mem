import fs from "node:fs";
import path from "node:path";
import { aggregateSplit, splitManifest, evaluationDatasets, resolveAnswerWorkers, sha256 } from "../../../.github/scripts/evaluation-policy.mjs";
import { summarizeWeightReplay } from "./weight_replay.mjs";
import { evaluationSummary } from "./report.mjs";

// Old schemas are available only to the credential-free receipt reader.
// There is no hosted dispatch or provider path from this function.
export function readArchivedTrial(env) {
  if (!["split","hop"].includes(env.EVAL_RECALL_TRIAL) ||
      Object.entries(env).some(([key,value]) => value && (key.endsWith("_API_KEY") ||
        ["GITHUB_TOKEN","GH_TOKEN","EVAL_CONTROL_TOKEN","DENSE_MEM_EVAL_DATABASE_PASSWORD"].includes(key)))) {
    throw new Error("Archive reader accepts only credential-free historical reports");
  }
  const registryPath = "tests/eval/datasets.json";
  const registry = JSON.parse(fs.readFileSync(registryPath));
  const datasets = evaluationDatasets(registry, env.EVAL_DATASET_SELECTION);
  const trial = splitManifest(datasets, env.EVAL_RECALL_TRIAL);
  const wire = JSON.stringify(trial);
  if (env.EVAL_TRIAL_MANIFEST !== wire || env.EVAL_MANIFEST_SHA256 !== sha256(wire)) throw new Error("Archive manifest mismatch");
  const root = path.join(env.RUNNER_TEMP, "evaluation-reports");
  const downloaded = env.EVAL_DOWNLOAD_OUTCOME === "success";
  const reports = [];
  const failures = [];
  const files = downloaded && fs.existsSync(root) ? fs.readdirSync(root, { recursive: true }) : [];
  {
    const expected = new Set(trial.cells.flatMap(({ dataset, reader_policy }) => {
      const name = `evaluation-${dataset}-off-${reader_policy}`;
      return [name, path.join(name, "scores.json"), path.join(name, "cleanup.json")];
    }));
    if (files.length !== expected.size || !files.every(file => expected.has(file))) failures.push("unexpected or missing split artifacts");
  }
  for (const file of files) {
    if (path.basename(file) !== "scores.json") continue;
    let report, scoresHash, cleanupHash;
    try {
      const bytes = fs.readFileSync(path.join(root, file));
      report = JSON.parse(bytes);
      scoresHash = sha256(bytes);
    } catch {
      process.stderr.write("One numeric evaluation report could not be read. Its dataset remains incomplete.\n");
      continue;
    }
    let clean;
    try {
      const receipt = path.join(root, path.dirname(file), "cleanup.json");
      if (fs.existsSync(receipt)) {
        const bytes = fs.readFileSync(receipt);
        clean = JSON.parse(bytes);
        cleanupHash = sha256(bytes);
      }
    } catch {
      process.stderr.write("One evaluation cleanup receipt could not be read. Its scores remain available.\n");
    }
    const owned = clean?.complete === true && clean.run_id === report?.identity?.run_id;
    {
      const name = `evaluation-${report?.identity?.dataset}-off-${report?.identity?.reader_policy}`;
      const verified = owned && path.dirname(file) === name && clean.version === 1 && clean.run_attempt === 1 &&
        clean.manifest_sha256 === env.EVAL_MANIFEST_SHA256 && clean.scores_sha256 === scoresHash;
      const transferMismatch = path.dirname(file) !== name || (clean != null && !verified);
      reports.push({ ...report, scores_sha256: scoresHash, cleanup_sha256: cleanupHash, owned_cleanup: verified, transfer_mismatch: transferMismatch });
    }
  }
  const source = env.EVAL_SOURCE_REVISION;
  const image = env.EVAL_IMAGE;
  const workers = resolveAnswerWorkers(env.EVAL_ANSWER_WORKERS);

  const report = aggregateSplit({ ...registry, datasets }, reports, {
    trial: trial?.recall_trial, repository: env.EVAL_SOURCE_REPOSITORY, base: env.EVAL_BASE_REVISION, seedVersion: env.EVAL_SEED_VERSION, manifestHash: env.EVAL_MANIFEST_SHA256,
    runID: env.GITHUB_RUN_ID, source, image, pr: env.EVAL_PR_NUMBER,
    registryHash: sha256(fs.readFileSync(registryPath)), answerWorkers: workers,
    pins: JSON.parse(env.EVAL_PINNED_SEEDS || "{}") ?? {},
  });
  if (!downloaded) failures.push("numeric artifact download did not succeed");
  if (env.EVAL_DATASET_RESULT !== "success") failures.push("dataset jobs did not succeed");
  if (failures.length) {
    report.complete = false;
    report.failure = [...failures, report.failure].filter(Boolean).join(", ");
  }
  report.full_public_campaign = false;
  {
    if (trial.recall_trial === "hop") report.hop_complete = report.complete;
    else report.split_complete = report.complete;
    for (const row of trial.recall_trial === "split" ? report.datasets : []) {
      const cell = row.cells.find(c => c.reader_policy === "single" && c.complete);
      if (!cell) continue;
      const source = reports.find(r => r.identity === cell.identity);
      cell.weight_replay = summarizeWeightReplay(source.scores);
    }
  }
  console.info("evaluation_results", JSON.stringify({ run_id: env.GITHUB_RUN_ID, attempt: env.GITHUB_RUN_ATTEMPT,
    download: env.EVAL_DOWNLOAD_OUTCOME, dataset_jobs: env.EVAL_DATASET_RESULT, complete: report.complete,
    completed: report.completed_answers, expected: report.expected_answers,
    datasets: report.datasets.map(row => ({ id: row.dataset, complete: row.complete, completed: row.completed,
      expected: row.expected, unavailable: Boolean(row.unavailable), cleanup: row.owned_cleanup })) }));
  fs.mkdirSync(path.join(root, "aggregate"), { recursive: true }); fs.writeFileSync(path.join(root, "aggregate/comparison.json"), JSON.stringify(report));
  const heading = datasets.map(({ id }) => id).join(", ");
  const markdown = evaluationSummary(report, { heading, source, image, workers });
  fs.appendFileSync(env.GITHUB_STEP_SUMMARY, markdown);
  if (!report.complete) {
    process.exitCode = 1;
  } else if (report.split_complete || report.hop_complete) {
    const splitReceipt = { recall_trial: trial.recall_trial, ...(trial.recall_trial === "hop" ? { hop_version: 1, hop_complete: true } : { split_version: 1, split_complete: true }), full_public_campaign: false,
      run_attempt: report.run_attempt, pr_number: report.pr_number, base_revision: report.base_revision,
      seed_version: report.seed_version, answer_workers: workers,
      cells: report.datasets.flatMap(row => row.cells.map(cell => ({ run_id: cell.identity.run_id, completed: cell.completed,
        scores_sha256: cell.scores_sha256, cleanup_sha256: cell.cleanup_sha256 }))) };
    const receipt = JSON.stringify({ ...splitReceipt, run_id: env.GITHUB_RUN_ID, source, image, datasets: datasets.length, answers: report.completed_answers, markdown });
    if (Buffer.byteLength(receipt) > 48_000) throw new Error("Public evaluation summary exceeds its output limit");
    fs.appendFileSync(env.GITHUB_OUTPUT, `complete_report=${receipt}\n`);
  }
  return;
}
