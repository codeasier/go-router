// Execute the pinned, actual pure turn/input methods and session selector
// with checked source and no executor, credentials, device registration or I/O.
import assert from "node:assert/strict";
import { createHash } from "node:crypto";
import { readFileSync } from "node:fs";
import { resolve } from "node:path";
import { pathToFileURL } from "node:url";
import { runInNewContext } from "node:vm";

const root = resolve(process.argv[2]);
function checked(p, expected) {
  const b = readFileSync(resolve(root,p));
  assert.equal(createHash("sha256").update(b).digest("hex"),expected,"wrong reference");
  return b.toString();
}
const source = checked("open-sse/executors/grok-cli.js","d32ba22b14ba6c08f51b7ea287af367e929b950222d8d3341c27135f82601418");
checked("open-sse/utils/sessionManager.js","4ed58ba7841e25d3d8a33e717b104565dd14fe95dcedc29a3d77d239cbae4f00");
checked("open-sse/config/runtimeConfig.js","9ee5cc706a341f2a2e81f52d1eb4f6b89679b1379d621802b58b359a813fcdea");
const { MEMORY_CONFIG }=await import(pathToFileURL(resolve(root,"open-sse/config/runtimeConfig.js")));
const { resolveSessionId, clearSessionStore }=await import(pathToFileURL(resolve(root,"open-sse/utils/sessionManager.js")));
const chunk=(a,b)=>{
  const start=source.indexOf(a), end=source.indexOf(b,start+a.length);
  assert(start>=0 && end>start);
  return source.slice(start,end).replaceAll("export function","function");
};
let clock=0;
const orig=runInNewContext(
  chunk("const SERVER_ID_PATTERN","// Hosted tool types")+
  chunk("const GROK_CLI_TURN_STORE_MAX","export function normalizeGrokCliEffort")+
  chunk("export function resolveGrokCliSessionId","/**\n * Flatten Chat Completions tool")+
  "({countGrokCliUserTurns,resolveGrokCliTurnIdx,_resetGrokCliTurnStore,_getGrokCliTurnStoreSize,resolveGrokCliSessionId,normalizeGrokCliInput,stripStoredItemReferences});",
  {MEMORY_CONFIG, Date:{now:()=>clock},resolveSessionId}
);
const user=content=>({type:"message",role:"user",content});
const assistant=content=>({type:"message",role:"assistant",content});
const model="grok-build";
const thread="same-thread";
const rows=[];
const ttl=MEMORY_CONFIG.sessionTtlMs;
assert.equal(ttl,2*60*60*1000);
for (const [name, at, input, expected] of [
  ["first",0,[user("a")],1],
  ["delta",1,[user("b")],2],
  ["full-history",2,[user("a"),assistant("reply"),user("b"),user("c"),user("d"),user("e")],5],
  ["delta-after-full",3,[user("f")],6],
  ["inclusive-ttl",3+ttl,[user("g")],7],
  ["expired",4+ttl+ttl,[user("h")],1],
  ["after-filter",5+ttl+ttl,[{type:"item_reference",role:"user",id:"resp_ignore"},{type:"reasoning",role:"user",id:"rs_invalid"},assistant("answer"),{role:"user",content:"one"}],2],
]){
  clock=at;
  const native=structuredClone(input);
  const transformed={input:native};
  orig.normalizeGrokCliInput(transformed);
  orig.stripStoredItemReferences(transformed);
  const count=orig.countGrokCliUserTurns(transformed.input);
  const got=orig.resolveGrokCliTurnIdx(thread,transformed.input,{});
  assert.equal(got,expected);
  rows.push({name,at,raw:{model,input,session_id:thread},count,turn:got});
}
for (const row of rows) console.log(JSON.stringify(row));

orig._resetGrokCliTurnStore();
clock=0;
const same={};
assert.equal(orig.resolveGrokCliTurnIdx(thread,[user("a")],same),1);
assert.equal(orig.resolveGrokCliTurnIdx(thread,[user("b"),user("c")],same),1);
assert.equal(orig.resolveGrokCliTurnIdx(thread,[user("b")],{}),2);
for(let i=0;i<5000;i++) orig.resolveGrokCliTurnIdx("fill:"+i,[user("x")],{});
assert.equal(orig._getGrokCliTurnStoreSize(),5000);
assert.equal(orig.resolveGrokCliTurnIdx(thread,[user("a")],{}),1);
orig._resetGrokCliTurnStore();
assert.equal(orig.resolveGrokCliTurnIdx(thread,[user("a")],{}),1);
assert.equal(orig.resolveGrokCliTurnIdx(thread,[user("a"),user("b"),user("c")],{}),3);
console.log(JSON.stringify({name:"request-object-cap-restart",sameObject:1,newObject:2,cap:5000,evicted:1,restarted:1}));

clearSessionStore();
const b={prompt_cache_key:"cache",session_id:"session",conversation_id:"conversation",metadata:{user_id:"user-id"}};
assert.equal(orig.resolveGrokCliSessionId({connectionId:"a",rawHeaders:{"x-session-id":"wire-header"}},b),"wire-header");
assert.equal(orig.resolveGrokCliSessionId({connectionId:"a"},b),"cache");
assert.equal(orig.resolveGrokCliSessionId({connectionId:"a"},{session_id:"session",conversation_id:"conversation"}),"session");
assert.equal(orig.resolveGrokCliSessionId({connectionId:"a"},{conversation_id:"conversation"}),"conversation");
assert.equal(orig.resolveGrokCliSessionId({connectionId:"a"},{metadata:{user_id:"user-id"}}),"user-id");
const ca=orig.resolveGrokCliSessionId({connectionId:"a"},{});
assert.equal(orig.resolveGrokCliSessionId({connectionId:"a"},{input:[assistant("A".repeat(80))]}),ca,"Grok wrapper omits input before resolver");
assert.notEqual(orig.resolveGrokCliSessionId({connectionId:"b"},{}),ca);
assert.equal(orig.resolveGrokCliSessionId({connectionId:"a"},{session_id:thread}),orig.resolveGrokCliSessionId({connectionId:"b"},{session_id:thread}));
console.log(JSON.stringify({name:"session-precedence",order:["raw header","prompt_cache_key","session_id","conversation_id","metadata","connection"],assistantHistory:"not forwarded to resolver",explicitAcrossConn:"not namespaced"}));
