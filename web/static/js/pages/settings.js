// Settings: GitHub tokens (write-only), watched repos, prices, merges/day
// target, and Add machine (join token; command shown once).
import { h } from '../dom.js';
import { api } from '../api.js';
import { pill } from '../status.js';
import * as ui from '../ui.js';
import { withIcon, setLabel } from '../icons/lucide.js';

export const refreshMs = 0; // forms: no auto-refresh
export const title = () => 'Settings';

const REPO_RE = /^[A-Za-z0-9_.-]+\/[A-Za-z0-9_.-]+$/;

export async function load() {
  return api.settings();
}

// One current settings object for the page. Writes go through write(): one
// at a time (every save button is disabled while one is in flight), and the
// saved result is what every panel repaints from.
function makeStore(st) {
  const buttons = new Set();
  const listeners = new Set();
  let busy = false;
  return {
    st,
    button(b) { buttons.add(b); b.disabled = busy; return b; },
    onChange(fn) { listeners.add(fn); },
    get busy() { return busy; },
    async write(patch) {
      if (busy) throw new Error('Another save is still running. Try again in a moment.');
      busy = true;
      for (const b of buttons) b.disabled = true;
      try {
        const out = await api.saveSettings({ ...st, ...patch });
        Object.assign(st, out);
        for (const fn of listeners) fn(st);
        return st;
      } finally {
        busy = false;
        for (const b of buttons) b.disabled = false;
      }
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
  const main = ctx.main;
  main.appendChild(ui.pageHead(ctx, 'Settings'));
  const grid = h('div', { class: 'grid-even' });
  main.appendChild(grid);
  const left = h('div'), right = h('div');
  grid.append(left, right);

  const store = makeStore(st);
  left.appendChild(tokenPanel(ctx, st));
  left.appendChild(reposPanel(ctx, store));
  left.appendChild(numbersPanel(ctx, store));
  right.appendChild(addMachinePanel(ctx, store));
  right.appendChild(ui.panel('Server', h('dl', { class: 'kv' },
    h('dt', null, 'Public URL'), h('dd', null, st.public_url || 'n/a'),
    h('dt', null, 'Poll interval'), h('dd', null, `${st.poll_interval_s} s`),
    h('dt', null, 'Backfill'), h('dd', null, `${st.backfill_hours} h`))));
  if (ctx.query.get('add') === '1') {
    requestAnimationFrame(() => {
      const el = document.getElementById('add-machine');
      if (el) el.scrollIntoView({ block: 'start' });
    });
  }
}

// One write-only token field. kind: poll | provision.
function tokenField(ctx, { kind, label, isSet, help }) {
  const status = isSet ? pill('pass', 'configured') : pill('offline', 'not set');
  const input = h('input', { type: 'password', autocomplete: 'off', spellcheck: 'false', class: 'mono', placeholder: isSet ? 'paste a new token to replace it' : 'github_pat_…', 'aria-label': label, style: 'flex:1' });
  const save = h('button', { class: 'btn primary', type: 'submit' }, isSet ? 'Replace' : 'Save');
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
      say(msg, 'ok', 'Saved. The token is stored on the server and never shown again.');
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
    clearBtn = h('button', { class: 'btn danger', type: 'button' }, withIcon('trash-2', 'Remove'));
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
    h('div', { class: 'row' }, h('span', { class: 'flabel', style: 'color:var(--as-text-muted)' }, label), status, h('span', { class: 'spacer', style: 'flex:1' }), clearBtn),
    form,
    h('div', { class: 'help' }, help),
    msg);
}

function tokenPanel(ctx, st) {
  return ui.panel('GitHub', h('div', null,
    tokenField(ctx, {
      kind: 'poll',
      label: 'GitHub token',
      isSet: st.github_token_set,
      help: 'Write-only. A fine-grained token with Actions: read on the watched repos; add Administration: read to list runners. You can also pipe it to agentsmith server github set-token.',
    }),
    tokenField(ctx, {
      kind: 'provision',
      label: 'Runner provisioning token (optional)',
      isSet: st.provision_token_set,
      help: 'A separate token with Administration: write on only the repos where Agent Smith may register runners. When it is not set, the GitHub token above is used.',
    })));
}

function reposPanel(ctx, store) {
  const list = h('ul', { class: 'list-edit' });
  const msg = msgEl();
  const input = h('input', { type: 'text', class: 'mono', placeholder: 'owner/repo', 'aria-label': 'Repo to watch', style: 'flex:1', autocomplete: 'off', spellcheck: 'false' });
  const save = async next => {
    try {
      await store.write({ watched_repos: next });
      say(msg, 'ok', 'Saved. New repos are picked up on the next poll.');
    } catch (err) {
      say(msg, 'err', err.message);
    }
  };
  const paint = () => {
    const repos = store.st.watched_repos || [];
    list.textContent = '';
    if (!repos.length) {
      list.appendChild(h('li', null, h('span', { class: 'muted' }, 'No repos watched yet. Add one below as owner/repo.')));
    }
    for (const r of repos) {
      const rm = store.button(h('button', { class: 'btn ghost small', type: 'button', 'aria-label': `Remove ${r}`, title: `Stop watching ${r}` }, withIcon('x', 'Remove')));
      rm.addEventListener('click', () => save(repos.filter(x => x !== r)));
      list.appendChild(h('li', null, h('span', { class: 'mono' }, r), rm));
    }
  };
  paint();
  store.onChange(paint);
  const form = h('form', { class: 'row' }, input, store.button(h('button', { class: 'btn', type: 'submit' }, withIcon('plus', 'Add'))));
  form.addEventListener('submit', e => {
    e.preventDefault();
    const repos = store.st.watched_repos || [];
    const v = input.value.trim().replace(/^https:\/\/github\.com\//, '').replace(/\.git$/, '').replace(/\/$/, '');
    if (!REPO_RE.test(v)) { say(msg, 'err', 'Use the form owner/repo, for example acme/web.'); return; }
    if (repos.includes(v)) { say(msg, 'err', `${v} is already watched.`); return; }
    input.value = '';
    save([...repos, v]);
  });
  return ui.panel('Watched repos', h('div', null, list, form, msg,
    h('p', { class: 'help small faint', style: 'margin:6px 0 0' }, 'Jobs are read from these repos through the GitHub API. Whole-org watch is not supported yet.')));
}

function numbersPanel(ctx, store) {
  const st = store.st;
  const prices = st.price_per_minute_usd || {};
  const msg = msgEl();
  const priceInput = (k, label) => h('div', { class: 'field', style: 'margin:0' },
    h('label', { for: `price-${k}` }, label),
    h('input', { id: `price-${k}`, type: 'number', min: 0, step: '0.001', class: 'mono', value: prices[k] ?? '', style: 'width:110px', 'data-key': k }));
  const target = h('input', { id: 'target', type: 'number', min: 0, step: '0.5', class: 'mono', value: st.merges_per_day_target, style: 'width:110px' });
  const form = h('form', null,
    h('div', { class: 'field' },
      h('span', { class: 'flabel' }, 'Price per minute, USD (for the estimated cloud cost)'),
      h('div', { class: 'row' }, priceInput('linux', 'Linux'), priceInput('macos', 'macOS'), priceInput('windows', 'Windows')),
      h('div', { class: 'help' }, 'Defaults are example list prices for the smallest GitHub-hosted runners. The dashboard only uses them to estimate what fleet minutes would cost on hosted runners.')),
    h('div', { class: 'field' },
      h('label', { for: 'target' }, 'Merges per day target'),
      target,
      h('div', { class: 'help' }, '0 uses the observed rate (default-branch pushes per day). Capacity estimates load and headroom at this target.')),
    h('div', { class: 'row' }, store.button(h('button', { class: 'btn primary', type: 'submit' }, 'Save')), msg));
  form.addEventListener('submit', async e => {
    e.preventDefault();
    const p = {};
    for (const el of form.querySelectorAll('input[data-key]')) {
      const v = el.value.trim();
      if (v === '') continue;
      const num = Number(v);
      if (!Number.isFinite(num) || num < 0) { say(msg, 'err', 'Prices must be numbers of 0 or more.'); return; }
      p[el.getAttribute('data-key')] = num;
    }
    const t = Number(target.value);
    if (!Number.isFinite(t) || t < 0) { say(msg, 'err', 'The target must be 0 or more.'); return; }
    try {
      await store.write({ price_per_minute_usd: { ...(store.st.price_per_minute_usd || {}), ...p }, merges_per_day_target: t });
      say(msg, 'ok', 'Saved.');
    } catch (err) {
      say(msg, 'err', err.message);
    }
  });
  return ui.panel('Prices and target', form);
}

// Longest lifetime, in minutes, of a join token that creates a runner.
const RUNNER_JOIN_TTL = 60;

// minutesText(60) → "1 hour", minutesText(120) → "2 hours", minutesText(90) → "90 minutes".
function minutesText(m) {
  if (m % 60) return `${m} minute${m === 1 ? '' : 's'}`;
  const hours = m / 60;
  return `${hours} hour${hours === 1 ? '' : 's'}`;
}

function addMachinePanel(ctx, store) {
  const body = h('div');
  const ttl = h('select', { id: 'jt-ttl' }, [[15, '15 minutes'], [60, '1 hour'], [240, '4 hours'], [1440, '1 day'], [10080, '7 days']].map(([v, t]) => h('option', { value: v, selected: v === 60 }, t)));
  const uses = h('input', { id: 'jt-uses', type: 'number', min: 1, max: 50, value: 1, class: 'mono', style: 'width:80px' });
  const want = h('input', { type: 'checkbox', id: 'jt-runner' });
  const repo = h('select', { id: 'jt-repo' });
  const fillRepos = () => {
    const repos = store.st.watched_repos || [];
    const keep = repo.value;
    repo.textContent = '';
    if (!repos.length) repo.appendChild(h('option', { value: '' }, 'watch a repo first'));
    for (const r of repos) repo.appendChild(h('option', { value: r, selected: r === keep }, r));
    repo.disabled = !repos.length;
  };
  fillRepos();
  store.onChange(fillRepos);
  const labels = h('input', { id: 'jt-labels', type: 'text', class: 'mono', placeholder: 'mac-fleet, fast', style: 'width:100%' });
  const count = h('input', { id: 'jt-count', type: 'number', min: 1, max: 8, value: 1, class: 'mono', style: 'width:80px' });
  const noDefault = h('input', { type: 'checkbox', id: 'jt-nodefault' });
  const spec = h('div', { class: 'hidden', style: 'border-left:2px solid var(--as-border-strong);padding-left:12px;margin-bottom:12px' },
    h('div', { class: 'field' }, h('div', { class: 'help', id: 'jt-runner-limits' },
      `Uses is 1 and the token expires within ${minutesText(RUNNER_JOIN_TTL)}: a runner join token registers a runner on your repo, so it is single-use and short-lived.`)),
    h('div', { class: 'field' }, h('label', { for: 'jt-repo' }, 'Repo (from the watch list)'), repo),
    h('div', { class: 'field' }, h('label', { for: 'jt-labels' }, 'Extra labels, comma separated'), labels),
    h('div', { class: 'row', style: 'margin-bottom:12px' },
      h('div', { class: 'field', style: 'margin:0' }, h('label', { for: 'jt-count' }, 'Runners'), count),
      h('label', { class: 'row small', style: 'margin-top:16px' }, noDefault, 'No default labels (drop self-hosted, OS and arch)')));
  // A runner join token is single-use and expires within RUNNER_JOIN_TTL
  // minutes (the server enforces the same limits).
  // Unticking brings back the plain token's Uses and lifetime.
  let usesBefore = uses.value;
  let ttlBefore = ttl.value;
  want.addEventListener('change', () => {
    spec.classList.toggle('hidden', !want.checked);
    if (want.checked) {
      usesBefore = uses.value;
      ttlBefore = ttl.value;
      uses.value = 1;
      if (Number(ttl.value) > RUNNER_JOIN_TTL) ttl.value = String(RUNNER_JOIN_TTL);
    } else {
      uses.value = usesBefore;
      ttl.value = ttlBefore;
    }
    uses.disabled = want.checked;
    for (const o of ttl.options) o.disabled = want.checked && Number(o.value) > RUNNER_JOIN_TTL;
  });
  const msg = msgEl();
  const out = h('div');
  const go = h('button', { class: 'btn primary', type: 'submit' }, withIcon('terminal', 'Create join command'));
  const form = h('form', null,
    h('div', { class: 'row', style: 'margin-bottom:12px' },
      h('div', { class: 'field', style: 'margin:0' }, h('label', { for: 'jt-ttl' }, 'Expires after'), ttl),
      h('div', { class: 'field', style: 'margin:0' }, h('label', { for: 'jt-uses' }, 'Uses'), uses)),
    h('label', { class: 'row', style: 'margin-bottom:10px' }, want, 'Also create a managed runner on the machine'),
    spec,
    h('div', { class: 'row' }, go, msg));
  form.addEventListener('submit', async e => {
    e.preventDefault();
    const req = { ttl_minutes: Number(ttl.value), uses: Number(uses.value) || 1 };
    if (!(req.uses >= 1 && req.uses <= 50)) { say(msg, 'err', 'Uses must be 1 to 50.'); return; }
    if (want.checked) {
      if (req.uses !== 1 || req.ttl_minutes > RUNNER_JOIN_TTL) { say(msg, 'err', `A runner join token is single-use and expires within ${minutesText(RUNNER_JOIN_TTL)}.`); return; }
      if (!repo.value) { say(msg, 'err', 'Add a watched repo first; runners can only be created for watched repos.'); return; }
      const ls = labels.value.split(',').map(x => x.trim()).filter(Boolean);
      if (ls.some(l => !/^[A-Za-z0-9_.-]{1,64}$/.test(l))) { say(msg, 'err', 'Labels may use letters, digits, dot, dash and underscore.'); return; }
      const c = Number(count.value) || 1;
      if (!(c >= 1 && c <= 8)) { say(msg, 'err', 'Runners must be 1 to 8.'); return; }
      if (noDefault.checked && !ls.length) { say(msg, 'err', 'With no default labels, add at least one label so jobs can target the runner.'); return; }
      req.runner = { repo: repo.value, count: c };
      if (ls.length) req.runner.labels = ls;
      if (noDefault.checked) req.runner.no_default_labels = true;
    }
    go.disabled = true;
    say(msg, '', '');
    try {
      const res = await api.createJoinToken(req);
      out.textContent = '';
      out.appendChild(commandBox(res, req.uses));
    } catch (err) {
      // e.g. 403 when the server is on plain HTTP without the admin's opt-in:
      // show the server's message as-is.
      say(msg, 'err', err.message);
    } finally {
      go.disabled = false;
    }
  });
  body.append(
    h('p', { class: 'muted', style: 'margin:0 0 12px' }, 'Creates a join token and a one-line command. Paste it on the new machine: it installs agentsmith, enrolls, and starts the agent. The machine appears within 15 s.'),
    form, out);
  const p = ui.panel('Add machine', body);
  p.id = 'add-machine';
  return p;
}

function commandBox(res, uses) {
  const pre = h('pre', { class: 'mono' }, res.command);
  const copy = h('button', { class: 'btn', type: 'button' }, withIcon('copy', 'Copy'));
  copy.addEventListener('click', async () => {
    try {
      await navigator.clipboard.writeText(res.command);
      setLabel(copy, 'Copied');
    } catch {
      const r = document.createRange();
      r.selectNodeContents(pre);
      const s = window.getSelection();
      s.removeAllRanges(); s.addRange(r);
      setLabel(copy, 'Selected: press Ctrl+C or ⌘C');
    }
    setTimeout(() => { setLabel(copy, 'Copy'); }, 2500);
  });
  const exp = new Date(res.expires_at);
  const when = Number.isNaN(exp.getTime()) ? 'n/a' : exp.toLocaleString('en-GB', { hour12: false });
  const n = uses || 1;
  const usesText = n === 1 ? 'The token is single-use' : `The token works for up to ${n} machines`;
  return h('div', { style: 'margin-top:14px' },
    h('div', { class: 'flabel muted small' }, n === 1 ? 'Run this on the new machine' : `Run this on each new machine (up to ${n})`),
    h('div', { class: 'cmd' }, pre, copy),
    h('p', { class: 'small', style: 'margin:4px 0' }, pill('warn', 'shown once'), ' This command is shown only now.'),
    h('p', { class: 'small muted', style: 'margin:4px 0' },
      `${usesText} and expires at ${when}. To keep it out of shell history, run the same command without the AGENTSMITH_JOIN_TOKEN= part and paste the token when the installer asks.`));
}
