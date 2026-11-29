// Reuse the pinned-blob verifier, offline DB seam and source aliases.
import { resolve as base } from '../../../scripts/opencode-go-oracle/loader.mjs';
export { load } from '../../../scripts/opencode-go-oracle/loader.mjs';
import { pathToFileURL } from 'node:url';
import { resolve as resolvePath } from 'node:path';

export function resolve(spec, ctx, next) {
  const local = path => ({url: new URL(path, import.meta.url).href, shortCircuit: true});
  if (spec === './oracle.mjs' && ctx.parentURL?.endsWith('/scripts/opencode-go-oracle/run.mjs')) return local('./oracle.mjs');
  if (spec === '../executors/index.js' && ctx.parentURL?.endsWith('/open-sse/handlers/chatCore.js')) return local('./executor.mjs');
  if (spec === 'oracle:xai-executor') return {url: pathToFileURL(resolvePath(process.env.REF_ROOT, 'open-sse/executors/default.js')).href, shortCircuit:true};
  return base(spec, ctx, next);
}
