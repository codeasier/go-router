// Offline only. Usage: node testdata/generate.mjs /path/to/pinned/9router
import { createHash } from 'node:crypto';
import { readFileSync } from 'node:fs';
import { resolve, join } from 'node:path';
import { pathToFileURL } from 'node:url';
const base=resolve(process.argv[2]), src='open-sse/services/traeSolo.js', route='open-sse/services/traeRoutes.js';
function blob(path) {const data=readFileSync(join(base,path));return createHash('sha1').update('blob '+data.length+'\0').update(data).digest('hex')}
if(blob(src)!=='35a88f5649d2aae58f710a251c155292f01bef56'||blob(route)!=='abce292cd1d32a23c87a2a0c32a876b6520b5360') throw Error('not the pinned upstream sources');
globalThis.fetch=async()=>{throw Error('network prohibited');};
const ref=await import(pathToFileURL(join(base,src)));
const p=ref.traeRoute('trae-enterprise'), channels=ref.TRAE_CHANNELS[p.region];
const rows=[
 [ {config_name:"alpha",display_config:{display_name:"Blue"}}, {config_name:"alias-only",display_config:{display_name:"BETA"}}, {config_name:"local",use_remote_service:false},{config_name:"bad",usage:"title"},{} ],
 [ {config_name:"alpha",display_config:{display_name:"later"}},{config_name:"beta",usage:"custom_model",display_config:{display_name:"-"}},{config_name:"ALPHA",usage:"chat_completion"} ],
 [],[{config_name:"plain",display_config:{display_name:""}}],[{config_name:"coder",usage:"chat_completion"},
   {config_name:"İ",display_config:{display_name:"Turkish"}}, {config_name:"ΑΣ",display_config:{display_name:"Greek"}},
   {config_name:"sigma-medial",display_config:{display_name:"ΑΣ·Α"}},
   {config_name:"sigma-final-mark",display_config:{display_name:"ΆΣ́"}}] ];
const byID=new Map();channels.forEach((ch,i)=>ref.collectTraeModels(rows[i],ch,byID));
const models=[...byID.values()];
const requested=["alpha","  BLUE ","beta","BETA","alias-only","ALPHA","later","missing","plain","coder","local","bad","","   ","\uFEFFBlue\uFEFF",
 "i","i\u0307","İ","ας","ασ","ΑΣ","ασ·α","ας·α","άς́","άσ́","σ","ς"];
const plans=requested.map(model=>{
 const resolved=ref.resolveWireTarget(models,model);
 const b=ref.prepareSoloBody({session_id:"caller-field-must-not-win"}, {enterprise:true,wire:resolved});
 if(!/^[a-f0-9]{8}-[a-f0-9]{4}-4[a-f0-9]{3}-[89ab][a-f0-9]{3}-[a-f0-9]{12}$/.test(b.session_id)) throw Error('bad upstream session');
 return {requested:model, model:b.model, config_name:b.config_name,function:b.function,stream:b.stream};
});
const fixtures=[];
function event(name,data) {
 if(typeof data!=="string") data=JSON.stringify(data);
 const d=ref.decodeTraeEvent({event:name,data});
 // Compare only decoded semantics in scope. Error text is deliberately not forwarded.
 if(d.type==="error") { d.status=ref.classifyTraeFailure(d).status; delete d.message; }
 fixtures.push({name,data,result:d});
}
for(const n of [4222,4008,4011,4017,3004,1005,4001,4023,4027,2001,9999,4008.5]){event('error',{code:n,message:'do not forward'});event('',{code:n});}
for(const name of ['error','token_usage','done','output','','message']){
 for(const body of [{code:4222},{code:4222,response:null},{code:4222,tool_calls:null},[],null,'[DONE]','not JSON'])event(name,body);
}
event('token_usage',{prompt_tokens:33,completion_tokens:0,total_tokens:33,reasoning_tokens:3,cache_read_input_tokens:2,prompt_tokens_details:{cached_tokens:55}});
event('token_usage',{prompt_tokens:false,completion_tokens:null,total_tokens:"5",reasoning_tokens:"",prompt_tokens_details:{cached_tokens:3}});
event('',{response:"Hi",reasoning_content:"thinking",tool_calls:[null,{}, {id:"",function_call:{name:"f",arguments:"{"},function:{name:"wrong"}},{index:2,id:"tool-id",function:{arguments:"}"}}]});
event('',{finish_reason:"length"});event('done',{finish_reason:""});event('done',{finish_reason:"tool_calls"});
event('output',{response:"",finish_reason:"stop"});event('',{finish_reason:"stop",tool_calls:[]});event('',{reasoning_content:"x"});event('error',{code:"4222"});
// Arrays are object-valued in JavaScript. They preserve an input slot
// even with no properties; array-valued function_call suppresses the alias.
event('output',{tool_calls:[[],{id:"a"},{function_call:[],function:{name:"SHOULD_NOT_SURFACE"}}]});
event('',{tool_calls:[null,0,"",[],{index:19,id:"explicit",function_call:null,function:{name:"alias"}},[],{function:[]}]});
event('output',{tool_calls:[{function_call:{},function:{name:"SHOULD_NOT_SURFACE"}},
 {function_call:0,function:{name:"alias"}},{function_call:[1],function:{arguments:"SHOULD_NOT_SURFACE"}}]});
const bodies=[];
for(const r of ["auto","none","","low","high","CUSTOM"]){
 for(const useTools of [false,true]){
  const model=useTools?"blue":"no-directory-match";
  const input={model,session_id:"caller-value",stream:false,temperature:0,reasoning_effort:r,
    messages:useTools?[{role:"developer",content:"test"},{role:"user",content:[{type:"text",text:"hello"}]}]:[],
    tools:useTools?[{type:"function",function:{name:"example",parameters:{type:"object",properties:{p:{type:"string",required:true}}}}}]:[]};
  const b=ref.prepareSoloBody(input,{wire:ref.resolveWireTarget(models,model),enterprise:true});
  delete b.session_id;
  bodies.push({model,reasoning:r,messages:b.messages,tools:b.tools||[],expected:b});
 }
}
console.log(JSON.stringify({bodies,chat:p.chatBase+ref.TRAE_CHAT_PATH,directory:p.chatBase+ref.TRAE_MODELS_PATH,channels,rows,models,plans,events:fixtures},null,2));
