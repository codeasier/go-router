// Run against codeasier/9router @ 39a793a282629ad8f1bfd6ce703e5dad26be700a
// with its dependencies and @/ alias available. No provider/network operations:
// Only the pure request-building methods are invoked; no fetch and no real key.
import {pathToFileURL} from 'node:url';
import {resolve} from 'node:path';
import assert from 'node:assert/strict';
const source = resolve(process.argv[2]);
const load = f => import(pathToFileURL(resolve(source, f)));
const {resolveChatRouting} = await load('open-sse/services/modelOverrides.js');
const {translateRequest,translateResponse,initState} = await load('open-sse/translator/index.js');
const {DefaultExecutor} = await load('open-sse/executors/default.js');
const {translateNonStreamingResponse} = await load('open-sse/handlers/chatCore/nonStreamingHandler.js');
const {addBufferToUsage,filterUsageForFormat} = await load('open-sse/utils/usageTracking.js');
const src='openai-responses', dst='openai',provider='xai',model='grok-4.7';
const credentials={apiKey:'fixture-only-key'};
const route=resolveChatRouting({provider,model,sourceFormat:src,credentials});
assert.equal(route.targetFormat,dst);assert.equal(route.useTransport,null);
const requests=[];
for(const [accept,extras] of [
 ['application/json',{input:'Hello 世界',stream:false}],
 ['text/event-stream',{input:'hello',stream:true,instructions:'Operator text',store:false,max_output_tokens:64}],
 ['application/json',{input:[{role:'developer',content:'be brief'},{type:'message',role:'user',content:[{type:'input_text',text:'hi'}]}]}],
 ['', {input:'    ',stream:true}],
 ['application/json',{input:[{role:'user',content:'hello'},{role:'assistant',content:[{type:'output_text',text:'hi'}]},{role:'user',content:'again'}],stream:false}],
 ['application/json',{input:[],stream:false}]
]){
 const input={model:provider+'/'+model,...extras};
 const stream=extras.stream??(!accept.includes('application/json') || accept.includes('text/event-stream'));
 const body=translateRequest(src,dst,model,structuredClone(input),stream,credentials,provider,null,[],'fixture',null);body.model=model;
 const ex=new DefaultExecutor(provider);
 const url=ex.buildUrl(model,stream,0,credentials);
 const projected=ex.transformRequest(model,body,stream,credentials);
 const h=new Headers(ex.buildHeaders(credentials,stream,url,model,projected));
 assert.equal(h.get('authorization'),'Bearer fixture-only-key');
 const capture={url,method:'POST',wireAccept:h.get('accept')??'*/*',body:projected};
 assert.equal(capture.url,'https://api.x.ai/v1/chat/completions');requests.push({input,accept,...capture});
}
const json=[];
for(const [text,extra,finish,usage] of [
 ['answer',{},'stop',{prompt_tokens:7,completion_tokens:3,total_tokens:10}],
 ['answer',{reasoning_content:'summary'},'length',{}],
 ['',{},'stop',null],
]){
 const input={id:'chatcmpl-fixture',created:1700000000,object:'chat.completion',model,choices:[{index:0,message:{role:'assistant',content:text,...extra},finish_reason:finish}],usage};
 const output=translateNonStreamingResponse(input,dst,src);
 output.usage=filterUsageForFormat(addBufferToUsage(output.usage),src);
 json.push({input,output});
}
const streams=[];
for(const hasUsage of [false,true]){
 const mk=(delta,finish_reason=null)=>({id:'chatcmpl-fixture',object:'chat.completion.chunk',model,choices:[{index:0,delta,finish_reason}]});
 const chunks=[mk({role:'assistant'}),mk({content:'Hel'}),mk({content:'lo!'}),mk({},'stop')];
 if(hasUsage)chunks.push({id:'chatcmpl-fixture',object:'chat.completion.chunk',choices:[],usage:{prompt_tokens:9,completion_tokens:3,total_tokens:12,prompt_tokens_details:{cached_tokens:2}}});
 const state=initState(src);state.created=1700000000;state.targetFormat=dst;
 const events=chunks.flatMap(c=>translateResponse(dst,src,c,state));events.push(...translateResponse(dst,src,null,state));
 streams.push({chunks,events});
}
console.log(JSON.stringify({requests,json,streams},null,2));
