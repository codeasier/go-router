// Run from the package with a local, exact reference checkout. No network I/O.
import {createHash} from "node:crypto";
import {readFileSync} from "node:fs";
import {join} from "node:path";
const source=readFileSync(join(process.argv[2],"open-sse/transformer/streamToJsonConverter.js"));
if(createHash("sha1").update("blob "+source.length+"\0").update(source).digest("hex")!=="62971e3a8ecf8d291fd6421b88f21ab525f9c41b")throw Error("wrong reference blob");
const run=Function(source.toString().replace("export async function","async function")+";return convertResponsesStreamToJson;")();
function e(type,data){return "event: "+type+"\ndata: "+JSON.stringify({type,...data})+"\n\n"}
const start=e("response.created",{response:{id:"resp_fixture",created_at:42}});
const usage={input_tokens:12,output_tokens:9,total_tokens:21};
const item=(i,o)=>e("response.output_item.done",{output_index:i,item:o});
const msg={type:"message",content:[{type:"output_text",text:"hi"}],role:"assistant"};
const fn={type:"function_call",name:"test",arguments:"{}",call_id:"call_fixture"};
for(const [name,events,terminal] of [
 ["no-output",[],"response.completed"],
 ["text",[item(0,msg)],"response.done"],
 ["ordered-output",[item(1,fn),item(0,msg)],"response.completed"],
 ["sparse-output",[e("response.function_call_arguments.delta",{delta:"{"}),item(1,fn)],"response.completed"],
]){
 const wire=start+events.join("")+e(terminal,{response:{id:"resp_fixture",status:"completed",usage}});
 const want=await run(new Blob([wire]).stream());
 console.log(JSON.stringify({name,wire,want}));
}
