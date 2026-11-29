import { DefaultExecutor } from 'oracle:xai-executor';

export function getExecutor(provider) {
  if (provider !== 'xai') throw Error('unexpected fixture provider');
  const ex = new DefaultExecutor(provider);
  return {execute: args => ex.execute({...args, directFetch: (...a) => globalThis.fixtureFetch(...a)})};
}
