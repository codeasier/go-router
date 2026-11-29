// Run using only a local pinned source tree. No app startup, network, or auth.
'use strict';
const fs=require('node:fs'),path=require('node:path'),crypto=require('node:crypto'),vm=require('node:vm');
function source(name,want) {
 const bytes=fs.readFileSync(path.join(process.argv[2],name));
 const got=crypto.createHash('sha1').update('blob '+bytes.length+'\0').update(bytes).digest('hex');
 if(got!==want)throw new Error('blob mismatch: '+name);
 return bytes.toString();
}
function section(s,a,b){const i=s.indexOf(a),j=s.indexOf(b,i+a.length);if(i<0||j<0)throw Error('source marker');return s.slice(i,j).replaceAll('export function','function');}
const ex=source('open-sse/executors/cursor.js','2bc51c0d1965a1d9d13078f07b9d215df15b428c');
const pq=source('open-sse/utils/cursorProtobuf.js','47b3e0baddef60e9dcaee2130771822d029a51ab');
const tr=source('open-sse/translator/request/openai-to-cursor.js','02c55b3b2eebbc2cf17c0c11c0fac2ea77ec1807');
const id='00000000-0000-4000-8000-000000000001';
const ctx=vm.createContext({Uint8Array,TextEncoder,Buffer,crypto:{randomUUID:()=>id},PROTOBUF_LEN:2,PROTOBUF_VARINT:0,DEFAULT_MIN_TOKENS:32000,
 WIRE_TYPE:{VARINT:0,LEN:2,FIXED64:1},ROLE:{SYSTEM:'system',ASSISTANT:'assistant',USER:'user',TOOL:'tool'}, OPENAI_BLOCK:{TEXT:'text'},CLAUDE_BLOCK:{TEXT:'text'}});
vm.runInContext([
 section(pq,'export function encodeVarint','// ==================== MESSAGE ENCODING'),
 section(pq,'export function wrapConnectRPCFrame','export function generateCursorBody'),
 section(pq,'export function encodeMcpTools','export function decodeMcpArgs'),
 section(tr,'function extractContent','register(FORMATS.OPENAI,'),
 section(ex,'function concatBuffers','function extractAgentString')].join('\n'),ctx);
const cases=[
 ['one',[['user','hi']]],
 ['history',[['system','Be brief.'],['user','A'],['assistant','B'],['user','C']]],
 ['utf8',[['system','你好！'],['user','→ 🐦\n\t']]],
 ['length',[['user','z'.repeat(130)],['assistant','a'.repeat(300)],['user','x'.repeat(252)]]],
 ['twoSystems',[['system','first'],['system','second'],['user','read both']]],
];
const rows=cases.map(([name,entries])=>{
 const body={model:'picked-model',messages:entries.map(([role,content])=>({role,content})),stream:true};
 const mapped=ctx.openaiToCursorRequest(body.model,body,true,{});const frame=ctx.buildAgentRunFrame(mapped.messages,body.model);
 return {name,body,id,hex:Buffer.from(frame).toString('hex')};
});
console.log(JSON.stringify(rows,null,2));
