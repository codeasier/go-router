// Verify every imported reference file's Git blob against the pinned tree.
// Unused optional machine-identity calls fail even for oracle tests.
import fs from "node:fs";
import path from "node:path";
import {createHash} from "node:crypto";
import {fileURLToPath,pathToFileURL} from "node:url";
const root=fs.realpathSync(process.env.REF_ROOT)+path.sep;
const index=JSON.parse(fs.readFileSync(process.env.REF_TREE));
if(index.truncated || index.sha!=="39a793a282629ad8f1bfd6ce703e5dad26be700a")throw Error("wrong reference tree");
const blobs=new Map(index.tree.filter(x=>x.type==="blob").map(x=>[x.path,x.sha]));
export async function resolve(s,ctx,next){
 if(s==="node-machine-id")return {url:"data:text/javascript,export function machineIdSync(){throw Error('machine identity forbidden')}",shortCircuit:true};
 if(s.startsWith("@/")){const base=root+"src/"+s.slice(2);for(const p of [base,base+".js",path.join(base,"index.js")])if(fs.statSync(p,{throwIfNoEntry:false})?.isFile())return {url:pathToFileURL(p).href,shortCircuit:true};}
 return next(s,ctx)
}
export async function load(url,ctx,next){const v=await next(url,ctx);if(url.startsWith("file:")){const p=fileURLToPath(url);if(p.startsWith(root)){const k=p.slice(root.length);if(!k.includes("node_modules/")){const raw=fs.readFileSync(p);if(blobs.get(k)!==createHash("sha1").update("blob "+raw.length+"\0").update(raw).digest("hex"))throw Error("unverified reference file "+k)}}};return v}
