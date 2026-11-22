// Copy code and open GitHub: the click handler's two jobs, with no await
// before the link's own navigation. No imports, so it runs under Node in
// web/opengh_ui_test.go.
//
//   copyNow(text, { env }) → 'execCommand' | 'clipboard' | false
//     Synchronous. A hidden textarea and execCommand('copy') first (works on
//     plain http, and keeps the click's user activation); the clipboard API
//     is only started, never awaited, when that fails in a secure context.
//
//   watchOpen({ env, delay, onBlocked }) → cancel()
//     Call in the click handler of the <a target="_blank"> button. When the
//     new tab doesn't open (an embedded webview, a popup blocker) the page
//     keeps focus and stays visible: onBlocked runs after `delay` ms. A blur
//     or the page going hidden means it opened.
export function copyNow(text, { env = globalThis } = {}) {
  const doc = env.document;
  if (doc && typeof doc.execCommand === 'function') {
    const ta = doc.createElement('textarea');
    ta.value = text;
    ta.setAttribute('readonly', '');
    ta.setAttribute('aria-hidden', 'true');
    ta.className = 'copy-buffer';
    const before = doc.activeElement;
    doc.body.appendChild(ta);
    let ok = false;
    try {
      ta.select();
      ok = doc.execCommand('copy') === true;
    } catch {
      ok = false;
    } finally {
      ta.remove();
      if (before && typeof before.focus === 'function') before.focus();
    }
    if (ok) return 'execCommand';
  }
  const nav = env.navigator;
  if (env.isSecureContext !== false && nav && nav.clipboard && typeof nav.clipboard.writeText === 'function') {
    nav.clipboard.writeText(text).catch(() => {});
    return 'clipboard';
  }
  return false;
}

export function watchOpen({ env = globalThis, delay = 1000, onBlocked }) {
  let opened = false;
  const mark = () => { opened = true; };
  const onVis = () => { if (env.document.hidden) opened = true; };
  env.addEventListener('blur', mark);
  env.document.addEventListener('visibilitychange', onVis);
  const done = () => {
    env.removeEventListener('blur', mark);
    env.document.removeEventListener('visibilitychange', onVis);
  };
  const t = env.setTimeout(() => {
    done();
    const focused = typeof env.document.hasFocus === 'function' ? env.document.hasFocus() : true;
    if (!opened && !env.document.hidden && focused) onBlocked();
  }, delay);
  return () => { env.clearTimeout(t); done(); };
}
