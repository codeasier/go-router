// Optional maintainer oracle, offline. Node 24+, clean pinned local checkout.
// Prints JSONL to stdout. No 9router source is vendored; CI reads the fixture.
import { execFileSync } from 'node:child_process';
import { registerHooks } from 'node:module';
import { pathToFileURL } from 'node:url';
import { resolve } from 'node:path';
import { runInNewContext } from 'node:vm';
const pin = '39a793a282629ad8f1bfd6ce703e5dad26be700a';
if (!process.argv[2]) throw Error('supply the path to the existing pinned 9router checkout');
const root=resolve(process.argv[2]);
const git=(...args)=>execFileSync('git',['-C',root,...args],{encoding:'utf8'});
if (git('rev-parse','HEAD').trim()!==pin || git('status','--porcelain','--','open-sse','src/sse/handlers/embeddings.js').trim()) throw Error('dirty or unpinned reference');
const url=(path)=>pathToFileURL(resolve(root,path)).href;
const coreURL=url('open-sse/handlers/embeddingsCore.js');
// The success-path transform needs neither a real executor nor token refresh;
// abort the replay if a fixture ever starts depending on either for a retry.
registerHooks({
  resolve(specifier,context,next){
    if(context.parentURL===coreURL){
      const replacement = {
        '../executors/index.js': 'export const getExecutor=()=>({noAuth:true})',
        '../services/tokenRefresh.js': 'export const refreshWithRetry=()=>{throw Error("unexpected refresh")}'
      }[specifier];
      if(replacement) return {url:'data:text/javascript,'+encodeURIComponent(replacement),shortCircuit:true};
    }
    return next(specifier,context);
  }
});
const {handleEmbeddingsCore}=await import(coreURL);
const usageSrc=git('show',pin+':src/sse/handlers/embeddings.js');
const start=usageSrc.indexOf('function exactEmbeddingUsage('),end=usageSrc.indexOf('\n}',start);
if(start<0||end<start) throw Error('reference usage function not found');
const exact=runInNewContext('('+usageSrc.slice(start,end+2)+')');
const base={model:'custom-embedding-demo/alias',input:'hello'};
const examples=[
 ['text',{}],['batch',{input:['a','b']}],['unicode',{input:'你好🐈 &<>',model:'other/name'}],
 ['tokens',{input:[10,12]}],['token-batches',{input:[[1],[2,3]]}],['empty-array',{input:[]}],
 ['whitespace-input',{input:' '}],['empty-text',{input:''}],['null-input',{input:null}],
 ['false-input',{input:false}],['object-input',{input:{}}],['missing-input',{input:undefined}],
 ['base64',{encoding_format:'base64'}],['default-null',{encoding_format:null}],
 ['default-empty',{encoding_format:''}],['default-zero',{encoding_format:0}],
 ['extension-stripping',{input_type:'query',user:'u',api_key:'not-forwarded',providerSpecificData:{foo:1},stream:true}],
 ...[1,1.5,0,-1,true,false,null,'',' 1024 ','1e2','0x10','0o10','0B11','1_000','NaN','1e400','\uFEFF5\u00A0','\u00856','0x+f',{},[],[128],[[['128']]],[true],[1,2],{toString:'bad'},[{}, {toString:1}]].map((dimensions,i)=>['dimensions-'+i,{dimensions}])
];
const server={object:'list',model:'upstream-embed',data:[{object:'embedding',embedding:[.125,-.25],index:0}],extra:{untouched:true}};
let reply=server, sent;
globalThis.fetch=async (where,opts)=>{
  if(where!=='https://example.invalid/v1/embeddings'||opts.method!=='POST') throw Error('unexpected request');
  sent=JSON.parse(opts.body);
  return Response.json(reply);
};
const run=async(body)=>handleEmbeddingsCore({body,modelInfo:{provider:'custom-embedding-demo',model:'upstream-embed'},credentials:{providerSpecificData:{baseUrl:'https://example.invalid/v1'}}});
const out=(v)=>console.log(JSON.stringify(v));
for(const [name,extra] of examples){
  sent=undefined;
  const input={...base,...extra}, result=await run(input);
  if(result.success!==Boolean(sent)) throw Error(name+': inconsistent');
  out({kind:'request',name,input,upstream:sent??null,status:result.success?200:result.status});
}
const uses=[
 undefined,null,{},[],true,12,
 {prompt_tokens:4,total_tokens:4},{input_tokens:6,total_tokens:6},
 {prompt_tokens:null,input_tokens:6,total_tokens:6},{prompt_tokens:0,input_tokens:4,total_tokens:4},
 {prompt_tokens:4,input_tokens:9,total_tokens:4},{prompt_tokens:4,total_tokens:4,completion_tokens:null,output_tokens:0},
 {prompt_tokens:4,total_tokens:4,completion_tokens:0,output_tokens:2},
 {prompt_tokens:4,total_tokens:4,completion_tokens:1},{prompt_tokens:4,total_tokens:4,output_tokens:1},
 {prompt_tokens:4,total_tokens:4,completion_tokens:'0'},{prompt_tokens:4,total_tokens:4,estimated:true},
 {prompt_tokens:4,total_tokens:4,estimated:false},{prompt_tokens:4,total_tokens:4,estimated:'true'},
 {prompt_tokens:'4',total_tokens:4},{prompt_tokens:4,total_tokens:'4'},{prompt_tokens:0,total_tokens:0},
 {prompt_tokens:-4,total_tokens:-4},{prompt_tokens:4.25,total_tokens:4.25},{prompt_tokens:4,total_tokens:5},
 {prompt_tokens:Number.MAX_SAFE_INTEGER,total_tokens:Number.MAX_SAFE_INTEGER},{prompt_tokens:2**53,total_tokens:2**53},
 {PROMPT_TOKENS:4,total_tokens:4},{prompt_tokens:9},{foo:'unknown'}];
for (const [i,usage] of uses.entries()){
  reply={...server,usage};
  if(i%2) reply.data=[{index:5,embedding:'AQID',custom:'field'}];
  const result=await run(base);
  if(!result.success)throw Error('unexpected failure');
  out({kind:'response',name:'response-'+i,input:reply,upstream:await result.response.json(),usage:exact(result.usage)});
}
