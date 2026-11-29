// Input/expected reply fixtures belong to the existing native Chat adapter.
// Re-derive them independently in both modes with pinned handleChatCore.
// Run with the repository's network-denying bootstrap, not as a standalone app.
import assert from 'node:assert/strict';
import fs from 'node:fs';
import { handleChatCore } from 'oracle:core';
const nop = () => {};
const log = {line:nop, info:nop, error:nop, warn:nop, debug:nop};
const rows = fs.readFileSync(new URL('../../openaichat/testdata/native-response.jsonl', import.meta.url), 'utf8')
  .trim().split('\n').map(s => JSON.parse(s)).filter(r => r.lane === 'xai');
const vectors = [];
for (const row of rows) {
  const media = row.stream ? 'text/event-stream' : 'application/json';
  const upstream = row.stream ? row.upstream.map(obj => 'data: ' + JSON.stringify(obj) + '\n\n').join('') + 'data: [DONE]\n\n' : JSON.stringify(row.upstream[0]);
  let selected;
  for (const mode of ['oauth','apikey']) {
    let calls = 0;
    const fixture = 'synthetic-'+mode, connection = 'fixture-'+mode;
    globalThis.fixtureFetch = async (target, opts) => {
      assert.equal(++calls,1);
      assert.equal(target, 'https://api.x.ai/v1/chat/completions');
      assert.equal(opts.method,'POST');
      const headers = new Headers(opts.headers);
      assert.equal(headers.get('authorization'),'Bearer '+fixture);
      headers.delete('authorization');
      if (!headers.has('accept')) headers.set('accept','*/*'); // Fetch default
      assert.deepEqual(Object.fromEntries(headers), {accept:row.stream?'text/event-stream':'*/*','content-type':'application/json'});
      const body = JSON.parse(opts.body);
      if (mode === 'oauth') selected=body; else assert.deepEqual(body,selected);
      return new Response(upstream,{headers:{'content-type':media}});
    };
    const res = await handleChatCore({
      body:structuredClone(row.input), modelInfo:{provider:'xai',model:row.model},
      credentials:{[mode==='oauth'?'accessToken':'apiKey']:fixture, connectionId:connection}, log,connectionId:connection,
      clientRawRequest:{endpoint:'/v1/chat/completions',body:structuredClone(row.input),headers:{accept:media,'x-untrusted':'not-on-wire'}},
      sourceFormatOverride:'openai',
    });
    assert.equal(calls,1); assert.equal(res.success,true);
    assert.equal(res.response.status,200);
    assert.equal(res.response.headers.get('content-type').split(';')[0],media);
    const text = await res.response.text();
    let events;
    if (row.stream) {
      const frames = text.split(/\r?\n/).filter(s=>s.startsWith('data:')).map(s=>s.slice(5).trim());
      assert.equal(frames.pop(),'[DONE]');
      events=frames.map(s=>JSON.parse(s));
    } else events=[JSON.parse(text)];
    assert.deepEqual(events,row.want,row.name+' '+mode);
  }
  vectors.push(JSON.stringify({name:row.name,body:selected}));
}
assert.equal(vectors.length,15);
fs.writeFileSync(process.env.OUT,vectors.join('\n')+'\n');
console.log('15 OAuth + 15 API-key exact reference request/caller response pairs (controlled IO)');
