// node --experimental-vm-modules oracle.mjs /path/to/codeasier/9router > oracle.json
// Runs the immutable reference blobs in memory without a network loader, filesystem,
// timers, auth, or production data. Model rows, SSE and IDs below are synthetic.
import vm from 'node:vm';
import { execFileSync as git } from 'node:child_process';
const sha='39a793a282629ad8f1bfd6ce703e5dad26be700a', ref=process.argv[2];
if (!ref) throw Error('supply a local reference checkout');
const ctx=vm.createContext(Object.create(null));
const src=(file)=>git('git',['-C',ref,'show',sha+':open-sse/services/'+file],{encoding:'utf8'});
const route=new vm.SourceTextModule(src('traeRoutes.js'),{context:ctx});
const solo=new vm.SourceTextModule(src('traeSolo.js'),{context:ctx});
const stub=(key)=>new vm.SyntheticModule([key],function(){this.setExport(key,()=>{throw Error('I/O forbidden')})},{context:ctx});
const dependencies=new Map([['crypto',stub('default')],['../utils/proxyFetch.js',stub('proxyAwareFetch')],['./traeRoutes.js',route]]);
await solo.link(spec=>{if(!dependencies.has(spec))throw Error('unexpected import');return dependencies.get(spec)});
await solo.evaluate();
const s=solo.namespace;
const row=(id,name,extra={})=>({config_name:id,display_config:{display_name:name},...extra});
const ds=[
	[row('actual','ALIAS-ID'),row('no','skip',{use_remote_service:false}),row('x','',{usage:'title_generation'}),{},row('numeric-remote','-', {usage:'custom_model',use_remote_service:0})],
	[row('alias-id','secondary'),row('actual','last ignored'),row('glm-test','大模型',{usage:'chat_completion'})],
	undefined, [row('case','Name')], [row('CASE','later different case'),row('dotted','a.b'),row('italian','İ'),row('greek','ΑΣ'),row('sigma-inside','ΑΣ·Α')]
];
const dirs=ds.map(rs=>rs && {config_info_list:rs});
const by=new Map;
ds.forEach((rs,i)=>s.collectTraeModels(rs,s.TRAE_CHANNELS.cn[i],by));
const models=[...by.values()];
const sel=['alias-id',' actual ','\ufeffaCtUaL','\u0085actual','secondary','last ignored','大模型','CASE','later different case',' - ','numeric-remote','skip','x','', '  ','unknown-case','a.b','i','i\u0307','ας','ασ','ασ·α'];
const catalog=sel.map(q=>({query:q,expected:s.resolveWireTarget(models,q)}));
const probes=[
 ['', '[DONE]'],['error','[DONE]'],['output','bad'],['error','bad'],['','null'],['done','[]'],
 ['output',{}],['', {response:'ok',reasoning_content:'reason',finish_reason:'length'}],
 ['', {response:null}],['output',{response:123,reasoning_content:{}}],
 ['output',{tool_calls:[null,[],{id:'x',function_call:{name:'',arguments:'{}'}},{index:0,function:{name:'fn',arguments:'parts'}},{index:5,id:null,function_call:[],function:{name:'ignored'}},false]}],
 ['', {tool_calls:'bad'}],['done',{finish_reason:''}],['',{finish_reason:'stop',reasoning_content:'not emitted'}],
 ['token_usage', {prompt_tokens:0,completion_tokens:3,total_tokens:4,reasoning_tokens:0,cache_read_input_tokens:1,prompt_tokens_details:{cached_tokens:9}}],
 ['token_usage',{prompt_tokens:'5',completion_tokens:null,reasoning_tokens:'9',prompt_tokens_details:{cached_tokens:2}}],
 ['token_usage',{code:4008}],['error',{code:4008,response:'x',message:'synthetic-redact-me'}],
 ['unknown',{code:1000}],['',{code:999}],['output',{code:4001}],['',{code:4001,tool_calls:null}],
 ['done',{code:4001}],['error',{code:'4008'}],['error',{message:'synthetic-redact-me'}],
 ...[3004,4017,1005,2001,4001,4008,4011,4023,4027,4222,4100].map(code=>['',{code}])
];
const events=probes.map(([name,v])=>{
 const data=typeof v==='string'?v:JSON.stringify(v);
 let expected=s.decodeTraeEvent({event:name,data});
 if(expected.type==='error'){
  const {status,code}=s.classifyTraeFailure(expected);
  expected={type:'error',code,status}; // no upstream text (even if a test adds it)
 }
 return {name,data,expected};
});
const textBodies=[
	{messages:[{role:'user',content:' hello 👋 '}]},
	{model:'wrong',messages:[{role:'developer',content:'system'},{role:'assistant',content:'',name:'helper'}],reasoning_effort:'high',stream:false,session_id:'do-not-forward',temperature:0,tools:[]},
	{messages:[],reasoning_effort:'auto'}, {messages:[],reasoning_effort:'none'}, {messages:[],reasoning_effort:7}
].map(input=>{const target=s.resolveWireTarget(models,'ALIAS-ID');return {input,target,expected:s.prepareSoloBody(input,{wire:target,enterprise:false})}});
console.log(JSON.stringify({textBodies,sha,chat:s.TRAE_ROUTES.trae.chatBase+s.TRAE_CHAT_PATH,directory:s.TRAE_ROUTES.trae.chatBase+s.TRAE_MODELS_PATH,channels:s.TRAE_CHANNELS.cn,dirs,catalog,events},null,2));
