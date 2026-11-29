import assert from 'node:assert/strict';
import fs from 'node:fs';
import crypto from 'node:crypto';
import {cases} from './corpus.mjs';
const {handleChatCore}=await import('oracle:core');
const nop=()=>{}, log={line:nop,info:nop,error:nop,warn:nop,debug:nop};
// Check the exact public route without persisting a service address in this harness.
const endpointHash = 'b08e564f7ae851a1e3e3c742d4eba8b323e89af5a8112696f47ca66003dbaff2';
const rows=[], sessions={};
for (const v of cases()){
 let calls=0, capture;
 const k=v.connection==='conn-a'?'a':'b';const key='test-fixture-key-'+k;
 const headers=structuredClone(v.headers), input=structuredClone(v.input), rawBody=structuredClone(input);
 globalThis.__fixtureFetch=async(url,opts)=>{
   calls++; assert.equal(calls,1); const h=Object.fromEntries(new Headers(opts.headers));
   assert.equal(crypto.createHash('sha256').update(url).digest('hex'),endpointHash);assert.equal(opts.method,'POST');assert.equal(h.authorization,'Bearer '+key);
   assert(!h['x-arbitrary-client']);assert(!Object.values(h).includes('Bearer inert-client-marker'));assert(h['x-opencode-session']);
   sessions[v.name]=h['x-opencode-session'];if(v.relation){assert.match(h['x-opencode-session'],/^ses_[0-9a-f]{32}$/);h['x-opencode-session']='<generated:compare-relations>'}
   // Never store raw keys; only the fact and the selected fixture identity.
   h.authorization='Bearer <fixture-'+k+'>';
   capture={url,method:opts.method,headers:h,body:JSON.parse(opts.body)};
   let b=v.up.body;
   if(v.up.fixtureChunks){const bytes=new TextEncoder().encode(b);const cuts=[0,...v.up.fixtureChunks,bytes.length];b=new ReadableStream({start(s){for(let i=0;i<cuts.length-1;i++)s.enqueue(bytes.slice(cuts[i],cuts[i+1]));s.close()}});}
   return new Response(b,{status:v.up.status,headers:{'content-type':v.up.type}});
 };
 const res=await handleChatCore({body:input,modelInfo:{provider:'opencode-go',model:v.model},credentials:{apiKey:key,connectionId:v.connection},log,connectionId:v.connection,clientRawRequest:{endpoint:'/v1/chat/completions',body:rawBody,headers},sourceFormatOverride:'openai'});
 assert.equal(calls,1,v.name);assert(res.response,v.name);const text=await res.response.text(); const type=res.response.headers.get('content-type')??'';
 let response;
 if(type.includes('text/event-stream')){
   const fragments=text.split(/\r?\n/).filter(x=>x.startsWith('data:')).map(x=>x.slice(5).trim());
   const done=fragments.filter(x=>x==='[DONE]').length;
   assert.equal(done,1,v.name);assert.equal(fragments.at(-1),'[DONE]',v.name);
   response={type,events:fragments.slice(0,-1).map(x=>JSON.parse(x)),done,terminalRaw:text.slice(text.lastIndexOf('data: [DONE]'))};
 } else response={type,body:JSON.parse(text)};
 response.status=res.response.status;response.success=res.success;
 rows.push({lane:'opencode-go',...v,transport:capture,client:response});
}
function group(alias,names){for(const s of names)assert.equal(sessions[s],sessions[alias],alias+' = '+s)}
group('fallback-a1',['fallback-a2']);group('assistant-a1',['assistant-a2']);
assert.equal(new Set(['fallback-a1','fallback-b','assistant-a1','assistant-b'].map(k=>sessions[k])).size,4);
group('absent-stream-prefers-json',['body-v-header','seed-from-body','explicit-seed-conn-b']);
assert.equal(sessions['header-native-first'],'ses_native_sample');
const m=Object.fromEntries(rows.map(x=>[x.name,x])); const tools=x=>m[x+'/tools-schema-replay'].transport.body;
assert.equal(tools('deepseek-v4-flash').tools.length,2);assert.equal(tools('deepseek-v4-flash').tools[0].function.description,'first');assert.equal(tools('deepseek-v4-flash').response_format,undefined);
assert.equal(tools('kimi-k3').tools.length,3);assert.equal(tools('glm-5').tools.length,3);assert.equal(tools('kimi-k3').messages.find(z=>z.role==='assistant'&&z.tool_calls).reasoning_content,' ');
assert.equal(m['kimi-k3/request+json+tools'].client.body.choices[0].finish_reason,'tool_calls');assert.equal(m['kimi-k3/request+json+tools'].client.body.choices[0].message.reasoning_content,undefined);
assert.equal(m['kimi-k3/request+json+tools'].client.body.choices[1].message.reasoning_content,'preserve');
assert.equal(m['deepseek-tui-no-stream'].client.type.includes('application/json'),true);assert.equal(m['deepseek-tui-explicit-stream'].transport.body.stream,true);
assert.equal(m['absent-stream-prefers-sse'].client.type.includes('text/event-stream'),true);assert.equal(m['upstream-400'].client.status,400);assert(m['malformed-json'].client.status>=400);
const keys=rows.flatMap(r=>Object.keys(r.transport.headers));assert(!keys.includes('cookie'));
const clean={format:1,reference:'39a793a282629ad8f1bfd6ce703e5dad26be700a',comparison:'native OpenAI Chat provided by OpenCode Go; controlled upstream (not live, not candidate result)',generatedSessions:{same:[['fallback-a1','fallback-a2'],['assistant-a1','assistant-a2']],allDistinct:['fallback-a1','fallback-b','assistant-a1','assistant-b']},rows};
fs.writeFileSync(process.env.OUT,JSON.stringify(clean,null,2)+'\n');
if (process.env.ROUTE_CASES) {
 fs.writeFileSync(process.env.ROUTE_CASES, JSON.stringify({...clean, rows:rows.slice(0,57)},null,2)+'\n');
}
console.log(rows.length+' integrated vectors; clean sessions, selected-connection bearer and target verified');
