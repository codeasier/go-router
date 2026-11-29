// Offline verifier: node verify.mjs <pinned checkout>/open-sse/executors/antigravity.js
// Only the pure classifier and parseError method are evaluated; no executor
// imports, constructor, retry hook, network or provider authentication.
import {readFileSync} from 'node:fs';
import {createHash} from 'node:crypto';
import vm from 'node:vm';
const source = readFileSync(process.argv[2]);
const sha = createHash('sha1').update('blob '+source.length+'\0').update(source).digest('hex');
if (sha !== '67662e7b213f1a93834a8042a3603a6c52108099') throw Error('unexpected upstream blob');
const lines = source.toString('utf8').split('\n');
const extract = (first,last) => lines.slice(first-1,last).join('\n').replace(/^export /gm,'');
const base = `class Base { parseError() { return {}; } }`;
const context=vm.createContext({});
vm.runInContext([
  'class Clock extends Date { static now() { return 1795953600123; } }',
  '{const Date=Clock, HTTP_STATUS={RATE_LIMITED:429,BAD_REQUEST:400}, ANTIGRAVITY_PROMPT_REJECTED_MESSAGE="";',
  extract(43,43), extract(49,56), base, 'class Reader extends Base {',extract(195,231),'}',
  'const r=new Reader(); globalThis.read=(s,b)=>[isAntigravityPromptRejection(s,b),r.parseError({status:s},b).resetsAtMs??0];}',
].join('\n'),context);
const input=readFileSync(new URL('./quota.jsonl',import.meta.url),'utf8').trimEnd().split('\n');
for (const line of input) {
  const {name,status,body,rejected,reset}=JSON.parse(line);
  const [actualReject,actualReset]=context.read(status,body);
  if (actualReject !== rejected || actualReset !== reset) throw Error('reference mismatch: '+name);
}
console.log(input.length+' pinned quota vectors verified');
