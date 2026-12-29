import { ADMISSION_WORDS, admissionWords } from './admission.js';
// "Run this repo on my fleet" (SPEC.md §3.5): the repo status line, the
// dialog (step 0 allow provisioning, choose machines, the one token prompt,
// live status per machine), "Make it run" (the runs-on line, before/after,
// the test job helper, the first job) and the Get started checklist.
//
//   repoStatus(ctx, repo, rr)            → the line under the repo name
//   openRunOnFleet(ctx, repo, { opener }) → the open <dialog>
//   setupChecklist(setup, { onDismiss })  → the Overview checklist, or null
//
// The pasted token lives only in the dialog's input until submit; it is
// never stored by the page, put in a URL or logged. The page refresh waits
// while the dialog is open (ctx.paused).
import { h, fmtDur, fmtAgo, osLabel } from './dom.js';
import { api } from './api.js';
import { clockOrStamp as clock } from './clock.js';
import { icon } from './status.js';
import { lucide } from './icons/lucide.js';
import * as kit from './kit/index.js';
import { confirmPassword } from './confirmpw.js';
import { CONNECT_HREF, ADD_MACHINE_HREF, WATCH_HREF } from './ghstate.js';
import { ROLE_RULE, roleError, DEFAULT_ROLE, INVALID_ENTRY, provisionSizeTemplate, safeProvisionCommand, safeRunsOn } from './labels.js';

// timing.poll is how often the dialog re-reads; tests shorten it.
export const timing = { poll: 3000 };
const MAX_COUNT = 8;
const enc = encodeURIComponent;

// The allow command for repo, '' when repo isn't a valid owner/repo.
export const allowCommand = repo => provisionSizeTemplate(String(repo || '').toLowerCase());

// A copy box for a provision command, or the fixed line when it can't be
// built safely.
function commandOrInvalid(cmd, opts) {
  return cmd ? kit.commandBox({ ...opts, text: cmd }) : h('p', { class: 'small msg warn' }, INVALID_ENTRY);
}

// The fine-grained token page, prefilled with GitHub's documented
// parameters. Repository selection has no parameter: the dialog names it.
export function tokenLink(repo, remember = false) {
  const [owner] = repo.split('/');
  let name = `agentsmith ${repo}`;
  if (name.length > 40) name = name.slice(0, 40);
  const q = new URLSearchParams({
    name,
    description: `AgentSmith: register self-hosted runners for ${repo} (Administration: write on this one repo).`,
    target_name: owner,
    expires_in: remember ? '30' : '1',
    administration: 'write',
  });
  return `https://github.com/settings/personal-access-tokens/new?${q.toString()}`;
}

// One line per ineligible machine, its reason in words (SPEC.md §3.5
// "Eligibility"). fix is the command, when there is one.
export function reasonText(m, now = Date.now()) {
  if (Object.hasOwn(ADMISSION_WORDS, m.reason)) return admissionWords(m.reason);
  switch (m.reason) {
    case 'offline': return m.offline_since ? `Offline since ${clock(m.offline_since, now)}` : 'Offline';
    case 'agent_too_old': return 'Agent too old: upgrade it to add runners';
    case 'provision_off': return 'Provisioning not enabled here';
    case 'repo_not_allowed': return 'This repo is not allowed here';
    case 'root': return 'Agent runs as root, so it only watches runners';
    case 'draining': return 'Draining: undrain to add runners';
    case 'windows_unsupported': return "Runners on Windows aren't available yet";
    case 'os': return 'This OS is not supported';
    case 'runner_limit': return 'At the 16-runner limit';
    case 'in_progress': return 'A request is already in progress';
    default: return '';
  }
}

// The trust line for a machine already serving other repos (step 2).
export function trustText(m) {
  if (!m.trust_warning) return '';
  const list = (m.other_repos || []).join(', ');
  if (m.trust_warning === 'same_owner') return `Also runs jobs for ${list}: jobs of either repo can reach the other's runners`;
  return `This machine runs jobs for ${list}. Jobs from either can reach the other's runners and secrets.`;
}

// A request's machine line in words (SPEC.md §3.5 step 6).
export function orderText(m, now = Date.now()) {
  const n = m.count === 1 ? '1 runner' : `${m.count} runners`;
  const names = (m.runner_names || []).join(', ');
  switch (m.state) {
    case 'waiting': {
      const left = Math.max(0, Math.round((Date.parse(m.expires_at) - now) / 60000));
      return `Waiting for the machine (expires in ${left} min)`;
    }
    case 'accepted': return `Accepted: creating ${n} next`;
    case 'creating': return `Creating ${n}: downloading`;
    case 'registered': return names ? `Registered ${names}` : 'Registered';
    case 'online': return names ? `Online on GitHub: ${names}` : 'Online on GitHub';
    case 'failed': return `Failed: ${m.error || 'no reason given'}`;
    case 'refused': return `Refused by the machine: ${m.error || 'no reason given'}`;
    case 'expired': return 'Expired before the machine picked it up';
    case 'cancelled': return 'Cancelled';
    default: return m.state;
  }
}

const STATE_PILL = {
  waiting: 'queued', accepted: 'running', creating: 'running', registered: 'running',
  online: 'pass', failed: 'fail', refused: 'fail', expired: 'warn', cancelled: 'cancelled',
};
const RETRYABLE = new Set(['failed', 'refused', 'expired']);

// "3 runners on 2 machines · 2 online · last fleet job 2m ago", or "".
export function statusText(rr, now = Date.now()) {
  const runners = rr.runners || [];
  if (!runners.length) return '';
  const machines = new Set(runners.map(r => r.machine_id || `gh:${r.name}`)).size;
  const online = runners.filter(r => r.status === 'online').length;
  const parts = [`${runners.length} runner${runners.length === 1 ? '' : 's'} on ${machines} machine${machines === 1 ? '' : 's'}`, `${online} online`];
  const stopped = runners.filter(r => r.status === 'stopped').length;
  if (stopped) parts.push(`${stopped} stopped on purpose`);
  if (rr.last_fleet_job_at) parts.push(`last fleet job ${fmtAgo(rr.last_fleet_job_at, now)}`);
  return parts.join(' · ');
}

// The busiest job's runs-on line now and after the change. Only that line
// changes; the dashboard never edits the repo.
// jobOS is the OS a job's labels ask for: linux, darwin or windows, or ""
// when they name none (GitHub-hosted images and the OS runner labels).
export function jobOS(labels) {
  for (const l of labels || []) {
    const v = String(l).toLowerCase();
    if (v.startsWith('ubuntu') || v === 'linux') return 'linux';
    if (v.startsWith('macos')) return 'darwin';
    if (v.startsWith('windows')) return 'windows';
  }
  return '';
}

const OS_LABEL = { linux: 'Linux', darwin: 'macOS', windows: 'Windows' };
const ARCH_LABEL = { amd64: 'X64', arm64: 'ARM64' };
const poolText = p => `${OS_LABEL[p.os] || p.os} ${ARCH_LABEL[p.arch] || p.arch}`;

// platformOf is "Linux, X64" in a line that has GitHub's default labels, else ''.
const platformOf = line => (/^\[self-hosted, ((?:Linux|macOS|Windows), \w+), /.exec(line) || ['', ''])[1];

export { ROLE_RULE, roleError, DEFAULT_ROLE } from './labels.js';

// beforeAfter is the busiest job's runs-on line now and after the change,
// matched to the OS of the machines that got runners (pools: [{os, arch}]).
// The after line is one of runsOn: that OS's capability line, or one without an
// OS when the machines have only one; '' when there is none. A job that asks
// for an OS no machine has gets mismatch, a plain sentence, instead of a
// swap that would move it onto the wrong OS.
export function beforeAfter(busiest, pools, runsOn) {
  const labels = busiest && busiest.labels && busiest.labels.length ? busiest.labels : ['ubuntu-latest'];
  const before = labels.length === 1 ? `runs-on: ${labels[0]}` : `runs-on: [${labels.join(', ')}]`;
  const os = jobOS(labels);
  if (!os) return { before, after: runsOn && runsOn[0] ? `runs-on: ${runsOn[0]}` : '' };
  const all = pools || [];
  if (!all.some(p => p.os === os)) {
    const have = [...new Set(all.map(poolText))].join(' and ') || 'none yet';
    return { before, mismatch: `This job runs on ${OS_LABEL[os]} today; your runners for this repo are ${have}. Moving it would run it on the wrong OS: point a job that builds on ${have} at them instead, or add runners on a ${OS_LABEL[os]} machine.` };
  }
  const line = (runsOn || []).find(l => l.includes(`, ${OS_LABEL[os]}, `))
    || (all.every(p => p.os === os) && (runsOn || []).find(l => !platformOf(l)));
  return { before, after: line ? `runs-on: ${line}` : '' };
}

export function firstJobText(fj) {
  if (!fj) return '';
  const parts = [`First job ran on ${fj.machine || 'a fleet machine'}`, fj.name];
  if (fj.duration_s !== undefined && fj.duration_s !== null) parts.push(fmtDur(fj.duration_s));
  return parts.join(' · ');
}

// ---- Repo page status line -------------------------------------------

export function repoStatus(ctx, repo, rr, tw) {
  const open = kit.action({ label: 'Run this repo on my fleet', icon: 'server', small: true, primary: !(rr.runners || []).length });
  open.addEventListener('click', e => { e.preventDefault(); openRunOnFleet(ctx, repo, { opener: open }); });
  const text = statusText(rr);
  const line = h('div', { class: 'statusline fleet-status', 'data-scope': 'fleet-status' },
    text ? h('span', null, text) : h('span', { class: 'muted' }, 'No runners yet'),
    h('span', { class: 'spacer' }), open);
  // A request stays until dismissed, or for 7 days (the server's window).
  const reqs = rr.requests || [];
  const parts = [line, ...reqs.map(r => requestBlock(ctx, r))];
  // Once runners are registered, Make it run stays on the repo page.
  const last = reqs.find(r => (r.machines || []).some(m => m.state === 'registered' || m.state === 'online')) || null;
  const make = hasResult(rr) ? makeItRunSection(last, tw || null) : null;
  if (make) {
    const det = h('details', { class: 'fleet-request fleet-make', open: !makeClosed.has(repo) },
      h('summary', { 'data-key': `make:${repo}`, tabindex: 0 }, h('strong', null, 'Make it run'), h('span', { class: 'small muted' }, ' · the runs-on line and a test job')),
      make);
    det.addEventListener('toggle', () => { if (det.open) makeClosed.delete(repo); else makeClosed.add(repo); });
    parts.push(det);
  }
  return parts.length === 1 ? line : h('div', null, ...parts);
}

// Repos whose Make it run the user folded, kept across the refresh.
const makeClosed = new Set();

function requestBlock(ctx, req) {
  const dismiss = h('button', { class: 'btn small', type: 'button' }, req.open ? 'Cancel waiting orders' : 'Dismiss');
  dismiss.addEventListener('click', async () => {
    dismiss.disabled = true;
    try { await api.cancelProvision(req.id); } catch { dismiss.disabled = false; return; }
    ctx.reload({ quiet: true, force: true });
  });
  return h('div', { class: 'fleet-request', 'data-scope': `fleet-req:${req.id}` },
    requestLines(req),
    firstJobLine(req.first_job),
    h('div', { class: 'row' }, dismiss));
}

function requestLines(req, onRetry) {
  return h('ul', { class: 'fleet-lines', 'aria-label': `Runner request for ${req.repo}` },
    (req.machines || []).map(m => h('li', { class: 'row' },
      h('span', { class: ['att-shape', STATE_PILL[m.state] || 'queued'], title: m.state, 'aria-label': m.state }, icon(STATE_PILL[m.state] || 'queued')),
      h('strong', null, m.name),
      h('span', { class: 'small' }, orderText(m)),
      onRetry && RETRYABLE.has(m.state) ? retryButton(() => onRetry(m)) : null)));
}

function retryButton(fn) {
  const b = h('button', { class: 'btn small', type: 'button' }, 'Retry');
  b.addEventListener('click', fn);
  return b;
}

// machineSig is what a machine row shows; a row is rebuilt on refresh only
// when it changes, so typed input elsewhere is never touched.
export function machineSig(m) {
  return JSON.stringify([m.eligible, m.reason || '', m.fix || '', m.trust_warning || '', m.other_repos || [], m.offline_since || '', m.name, m.os, m.arch]);
}

// rowsToRebuild is the set of machine ids whose row must be built (new or
// changed) given the signatures shown now (id → sig).
export function rowsToRebuild(shown, machines) {
  const out = new Set();
  for (const m of machines) if (shown.get(m.id) !== machineSig(m)) out.add(m.id);
  return out;
}

// hasResult: some request registered runners, or a fleet runner for the
// repo is online: reopening shows the result and Make it run, not the form.
export function hasResult(rr) {
  return (rr.requests || []).some(r => (r.machines || []).some(m => m.state === 'registered' || m.state === 'online')) ||
    (rr.runners || []).some(r => r.machine_id && r.status === 'online');
}

// startView is what the dialog opens on: an open request's live lines, the
// result with Make it run, or the form.
export function startView(rr) {
  if ((rr.requests || []).some(r => r.open)) return 'status';
  return hasResult(rr) ? 'result' : 'choose';
}

// tokenNote says, after submit, what happened to a pasted token.
export function tokenNote(req) {
  if (!req || !req.token) return '';
  return req.remember ? 'Your token is remembered until it expires; forget it on the GitHub card in Settings.' : 'Your token was used once and not stored.';
}

// ---- The dialog --------------------------------------------------------

// role: a role to prefill (the consent suggestion's link), checked first.
export function openRunOnFleet(ctx, repo, { opener, role } = {}) {
  const presetRole = role && !roleError(role) ? role : '';
  const close = h('button', { class: 'btn icon dlg-x', type: 'button', 'aria-label': 'Close', title: 'Close' }, lucide('x'));
  const head = h('div', { class: 'row dlg-head' }, h('h2', null, 'Run this repo on my fleet'), h('span', { class: 'spacer', style: 'flex:1' }), close);
  const body = h('div', { class: 'dlg-body fleet-flow' }, kit.emptyState({ text: 'Loading machines…', inline: true }));
  const d = h('dialog', { class: 'dlg dlg-wide', id: 'run-on-fleet', 'aria-label': 'Run this repo on my fleet' }, head, body);
  close.addEventListener('click', () => d.close());
  let timer = null;
  const stop = () => { if (timer) clearTimeout(timer); timer = null; };
  d.addEventListener('close', () => {
    stop();
    ctx.paused = false;
    d.remove();
    if (opener && opener.isConnected) opener.focus();
    ctx.reload({ quiet: true, force: true });
  });
  window.addEventListener('hashchange', () => d.close(), { once: true });
  document.body.appendChild(d);
  ctx.paused = true;
  d.showModal();

  // Choices survive the eligibility refresh: machine id → { on, count, ack }.
  const choices = new Map();
  let inForm = true;
  // The machines of the last refresh, and the "jobs that could run here"
  // refresh, set by the token step.
  let lastMachines = [];
  let refreshMatches = () => {};

  const showError = (el, err) => { el.className = 'msg err'; el.textContent = err.message || String(err); };

  async function loadChoose(force) {
    let rr;
    try {
      rr = await api.repoRunners(repo);
    } catch (e) {
      body.replaceChildren(kit.errorState({ what: 'the machines', err: e, retry: loadChoose, inline: true }));
      return;
    }
    if (!d.open || !inForm) return;
    // An open request: its live lines. Runners already registered: the
    // result and Make it run, with "Add runners on more machines".
    const view = force ? 'choose' : startView(rr);
    if (view === 'status') { showStatus(rr.requests.find(r => r.open).id); return; }
    if (view === 'result') { showResult(rr); return; }
    renderChoose(rr);
    // Rows turn eligible on their next heartbeat after step 0. The refresh
    // rebuilds only rows that changed; the token form is never rebuilt.
    stop();
    timer = setTimeout(() => loadChoose(true), timing.poll * 2);
  }

  async function showResult(rr) {
    inForm = false;
    const last = (rr.requests || []).find(r => (r.machines || []).some(m => m.state === 'registered' || m.state === 'online'));
    let tw = null;
    try { tw = await api.testWorkflow(repo); } catch { tw = null; }
    if (!d.open) return;
    const more = h('button', { class: 'btn', type: 'button' }, 'Add runners on more machines');
    more.addEventListener('click', () => { inForm = true; loadChoose(true); });
    const parts = [];
    if (last) parts.push(h('section', { class: 'fleet-step', 'aria-label': 'Result' }, h('h3', null, `Runners for ${repo}`), requestLines(last), firstJobLine(last.first_job)));
    else parts.push(h('p', null, statusText(rr)));
    const make = makeItRunSection(last, tw);
    if (make) parts.push(make);
    parts.push(h('div', { class: 'row' }, more));
    body.replaceChildren(...parts);
  }

  // The form's parts, built once and then updated in place.
  let form = null; // { step0, list, rows: Map(id → { sig, el }) }

  function renderChoose(rr) {
    const machines = rr.machines || [];
    lastMachines = machines;
    // Machines that already run this repo are not ticked again by default.
    const runsRepo = new Set((rr.runners || []).map(r => r.machine_id).filter(Boolean));
    for (const m of machines) {
      if (!choices.has(m.id)) choices.set(m.id, { on: !!m.default && !runsRepo.has(m.id), count: 1, ack: false });
      const c = choices.get(m.id);
      if (!m.eligible) c.on = false;
    }
    if (!machines.length) {
      form = null;
      body.replaceChildren(kit.emptyState({ text: 'No machines yet.', action: { label: 'Add machine', href: ADD_MACHINE_HREF, icon: 'plus', primary: true }, inline: true }));
      return;
    }
    if (!form || !body.contains(form.list)) {
      form = { step0: h('div'), list: h('ul', { class: 'fleet-machines' }), rows: new Map() };
      const parts = [];
      if (!rr.watched) {
        parts.push(h('div', { class: 'msg warn' }, `${repo} is not on the watch list yet. Add it first, then come back.`,
          ' ', h('a', { href: WATCH_HREF }, 'Add repository')));
      }
      parts.push(form.step0, h('section', { class: 'fleet-step', 'aria-label': 'Choose machines' },
        h('h3', null, 'Choose machines'),
        h('p', { class: 'small muted' }, `Each runner gets the labels self-hosted, its OS and its arch, plus one role label (${DEFAULT_ROLE} unless you set another below), and a name like linux-arm64-3.`),
        form.list));
      parts.push(credentialStep(rr));
      body.replaceChildren(...parts);
    }
    // Step 0: machines that still need the allowlist entry (no inputs).
    const needAllow = machines.filter(m => m.reason === 'provision_off' || m.reason === 'repo_not_allowed');
    form.step0.replaceChildren(...(needAllow.length ? [h('section', { class: 'fleet-step', 'aria-label': 'Allow provisioning' },
      h('h3', null, 'Step 0 · Allow provisioning on the machine'),
      h('p', { class: 'small' }, `Run this once on each machine below. AgentSmith can only add runners for repos the machine allows; the dashboard can't change that list.`),
      commandOrInvalid(allowCommand(repo), { label: 'Copy command', id: 'fleet-allow' }),
      h('p', { class: 'small muted' }, 'Replace <size> with size-s or size-m. Enter the same label when adding the runners.'),
      h('p', { class: 'small muted' }, `Still needed on: ${needAllow.map(m => m.name).join(', ')}. They turn eligible on their next heartbeat.`))] : []));
    // Rows: only new or changed ones are built; the others keep their nodes.
    const shown = new Map([...form.rows].map(([id, r]) => [id, r.sig]));
    const rebuild = rowsToRebuild(shown, machines);
    const next = new Map();
    for (const m of machines) {
      const old = form.rows.get(m.id);
      next.set(m.id, rebuild.has(m.id) || !old ? { sig: machineSig(m), el: machineRow(m, choices.get(m.id)) } : old);
    }
    machines.forEach((m, i) => {
      const el = next.get(m.id).el;
      if (form.list.children[i] !== el) {
        const old = form.rows.get(m.id);
        if (old && old.el !== el && old.el.parentNode === form.list) old.el.replaceWith(el);
        else form.list.insertBefore(el, form.list.children[i] || null);
      }
    });
    for (const [id, r] of form.rows) if (!next.has(id)) r.el.remove();
    while (form.list.children.length > machines.length) form.list.lastChild.remove();
    form.rows = next;
  }

  function machineRow(m, c) {
    const box = h('input', { type: 'checkbox', checked: c.on, disabled: !m.eligible || (m.trust_warning === 'other_owner' && !c.ack), 'aria-label': `Use ${m.name}` });
    box.addEventListener('change', () => { c.on = box.checked; refreshMatches(); });
    const count = h('input', { type: 'number', min: 1, max: MAX_COUNT, value: c.count, class: 'fleet-count', disabled: !m.eligible, 'aria-label': `Runners on ${m.name}` });
    count.addEventListener('input', () => { c.count = Math.min(MAX_COUNT, Math.max(1, parseInt(count.value, 10) || 1)); });
    const lines = [];
    if (!m.eligible) {
      lines.push(h('div', { class: 'small muted' }, reasonText(m), m.reason === 'provision_off' || m.reason === 'repo_not_allowed' ? ' · see step 0' : ''));
      // The allow command is step 0's, shown once above.
      const allow = m.reason === 'provision_off' || m.reason === 'repo_not_allowed';
      // A provision command from the server is checked again before Copy.
      const fix = m.fix && m.fix.startsWith('sudo agentsmith agent provision') ? safeProvisionCommand(m.fix) : m.fix;
      // A Windows machine has no command yet: never a fix line, whatever came.
      if (m.fix && !allow && m.reason !== 'windows_unsupported' && !Object.hasOwn(ADMISSION_WORDS, m.reason)) lines.push(commandOrInvalid(fix, { label: 'Copy', id: `fix-${m.id}` }));
      if (m.reason === 'root') lines.push(h('div', { class: 'small muted' }, 'Replace USER with the account that should own the runners.'));
    } else if (m.trust_warning === 'same_owner') {
      lines.push(h('div', { class: 'small' }, trustText(m)));
    } else if (m.trust_warning === 'other_owner') {
      const ack = h('input', { type: 'checkbox', checked: c.ack });
      ack.addEventListener('change', () => { c.ack = ack.checked; box.disabled = !ack.checked; if (!ack.checked) { box.checked = false; c.on = false; } refreshMatches(); });
      lines.push(h('label', { class: 'small fleet-ack' }, ack, ' ', trustText(m)));
    }
    return h('li', { class: ['fleet-machine', m.eligible ? null : 'ineligible'] },
      h('label', { class: 'row' }, box, h('strong', null, m.name), h('span', { class: 'muted small' }, `${osLabel(m.os)} ${m.arch}`)),
      m.eligible ? h('label', { class: 'small row' }, count, ' runners') : null,
      ...lines);
  }

  function credentialStep(rr) {
    const msg = h('div', { class: 'msg', role: 'status', 'aria-live': 'polite' });
    const submit = h('button', { class: 'btn primary', type: 'submit', disabled: !rr.watched }, 'Add runners');
    let token = null, remember = null;
    const fields = [];
    if (rr.credential === 'provision') {
      fields.push(h('p', { class: 'small' }, 'Using your remembered provision token. Forget it on the GitHub card in Settings.'));
    } else {
      token = h('input', { type: 'password', autocomplete: 'off', spellcheck: 'false', id: 'fleet-token', 'aria-label': 'GitHub token', placeholder: 'github_pat_…' });
      remember = h('input', { type: 'checkbox', id: 'fleet-remember' });
      const link = h('a', { href: tokenLink(repo), target: '_blank', rel: 'noopener noreferrer' }, `Create a GitHub token for ${repo}`);
      const expiry = h('span', null, '1-day');
      remember.addEventListener('change', () => {
        link.href = tokenLink(repo, remember.checked);
        expiry.textContent = remember.checked ? '30-day' : '1-day';
      });
      fields.push(
        h('p', null, link, h('span', { class: 'small muted' }, ' · opens GitHub with the name, owner, ', expiry, ' expiry and Administration: write filled in')),
        h('p', { class: 'small' }, 'Under ', h('strong', null, 'Repository access'), ', choose ', h('strong', null, 'Only select repositories'), ` and pick ${repo}. Then paste the token here.`),
        h('label', { class: 'field' }, 'Token', token),
        h('label', { class: 'small row' }, remember, ' Remember this token (until it expires; asks for the admin password)'),
        h('p', { class: 'small muted' }, 'Used once to check the repo and create one registration token per machine, then dropped. Never stored unless you tick Remember.'));
    }
    const extra = h('input', { type: 'text', id: 'fleet-extra-label', autocomplete: 'off', spellcheck: 'false', maxlength: 32,
      value: presetRole, placeholder: 'size-s', 'aria-describedby': 'fleet-extra-rule' });
    fields.push(h('label', { class: 'field' }, 'Role label', extra),
      h('p', { class: 'small muted', id: 'fleet-extra-rule' }, ROLE_RULE,
        ' New runners also get self-hosted, their OS and their arch, and are named like linux-arm64-3.'));
    // Which of this repo's jobs could run on the new runners: every job whose
    // runs-on labels are all among [self-hosted, OS, arch, role]. The role
    // label doesn't keep a job that asks for less away.
    const matches = h('section', { class: 'fleet-matches', 'aria-label': 'Jobs that could run on the new runners', 'aria-live': 'polite' });
    const ackRelease = h('input', { type: 'checkbox', id: 'fleet-ack-release' });
    let releaseLane = false, matchSeq = 0, matchTimer = null;
    const platforms = () => [...new Set([...choices].filter(([, c]) => c.on).map(([id]) => {
      const m = lastMachines.find(x => x.id === id);
      return m ? `${m.os}/${m.arch}` : '';
    }).filter(Boolean))];
    // The "asks for less" example, for the chosen platform: [self-hosted, OS].
    const lessExample = plats => {
      const os = [...new Set(plats.map(p => OS_LABEL[p.split('/')[0]] || p.split('/')[0]))];
      return os.length === 1 ? `[self-hosted, ${os[0]}]` : '[self-hosted]';
    };
    const renderMatches = (jm, plats) => {
      releaseLane = !!jm.release_lane;
      if (!releaseLane) ackRelease.checked = false;
      const parts = [h('h4', null, 'These jobs could run on the new runners')];
      if (!jm.items.length) {
        parts.push(h('p', { class: 'small' }, `None of ${repo}'s jobs from the last ${jm.window_days} days asks only for labels these runners carry.`));
      } else {
        parts.push(h('ul', { class: 'fleet-match-list' }, jm.items.map(m => h('li', { class: m.release_word ? 'release' : null },
          h('strong', null, `${m.workflow} / ${m.job}`), h('span', { class: 'small muted' }, ` runs-on: [${m.labels.join(', ')}]`),
          m.release_word ? h('span', { class: 'small fleet-release-word' }, ` · release lane ("${m.release_word}")`) : null))));
      }
      parts.push(h('p', { class: 'small muted' }, `GitHub gives a runner every job whose runs-on labels it all carries, so the role label doesn't keep a job that asks for less, such as ${lessExample(plats)}, away. What keeps a job off these runners is what it asks for, plus repo scope.`),
        h('p', { class: 'small muted' }, `Only jobs that ran in the last ${jm.window_days} days are checked. Workflows that haven't run, such as dispatch-only release workflows, aren't: check their runs-on lines in the YAML too.`));
      if (releaseLane) {
        parts.push(h('div', { class: 'msg warn fleet-release', role: 'alert' }, lucide('circle-alert', { size: 14 }), ' ',
          h('strong', null, 'Release-lane jobs could run on these runners.'),
          ' A release, deploy, publish or signing job that lands here runs with its secrets on this machine. Change those workflows to ask for their own runner first.'),
        h('label', { class: 'small row fleet-ack-release' }, ackRelease, ' I\'ve checked: these release-lane jobs may run on the new runners'));
      }
      matches.replaceChildren(...parts);
    };
    refreshMatches = () => {
      clearTimeout(matchTimer);
      matchTimer = setTimeout(async () => {
        const label = extra.value.trim() || DEFAULT_ROLE;
        const plats = platforms();
        const seq = ++matchSeq;
        const why = roleError(label);
        if (why || !plats.length) {
          releaseLane = false;
          matches.replaceChildren(h('h4', null, 'These jobs could run on the new runners'),
            h('p', { class: 'small muted fleet-matches-why' }, why
              ? `Can't list them until the role label is valid: ${why}`
              : 'Choose at least one machine to see which of this repo\'s jobs could run on its new runners.'));
          return;
        }
        try {
          const jm = await api.jobMatches(repo, label, plats);
          if (seq === matchSeq) renderMatches(jm, plats);
        } catch (err) {
          if (seq === matchSeq) matches.replaceChildren(h('p', { class: 'small muted' }, 'Could not list the jobs that could run on these runners: ', err.message || String(err)));
        }
      }, 250);
    };
    extra.addEventListener('input', refreshMatches);
    fields.push(matches);
    refreshMatches();
    const form = h('form', { class: 'fleet-step', 'aria-label': 'GitHub token' }, h('h3', null, 'GitHub token'), ...fields, h('div', { class: 'dlg-actions' }, msg, submit));
    form.addEventListener('submit', async e => {
      e.preventDefault();
      const chosen = [...choices.entries()].filter(([, c]) => c.on).map(([id, c]) => ({ machine_id: id, count: c.count, ack_trust: c.ack || undefined }));
      if (!chosen.length) { showError(msg, new Error('Choose at least one machine.')); return; }
      const req = { machines: chosen };
      const label = extra.value.trim() || DEFAULT_ROLE;
      const bad = roleError(label);
      if (bad) { showError(msg, new Error(bad)); extra.focus(); return; }
      req.label = label;
      if (releaseLane && !ackRelease.checked) {
        showError(msg, new Error('Release-lane jobs could run on these runners: check them, then tick the acknowledgement.'));
        ackRelease.focus();
        return;
      }
      if (releaseLane) req.ack_release_jobs = true;
      if (token) {
        if (!token.value.trim()) { showError(msg, new Error(`Paste a GitHub token for ${repo}.`)); token.focus(); return; }
        req.token = token.value.trim();
        if (remember.checked) req.remember = true;
      }
      msg.className = 'msg'; msg.textContent = '';
      const done = st => {
        if (token) token.value = '';
        note = tokenNote(req);
        showStatus(st.id, st);
      };
      // Remember stores a write credential: "Confirm it's you" asks for the
      // admin password and sends it on this same request. Cancel keeps the
      // form as it was.
      if (req.remember) {
        const out = await confirmPassword({
          ctx, opener: submit, confirmLabel: 'Add runners',
          why: 'Asked again because Remember stores a GitHub write token on the dashboard.',
          action: password => api.provision(repo, { ...req, password }),
        });
        if (out) done(out.value);
        return;
      }
      submit.disabled = true;
      msg.textContent = 'Checking the repo and creating registration tokens…';
      try {
        done(await api.provision(repo, req));
      } catch (err) {
        submit.disabled = false;
        showError(msg, err);
      }
    });
    return form;
  }

  // ---- Live status -------------------------------------------------------
  let made = null, madeFor = 0; // the Make it run section, built again only when more machines are online
  let note = ''; // what happened to the pasted token, shown with the status

  async function showStatus(id, first) {
    inForm = false;
    stop();
    let st = first;
    if (!st) {
      try { st = await api.provisionRequest(id); } catch (e) {
        body.replaceChildren(kit.errorState({ what: 'the request', err: e, retry: () => showStatus(id), inline: true }));
        return;
      }
    }
    if (!d.open) return;
    const retry = () => { inForm = true; choices.clear(); made = null; form = null; loadChoose(true); };
    const parts = [h('section', { class: 'fleet-step', 'aria-label': 'Status' },
      h('h3', null, `Adding runners to ${st.repo}`),
      requestLines(st, retry),
      note ? h('p', { class: 'small muted', role: 'status' }, note) : null)];
    if (st.open) {
      const cancel = h('button', { class: 'btn small', type: 'button' }, 'Cancel waiting orders');
      cancel.addEventListener('click', async () => { cancel.disabled = true; try { await api.cancelProvision(id); } catch { /* shown on next poll */ } showStatus(id); });
      parts.push(h('div', { class: 'row' }, cancel, h('span', { class: 'small muted' }, 'Machines that already started keep going.')));
    }
    const on = (st.machines || []).filter(m => m.state === 'online').length;
    if (on) {
      if (!made || madeFor !== on) { made = await makeItRun(st); madeFor = on; }
      if (made) parts.push(made);
      const fj = firstJobLine(st.first_job);
      if (fj) parts.push(fj);
    }
    body.replaceChildren(...parts);
    timer = setTimeout(() => showStatus(id), timing.poll);
  }

  async function makeItRun(st) {
    let tw;
    try { tw = await api.testWorkflow(st.repo); } catch { tw = null; }
    return makeItRunSection(st, tw);
  }

  loadChoose();
  return d;
}

export function firstJobLine(fj) {
  if (!fj) return null;
  const text = firstJobText(fj);
  return h('div', { class: 'msg ok fleet-first', role: 'status' }, lucide('check', { size: 14 }), ' ',
    fj.url ? h('a', { href: fj.url, target: '_blank', rel: 'noopener noreferrer' }, text) : text);
}

// lessThan is a subset of a capability line, for the "asks for less"
// example: "[self-hosted, macOS, ARM64, ci]" → "[self-hosted, macOS]".
export function lessThan(line) {
  const parts = String(line || '').replace(/^\[|\]$/g, '').split(',').map(x => x.trim()).filter(Boolean);
  return `[${parts.slice(0, Math.min(2, parts.length)).join(', ')}]`;
}

// workflowLines are the runs-on lines to suggest: the request's that one of the
// repo's runners still takes, else what the repo's runners take (tw). A line that
// none takes is never one of them: its job would wait forever. Only well-formed
// lines, as they come from agent-reported platforms.
export function workflowLines(st, tw) {
  const real = ((tw && tw.runs_on) || []).filter(safeRunsOn);
  const both = real.filter(l => ((st && st.runs_on) || []).includes(l)); // in the server's order: an online runner's first
  return both.length ? both : real;
}

// Step 7: the exact runs-on line, the busiest job's before/after and the
// test job helper; null without a line. The dashboard never edits the repo or
// starts a run.
export function makeItRunSection(st, tw) {
  const runsOn = workflowLines(st, tw);
  if (!runsOn.length) return null;
  const repo = (st && st.repo) || 'this repo';
  const parts = [h('h3', null, 'Make it run')];
  parts.push(h('p', { class: 'small' }, 'Point a job at your fleet with this line in its workflow:'));
  for (const line of runsOn) parts.push(kit.commandBox({ text: `runs-on: ${line}`, label: 'Copy', id: `runs-on-${line}` }));
  // A line of one label has no subset to warn about.
  const wide = runsOn.find(l => lessThan(l) !== l);
  if (wide) parts.push(h('p', { class: 'small muted fleet-capability' }, `These runners are named for what they are, not for a machine. This line keeps the job on runners with this role. It doesn't keep other jobs off them: GitHub gives a runner every job whose runs-on labels it all carries, so any job in ${repo} asking for a subset, such as ${lessThan(wide)}, can land there too. What protects them is what ${repo}'s jobs ask for, plus repo scope.`));
  // Runners from before roles have that label.
  if (!runsOn.some(l => /[[ ]agentsmith[,\]]/.test(l))) parts.push(h('p', { class: 'small muted fleet-legacy' }, 'Workflows that still ask for agentsmith, such as runs-on: [self-hosted, agentsmith], won\'t reach these new runners: change them to the line above.'));
  if (runsOn.every(platformOf) && new Set(runsOn.map(platformOf)).size > 1) {
    parts.push(h('p', { class: 'small muted' }, 'Your machines run more than one OS or architecture, so each line names one: a job built for one pool would fail on another.'));
  }
  if (tw && tw.busiest) {
    // The machines that got runners: the request's, else the repo's pools.
    const pools = st && st.machines && st.machines.length && (st.runs_on || []).includes(runsOn[0])
      ? st.machines.filter(m => m.state === 'online' || m.state === 'registered').map(m => ({ os: m.os, arch: m.arch }))
      : (tw.pools || []);
    const ba = beforeAfter(tw.busiest, pools, runsOn);
    const wf = tw.busiest.url ? h('a', { href: tw.busiest.url, target: '_blank', rel: 'noopener noreferrer' }, tw.busiest.workflow) : h('strong', null, tw.busiest.workflow);
    if (ba.mismatch) {
      parts.push(h('p', { class: 'small' }, 'Your busiest job, ', wf, ` · ${tw.busiest.job} (${ba.before}): `, ba.mismatch));
    } else if (ba.after) {
      parts.push(h('p', { class: 'small' }, 'In ', wf, ` (job ${tw.busiest.job}), only this line changes:`));
      parts.push(h('pre', { class: 'fleet-diff', 'aria-label': 'Before and after' },
        h('span', { class: 'del' }, `- ${ba.before}`), '\n', h('span', { class: 'add' }, `+ ${ba.after}`)));
    }
  }
  if (tw) {
    parts.push(h('h4', null, 'Run a test job'));
    if (tw.exists) {
      parts.push(h('p', null, h('a', { class: 'btn', href: tw.run_url, target: '_blank', rel: 'noopener noreferrer' }, 'Run a test job'),
        h('span', { class: 'small muted' }, ' opens GitHub\'s Run workflow page for agentsmith-hello.yml.')));
    } else {
      parts.push(h('p', { class: 'small' }, `Commit this file as ${tw.path} on the default branch, then press Run workflow on GitHub. It runs only when you press it.`));
      // The test job asks for exactly the line shown above, role included.
      parts.push(kit.commandBox({ text: String(tw.yaml || '').replace(/runs-on: .*/, `runs-on: ${runsOn[0]}`), label: 'Copy file', id: 'hello-yaml' }));
      parts.push(h('p', null, h('a', { href: tw.run_url, target: '_blank', rel: 'noopener noreferrer' }, 'Open the workflow on GitHub')));
    }
  }
  return h('section', { class: 'fleet-step', 'aria-label': 'Make it run' }, parts);
}

// ---- Get started checklist (Overview) ---------------------------------

export function setupSteps(s) {
  return [
    { key: 'github', done: s.github, text: 'Connect GitHub', href: CONNECT_HREF },
    { key: 'machine', done: s.machine, text: 'Add a machine', href: ADD_MACHINE_HREF },
    { key: 'runners', done: s.runners, text: 'Add runners to a repo', href: '#/repos', hint: s.provision_allowed ? '' : 'first allow provisioning on a machine' },
    { key: 'job', done: s.job, text: 'Run a job', href: '#/repos', hint: 'commit a workflow with the pool labels and the role your runners carry' },
  ];
}

export function setupChecklist(s, { onDismiss } = {}) {
  if (!s || s.done) return null;
  const steps = setupSteps(s);
  const next = steps.find(x => !x.done);
  const dismiss = h('button', { class: 'btn small', type: 'button' }, 'Dismiss');
  dismiss.addEventListener('click', async () => {
    dismiss.disabled = true;
    try { await api.dismissSetup(); if (onDismiss) onDismiss(); } catch { dismiss.disabled = false; }
  });
  return h('section', { class: 'panel setup-list', 'data-scope': 'setup', 'aria-label': 'Get started' },
    h('div', { class: 'panel-head row' }, h('h2', null, 'Get started'), h('span', { class: 'spacer', style: 'flex:1' }), dismiss),
    // Like every other Overview card, the content sits in .panel-body. Each
    // step is a mark (check or empty dot) and one run of text, so a long hint
    // wraps under its own label, not in a column beside it.
    h('div', { class: 'panel-body' }, h('ol', { class: 'setup-steps' }, steps.map(x => h('li', { class: x.done ? 'done' : null },
      h('span', { class: 'setup-mark', 'aria-hidden': 'true' }, x.done ? lucide('check', { size: 14 }) : h('span', { class: 'setup-dot' })),
      h('span', { class: 'setup-text' },
        x.done ? h('span', { class: 'muted' }, x.text) : x === next ? h('a', { href: x.href }, h('strong', null, x.text)) : h('span', null, x.text),
        !x.done && x.hint && x === next ? h('span', { class: 'small muted' }, ` · ${x.hint}`) : null))))));
}

export const repoFleetHref = repo => {
  const [o, r] = repo.split('/');
  return `#/repos/${enc(o)}/${enc(r)}?fleet=1`;
};

// ---- Exposed repos (Overview attention) -------------------------------

// exposureText is the attention line for one Overview.exposed entry.
export function exposureText(e) {
  switch (e.state) {
    case 'public': return `${e.repo} is public: any fork's pull request can run on its fleet runners`;
    case 'fork_pr': return `${e.repo} runs fork pull request workflows: fork code can run on its fleet runners`;
    default: return `Can't confirm ${e.repo} is still private with fork PR workflows off`;
  }
}

// exposureItems are Overview attention rows (SPEC.md §3.5 "Limits"), each
// with "Drain these machines": a first click asks, a second drains every
// listed machine that isn't draining yet. Nothing stops by itself.
export function exposureItems(exposed, { onDone } = {}) {
  return (exposed || []).map(e => {
    const todo = (e.machines || []).filter(m => !m.draining);
    let action = null;
    if (todo.length) {
      const names = todo.map(m => m.name).join(', ');
      const b = h('button', { class: 'btn small', type: 'button' }, 'Drain these machines');
      let armed = false;
      b.addEventListener('click', async () => {
        if (!armed) { armed = true; b.textContent = `Drain ${names}?`; b.classList.add('primary'); return; }
        b.disabled = true;
        for (const m of todo) { try { await api.drainMachine(m.id, 'undrain'); } catch { /* the row stays; retry */ } }
        if (onDone) onDone();
      });
      action = b;
    }
    const where = (e.machines || []).map(m => `${m.name}${m.draining ? ' (draining)' : ''}`).join(', ');
    return {
      key: `exposed:${e.repo}`,
      kind: e.state === 'unknown' ? 'warn' : 'fail',
      what: exposureText(e),
      meta: where ? `On ${where}` : null,
      info: e.checked_at ? kit.tipFacts([['Last checked', clock(e.checked_at)]]) : null,
      action,
    };
  });
}
