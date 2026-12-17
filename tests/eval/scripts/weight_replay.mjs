import { isDeepStrictEqual } from "node:util";
import { retrievalPasses, validWeightReplay } from "../../../.github/scripts/evaluation-policy.mjs";

const packs = ["hotpotqa", "musique", "2wikimultihopqa"];
const choices = ["b", "removed", "conditional", "zero", "w16", "w8", "w4"];
const measures = ["r1", "r5", "r10", "all10", "text"];
const arms = ["default", "l", ...choices];
const epsilon = 1e-12;
const valid = value => Number.isSafeInteger(value) && value >= 0;
const inconclusive = { outcome: "inconclusive" };

function groupedError(residual, groups, n) {
  return groups > 1 ? Math.sqrt(Math.max(0, residual) * groups / (groups - 1)) / n : null;
}

function summarize(counters, split) {
  const prefix = "weight_v1." + split + ".";
  const n = counters[prefix + "questions"];
  if (!valid(n) || !n || counters[prefix + "parity"] !== n || (counters[prefix + "missing"] ?? 0) !== 0) return;
  const result = { n };
  for (const arm of arms) {
    const key = prefix + arm + ".";
    const get = field => counters[key + field];
    const pairs = ["wins", "losses", "ties"].map(k => get(k) ?? 0);
    if (!pairs.every(valid) || pairs.reduce((a,b) => a+b) !== n) return;
    const scores = { pairs, groups: get("groups"), sizes: {} };
    let rows = 0, groups = 0, sumN = 0, n2 = 0;
    for (const field of Object.keys(counters)) {
      if (!field.startsWith(key)) continue;
      const name = field.slice(key.length);
      if (/^size\.[1-9]\d*$/.test(name)) {
        const size = Number(name.slice(5)), count = get(name);
        if (!valid(count) || !count) return;
        scores.sizes[size] = count;
        groups += count;
        sumN += size * count;
        n2 += size * size * count;
      }
      const match = /^d([1-9]\d*)\.count$/.exec(name);
      if (!match) continue;
      const d = Number(match[1]), count = get(name);
      if (!valid(count) || !count || !valid(d * count)) return;
      rows += count;
      for (const m of [...measures, "all5"]) {
        const total = get("d" + d + "." + m);
        if (!valid(total) || total > count*d || (m.startsWith("all") && total % d)) return;
        scores[m] = (scores[m] ?? 0) + total / d / n;
      }
    }
    if (rows !== n || groups !== scores.groups || sumN !== n || n2 !== get("n2") ||
        !valid(get("sum2")) || !Number.isSafeInteger(get("sum_n")) ||
        scores.r1 > scores.r5 + epsilon || scores.r5 > scores.r10 + epsilon) return;
    const delta = scores.r5 - (result.default?.r5 ?? scores.r5);
    const residual = get("sum2")/1e9 - 2*delta*get("sum_n")/1e9 + delta*delta*n2;
    if (get("sum2")/1e9 > n2 + epsilon || Math.abs(get("sum_n")/1e9) > n2 + epsilon ||
        residual < -groups*2e-9 || residual > 4*n2 + epsilon) return;
    scores.standardError = groupedError(residual, groups, n);
    result[arm] = scores;
  }
  return result;
}

const macro = (rows, arm, metric = "r5") => rows.reduce((s,row) => s + row[arm][metric], 0)/rows.length;
export function nominate(calibration) {
  const best = Math.max(...["default", ...choices].map(a => macro(calibration,a)));
  return ["default", ...choices].find(a => best - macro(calibration,a) <= 0.0025 + epsilon);
}

export function selectWeight(aggregate) {
  if (aggregate?.complete !== true || aggregate.evaluation_phase !== "retrieval" || !Array.isArray(aggregate.passes) ||
      aggregate.failures?.length !== 0 || aggregate.passes.some(p => p?.complete !== true)) return inconclusive;
  const receipts = [];
  let run;
  for (const dataset of packs) {
    const passes = aggregate.passes.filter(p => p.dataset === dataset);
    if (passes.length !== retrievalPasses.length) return inconclusive;
    let seed;
    for (const pass of retrievalPasses) {
      const item = passes.find(p => p.pass === pass);
      const id = item?.identity;
      if (item?.expected !== 1000 || !id || id.dataset !== dataset || id.retrieval_pass !== pass ||
          id.run_id !== id.workflow_run_id + "-" + dataset + "-off-" + pass) return inconclusive;
      const common = [id.workflow_run_id,id.image,id.source_revision,id.registry_sha256];
      const locked = [id.seed_image,id.canonical_sha256];
      if (![...common,...locked].every(x => typeof x === "string" && x.length)) return inconclusive;
      run ??= common;
      seed ??= locked;
      if (!isDeepStrictEqual(run,common) || !isDeepStrictEqual(seed,locked)) return inconclusive;
    }
    const [first, second] = [1,2].map(i => Object.fromEntries(Object.entries(passes.find(p => p.pass === "default-fixed-" + i).counters ?? {}).filter(([k]) => k.startsWith("weight_v1."))));
    if (!isDeepStrictEqual(first,second) || first["weight_v1.cal.questions"] + first["weight_v1.confirm.questions"] !== 1000) return inconclusive;
    receipts.push(first);
  }
  const calibration = receipts.map(c => summarize(c,"cal"));
  if (calibration.some(r => !r)) return inconclusive;
  const candidate = nominate(calibration);
  const confirmation = receipts.map(c => summarize(c,"confirm"));
  if (confirmation.some(r => !r)) return { ...inconclusive, candidate };
  const report = { candidate, packs, calibration, confirmation };
  if (candidate === "default") return { ...report, outcome: "retain" };
  const value = (arm,metric) => macro(confirmation,arm,metric);
  const control = value("b") >= value("removed") ? "b" : "removed";
  const flags = packs.filter((_,i) => measures.some(m =>
    Math.max(confirmation[i].default[m],confirmation[i][control][m]) - confirmation[i][candidate][m] > .02 + epsilon));
  const failed = value(candidate) - value("default") < .01 - epsilon || value(control) - value(candidate) > .0025 + epsilon ||
    measures.some(m => value("default",m) - value(candidate,m) > .005 + epsilon);
  return { ...report, control, flags, outcome: failed ? "retain" : flags.length ? "inconclusive" : "independent_test" };
}

// Split trials compare a fixed proposal to the full vote on each initial packet.
// They never enter the calibration or nomination procedure.
export function summarizeWeightReplay(scores) {
  if (!scores.length || scores.length > 1000 || new Set(scores.map(s => s.question_id)).size !== scores.length ||
      scores.some(row => row.policy !== "single" || !row.completed || !validWeightReplay(row))) {
    throw new Error("Invalid split weight evidence");
  }
  const excluded = {};
  const matched = scores.filter(({ weight_replay: value }) => {
    if (!value.excluded) return true;
    excluded[value.excluded] = (excluded[value.excluded] ?? 0) + 1;
    return false;
  });
  function paired(rows) {
    if (!rows.length) return { n: 0 };
    const n = rows.length;
    const out = { n, wins: 0, losses: 0, ties: 0, recovered: 0, displaced: 0 };
    const groups = new Map();
    for (const name of ["reduced", "full", "zero", "removed"]) {
      const values = rows.map(row => row.weight_replay.arms[name]);
      const mean = fn => values.reduce((sum, value) => sum + fn(value), 0) / n;
      const summary = { text: mean(value => value.text) };
      for (const [i, k] of [1, 5, 10].entries()) {
        summary["r" + k] = mean(value => value.recall[i]);
        summary["hit" + k] = mean(value => Number(value.recall[i] > 0));
        summary["all" + k] = mean(value => Number(value.recall[i] === 1));
      }
      out[name] = summary;
    }
    const delta = out.reduced.r5 - out.full.r5;
    for (const { weight_replay: { query_group, arms: { reduced, full } } } of rows) {
      const d = reduced.recall[1] - full.recall[1];
      out[d > 0 ? "wins" : d < 0 ? "losses" : "ties"]++;
      groups.set(query_group, (groups.get(query_group) ?? 0) + d - delta);
      for (const [i, word] of reduced.returned.entries()) {
        for (let gain = word & ~full.returned[i]; gain; gain &= gain - 1) out.recovered++;
        for (let loss = full.returned[i] & ~word; loss; loss &= loss - 1) out.displaced++;
      }
    }
    out.groups = groups.size;
    out.standard_error = groupedError([...groups.values()].reduce((sum, x) => sum + x*x, 0), groups.size, n);
    return out;
  }
  return { version: 1, expected: scores.length, excluded, all: paired(matched),
    rare_name: paired(matched.filter(row => row.weight_replay.rare_name)),
    four_sources: paired(matched.filter(row => row.membership.gold_count === 4)) };
}
