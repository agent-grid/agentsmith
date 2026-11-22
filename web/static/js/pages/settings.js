// Settings holds settings only (SPEC §7): the GitHub card, Connect an agent
// (MCP tokens, SPEC §5.5), and one collapsed
// Advanced disclosure (server facts, credential sources, the write-only
// tokens, runner provider rules and, for token setups, the type-in watch
// list).
// Add machine is on Machines; the capacity target is on Capacity.
//
// Query: ?connect=1 focuses the Connect GitHub button (empty states link
// here); ?watch=1 focuses the way to add a repo; ?agent=1 focuses Connect an
// agent; ?add=1 is an old link and
// goes to Machines.
import { h } from '../dom.js';
import { api } from '../api.js';
import { pill } from '../status.js';
import * as ui from '../ui.js';
import { withIcon, setLabel } from '../icons/lucide.js';
import * as kit from '../kit/index.js';
import { cardState, CLIENT_ID_RE } from '../ghstate.js';
import { githubCard, repoAddForm, sourcesFacts } from './github.js';
import { connectCard } from './connect.js';
import { mergeWatch } from '../ticks.js';

export const refreshMs = 0; // forms: no auto-refresh

const APP_SOURCE = { server_json: 'server.json', dashboard: 'Set up here', built_in: 'Built in' };
export const title = () => 'Settings';

export async function load() {
  return api.settings();
}

// One current settings object for the page. Writes go through write(): one
// at a time (every save button is disabled while one is in flight), and the
// saved result is what every part repaints from.
export function makeStore(st) {
  const buttons = new Set();
  const listeners = new Set();
  let busy = false;
  // One save at a time: every save button stays disabled until it ends.
  async function serial(fn) {
    if (busy) throw new Error('Another save is still running. Try again in a moment.');
    busy = true;
    for (const b of buttons) b.disabled = true;
    try {
      return await fn();
    } finally {
      busy = false;
      for (const b of buttons) b.disabled = false;
      for (const fn2 of listeners) fn2(st);
    }
  }
  return {
    st,
    button(b) { buttons.add(b); b.disabled = b.disabled || busy; return b; },
    onChange(fn) { listeners.add(fn); },
    get busy() { return busy; },
    // watch: one repo tick, PATCH /api/ui/settings {watch}. The server
    // merges it; ticks on other rows may be in flight and their responses
    // can arrive in any order, so only this repo's saved state is taken
    // from the response. An older response never rewrites other rows.
    async watch(repo, want) {
      const out = await api.patchSettings({ watch: { repo, watch: want } });
      st.watched_repos = mergeWatch(st.watched_repos, repo, out.watched_repos);
      for (const fn of listeners) fn(st);
    },
    async write(patch) {
      return serial(async () => Object.assign(st, await api.saveSettings({ ...st, ...patch })));
    },
    // rules: the whole provider rule list, PATCH {provider_rules}. Held by
    // the same one-at-a-time guard as write() for the whole request, so an
    // older list can never land after a newer one, and only the rules are
    // taken from the response.
    async rules(list) {
      return serial(async () => {
        const out = await api.patchSettings({ provider_rules: list });
        st.provider_rules = out.provider_rules || [];
        return st;
      });
    },
  };
}

function msgEl() {
  return h('div', { class: 'msg', role: 'status', 'aria-live': 'polite' });
}
function say(el, kind, text) {
  el.className = `msg ${kind}`;
  el.textContent = text;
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
  const adv = { open: () => {} };
  col.appendChild(githubCard(ctx, store, adv));
  col.appendChild(connectCard(ctx, st, { demo: cardState(st) === 'demo' }));
  const advanced = advancedPanel(ctx, store);
  col.appendChild(advanced);
  // Open Advanced and focus one of its fields (the token fallback).
  adv.open = sel => {
    advanced.open = true;
    const el = advanced.querySelector(sel);
    if (!el) return;
    el.scrollIntoView({ block: 'center' });
    el.focus();
  };

  // ?connect=1 when already connected means "add repos": the picker.
  if (ctx.query.get('connect') === '1') requestAnimationFrame(() => (cardState(st) === 'connected' ? focusWatch(main, st, adv) : focusCard(main)));
  if (ctx.query.get('watch') === '1') requestAnimationFrame(() => focusWatch(main, st, adv));
  if (ctx.query.get('agent') === '1') requestAnimationFrame(() => {
    const card = main.querySelector('#connect-agent');
    if (card) { card.scrollIntoView({ block: 'start' }); const b = card.querySelector('#ca-create'); if (b) b.focus(); }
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
  if (state === 'token') { adv.open('#repo-add'); return; }
  if (state === 'connected') {
    const picker = main.querySelector('.gh-repos');
    const box = picker && picker.querySelector('input[type=checkbox]');
    if (box) box.focus();
    else if (picker) picker.dataset.focus = '1'; // focused once the list loads
    return;
  }
  focusCard(main);
}

// One write-only token field. kind: poll | provision.
function tokenField(ctx, { kind, label, isSet, help }) {
  const id = `token-${kind}`;
  const status = isSet ? pill('pass', 'Set') : null;
  const input = h('input', { id, type: 'password', autocomplete: 'off', spellcheck: 'false', class: 'mono', placeholder: isSet ? 'Paste a new token to replace it' : 'github_pat_…', style: 'flex:1' });
  const save = h('button', { class: 'btn', type: 'submit' }, isSet ? 'Replace' : 'Save');
  const msg = msgEl();
  const form = h('form', { class: 'row' }, input, save);
  form.addEventListener('submit', async e => {
    e.preventDefault();
    const token = input.value.trim();
    if (!token) { say(msg, 'err', 'Paste a token first.'); return; }
    save.disabled = true;
    try {
      await api.setToken(token, kind);
      input.value = '';
      say(msg, 'ok', 'Saved.');
      setTimeout(() => ctx.reload({ quiet: true, force: true }), 900);
    } catch (err) {
      say(msg, 'err', err.message);
    } finally {
      save.disabled = false;
    }
  });
  let clearBtn = null;
  if (isSet) {
    let armed = false, armT = null;
    clearBtn = h('button', { class: 'btn danger small', type: 'button' }, withIcon('trash-2', 'Remove'));
    clearBtn.addEventListener('click', async () => {
      if (!armed) {
        armed = true;
        clearBtn.classList.add('armed');
        setLabel(clearBtn, 'Click again to remove');
        armT = setTimeout(() => { armed = false; clearBtn.classList.remove('armed'); setLabel(clearBtn, 'Remove'); }, 6000);
        return;
      }
      clearTimeout(armT);
      clearBtn.disabled = true;
      try {
        await api.clearToken(kind);
        say(msg, 'ok', 'Removed.');
        setTimeout(() => ctx.reload({ quiet: true, force: true }), 700);
      } catch (err) {
        // Disarm: a failed removal must not leave a one-click removal behind.
        armed = false;
        clearBtn.classList.remove('armed');
        setLabel(clearBtn, 'Remove');
        say(msg, 'err', err.message);
        clearBtn.disabled = false;
      }
    });
  }
  return h('div', { class: 'field' },
    h('div', { class: 'row' }, h('label', { for: id, class: 'flabel' }, label), status,
      kit.infoTip(help, { label: `About the ${label.toLowerCase()}` }), h('span', { class: 'spacer', style: 'flex:1' }), clearBtn),
    form,
    msg);
}

// Advanced: one quiet disclosure, collapsed by default.
function advancedPanel(ctx, store) {
  const st = store.st;
  const demo = cardState(st) === 'demo';
  const fact = (k, v) => [h('dt', null, k), h('dd', null, v === null || v === undefined || v === '' ? kit.dash() : v)];
  const app = st.github_app || {};
  const cand = app.candidate || null;
  const facts = h('dl', { class: 'kv' },
    fact('Join URL', st.public_url ? h('span', { class: 'mono' }, st.public_url) : null),
    fact('GitHub App', app.client_id ? h('span', { class: 'row', style: 'gap:6px' }, h('span', { class: 'mono' }, app.client_id), h('span', { class: 'tag' }, APP_SOURCE[app.client_id_source] || 'Set')) : null),
    cand ? fact('Pending Client ID', h('span', { class: 'mono' }, cand.client_id)) : null,
    fact('GitHub sync interval', st.poll_interval_s ? `${st.poll_interval_s} s` : null),
    fact('Job history import window', st.backfill_hours ? `${st.backfill_hours} h` : null),
    sourcesFacts(st).map(([k, v]) => fact(k, v)));
  const sections = [h('div', { class: 'adv-section' }, h('h3', null, 'Server'), facts)];
  if (!demo) sections.push(ownAppSection(ctx, app));
  // Demo mode disables the pasted tokens (SPEC §4.1).
  if (!demo) {
    sections.push(h('div', { class: 'adv-section' }, h('h3', null, 'Tokens'),
      tokenField(ctx, {
        kind: 'poll',
        label: 'Poll token',
        isSet: st.github_token_set,
        help: ['Fine-grained: Actions: read on the watched repos, plus Administration: read for runners.',
          'Used only without an app connection. Or pipe it to agentsmith server github set-token.'],
      }),
      tokenField(ctx, {
        kind: 'provision',
        label: 'Provision token',
        isSet: st.provision_token_set,
        help: ['Administration: write on only the repos where runners may register.',
          'The only credential that registers runners once GitHub is connected as an app.'],
      })));
  }
  sections.push(providerRulesSection(store));
  // The type-in watch list is the fallback for token setups only: with an
  // app connection, the card's repo picker adds repos.
  if (cardState(st) === 'token') sections.push(h('div', { class: 'adv-section' }, h('h3', null, 'Watched repositories'), repoAddForm(store)));
  return h('details', { class: 'facts advanced', id: 'advanced' },
    h('summary', null, 'Advanced'),
    sections);
}

// Advanced → Runner providers (SPEC.md §3.1.1): label rules checked before
// the maintained mapping. A job outside the fleet whose label or runner name
// starts with the prefix is shown as the named provider. The list is saved
// whole with PATCH {provider_rules}.
const MAX_RULES = 50;
export function providerRulesSection(store) {
  const msg = msgEl();
  const list = h('div', { class: 'rules' });
  const row = (r = { prefix: '', name: '' }) => {
    const n = list.children.length + 1;
    const prefix = h('input', { type: 'text', class: 'mono rule-prefix', value: r.prefix, placeholder: 'acme-runner-', autocomplete: 'off', spellcheck: 'false', 'aria-label': `Rule ${n}: label or runner name prefix` });
    const name = h('input', { type: 'text', class: 'rule-name', value: r.name, placeholder: 'Provider name', autocomplete: 'off', maxlength: 40, 'aria-label': `Rule ${n}: provider name` });
    const remove = h('button', { class: 'btn ghost small', type: 'button', 'aria-label': `Remove rule ${n}` }, withIcon('trash-2', 'Remove'));
    const el = h('div', { class: 'row rule' }, prefix, h('span', { class: 'muted', 'aria-hidden': 'true' }, '→'), name, remove);
    remove.addEventListener('click', () => { el.remove(); addBtn.disabled = false; syncHint(); });
    list.appendChild(el);
    return prefix;
  };
  for (const r of store.st.provider_rules || []) row(r);
  // One line while the list is empty; it goes once a rule row exists.
  const hint = h('p', { class: 'muted small rules-hint' }, 'No rules: built-in providers only.');
  const syncHint = () => { hint.hidden = list.children.length > 0; };
  syncHint();
  const addBtn = h('button', { class: 'btn small', type: 'button' }, withIcon('plus', 'Add rule'));
  addBtn.disabled = list.children.length >= MAX_RULES;
  addBtn.addEventListener('click', () => {
    row().focus();
    addBtn.disabled = list.children.length >= MAX_RULES;
    syncHint();
  });
  const save = store.button(h('button', { class: 'btn', type: 'submit' }, 'Save rules'));
  const form = h('form', null, list, h('div', { class: 'row' }, addBtn, save));
  form.addEventListener('submit', async e => {
    e.preventDefault();
    const rules = [...list.querySelectorAll('.rule')].map(el => ({
      prefix: el.querySelector('.rule-prefix').value.trim(),
      name: el.querySelector('.rule-name').value.trim(),
    })).filter(r => r.prefix || r.name);
    const bad = rules.findIndex(r => !r.prefix || !r.name);
    if (bad >= 0) { say(msg, 'err', `Rule ${bad + 1}: fill in both the prefix and the name.`); return; }
    try {
      await store.rules(rules);
      say(msg, 'ok', rules.length ? 'Saved. Jobs are reclassified on the next refresh.' : 'Rules cleared.');
    } catch (err) {
      say(msg, 'err', err.message);
    }
  });
  return h('div', { class: 'adv-section' },
    h('div', { class: 'row' }, h('h3', null, 'Runner providers'),
      kit.infoTip('A job outside the fleet whose label or runner name starts with a prefix is shown as that provider, before the built-in ones (Blacksmith, Depot, GitHub-hosted and others).',
        { label: 'About runner provider rules', key: 'settings:provider-rules' })),
    hint, form, msg);
}

// Advanced → Use your own GitHub App: paste its Client ID. Connect GitHub
// then uses it; it replaces nothing until you connect and confirm.
function ownAppSection(ctx, app) {
  const head = h('h3', null, 'Use your own GitHub App');
  if (app.client_id_source === 'server_json') {
    return h('div', { class: 'adv-section own-app' }, head,
      h('p', { class: 'small muted' }, 'This server is set to use its own app.'));
  }
  const cand = app.candidate || null;
  const mine = app.client_id_source === 'dashboard';
  const msg = msgEl();
  const input = h('input', { id: 'own-client-id', type: 'text', class: 'mono', placeholder: 'Iv23li…', autocomplete: 'off', spellcheck: 'false', maxlength: 66, 'aria-label': 'Client ID' });
  const save = h('button', { class: 'btn', type: 'submit' }, 'Save');
  const form = h('form', { class: 'row', novalidate: true }, input, save);
  form.addEventListener('submit', async e => {
    e.preventDefault();
    const v = input.value.trim();
    if (!CLIENT_ID_RE.test(v)) { say(msg, 'err', 'A Client ID starts with Iv.'); input.focus(); return; }
    save.disabled = true;
    try {
      await api.githubAppSave({ client_id: v });
      say(msg, 'ok', 'Saved. Connect GitHub to use it.');
      setTimeout(() => ctx.reload({ quiet: true, force: true }), 900);
    } catch (err) {
      say(msg, 'err', err.message);
      save.disabled = false;
    }
  });
  let current = null;
  if (cand || mine) {
    const id = cand ? cand.client_id : app.client_id;
    let drop = null;
    if (cand) {
      drop = h('button', { class: 'btn link small', type: 'button' }, 'Use the built-in app');
      drop.addEventListener('click', async () => {
        try { await api.githubAppClear(); ctx.reload({ quiet: true, force: true }); } catch (err) { say(msg, 'err', err.message); }
      });
    }
    current = h('div', { class: 'row small' }, h('span', { class: 'muted' }, cand ? 'Saved:' : 'In use:'), h('span', { class: 'mono' }, id), drop);
  }
  return h('div', { class: 'adv-section own-app' }, head,
    h('p', { class: 'small muted' }, 'Find the Client ID on your GitHub App\'s page, under About. ',
      h('a', { href: 'https://github.com/settings/apps', target: '_blank', rel: 'noopener noreferrer' }, 'Open your GitHub Apps')),
    current,
    h('label', { for: 'own-client-id', class: 'vh' }, 'Client ID'),
    form, msg);
}
