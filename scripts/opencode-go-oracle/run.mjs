import net from 'node:net';import tls from 'node:tls';import dns from 'node:dns';import dgram from 'node:dgram';import http from 'node:http';import https from 'node:https';import {syncBuiltinESMExports} from 'node:module';import assert from 'node:assert/strict';
for (const k of Object.keys(process.env)) if (['http_proxy','https_proxy','all_proxy','no_proxy'].includes(k.toLowerCase()))delete process.env[k];
let calls=0;const deny=()=>{calls++;throw Error('NETWORK_BOUNDARY_FORBIDDEN')};
net.Socket.prototype.connect=net.connect=net.createConnection=tls.connect=dgram.createSocket=http.request=http.get=https.get=https.request=deny;
for(const mod of [dns,dns.promises,dns.Resolver.prototype,dns.promises.Resolver.prototype])for(const k of ['lookup','lookupService','reverse','resolve','resolve4','resolve6','resolveAny','resolveCaa','resolveCname','resolveMx','resolveNaptr','resolveNs','resolvePtr','resolveSoa','resolveSrv','resolveTxt'])if(typeof mod[k]==='function')mod[k]=deny;
globalThis.fetch=deny;syncBuiltinESMExports();await import('./oracle.mjs');assert.equal(calls,0,'network attempts');console.log('Network boundary attempts: '+calls);
