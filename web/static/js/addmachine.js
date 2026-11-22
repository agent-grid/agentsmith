// Add machine: a dialog on Machines (SPEC §7). It creates a join token,
// optionally with a runner spec, and shows the command once.
//
//   openAddMachine(ctx, { opener }) → the open <dialog>
//     opener  the control focus returns to on close
//
// The page refresh waits while the dialog is open (ctx.paused).
import { h } from './dom.js';
import { api } from './api.js';
import { withIcon, setLabel } from './icons/lucide.js';
import * as kit from './kit/index.js';
import { WATCH_HREF } from './ghstate.js';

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

function msgEl() {
  return h('div', { class: 'msg', role: 'status', 'aria-live': 'polite' });
}
function say(el, kind, text) {
  el.className = `msg ${kind}`;
  el.textContent = text;
}

function focusIfIdle(el, ...from) {
  const a = document.activeElement;
  if (!a || a === document.body || from.includes(a)) el.focus();
}

export function openAddMachine(ctx, { opener } = {}) {
  const ttl = h('select', { id: 'jt-ttl' }, [[15, '15 minutes'], [60, '1 hour'], [240, '4 hours'], [1440, '1 day'], [10080, '7 days']].map(([v, t]) => h('option', { value: v, selected: v === 60 }, t)));
  const uses = h('input', { id: 'jt-uses', type: 'number', min: 1, max: 50, value: 1, class: 'mono', style: 'width:80px' });
  const want = h('input', { type: 'checkbox', id: 'jt-runner', disabled: true });
  const repo = h('select', { id: 'jt-repo' });
  const labels = h('input', { id: 'jt-labels', type: 'text', class: 'mono', placeholder: 'mac-fleet, fast', style: 'width:100%' });
  const count = h('input', { id: 'jt-count', type: 'number', min: 1, max: 8, value: 1, class: 'mono', style: 'width:80px' });
  const noDefault = h('input', { type: 'checkbox', id: 'jt-nodefault' });
  const go = h('button', { class: 'btn primary', type: 'submit', form: 'jt-form', 'aria-describedby': 'jt-reason' }, withIcon('terminal', 'Create command'));
  const close = h('button', { class: 'btn', type: 'button' }, 'Close');
  const reason = h('span', { class: 'gate-reason', id: 'jt-reason' });
  const msg = msgEl();
  const out = h('div');

  // Runner creation needs a watched repo: without one the toggle is off and
  // says why, with a way to add one. Plain enrollment stays available.
  const needRepo = h('span', { class: 'gate-reason hidden' }, 'Repository required',
    h('a', { class: 'btn link', href: WATCH_HREF }, 'Add repository'));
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

  // The watched repos come from Settings; until they load, runner creation
  // stays off (plain enrollment does not need them).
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
  const form = h('form', { id: 'jt-form', novalidate: true },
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
    spec);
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

  const head = h('div', { class: 'row dlg-head' }, h('h2', null, 'Add machine'),
    kit.infoTip([
      'Run the command on the new machine: it installs agentsmith, enrolls the machine and starts the agent.',
      'The machine appears on Machines within 15 s.',
    ], { label: 'About adding a machine' }));
  const d = h('dialog', { class: 'dlg dlg-wide', id: 'add-machine', 'aria-label': 'Add machine' },
    head, form, out,
    h('div', { class: 'dlg-actions' }, reason, msg, h('span', { class: 'spacer', style: 'flex:1' }), close, go));
  close.addEventListener('click', () => d.close());
  // Leaving the page (e.g. "Add repository") closes the dialog with it.
  const onNav = () => d.close();
  window.addEventListener('hashchange', onNav);
  d.addEventListener('close', () => {
    window.removeEventListener('hashchange', onNav);
    ctx.paused = false;
    d.remove();
    if (opener && opener.isConnected) opener.focus();
  });
  document.body.appendChild(d);
  ctx.paused = true;
  d.showModal();
  ttl.focus();
  return d;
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
