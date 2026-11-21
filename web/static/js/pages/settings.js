// Settings: GitHub (Connect GitHub, or write-only tokens), watched repos,
// merges/day target, Add machine (join token; command shown once) and the read-only
// server facts.
import { h } from '../dom.js';
import { api } from '../api.js';
import { pill } from '../status.js';
import * as ui from '../ui.js';
import { withIcon, setLabel, lucide } from '../icons/lucide.js';
import * as kit from '../kit/index.js';
import { githubPanel } from './github.js';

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
  left.appendChild(githubPanel(ctx, store, () => tokenFields(ctx, st)));
  left.appendChild(reposPanel(ctx, store));
  left.appendChild(numbersPanel(ctx, store));
  right.appendChild(addMachinePanel(ctx, store));
  right.appendChild(serverFacts(st));
  if (ctx.query.get('add') === '1') {
    requestAnimationFrame(() => {
      const el = document.getElementById('add-machine');
      if (el) el.scrollIntoView({ block: 'start' });
    });
  }
  // ?watch=1 (Repos and Jobs "Add repository"): focus the watched-repo field.
  if (ctx.query.get('watch') === '1') requestAnimationFrame(focusRepoInput);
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
    h('div', { class: 'row' }, h('span', { class: 'flabel', style: 'color:var(--as-text-muted)' }, label), status,
      kit.infoTip(help, { label: `About the ${label.toLowerCase()}` }), h('span', { class: 'spacer', style: 'flex:1' }), clearBtn),
    form,
    msg);
}

// The write-only tokens: the fallback under the GitHub panel's "Use a token
// instead". With an app connection, only the provision token is used.
function tokenFields(ctx, st) {
  return h('div', { class: 'gh-token-fields' },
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
    }));
}

// A panel whose definition sits behind an InfoTip beside the heading, not
// inside it, so the heading's accessible name is the title alone.
function infoPanel(title, tip, label, body) {
  const p = ui.panel(title, body);
  p.querySelector('.panel-head h2').after(kit.infoTip(tip, { label }));
  return p;
}

// Focus the watched-repo input (the Add machine panel links here).
function focusRepoInput() {
  const el = document.getElementById('repo-add');
  if (!el) return;
  el.scrollIntoView({ block: 'center' });
  el.focus();
}

// Move focus to el only if the user has not moved on while a request was
// pending: focus is nowhere, or still on a control that started the action.
function focusIfIdle(el, ...from) {
  const a = document.activeElement;
  if (!a || a === document.body || from.includes(a)) el.focus();
}

function reposPanel(ctx, store) {
  const list = h('ul', { class: 'list-edit repo-list' });
  const msg = msgEl();
  const input = h('input', { id: 'repo-add', type: 'text', class: 'mono', placeholder: 'owner/repo', 'aria-label': 'Repository to watch, as owner/repo', autocomplete: 'off', spellcheck: 'false' });
  // A removal is undone, not confirmed: the row goes at once and the message
  // offers Undo, which puts the repo back.
  const remove = async r => {
    const repos = store.st.watched_repos || [];
    try {
      await store.write({ watched_repos: repos.filter(x => x !== r) });
    } catch (err) {
      say(msg, 'err', err.message);
      return;
    }
    // Undo stays offered after a failed retry, so a transient error can be
    // retried.
    const offerUndo = (kind, text) => {
      const undo = h('button', { class: 'btn link', type: 'button' }, 'Undo');
      undo.addEventListener('click', async () => {
        const now = store.st.watched_repos || [];
        try {
          if (!now.includes(r)) await store.write({ watched_repos: [...now, r] });
          say(msg, 'ok', `Watching ${r}.`);
          focusIfIdle(input, undo);
        } catch (err) {
          offerUndo('err', `Couldn't restore ${r}: ${err.message}`);
        }
      });
      msg.className = `msg ${kind}`;
      msg.textContent = '';
      msg.append(`${text} `, undo);
      focusIfIdle(undo);
    };
    offerUndo('', `Removed ${r}.`);
  };
  const paint = () => {
    const repos = store.st.watched_repos || [];
    list.textContent = '';
    if (!repos.length) list.appendChild(h('li', { class: 'repo-empty' }, kit.emptyState({ text: 'No repositories.', inline: true })));
    for (const r of repos) {
      const rm = store.button(h('button', { class: 'btn icon danger-quiet', type: 'button', 'aria-label': `Remove ${r}`, title: `Remove ${r}` }, lucide('trash-2')));
      rm.addEventListener('click', () => remove(r));
      list.appendChild(h('li', null, h('span', { class: 'mono' }, r), rm));
    }
  };
  paint();
  store.onChange(paint);
  const form = h('form', { class: 'row repo-add' }, input, store.button(h('button', { class: 'btn', type: 'submit' }, withIcon('plus', 'Add repository'))));
  form.addEventListener('submit', async e => {
    e.preventDefault();
    const repos = store.st.watched_repos || [];
    const v = input.value.trim().replace(/^https:\/\/github\.com\//, '').replace(/\.git$/, '').replace(/\/$/, '');
    if (!REPO_RE.test(v)) { say(msg, 'err', 'Use owner/repo, for example acme/web.'); return; }
    if (repos.includes(v)) { say(msg, 'err', `${v} is already watched.`); return; }
    // Clear at once so the next repo can be typed while this one saves; put
    // the value back only if the save fails and the box is still empty.
    const submitted = input.value;
    input.value = '';
    try {
      await store.write({ watched_repos: [...repos, v] });
      say(msg, 'ok', `Watching ${v}.`);
    } catch (err) {
      if (input.value === '') input.value = submitted;
      say(msg, 'err', err.message);
    }
  });
  const poll = store.st.poll_interval_s;
  return infoPanel('Watched repositories', [
    'Jobs are read from these repos through the GitHub API.',
    poll ? `A new repo shows up after the next sync (every ${poll} s).` : 'A new repo shows up after the next sync.',
    'Whole-org watch is not supported yet.',
  ], 'About watched repositories', h('div', null, list, form, msg));
}

// The target is a choice, not a magic number: "Auto (observed)" sends 0,
// which the server reads as "use the observed rate".
function numbersPanel(ctx, store) {
  const msg = msgEl();
  const isAuto = () => !(store.st.merges_per_day_target > 0);
  const mode = v => h('input', { type: 'radio', name: 'target-mode', value: v });
  const auto = mode('auto');
  const set = mode('set');
  const target = h('input', { id: 'target', type: 'number', min: '0', step: 'any', class: 'mono', placeholder: '20', 'aria-label': 'Merges per day', style: 'width:96px' });
  const custom = h('span', { class: 'target-custom' }, target, h('span', { class: 'muted small' }, 'merges/day'));
  // In Auto the custom field is disabled as well as hidden, so a stale draft
  // can never block the form's validation.
  const sync = () => {
    custom.classList.toggle('hidden', !set.checked);
    target.disabled = !set.checked;
  };
  const reset = () => {
    auto.checked = isAuto();
    set.checked = !auto.checked;
    target.value = isAuto() ? '' : String(store.st.merges_per_day_target);
    sync();
  };
  auto.addEventListener('change', sync);
  set.addEventListener('change', () => { sync(); target.focus(); });
  // An edit makes an earlier "Saved." untrue: clear it.
  for (const el of [auto, set, target]) el.addEventListener('input', () => say(msg, '', ''));
  // Repaint from the saved value only after this panel's own save: a save
  // from another panel must not discard an unsaved draft here.
  reset();
  const form = h('form', { novalidate: true },
    h('fieldset', { class: 'choice' },
      h('legend', { class: 'vh' }, 'Merges per day target'),
      h('label', { class: 'choice-opt' }, auto, 'Auto (observed)'),
      h('label', { class: 'choice-opt' }, set, 'Set target'),
      custom),
    h('div', { class: 'row' }, store.button(h('button', { class: 'btn primary', type: 'submit' }, 'Save target')), msg));
  form.addEventListener('submit', async e => {
    e.preventDefault();
    let t = 0;
    if (set.checked) {
      t = Number(target.value);
      if (!target.value || !Number.isFinite(t) || t <= 0) { say(msg, 'err', 'Enter a target above 0.'); target.focus(); return; }
    }
    const submitted = `${set.checked}|${target.value}`;
    try {
      await store.write({ merges_per_day_target: t });
      // Compare and reset: an edit made while the save was pending is kept,
      // and the message names what was saved.
      if (`${set.checked}|${target.value}` === submitted) {
        reset();
        say(msg, 'ok', 'Saved.');
      } else {
        say(msg, 'ok', t > 0 ? `Saved ${t} merges/day.` : 'Saved Auto (observed).');
      }
    } catch (err) {
      say(msg, 'err', err.message);
    }
  });
  return infoPanel('Capacity target', [
    'Capacity estimates load and headroom at this many merges per day.',
    'Auto uses the observed rate: default-branch pushes per day.',
  ], 'About the capacity target', form);
}

// Longest lifetime, in minutes, of a join token that creates a runner.
const RUNNER_JOIN_TTL = 60;

// minutesText(60) → "1 hour", minutesText(120) → "2 hours", minutesText(90) → "90 minutes".
function minutesText(m) {
  if (m % 60) return `${m} minute${m === 1 ? '' : 's'}`;
  const hours = m / 60;
  return `${hours} hour${hours === 1 ? '' : 's'}`;
}

function chip(text, kind, title) {
  return h('span', { class: ['chip', kind || null], title }, text);
}

function addMachinePanel(ctx, store) {
  const ttl = h('select', { id: 'jt-ttl' }, [[15, '15 minutes'], [60, '1 hour'], [240, '4 hours'], [1440, '1 day'], [10080, '7 days']].map(([v, t]) => h('option', { value: v, selected: v === 60 }, t)));
  const uses = h('input', { id: 'jt-uses', type: 'number', min: 1, max: 50, value: 1, class: 'mono', style: 'width:80px' });
  const want = h('input', { type: 'checkbox', id: 'jt-runner' });
  const repo = h('select', { id: 'jt-repo' });
  const labels = h('input', { id: 'jt-labels', type: 'text', class: 'mono', placeholder: 'mac-fleet, fast', style: 'width:100%' });
  const count = h('input', { id: 'jt-count', type: 'number', min: 1, max: 8, value: 1, class: 'mono', style: 'width:80px' });
  const noDefault = h('input', { type: 'checkbox', id: 'jt-nodefault' });
  const go = h('button', { class: 'btn primary', type: 'submit', 'aria-describedby': 'jt-reason' }, withIcon('terminal', 'Create command'));
  const reason = h('span', { class: 'gate-reason', id: 'jt-reason' });
  const msg = msgEl();
  const out = h('div');

  // Runner creation needs a watched repo: without one the toggle is off and
  // says why, with a way to add one. Plain enrollment stays available.
  const needRepo = h('span', { class: 'gate-reason' }, 'Repository required',
    h('button', { class: 'btn link', type: 'button', onclick: focusRepoInput }, 'Add repository'));
  const limits = h('span', { class: 'row runner-limits hidden' }, chip('Single use'), chip(`Up to ${minutesText(RUNNER_JOIN_TTL)}`));

  // The one-line reason the Create button is disabled, or '' when it is not.
  const blocker = () => {
    const u = Number(uses.value);
    if (!want.checked && !(Number.isInteger(u) && u >= 1 && u <= 50)) return 'Uses must be 1 to 50';
    if (!want.checked) return '';
    if (!repo.value) return 'Repository required';
    const c = Number(count.value);
    if (!(Number.isInteger(c) && c >= 1 && c <= 8)) return 'Runner count must be 1 to 8';
    const ls = labels.value.split(',').map(x => x.trim()).filter(Boolean);
    if (ls.some(l => !/^[A-Za-z0-9_.-]{1,64}$/.test(l))) return 'Labels: letters, digits, . - _ only';
    if (noDefault.checked && !ls.length) return 'Add a label: default labels are off';
    return '';
  };
  let creating = false;
  const gate = () => {
    const why = blocker();
    go.disabled = creating || !!why;
    reason.textContent = why;
  };

  const spec = h('div', { class: 'runner-spec hidden' },
    h('div', { class: 'field' }, h('label', { for: 'jt-repo' }, 'Repository'), repo),
    h('div', { class: 'row', style: 'align-items:flex-end;margin-bottom:12px' },
      h('div', { class: 'field', style: 'margin:0' }, h('label', { for: 'jt-count' }, 'Runner count'), count),
      h('div', { class: 'field', style: 'margin:0;flex:1' }, h('label', { for: 'jt-labels' }, 'Extra labels'), labels)),
    h('div', { class: 'row small' },
      h('label', { class: 'row', style: 'gap:6px' }, noDefault, 'Skip default labels'),
      kit.infoTip(['Drops the self-hosted, OS and arch labels.', 'Jobs then target the runner by your extra labels only.'], { label: 'About default labels' })));

  // A runner join token is single-use and expires within RUNNER_JOIN_TTL
  // minutes (the server enforces the same limits). Unticking brings back the
  // plain token's Uses and lifetime.
  let usesBefore = uses.value;
  let ttlBefore = ttl.value;
  const applyRunner = () => {
    spec.classList.toggle('hidden', !want.checked);
    limits.classList.toggle('hidden', !want.checked);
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
    // Runner fields are disabled while runner creation is off, so a stale
    // value there never blocks plain enrollment.
    for (const el of [repo, count, labels, noDefault]) el.disabled = !want.checked;
    for (const o of ttl.options) o.disabled = want.checked && Number(o.value) > RUNNER_JOIN_TTL;
    gate();
  };
  want.addEventListener('change', applyRunner);

  const fillRepos = () => {
    const repos = store.st.watched_repos || [];
    const keep = repo.value;
    repo.textContent = '';
    for (const r of repos) repo.appendChild(h('option', { value: r, selected: r === keep }, r));
    want.disabled = !repos.length;
    needRepo.classList.toggle('hidden', !!repos.length);
    if (!repos.length && want.checked) {
      want.checked = false;
      applyRunner();
    }
    gate();
  };
  applyRunner();
  fillRepos();
  store.onChange(fillRepos);
  for (const el of [uses, count, labels, noDefault, repo]) {
    el.addEventListener('input', gate);
    el.addEventListener('change', gate);
  }

  // blocker() is the validator; native validation is off so it can never
  // stop a submit without saying why.
  const form = h('form', { novalidate: true },
    h('div', { class: 'row', style: 'margin-bottom:12px' },
      h('div', { class: 'field', style: 'margin:0' }, h('label', { for: 'jt-ttl' }, 'Expires after'), ttl),
      h('div', { class: 'field', style: 'margin:0' }, h('label', { for: 'jt-uses' }, 'Uses'), uses)),
    h('div', { class: 'row', style: 'margin-bottom:10px' },
      h('label', { class: 'row', style: 'gap:6px' }, want, 'Also create a runner'),
      kit.infoTip([
        `A runner command registers a GitHub runner on the repo, so it is single use and expires within ${minutesText(RUNNER_JOIN_TTL)}.`,
        'Runners can only be created for watched repos.',
      ], { label: 'About runner creation' }),
      limits, needRepo),
    spec,
    h('div', { class: 'row' }, go, reason, msg));
  form.addEventListener('submit', async e => {
    e.preventDefault();
    if (blocker()) { gate(); return; }
    const req = { ttl_minutes: Number(ttl.value), uses: Number(uses.value) || 1 };
    if (want.checked) {
      const ls = labels.value.split(',').map(x => x.trim()).filter(Boolean);
      req.runner = { repo: repo.value, count: Number(count.value) || 1 };
      if (ls.length) req.runner.labels = ls;
      if (noDefault.checked) req.runner.no_default_labels = true;
    }
    creating = true;
    gate();
    say(msg, '', '');
    try {
      const res = await api.createJoinToken(req);
      out.textContent = '';
      out.appendChild(commandBox(res, req.uses));
      // One primary action at a time: once there is a command, Copy is it.
      go.classList.remove('primary');
      say(msg, 'ok', 'Command ready.');
      const copy = out.querySelector('.cmd .btn');
      if (copy) focusIfIdle(copy, go);
    } catch (err) {
      // e.g. 403 when the server is on plain HTTP without the admin's opt-in:
      // show the server's message as-is.
      say(msg, 'err', err.message);
    } finally {
      creating = false;
      gate();
    }
  });
  const p = infoPanel('Add machine', [
    'Run the command on the new machine: it installs agentsmith, enrolls the machine and starts the agent.',
    'The machine appears on Machines within 15 s.',
  ], 'About adding a machine', h('div', null,
    h('div', { class: 'panel-lead' }, 'Create a command, then run it on the new machine.'),
    form, out));
  p.id = 'add-machine';
  return p;
}

// expiresText: "14:05" today, "23 Nov 14:05" otherwise; '' when unparseable.
function expiresText(iso) {
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return '';
  const hm = d.toLocaleTimeString('en-GB', { hour: '2-digit', minute: '2-digit', hour12: false });
  if (d.toDateString() === new Date().toDateString()) return hm;
  return `${d.toLocaleDateString('en-GB', { day: 'numeric', month: 'short' })} ${hm}`;
}

function commandBox(res, uses) {
  const pre = h('pre', { class: 'mono', id: 'jt-command' }, res.command);
  const copy = h('button', { class: 'btn primary', type: 'button', 'aria-describedby': 'jt-command' }, withIcon('copy', 'Copy command'));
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
    setTimeout(() => { setLabel(copy, 'Copy command'); }, 2500);
  });
  const n = uses || 1;
  const exp = expiresText(res.expires_at);
  const full = new Date(res.expires_at);
  return h('div', { class: 'cmdbox' },
    h('div', { class: 'cmdbox-head' },
      h('span', { class: 'flabel' }, n === 1 ? 'Run on the new machine' : 'Run on each new machine'),
      h('span', { class: 'row cmdbox-chips' },
        chip('Shown once', 'warn'),
        chip(n === 1 ? 'Single use' : `Up to ${n} machines`),
        exp ? chip(`Expires ${exp}`, null, full.toLocaleString('en-GB', { hour12: false })) : null,
        kit.infoTip([
          'To keep the token out of shell history, run the command without the AGENTSMITH_JOIN_TOKEN=… part.',
          'The installer then asks for the token.',
        ], { label: 'Keep the token out of shell history' }))),
    h('div', { class: 'cmd' }, pre, copy));
}

// Read-only facts from server.json: a quiet disclosure, not a form.
function serverFacts(st) {
  const fact = (k, v) => [h('dt', null, k), h('dd', null, v)];
  return h('details', { class: 'facts' },
    h('summary', null, 'Server details'),
    h('dl', { class: 'kv' },
      fact('Join URL', st.public_url || kit.dash()),
      fact('GitHub sync interval', st.poll_interval_s ? `${st.poll_interval_s} s` : kit.dash()),
      fact('Job history import window', st.backfill_hours ? `${st.backfill_hours} h` : kit.dash())));
}
