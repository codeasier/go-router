// Runs only the fixed reference's pure codecs on synthetic data. No server,
// credentials, databases or provider traffic are used.
import fs from "node:fs";
import path from "node:path";
import vm from "node:vm";
import { execFileSync } from "node:child_process";
import * as crypto from "node:crypto";
import { createRequire } from "node:module";
const pin="dc5081566f5a68d9937690c179f09f211673030a",root=path.resolve(process.argv[2]);
if(execFileSync("git",["-C",root,"rev-parse","HEAD"],{encoding:"utf8"}).trim()!==pin)throw Error("wrong reference");
execFileSync("git",["-C",root,"diff","--exit-code",pin,"--","open-sse","src/mitm","src/lib"],{stdio:"pipe"});
const context=vm.createContext({console:{log(){},warn(){},info(){},error(){},debug(){}},process:{env:{NODE_ENV:"test"},platform:process.platform,arch:process.arch,cwd:()=>root,version:process.version,versions:process.versions,on(){}},Buffer,TextEncoder,TextDecoder,URL,URLSearchParams,Response,Request,Headers,TransformStream,ReadableStream,AbortController,AbortSignal,crypto, setTimeout,clearTimeout,setInterval:()=>({unref(){}}),clearInterval});
context.global=context;
vm.runInContext("Date.now = () => 1700000000000; Math.random = () => 0.5;",context);
const modules=new Map();
function synthetic(id,names,values={}){if(modules.has(id))return modules.get(id);const m=new vm.SyntheticModule([...new Set(["default",...names])],function(){for(const n of [...new Set(["default",...names])])this.setExport(n,values[n]??(async()=>{}));},{context,identifier:id});modules.set(id,m);return m}
async function load(spec,parent=path.join(root,"entry.js")){
  if(spec.startsWith("@/lib/"))return synthetic(spec,["saveRequestUsage","saveRequestDetail","appendRequestLog","trackPendingRequest","getDataDir","DATA_DIR","IS_CLOUD"],{DATA_DIR:"/nonexistent-protocol-reference",IS_CLOUD:true});
  if(!spec.startsWith(".")&&!spec.startsWith("/")&&!spec.startsWith("open-sse/")){
    if(spec==="uuid")return synthetic(spec,["v4"],{v4:crypto.randomUUID});
    if(spec==="undici")return synthetic(spec,["Agent","ProxyAgent","fetch"],{});
    const b=await import(spec);return synthetic(spec,Object.keys(b),b);
  }
  const file=spec.startsWith("open-sse/")?path.join(root,spec):path.resolve(path.dirname(parent),spec);
  if(modules.has(file))return modules.get(file);
  if(file.endsWith(".json"))return synthetic(file,[],{default:JSON.parse(fs.readFileSync(file,"utf8"))});
  const code=fs.readFileSync(file,"utf8");if(code.includes("module.exports")){const b=createRequire(import.meta.url)(file);return synthetic(file,Object.keys(b),{...b,default:b})}
  const m=new vm.SourceTextModule(code,{context,identifier:file,initializeImportMeta(meta){meta.url="file://"+file},importModuleDynamically:async(s,m)=>{const d=await load(s,m.identifier);if(d.status==="unlinked")await d.link((s,m)=>load(s,m.identifier));if(d.status==="linked")await d.evaluate();return d}});modules.set(file,m);return m;
}
const entry=await load(path.join(root,"open-sse/translator/index.js"));await entry.link((s,m)=>load(s,m.identifier));await entry.evaluate();
const executor=await load(path.join(root,"open-sse/executors/default.js"));if(executor.status==="unlinked")await executor.link((s,m)=>load(s,m.identifier));await executor.evaluate();
const routing=await load(path.join(root,"open-sse/services/modelOverrides.js"));if(routing.status==="unlinked")await routing.link((s,m)=>load(s,m.identifier));await routing.evaluate();
const forms={chat:"openai",responses:"openai-responses",messages:"claude"};
const bindings=[["volceapi","gpt-5.4"],["xai","grok-4.7"],["xiaomi-tokenplan","mimo-v2.6-pro"],["opencode-go","deepseek-v4.1-flash"],["codex","gpt-6-sol"],["codex-backup","gpt-6-sol"],["grok-cli","grok-4.7"],["minimax-code","MiniMax-M3"],["trae","Claude-Sonnet-4.5"],["trae-enterprise","Claude-Sonnet-4.5"],["antigravity","gemini-pro-agent"],["cursor","claude-4.5-sonnet"]];
const fixtures=[];
const jsonModule=await load(path.join(root,"open-sse/handlers/chatCore/nonStreamingHandler.js"));if(jsonModule.status==="unlinked")await jsonModule.link((s,m)=>load(s,m.identifier));await jsonModule.evaluate();
const responseFixtures=[];
for(const [provider,model]of bindings)for(const source of Object.keys(forms))for(const target of Object.keys(forms))for(const stream of [false,true])for(const scenario of ["text","thinking","tools","system","image"]){
  let body=source==="responses"?{model,input:[{role:"user",content:"hello"}],max_output_tokens:64,stream}:source==="messages"?{model,messages:[{role:"user",content:"hello"}],max_tokens:64,stream}:{model,messages:[{role:"user",content:"hello"}],max_tokens:64,stream};
  if(scenario==="thinking"){
    if(source==="chat")body.reasoning_effort="high";
    if(source==="responses")body.reasoning={effort:"high",summary:"auto"};
    if(source==="messages")body.thinking={type:"enabled",budget_tokens:8192};
  }
  if(scenario==="tools"){
    if(source==="chat")body.tools=[{type:"function",function:{name:"weather",description:"Weather",parameters:{type:"object",properties:{city:{type:"string"}}}}}];
    if(source==="responses")body.tools=[{type:"function",name:"weather",description:"Weather",parameters:{type:"object",properties:{city:{type:"string"}}}}];
    if(source==="messages")body.tools=[{name:"weather",description:"Weather",input_schema:{type:"object",properties:{city:{type:"string"}}}}];
  }
  if(scenario==="system"){
    if(source==="chat")body.messages.unshift({role:"system",content:"be brief"});
    if(source==="responses")body.instructions="be brief";
    if(source==="messages")body.system=[{type:"text",text:"be brief"}];
  }
  if(scenario==="image"){
    if(source==="chat")body.messages[0].content=[{type:"text",text:"describe"},{type:"image_url",image_url:{url:"data:image/png;base64,AA=="}}];
    if(source==="responses")body.input[0].content=[{type:"input_text",text:"describe"},{type:"input_image",image_url:"data:image/png;base64,AA=="}];
    if(source==="messages")body.messages[0].content=[{type:"text",text:"describe"},{type:"image",source:{type:"base64",media_type:"image/png",data:"AA=="}}];
  }
  const result=entry.namespace.translateRequest(forms[source],forms[target],model,structuredClone(body),stream,{},provider);
  delete result._toolNameMap;delete result._customToolNames;
  fixtures.push({provider,model,source,target,stream,scenario,body,expected:result,translateOnly:true});
  if(stream||source===target||!["text","thinking","tools"].includes(scenario))continue;
  const json=target==="chat"?{id:"chatcmpl-fixture01",object:"chat.completion",model,created:1234,choices:[{index:0,message:{role:"assistant",content:"answer"},finish_reason:"stop"}],usage:{prompt_tokens:4,completion_tokens:3,total_tokens:7}}:target==="messages"?{id:"message-fixture01",type:"message",role:"assistant",model,content:[{type:"text",text:"answer"}],stop_reason:"end_turn",usage:{input_tokens:4,output_tokens:3}}:{id:"resp_fixture01",object:"response",model,created_at:1234,status:"completed",output:[{type:"message",role:"assistant",content:[{type:"output_text",text:"answer"}]}],usage:{input_tokens:4,output_tokens:3,total_tokens:7}};
  let chunks=target==="chat"?[{id:"chatcmpl-fixture01",object:"chat.completion.chunk",model,created:1234,choices:[{index:0,delta:{role:"assistant",content:"answer"},finish_reason:null}]},{id:"chatcmpl-fixture01",object:"chat.completion.chunk",model,created:1234,choices:[{index:0,delta:{},finish_reason:"stop"}],usage:{prompt_tokens:4,completion_tokens:3,total_tokens:7}}]:target==="messages"?[
    {type:"message_start",message:{id:"message-fixture01",model,usage:{input_tokens:4}}},
    {type:"content_block_start",index:0,content_block:{type:"text",text:""}},
    {type:"content_block_delta",index:0,delta:{type:"text_delta",text:"answer"}},
    {type:"content_block_stop",index:0},
    {type:"message_delta",delta:{stop_reason:"end_turn"},usage:{output_tokens:3}},
    {type:"message_stop"}
  ]:[{type:"response.created",response:{id:"resp_fixture01",object:"response",model,created_at:1234,status:"in_progress",output:[]}},{type:"response.output_text.delta",output_index:0,content_index:0,delta:"answer"},{type:"response.completed",response:json}];
  if(scenario!=="text"){
    const args='{"z":1,"a":2}';
    if(target==="chat"){
      json.choices[0].message.content="";chunks[0].choices[0].delta={role:"assistant"};
      if(scenario==="thinking"){json.choices[0].message.reasoning_content="plan";chunks[0].choices[0].delta.reasoning_content="plan";}
      else{const call={id:"call_fixture",type:"function",function:{name:"weather",arguments:args}};json.choices[0].message.tool_calls=[call];json.choices[0].finish_reason="tool_calls";chunks[0].choices[0].delta.tool_calls=[{index:0,...call}];chunks[1].choices[0].finish_reason="tool_calls";}
    }else if(target==="messages"){
      json.content=scenario==="thinking"?[{type:"thinking",thinking:"plan"}]:[{type:"tool_use",id:"call_fixture",name:"weather",input:{z:1,a:2}}];
      chunks[1].content_block=scenario==="thinking"?{type:"thinking",thinking:""}:{type:"tool_use",id:"call_fixture",name:"weather",input:{}};
      chunks[2].delta=scenario==="thinking"?{type:"thinking_delta",thinking:"plan"}:{type:"input_json_delta",partial_json:args};
      if(scenario==="tools"){json.stop_reason="tool_use";chunks[4].delta.stop_reason="tool_use";}
    }else{
      json.output=scenario==="thinking"?[{type:"reasoning",summary:[{type:"summary_text",text:"plan"}]}]:[{type:"function_call",id:"fc_fixture",call_id:"call_fixture",name:"weather",arguments:args}];
      chunks=scenario==="thinking"?[chunks[0],{type:"response.reasoning_summary_text.delta",delta:"plan"},chunks[2]]:[chunks[0],{type:"response.output_item.added",output_index:0,item:{...json.output[0],arguments:""}},{type:"response.function_call_arguments.delta",item_id:"fc_fixture",output_index:0,delta:args},{type:"response.output_item.done",output_index:0,item:json.output[0]},chunks[2]];
    }
  }
  const expectedJSON=jsonModule.namespace.translateNonStreamingResponse(structuredClone(json),forms[target],forms[source]);
  const state={...entry.namespace.initState(forms[source]),model,targetFormat:forms[target]};
  const expectedEvents=[];
  for(const chunk of [...chunks,null]){
    // The server serializes each event before processing the next input. Clone
    // now: the Messages translator retains and later mutates tool-call objects.
    for(const event of entry.namespace.translateResponse(forms[target],forms[source],structuredClone(chunk),state)||[]){expectedEvents.push(structuredClone(event.data??event))}
  }
  responseFixtures.push({provider,model,source,target,scenario,json,expectedJSON,chunks,expectedEvents});
}
fs.writeFileSync(path.resolve(import.meta.dirname,"../internal/protocol/reference.json"),JSON.stringify({commit:pin,fixtures,responseFixtures},null,2)+"\n");
const policyFixtures=[];
for(const [provider,model]of bindings)for(const target of Object.keys(forms))for(const thinking of ["none","high","max"]){
 const body={model,stream:false,max_tokens:64,messages:[{role:"user",content:"hello"}],reasoning_effort:"low"};
 const force=routing.namespace.thinkingIntentFromOverride(thinking,provider,model);
 const out=entry.namespace.translateRequest(forms.chat,forms[target],model,structuredClone(body),false,{},provider,null,[],null,null,force);delete out._toolNameMap;delete out._customToolNames;
 policyFixtures.push({provider,model,source:"chat",target,thinking,stream:false,translateOnly:true,body,expected:out});
}
fs.writeFileSync(path.resolve(import.meta.dirname,"../internal/protocol/policies-reference.json"),JSON.stringify({commit:pin,fixtures:policyFixtures},null,2)+"\n");
const routes=[];
for(const [provider,model]of bindings.filter(([p])=>!["cursor","antigravity","trae","trae-enterprise"].includes(p))){
 const r=await load(path.join(root,`open-sse/providers/registry/${provider}.js`));if(r.status==="unlinked")await r.link((s,m)=>load(s,m.identifier));if(r.status==="linked")await r.evaluate();
 for(const m of [...(r.namespace.default.models||[]),{id:model}]){if(m.kind&&m.kind!=="llm")continue;for(const source of Object.keys(forms)){const route=routing.namespace.resolveChatRouting({provider,model:m.id,sourceFormat:forms[source]});routes.push({provider,model:m.id,source,target:Object.keys(forms).find(k=>forms[k]===route.targetFormat)});}}
}
fs.writeFileSync(path.resolve(import.meta.dirname,"../internal/protocol/routes-reference.json"),JSON.stringify({commit:pin,routes},null,2)+"\n");
