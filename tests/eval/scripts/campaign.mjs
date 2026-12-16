import fs from "node:fs";
import { isDeepStrictEqual } from "node:util";
import { campaignLog, campaignPacks, campaignStages, evaluationDatasets, requireCampaignCaller, sha256 } from "../../../.github/scripts/evaluation-policy.mjs";
import { seedReference, seedRepository } from "../../../.github/scripts/evaluation-seeds.mjs";

const digest = /^[0-9a-f]{64}$/;
const fingerprints = ["canonical_sha256", "search_sha256", "mapping_sha256", "dump_sha256"];
const registry = fixture => {
  const bytes = fs.readFileSync(new URL(fixture ? "../fixtures/datasets.json" : "../datasets.json", import.meta.url));
  return { data: JSON.parse(bytes), hash: sha256(bytes) };
};

export const liveRegistry = registry(false);
export const fixtureRegistry = registry(true);

export function campaignSeed(image, seed, version) {
  return { image, version, dataset: seed.dataset, registry_sha256: seed.registry_sha256,
    corpus_rows: seed.corpus_rows, ...Object.fromEntries(fingerprints.map(key => [key, seed[key]])) };
}

export function checkPins(pins, version) {
  const images = new Set();
  if (!pins || Array.isArray(pins) || Object.keys(pins).length !== campaignPacks.length ||
      version === "latest" || !version) throw new Error("Missing dated campaign pins");
  for (const { id, corpus } of liveRegistry.data.datasets) {
    seedReference(id, version);
    const pin = pins[id];
    if (!pin || pin.failure || pin.dataset !== id || pin.version !== version || pin.corpus_rows !== corpus.rows ||
        pin.registry_sha256 !== liveRegistry.hash || !pin.image?.startsWith(seedRepository + "@sha256:") ||
        !digest.test(pin.image.slice(seedRepository.length + 8)) || images.has(pin.image) ||
        fingerprints.some(key => !digest.test(pin[key])) || !isDeepStrictEqual(pin, campaignSeed(pin.image, pin, version))) {
      throw new Error("Invalid campaign seed: " + id);
    }
    images.add(pin.image);
  }
  if (images.size !== campaignPacks.length) throw new Error("Invalid campaign pack count");
  return pins;
}

export function stagePlan(stage) {
  if (!campaignStages.includes(stage)) throw new Error("Invalid campaign stage");
  const fixture = stage === "fixtures";
  const { data, hash } = fixture ? fixtureRegistry : liveRegistry;
  const packs = campaignPacks.slice(0, fixture ? 1 : stage === "answers" ? 5 : 3);
  const datasets = data.datasets.filter(({ id }) => packs.includes(id));
  if (datasets.length !== packs.length || datasets.some(d => d.questions.rows !== (fixture ? 7 : 1000))) {
    throw new Error("Campaign dataset roster changed");
  }
  return { stage, phase: fixture ? "answers" : stage, mode: fixture ? "fixtures" : "live", datasets, registryHash: hash };
}

export function campaignSettings(env, operation) {
  requireCampaignCaller(env);
  const plan = stagePlan(env.EVAL_CAMPAIGN_STAGE);
  const dataset = env.EVAL_DATASET;
  const pins = checkPins(JSON.parse(env.EVAL_CAMPAIGN_PINS), env.EVAL_SEED_VERSION);
  const selected = evaluationDatasets((plan.mode === "live" ? liveRegistry : fixtureRegistry).data, env.EVAL_DATASET_SELECTION);
  if (env.EVAL_SOURCE_REPOSITORY !== env.GITHUB_REPOSITORY || env.EVAL_PHASE !== plan.phase || env.EVAL_MODE !== plan.mode ||
      env.EVAL_ANSWER_WORKERS !== "6" || !isDeepStrictEqual(selected, plan.datasets) || operation === "pin-seeds" ||
      (operation === "aggregate" && env.EVAL_PINNED_SEEDS !== env.EVAL_CAMPAIGN_PINS) ||
      (!["matrix", "aggregate"].includes(operation) && (!plan.datasets.some(d => d.id === dataset) ||
        (plan.mode === "live" && (pins[dataset].image !== env.EVAL_SEED_IMAGE ||
          env.DENSE_MEM_EVAL_MODEL !== "dense-mem-testing" || env.DENSE_MEM_EVAL_CONTEXT_WINDOW_TOKENS !== "500000"))))) {
    throw new Error("Campaign phase, dataset, worker or seed mismatch");
  }
  if (operation === "matrix") campaignLog(env, "evaluation_phase_started", { image: env.EVAL_IMAGE, registry: plan.registryHash,
    datasets: plan.datasets.map(d => d.id), workers: 6, pins_sha256: sha256(env.EVAL_CAMPAIGN_PINS) });
  return pins;
}

export function campaignIdentity(env, runID, seedImage) {
  return {
    campaign_stage: env.EVAL_CAMPAIGN_STAGE, campaign_pins_sha256: sha256(env.EVAL_CAMPAIGN_PINS),
    run_id: runID, workflow_run_id: env.GITHUB_RUN_ID, pr_number: env.EVAL_PR_NUMBER,
    evaluation_phase: env.EVAL_PHASE, ...(env.EVAL_RETRIEVAL_PASS ? { retrieval_pass: env.EVAL_RETRIEVAL_PASS } : {}),
    model_deadline_epoch: Number(env.EVAL_MODEL_DEADLINE_EPOCH), source_revision: env.EVAL_SOURCE_REVISION,
    image: env.EVAL_IMAGE, dataset: env.EVAL_DATASET, seed_image: seedImage,
  };
}

export function campaignCleanup(env, state, report) {
  const expected = campaignIdentity(env, state.runID, report.identity.seed_image);
  if (!isDeepStrictEqual(state.campaign, expected) || Object.entries(expected).some(([key, value]) => report.identity[key] !== value)) {
    throw new Error("Campaign cleanup differs from runtime or score identity");
  }
  return { run_id: state.runID, complete: true, identity: report.identity };
}
