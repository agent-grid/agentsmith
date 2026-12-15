// A small dependency-free Chromium harness for cloud-ui.mjs. All page requests
// are intercepted before the network, including navigation to the providers.
import { spawn } from 'node:child_process';
import { once } from 'node:events';
import { existsSync, mkdtempSync, readFileSync, rmSync } from 'node:fs';
import { extname, join } from 'node:path';
import { tmpdir } from 'node:os';
import { setTimeout as pause } from 'node:timers/promises';
import assert from 'node:assert/strict';

const paths = [
  'C:/Program Files/Google/Chrome/Application/chrome.exe',
  'C:/Program Files (x86)/Microsoft/Edge/Application/msedge.exe',
  '/Applications/Google Chrome.app/Contents/MacOS/Google Chrome',
  '/usr/bin/chromium', '/usr/bin/chromium-browser', '/usr/bin/google-chrome',
];
const origin = 'https://example.com';
const types = { '.html': 'text/html', '.css': 'text/css', '.js': 'text/javascript',
  '.svg': 'image/svg+xml', '.woff2': 'font/woff2' };

function staticFile(path) {
  const file = path === '/' ? '/index.html' : path;
  const shared = file.startsWith('/brand/') || ['/js/dom.js', '/js/icons/lucide.js'].includes(file);
  if (!/^\/[\w./-]+$/.test(file) || file.includes('..') || !types[extname(file)]) throw Error('Unexpected asset');
  return { type: types[extname(file)], data: readFileSync('web/' + (shared ? 'static' : 'cloud') + file) };
}

export async function browser(route, run) {
  const executable = process.argv.find(arg => arg.startsWith('--browser='))?.slice(10) || paths.find(p => existsSync(p));
  assert(executable, 'Supply a Chromium executable with --browser=...');
  const profile = mkdtempSync(join(tmpdir(), 'agentsmith-cloud-ui-'));
  const child = spawn(executable, [
    '--headless', '--no-first-run', '--no-default-browser-check', '--disable-background-networking',
    '--disable-sync', '--disable-component-update', '--disable-extensions', '--disable-gpu',
    '--user-data-dir=' + profile, '--remote-debugging-pipe', 'about:blank',
  ], { stdio: ['ignore', 'ignore', 'ignore', 'pipe', 'pipe'], windowsHide: true });
  const pending = new Map();
  let next = 0;
  let sessionId;
  let buffer = '';
  let failure;
  let downloadName;
  function send(method, params = {}, session = sessionId) {
    const id = ++next;
    return new Promise((resolve, reject) => {
      const timer = setTimeout(() => reject(Error('Timed out in ' + method)), 5000);
      pending.set(id, message => {
        clearTimeout(timer);
        pending.delete(id);
        if (message.error) reject(Error('Browser command failed in ' + method));
        else resolve(message.result);
      });
      child.stdio[3].write(JSON.stringify({ id, method, params, sessionId: session ?? undefined }) + '\0');
    });
  }
  async function respond({ requestId, request }, session) {
    const url = new URL(request.url);
    const github = url.origin === 'https://github.com' && url.pathname === '/login/oauth/authorize';
    assert(url.origin === origin || github, 'Unexpected external request');
    const { pathname } = url;
    const response = github || pathname.startsWith('/api/') || pathname.startsWith('/auth/')
      ? await route(request.method, pathname, JSON.parse(request.postData || '{}'), url.searchParams, request.headers)
      : staticFile(pathname);
    if (response.lost) return send('Fetch.failRequest', { requestId, errorReason: 'ConnectionClosed' }, session);
    const headers = {
      'Content-Type': response.type || 'application/json',
      'Content-Security-Policy': "default-src 'self'; base-uri 'none'; object-src 'none'",
      'Cache-Control': 'no-store',
      ...response.headers,
    };
    await send('Fetch.fulfillRequest', { requestId,
      responseCode: response.status || 200,
      responseHeaders: Object.entries(headers).map(([name, value]) => ({ name, value })),
      body: Buffer.from(response.data ?? JSON.stringify(response.json ?? {})).toString('base64'),
    }, session);
  }
  child.stdio[4].setEncoding('utf8');
  child.stdio[4].on('data', chunk => {
    const packets = (buffer + chunk).split('\0');
    buffer = packets.pop();
    for (const raw of packets) {
      const msg = JSON.parse(raw);
      if (msg.id) pending.get(msg.id)?.(msg);
      if (msg.method === 'Browser.downloadWillBegin') downloadName = msg.params.suggestedFilename;
      if (msg.method === 'Fetch.requestPaused') respond(msg.params, msg.sessionId).catch(error => { failure ||= error; });
      if (msg.method === 'Runtime.exceptionThrown') {
        const details = msg.params.exceptionDetails;
        failure ||= Error('Browser exception at line ' + details.lineNumber + ' · ' + details.text);
      }
      if (msg.method === 'Log.entryAdded' && msg.params.entry.source === 'security') {
        failure ||= Error('Browser security policy violation');
      }
    }
  });

  async function evaluate(expression) {
    if (failure) throw failure;
    const result = await send('Runtime.evaluate', { expression, returnByValue: true, awaitPromise: true, userGesture: true });
    if (result.exceptionDetails) throw Error('Browser evaluation failed');
    return result.result.value;
  }
  async function wait(expression, description, timeout = 4000) {
    const deadline = Date.now() + timeout;
    while (Date.now() < deadline) {
      if (await evaluate(expression)) return;
      await pause(20);
    }
    throw Error('Missing ' + description);
  }
  async function viewport(width, height = 820) {
    await send('Emulation.setDeviceMetricsOverride', { width, height, deviceScaleFactor: 1, mobile: width < 760 });
  }
  async function key(key, code, modifiers = 0) {
    for (const type of ['keyDown', 'keyUp']) {
      const text = type === 'keyDown' && key === 'Space' ? ' ' : undefined;
      await send('Input.dispatchKeyEvent', { type, key: key === 'Space' ? ' ' : key, code: key,
        text, windowsVirtualKeyCode: code, modifiers });
    }
  }
  async function hover(selector) {
    const point = await evaluate(`(() => {
      const box = document.querySelector(${JSON.stringify(selector)}).getBoundingClientRect();
      return { x: box.x + box.width / 2, y: box.y + box.height / 2 };
    })()`);
    await send('Input.dispatchMouseEvent', { type: 'mouseMoved', ...point });
  }

  async function screenshot() {
    await evaluate('document.fonts.ready.then(() => true)');
    const { data } = await send('Page.captureScreenshot', { format: 'png' });
    return data;
  }
  const go = path => send('Page.navigate', { url: origin + path });
  async function newTab(background) {
    const { targetId } = await send('Target.createTarget', { url: 'about:blank', background }, null);
    sessionId = (await send('Target.attachToTarget', { targetId, flatten: true }, null)).sessionId;
    for (const method of ['Page.enable', 'Runtime.enable', 'Log.enable', 'Fetch.enable']) await send(method);
    return targetId;
  }
  // Route responses back to the originating session even when the caller
  // has switched tabs. Background writes exercise the submit-time race.
  async function otherTab(run, background = false) {
    const first = sessionId;
    const targetId = await newTab(background);
    try {
      await run();
    } finally {
      sessionId = first;
      if (!background) await send('Page.bringToFront');
      await send('Target.closeTarget', { targetId }, null);
    }
  }
  try {
    await newTab(false);
    await send('Browser.setDownloadBehavior', { behavior: 'deny', eventsEnabled: true }, null);
    await run({ evaluate, wait, viewport, key, hover, go, otherTab, screenshot, download: () => downloadName });
    if (failure) throw failure;
  } finally {
    const closed = once(child, 'close');
    if (child.exitCode === null) {
      child.stdio[3].write(JSON.stringify({ id: ++next, method: 'Browser.close' }) + '\0');
      const kill = setTimeout(() => child.kill(), 2000);
      await closed;
      clearTimeout(kill);
    }
    rmSync(profile, { recursive: true, force: true, maxRetries: 5, retryDelay: 100 });
  }
}
