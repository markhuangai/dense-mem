import { isDeepStrictEqual } from "node:util";
import pilot from "../../../internal/evalharness/hotpotqa_pilot.json" with { type: "json" };
import { evaluationDatasets, requireRunner, scoringRoster } from "../../../.github/scripts/evaluation-policy.mjs";
import { seedRepository } from "../../../.github/scripts/evaluation-seeds.mjs";

// The temporary tag is deliberately outside the public seed version grammar.
// This path is exclusive to manual scoring on the experiment branch.
export function hotpotPilot(env, registry) {
  if (env.EVAL_SEED_VERSION !== pilot.tag) return undefined;
  requireRunner(env);
  const selected = evaluationDatasets(registry, env.EVAL_DATASET_SELECTION);
  if (env.GITHUB_EVENT_NAME !== "workflow_dispatch" || env.GITHUB_REF !== "refs/heads/eval/hotpotqa-quick100-pilot" ||
      env.GITHUB_REPOSITORY !== "markhuangai/dense-mem" || env.EVAL_SOURCE_REVISION !== env.GITHUB_SHA ||
      env.EVAL_IMAGE !== pilot.application || env.EVAL_IMAGE_REVISION !== pilot.application_revision ||
      env.EVAL_MODE !== "live" || env.EVAL_PHASE !== "answers" || env.EVAL_SCORING_SET !== "quick-100" ||
      env.EVAL_READER_MODE !== "single" || env.EVAL_MULTI_HOP !== "true" || env.EVAL_DECISION_PROVIDER !== "absent" ||
      env.EVAL_ANSWER_WORKERS !== "4" || env.EVAL_HEADING_POLICY !== "remember.heading.v1" ||
      !["false", "true"].includes(env.EVAL_TOPICS_ENABLED) || selected.length !== 1 || selected[0].id !== "hotpotqa" ||
      scoringRoster(selected[0], "quick-100").roster_sha256 !== pilot.roster_sha256) {
    throw new Error("Invalid HotpotQA pilot selection");
  }
  return { reference: seedRepository + ":" + pilot.tag, image: pilot.seed_image };
}

export function pilotProof(image, seed, receipt, headingHash, notice) {
  const b = pilot.binding;
  if (image !== pilot.seed_image || seed.dataset !== b.dataset || seed.registry_sha256 !== b.registry_sha256 ||
      seed.source_revision !== b.source_revision || seed.dump_sha256 !== b.dump_sha256 ||
      notice !== b.proof.notice_sha256 || headingHash !== b.heading_sha256 || !isDeepStrictEqual(receipt, b)) {
    throw new Error("HotpotQA pilot snapshot changed");
  }
  return b.proof;
}
