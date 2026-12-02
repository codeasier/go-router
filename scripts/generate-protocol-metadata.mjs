// Offline model/transport metadata, not executable reference source.
import fs from "node:fs";
import path from "node:path";
import { pathToFileURL } from "node:url";
import { execFileSync } from "node:child_process";
const pin = "dc5081566f5a68d9937690c179f09f211673030a";
const root = path.resolve(process.argv[2]);
if (execFileSync("git", ["-C", root, "rev-parse", "HEAD"], {encoding:"utf8"}).trim() !== pin) throw Error("wrong reference commit");
execFileSync("git",["-C",root,"diff","--exit-code",pin,"--","open-sse/providers","open-sse/config"],{stdio:"pipe"});
const load = p => import(pathToFileURL(path.join(root,p)));
const caps = await load("open-sse/providers/capabilities.js");
const {getThinkingLevels}=await load("open-sse/providers/thinkingLevels.js");
const policy = c => Object.fromEntries(Object.entries(c).filter(([k]) => ["reasoning","thinkingFormat","thinkingCanDisable","thinkingEffortSupported","thinkingRange","maxOutput"].includes(k)));
const providers = ["volceapi","xai","xiaomi-tokenplan","opencode-go","codex","codex-backup","antigravity","cursor","grok-cli","minimax-code","trae","trae-enterprise"];
const data = {commit:pin, exact:Object.fromEntries(Object.entries(caps.MODEL_CAPABILITIES).map(([k,v])=>[k,policy(v)])),patterns:caps.PATTERN_CAPABILITIES.map(p=>({pattern:p.pattern,caps:policy(p.caps)})), providers:{}};
for (const id of providers) {
  const {default:r}=await load(`open-sse/providers/registry/${id}.js`);
  data.providers[id]={caps:Object.fromEntries(Object.entries(caps.PROVIDER_CAPABILITIES[id]||{}).map(([k,v])=>[k,policy(v)])),thinkingFormat:r.transport?.thinkingFormat,transports:r.transports||[],format:r.transport?.format,models:(r.models||[]).map(m=>({id:m.id,targetFormat:m.targetFormat,supportedFormats:m.supportedFormats,thinking:m.thinking,thinkingLevels:getThinkingLevels(id,m.id)}))};
}
const out = path.resolve(import.meta.dirname,"../internal/protocol/metadata.json");
fs.writeFileSync(out,JSON.stringify(data,null,2)+"\n");
