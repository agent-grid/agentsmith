// Runner-order consent, made visible (#192, SPEC.md §3.5, §7). The consent
// is an on-machine root command; these only say where it stands and show
// the exact command (repo form, never the owner form) and how to undo it.
import { ADMISSION_WORDS, admissionWords } from './admission.js';
import { h } from './dom.js';
import * as kit from './kit/index.js';
import { INVALID_ENTRY, safeProvisionCommand, provisionDeny, validRepo, provisionSizeTemplate, SIZE_HINT, suggestedSize } from './labels.js';

const SIZE = SIZE_HINT;
const PLACEHOLDER_ALLOW = `sudo agentsmith agent provision allow OWNER/REPO --labels ${SIZE}`;
const PLACEHOLDER_DENY = 'sudo agentsmith agent provision deny OWNER/REPO';
// A Windows machine (runner_orders.state unsupported, SPEC.md §3.6): the
// row and the machine page say this and show no command.
const WINDOWS_WATCH_ONLY = "Watch only: Agent Smith can't create runners on Windows yet";
// checked: a server-sent provision command, re-checked (the placeholders
// are constants), else ''.
function checked(cmd) {
  if (cmd === PLACEHOLDER_ALLOW || cmd === PLACEHOLDER_DENY) return cmd;
  const s = String(cmd || '');
  const allow = /^sudo agentsmith agent provision allow (\S+) --labels (\S+)$/.exec(s);
  if (!allow) return s.startsWith('sudo agentsmith agent provision deny ') ? safeProvisionCommand(s) : '';
  if (allow[2] === SIZE) return provisionSizeTemplate(allow[1]) === s ? s : '';
  return allow[2].split(',').every(suggestedSize) ? safeProvisionCommand(s) : '';
}

// poolLabels: the labels GitHub gives every runner on a host of this OS and
// arch, the machine's pool: "self-hosted, linux, x64".
export function poolLabels(host) {
  const os = { linux: 'linux', darwin: 'macos', windows: 'windows' }[String(host && host.os || '').toLowerCase()];
  const arch = { amd64: 'x64', arm64: 'arm64', arm: 'arm' }[String(host && host.arch || '').toLowerCase()];
  return os ? ['self-hosted', os, ...(arch ? [arch] : [])] : [];
}
const box = (cmd, opts) => (checked(cmd) ? kit.commandBox({ ...opts, text: cmd }) : h('p', { class: 'small msg warn' }, INVALID_ENTRY));

// The Machines row shows the full watch-only state and summarizes enabled entries.
export function ordersShort(o) {
  if (o?.admission_closed) return admissionWords(o.admission_closed, 'short');
  if (!o) return '';
  if (o.state !== 'on') return ordersWords(o);
  const n = (o.allow || []).length;
  return `Accepts new runners from the dashboard · ${n === 1 ? o.allow[0].entry : `${n} entries`}`;
}

// ordersSentence is the machine page's first line, a full sentence.
export function ordersSentence(o) {
  if (o?.admission_closed) return admissionWords(o.admission_closed);
  if (!o) return '';
  switch (o.state) {
    case 'on':
      return `This machine takes runner orders from the dashboard for ${(o.allow || []).map(e => `${e.entry} (roles ${(e.roles || []).join(', ')})`).join(' and ')}. A person at the machine allowed it; the dashboard can't change that list.`;
    case 'root':
      return "Watch only: this machine's agent runs as root, so it doesn't accept new runners from the dashboard.";
    case 'too_old':
      return ordersWords(o) + '.';
    case 'unsupported':
      return `${WINDOWS_WATCH_ONLY}. It shows the runners already on this machine.`;
    default:
      return "Watch only: this machine doesn't accept new runners from the dashboard yet. A person at the machine has to allow it first.";
  }
}

// ordersWords is the full state, in words that need no tip: "Watch only:
// this machine doesn't accept new runners from the dashboard", "Accepts new
// runners from the dashboard for acme/web: roles size-s, size-m".
export function ordersWords(o) {
  if (o?.admission_closed) return admissionWords(o.admission_closed);
  if (!o) return '';
  switch (o.state) {
    case 'on':
      return `Accepts new runners from the dashboard for ${(o.allow || []).map(e => `${e.entry}: roles ${(e.roles || []).join(', ')}`).join('; ')}`;
    case 'root':
      return "Watch only: the agent runs as root, so it doesn't accept new runners from the dashboard";
    case 'too_old':
      return 'Watch only: upgrade the agent before it can accept new runners from the dashboard';
    case 'unsupported':
      return WINDOWS_WATCH_ONLY;
    default:
      return "Watch only: this machine doesn't accept new runners from the dashboard";
  }
}

// ordersHelp is the detail: what the command allows, the command with
// Copy, and the ones that undo it. Nothing for a root or too-old agent, or
// for a Windows machine (unsupported): no command exists there, so none is
// shown whatever else the object carries.
// lead: false where a sentence above already says what the command is for
// (the machine page), so it isn't said twice. pool: the machine's pool
// labels (poolLabels), named beside the <size> placeholder.
export function ordersHelp(o, { id, lead = true, pool = [] } = {}) {
  if (!o || o.admission_closed || o.state === 'closed' || o.state === 'root' || o.state === 'too_old' || o.state === 'unsupported') return [];
  if (o.invalid) return [h('p', { class: 'small msg warn' }, `This ${INVALID_ENTRY}, so no command is shown. Check the allowlist on the machine: agentsmith agent provision list.`)];
  if (o.roles_full) return [h('p', { class: 'small msg warn' }, `This machine already has the maximum of 8 roles for ${o.repo}, so it can't also take ${o.role}: remove one on the machine first.`)];
  if (o.state === 'on' && (!o.repo || !o.allow_command)) {
    return [h('p', { class: 'small orders-help' }, 'To add a size label, update the allowlist on this machine and keep its existing roles. Use agentsmith agent provision list to see them.')];
  }
  const out = [
    h('p', { class: 'small' }, o.state === 'on'
      ? 'To allow another repo or role, run this on the machine as root. --labels lists every role the repo accepts:'
      : lead ? 'The dashboard can add runners to this machine only after a person at the machine allows it. On the machine, as root:' : 'On the machine, as root:'),
    box(o.allow_command, { label: 'Copy the allow command', id: id ? `${id}-allow` : undefined }),
  ];
  if (!o.repo) out.push(h('p', { class: 'small muted' }, 'Replace OWNER/REPO with the repo, never just the owner: an owner trusts every repo admin in it.'));
  if (String(o.allow_command || '').endsWith(` --labels ${SIZE}`)) {
    out.push(h('p', { class: 'small muted' }, `Replace ${SIZE} with the runners' size, such as size-s.${pool.length ? ` They also carry this machine's pool labels: ${pool.join(', ')}.` : ''}`));
  }
  if ((o.deny_commands || []).length) {
    out.push(h('p', { class: 'small' }, 'To undo it:'));
    o.deny_commands.forEach((c, i) => out.push(box(c, { label: 'Copy the deny command', id: id ? `${id}-deny-${i}` : undefined })));
  } else {
    // Its own code box, so no trailing period is ever copied.
    out.push(h('p', { class: 'small muted' }, 'To undo it later:'),
      box(o.repo ? provisionDeny(o.repo) : PLACEHOLDER_DENY, { label: 'Copy the deny command', id: id ? `${id}-undo` : undefined }));
  }
  return [h('div', { class: 'orders-help' }, out)];
}

// Reasons that come with words only. The server never suggests a Windows
// machine; if one arrives all the same, it gets no command and no link.
const NO_COMMAND = new Set(['roles_full', 'windows_unsupported', ...Object.keys(ADMISSION_WORDS)]);
const CONSENT_REASON = {
  provision_off: 'takes no runner orders yet',
  repo_not_allowed: "doesn't take runner orders for this repo yet",
};

// consentWords: one machine that could host a waiting group's runners.
export function consentWords(c, repo) {
  if (Object.hasOwn(ADMISSION_WORDS, c.reason)) return `${c.machine}: ${admissionWords(c.reason)}.`;
  if (c.reason === 'windows_unsupported') return `${c.machine} can't host ${c.role} runners for ${repo}: runners on Windows aren't available yet.`;
  if (c.reason === 'roles_full') return `${c.machine} is idle and could host ${c.role} runners for ${repo}, but it already has the maximum of 8 roles for this repo: remove one on ${c.machine} first.`;
  const why = CONSENT_REASON[c.reason] || `doesn't take the role ${c.role} for this repo yet`;
  return `${c.machine} is idle and could host ${c.role} runners for ${repo}, but it ${why}. On ${c.machine}, as root:`;
}

// addRunnersLink: after consent the runners still need adding (slot 2 on
// #205): a link to the existing flow, never an automatic add.
// role prefills the dialog's role label (the suggestion's, e.g. size-m).
export function addRunnersLink(repo, role) {
  const r = String(repo || '').toLowerCase();
  if (!validRepo(r)) return null;
  const [owner, name] = r.split('/');
  const q = suggestedSize(role) ? `&role=${encodeURIComponent(role)}` : '';
  return h('div', { class: 'small consent-then' }, 'Then add the runners: ',
    h('a', { href: `#/repos/${encodeURIComponent(owner)}/${encodeURIComponent(name)}?fleet=1${q}` }, `Repos → ${r} → Run this repo on my fleet`));
}

// consentLines: at most max machines, each its words and the command, then
// one link to add the runners once a machine allows it.
export function consentLines(g, max = 2) {
  const shown = (g.consent || []).filter(c => suggestedSize(c.role)).slice(0, max);
  const lines = shown.map((c, i) =>
    h('div', { class: 'consent-line' }, h('span', { class: 'small' }, consentWords(c, g.repo)),
      NO_COMMAND.has(c.reason) ? null : box(c.command, { label: `Copy the allow command for ${c.machine}`, id: `consent-${c.machine_id}-${i}` })));
  const fix = shown.find(c => !NO_COMMAND.has(c.reason));
  if (fix) {
    const link = addRunnersLink(g.repo, fix.role);
    if (link) lines.push(link);
  }
  return lines;
}

// A pipe refusal already names the cause; the warning carries only the fix.
export function degradedWords(o) {
  if (!(o?.degraded || []).length) return '';
  const pipe = ['admin_pipe_taken', 'runners_pipe_taken'].includes(o.admission_closed);
  return (pipe ? 'Degraded: ' : 'Degraded: a control pipe is taken by another process; ') + "stop the runner host's jobs, or reboot";
}
