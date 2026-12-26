// Isolated provider transport for the archived v2.1.2 conversion.
// Never listen on a published port or proxy a request to an actual provider.
const http = require("node:http");
http.createServer(async (req,res)=>{
  let raw="";
  for await (const chunk of req) raw+=chunk;
  const request=JSON.parse(raw);
  const reply=payload=>{
    res.setHeader("Content-Type","application/json");
    res.end(JSON.stringify(payload));
  };
  if (req.url.endsWith("/embeddings")) {
    const inputs=Array.isArray(request.input)?request.input:[request.input];
    return reply({model:request.model,data:inputs.map((_,index)=>({index,embedding:[1,...Array(1535).fill(0)]}))});
  }
  const name=request.response_format?.json_schema?.name;
  let result;
  if (name==="dense_mem_v2_provider_proposal") {
    result={predicate_options:[],entity_proposals:[],relationship_proposals:[]};
  } else if (name==="dense_mem_v2_verifier_response") {
    const content=request.messages.at(-1).content;
    result={request_id:content.match(/"request_id"\s*:\s*"([^"]+)"/)?.[1],security_signals:[],entity_results:[],relationship_results:[]};
  } else {
    result={verdict:"entailed",confidence:1,rationale:"Synthetic readiness probe"};
  }
  console.log(req.url,name);
  reply({model:request.model,choices:[{index:0,finish_reason:"stop",message:{role:"assistant",content:JSON.stringify(result)}}]});
}).listen(7070,"0.0.0.0");
