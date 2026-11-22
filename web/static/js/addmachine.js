// Add machine: a focused dialog on Machines (SPEC §7). Opening it creates a
// command at once with safe defaults (single use, 1 hour), shows it with
// Copy, and watches for the machine to join. Expiry, uses and runner
// creation sit behind "Options".
//
//   openAddMachine(ctx, { opener }) → the open <dialog>
//     opener  the control focus returns to on close
//
// The page refresh waits while the dialog is open (ctx.paused); closing it
// after a machine joined reloads the page.
import { h } from './dom.js';
import { api } from './api.js';
import { pill } from './status.js';
import { withIcon, setLabel } from './icons/lucide.js';
import * as kit from './kit/index.js';
import { WATCH_HREF } from './ghstate.js';

// Longest lifetime, in minutes, of a join token that creates a runner.
const RUNNER_JOIN_TTL = 60;
const DEFAULT_TTL = 60;
const POLL_MS = 3000;
const TTLS = [[15, '15 minutes'], [60, '1 hour'], [240, '4 hours'], [1440, '1 day'], [10080, '7 days']];

// minutesText(60) → "1 hour", minutesText(120) → "2 hours", minutesText(90) → "90 minutes".
function minutesText(m) {
  if (m % 60) return `${m} minute${m === 1 ? '' : 's'}`;
  const hours = m / 60;
  return `${hours} hour${hours === 1 ? '' : 's'}`;
}

// The one line under the command: "Works once, for the next hour."
export function usageLine(uses, ttl) {
  const n = uses === 1 ? 'Works once' : `Works on up to ${uses} machines`;
  const t = ttl === 60 ? 'the next hour' : `the next ${minutesText(ttl)}`;
  return `Run this on the new machine. ${n}, for ${t}.`;
}

function msgEl() {
  return h('div', { class: 'msg', role: 'status', 'aria-live': 'polite' });
}
function say(el, kind, text) {
  el.className = `msg ${kind}`;
  el.textContent = text;
}

const machineName = m => m.display_name || (m.host && m.host.hostname) || m.id;

export function openAddMachine(ctx, { opener } = {}) {
  // ---- Options (collapsed): expiry, uses, runner ------------------------
  const ttl = h('select', { id: 'jt-ttl' }, TTLS.map(([v, t]) => h('option', { value: v, selected: v === DEFAULT_TTL }, t)));
  const uses = h('input', { id: 'jt-uses', type: 'number', min: 1, max: 50, value: 1, class: 'mono', style: 'width:80px' });
  const want = h('input', { type: 'checkbox', id: 'jt-runner', disabled: true });
  const repo = h('select', { id: 'jt-repo' });
  const labels = h('input', { id: 'jt-labels', type: 'text', class: 'mono', placeholder: 'mac-fleet, fast', style: 'width:100%' });
  const count = h('input', { id: 'jt-count', type: 'number', min: 1, max: 8, value: 1, class: 'mono', style: 'width:80px' });
  const noDefault = h('input', { type: 'checkbox', id: 'jt-nodefault' });
  const remake = h('button', { class: 'btn', type: 'submit', 'aria-describedby': 'jt-reason' }, withIcon('refresh-cw', 'New command'));
  const reason = h('span', { class: 'gate-reason', id: 'jt-reason' });
  const needRepo = h('span', { class: 'gate-reason hidden' }, 'Repository required',
    h('a', { class: 'btn link', href: WATCH_HREF }, 'Add repository'));

  // The one-line reason New command is disabled, or '' when it is not.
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
    remake.disabled = creating || !!why;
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
    for (const el of [repo, count, labels, noDefault]) el.disabled = !want.checked;
    for (const o of ttl.options) o.disabled = want.checked && Number(o.value) > RUNNER_JOIN_TTL;
    gate();
  };
  want.addEventListener('change', applyRunner);
  const fillRepos = repos => {
    repo.textContent = '';
    for (const r of repos) repo.appendChild(h('option', { value: r }, r));
    want.disabled = !repos.length;
    needRepo.classList.toggle('hidden', !!repos.length);
    gate();
  };
  applyRunner();
  api.settings().then(st => fillRepos((st && st.watched_repos) || []), () => fillRepos([]));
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
      needRepo),
    spec,
    h('div', { class: 'row' }, remake, reason));
  const options = h('details', { class: 'facts am-options' }, h('summary', null, 'Options'), form);

  // ---- The command, the line, the live status ----------------------------
  const out = h('div', { class: 'am-out' }, kit.emptyState({ text: 'Creating a command…', inline: true }));
  const status = h('div', { class: 'row am-status', role: 'status', 'aria-live': 'polite' });
  const msg = msgEl();

  // Watch for the machine: a machine enrolled after the command was made and
  // not there before. The token is single use by default, so that is its
  // machine.
  let watch = null;
  let joined = false;
  const stopWatch = () => { clearInterval(watch); watch = null; };
  const startWatch = (before, since, expires) => {
    stopWatch();
    status.textContent = '';
    status.append(pill('running', 'Waiting for the machine…'));
    watch = setInterval(async () => {
      if (!d.isConnected) { stopWatch(); return; }
      if (Date.now() > expires) {
        stopWatch();
        status.textContent = '';
        status.append(pill('offline', 'Command expired'));
        return;
      }
      let list;
      try { list = await api.machines(); } catch { return; }
      const fresh = (list.items || []).filter(m => !before.has(m.id) && new Date(m.created_at).getTime() >= since - 5000);
      if (!fresh.length || !watch) return;
      stopWatch();
      joined = true;
      status.textContent = '';
      const first = fresh[0];
      status.append(pill('pass', `${machineName(first)} joined`),
        h('a', { href: `#/machines/${encodeURIComponent(first.id)}`, class: 'small' }, 'View'));
      if (fresh.length > 1) status.append(h('span', { class: 'muted small' }, `and ${fresh.length - 1} more`));
    }, POLL_MS);
  };

  const create = async req => {
    creating = true;
    gate();
    say(msg, '', '');
    try {
      // The machines known now, so a new one can be told apart.
      const before = await api.machines().then(l => new Set((l.items || []).map(m => m.id)), () => new Set());
      const since = Date.now();
      const res = await api.createJoinToken(req);
      out.textContent = '';
      out.append(commandBox(res, req));
      const copy = out.querySelector('.am-copy');
      if (copy) copy.focus();
      const exp = new Date(res.expires_at).getTime();
      startWatch(before, since, Number.isNaN(exp) ? since + req.ttl_minutes * 60000 : exp);
    } catch (err) {
      // e.g. 403 when the server is on plain HTTP without the admin's opt-in:
      // show the server's message as-is.
      out.textContent = '';
      out.append(kit.errorState({ what: 'a command', err, retry: () => create(req), inline: true }));
    } finally {
      creating = false;
      gate();
    }
  };

  form.addEventListener('submit', e => {
    e.preventDefault();
    if (blocker()) { gate(); return; }
    const req = { ttl_minutes: Number(ttl.value), uses: Number(uses.value) || 1 };
    if (want.checked) {
      const ls = labels.value.split(',').map(x => x.trim()).filter(Boolean);
      req.runner = { repo: repo.value, count: Number(count.value) || 1 };
      if (ls.length) req.runner.labels = ls;
      if (noDefault.checked) req.runner.no_default_labels = true;
    }
    create(req);
  });

  const close = h('button', { class: 'btn', type: 'button' }, 'Close');
  const head = h('div', { class: 'row dlg-head' }, h('h2', null, 'Add machine'),
    kit.infoTip([
      'The command installs agentsmith, enrolls the machine and starts the agent.',
      'Run it as the account that should own the runners, not root.',
      'To keep the token out of shell history, run it without the AGENTSMITH_JOIN_TOKEN=… part: the installer asks for it.',
    ], { label: 'About adding a machine' }));
  const d = h('dialog', { class: 'dlg dlg-wide', id: 'add-machine', 'aria-label': 'Add machine' },
    head, out, status, options, msg,
    h('div', { class: 'dlg-actions' }, close));
  close.addEventListener('click', () => d.close());
  // Leaving the page (e.g. "Add repository") closes the dialog with it.
  const onNav = () => d.close();
  window.addEventListener('hashchange', onNav);
  d.addEventListener('close', () => {
    stopWatch();
    window.removeEventListener('hashchange', onNav);
    ctx.paused = false;
    d.remove();
    if (joined) ctx.reload({ quiet: true, force: true });
    if (opener && opener.isConnected) opener.focus();
  });
  document.body.appendChild(d);
  ctx.paused = true;
  d.showModal();
  close.focus();
  create({ ttl_minutes: DEFAULT_TTL, uses: 1 });
  return d;
}

// The command with Copy, and the one usage line under it.
function commandBox(res, req) {
  const pre = h('pre', { class: 'mono', id: 'jt-command' }, res.command);
  const copy = h('button', { class: 'btn primary am-copy', type: 'button', 'aria-describedby': 'jt-command' }, withIcon('copy', 'Copy'));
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
  return h('div', { class: 'cmdbox am-cmd' },
    h('div', { class: 'cmd' }, pre, copy),
    h('div', { class: 'small muted am-line' }, usageLine(req.uses || 1, req.ttl_minutes || DEFAULT_TTL)));
}
