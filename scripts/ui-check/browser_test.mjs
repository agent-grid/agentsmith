// The parts of the driver that need no browser: node --test scripts/ui-check/browser_test.mjs
import assert from 'node:assert/strict';
import test from 'node:test';
import { allowed, problem, until } from './browser.mjs';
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
  is('request to elsewhere: https://example.com/', 'Fetch.requestPaused', { request: { url: 'https://example.com/' } });
  is('', 'Fetch.requestPaused', { request: { url: `${own}/x` } });
  is('request to elsewhere: wss://example.com/', 'Network.webSocketCreated', { url: 'wss://example.com/' });
  is('', 'Page.loadEventFired', {});
});

test('until waits, and says what did not come', async () => {
  let n = 0;
  assert.equal(await until(() => ++n > 1 && 'yes', 'two'), 'yes');
  await assert.rejects(until(() => false, 'the thing', 1), /timed out: the thing/);
});

test('scenario names are unique, as the screenshots are named after them', () => {
  assert.equal(new Set(SCENARIOS.map(s => s.name)).size, SCENARIOS.length);
  assert.ok(SCENARIOS.every(s => s.views.length));
});
