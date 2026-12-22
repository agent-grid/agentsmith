// Add machine: a focused dialog on Machines (SPEC §7). Opening it creates a
// short join link at once (single use, 15 minutes), shows
// `curl -fsS … /join/<code> | sh` with Copy, and watches the code: "<name>
// joined from <ip>". Expiry, uses and runner creation sit behind "Options".
// More than one use or more than an hour makes a long (asj_) token instead,
// and then the one command shown is the full command.
//
//   openAddMachine(ctx, { opener }) → the open <dialog>
//     opener  the control focus returns to on close
//
// The page refresh waits while the dialog is open (ctx.paused); closing it
// after a machine joined reloads the page.
import { runnerTokenBox, needsToken } from './runnertoken.js';
import { h, osLabel, fmtPct, isNum } from './dom.js';
import { highlight, joinedToast } from './joined.js';
import { api } from './api.js';
import { pill } from './status.js';
import { withIcon, lucide } from './icons/lucide.js';
import * as kit from './kit/index.js';
import { WATCH_HREF } from './ghstate.js';
import { ROLE_RULE, roleError, DEFAULT_ROLE } from './labels.js';
import { dashboardAddress, isTailnet, TAILNET_STEPS } from './reach.js';

// Longest lifetime, in minutes, of a join token that creates a runner.
const RUNNER_JOIN_TTL = 60;
const SHORT_TTL_MAX = 60;
const DEFAULT_TTL = 15;
const RUNNER_TTL = 10; // suggested: a runner command registers a runner on the repo
const POLL_MS = 3000;
const HIGHLIGHT_MS = 8000;
const AFTER_DONE_MS = 3000;
const HEARTBEAT_POLL_MS = 2000;
const HEARTBEAT_WAIT_MS = 3 * 60 * 1000;
const TTLS = [[10, '10 minutes'], [15, '15 minutes'], [30, '30 minutes'], [60, '1 hour'], [240, '4 hours'], [1440, '1 day'], [10080, '7 days']];

// minutesText(60) → "1 hour", minutesText(120) → "2 hours", minutesText(90) → "90 minutes".
function minutesText(m) {
  if (m % 60) return `${m} minute${m === 1 ? '' : 's'}`;
  const hours = m / 60;
  return `${hours} hour${hours === 1 ? '' : 's'}`;
}

// The one line under the command: "Single use · 15 min".
export function usageLine(uses, ttl) {
  const n = uses === 1 ? 'Single use' : `Up to ${uses} machines`;
  const t = ttl % 60 ? `${ttl} min` : ttl % 1440 ? `${ttl / 60} h` : `${ttl / 1440} d`;
  return `${n} · ${t}`;
}

function msgEl() {
  return h('div', { class: 'msg', role: 'status', 'aria-live': 'polite' });
}
function say(el, kind, text) {
  el.className = `msg ${kind}`;
  el.textContent = text;
}


export function openAddMachine(ctx, { opener } = {}) {
  // ---- Options (collapsed): expiry, uses, runner ------------------------
  const ttl = h('select', { id: 'jt-ttl' }, TTLS.map(([v, t]) => h('option', { value: v, selected: v === DEFAULT_TTL }, t)));
  const uses = h('input', { id: 'jt-uses', type: 'number', min: 1, max: 50, value: 1, class: 'mono', style: 'width:80px' });
  const want = h('input', { type: 'checkbox', id: 'jt-runner', disabled: true });
  const repo = h('select', { id: 'jt-repo' });
  // New runners keep GitHub's default labels and carry exactly one role,
  // ci by default (SPEC.md §3.2); they are named <os>-<arch>-<n>.
  const labels = h('input', { id: 'jt-labels', type: 'text', class: 'mono', placeholder: 'size-s', maxlength: 32,
    autocomplete: 'off', spellcheck: 'false', style: 'width:100%', 'aria-describedby': 'jt-label-rule' });
  const count = h('input', { id: 'jt-count', type: 'number', min: 1, max: 8, value: 1, class: 'mono', style: 'width:80px' });
  const remake = h('button', { class: 'btn', type: 'submit', 'aria-describedby': 'jt-reason' }, withIcon('refresh-cw', 'Replace command'));
  const reason = h('span', { class: 'gate-reason', id: 'jt-reason' });
  const needRepo = h('span', { class: 'gate-reason hidden' }, 'Repository required',
    h('a', { class: 'btn link', href: WATCH_HREF }, 'Add repository'));

  // Without a remembered token, a runner needs a one-time token here.
  let askToken = false;
  const tokenBox = runnerTokenBox({ onInput: () => gate() });
  tokenBox.el.classList.add('hidden');

  // The one-line reason New command is disabled, or '' when it is not.
  const blocker = () => {
    const u = Number(uses.value);
    if (!want.checked && !(Number.isInteger(u) && u >= 1 && u <= 50)) return 'Uses must be 1 to 50';
    if (!want.checked) return '';
    if (!repo.value) return 'Repository required';
    const c = Number(count.value);
    if (!(Number.isInteger(c) && c >= 1 && c <= 8)) return 'Runner count must be 1 to 8';
    const bad = roleError(labels.value.trim());
    if (bad) return bad;
    if (askToken && !tokenBox.value()) return 'Paste a token to create runners';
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
      h('div', { class: 'field', style: 'margin:0;flex:1' }, h('label', { for: 'jt-labels' }, 'Role label'), labels)),
    h('p', { class: 'small muted', id: 'jt-label-rule' }, ROLE_RULE,
      ' Runners always get self-hosted, their OS and their arch, and are named like linux-arm64-3.'),
    tokenBox.el);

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
      ttl.value = String(RUNNER_TTL);
    } else {
      uses.value = usesBefore;
      ttl.value = ttlBefore;
    }
    uses.disabled = want.checked;
    for (const el of [repo, count, labels]) el.disabled = !want.checked;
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
  // Reachability in one line: the address the new machine must reach and,
  // for a dashboard on a tailnet, how to join one behind an info button.
  const reach = h('div', { class: 'am-reach' });
  const fillReach = publicURL => {
    const addr = dashboardAddress(publicURL);
    if (!addr) return;
    reach.replaceChildren(h('div', { class: 'row small am-access' },
      h('span', { class: 'muted' }, 'Required access'), h('span', { class: 'mono' }, addr),
      isTailnet(publicURL) ? kit.infoTip(tailnetSteps(), { label: 'Tailnet setup' }) : null));
  };
  api.settings().then(st => {
    askToken = needsToken(st);
    tokenBox.el.classList.toggle('hidden', !askToken);
    fillRepos((st && st.watched_repos) || []);
    tokenBox.setRepo(repo.value);
    fillReach(st && st.public_url);
  }, () => fillRepos([]));
  repo.addEventListener('change', () => tokenBox.setRepo(repo.value));
  for (const el of [uses, count, labels, repo]) {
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
  form.append(h('div', { class: 'small muted am-next' }, 'Applies to the next command.'));
  const options = h('details', { class: 'facts am-options' }, h('summary', null, 'Options'), form);

  // ---- The command, the line, the live status ----------------------------
  const out = h('div', { class: 'am-out' }, kit.emptyState({ text: 'Creating a command…', inline: true }));
  const status = h('div', { class: 'am-current', role: 'status', 'aria-live': 'polite' });
  const msg = msgEl();

  // Watch the code: the server records which machine spent it, from which
  // IP. Each invitation has one status row, built once: polls change its
  // words only when the state changes, so a focused Revoke stays focused.
  const previous = h('div', { class: 'am-previous' });
  let joined = false;
  let current = null; // { id, row, stop() }
  // The machine joined: highlight its row, and either replace the dialog
  // with the success state or, when the dialog is closed, show a toast.
  let joinedID = '';
  const onJoined = jc => {
    if (joined) return;
    joined = true;
    joinedID = jc.machine_id || '';
    const name = jc.machine_name || jc.machine_id;
    const href = jc.machine_id ? `#/machines/${encodeURIComponent(jc.machine_id)}` : null;
    if (joinedID) highlight(joinedID, HIGHLIGHT_MS);
    if (location.hash.startsWith('#/machines')) ctx.reload({ quiet: true, force: true });
    if (!d.isConnected) {
      joinedToast(name, href);
      return;
    }
    // Once the first heartbeat is in, the table behind shows it too.
    const onBeat = () => {
      if (joinedID) highlight(joinedID, HIGHLIGHT_MS);
      if (location.hash.startsWith('#/machines')) ctx.reload({ quiet: true, force: true });
    };
    body.replaceChildren(successView(jc, name, href, () => d.close(), () => d.isConnected, onBeat));
    const view = body.querySelector('.am-success a.btn.primary') || body.querySelector('.am-success button');
    if (view) view.focus();
  };

  // watchInvite(id, label): a status row for one invitation, polled until it
  // is used, expired or revoked. The watch outlives the dialog: a machine
  // that joins after Close still gets its toast.
  const watchInvite = (id, label) => {
    const words = h('span', { class: 'am-state' });
    const revoke = h('button', { class: 'btn link small', type: 'button' }, 'Revoke command');
    const row = h('div', { class: 'row am-status' }, label ? h('span', { class: 'muted small' }, label) : null, words, revoke);
    let last = '';
    let t = null;
    const stop = () => { clearInterval(t); t = null; };
    const show = jc => {
      if (jc.state === last) return;
      last = jc.state;
      if (jc.state === 'used') { stop(); onJoined(jc); return; }
      if (jc.state === 'expired' || jc.state === 'revoked') {
        stop();
        words.replaceChildren(pill('offline', jc.state === 'expired' ? 'Command expired' : 'Revoked'));
        revoke.remove();
        if (row === (current && current.row)) {
          out.dataset.inactive = 'true';
          out.querySelectorAll('.copy-btn').forEach(b => { b.disabled = true; });
        }
        return;
      }
      words.replaceChildren(pill('running', 'Waiting for the machine…'));
    };
    const tick = async () => {
      let jc;
      try { jc = await api.joinTokenStatus(id); } catch { return; }
      show(jc);
    };
    // Revoke: the row stays, with its button, until the server says so.
    const doRevoke = async () => {
      revoke.disabled = true;
      try {
        await api.revokeJoinToken(id);
      } catch (err) {
        revoke.disabled = false;
        await tick();
        if (last !== 'used') say(msg, 'err', `Not revoked: ${err.message}`);
        return false;
      }
      await tick();
      return true;
    };
    revoke.addEventListener('click', doRevoke);
    show({ state: 'unused' });
    t = setInterval(tick, POLL_MS);
    return { id, row, stop, revoke: doRevoke, state: () => last };
  };

  let commandPlatform = 0;
  const create = async req => {
    creating = true;
    gate();
    say(msg, '', '');
    try {
      let res;
      try {
        res = await api.createJoinToken(req);
      } catch (err) {
        // The server's install.sh predates short links: show the full
        // command instead, and say why behind an info button.
        if (req.kind !== 'short' || err.code !== 'installer_outdated') throw err;
        req = { ...req, kind: undefined, ttl_minutes: Math.min(req.ttl_minutes, 60) };
        res = await api.createJoinToken(req);
        res.fallback = true;
      }
      // Replace: the old invitation stays visible, with its Revoke, until
      // its revoke succeeds. If it was used meanwhile, that machine joined.
      const old = current;
      out.dataset.inactive = 'false';
      out.replaceChildren(commandBox(res, req, commandPlatform, index => { commandPlatform = index; }, () => out.dataset.inactive === 'true'));
      const copy = out.querySelector('.copy-btn');
      if (copy) copy.focus();
      current = res.id ? watchInvite(res.id, '') : null;
      status.replaceChildren(current ? current.row : '');
      if (old && old.state() === 'unused') {
        const label = old.row.querySelector('.muted.small') || h('span', { class: 'muted small' });
        label.textContent = 'Previous command';
        if (!label.isConnected) old.row.prepend(label);
        previous.append(old.row);
        if (await old.revoke()) old.row.remove();
      }
      remake.classList.remove('primary');
      if (req.runner_token) {
        // Used once: clear it. Remembered, it is the provision token now.
        tokenBox.clear();
        if (req.remember_runner_token) { askToken = false; tokenBox.el.classList.add('hidden'); }
      }
    } catch (err) {
      // e.g. 403 when the server is on plain HTTP without the admin's opt-in:
      // show the server's message as-is.
      if (!current) {
        out.replaceChildren(kit.errorState({ what: 'a command', err, retry: () => create(req), inline: true }));
      } else {
        say(msg, 'err', err.message);
      }
    } finally {
      creating = false;
      gate();
    }
  };

  form.addEventListener('submit', e => {
    e.preventDefault();
    if (blocker()) { gate(); return; }
    const req = { ttl_minutes: Number(ttl.value), uses: Number(uses.value) || 1 };
    // Single use within the hour: the short link. Otherwise a long token.
    if (req.uses === 1 && req.ttl_minutes <= SHORT_TTL_MAX) req.kind = 'short';
    if (want.checked) {
      req.runner = { repo: repo.value, count: Number(count.value) || 1, labels: [labels.value.trim() || DEFAULT_ROLE] };
      if (askToken) {
        // Used once by the server, then dropped (kept only on Remember).
        req.runner_token = tokenBox.value();
        if (tokenBox.remember()) req.remember_runner_token = true;
      }
    }
    create(req);
  });

  const close = h('button', { class: 'btn icon dlg-x', type: 'button', 'aria-label': 'Close', title: 'Close' }, lucide('x'));
  const head = h('div', { class: 'row dlg-head' }, h('h2', null, 'Add machine'), h('span', { class: 'spacer', style: 'flex:1' }), close);
  const body = h('div', { class: 'am-body' }, reach, out, status, previous, options, msg);
  const d = h('dialog', { class: 'dlg dlg-wide', id: 'add-machine', 'aria-label': 'Add machine' }, head, body);
  close.addEventListener('click', () => d.close());
  // Leaving the page (e.g. "Add repository") closes the dialog with it.
  const onNav = () => d.close();
  window.addEventListener('hashchange', onNav);
  d.addEventListener('close', () => {
    window.removeEventListener('hashchange', onNav);
    ctx.paused = false;
    d.remove();
    if (joined) {
      // Done: the row stays highlighted a moment longer behind the dialog.
      if (joinedID) highlight(joinedID, AFTER_DONE_MS);
      ctx.reload({ quiet: true, force: true });
    }
    if (opener && opener.isConnected) opener.focus();
  });
  document.body.appendChild(d);
  ctx.paused = true;
  d.showModal();
  create({ kind: 'short', ttl_minutes: DEFAULT_TTL, uses: 1 });
  return d;
}

// The command with Copy and the one usage line, per platform tab.
function commandBox(res, req, platform, onSelect, isInactive) {
  const panel = h('div', { role: 'tabpanel', id: 'am-platform-panel' });
  const tabs = ['macOS/Linux', 'Windows'].map((label, index) => {
    const b = h('button', { type: 'button', role: 'tab', 'aria-controls': 'am-platform-panel' }, label);
    b.addEventListener('click', () => select(index));
    b.addEventListener('keydown', e => {
      if (!['ArrowLeft', 'ArrowRight', 'Home', 'End'].includes(e.key)) return;
      e.preventDefault();
      const next = e.key === 'Home' ? 0 : e.key === 'End' ? 1 : 1 - index;
      select(next);
      tabs[next].focus();
    });
    return b;
  });
  const select = index => {
    onSelect(index);
    tabs.forEach((tab, i) => {
      tab.setAttribute('aria-selected', String(i === index));
      tab.tabIndex = i === index ? 0 : -1;
      tab.classList.toggle('on', i === index);
      tab.id = `am-platform-${i}`;
    });
    panel.setAttribute('aria-labelledby', tabs[index].id);
    panel.replaceChildren(platformCommandBox(res, req, index === 1));
    if (isInactive()) panel.querySelectorAll('.copy-btn').forEach(b => { b.disabled = true; });
  };
  select(platform);
  return h('div', null, h('div', { class: 'seg am-platforms', role: 'tablist', 'aria-label': 'Machine operating system' }, tabs), panel);
}

// What a Windows machine gets today (SPEC §3.6, stage 1): the agent joins
// and watches the runners already there; AgentSmith can't create runners on
// Windows yet (#227).
export const WINDOWS_RUNNERS_ISSUE = 'https://github.com/agent-grid/agentsmith/issues/227';

function windowsWatchOnlyNote() {
  return h('p', { class: 'small muted am-line', role: 'note' },
    'Watch only: the agent joins and shows the runners already on this machine. AgentSmith can’t create runners on Windows yet (',
    h('a', { href: WINDOWS_RUNNERS_ISSUE, target: '_blank', rel: 'noopener noreferrer' }, '#227'), ').');
}

export function platformCommandBox(res, req, windows) {
  if (windows && (res.windows !== 'ok' || !res.powershell_command)) {
    const reasons = {
      binaries_missing: 'Windows binaries missing from this dashboard. Refresh dist with the Windows executables and checksums.txt from this release (or run make dist).',
      installer_missing: 'Windows installer missing from this dashboard. Copy install.ps1 and checksums.txt from this release into the server’s dist directory (or run make dist).',
      installer_outdated: 'Windows installer outdated or unverified. Refresh the server’s dist directory with install.ps1 and checksums.txt from this release (or run make dist).',
      runner_unsupported: 'Windows cannot use this invitation: it also creates a runner, and the Windows installer would spend the invitation without creating one. Under Options, turn off “Also create a runner” and choose Replace command. Windows is watch-only for now: AgentSmith can’t create runners there yet (#227).',
    };
    return h('p', { class: 'muted', role: 'status' }, reasons[res.windows] || 'Windows installation is unavailable on this dashboard. Update the server and refresh dist with this release’s files.');
  }
  // One command only: the short link, or the full command when the
  // invitation has no short link (a long token, or the installer fallback).
  // The full command of a short invitation is on the CLI:
  // `agentsmith server token create --short` prints the macOS/Linux one on
  // line 3, and `--json` returns the Windows one as `powershell_command`.
  const main = windows ? res.powershell_short_command || res.powershell_command : res.short_command || res.command;
  const title = windows ? 'Run in an elevated Windows PowerShell (Run as administrator)' : res.fallback
    ? h('span', { class: 'row am-title' }, 'Full join command', h('span', { class: 'tag' }, 'Short link unavailable'),
      kit.infoTip(['The server\'s dist/install.sh is older than this agentsmith, so a short link would not work.',
        'Refresh dist: copy this release\'s files (or run make dist) into <data-dir>/dist.'], { label: 'Why no short link' }))
    : 'Run on the new machine';
  return h('div', { class: 'am-cmd' },
    windows ? windowsWatchOnlyNote() : null,
    kit.commandBox({ text: main, label: 'Copy command', id: 'jt-command', title }),
    h('div', { class: 'small muted am-line' }, usageLine(req.uses || 1, req.ttl_minutes || DEFAULT_TTL)),
    // The visible start of the PowerShell line is the same for every
    // invitation, so say what the whole line does.
    windows ? h('div', { class: 'small muted am-line' }, 'Downloads the installer from this dashboard and runs it only after a complete download.') : null);
}

// The tailnet steps, by platform, for the info button beside the address.
function tailnetSteps() {
  const ext = (href, text) => h('a', { href, target: '_blank', rel: 'noopener noreferrer' }, text);
  return [
    h('strong', null, 'Not on your tailnet yet?'),
    h('div', null, 'Linux: ', h('code', null, TAILNET_STEPS[0]), ', then ', h('code', null, TAILNET_STEPS[1]), ' (', ext('https://tailscale.com/kb/1031/install-linux', 'docs'), ')'),
    h('div', null, 'macOS: install the Tailscale app and sign in (', ext('https://tailscale.com/download/mac', 'download'), ')'),
    h('div', null, 'Windows: install the Tailscale app and sign in (', ext('https://tailscale.com/download/windows', 'download'), ')'),
    'Then run the command below.',
  ];
}

// S1: moving a root agent to the 'agentsmith' account without losing its
// state. The same steps are in README and docs/agents.md.
const rootMigration = () => [
  h('strong', null, 'Managed runner startup disabled'),
  'A root agent observes runners but never starts managed ones. To move it to the \'agentsmith\' account, keeping its state:',
  h('ol', { class: 'tip-steps' },
    h('li', null, 'Drain it (Manage → Drain) until it reads Drained: no runner jobs are running.'),
    h('li', null, 'Stop the root agent; its state stays: ', h('code', null, 'sudo agentsmith service uninstall agent')),
    h('li', null, 'Set the state aside (kept, not deleted): ', h('code', null, 'sudo mv ~root/.agentsmith ~root/.agentsmith.root-agent')),
    h('li', null, 'Paste a new Add machine command as root: the installer creates \'agentsmith\' and enrolls the agent as it.'),
    h('li', null, 'When the new machine shows Online · First heartbeat received, disconnect this one (Manage → Disconnect).')),
  'Observed runners keep running and are never touched.',
];

// The proof line: OS and arch · online · first heartbeat received · a
// reading. '' until the first heartbeat with a sample arrived.
export function proofLine(m) {
  if (!m || !m.last_seen_at || !m.latest) return '';
  const host = m.host || {};
  const parts = [`${osLabel(host.os)} ${host.arch || ''}`.trim(), m.status === 'offline' ? 'offline' : 'online', 'first heartbeat received'];
  if (isNum(m.latest.cpu_pct)) parts.push(`CPU ${fmtPct(m.latest.cpu_pct, 0)}`);
  if (isNum(m.latest.mem_used) && host.mem_total > 0) parts.push(`RAM ${fmtPct((m.latest.mem_used / host.mem_total) * 100, 0)}`);
  return parts.join(' · ');
}

// The success state: a large check and "<name> joined", the proof line once
// the first heartbeat is in, an observe-only warning for a root agent, and
// View machine / Done.
function successView(jc, name, href, done, alive, onBeat) {
  const proof = h('div', { class: 'am-proof small' }, pill('running', 'waiting for first heartbeat…'));
  const observe = h('div', { class: 'row am-observe hidden' },
    pill('warn', 'Observe-only · Runs as root'),
    kit.infoTip(rootMigration(), { label: 'Managed runner startup disabled' }));
  const doneBtn = h('button', { class: 'btn', type: 'button' }, 'Done');
  doneBtn.addEventListener('click', done);
  const view = href ? h('a', { class: 'btn primary', href }, 'View machine') : null;
  const started = Date.now();
  const tick = async () => {
    if (!alive() || Date.now() - started > HEARTBEAT_WAIT_MS) { clearInterval(t); return; }
    let list;
    try { list = await api.machines(); } catch { return; }
    const m = (list.items || []).find(x => x.id === jc.machine_id);
    if (!m) return;
    observe.classList.toggle('hidden', !(m.host && m.host.runs_as_root));
    const line = proofLine(m);
    if (!line) return;
    proof.replaceChildren(h('span', null, line));
    clearInterval(t);
    onBeat();
  };
  const t = setInterval(tick, HEARTBEAT_POLL_MS);
  tick();
  return h('div', { class: 'am-success', role: 'status' },
    h('div', { class: 'am-success-head' }, h('span', { class: 'am-bigcheck', 'aria-hidden': 'true' }, lucide('check')),
      h('h3', null, `${name} joined`)),
    jc.from_ip ? h('div', { class: 'small muted am-from' }, `from ${jc.from_ip}`) : null,
    proof, observe,
    h('div', { class: 'dlg-actions' }, doneBtn, view));
}
