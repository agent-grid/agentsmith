// "Sync now" beside the Overview's sync pill (SPEC §7 "Sync now"): asks the
// server for a GitHub sync ahead of the regular one, shows that it runs, then
// has the page read its data again. The server decides whether one may start:
// a refusal shows its seconds, counted down, or its reason.
//
//   syncNow(ctx, github)   the control, or null while GitHub is not connected
//
// One control for the tab: it is put back into each new render of the page, so
// a refresh under a running sync or a countdown changes nothing.
import { h } from './dom.js';
import { api } from './api.js';
import * as kit from './kit/index.js';
import { announce } from './filterpicker.js';

const POLL_MS = 1500;
const GIVE_UP_MS = 120_000; // the server bounds a sync; stop asking anyway
const IDLE = 'Sync now';

let node = null, button, label, said;
let busy = false, timer = null, page = null, shown = false, focused = false;

function paint(word, text, off) {
  label.textContent = word;
  button.disabled = off;
  said.textContent = text;
  // A disabled button loses the focus: it comes back with the button, unless
  // the user has put it somewhere else since.
  const at = document.activeElement;
  if (!off && focused && (!at || at === document.body)) button.focus();
  if (!off) focused = false;
}

// say ends a sync or a refusal with its words, for the eye and the ear.
function say(text) {
  busy = false;
  paint(IDLE, text, false);
  announce(text);
}

function countdown(until) {
  const left = () => Math.ceil((until - Date.now()) / 1000);
  announce(`Too soon. Try again in ${left()} seconds.`);
  const tick = () => {
    if (left() <= 0) { busy = false; paint(IDLE, '', false); return; }
    paint(IDLE, `Too soon: try again in ${left()} s`, true);
    timer = setTimeout(tick, 1000);
  };
  tick();
}

async function start() {
  if (busy) return;
  busy = true;
  focused = document.activeElement === button;
  clearTimeout(timer);
  paint('Syncing…', '', true);
  announce('Syncing with GitHub.');
  try {
    await api.retryGitHubSync();
  } catch (e) {
    if (e.status === 429 && e.retryAfter > 0) countdown(Date.now() + e.retryAfter * 1000);
    // The server words these for the operator: allowance low, not connected.
    else say([403, 409, 429].includes(e.status) && e.message ? e.message : 'Could not start a sync.');
    return;
  }
  let g;
  for (const deadline = Date.now() + GIVE_UP_MS; ;) {
    await new Promise(r => setTimeout(r, POLL_MS));
    try { g = await api.githubSync(); } catch { say('Could not check the sync.'); return; }
    if (!g.retry_pending) break;
    if (Date.now() >= deadline) { say('The sync is taking longer than expected.'); return; }
  }
  // Quiet: a page somebody is typing in takes the new data at its next refresh.
  await page?.reload({ quiet: true });
  if (g.pause_reason) say('Sync is paused: only the GitHub allowance was read again.');
  else if (g.last_error) say('GitHub sync failed.');
  else { say(''); announce('GitHub synced.'); }
}

export function syncNow(ctx, github) {
  if (!github || !github.configured) return null;
  page = ctx;
  if (!node) {
    button = kit.action({ label: IDLE, icon: 'refresh-cw', small: true, onClick: start });
    button.dataset.key = 'sync-now';
    label = button.children[1];
    said = h('span', { class: 'sync-now-said' });
    node = h('span', { class: 'sync-now', 'data-scope': 'sync-now' }, button, said);
  }
  // ?mock=syncing, syncrefused and synclow show their state without a click.
  if (!shown && ['syncing', 'syncrefused', 'synclow'].includes(api.mode)) {
    shown = true;
    start();
  }
  return node;
}
