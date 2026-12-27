// The parts of the check that need no browser: node --test scripts/ui-check/browser_test.mjs
import assert from 'node:assert/strict';
import test from 'node:test';
import { spawn } from 'node:child_process';
import { createHash } from 'node:crypto';
import { EventEmitter, once } from 'node:events';
import { mkdtemp, rm, writeFile } from 'node:fs/promises';
import { createServer, request } from 'node:http';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { fileURLToPath } from 'node:url';
import { VIEWS, allowed, lanes, launch, problem, unsettled, until } from './browser.mjs';
import { SCENARIOS } from './scenarios.mjs';
import { anyPort, serve, trap } from './server.mjs';

const own = 'http://127.0.0.1:4000';

test('only our own origin may be loaded', () => {
  for (const u of [`${own}/js/app.js`, 'data:image/png;base64,AA==', 'about:blank', `blob:${own}/1`]) assert.ok(allowed(u, own), u);
  for (const u of ['http://127.0.0.1:4001/', 'https://127.0.0.1:4000/', 'http://127.0.0.1.example.com:4000/', 'http://localhost:4000/', 'https://example.com/', 'file:///etc/hosts', 'nonsense', '']) assert.ok(!allowed(u, own), u);
});

test('what counts as a problem', () => {
  const is = (want, method, params, statuses) => assert.equal(problem(method, params, own, statuses), want);
  is('console.error: a {b}', 'Runtime.consoleAPICalled', { type: 'error', args: [{ value: 'a' }, { description: '{b}' }] });
  is('', 'Runtime.consoleAPICalled', { type: 'warning', args: [] });
  is('exception: Error: x', 'Runtime.exceptionThrown', { exceptionDetails: { text: 'Uncaught', exception: { description: 'Error: x' } } });
  is('browser: refused by the policy', 'Log.entryAdded', { entry: { level: 'error', source: 'security', text: 'refused by the policy' } });
  is('', 'Log.entryAdded', { entry: { level: 'error', source: 'network', text: '401' } });
  is(`HTTP 500: ${own}/x`, 'Network.responseReceived', { response: { status: 500, url: `${own}/x` } }, [401]);
  is('', 'Network.responseReceived', { response: { status: 401, url: `${own}/x` } }, [401]);
  is('', 'Network.responseReceived', { response: { status: 304, url: `${own}/x` } });
  is(`no answer (net::ERR_EMPTY_RESPONSE): ${own}/x`, 'Network.loadingFailed', { errorText: 'net::ERR_EMPTY_RESPONSE', url: `${own}/x` });
  is('', 'Network.loadingFailed', { errorText: 'net::ERR_ABORTED', canceled: true });
  is('', 'Network.loadingFailed', { errorText: 'net::ERR_BLOCKED_BY_CLIENT' });
  is('request to elsewhere: https://example.com/', 'Fetch.requestPaused', { request: { url: 'https://example.com/' } });
  is('', 'Fetch.requestPaused', { request: { url: `${own}/x` } });
  is('request to elsewhere: wss://example.com/', 'Network.webSocketCreated', { url: 'wss://example.com/' });
  is('', 'Page.loadEventFired', {});
});

test('when a page is settled', () => {
  const now = { open: 0, quiet: 400, text: 'Sync: 2 min ago' };
  assert.equal(unsettled(now), '');
  assert.match(unsettled({ ...now, open: 2 }), /2 requests/);
  assert.match(unsettled({ ...now, quiet: 399 }), /keeps changing/);
  assert.match(unsettled({ ...now, text: 'a\nSync: checking…\nb' }), /says "Sync: checking…"/);
  assert.match(unsettled({ ...now, text: 'Loading repos…' }), /says "Loading repos…"/);
});

test('a browser that dies ends every call at once, also later ones', { timeout: 5000 }, async () => {
  const s = createServer().on('upgrade', (req, socket) => {
    const accept = createHash('sha1').update(`${req.headers['sec-websocket-key']}258EAFA5-E914-47DA-95CA-C5AB0DC85B11`).digest('base64');
    socket.write(`HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: ${accept}\r\n\r\n`);
    socket.on('error', () => {}).once('data', () => socket.destroy()); // dies at the first call
  }).listen(0, '127.0.0.1');
  await once(s, 'listening');
  const child = Object.assign(new EventEmitter(), { stderr: new EventEmitter(), exitCode: null });
  const starting = launch('', '', own, () => child);
  child.stderr.emit('data', 'DevTools listening on ws://127.0.0.1:'); // half an address is none
  await new Promise(r => { setTimeout(r, 150); });
  child.stderr.emit('data', `${s.address().port}/x\n`);
  const browser = await starting;
  await assert.rejects(browser.open(VIEWS[0]), /the browser is gone/);
  assert.ok(browser.dead);
  await assert.rejects(browser.open(VIEWS[0]), /the browser is gone/);
  child.emit('close', null, 'SIGSEGV');
  assert.match(await browser.ended, /^the browser ended with SIGSEGV: DevTools listening on /);
  s.close();
});

test('the browser never opens a window, whichever Chrome it is', async () => {
  let args;
  await assert.rejects(launch('', '', own, (_, a) => { args = a; throw new Error('not started'); }), /not started/);
  assert.deepEqual(args.filter(a => a.startsWith('--headless')), ['--headless=new']);
});

test('until waits, and says what did not come', async () => {
  let n = 0;
  assert.equal(await until(() => ++n > 1 && 'yes', 'two'), 'yes');
  await assert.rejects(until(() => false, 'the thing', 1), /timed out: the thing/);
});

test('lanes: at most n at once, in order, and none once it must stop', async () => {
  let open = 0, most = 0, alive = true;
  const began = [];
  const task = (i, end = () => {}) => async () => { began.push(i); most = Math.max(most, ++open); await new Promise(r => { setImmediate(r); }); open--; end(); };
  await lanes(3, [0, 1, 2, 3, 4, 5, 6].map(i => task(i)));
  assert.deepEqual([began.splice(0), most], [[0, 1, 2, 3, 4, 5, 6], 3]);
  await lanes(1, [task(0), task(1, () => { alive = false; }), task(2)], () => alive);
  assert.deepEqual(began, [0, 1]);
});

test('a scenario on the real server says so, as those must not overlap', () => {
  for (const s of SCENARIOS) assert.equal(!!s.server, String(s.run).includes('signIn(page'), s.name);
});

test('scenario names are unique, as the screenshots are named after them', () => {
  assert.equal(new Set(SCENARIOS.map(s => s.name)).size, SCENARIOS.length);
  assert.ok(SCENARIOS.every(s => s.views.length));
});

// Stands in for our binary: as the real one, it says that it listens once it
// has the port, ends when it can't have it, and sets up a data directory again
// only with --force. FAKE: what goes wrong.
const FAKE = `#!${process.execPath}
const { existsSync, readFileSync, writeFileSync } = require('node:fs');
const [, cmd, ...args] = process.argv.slice(2), arg = n => args[args.indexOf(n) + 1], file = arg('--data-dir') + '.json';
const die = text => { process.stderr.write(text + '\\n', () => process.exit(3)); };
if (cmd === 'init' && existsSync(file) && !args.includes('--force')) die('error: server.json already exists; pass --force to overwrite it');
else if (cmd === 'init') {
  const password = readFileSync(0, 'utf8');
  writeFileSync(file, JSON.stringify({ listen: arg('--listen'), password }));
  if (process.env.FAKE === 'init') process.stderr.write('got ' + password + '\\n', () => process.kill(process.pid, 'SIGKILL'));
} else {
  const { listen, password } = JSON.parse(readFileSync(file)), [host, port] = listen.split(':');
  if (process.env.FAKE === 'mute') setInterval(() => {}, 1000);
  else require('node:http').createServer((q, r) => r.end('ours')).on('error', () => die('error: cannot listen on ' + listen + ': bind: address already in use')).listen(port, host, () => {
    process.stderr.write('level=INFO msg="agentsmith server listening" listen=' + listen + ' tls=false\\n');
    if (process.env.FAKE === 'dies') setTimeout(die, 200, 'last words of ' + password + ' by ' + process.env.HTTP_PROXY);
  });
}
`;
const PASSWORD = 'made-up-password';

// fakes is a temporary directory with the stand-in, and serve with it.
async function fakes(t) {
  const dir = await mkdtemp(join(tmpdir(), 'ui-check-')), bin = join(dir, 'agentsmith'), children = [];
  t.after(async () => {
    // SIGTERM: run.mjs then ends what it started.
    await Promise.all(children.filter(c => c.exitCode === null && !c.signalCode).map(c => { c.kill('SIGTERM'); return once(c, 'close'); }));
    await rm(dir, { recursive: true, force: true });
  });
  await writeFile(bin, FAKE, { mode: 0o700 });
  const start = (cmd, args, env) => { const c = spawn(cmd, args, { env: { ...process.env, ...env } }); children.push(c); return c; };
  const ended = () => { throw new Error('the server ended'); };
  return { dir, bin, children, serve: (fake, more) => serve({ start, bin, data: join(dir, 'data'), password: PASSWORD, env: { FAKE: fake, HTTP_PROXY: 'none' }, mask: s => s.replaceAll(PASSWORD, '***'), ended, ...more }) };
}

// foreigner is another job's server that got the port first.
async function foreigner(t) {
  const s = createServer((q, r) => { s.asked = true; r.end('theirs'); }).listen(0, '127.0.0.1');
  await once(s, 'listening');
  t.after(() => { s.closeAllConnections(); s.close(); });
  return s;
}

test('another server on our port is not taken for ours: another port is tried, not forever', { timeout: 30_000 }, async t => {
  const f = await fakes(t), other = await foreigner(t), taken = other.address().port, ports = [taken, taken];
  const origin = await f.serve('', { port: () => ports.shift() ?? anyPort() });
  assert.notEqual(origin, `http://127.0.0.1:${taken}`);
  assert.equal(await (await fetch(origin)).text(), 'ours');
  let tried = 0;
  await assert.rejects(f.serve('', { port: () => { tried++; return taken; }, tries: 2 }), /the server ended with 3: .*address already in use/);
  assert.equal(tried, 2);
  await assert.rejects(f.serve('mute', { port: () => taken, wait: 300 }), /does not say that it listens/);
  assert.ok(!other.asked);
});

test('a server that ends later is reported at once, with its last words', { timeout: 30_000 }, async t => {
  const f = await fakes(t);
  assert.equal(await new Promise((ok, no) => { f.serve('dies', { ended: ok }).catch(no); }).then(s => s.replace(/level=.*\n/, '')), 'the server ended with 3: last words of *** by none\n');
  const text = new Promise((ok, no) => { f.serve('', { ended: ok }).then(() => f.children.at(-1).kill('SIGTERM'), no); });
  assert.match(await text, /^the server ended with SIGTERM: /);
});

test('the run stops when our server, its init or the browser ends, and never prints a secret', { timeout: 30_000 }, async t => {
  const f = await fakes(t), chrome = join(f.dir, 'chrome');
  // Never ready, so the run waits for it.
  await writeFile(chrome, `#!${process.execPath}\nif (process.env.FAKE === 'browser') process.stderr.write('no display\\n', () => process.exit(4)); else setInterval(() => {}, 1000);\n`, { mode: 0o700 });
  for (const [fake, want] of [['dies', 'the server ended with 3: '], ['init', 'server init ended with SIGKILL: got ***'], ['browser', 'the browser ended with 4: no display\n']]) {
    const began = Date.now(), run = spawn(process.execPath, [fileURLToPath(new URL('run.mjs', import.meta.url)), f.bin, chrome, f.dir, join(f.dir, 'shots')], { env: { ...process.env, FAKE: fake } });
    f.children.push(run);
    let out = '';
    for (const s of [run.stdout, run.stderr]) s.on('data', d => { out += d; });
    const [code] = await once(run, 'close');
    assert.equal(code, 1, out);
    assert.ok(out.includes(`FAIL ${want}`) && out.endsWith('ui-check: 1 problems\n'), out);
    if (fake === 'dies') assert.match(out, /last words of \*\*\* by http:\/\/ui-check:\*\*\*@127\.0\.0\.1:\d+\n/);
    assert.ok(Date.now() - began < 15_000, 'it waited for the browser');
  }
});

test('the trap counts our own server\'s requests, not those of another job', { timeout: 30_000 }, async () => {
  const seen = [], url = new URL(await trap(what => seen.push(what)));
  const own = { 'proxy-authorization': `Basic ${Buffer.from(`${url.username}:${url.password}`).toString('base64')}` };
  const send = (method, path, headers) => new Promise(done => { request({ host: url.hostname, port: url.port, method, path, headers }).on('error', done).end(); });
  for (const headers of [{}, { 'proxy-authorization': 'Basic dWktY2hlY2s6b3RoZXI=' }]) {
    await send('GET', 'http://example.com/', headers);
    await send('CONNECT', 'example.com:443', headers);
  }
  assert.deepEqual(seen, []);
  await send('GET', 'http://example.com/', own);
  await send('CONNECT', 'example.com:443', own);
  assert.deepEqual(seen, ['GET http://example.com/', 'CONNECT example.com:443']);
});
