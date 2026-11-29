// Read-only parity generator. Supply a local checkout of the pinned reference
// with its JS dependencies already installed. Never invokes an executor.
import fs from 'node:fs'
import crypto from 'node:crypto'
import path from 'node:path'
import {registerHooks} from 'node:module'
import {pathToFileURL} from 'node:url'
const dir=path.resolve(process.argv[2]);
for(const [p,expected] of Object.entries({
  'request/openai-to-gemini.js':'182abf939e51cc1b460d8248d66227dcffd67d6f',
  'response/gemini-to-openai.js':'14c479392db533ca5c8bc40dd31ba76a72c0dac4',
  'formats/gemini.js':'74dd5a3359b4e188a5905385c8ca282441ab9f6b',
  'concerns/usage.js':'1032026b1c4a9f27c8497bf253307aac85db05e4',
  'concerns/finishReason.js':'6bfd021b63cd97cb0add2a255cc429880b8c248e'
})){
  const s=fs.readFileSync(path.join(dir,'open-sse/translator',p));
  if(crypto.createHash('sha1').update('blob '+s.length+'\0').update(s).digest('hex')!==expected)throw Error('incorrect source: '+p);
}
registerHooks({resolve(id,context,next){
  if(!id.startsWith('@/'))return next(id,context);
  const p=path.join(dir,'src',id.slice(2));
  const f=[p,p+'.js',path.join(p,'index.js')].find(x=>fs.statSync(x,{throwIfNoEntry:false})?.isFile());
  if(!f)throw Error('unknown source alias');
  return {url:pathToFileURL(f).href,shortCircuit:true};
}});
const mod=p=>import(pathToFileURL(path.join(dir,'open-sse/translator',p)));
await mod('index.js');
const {openaiToGeminiCLIRequest}=await mod('request/openai-to-gemini.js');
const {geminiToOpenAIResponse}=await mod('response/gemini-to-openai.js');
const model='gemini-pro-agent';
const rows=[];
for(const roles of [['user'],['assistant'],['user','assistant','user'],['user','user'],['assistant','assistant'],['assistant','user','user','assistant']]){
  const query={model,messages:roles.map((role,i)=>({role,content:'文本 '+i}))};
  rows.push({query,contents:openaiToGeminiCLIRequest(model,query,true).contents});
}
for(const reason of ['STOP','MAX_TOKENS','SAFETY','RECITATION','BLOCKLIST','PROHIBITED_CONTENT']){
  for(const u of [null,{promptTokenCount:0,candidatesTokenCount:0,totalTokenCount:0},{promptTokenCount:3,candidatesTokenCount:4,totalTokenCount:7}]){
    const candidate={content:{role:'model',parts:[{text:'一'},{text:'二'}]},finishReason:reason};
    const frame={response:{candidates:[candidate],...(u?{usageMetadata:u}:{})}};
    const chunks=geminiToOpenAIResponse(frame,{model});
    rows.push({frame,text:chunks.map(x=>x.choices[0].delta.content).filter(Boolean),finish:chunks.at(-1).choices[0].finish_reason,usage:chunks.at(-1).usage??null});
  }
}
process.stdout.write(JSON.stringify(rows,null,2)+'\n');
