// Regenerate from a *local* checkout of the pinned upstream. No imports from
// its application or network calls. Use Node.js: node reference.cjs <9router>.
'use strict';
const fs=require('node:fs'),path=require('node:path'),crypto=require('node:crypto'),vm=require('node:vm'),zlib=require('node:zlib');
const source=(name,blob)=>{
  const b=fs.readFileSync(path.join(process.argv[2],name));
  const got=crypto.createHash('sha1').update('blob '+b.length+'\0').update(b).digest('hex');
  if(got!==blob) throw new Error('pinned blob mismatch: '+name);
  return b.toString();
};
const slice=(s,from,to)=>{
  const a=s.indexOf(from), b=s.indexOf(to,a+from.length);
  if(a<0||b<0) throw new Error('missing source marker');
  return s.slice(a,b);
};
const ex=source('open-sse/executors/cursor.js','2bc51c0d1965a1d9d13078f07b9d215df15b428c');
const pu=source('open-sse/utils/cursorProtobuf.js','47b3e0baddef60e9dcaee2130771822d029a51ab');
const ctx=vm.createContext({Buffer,zlib,Uint8Array});
vm.runInContext(slice(ex,'const COMPRESS_FLAG =','const AGENT_RUN_PATH')+'\n'+slice(ex,'function decodeAgentFrames(','function execIds(')+'\n'+slice(pu,'function wrapConnectRPCFrame(','\n}').concat('\n}'),ctx);
function frame(payload,compressed,trailer=false){
  const b=Buffer.from(ctx.wrapConnectRPCFrame(Buffer.from(payload),compressed));
  if(trailer) b[0]|=2;
  return b;
}
const scenarios={
  empty_stream: [],
  empty_message: [frame([],false)],
  binary_sequence:[frame([0x00,0x80,0xff],false),frame('example',false)],
  gzip_data:[frame('example',true),frame('',true)],
  trailers_only:[frame('{}',false,true),frame('end',true,true)],
  mixed:[frame('one',false),frame('ignore',true,true),frame('two',true),frame('',false,true),frame([],false)],
};
const rows=[];
for(const [name,frames] of Object.entries(scenarios)){
  const wire=Buffer.concat(frames), data=[];
  const rest=ctx.decodeAgentFrames(wire,p=>data.push(Buffer.from(p).toString('hex')));
  if(rest.length) throw new Error('unconsumed frame');
  rows.push({name,wire:wire.toString('hex'),data});
}
process.stdout.write(JSON.stringify(rows,null,2)+'\n');
