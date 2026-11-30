// Reproduce this local text-flight oracle from blob-verified 9router
// build/v0.5.123-patch @ 39a793a282629ad8f1bfd6ce703e5dad26be700a.
// No real credentials, network, device identity, account or model call.
import vm from 'node:vm';
import {createHash} from 'node:crypto';
import {readFileSync} from 'node:fs';
const base=process.argv[2];if(!base)throw Error('pass the extracted exact 9router source root');
const ctx=vm.createContext({TextEncoder,TextDecoder,ReadableStream,Response,AbortSignal});
function mod(file,blob,dir='services'){
 const path=base+'/open-sse/'+dir+'/'+file, b=readFileSync(path);
 if(createHash('sha1').update('blob '+b.length+'\0').update(b).digest('hex')!==blob)throw Error('wrong reference blob');
 return new vm.SourceTextModule(b.toString('utf8'),{context:ctx});
}
const routes=mod('traeRoutes.js','abce292cd1d32a23c87a2a0c32a876b6520b5360'), solo=mod('traeSolo.js','35a88f5649d2aae58f710a251c155292f01bef56');
const stub=(k,v)=>new vm.SyntheticModule([k],function(){this.setExport(k,v)},{context:ctx});
const deps=new Map([['./traeRoutes.js',routes],['crypto',stub('default',{randomUUID:()=> '00000000-0000-4000-8000-000000000000'})],['../utils/proxyFetch.js',stub('proxyAwareFetch',()=>{throw Error('no transport')})]]);
await solo.link(s=>{if(!deps.has(s))throw Error('unexpected import');return deps.get(s)});await solo.evaluate();
const f=solo.namespace, out=[];
// Fixed SSE boundary vectors: a UTF-8 BOM at the start, never in midstream.
// Run the same preflight/error classification, bridge and aggregation used
// by TraeSoloExecutor; no provider HTTP or supplier identity executes.
if (process.argv[3] === 'bom') {
 const enc=new TextEncoder();
 const blank='\r\n\r\n', prefix='\uFEFF';
 const first='data: {"response":"first","reasoning_content":"R"}'+blank;
 const usage='event: token_usage\r\ndata: {"prompt_tokens":0,"completion_tokens":3}'+blank;
 const done='event: done\r\ndata: {"finish_reason":"stop"}'+blank;
 const fail='event: error\r\ndata: {"code":4017,"response":null,"message":"fixture-private-error"}'+blank;
 const frames=[
  ['first-data',prefix+first+done],
  ['first-usage',prefix+usage+first+done],
  ['named-leading-error',prefix+fail+done],
  ['midstream-bom',first+prefix+usage+done],
 ];
 const channel=f.TRAE_CHANNELS.cn[1], wireModel='pinned-config';
 const catalog=[]; const ids=new Map();
 f.collectTraeModels([{config_name:wireModel,display_config:{display_name:'m1'}}],channel,ids);
 catalog.push(...ids.values());
 for (const lane of ['trae','trae-enterprise']) for (const stream of [false,true]) {
  const req={model:'m1',messages:[{role:'user',content:'hello'}],stream};
  const route=f.traeRoute(lane);
  const envelope=f.prepareSoloBody(req,{wire:f.resolveWireTarget(catalog,req.model),enterprise:route.enterprise});
  if(envelope.session_id)envelope.session_id='uuidv4';
  for (const [name,wire] of frames) {
   const opened=await f.separateLeadingTraeFailure(new Response(enc.encode(wire)));
   const vector={name,lane,req,wire,channel,endpoint:route.chatBase+f.TRAE_CHAT_PATH,envelope};
   if(opened.failure) {
    out.push({...vector,status:f.classifyTraeFailure(opened.failure).status});
    continue;
   }
   const framed=await f.bridgeTraeStream(opened.stream,envelope.model).text();
   if(!framed.endsWith('data: [DONE]\n\n'))throw Error('missing reference terminal');
   const norm=({id,created,...rest})=>rest;
   const expected=stream?framed.split('\n').filter(line=>line.startsWith('data: {')).map(line=>norm(JSON.parse(line.slice(6))))
      :[norm(f.aggregateChatCompletion(framed,envelope.model).completion)];
   out.push({...vector,status:200,expected});
  }
 }
 console.log("[\n"+out.map(v=>JSON.stringify(v)).join(",\n")+"\n]");
 process.exit(0);
}

// Optional fixed directory oracle, independent of the default text vectors.
if (process.argv[3] === 'catalog') {
 const r=(id,name,usage='',remote=null)=>({id,name,usage,remote});
 const lists=[
  [r('first','collision'),r('first','ignored'),r('filter-a','skip-remote','',false),r('filter-b','skip-usage','title_generation')],
  [r('m2','collision','chat_completion'),r('first','later'),r('case','alias-lower')],
  [r('COLLISION','id-priority','custom_model'),r('CASE','alias-upper')],
  [r('fourth','mixed'),r('fifth','MIXED')],
  [r('last','-', '',true),r('last-alias','fifth-channel')]
 ];
 const pages=lists.map((rows,i)=>({channel:f.TRAE_CHANNELS.cn[i],rows}));
 const models=new Map();
 for (const {channel,rows} of pages) {
  f.collectTraeModels(rows.map(({id,name,usage,remote})=>({
   config_name:id,display_config:{display_name:name},usage,
   ...(remote===null?{}:{use_remote_service:remote}),
  })),channel,models);
 }
 const queries=['COLLISION','id-priority','case','alias-upper','mixed','first','ignored','later','m2','skip-remote','skip-usage','last','fifth-channel','unknown'];
 // Bind the exact executor to pure fixture dependencies. Neither discovery
 // nor proprietary credential/identity projection executes in this oracle.
 const exec=mod('trae.js','b540b18546b4305c49eac91de16b8d2b31685d45','executors');
 let reads=0;
 const service={...f,loadTraeCatalog:async()=>{reads++;return [...models.values()]},
  buildTraeChatHeaders:()=>({}),redactTraeHeaders:()=>({})};
 const fakeServices=new vm.SyntheticModule(Object.keys(service),function(){
  for(const k of Object.keys(service))this.setExport(k,service[k]);
 },{context:ctx});
 const execDeps=new Map([
  ['../services/traeSolo.js',fakeServices],
  ['../utils/proxyFetch.js',deps.get('../utils/proxyFetch.js')],
  ['./base.js',stub('BaseExecutor',class{constructor(provider){this.provider=provider}})],
  ['../config/providers.js',stub('PROVIDERS',{})]
 ]);
 await exec.link(s=>{if(!execDeps.has(s))throw Error('unexpected executor import');return execDeps.get(s)});
 await exec.evaluate();
 const probes=[];
 for(const query of queries) {
  const target=f.resolveWireTarget([...models.values()],query), expected={};
  for(const lane of ['trae','trae-enterprise']) for(const stream of [false,true]) {
   const route=f.traeRoute(lane);
   let posts=0;reads=0;
   const executor=new exec.namespace.TraeSoloExecutor(lane,async(url,options)=>{
    posts++;
    if(url!==route.chatBase+f.TRAE_CHAT_PATH||options.method!=='POST')throw Error('unexpected fixture POST');
    const wire=JSON.parse(options.body);
    if(wire.model!==target.configName||wire.config_name!==target.configName||wire.function!==target.function)throw Error('wrong loaded catalog target');
    return new Response('event: output\ndata: {"response":"yes","reasoning_content":"think"}\n\nevent: token_usage\ndata: {"completion_tokens":2,"prompt_tokens":0}\n\nevent: done\ndata: {}\n\n',{headers:{'Content-Type':'text/event-stream'}});
   });
   const {response}=await executor.execute({model:query,body:{model:query,messages:[{role:'user',content:'hi'}]},stream,credentials:{accessToken:'fixture-marker'}});
   if(response.status!==200||posts!==1||reads!==1)throw Error('reference fixture failed');
   const labels=stream?(await response.text()).split('\n').filter(v=>v.startsWith('data: {')).map(v=>JSON.parse(v.slice(6)).model):[(await response.json()).model];
   const k=stream?'sseModels':'jsonModels';
   if(expected[k]!==undefined&&JSON.stringify(expected[k])!==JSON.stringify(labels))throw Error('unexpected difference between lanes');
   expected[k]=labels;
  }
  probes.push({query,...target,...expected});
 }
 console.log(JSON.stringify({ttlMillis:f.TRAE_CATALOG_TTL_MS,pages:pages.reverse(),probes},null,2));
 process.exit(0);
}
const hardTerminal='event: output\ndata: {"response":"partial","reasoning_content":"R"}\n\nevent: token_usage\ndata: {"completion_tokens":0,"total_tokens":0}\n\nevent: done\ndata: {"finish_reason":"network_error"}\n\n';
for(const lane of ['trae','trae-enterprise']) for(const [name,stream,wire] of [
 ['json',false,'event: output\ndata: {"reasoning_content":"A","response":"B"}\n\nevent: output\ndata: {"response":"C"}\n\nevent: token_usage\ndata: {"prompt_tokens":0,"completion_tokens":2,"cache_read_input_tokens":1}\n\nevent: done\ndata: {"finish_reason":"length"}\n\n'],
 ['stream',true,'event: output\r\ndata: {"response":"text"}\r\n\r\nevent: token_usage\r\ndata: {"reasoning_tokens":0}\r\n\r\ndata: [DONE]\r\n\r\n'],
 ['empty-known-usage',false,'event: token_usage\ndata: {}\n\nevent: done\ndata: {}\n\n'],
 ['network-error-json',false,hardTerminal],
 ['network-error-sse',true,hardTerminal],
 ['unknown-usage',true,'event: output\ndata: {"reasoning_content":"R"}\n\nevent: done\ndata: {}\n\n']
]){
 const req={model:'m1',stream,messages:[{role:'developer',content:'context'},{role:'user',name:'fixture',content:'问'}],reasoning_effort:'high'};
 const route=f.traeRoute(lane), envelope=f.prepareSoloBody(req,{wire:f.resolveWireTarget([],req.model),enterprise:route.enterprise});
 if(envelope.session_id)envelope.session_id='uuidv4';
 const source=new ReadableStream({start(c){c.enqueue(new TextEncoder().encode(wire));c.close()}});
 const framed=await f.bridgeTraeStream(source,envelope.model).text();
 const norm=({id,created,...rest})=>rest;
 const expected=stream?framed.split('\n').filter(v=>v.startsWith('data: {')).map(v=>norm(JSON.parse(v.slice(6)))):[norm(f.aggregateChatCompletion(framed,envelope.model).completion)];
 out.push({name,lane,req,wire,endpoint:route.chatBase+f.TRAE_CHAT_PATH,envelope,expected});
}
console.log(JSON.stringify(out,null,2));
