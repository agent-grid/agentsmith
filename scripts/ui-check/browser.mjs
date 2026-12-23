// A small driver for headless Chromium over the DevTools protocol, with no npm
// packages. A page here may load only from one origin: any other request is
// blocked and is a problem, as is every console error, exception and failed
// response that the scenario did not expect.
import { spawn } from 'node:child_process';
import { writeFile } from 'node:fs/promises';
import { setTimeout as sleep } from 'node:timers/promises';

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
    case 'Log.entryAdded': // a failed response is judged below, by its status
      return p.entry.level === 'error' && p.entry.source !== 'network' ? `browser: ${p.entry.text}` : '';
    case 'Network.responseReceived':
      return p.response.status >= 400 && !statuses.includes(p.response.status) ? `HTTP ${p.response.status}: ${p.response.url}` : '';
    case 'Network.webSocketCreated':
    case 'Fetch.requestPaused': {
      const url = p.url || p.request.url;
      return allowed(url, origin) ? '' : `request to elsewhere: ${url}`;
    }
    default: return '';
  }
}

// until polls fn until it gives something true.
export async function until(fn, what, ms = 10_000) {
  for (const end = Date.now() + ms; Date.now() < end; await sleep(50)) {
    const v = await fn();
    if (v) return v;
  }
  throw new Error(`timed out: ${what}`);
}

// launch starts the browser at bin, with its profile in dir, for pages of
// origin. start(cmd, args) is child_process.spawn or like it.
export async function launch(bin, dir, origin, start = spawn) {
  const child = start(bin, ['--remote-debugging-port=0', `--user-data-dir=${dir}`, '--hide-scrollbars', '--no-first-run',
    '--disable-background-networking', '--disable-dev-shm-usage',
    // The runner's account may not create the user namespaces that Chromium's
    // sandbox needs. This opens only our own pages, from this checkout.
    '--no-sandbox',
    // Nothing listens there, so nothing can leave; loopback needs no proxy.
    '--proxy-server=http://127.0.0.1:9', 'about:blank']);
  let err = '';
  child.stderr.on('data', d => { err = (err + d).slice(-4000); });
  const url = await until(() => {
    if (child.exitCode !== null || child.signalCode) throw new Error(`the browser stopped: ${err}`);
    return /DevTools listening on (ws:\S+)/.exec(err)?.[1];
  }, 'the browser starts', 20_000);

  const ws = new WebSocket(url);
  await new Promise((ok, no) => { ws.onopen = ok; ws.onerror = () => no(new Error('no DevTools connection')); });
  const calls = new Map(), pages = new Map();
  let seq = 0;
  ws.onmessage = ({ data }) => {
    const m = JSON.parse(data);
    if (!m.id) return pages.get(m.sessionId)?.(m.method, m.params);
    const [ok, no] = calls.get(m.id);
    calls.delete(m.id);
    if (m.error) no(new Error(m.error.message)); else ok(m.result);
  };
  ws.onclose = () => { for (const [, no] of calls.values()) no(new Error('the browser is gone')); };
  const send = (method, params = {}, sessionId) => new Promise((ok, no) => {
    calls.set(++seq, [ok, no]);
    ws.send(JSON.stringify({ id: seq, method, params, sessionId }));
  });

  // open is a new page with its own cookies and storage, in one of VIEWS.
  async function open(view) {
    const { browserContextId } = await send('Target.createBrowserContext');
    const { targetId } = await send('Target.createTarget', { url: 'about:blank', browserContextId });
    const { sessionId } = await send('Target.attachToTarget', { targetId, flatten: true });
    const cdp = (method, params) => send(method, params, sessionId);
    const page = { problems: [], statuses: [] };
    pages.set(sessionId, (method, p) => {
      const bad = problem(method, p, origin, page.statuses);
      if (bad) page.problems.push(bad);
      // A page that goes away ends its requests, so an error here is no news.
      if (method === 'Fetch.requestPaused') cdp(bad ? 'Fetch.failRequest' : 'Fetch.continueRequest', { requestId: p.requestId, ...(bad ? { errorReason: 'BlockedByClient' } : {}) }).catch(() => {});
    });
    for (const d of ['Page', 'Runtime', 'Log', 'Network']) await cdp(`${d}.enable`);
    await cdp('Fetch.enable', { patterns: [{ urlPattern: '*' }] });
    await cdp('Emulation.setDeviceMetricsOverride', { width: view.width, height: view.height, deviceScaleFactor: 1, mobile: false });
    await cdp('Emulation.setEmulatedMedia', { features: [{ name: 'prefers-color-scheme', value: view.theme }, { name: 'prefers-reduced-motion', value: 'reduce' }] });

    // run calls fn in the page. fn sees only its arguments.
    page.run = async (fn, ...args) => {
      const r = await cdp('Runtime.evaluate', { expression: `(${fn})(...${JSON.stringify(args)})`, awaitPromise: true, returnByValue: true });
      if (r.exceptionDetails) throw new Error(r.exceptionDetails.exception?.description || r.exceptionDetails.text);
      return r.result.value;
    };
    page.goto = path => cdp('Page.navigate', { url: path.startsWith('about:') ? path : origin + path });
    page.wait = (what, fn, ...args) => until(() => page.run(fn, ...args).catch(() => false), what);
    page.see = (sel, text = '') => page.wait(`${sel} with "${text}"`, (s, t) => [...document.querySelectorAll(s)].some(e => e.checkVisibility() && e.textContent.includes(t)), sel, text);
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
        return e && e !== document.body && e.checkVisibility() && r.width && r.height ? `${e.localName}#${e.id}` : '';
      });
      if (!f) page.problems.push(`no visible element has the focus after ${after}`);
      return f;
    };
    // shot checks the width and takes the whole page.
    page.shot = async file => {
      await page.run(() => document.fonts.ready.then(() => new Promise(r => requestAnimationFrame(() => requestAnimationFrame(() => r(true))))));
      const wide = await page.run(() => Math.max(document.documentElement.scrollWidth, document.body.scrollWidth));
      if (wide > view.width) page.problems.push(`scrolls sideways: ${wide} px in ${view.width}`);
      const { cssContentSize: s } = await cdp('Page.getLayoutMetrics');
      const { data } = await cdp('Page.captureScreenshot', { captureBeyondViewport: true, clip: { x: 0, y: 0, width: view.width, height: Math.min(s.height, 8000), scale: 1 } });
      await writeFile(file, Buffer.from(data, 'base64'));
    };
    page.close = () => { pages.delete(sessionId); return send('Target.disposeBrowserContext', { browserContextId }); };
    return page;
  }
  return { open };
}
