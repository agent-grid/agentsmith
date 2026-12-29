// A small driver for headless Chromium over the DevTools protocol, with no npm
// packages. A page here may load only from one origin: any other request is
// blocked and is a problem, as is every console error, exception, request
// without an answer, and failed response that the scenario did not expect.
import { spawn } from 'node:child_process';
import { once } from 'node:events';
import { writeFile } from 'node:fs/promises';
import { setTimeout as sleep } from 'node:timers/promises';
import { lastWords } from './server.mjs';

export const VIEWS = [['desktop', 1280, 900], ['phone', 390, 844]].flatMap(([size, width, height]) =>
  ['light', 'dark'].map(theme => ({ name: `${size}-${theme}`, width, height, theme })));

// allowed: may a page of origin load url?
export function allowed(url, origin) {
  let u;
  try { u = new URL(url); } catch { return false; }
  return ['data:', 'blob:', 'about:'].includes(u.protocol) || u.origin === origin;
}

// problem is what a DevTools event says went wrong, or ''. statuses: the failed
// responses that are expected. Texts of the page only, never what was typed.
export function problem(method, p, origin, statuses = []) {
  switch (method) {
    case 'Runtime.consoleAPICalled':
      return ['error', 'assert'].includes(p.type) ? `console.${p.type}: ${p.args.map(a => a.value ?? a.description ?? a.type).join(' ')}` : '';
    case 'Runtime.exceptionThrown':
      return `exception: ${p.exceptionDetails.exception?.description || p.exceptionDetails.text}`;
    case 'Log.entryAdded': // network: judged below, by the status or as no answer
      return p.entry.level === 'error' && p.entry.source !== 'network' ? `browser: ${p.entry.text}` : '';
    case 'Network.responseReceived':
      return p.response.status >= 400 && !statuses.includes(p.response.status) ? `HTTP ${p.response.status}: ${p.response.url}` : '';
    case 'Network.loadingFailed': // blocked by the client: by us, and told already
      return p.canceled || p.errorText === 'net::ERR_BLOCKED_BY_CLIENT' ? '' : `no answer (${p.errorText}): ${p.url}`;
    case 'Inspector.targetCrashed': return 'the page crashed';
    case 'Network.webSocketCreated': // noticed only: Fetch does not block it
    case 'Fetch.requestPaused': {
      const url = p.url || p.request.url;
      return allowed(url, origin) ? '' : `request to elsewhere: ${url}`;
    }
    default: return '';
  }
}

// unsettled says why a page may still change, or ''. open: requests without an
// end; quiet: ms since it last changed or a request ended. The mock answers in the page after at
// most 230 ms, which no request shows.
export function unsettled({ open, quiet, text }) {
  if (open) return `${open} requests are still open`;
  const waits = /Loading.*|.*checking…/.exec(text);
  return waits ? `it still says "${waits[0].trim()}"` : quiet < 400 ? 'it keeps changing' : '';
}

// until polls fn until it gives something true.
export async function until(fn, what, ms = 10_000) {
  for (const end = Date.now() + ms; Date.now() < end; await sleep(50)) {
    const v = await fn();
    if (v) return v;
  }
  throw new Error(`timed out: ${what}`);
}

// lanes runs tasks, at most n at once, in their order. A task must not reject.
// No more are started once go() is false.
export async function lanes(n, tasks, go = () => true) {
  const left = [...tasks];
  await Promise.all(Array.from({ length: n }, async () => { while (left.length && go()) await left.shift()(); }));
}

// launch starts the browser at bin, with its profile in dir, for pages of
// origin. start(cmd, args) is child_process.spawn or like it. ended, of what it
// returns, comes when the browser ends: how, and its last words.
export async function launch(bin, dir, origin, start = spawn, mask = s => s) {
  // Always headless: the full Chrome app would open a window on the desktop of
  // whoever runs this. chrome-headless-shell takes the flag too.
  const child = start(bin, ['--headless=new', '--remote-debugging-port=0', `--user-data-dir=${dir}`, '--hide-scrollbars', '--no-first-run',
    '--disable-background-networking', '--disable-dev-shm-usage',
    // Several pages are open at once: none is slowed down for being behind.
    '--disable-background-timer-throttling', '--disable-backgrounding-occluded-windows', '--disable-renderer-backgrounding',
    // The runner's account may not create the user namespaces that Chromium's
    // sandbox needs. This opens only our own pages, from this checkout.
    '--no-sandbox',
    // Nothing listens there, so nothing can leave; loopback needs no proxy.
    '--proxy-server=http://127.0.0.1:9', 'about:blank']);
  const said = lastWords(child, mask);
  let over = '';
  const ended = once(child, 'close').then(([code, signal]) => (over = `the browser ended with ${code ?? signal}: ${said()}`), e => (over = e.message));
  const url = await until(() => {
    if (over) throw new Error(over);
    return /DevTools listening on (ws:\S+)\s/.exec(said())?.[1]; // the space: the line may come in parts
  }, 'the browser starts', 20_000);

  const ws = new WebSocket(url);
  await new Promise((ok, no) => { ws.onopen = ok; ws.onerror = () => no(new Error('no DevTools connection')); });
  const calls = new Map(), pages = new Map();
  let seq = 0, dead = false;
  ws.onmessage = ({ data }) => {
    const m = JSON.parse(data);
    if (!m.id) return pages.get(m.sessionId)?.(m.method, m.params);
    const [ok, no] = calls.get(m.id) || [() => {}, () => {}];
    calls.delete(m.id);
    if (m.error) no(new Error(m.error.message)); else ok(m.result);
  };
  const gone = () => new Error('the browser is gone');
  ws.onclose = () => { dead = true; for (const [, no] of calls.values()) no(gone()); };
  const send = (method, params = {}, sessionId) => new Promise((ok, no) => {
    if (dead) return no(gone());
    const id = ++seq;
    calls.set(id, [ok, no]);
    setTimeout(() => { if (calls.delete(id)) no(new Error(`the browser did not answer ${method}`)); }, 15_000).unref();
    ws.send(JSON.stringify({ id, method, params, sessionId }));
  });

  // open is a new page in one of VIEWS. Its browser context is made for it, like
  // a private window: cookies, storage and cache are shared with no other page.
  // So are the problems found, which come by the page's own DevTools session.
  async function open(view) {
    const { browserContextId } = await send('Target.createBrowserContext');
    const { targetId } = await send('Target.createTarget', { url: 'about:blank', browserContextId });
    const { sessionId } = await send('Target.attachToTarget', { targetId, flatten: true });
    const cdp = (method, params) => send(method, params, sessionId);
    // drop: the path of a request that gets no answer, for the self-test.
    const page = { problems: [], statuses: [], drop: '' }, requests = new Map();
    let ended = 0; // when the last request did: the page may only now act on it
    pages.set(sessionId, (method, p) => {
      if (method === 'Network.requestWillBeSent' && p.request.url.startsWith('http')) requests.set(p.requestId, p.request.url);
      const bad = problem(method, { url: requests.get(p.requestId), ...p }, origin, page.statuses);
      if ((method === 'Network.loadingFinished' || method === 'Network.loadingFailed') && requests.delete(p.requestId)) ended = Date.now();
      if (bad) page.problems.push(bad);
      // A page that goes away ends its requests, so an error here is no news.
      if (method === 'Fetch.requestPaused') {
        const errorReason = bad ? 'BlockedByClient' : page.drop && p.request.url === origin + page.drop ? 'ConnectionRefused' : undefined;
        cdp(errorReason ? 'Fetch.failRequest' : 'Fetch.continueRequest', { requestId: p.requestId, errorReason }).catch(() => {});
      }
    });
    for (const d of ['Page', 'Runtime', 'Log', 'Network', 'Inspector']) await cdp(`${d}.enable`);
    await cdp('Fetch.enable', { patterns: [{ urlPattern: '*' }] });
    await cdp('Page.addScriptToEvaluateOnNewDocument', { source: 'window.uiChanged = 0; new MutationObserver(() => { window.uiChanged = performance.now(); }).observe(document, { subtree: true, childList: true, characterData: true, attributes: true });' });
    await cdp('Emulation.setDeviceMetricsOverride', { width: view.width, height: view.height, deviceScaleFactor: 1, mobile: false });
    await cdp('Emulation.setFocusEmulationEnabled', { enabled: true }); // each page has the focus, whichever is in front
    await cdp('Emulation.setEmulatedMedia', { features: [{ name: 'prefers-color-scheme', value: view.theme }, { name: 'prefers-reduced-motion', value: 'reduce' }] });

    // run calls fn in the page. fn sees only its arguments.
    page.run = async (fn, ...args) => {
      const r = await cdp('Runtime.evaluate', { expression: `(${fn})(...${JSON.stringify(args)})`, awaitPromise: true, returnByValue: true });
      if (r.exceptionDetails) throw new Error(r.exceptionDetails.exception?.description || r.exceptionDetails.text);
      return r.result.value;
    };
    page.goto = path => cdp('Page.navigate', { url: path.startsWith('about:') ? path : origin + path });
    page.tz = timezoneId => cdp('Emulation.setTimezoneOverride', { timezoneId });
    page.wait = (what, fn, ...args) => until(() => page.run(fn, ...args).catch(e => { if (dead) throw e; }), what);
    page.see = (sel, text = '') => page.wait(`${sel} with "${text}"`, (s, t) => [...document.querySelectorAll(s)].some(e => e.checkVisibility({ opacityProperty: true, visibilityProperty: true }) && e.textContent.includes(t)), sel, text);
    page.click = async sel => {
      await page.wait(`${sel} can be clicked`, s => { const e = document.querySelector(s); return !!e && e.checkVisibility() && !e.disabled; }, sel);
      const at = await page.run(s => {
        const e = document.querySelector(s);
        e.scrollIntoView({ block: 'center', behavior: 'instant' });
        const r = e.getBoundingClientRect(), x = r.x + r.width / 2, y = r.y + r.height / 2;
        const top = document.elementFromPoint(x, y);
        return e.contains(top) ? { x, y } : null;
      }, sel);
      if (!at) throw new Error(`${sel} is covered or off the screen`);
      for (const type of ['mousePressed', 'mouseReleased']) await cdp('Input.dispatchMouseEvent', { type, ...at, button: 'left', clickCount: 1 });
    };
    page.type = text => cdp('Input.insertText', { text });
    page.press = async (key, code) => { for (const type of ['keyDown', 'keyUp']) await cdp('Input.dispatchKeyEvent', { type, key, code: key, windowsVirtualKeyCode: code, ...(key === 'Enter' && type === 'keyDown' ? { text: '\r' } : {}) }); };
    // focus is what has the focus, in words; a problem when nothing visible has.
    page.focus = async after => {
      const f = await page.run(() => {
        const e = document.activeElement, r = e?.getBoundingClientRect();
        return e && e !== document.body && e.checkVisibility({ opacityProperty: true, visibilityProperty: true }) && r.width && r.height && r.bottom > 0 && r.top < innerHeight ? `${e.localName}#${e.id}` : '';
      });
      if (!f) page.problems.push(`no visible element has the focus after ${after}`);
      return f;
    };
    // check waits until the page is settled, then looks at its width.
    page.check = async () => {
      const began = Date.now();
      let why = '';
      await until(async () => {
        // The timer: on a busy machine one of the page's own may be overdue, such
        // as the mock's answer. It is due earlier, so it runs first.
        const p = await page.run(() => document.fonts.ready.then(() => new Promise(r => { setTimeout(r, 5); })).then(() => ({ quiet: performance.now() - (window.uiChanged || 0), text: document.body.innerText })));
        why = unsettled({ open: requests.size, text: p.text, quiet: Math.min(p.quiet, Date.now() - began, Date.now() - ended) });
        return !why;
      }, 'the page settles').catch(e => { throw new Error(why ? `the page never settled: ${why}` : e.message); });
      const wide = await page.run(() => Math.max(document.documentElement.scrollWidth, document.body.scrollWidth));
      if (wide > view.width) page.problems.push(`scrolls sideways: ${wide} px in ${view.width}`);
    };
    // shot takes the whole page; with a dialog open the window, as its backdrop
    // covers no more. checked: false for a page that already failed.
    page.shot = async (file, checked = true) => {
      if (checked) await page.check();
      const dialog = await page.run(() => !!document.querySelector('dialog[open]'));
      const { cssContentSize: s } = await cdp('Page.getLayoutMetrics');
      const { data } = await cdp('Page.captureScreenshot', dialog ? {} : { captureBeyondViewport: true, clip: { x: 0, y: 0, width: view.width, height: Math.min(s.height, 8000), scale: 1 } });
      await writeFile(file, Buffer.from(data, 'base64'));
    };
    page.close = () => { pages.delete(sessionId); return send('Target.disposeBrowserContext', { browserContextId }); };
    return page;
  }
  return { open, ended, get dead() { return dead; } };
}
