const u={prompt_tokens:4,completion_tokens:3,total_tokens:7};const call={id:'call_fixed_1',type:'function',function:{name:'clock',arguments:'{"tz":"UTC"}'}};
const cont={role:'user',content:'ping'};const dup=[{type:'function',function:{name:'clock',description:'first',parameters:{type:'object',properties:{tz:{type:'string'}}}}},{type:'function',function:{name:'clock',description:'second',parameters:{type:'object',properties:{}}}},{type:'function',function:{name:'Clock',description:'case matters',parameters:{type:'object',properties:{}}}}];
const replays=[cont,{role:'assistant',content:'prior ordinary'},{role:'assistant',content:' prior ',reasoning_content:'keep'},{role:'assistant',content:null,tool_calls:[call]},{role:'tool',tool_call_id:'call_fixed_1',content:'OK'},cont];
const schema={type:'json_schema',json_schema:{name:'answer',strict:true,schema:{type:'object',properties:{ok:{type:'boolean'}},required:['ok'],additionalProperties:false}}};
const one={id:'chatcmpl-fixture',created:42};
const normal=(model)=>({object:'chat.completion',...one,model,choices:[{index:0,message:{role:'assistant',content:'ok'},finish_reason:'stop'}],usage:u});
const chunk=(model,choices,aux={})=>({object:'chat.completion.chunk',...one,model,choices,...aux});
const c=(delta,finish_reason=null)=>({index:0,delta,finish_reason});
const sse=(rows,term='data: [DONE]\n\n')=>rows.map(x=>'data: '+JSON.stringify(x)+'\n\n').join('')+term;
export function cases(){
 const rows=[];
 function add(name,{model='glm-5',input={},headers={},stream=false,up,status=200,rawType,relation,connection='conn-a',withoutSeed=false,fixtureChunks}={}){
   const base={model:'opencode-go/'+model,messages:[cont],...input};
   headers={accept:stream?'text/event-stream':'application/json',...(!withoutSeed&&{'x-session-id':'shared-seed'}),...headers,
    authorization:'Bearer inert-client-marker','x-arbitrary-client':'must-not-forward'};
   const response=up??(stream?sse([chunk(model,[c({role:'assistant',content:'ok'})]),chunk(model,[c({},'stop')])]):JSON.stringify(normal(model)));
   rows.push({name,model,input:base,headers,connection,relation,clientMode:stream?'sse':'json',up:{status,type:rawType??(stream?'text/event-stream':'application/json'),body:response,...(fixtureChunks&&{fixtureChunks})}});
 }
 for(const model of ['deepseek-v4-flash','kimi-k3','glm-5']){
  add(model+'/tools-schema-replay',{model,input:{tools:dup,response_format:schema,messages:replays,stream:false}});
  add(model+'/request+json+tools',{model,input:{temperature:0.2,stream:false},up:JSON.stringify({...normal(model),prompt_filter_results:[{}],choices:[{index:0,message:{role:'assistant',content:'answer',reasoning_content:'thinking',tool_calls:[call]},finish_reason:'other',content_filter_results:{a:1}},{index:1,message:{role:'assistant',content:null,reasoning_content:'preserve'},finish_reason:'length'}],usage:{...u,prompt_tokens_details:{cached_tokens:2},completion_tokens_details:{reasoning_tokens:1},stray:'drop'}})});
  add(model+'/split-sse-tools',{model,input:{stream:true,stream_options:{include_usage:true}},stream:true,fixtureChunks:[7,28,57],up:sse([chunk(model,[c({role:'assistant',tool_calls:[]})]),chunk(model,[c({tool_calls:[{index:0,...call,function:{name:'clock',arguments:'{"tz"'}}]})]),chunk(model,[c({tool_calls:[{index:0,function:{arguments:':"UTC"}'}}]},'tool_calls')]),chunk(model,[],{usage:u})])});
 }
 for(const [name,headers,input,stream] of [
  ['absent-stream-prefers-json',{accept:'application/json'},{stream_options:{include_usage:true}},false],
  ['absent-stream-prefers-sse',{accept:'text/event-stream'},{stream_options:{include_usage:true}},true],
  ['absent-stream-mixed-accept',{accept:'application/json, text/event-stream'},{stream_options:{include_usage:true}},true],
  ['explicit-false-prefers-sse',{accept:'text/event-stream'},{stream:false,stream_options:{include_usage:true}},false],
  ['explicit-true-prefers-json',{accept:'application/json'},{stream:true,stream_options:{include_usage:true}},true],
  ['deepseek-tui-no-stream',{'user-agent':'deepseek-tui/1',accept:'text/event-stream'},{stream_options:{include_usage:true}},false],
  ['deepseek-tui-explicit-stream',{'user-agent':'deepseek-tui/1',accept:'application/json'},{stream:true,stream_options:{include_usage:true}},true],
  ['claude-detector',{ 'x-app':'cli'},{},false],
  ['copilot-detector',{'openai-intent':'conversation-panel'},{},false],
  ['codex-detector',{'originator':'codex_work_desktop'},{},false],
  ['gemini-detector',{'user-agent':'gemini-cli'},{},false],
  ['antigravity-detector',{},{userAgent:'antigravity'},false],
  ['header-native-first',{'x-opencode-session':' ses_native_sample '},{conversation_id:'low'},false],
  ['body-v-header',{}, {session_id:'low',conversation_id:'lower'},false]
 ])add(name,{headers,input,stream});
 add('seed-from-body',{withoutSeed:true,input:{session_id:'shared-seed',conversation_id:'lower'}});
 add('explicit-seed-conn-b',{connection:'conn-b',input:{}});
 for(const [n,id,body] of [['fallback-a1','conn-a',{}],['fallback-a2','conn-a',{}],['fallback-b','conn-b',{}],['assistant-a1','conn-a',{messages:[{role:'assistant',content:'a'.repeat(55)},cont]}],['assistant-a2','conn-a',{messages:[{role:'assistant',content:'a'.repeat(50)+'other suffix'},cont]}],['assistant-b','conn-b',{messages:[{role:'assistant',content:'a'.repeat(55)},cont]}]])add(n,{withoutSeed:true,connection:id,relation:true,input:body});
 const m='kimi-k3';
 for(const [n,rows,term] of [
 ['reasoning-unicode-no-counts',[chunk(m,[c({role:'assistant',reasoning_content:'想🛰'})]),chunk(m,[c({content:'答案'},'stop')])]],
 ['finish-usage-plus-trailer',[chunk(m,[c({content:'okay'})]),chunk(m,[c({},'stop')],{usage:{...u,only_provider_field:3,prompt_tokens_details:{cached_tokens:2}}}),chunk(m,[],{usage:u})]],
 ['upstream-already-estimated',[chunk(m,[c({role:'assistant'})]),chunk(m,[],{usage:{...u,estimated:true}})]],
 ['short-completion-stable-tool',[chunk(m,[c({tool_calls:[{index:0,...call}]})],{id:'chat',extend_fields:{requestId:'stable-id'}}),chunk(m,[c({tool_calls:[{index:0,function:{arguments:'tail'}}]},'tool_calls')],{id:'completion',extend_fields:{traceId:'stable-trace'}})]],
 ['input-crlf-done',[chunk(m,[c({content:'stop here'},'stop')])],'data: [DONE]\r\n\r\n'],
 ['input-no-done',[chunk(m,[c({content:'stop here'},'stop')])],''],
 ]) add(n,{model:m,stream:true,input:{stream:true,messages:[{role:'user',content:'<🛰你好>'}]},up:sse(rows,term)});
 for(const [name,usage] of [['json-missing-total',{prompt_tokens:4,completion_tokens:3}],['json-no-usage',undefined],['json-estimated-upstream',{...u,estimated:true}]])add(name,{model:m,up:JSON.stringify({...normal(m),usage})});
 add('malformed-json',{up:'{bad json',status:200});add('upstream-400',{up:JSON.stringify({error:{message:'synthetic bad field',type:'bad_input'}}),status:400});
 for(const model of ['deepseek-v4-flash','kimi-k3','glm-5']) {
   const addNormal=(label,input)=>add(model+'/normalized/'+label,{model,input:{stream:false,...input}});
   addNormal('developer-empty-tool-family',{messages:[{role:'developer',content:'control fixture'},{role:'user',content:'    '},cont],tools:[],temperature:0.31});
   addNormal('assistant-continuity-fields',{messages:[cont,{role:'assistant',content:'prior',encrypted_content:'inert-continuity',reasoning_encrypted_content:'inert-reasoning'},cont]});
   addNormal('blocks-and-cache',{messages:[{role:'user',content:[{type:'text',text:'test',cache_control:{type:'ephemeral'}},{type:'thinking',thinking:'test-only'}]}]});
   addNormal('decl-style',{tools:[{name:'fixture',description:'test',input_schema:{type:'object'}}],tool_choice:{type:'any'}});
   addNormal('inline-image',{messages:[{role:'user',content:[{type:'text',text:'fixture'},{type:'image_url',image_url:{url:'data:image/png;base64,iVBORw0KGgo='}}]}]});
 }

  for(const model of ['deepseek-v4-flash','glm-5.3-flash','mimo-v2.6-pro','qwen3.8-flash','kimi-k3']) {
    add('supp/'+model+'/media',{model,input:{messages:[{role:'user',images:[1],attachments:[{url:'data:image/png;base64,AA=='},{contentType:'audio/wave'},{url:'unchanged'}],experimental_attachments:[{contentType:'image/png'}],content:[{type:'image_url',image_url:{url:'data:image/png;base64,AA=='}},{type:'input_audio',input_audio:{data:'YQ==',format:'wav'}},{type:'file',file:{file_data:'data:application/pdf;base64,AA=='}},{type:'text',text:'old'},{type:'image_url',image_url:{url:'data:image/png;base64,AA=='}}]},{role:'user',content:[{type:'file',file:{file_data:'data:application/pdf;base64,AA=='}},{type:'input_audio',input_audio:{data:'YQ==',format:'wav'}},{type:'image_url',image_url:{url:'data:image/png;base64,AA=='}}]}]}});
    add('supp/'+model+'/schema-estimate-options',{model,stream:true,input:{response_format:schema,messages:replays,stream_options:{include_usage:true},tools:dup}});
    add('supp/'+model+'/schema-estimate-true',{model,stream:true,input:{response_format:schema,messages:replays,stream:true,stream_options:{include_usage:true},tools:dup}});
    const mk=(n)=>({type:'function',function:{name:n,description:'fixture',parameters:{type:'object'}}});
    add('supp/'+model+'/claude-builtins',{model,headers:{'x-app':'cli'},input:{tools:['mcp__exa__web_search_exa','WebFetch','mcp__browsermcp__select','mcp__Claude_in_Chrome__start','keep'].map(mk),messages:[{role:'user',content:[{type:'tool_result',content:[{type:'tool_reference',tool_name:'WebFetch'}]}]},cont]}});
  }
  add('supp/legacy-kimi-trailing-empty-call',{model:'kimi-k3',stream:true,input:{temperature:0.2,messages:[{role:'assistant',content:'x',tool_calls:[{}]}],stream:true,stream_options:{include_usage:true}}});
  add('supp/legacy-kimi-scope',{model:'kimi-k3',input:{messages:[{role:'assistant',content:'plain'},{role:'assistant',reasoning_content:'keep',tool_calls:[{}]},{role:'user',tool_calls:[{}]}]}});
  for(const model of ['deepseek-v4-flash','glm-5.3-flash','glm-5','kimi-k3','mimo-v2.6-pro','qwen3.8-flash','minimax-m3','hy3']){
    for(const [n,v] of [['medium',{reasoning_effort:'medium'}],['off',{reasoning_effort:'none'}],['budget',{thinking:{type:'enabled',budget_tokens:10000}}]]) add('thinking/'+model+'/'+n,{model,input:v});
  }

  const inputs = {
    medium:{reasoning_effort:'medium'},off:{reasoning_effort:'none'},budget:{thinking:{type:'enabled',budget_tokens:10000}},
    on:{enable_thinking:true},low:{reasoning:{effort:'LOW',summary:'auto'}},max:{output_config:{effort:'max'},reasoning_effort:'medium'},
    adaptive:{thinking:{type:'adaptive'}}, nested:{request:{meta:1,generationConfig:{other:'keep',thinkingConfig:{thinkingBudget:-1}}}},
    conflict:{output_config:{effort:'OFF'},reasoning:{effort:'high'},thinking:{type:'enabled'},params:{thinking:true,reasoning_effort:1,keep:1}},
    qwen:{enable_thinking:true,thinking_budget:1000}, gem:{generationConfig:{v:'keep',thinkingConfig:{thinkingLevel:'HIGH'}}},
    gem_zero:{thinkingConfig:{thinkingBudget:0}},disabled:{thinking:{type:'disabled'}},
    ignored:{params:{thinking:'no-intent',keep:7}},low_override:{enable_thinking:true,thinking_budget:80001,reasoning_effort:'low'},
    ultra:{reasoning_effort:'ultra'},auto:{reasoning_effort:'auto'},unsupported:{reasoning_effort:'not-a-level'},
    partial:{reasoning:{summary:'auto'}}, missing:{}
  };
  const ids=['deepseek-flash','glm-5.3-flash','glm-5.3','glm-5.2','glm-5.1','glm-5','kimi-k2.7-code','kimi-k2.6','kimi-k2.5','kimi-k3','kimi-k3.1-pro','deepseek-v4-pro','deepseek-v4-flash','deepseek-v4-flash-vision-exp','deepseek-v4.1-flash','longcat-2.0','mimo-v2.6-flash','mimo-v2.6-pro','mimo-v2.5','mimo-v2.5-pro','mimo-v2-pro','mimo-v2-omni','minimax-m3','minimax-m2.7','minimax-m2.5','space-bunny-free','qwen3.8-max','qwen3.8-flash','qwen3.7-max','qwen3.7-plus','qwen3.6-plus','qwen3.5-plus','hy4-preview','hy3','hy3-preview'];
  for(const model of ids)for(const [n,input] of Object.entries(inputs))add('reason/'+model+'/'+n,{model,input});
  for(const model of ['kimi-k3','deepseek-v4.1-flash','hy3','qwen3.8-flash'])for(const b of [1,768,769,4096,4097,16384,16385,28672,28673,80384,80385])
    add('reason/'+model+'/n'+b,{model,input:{thinkingConfig:{thinkingBudget:b}}});
  return rows;
}
