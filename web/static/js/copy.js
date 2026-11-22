// copyText: put text on the clipboard from a click handler, wherever the
// dashboard is served. No imports, so the order runs under Node in
// web/copy_ui_test.go.
//
//   copyText(text, { env, container }) → Promise<'clipboard' | 'execCommand' | false>
//     1. navigator.clipboard.writeText: only in a secure context (https or
//        loopback), so not on a dashboard reached over plain http on a
//        tailnet address, the usual case.
//     2. A hidden, read-only textarea and document.execCommand('copy'). It
//        goes inside `container` (the open modal dialog), because a modal
//        makes the rest of the page inert and its text unselectable.
//     3. false: the caller selects the text and says how to copy it.
//   env defaults to globalThis (tests pass fakes).
export async function copyText(text, { env = globalThis, container } = {}) {
  const nav = env.navigator;
  if (env.isSecureContext !== false && nav && nav.clipboard && typeof nav.clipboard.writeText === 'function') {
    try {
      await nav.clipboard.writeText(text);
      return 'clipboard';
    } catch {
      // Denied or unavailable: try the next way.
    }
  }
  const doc = env.document;
  if (!doc || typeof doc.execCommand !== 'function') return false;
  const ta = doc.createElement('textarea');
  ta.value = text;
  ta.setAttribute('readonly', '');
  ta.setAttribute('aria-hidden', 'true');
  ta.className = 'copy-buffer';
  const host = container || doc.body;
  const before = doc.activeElement;
  host.appendChild(ta);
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
  return ok ? 'execCommand' : false;
}
