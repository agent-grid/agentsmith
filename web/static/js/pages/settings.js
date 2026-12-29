// Settings is five cards (SPEC §7): GitHub, On-demand runners (SPEC §3.7),
// with what its dry run would start in a panel below it, Machine costs (SPEC
// §3.9), Alarms (SPEC §3.11), and Connect an agent (MCP tokens, SPEC §5.5). Nothing else: your own GitHub App is in the GitHub
// card's ⋯ menu, the runner token is asked for in Add machine, provider rules
// are on Jobs (Manage providers), the poll token is CLI-only, and the
// server's facts are in `agentsmith server doctor`.
// Add machine is on Machines; the capacity target is on Capacity.
//
// Query: ?connect=1 focuses the Connect GitHub button (empty states link
// here); ?watch=1 focuses the way to add a repo; ?agent=1 focuses Connect an
// agent; ?burst=1 goes to On-demand runners, ?burst=dry_run to
// what would start, if there is a dry run; ?costs=1 goes to Machine costs; ?add=1 is an old link and goes to
// Machines. In mock mode, ?mock=createtoken opens the Create token
// form, filled in, and ?mock=created its Created view.
import { h } from '../dom.js';
import { api } from '../api.js';
import * as ui from '../ui.js';
import { cardState } from '../ghstate.js';
import { githubCard } from './github.js';
import { connectCard } from './connect.js';
import { burstCard, dryRunPanel } from '../burst.js';
import { scalerCard, scalerOffPanel } from '../scaler.js';
import { costCard } from '../costs.js';
import { alarmsCard } from '../alarms.js';
import { billImport } from '../cloudbill.js';
import { makeStore } from '../settingsstore.js';

export const refreshMs = 0; // forms: no auto-refresh

export const title = () => 'Settings';

// While the settings take long, the page has nothing but "loading". After
// slowMs the off switch of the start and stop of machines is put there, and
// taken away when the answer or the error comes, and a switch-off that was
// started there has ended: the page then shows its own.
// Not over a page that is already shown (a reload after a save).
export async function load(ctx, slowMs = 5000) {
  let panel = null;
  const main = ctx && ctx.main;
  const timer = setTimeout(() => {
    if (!main || (main.querySelector && main.querySelector('#scaler'))) return;
    panel = scalerOffPanel({ loading: true });
    main.appendChild(panel);
  }, slowMs);
  try {
    return await api.settings();
  } finally {
    clearTimeout(timer);
    // Its "Switch off" may still be out: the panel stays until that has
    // ended (10 seconds at most), so that how it went is always said. The
    // card that comes then says it again.
    if (panel && panel.busy) await panel.busy;
    if (panel) panel.remove();
  }
}

export { makeStore };

// The settings can't be loaded, so no card can be shown. Switching the start
// and stop of machines off must not depend on that. Not for a session that
// is gone: the login page comes then.
// Also for a 404: an old server, or something in front of it, and the
// machines may be started and stopped all the same.
export const loadFailed = (ctx, err) => (err && err.status === 401 ? null : scalerOffPanel());

let mockCreateShown = false;

// A made-up created token for ?mock=created; never a real one.
function mockCreated() {
  return { id: 'tk_mock', name: 'claude-laptop-2', scope: 'read', state: 'active', token: 'ask_MOCKTOKENNOTREAL',
    expires_at: new Date(Date.now() + 90 * 864e5).toISOString() };
}

export function view(ctx, st) {
  // Old links to Settings → Add machine go to the dialog on Machines.
  if (ctx.query.get('add') === '1') {
    location.replace('#/machines?add=1');
    return;
  }
  const main = ctx.main;
  main.appendChild(ui.pageHead(ctx, 'Settings'));
  const col = h('div', { class: 'settings-col' });
  main.appendChild(col);

  const store = makeStore(st);
  const adv = { open: sel => { const el = main.querySelector(sel); if (el) { el.scrollIntoView({ block: 'center' }); el.focus(); } } };
  col.appendChild(githubCard(ctx, store, adv));
  // Right under GitHub: its off switch must be easy to reach.
  if (st.scaler) col.appendChild(scalerCard(store, ctx, { demo: cardState(st) === 'demo' }));
  // ?mock=createtoken: the Create token form, filled in, once per page load.
  const create = api.mode === 'createtoken' && !mockCreateShown ? 'claude-laptop-2' : '';
  if (create) mockCreateShown = true;
  // ?mock=created: the Created view of a mock token, once per page load.
  const created = api.mode === 'created' && !mockCreateShown ? mockCreated() : null;
  if (created) mockCreateShown = true;
  let dryRun = null;
  if (st.burst) {
    const card = col.appendChild(burstCard(store, ctx));
    dryRun = dryRunPanel(store, () => card.querySelector('#burst-mode').focus());
    col.appendChild(dryRun.el);
  }
  const costs = col.appendChild(costCard(ctx, store, billImport()));
  col.appendChild(alarmsCard(ctx));
  col.appendChild(connectCard(ctx, store, { demo: cardState(st) === 'demo', create, created }));

  // ?connect=1 when already connected means "add repos": the picker.
  if (ctx.query.get('connect') === '1') requestAnimationFrame(() => (cardState(st) === 'connected' ? focusWatch(main, st, adv) : focusCard(main)));
  if (ctx.query.get('watch') === '1') requestAnimationFrame(() => focusWatch(main, st, adv));
  const burst = ctx.query.get('burst');
  if (burst === '1' || burst === 'dry_run') requestAnimationFrame(() => {
    const panel = burst === 'dry_run' && main.querySelector('#burst-dry-run:not([hidden])');
    if (panel) { panel.scrollIntoView({ block: 'start' }); panel.focus({ preventScroll: true }); return; }
    const card = main.querySelector('#burst');
    if (card) { card.scrollIntoView({ block: 'start' }); card.querySelector('select').focus(); }
  });
  if (ctx.query.get('costs') === '1') requestAnimationFrame(() => costs.scrollIntoView({ block: 'start' }));
  if (ctx.query.get('agent') === '1') requestAnimationFrame(async () => {
    const card = main.querySelector('#connect-agent');
    if (!card) return;
    card.scrollIntoView({ block: 'start' });
    const b = card.querySelector('#ca-create');
    if (b) b.focus();
    // The panel above it grows with its first answer: go there again, unless
    // the reader went elsewhere meanwhile.
    const y = window.scrollY, at = document.activeElement;
    await dryRun?.first;
    if (window.scrollY === y && document.activeElement === at) card.scrollIntoView({ block: 'start' });
  });
}

// ?connect=1: the Connect GitHub button, or the card's first control when
// GitHub is already connected.
function focusCard(main) {
  const card = main.querySelector('#github');
  if (!card) return;
  const el = card.querySelector('#gh-connect') || card.querySelector('button, input, a[href]');
  card.scrollIntoView({ block: 'start' });
  if (el) el.focus();
}

// ?watch=1 (Repos and Jobs "Add repository"): the repo picker when an app is
// connected, the type-in field for token setups, else Connect GitHub.
function focusWatch(main, st, adv) {
  const state = cardState(st);
  if (state === 'token' || state === 'apptoken') { adv.open('#repo-add'); return; }
  if (state === 'connected') {
    const picker = main.querySelector('.gh-repos');
    const box = picker && picker.querySelector('input[type=checkbox]');
    if (box) box.focus();
    else if (picker) picker.dataset.focus = '1'; // focused once the list loads
    return;
  }
  focusCard(main);
}
