// Run only on a trusted, clean checkout of the pinned 9router revision, using
// node --experimental-loader ./testdata/loader.mjs ./testdata/oracle.mjs.
// See README.md. Exercise transformRequest only; never use execute.
import {pathToFileURL} from "node:url";
import path from "node:path";
import net from "node:net";import tls from "node:tls";import http from "node:http";import https from "node:https";import dns from "node:dns";import dgram from "node:dgram";
import {syncBuiltinESMExports} from "node:module";
let attempts=0;function forbidden(){attempts++;throw Error("network access forbidden")}
net.Socket.prototype.connect=net.connect=net.createConnection=tls.connect=http.get=http.request=https.get=https.request=dgram.createSocket=globalThis.fetch=forbidden;
for(const api of [dns,dns.promises,dns.Resolver.prototype,dns.promises.Resolver.prototype])
 for(const k of Object.getOwnPropertyNames(api))if(/^(lookup|resolve|reverse)/.test(k)&&typeof api[k]==="function")api[k]=forbidden;
syncBuiltinESMExports();
if (process.argv.includes("--events")) {
 const {isOpenAIResponsesTerminalEvent}=await import(pathToFileURL(path.join(process.env.REF_ROOT,"open-sse/utils/responsesStreamHelpers.js")));
 const rows=[];
 function add(name,type,status){
  const chunk={};
  if(type)chunk.type=type;
  if(status)chunk.response={status};
  rows.push({name,chunk,terminal:isOpenAIResponsesTerminalEvent(name,chunk)});
 }
 for (const [type,status] of [
  ["response.completed","completed"],["response.done",null],["response.failed","failed"],["error",null],
  ["response.output_text.delta",null],["response.created","queued"],["response.in_progress","in_progress"],
  ["response.incomplete","incomplete"],
 ]) {
  add(type,"",status);add("",type,status);add(type,type,status);
 }
 add("response.completed","response.done","completed");
 add("response.done","response.completed","completed");
 for (const status of [null,"completed","failed","incomplete","queued","in_progress"]) add("","",status);
 if(attempts)throw Error("network attempted");process.stdout.write("[\n"+rows.map(x=>JSON.stringify(x)).join(",\n")+"\n]\n");process.exit(0)
}
const {GrokCliExecutor}=await import(pathToFileURL(path.join(process.env.REF_ROOT,"open-sse/executors/grok-cli.js")));
const samples=[];
function add(id,model,raw){const e=new GrokCliExecutor();const want=e.transformRequest(model,JSON.parse(JSON.stringify(raw)),true,{connectionId:"offline-synthetic"});samples.push({id,model,raw,want});}
for(const m of ["grok-build","grok-4.5","grok-4.7","grok-4.5-low","grok-4.5-xhigh"])for(const [key,extras] of Object.entries({base:{},explicit:{reasoning:{summary:"detailed",effort:" max "},reasoning_effort:"low"},unknown:{reasoning_effort:"none",include:["fixture"]},conflicting:{reasoning_effort:"medium",reasoning:{effort:"xhigh"}},set:{stream:false,store:true,include:["reasoning.encrypted_content"],temperature:0.5,top_p:1,previous_response_id:"drop",safety_identifier:"drop"}}))add("reason/"+m+"/"+key,m,{model:m,input:"hello",...extras});
for(const [name,input] of Object.entries({emptyArray:[],blank:"\ufeff \t",str:"  text ",absent:null,system:[{type:"message",role:"system",content:"keep",internal_chat_message_metadata_passthrough:{hidden:true}},{type:"message",role:"developer",content:"also keep"}],references:["rs_stale","fc_stale","resp_stale","msg_stale","plain",{type:"item_reference",id:"x"},{type:"message",id:"msg_stale",content:"demo"},{type:"message",id:"thirdparty",content:"demo"}],reasoning:[{type:"reasoning",id:"rs_f807dcf6-105e-4e4d-ba83-6d9db23900d9",encrypted_content:"synthetic"},{type:"reasoning",id:"fc_f807dcf6-105e-4e4d-ba83-6d9db23900d9",encrypted_content:null},{type:"reasoning",id:"rs_bad",encrypted_content:"drop"}],custom:[{type:"custom_tool_call",id:"rs_call",name:" exec ",input:{z:"<&\u2028",b:3,2:true,1:null}},{type:"custom_tool_call_output",call_id:"rs_call",output:[{b:2,a:1}," done"]},{type:"function_call_output",call_id:"orphan",output:1}],ordinary:[{type:"function_call_output",call_id:"ahead",output:null},{type:"function_call",id:"fc_94ddfa74-e11a-46c4-9997-193e2171a7a1",call_id:"ahead",name:" op ",arguments:{"4294967295":0,"10":"\f","2":"\b","01":"🧪",nested:{b:"\\",a:"\""}},status:"completed"},{type:"function_call",name:"default",id:"natural"},{type:"function_call_output",id:"natural"}]}))add("input/"+name,"grok-build",input===null?{}:{input});
const tools=[{type:"function",function:{name:" echo ",parameters:{type:"object",properties:{s:{type:"string"}}},description:"sample"}},{type:"web_search",domain:"fixture.invalid"},{type:"custom",name:"free",description:"fixture"},{type:"unknown"},{name:"bare"},null,123];
for(const [i,choice] of [null,"auto","none",{type:"function",function:{name:" echo "}},{type:"custom",name:"free"},{type:"function",name:"absent"},{type:"web_search"},{type:"x_search"}].entries())add("tools/"+i,"grok-4.5",{input:"tools",tools,tool_choice:choice});
add("no-tools","grok-build",{input:"none",tools:[],tool_choice:"required"});add("invalid-tools","grok-build",{input:"none",tools:[{},false,{type:"invalid"}],tool_choice:"required"});
if(attempts)throw Error("network attempted");process.stdout.write("[\n"+samples.map(x=>JSON.stringify(x)).join(",\n")+"\n]\n");
