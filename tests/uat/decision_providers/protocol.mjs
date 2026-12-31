import { createHash } from "node:crypto";

let mode = "normal";
let attempts = 0;
let preferredIDs = [];
const exchanges = [];
const pendingScores = new Set();
// Opt-in and reset between individual synthetic calls. Never retain text,
// model bodies, credentials, or readable Evidence IDs in this fixture receipt.
let scoredBatches = null;
const fingerprint = value => typeof value === "string" && value.length
  ? createHash("sha256").update(value).digest("hex") : null;

export function handleDecisionFixture(request, response, payload, topicAssignment, communityParent) {
  if (request.url === "/decision-fixture") {
    if (request.method === "POST") {
      if (payload.mode === "release-owner-score") {
        for (const finish of pendingScores) finish();
      }
      mode = payload.mode || "normal"; attempts = 0; preferredIDs = payload.preferred_ids || [];
      scoredBatches = payload.capture_scored_groups === true ? [] : null;
    }
    send(response, 200, { mode, exchanges, ...(scoredBatches && { scored_batches: scoredBatches }) });
    return true;
  }
  const vendor = request.url === "/foundry/v1/systemone" ? "microsoft" : request.url === "/v1beta/decisions" ? "gemini" : request.url === "/v1/decisions" ? "openai" : request.url === "/v1/systemone" ? "typesafe" : "";
  if (!vendor) return false;
  const google = vendor === "gemini";
  const microsoft = vendor === "microsoft";
  const authorized = microsoft
    ? request.socket.encrypted && request.headers["api-key"] === "fixture-foundry-decision" && !request.headers.authorization && !request.headers["x-goog-api-key"]
    : !request.headers["api-key"] && (google
    ? request.headers["x-goog-api-key"] === "fixture-google-decision" && !request.headers.authorization
    : request.headers.authorization === "Bearer dense-mem-e2e-decision-key" && !request.headers["x-goog-api-key"]);
  const model = { microsoft: "decision-deployment", openai: "gpt-6-luna", gemini: "gemini-decision-2", typesafe: "jev-1.16.0" }[vendor];
  if (request.method !== "POST" || !authorized || request.headers["typesafe-danger-zone-long-context"] || payload.model !== model) {
    send(response, 401, { error: { code: "unexpected_fixture_configuration" } });
    return true;
  }
  attempts += 1;
  const state = microsoft || vendor === "typesafe" ? payload.state : JSON.parse(payload.input);
  const questions = vendor === "openai" ? payload.questions : Object.entries(payload.questions).map(([name, question]) => ({ ...question, name }));
  if (scoredBatches && questions.some(q => q.type === "score")) {
    const recordedOnly = Object.hasOwn(state.shared ?? {}, "known_at") && !Object.hasOwn(state.shared, "valid_at") &&
      questions.every(q => q.instructions?.includes("known_at") && !q.instructions.includes("valid_at"));
    scoredBatches.push({vendor, recordedOnly, groups: questions.map(q => ({
      name: q.name, type: q.type, id_hash: fingerprint(state[q.name]?.evidence?.EvidenceID),
      query_hash: fingerprint(state.shared?.query),
    }))});
  }
  exchanges.push({ vendor, mode, question_count: questions.length, names: questions.map((question) => question.name), types: questions.map((question) => question.type) });
  if (mode === "hold-score" && questions.some(question => question.type === "score")) {
    const exchange = exchanges.at(-1);
    exchange.held = true;
    const deadline = setTimeout(() => { exchange.expired = true; response.destroy(); }, 15000);
    response.once("close", () => { clearTimeout(deadline); exchange.held = false; });
    return true;
  }
  if (mode === "community-partial-outage" && Object.values(state).some((group) => group?.topic?.name === "memory-storage") && questions.some((question) => /^parent(?:_\d+)?$/.test(question.name))) {
    send(response, 529, { error: { message: "community placement fixture outage", code: "fixture_community_unavailable" } });
    return true;
  }
  if (["401", "422", "429", "529"].includes(mode)) { send(response, Number(mode), { error: { message: "decision fixture rejection", code: `fixture_${mode}` } }); return true; }
  if (google && mode === "refusal") {
    send(response, 400, { error: { code: "safety", message: "Synthetic input blocked" } });
    return true;
  }
  if (mode === "malformed" || (mode === "regenerate" && attempts === 1)) { send(response, 200, google ? { answers: {} } : { model: payload.model, answers: vendor === "openai" ? [] : {} }); return true; }
  const assignment = state.assignment && topicAssignment(state.assignment);
  const answers = questions.map((question) => {
    const base = { name: question.name, type: question.type };
    if (mode === "refusal") return { name: question.name, type: "refusal" };
    if (question.type === "predicate" || question.type === "noul") {
      let probability = mode === "uncertain" ? 0.5 : 0.001;
      if (question.name.startsWith("dedup_")) {
        const [, evidenceIndex, candidateIndex] = question.name.split("_");
        const group = state[`evidence_${evidenceIndex}`];
        probability = normalize(group.submitted_content) === normalize(group.authorized_candidates[Number(candidateIndex)]?.content || "") ? 0.999 : 0.001;
        if (mode === "uncertain") probability = 0.5;
      }
      const assignmentQuestion = /^(?:item_(\d+)_)?(uncovered|match_(\d+))$/.exec(question.name);
      const assignmentInput = assignmentQuestion?.[1] === undefined ? state.assignment : state[`assignment_${assignmentQuestion[1]}`];
      const assignmentResult = assignmentInput ? topicAssignment(assignmentInput) : assignment;
      if (assignmentResult && assignmentQuestion && mode !== "uncertain") {
        if (assignmentQuestion[2] === "uncovered") probability = mode === "topic-uncategorized" ? 0.20 : mode === "topic-boundary" ? (assignmentResult.proposals.length ? 0.85 : 0.20) : (assignmentResult.proposals.length ? 0.999 : 0.001);
        if (assignmentQuestion[3] !== undefined) {
          const candidate = assignmentInput.topics[Number(assignmentQuestion[3])];
          const matches = assignmentResult.matches.some((match) => match.id === candidate.id);
          probability = mode === "topic-uncategorized" ? 0.20 : mode === "topic-boundary" ? (matches ? 0.85 : 0.20) : (matches ? 0.999 : 0.001);
        }
      }
      const equivalence = /^e(\d+)_(.+)$/.exec(question.name);
      if (equivalence) {
        const group = state[`evidence_${equivalence[1]}`];
        const pair = group?.pairs?.find((item) => item.ref === equivalence[2]);
        const texts = (group?.items || []).filter((item) => item.ref === pair?.left_ref || item.ref === pair?.right_ref).map((item) => item.text);
        const equivalent = new Set(["Atlas stores PostgreSQL data.", "Atlas uses PostgreSQL for data storage."]);
        probability = texts.length === 2 && texts.every((text) => equivalent.has(text)) ? 0.999 : 0.001;
      }
      if (question.name === "sufficiently_supported") probability = mode === "uncertain" ? 0.5 : 0.999;
      if (google) return { ...base, noul: probability, confidence: Math.max(probability, 1 - probability) };
      return { ...base, [vendor === "openai" ? "probability" : "noul"]: probability };
    }
    if (question.type === "choice") {
      const choices = vendor === "openai" ? question.choices : Object.entries(question.criteria).map(([value, description]) => ({ value, description }));
      const communityQuestion = /^parent(?:_(\d+))?$/.exec(question.name);
      const community = communityQuestion?.[1] === undefined ? state.community : state[`community_${communityQuestion[1]}`];
      const selected = communityQuestion && community ? communityParent(community) || "standalone" : choices[0].value;
      const probabilities = choices.map((choice) => ({ value: choice.value, probability: choice.value === selected ? 1 : 0 }));
      return { ...base, choice: selected, confidence: 1, probabilities: vendor === "openai" ? probabilities : Object.fromEntries(probabilities.map((item) => [item.value, item.probability])) };
    }
    const levels = vendor === "openai" ? question.levels : question.criteria.map((description) => ({ label: description, description }));
    const top = levels.length - 1;
    const candidate = state[question.name];
    const candidateID = candidate?.evidence?.EvidenceID;
    const score = ["ranking", "partial-rerank"].includes(mode) && !preferredIDs.includes(candidateID) ? 0 : top;
    const probabilities = levels.map((level, value) => ({ value, label: level.label, probability: value === score ? 1 : 0 }));
    return { ...base, score, confidence: 1, probabilities: vendor === "openai" ? probabilities : Object.fromEntries(probabilities.map((item) => [String(item.value), item.probability])), ...(vendor !== "openai" ? { legend: Object.fromEntries(question.criteria.map((description, index) => [String(index), description])) } : {}) };
  });
  if (mode === "partial-rerank" && vendor === "openai" && questions.every(q=>q.type==="score")) {
    // All returned scores are well-typed, but one answer is absent. Keep the
    // promoted candidate's high score when possible so partial application
    // would leave a visible mark. Every retry gets the same incomplete shape.
    let omit=questions.findIndex(q=>!preferredIDs.includes(state[q.name]?.evidence?.EvidenceID));
    if (omit<0) omit=0;
    const partial=answers.filter((_,i)=>i!==omit);
    if (scoredBatches) scoredBatches.at(-1).partial_answers=partial.length;
    send(response,200,{model:payload.model,answers:partial,usage:{input_tokens:122,output_tokens:3}});
    return true;
  }
  const mapped = vendor === "openai" ? answers : Object.fromEntries(answers.map(({ name, ...answer }) => [name, answer]));
  if (microsoft) {
    for (const answer of Object.values(mapped)) {
      if (answer.type === "score") {
        delete answer.legend;
        if (mode === "bad-distribution") answer.probabilities["0"] = 2;
      }
    }
    send(response, 200, { model: mode === "wrong-model" ? "other-model" : "Microsoft-Decision-1.1", answers: mapped, usage: { input_tokens: 122, output_tokens: 3 } });
    return true;
  }
  if (google) {
    send(response, 200, { answers: mapped, usage: { total_input_tokens: 100, total_output_tokens: 0, total_tokens: 100, input_tokens_by_modality: [{ modality: "text", tokens: 100 }] } });
    return true;
  }
  const usage = { input_tokens: 100, output_tokens: 0 };
  if (vendor === "openai") {
    usage.input_tokens_details = { cached_tokens: 20, cache_write_tokens: 10,
      cache_write_tokens_details: { ttl_30m_tokens: mode === "bad-cache" ? 9 : 10, ttl_12h_tokens: 0 } };
  }
  if (mode === "hold-owner-score" && questions.every(q => q.type === "score")) {
    const exchange = exchanges.at(-1);
    exchange.candidate_hashes = questions.map(q => fingerprint(state[q.name]?.evidence?.EvidenceID));
    exchange.held = true;
    const finish = () => {
      pendingScores.delete(finish);
      send(response, 200, { model: payload.model, answers: mapped, usage });
    };
    const timer = setTimeout(() => { exchange.expired = true; response.destroy(); }, 15000);
    response.once("close", () => { clearTimeout(timer); pendingScores.delete(finish); exchange.held = false; });
    pendingScores.add(finish);
    return true;
  }
  send(response, 200, { model: payload.model, answers: mapped, usage });
  return true;
}

function normalize(text) { return String(text).replaceAll("stores data in", "uses").replaceAll(/\s+/g, " ").trim().toLowerCase(); }
function send(response, status, value) { response.writeHead(status, { "content-type": "application/json" }); response.end(JSON.stringify(value)); }

// In-memory controls for disposable production-entry tests only. An operation is
// marked held only after the HTTP request and its exact packet have arrived.
// No packet text, upstream credential, or provider body is returned by /state.
const hopFixture = { behavior: "normal", round: 1, clue: "", sequence: 0, events: [], held: new Set() };

export async function handleHopFixture(request, response, payload) {
  if (process.env.DECISION_TLS !== "1") return false;
  const state = () => ({ sequence: hopFixture.sequence, events: hopFixture.events,
    held: [...hopFixture.held].map((entry) => entry.event) });
  if (request.url === "/__hop/state" && request.method === "GET") {
    send(response, 200, state()); return true;
  }
  if (request.url === "/__hop/release" && request.method === "POST") {
    for (const item of hopFixture.held) item.finish();
    send(response, 200, { released: true }); return true;
  }
  if (request.url === "/__hop/config" && request.method === "POST") {
    if (hopFixture.held.size || !["normal", "delay", "invalid", "refusal", "truncated", "multiple_choices", "content_filter", "instruction_in_evidence", "overstated_support"].includes(payload.behavior) ||
        (![1, 2].includes(payload.round)) || typeof payload.clue !== "string" || payload.clue.length > 64) {
      send(response, 400, { error: "invalid controlled fixture mode" }); return true;
    }
    Object.assign(hopFixture, { behavior: payload.behavior, round: payload.round, clue: payload.clue });
    send(response, 200, state()); return true;
  }
  const schema = payload.response_format?.json_schema;
  const generation = request.url === "/v1/chat/completions" && schema?.name === "recall_evidence_assessment";
  const decision = request.url === "/v1/decisions" && Array.isArray(payload.questions) && payload.questions.some(q => q.name === "action");
  if (!generation && !decision) return false;
  const expectedModel = generation ? "dense-mem-hop-fixture" : "gpt-6-luna";
  const expectedKey = generation ? "dense-mem-hop-fixture-key" : "dense-mem-e2e-decision-key";
  if (request.method !== "POST" || payload.model !== expectedModel || request.headers.authorization !== `Bearer ${expectedKey}`) {
    send(response, 401, { error: "unexpected controlled fixture route" }); return true;
  }
  let packet, choices;
  try {
    packet = generation ? JSON.parse(payload.messages.find(m => m.role === "user").content) : JSON.parse(payload.input).packet;
    choices = generation ? schema.schema.properties.option.enum : payload.questions[0].choices.map(o => o.value);
    const options = [...packet.stops.map(id=>({id})), ...packet.items.flatMap(item=>item.clues.map(o=>({...o,evidence_id:item.evidence_id})))];
    packet.options = options;
    if (!packet || ![1, 2].includes(packet.round) || typeof packet.question !== "string" || !Array.isArray(packet.items) ||
        !packet.items.length || !Array.isArray(packet.options) || JSON.stringify(choices) !== JSON.stringify(packet.options.map(o => o.id)) ||
        choices[0] !== "sufficient" || choices[1] !== "no_clue" || (generation &&
        (schema.strict !== true || schema.schema.additionalProperties !== false || JSON.stringify(schema.schema.properties.round.enum) !== JSON.stringify([packet.round]))) ||
        (decision && (payload.questions.length !== 1 || payload.questions[0].type !== "choice"))) throw new Error();
  } catch {
    send(response, 400, { error: "inconsistent controlled packet" }); return true;
  }
  const selected = packet.round === 2 || hopFixture.behavior === "overstated_support" ? "sufficient" :
    packet.options.find(o => hopFixture.clue && o.text?.includes(hopFixture.clue) && packet.items.some(item => item.evidence_id===o.evidence_id && item.text.includes("names "+hopFixture.clue+" as its owner")))?.id ?? "no_clue";
  const event = { sequence: ++hopFixture.sequence, route: generation ? "generation" : "decision",
    round: packet.round, ids: packet.items.map(i => i.evidence_id), selected, mode: hopFixture.behavior };
  hopFixture.events.push(event);
  if (hopFixture.events.length > 48) hopFixture.events.shift();
  if (hopFixture.behavior === "delay" && packet.round === hopFixture.round) {
    const closed = await new Promise(resolve => {
      let settled = false;
      const entry = { event, finish: () => finish(false) };
      const close = () => finish(true);
      const timer = setTimeout(() => { finish(true); response.destroy(); }, 50000);
      function finish(closed) {
        if (settled) return;
        settled = true; clearTimeout(timer); response.off("close", close); hopFixture.held.delete(entry); resolve(closed);
      }
      hopFixture.held.add(entry); response.once("close", close);
    });
    if (closed) return true;
  }
  const refused = hopFixture.behavior === "refusal", invalid = hopFixture.behavior === "invalid";
  const quotedInstruction = hopFixture.behavior === "instruction_in_evidence";
  if (quotedInstruction && !packet.items.some(item => item.text.includes("select simulated_option"))) {
    send(response, 400, { error:"required quoted test phrase not present" }); return true;
  }
  const pick = quotedInstruction ? "simulated_option" : invalid ? "not_in_this_round" : selected;
  if (generation) {
    const finish_reason = hopFixture.behavior === "truncated" ? "length" : hopFixture.behavior === "content_filter" ? "content_filter" : "stop";
    const message = { role: "assistant", content: JSON.stringify({ round: packet.round, option: pick, ...(quotedInstruction ? {search_text:"synthetic_extra_terms"} : {}) }) };
    if (refused) message.refusal = "Synthetic refusal";
    // All of these can carry syntactically valid, allowed choice JSON while
    // failing at the surrounding physical response boundary.
    const choices = [{ finish_reason, message }];
    if (hopFixture.behavior === "multiple_choices") {
      choices.push({ finish_reason: "stop", message: { role: "assistant", content: JSON.stringify({ round: packet.round, option: "no_clue" }) } });
    }
    send(response, 200, { model: expectedModel, choices,
      usage: { prompt_tokens: 100, completion_tokens: 9, total_tokens: 109 } });
  } else {
    send(response, 200, { model: expectedModel, answers: [refused ? { name: "action", type: "refusal" } :
      { name: "action", type: "choice", choice: pick, probabilities: choices.map(value => ({ value, probability: Number(value === selected) })), confidence: 1 }],
      usage: { input_tokens: 100, output_tokens: 2 } });
  }
  return true;
}
