// Usage: node testdata/oracle.mjs /path/to/clean/pinned/9router > testdata/reference.json
// Offline: synthetic bodies only, no credentials or executor dispatch.
import {execFileSync} from 'node:child_process';
import {registerHooks} from 'node:module';
import {pathToFileURL} from 'node:url';
import {resolve} from 'node:path';
const root = resolve(process.argv[2]);
const ref = '39a793a282629ad8f1bfd6ce703e5dad26be700a';
const git = (...args) => execFileSync('git', ['-C',root,...args], {encoding:'utf8'}).trim();
if (git('rev-parse','HEAD') !== ref || git('status','--porcelain','--untracked-files=no')) throw Error('not a clean pinned reference');
const file = p => pathToFileURL(resolve(root,p)).href;
const converter = file('open-sse/translator/response/claude-to-openai.js');
// Registration is a global DB-backed handler side effect; the response function
// itself is untouched. Neither dispatch nor configuration storage is accessed.
registerHooks({resolve(s,ctx,next){return ctx.parentURL===converter && s==='../index.js' ? {url:'data:text/javascript,export function register(){}',shortCircuit:true} : next(s,ctx)}});
const {applyThinking} = await import(file('open-sse/translator/concerns/thinkingUnified.js'));
const {normalizeQuotaResponse} = await import(file('open-sse/executors/minimax-code.js'));
const {claudeToOpenAIResponse} = await import(converter);
const modelCases=[],quotaCases=[],streamCases=[];
for(const model of ['MiniMax-M3.1-Flash-Preview','MiniMax-M3','MiniMax-M2.7','MiniMax-M2.7-highspeed'])
for(const effort of ['none','minimal','low','medium','high','xhigh','max','auto'])
for(const display of ['', 'summarized']){
 const input={model,messages:[{role:'user', content:'fixture'}],max_tokens:64, ...(display?{thinking:{type:'adaptive',display}}:{})};
 const output=applyThinking('claude',model+'('+effort+')',structuredClone(input),'minimax-code');
 modelCases.push({model,effort,input,output});
}
for(const status of [200,401,402,403,429,503])
for(const raw of ['forbidden','INSUFFICIENT CREDIT','余额不足','{"error":{"message":"quota exhausted"}}','{"msg":"rate limited"}','']){
 const r=await normalizeQuotaResponse(new Response(raw,{status}));
 quotaCases.push({status,raw,mapped:r.status,rewritten:status!==r.status});
}
for(const [start,delta] of [[{input_tokens:10},{output_tokens:6}],[{input_tokens:5,cache_creation_input_tokens:4,cache_read_input_tokens:8},{output_tokens:3}],[{input_tokens:7,cache_read_input_tokens:2},{input_tokens:11,cache_read_input_tokens:3,output_tokens:4}],[{input_tokens:0},{output_tokens:0}]]){
 const frames=[{type:'message_start',message:{type:'message',id:'synthetic',model:'MiniMax-M3',usage:start}},{type:'message_delta',usage:delta},{type:'message_stop'}];
 const state={}; for(const f of frames)claudeToOpenAIResponse(f,state);
 const {prompt_tokens:prompt,total_tokens:total}=state.usage;
 streamCases.push({frames,prompt,total});
}
const show=rows=>'[\n'+rows.map(row=>'  '+JSON.stringify(row)).join(',\n')+'\n ]';
console.log('{\n "ref":'+JSON.stringify(ref)+',\n "modelCases":'+show(modelCases)+',\n "quotaCases":'+show(quotaCases)+',\n "streamCases":'+show(streamCases)+'\n}');
