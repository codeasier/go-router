// Reproduce this local text-flight oracle from blob-verified 9router
// build/v0.5.123-patch @ 39a793a282629ad8f1bfd6ce703e5dad26be700a.
// No credentials, fetch, network, device identity, account or model call.
import vm from 'node:vm';
import {createHash} from 'node:crypto';
import {readFileSync} from 'node:fs';
const base=process.argv[2];if(!base)throw Error('pass the extracted exact 9router source root');
const ctx=vm.createContext({TextEncoder,TextDecoder,ReadableStream,Response});
function mod(file,blob){
 const path=base+'/open-sse/services/'+file, b=readFileSync(path);
 if(createHash('sha1').update('blob '+b.length+'\0').update(b).digest('hex')!==blob)throw Error('wrong reference blob');
 return new vm.SourceTextModule(b.toString('utf8'),{context:ctx});
}
const routes=mod('traeRoutes.js','abce292cd1d32a23c87a2a0c32a876b6520b5360'), solo=mod('traeSolo.js','35a88f5649d2aae58f710a251c155292f01bef56');
const stub=(k,v)=>new vm.SyntheticModule([k],function(){this.setExport(k,v)},{context:ctx});
const deps=new Map([['./traeRoutes.js',routes],['crypto',stub('default',{randomUUID:()=> '00000000-0000-4000-8000-000000000000'})],['../utils/proxyFetch.js',stub('proxyAwareFetch',()=>{throw Error('no transport')})]]);
await solo.link(s=>{if(!deps.has(s))throw Error('unexpected import');return deps.get(s)});await solo.evaluate();
const f=solo.namespace, out=[];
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
