// Copy code and open GitHub: the click handler's two jobs, with no await
// before the link's own navigation. No imports, so it runs under Node in
// web/opengh_ui_test.go.
//
//   copyNow(text, { env }) → 'execCommand' | 'clipboard' | false
//     Synchronous. A hidden textarea and execCommand('copy') first (works on
//     plain http, and keeps the click's user activation); the clipboard API
//     is only started, never awaited, when that fails in a secure context.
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
