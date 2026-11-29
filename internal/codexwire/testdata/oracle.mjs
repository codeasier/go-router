// Regenerate with: node testdata/oracle.mjs /path/to/pinned/9router > testdata/requests.jsonl
// Runs the named, hash-checked pure functions only. No imports from 9router,
// provider I/O, accounts, model discovery, or attempts to emulate authorization.
import {createHash} from "node:crypto";
import {readFileSync} from "node:fs";
import {join} from "node:path";
function pin(path, blob) {
  const b = readFileSync(join(process.argv[2], "open-sse", path));
  const hash = createHash("sha1").update("blob "+b.length+"\0").update(b).digest("hex");
  if(hash!==blob) throw new Error("Not the pinned blob: "+path);
  return b.toString().split("\n");
}
const executor=pin("executors/codex.js","7eba48ef209e48bc3f28cf378d4c8a18dee7b526");
const normalize=pin("translator/formats/responsesApi.js","2df9cf61b68b3b570cc6435374cb914eabc1b64c");
const schema=pin("utils/codexToolSchema.js","0c017b616da269872da79c5df9903407303e5d42");
const registry=pin("providers/registry/codex.js","8bd43278152d4f7c60911f59b2b7abe313def5f0");
const rows=Function("withCodexReviewModels", registry.slice(1).join("\n").replace("export default","return"))(ms=>ms).models;
const lookup=(_,id)=>rows.find(x=>x.id===id)||{};
const upstream=(a,id)=>lookup(a,id).upstreamModelId||id;
const range=(a,first,last)=>a.slice(first-1,last).join("\n").replaceAll("export function","function");
const pure=Function("getModelMeta","getThinkingLevels","getModelUpstreamId","resolveSessionId","CODEX_DEFAULT_INSTRUCTIONS","dbg",
 `const ROLE={USER:"user"}, OPENAI_BLOCK={INPUT_TEXT:"input_text"}, RESPONSES_ITEM={INPUT_TEXT:"input_text",MESSAGE:"message",REASONING:"reasoning",REASONING_TEXT:"reasoning_text",SUMMARY_TEXT:"summary_text"};`+
 range(normalize,30,44)+"\n"+range(schema,26,80)+"\n"+range(executor,41,175)+"\nreturn {\n"+range(executor,515,676)+"\n};"
)(lookup,(_,id)=>lookup("",id).thinkingLevels||[],upstream,()=>"<scoped-session>","default instruction for fixture",()=>{});
const f={type:"function",function:{name:"lookup",description:"get value",strict:false,parameters:{type:"object",properties:{pattern:{type:"string",pattern:"\\p{L}"},literal:{pattern:"\\\\p{L}"}}}}};
const sys={role:"system",content:"guard",id:"msg_old"};
const tools=[f,{type:"custom",name:"format",format:{type:"text"}},{type:"fake",name:"drop"}];
const lite="gpt-6.1-sol",regular="gpt-6.2-astra",parallel="gpt-6.1-sol-parallel";
const cases=[
 ["string",regular,{input:" hello ",model:regular}],
 ["empty",regular,{input:[],stream:false,store:true}],
 ["blank",regular,{input:"    ",stream:true}],
 ["allowlist",regular,{input:"a",temperature:0.9,max_output_tokens:99,metadata:{k:"v"},previous_response_id:"resp_old",unknown:true,text:{format:{type:"text"}},client_metadata:{k:"v"}}],
 ["history",regular,{input:[sys,"msg_old",{type:"item_reference",id:"abc"},{type:"function_call",id:"fc_old",call_id:"call_X",name:"x",arguments:"{}"},{type:"function_call_output",call_id:"call_X",output:"1"}]}],
 ["reasoning-history",regular,{input:[{type:"reasoning",id:"rs_old",content:[{type:"reasoning_text",text:"summary"},{type:"other",text:"drop"}]}]}],
 ["keep-summary",regular,{input:[{type:"reasoning",content:[{type:"reasoning_text",text:"ignore"}],summary:[{type:"summary_text",text:"kept"}]}]}],
 ["function-schema",regular,{tools,tool_choice:{type:"function",name:"lookup"}}],
 ["unknown-tool",regular,{tools,tool_choice:{type:"function",name:"missing"}}],
 ["namespace",regular,{tools:[{type:"namespace",tools:[{name:"inner",parameters:{pattern:"\\p{Ll}"}}]}],tool_choice:{type:"function",name:"inner"}}],
 ["priority",regular,{service_tier:"fast",reasoning:{effort:"none",context:"discard"}}],
 ["drop-tier",regular,{service_tier:"flex",reasoning:{summary:"detailed"},include:["keep"]}],
 ["direct-tools",parallel,{input:"a",tools,parallel_tool_calls:true,reasoning:{effort:"max"}}],
 ["lite",lite,{input:"a",tools,parallel_tool_calls:true}],
 ["lite-effort",lite,{instructions:"custom fixture",reasoning_effort:"minimal",tool_choice:"none"}],
 ["lite-prefix",lite,{input:[{type:"additional_tools",role:"developer",tools:[]},{type:"message",id:"msg_native",role:"developer",content:"native"}]}],
 ["lite-hosted",lite,{tools:[{type:"web_search"}],parallel_tool_calls:true,reasoning_effort:"minimal"}],
 ["promote-prefix",parallel,{input:[{type:"additional_tools",tools:[f,{type:"custom",name:"shell"}]},sys],tools:[f],instructions:""}],
 ["only-lite-prefix",parallel,{input:[{type:"additional_tools",tools:[f]}]}],
 ["only-search-prefix",lite,{input:[{type:"additional_tools",tools:[{type:"web_search"}]}]}],
 ["bom-only",regular,{input:"\uFEFF",instructions:"\uFEFF"}],
 ["nel-not-whitespace",regular,{input:"\u0085"}],
 ["bom-tool-name",regular,{tools:[{type:"function",name:"\uFEFFclock"}],tool_choice:{type:"function",name:"\uFEFFclock"}}],
 ["prefix-search",lite,{input:[{type:"additional_tools",tools:[{type:"web_search"}]},sys],parallel_tool_calls:true}],
 ["max-lite",lite,{reasoning:{effort:"ultra"}}],
 ["cache",regular,{prompt_cache_key:"client-cache",input:"a"}],
 ["tool-types",regular,{tools:[{type:"image_generation"},{type:"image_generation",name:"bad"},{type:"file_search"},{type:"code_interpreter"},{type:"unsupported"},{type:"function",name:"clock"}]}],
];
for(const [name,model,request] of cases) {
 const meta=lookup("",model);
 const want=pure.transformRequest.call({provider:"codex",modelAlias:"cx"},model,structuredClone(request),true,{connectionId:"fixture"});
 // The Go module rebases explicit and implicit cache hints into a lane+account
 // namespace (deliberate hardening); verify the value independently in Go.
 const refCache=want.prompt_cache_key;
 delete want.prompt_cache_key;
 console.log(JSON.stringify({name,model:upstream("",model),lite:meta.responsesLite===true,max:meta.thinkingLevels?.includes("max")===true,request,want,refCache}));
}
