// Local, pinned 9router source only. No remote session, credentials or model data.
'use strict';
const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const crypto = require('node:crypto');
const vm = require('node:vm');

function source(name, want) {
  const b = fs.readFileSync(path.join(process.argv[2], name));
  const got = crypto.createHash('sha1').update('blob ' + b.length + '\0').update(b).digest('hex');
  assert.equal(got, want, name);
  return b.toString();
}
function section(s, a, b) {
  const i = s.indexOf(a), j = s.indexOf(b, i + a.length);
  assert.ok(i >= 0 && j > i, a);
  return s.slice(i, j).replaceAll('export function', 'function');
}
const ex = source('open-sse/executors/cursor.js', '2bc51c0d1965a1d9d13078f07b9d215df15b428c');
const pq = source('open-sse/utils/cursorProtobuf.js', '47b3e0baddef60e9dcaee2130771822d029a51ab');
const ctx = vm.createContext({Buffer, TextEncoder, WIRE_TYPE: {VARINT: 0, LEN: 2, FIXED64: 1, FIXED32: 5}});
vm.runInContext([
  section(pq, 'export function encodeVarint', '// ==================== MESSAGE ENCODING'),
  section(pq, 'export function decodeVarint', '// ==================== RESPONSE PARSING'),
  section(pq, 'export function wrapConnectRPCFrame', 'export function generateCursorBody'),
  section(ex, 'const COMPRESS_FLAG', 'const AGENT_RUN_PATH'),
  section(ex, 'function emptyCompletionPayload', 'function concatBuffers'),
  section(ex, 'function extractAgentString', 'function execIds'),
  section(ex, 'function isComposerModel', 'function decompressPayload'),
  'async function capture(model, session, record) {',
  section(ex, 'const composerModel = isComposerModel(model);', '    // One AgentService attempt'),
  'await consume(record); }'
].join('\n'), ctx, {timeout: 2000});
const field = (n, payload) => ctx.encodeField(n, 2, payload);
const frame = (...fields) => Buffer.from(ctx.wrapConnectRPCFrame(field(1, Buffer.concat(fields))));
const part = (n, s) => field(n, field(1, s));
const text = s => frame(part(1, s));
const extra = s => frame(part(4, s));
const terminal = frame(field(14, new Uint8Array()));
const controls = [
  ['text-control', [text('A'), text('B'), terminal], 'AB', true, 'AB', true],
  ['text-no-terminal', [text('A')], 'A', true, 'A', false],
  ['suffix', [extra('FIXTURE-PAD</think>  A'), extra('B'), terminal], 'AB', true, '', false],
  ['split-marker', [extra('FIXTURE-PAD</thi'), extra('nk>　答'), extra('复'), terminal], '答复', true, '', false],
  ['no-marker', [extra('FIXTURE-PAD'), terminal], '', false, '', false],
  ['suffix-no-terminal', [extra('FIXTURE-PAD</think> C')], 'C', true, '', false],
  ['second-marker', [extra('FIXTURE-PAD</think> TEMP'), extra('FIXTURE-PAD</think> OK'), terminal], 'TEMP', true, '', false],
  ['mixed-update', [frame(part(1, 'N'), part(4, 'FIXTURE-PAD</think> V')), terminal], 'NV', true, '', false],
];
async function main() {
  const rows = [];
  assert.equal(ctx.visibleComposerContentFromThinking('FIXTURE-PAD</think> TEMPFIXTURE-PAD</think> OK'), 'OK');
  for (const [name, frames, refText, refDone, goText, goDone] of controls) {
    // Split actual frame bytes at unrelated boundaries. Neither opener,
    // credential code, nor retry wrapper is loaded in this reference harness.
    const wire = Buffer.concat(frames);
    let i = 0, ended = 0, closed = 0, eof = false;
    const events = [];
    await ctx.capture('composer-2.5', {
      async read() {
        if (i === wire.length) {
          eof = true;
          return {done: true};
        }
        const value = wire.subarray(i, i + 3);
        i += value.length;
        return {done: false, value};
      },
      write() { throw Error('unexpected action in fixture'); },
      end() { ended++; },
      close() { closed++; },
    }, e => events.push(e));
    const visible = events.filter(e => e.type === 'text').map(e => e.value).join('');
    const done = events.at(-1)?.type === 'done';
    assert.equal(visible, refText, name);
    assert.equal(done, refDone, name);
    assert.equal(events.at(-1).type, refDone ? 'done' : 'error', name);
    assert.equal(eof, name.endsWith('-no-terminal'), name);
    assert.equal(ended, 1);
    assert.equal(closed, 1);
    rows.push({
      name, frames: frames.map(f => f.toString('hex')),
      reference: {text: visible, done, eof},
      go: {text: goText, done: goDone},
    });
  }
  console.log(JSON.stringify(rows, null, 2));
}
main().catch(err => { console.error(err); process.exitCode = 1; });
