// A provider-specific registry seam, not a reimplementation of the executor.
import {OpenCodeGoExecutor} from 'oracle:executor';
export function getExecutor(id){if(id!=='opencode-go')throw Error('unselected provider');let ex=new OpenCodeGoExecutor(), execute=ex.execute.bind(ex);ex.execute=args=>execute({...args,directFetch:(...values)=>globalThis.__fixtureFetch(...values)});return ex;}
