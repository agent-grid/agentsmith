// The parts of the driver that need no browser: node --test scripts/ui-check/browser_test.mjs
import assert from 'node:assert/strict';
import test from 'node:test';
import { createHash } from 'node:crypto';
import { EventEmitter, once } from 'node:events';
import { createServer } from 'node:http';
import { VIEWS, allowed, lanes, launch, problem, unsettled, until } from './browser.mjs';
import { SCENARIOS } from './scenarios.mjs';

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
  child.stderr.emit('data', `DevTools listening on ws://127.0.0.1:${s.address().port}/x\n`);
  const browser = await starting;
  await assert.rejects(browser.open(VIEWS[0]), /the browser is gone/);
  assert.ok(browser.dead);
  await assert.rejects(browser.open(VIEWS[0]), /the browser is gone/);
  s.close();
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
