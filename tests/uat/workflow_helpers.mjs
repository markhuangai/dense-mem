import assert from "node:assert/strict";
import { readFile } from "node:fs/promises";
import { createRequire } from "node:module";

const require = createRequire(new URL("../../.lint/package.json", import.meta.url));
const { load, dump } = require("js-yaml");
export const parseWorkflow = load;

export function stringifyWorkflow(workflow, options) {
  // Sorting can put a shared value's alias before its anchor in js-yaml 5.
  return dump(workflow, { ...options, noRefs: true });
}

export async function readWorkflow(name) {
  return parseWorkflow(await readFile(new URL("../../.github/workflows/" + name, import.meta.url), "utf8"));
}

export async function readPreviewWorkflow() {
  const controller = await readWorkflow("pr-test-image.yml");
  const validation = await readWorkflow("pr-validation.yml");
  assert.equal(controller.jobs.validation.uses, "./.github/workflows/pr-validation.yml");
  for (const name of Object.keys(validation.jobs)) assert.equal(controller.jobs[name], undefined);
  return { ...controller, jobs: { ...controller.jobs, ...validation.jobs } };
}

export function workflowJob(workflow, name) {
  const job = workflow.jobs?.[name];
  assert.ok(job, `workflow job ${name} is missing`);
  return job;
}

export function actionSteps(job, action) {
  const matches = (job.steps ?? []).filter(({ uses }) => {
    if (typeof uses !== "string") return false;
    const [identity, ref, extra] = uses.split("@");
    return identity === action && ref && !/\s/.test(ref) && extra === undefined;
  });
  assert.ok(matches.length > 0, "missing " + action + " action");
  return matches;
}

export function actionStep(job, action) {
  const matches = actionSteps(job, action);
  assert.equal(matches.length, 1, `expected one ${action} action`);
  return matches[0];
}

export function runStep(job, command) {
  const matches = (job.steps ?? []).filter(({ run }) => typeof run === "string" && run.includes(command));
  assert.equal(matches.length, 1, `expected one step running ${command}`);
  return matches[0];
}

export function jobScripts(job) {
  return (job.steps ?? []).flatMap((step) => [step.run, step.with?.script])
    .filter((script) => typeof script === "string").join("\n");
}

export const sharedRegressionsCommand = "bash scripts/test-shared-regressions.sh";

export async function readSharedRegressions() {
  return readFile(new URL("../../scripts/test-shared-regressions.sh", import.meta.url), "utf8");
}
