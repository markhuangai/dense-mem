import test from "node:test";
import assert from "node:assert/strict";
import { readerAction } from "./fixture-provider.mjs";

const message = (question, call, n = 1) => ({role:"user", content:JSON.stringify({
  question, policy:"multi_turn", memory_calls:[call], remaining_memory_calls:8-n
})});
const initial = {tool:"recall_memory",result:{results:[{evidence_id:"b",context:"Use Redis"},{evidence_id:"a",context:"Use PostgreSQL"}]}};
const repair = {role:"user",content:"Return one complete replacement object. Validation error: bad"};
for (const question of ["durable", "coordination"]) {
  test("reader follows up once for " + question, () => {
    const first = message(question,initial);
    const action = readerAction([first,repair]);
    assert.equal(action.action,question==="durable"?"trace":"recall");
    const response = action.action==="trace" ? {tool:"trace_memory",result:{evidence:{evidence_id:"a"}}} :
      {tool:"recall_memory",arguments:{known_evidence_ids:["a","b"]},result:{results:[]}};
    const second = message(question,response,2);
    if (question === "coordination") {
      const repeated = {...response, result:{results:[{evidence_id:"a"}]}};
      assert.throws(()=>readerAction([first,message(question,repeated,2)]), /invalid follow-up/);
    }
    const answer = readerAction([first,{role:"assistant",content:JSON.stringify(action)},second,repair]);
    assert.equal(answer.action,"answer");
    assert.equal(answer.citations[0].quote, "Use " + answer.answer);
    for (const invalid of [[second],[first,first],[first,second,second],[first,message(question,initial,2)],[first,{role:"user",content:"{}"}]]) {
      assert.throws(()=>readerAction(invalid));
    }
  });
}
