// Rehearse pinned reference control flow, never vendor transport, auth or request
// setup. Exact selector/peek bodies are evaluated against Web Streams fixtures.
import assert from "node:assert/strict";
import { createHash } from "node:crypto";
import { readFileSync } from "node:fs";
import { resolve } from "node:path";
import { pathToFileURL } from "node:url";
import { runInNewContext } from "node:vm";

const root = resolve(process.argv[2]);
const read = (path, expected) => {
  const bytes = readFileSync(resolve(root, path));
  assert.equal(createHash("sha256").update(bytes).digest("hex"), expected, "wrong reference source");
  return bytes.toString();
};
const codex = read("open-sse/executors/codex.js", "b100e16d24247e5cca753890edb819c48e94b80b39fca890b1c1afb5c0396e0d");
const combo = read("open-sse/services/combo.js", "84d9f855d37b5033edfb84e9b24f1116736ef5ae472dc8457abb738d33404d3d");
read("open-sse/services/emptyFailover.js", "99d0432f18c12461da1c92d468cc2ac99e14cc4f15c8ac7324dd62e0cfdc3a84");
const source = (file, a, b) => {
  const start = file.indexOf(a);
  const end = file.indexOf(b, start + a.length);
  assert(start >= 0 && end > start);
  return file.slice(start, end);
};
const load = path => import(pathToFileURL(resolve(root, path)).href);
const deadlines = await load("open-sse/utils/requestDeadline.js");
const runtime = await load("open-sse/config/runtimeConfig.js");
const empty = await load("open-sse/services/emptyFailover.js");
const zero = runInNewContext(source(combo, "export function isZeroContentResponse", "\n}\n") .replace("export function", "function") + "\n}; isZeroContentResponse;");
assert.match(combo, /const canFailOver = rotatedModels\.length > 1;/);
assert.match(combo, /if \(canFailOver\) peeked = await peekComboResponse/);

const chunks = source(codex, "  async _executeCodexWithDeadline", "  // Parse Codex usage_limit_reached");
const signatures = source(codex, "const CODEX_SSE_RETRY_PATTERNS", "function isCodexResponsesLiteModel");
const errorHelpers = source(codex, "function findNestedMessage", "/**\n * Codex Executor");
const make = response => {
  let sends = 0;
  const sample = { response };
  const BaseExecutor = class {
    config = { retry: { 503: { attempts: 0, delayMs: 0 } } }; // no replay in this fixture
    getProxyLogMode() { return "fixture"; }
    async prefetchImages() {}
    async execute() {
      assert.equal(++sends, 1, "reference harness may not send twice");
      return sample;
    }
  };
  const e = runInNewContext(signatures+errorHelpers+"new (class extends BaseExecutor {\n"+chunks+"})();", {
    BaseExecutor, TextDecoder, ReadableStream, Response, HTTP_STATUS: { SERVICE_UNAVAILABLE: 503 },
    DEFAULT_RETRY_CONFIG: runtime.DEFAULT_RETRY_CONFIG,
    resolveRetryEntry: runtime.resolveRetryEntry, ...deadlines,
  });
  return { e, sample, sends: () => sends };
};
const enc = new TextEncoder();
const progress = (type, delta) => "data: " + JSON.stringify({type,delta}) + "\n\n";
const created = 'data: {"type":"response.created","response":{"id":"fixture"}}\n\n';
const completed = 'data: {"type":"response.completed","response":{"id":"fixture","output":[]}}\n\n';
const utf = s => enc.encode(s);
const asBody = (...parts) => new ReadableStream({start(c) { for (const p of parts) c.enqueue(utf(p)); c.close(); }});
const asResponse = body => new Response(body,{headers:{"Content-Type":"text/event-stream"}});
const tick = () => new Promise(resolve => setImmediate(resolve));
const observed = (name,outcome) => console.log(JSON.stringify({name,outcome}));
const start = (state, enabled, controller = new AbortController()) => {
  const signal = controller.signal;
  const requestDeadline = deadlines.createRequestDeadline({signal,timeoutMs:2000});
  return state.e._executeCodexWithDeadline({allowCodexSseFallback: enabled, signal, requestDeadline})
    .finally(() => requestDeadline.dispose());
};

{
  let reads = 0;
  const body = new ReadableStream({ pull() { reads++; } },{highWaterMark:0});
  const state = make(asResponse(body));
  const result = await start(state,false);
  assert.equal(result,state.sample);
  assert.equal(reads,0);
  assert.equal(state.sends(),1);
  await body.cancel();
  observed("native-fallback-disabled","unread original stream returned");
}
for (const [event, expected] of [
  ["response.reasoning_summary_text.delta","live"],["response.reasoning_text.delta","live"],
  ["response.output_text.delta","content"],["response.function_call_arguments.delta","content"],
]) {
  let controlled;
  const body = new ReadableStream({start(c) {controlled=c; c.enqueue(utf(created));}});
  const state = make(asResponse(body));
  let released = false;
  const pending = start(state,true).then(res => (released=true,res));
  await tick();
  assert.equal(released,false,"metadata-only prefix must stay buffered with preflight");
  const payload = progress(event,"fixture");
  controlled.enqueue(utf(payload));
  controlled.close();
  const result = await pending;
  assert.equal(await result.response.text(),created+payload,"peek must preserve every byte once");
  const decision = await empty.peekStreamForContent(asBody(created,payload),{deadlineMs:500});
  assert.equal(decision.outcome,expected);
  await decision.reader.cancel();
  assert.equal(state.sends(),1);
  observed(event,expected);
}
for (const [name,raw,account] of [
  ["overload",'data: {"type":"error","error":{"code":"server_is_overloaded"}}\n\n',false],
  ["capacity",'data: {"type":"error","error":{"code":"model_at_capacity"}}\n\n',true],
  ["output-containing-marker",progress("response.output_text.delta","literally server_is_overloaded"),false],
]) {
  const state = make(asResponse(asBody(raw)));
  const peek = await state.e._peekSseTransientError(state.sample.response);
  assert.equal(peek.accountFallback,account);
  assert(peek.matched);
  const applied = make(asResponse(asBody(raw)));
  assert.equal((await start(applied,true)).response.status,503);
  assert.equal(applied.sends(),1);
  observed(name,account?"account-fallback cue":"503 with fixture retries disabled");
}
for (const [name,data,fin,noRetry] of [
  ["empty-sse","",null,false],
  ["done-only","data: [DONE]\n\n",null,false],
  ["empty-completed",completed,"stop",false],
  ["content-filter",'data: {"type":"response.incomplete","response":{"incomplete_details":{"reason":"content_filter"}}}\n\n',"content_filter",true],
]) {
  const inspected = await empty.peekStreamForContent(asBody(data),{deadlineMs:500});
  assert.equal(inspected.outcome,"empty");
  assert.equal(inspected.finishReason,fin);
  assert.equal(empty.isNoRetryFinish(inspected.finishReason),noRetry);
  await inspected.reader.cancel();
  observed(name,noRetry?"empty-no-retry":"empty-candidate");
}
assert.equal(zero({choices:[{message:{content:""},finish_reason:"incomplete"}]}),true);
assert.equal(zero({choices:[{message:{content:"",reasoning_content:"thinking"},finish_reason:"incomplete"}]}),false);
assert.equal(zero({choices:[{message:{content:"",tool_calls:[{id:"fixture"}]},finish_reason:"incomplete"}]}),false);
assert.equal(zero({output:[]}),false,"Responses JSON not recognized as Chat/Anthropic emptiness");
observed("json-combo","Chat empty/incomplete only; reasoning/tool retained, Responses output[] not inspected");

{
  const controller = new AbortController();
  let abandoned = 0;
  const st = make(asResponse(new ReadableStream({pull(){}, cancel(){abandoned++;}})));
  const wait = start(st,true,controller);
  await tick();
  controller.abort();
  await assert.rejects(wait, error => deadlines.isRequestAbortError(error));
  assert.equal(abandoned,1);
  assert.equal(st.sends(),1);
  observed("cancel-during-codex-peek","one body canceled; no retry");
}
