import fs from 'node:fs';import path from 'node:path';import crypto from 'node:crypto';import {pathToFileURL,fileURLToPath} from 'node:url';
const root=fs.realpathSync(process.env.REF_ROOT)+'/';
const idx=JSON.parse(fs.readFileSync(process.env.REF_TREE));if(idx.truncated||idx.sha!=='39a793a282629ad8f1bfd6ce703e5dad26be700a')throw Error('invalid reference tree');
const blobs=new Map(idx.tree.filter(e=>e.type==='blob').map(e=>[e.path,e.sha]));
const mock=(s)=>({url:new URL(s,import.meta.url).href,shortCircuit:true});
export async function resolve(s,c,next) {
 if(s==='oracle:core')return {url:pathToFileURL(root+'open-sse/handlers/chatCore.js').href,shortCircuit:true};
 if(s==='oracle:executor')return {url:pathToFileURL(root+'open-sse/executors/opencode-go.js').href,shortCircuit:true};
 if(s==='../executors/index.js'&&c.parentURL?.endsWith('/open-sse/handlers/chatCore.js'))return mock('./executor.mjs');
 if(s==='@/lib/usageDb.js')return mock('./db.mjs');
 if(s.startsWith('@/')) {for (const p of [root+'src/'+s.slice(2),root+'src/'+s.slice(2)+'.js',path.join(root,'src',s.slice(2),'index.js')]) if(fs.statSync(p,{throwIfNoEntry:false})?.isFile()) return {url:pathToFileURL(p).href,shortCircuit:true};}
 return next(s,c);
}
export async function load(url,ctx,next) {
 const x=await next(url,ctx);
 if(url.startsWith('file:')){
  const p=fileURLToPath(url);
  if(p.startsWith(root) && !p.slice(root.length).startsWith('node_modules/')){const k=p.slice(root.length),data=fs.readFileSync(p);const sha=crypto.createHash('sha1').update('blob '+data.length+'\0').update(data).digest('hex');if(blobs.get(k)!==sha)throw Error('reference blob mismatch: '+k); fs.appendFileSync(process.env.MANIFEST,k+' '+sha+'\n');}
 }
 return x;
}
