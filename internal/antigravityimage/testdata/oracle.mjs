// Run ONLY the pinned image adapter; both transport imports are replaced
// before loading dependencies. The captured executor cannot access a network.
import fs from 'node:fs';
import path from 'node:path';
import { pathToFileURL } from 'node:url';
import { registerHooks } from 'node:module';
import { createHash } from 'node:crypto';
const base=path.resolve(process.argv[2], 'open-sse/handlers/imageProviders');
const proof={'antigravity.js':'44d4072c688bd1f5c68588d5cd23ed52707ec60c','_base.js':'1df729017ea974d9b83eef693c1bf949cb85fda8'};
for(const [p,expected] of Object.entries(proof)){
 const b=fs.readFileSync(path.join(base,p));
 if(createHash('sha1').update('blob '+b.length+'\0').update(b).digest('hex')!==expected) throw Error('wrong pinned blob '+p);
}
const url=p=>pathToFileURL(path.join(base,p)).href;
registerHooks({resolve(id,ctx,next){
 if(ctx.parentURL===url('antigravity.js') && id==='../../executors/index.js')return {url:'data:text/javascript,export const getExecutor=()=>globalThis.fakeImageExecutor',shortCircuit:true};
 if(ctx.parentURL===url('_base.js') && id==='../../utils/proxyFetch.js')return {url:'data:text/javascript,export const proxyAwareFetch=()=>{throw Error("offline")}',shortCircuit:true};
 return next(id,ctx);
}});
const {default:adapter}=await import(url('antigravity.js'));
const model='gemini-3.1-flash-image', rows=[];
const images=JSON.parse(fs.readFileSync(new URL('pixels.json',import.meta.url)));
for(const size of [null,'1024x1024','1024x1792','1792x1024','1024x1536','1536x1024']){
 for(const ratio of [null,'3:2']){
  const input={model:'antigravity/'+model,prompt:'有光的山'};
  if(size) input.size=size;
  if(ratio){input.aspect_ratio=ratio;input.negative_prompt='fog';input.n=1;input.response_format='b64_json'}
  const picked=ratio?images:images.slice(0,1);
  const candidates=[{content:{role:'model',parts:[{text:'not exposed'},...picked.map(data=>({inlineData:{mimeType:'image/png',data}}))]},finishReason:'STOP'}];
  const frame=ratio?{response:{candidates}}:{candidates};
  let target,body;
  globalThis.fakeImageExecutor={execute:async q=>{if(q.stream!==false)throw Error('not synchronous');target=q.model;body=q.body;return {response:new Response(JSON.stringify(frame))}}};
  const raw=await adapter.executeViaExecutor(model,input,{});
  const normalized=adapter.normalize(raw,input.prompt);
  rows.push({input,target,body,frame,expected:normalized.data.map(x=>x.b64_json)});
 }
}
// Fixed source only looks at inline image bytes. It ignores adjacent thought
// text and never projects opaque continuation signatures onto the client.
for(const [label,textPart,imageMetadata] of [
 ['thought-text',{text:'do not expose fixture thought',thought:true},{}],
 ['signed-image',{text:'not exposed'},{thoughtSignature:'c3ludGhldGljLWZpeHR1cmUtc2ln'}],
 ['wrapped-thought-and-signature',{text:'do not expose fixture thought',thought:true,thoughtSignature:'dGV4dC1zaWc='},{thoughtSignature:'c3ludGhldGljLWZpeHR1cmUtc2ln'}],
]){
 const input={model:'antigravity/'+model,prompt:'final only'};
 const candidates=[{content:{role:'model',parts:[textPart,{inlineData:{mimeType:'image/png',data:images[0]},...imageMetadata}]},finishReason:'STOP'}];
 const frame=label.startsWith('wrapped-')?{response:{candidates}}:{candidates};
 let target,body;
 globalThis.fakeImageExecutor={execute:async q=>{if(q.stream!==false)throw Error('not synchronous');target=q.model;body=q.body;return {response:new Response(JSON.stringify(frame))}}};
 const raw=await adapter.executeViaExecutor(model,input,{});
 const normalized=adapter.normalize(raw,input.prompt);
 rows.push({input,target,body,frame,expected:normalized.data.map(x=>x.b64_json),label});
}
// This records the unmodified adapter's behavior, even when it emits hidden
// PNG bytes. The Go test's separately declared visible result is a safety
// policy, not something we attribute to the pinned upstream.
for(const [label,wrapped,flags] of [
 ['explicit-not-thought',false,[false]],
 ['bare-hidden-before-final',false,[true,undefined]],
 ['wrapped-hidden-before-final',true,[true,false]],
 ['bare-hidden-only',false,[true]],
 ['wrapped-hidden-only',true,[true]],
]){
 const input={model:'antigravity/'+model,prompt:'visible pixels only'};
 const parts=flags.map((thought,i)=>({
  ...(thought===undefined?{}:{thought}),thoughtSignature:'c3ludGhldGljLWZpeHR1cmUtc2ln',
  inlineData:{mimeType:'image/png',data:images[i]},
 }));
 const candidates=[{content:{role:'model',parts},finishReason:'STOP'}];
 const frame=wrapped?{response:{candidates}}:{candidates};
 let target,body;
 globalThis.fakeImageExecutor={execute:async q=>{if(q.stream!==false)throw Error('not synchronous');target=q.model;body=q.body;return {response:new Response(JSON.stringify(frame))}}};
 const raw=await adapter.executeViaExecutor(model,input,{});
 const normalized=adapter.normalize(raw,input.prompt);
 rows.push({input,target,body,frame,expected:normalized.data.map(x=>x.b64_json),label,visibility:flags.map(x=>x!==true)});
}
// The original adapter flattens four aliases in fixed field order, even
// when fields arrive in a different JSON property order.
const b64=fs.readFileSync(new URL('reference.b64',import.meta.url),'utf8').trim();
const uri=data=>'data:image/png;base64,'+data;
for(const [label,fields] of [
 ['refs-data-uri',{reference_images:[uri(images[0]),uri(images[1])]}],
 ['refs-single-raw',{reference_image:b64}],
 ['refs-all-fields',{image:uri(images[1]),reference_image:{b64_json:b64},images:[uri(images[1])],reference_images:uri(images[0])}],
]){
 const input={model:'antigravity/'+model,prompt:'reference is before text',aspect_ratio:'16:9',negative_prompt:'blur',...fields};
 const frame={candidates:[{content:{role:'model',parts:[{inlineData:{mimeType:'image/png',data:images[0]}}]},finishReason:'STOP'}]};
 let target,body;
 globalThis.fakeImageExecutor={execute:async q=>{if(q.stream!==false)throw Error('not synchronous');target=q.model;body=q.body;return {response:new Response(JSON.stringify(frame))}}};
 const raw=await adapter.executeViaExecutor(model,input,{});
 const normalized=adapter.normalize(raw,input.prompt);
 rows.push({input,target,body,frame,expected:normalized.data.map(x=>x.b64_json),label});
}
process.stdout.write(JSON.stringify(rows,null,2)+'\n');
