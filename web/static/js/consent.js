// Runner-order consent, made visible (#192, SPEC.md §3.5, §7). The consent
// is an on-machine root command; these only say where it stands and show
// the exact command (repo form, never the owner form) and how to undo it.
import { h } from './dom.js';
import * as kit from './kit/index.js';
import { INVALID_ENTRY, safeProvisionCommand, provisionDeny, validRepo, roleError } from './labels.js';

// <size>: the label the allow command adds when the machine has none of its
// own to suggest: a size (size-s, size-m), never a vendor or infrastructure
// name. Pasted as it is, the shell refuses it.
const SIZE = '<size>';
const PLACEHOLDER_ALLOW = `sudo agentsmith agent provision allow OWNER/REPO --labels ${SIZE}`;
const PLACEHOLDER_DENY = 'sudo agentsmith agent provision deny OWNER/REPO';
// checked: a server-sent provision command, re-checked (the placeholders
// are constants), else ''.
function checked(cmd) {
  if (cmd === PLACEHOLDER_ALLOW || cmd === PLACEHOLDER_DENY) return cmd;
  const s = String(cmd || '');
  if (s.endsWith(` --labels ${SIZE}`)) {
    const head = s.slice(0, -` --labels ${SIZE}`.length);
    return /^sudo agentsmith agent provision allow \S+$/.test(head) && safeProvisionCommand(head) === head ? s : '';
  }
  return safeProvisionCommand(s);
}

// poolLabels: the labels GitHub gives every runner on a host of this OS and
// arch, the machine's pool: "self-hosted, linux, x64".
export function poolLabels(host) {
  const os = { linux: 'linux', darwin: 'macos', windows: 'windows' }[String(host && host.os || '').toLowerCase()];
  const arch = { amd64: 'x64', arm64: 'arm64', arm: 'arm' }[String(host && host.arch || '').toLowerCase()];
  return os ? ['self-hosted', os, ...(arch ? [arch] : [])] : [];
}
const box = (cmd, opts) => (checked(cmd) ? kit.commandBox({ ...opts, text: cmd }) : h('p', { class: 'small msg warn' }, INVALID_ENTRY));

// ordersShort is the Machines row's line, whole without its tip yet short
// enough for the column at 1280 px: "Watch only: takes no new runners from
// the dashboard", "Accepts new runners from the dashboard · acme/web". The
// tip and the machine page say it in full.
export function ordersShort(o) {
  if (!o) return '';
  if (o.state === 'off') return 'Watch only: takes no new runners from the dashboard';
  if (o.state !== 'on') return ordersWords(o);
  const n = (o.allow || []).length;
  return `Accepts new runners from the dashboard · ${n === 1 ? o.allow[0].entry : `${n} entries`}`;
}

// ordersSentence is the machine page's first line, a full sentence.
export function ordersSentence(o) {
  if (!o) return '';
  switch (o.state) {
    case 'on':
      return `This machine takes runner orders from the dashboard for ${(o.allow || []).map(e => `${e.entry} (roles ${(e.roles || []).join(', ')})`).join(' and ')}. A person at the machine allowed it; the dashboard can't change that list.`;
    case 'root':
      return "Watch only: this machine's agent runs as root, so it doesn't accept new runners from the dashboard.";
    case 'too_old':
      return 'This machine can\'t take runner orders until its agent is upgraded.';
    default:
      return "Watch only: this machine doesn't accept new runners from the dashboard yet. A person at the machine has to allow it first.";
  }
}

// ordersWords is the full state, in words that need no tip: "Watch only:
// this machine doesn't accept new runners from the dashboard", "Accepts new
// runners from the dashboard for acme/web: roles ci, overflow-ci".
export function ordersWords(o) {
  if (!o) return '';
  switch (o.state) {
    case 'on':
      return `Accepts new runners from the dashboard for ${(o.allow || []).map(e => `${e.entry}: roles ${(e.roles || []).join(', ')}`).join('; ')}`;
    case 'root':
      return "Watch only: the agent runs as root, so it doesn't accept new runners from the dashboard";
    case 'too_old':
      return 'Watch only: upgrade the agent before it can accept new runners from the dashboard';
    default:
      return "Watch only: this machine doesn't accept new runners from the dashboard";
  }
}

// ordersHelp is the detail: what the command allows, the command with
// Copy, and the ones that undo it. Nothing for a root or too-old agent.
// lead: false where a sentence above already says what the command is for
// (the machine page), so it isn't said twice. pool: the machine's pool
// labels (poolLabels), named beside the <size> placeholder.
export function ordersHelp(o, { id, lead = true, pool = [] } = {}) {
  if (!o || o.state === 'root' || o.state === 'too_old') return [];
  if (o.invalid) return [h('p', { class: 'small msg warn' }, `This ${INVALID_ENTRY}, so no command is shown. Check the allowlist on the machine: agentsmith agent provision list.`)];
  if (o.roles_full) return [h('p', { class: 'small msg warn' }, `This machine already has the maximum of 8 roles for ${o.repo}, so it can't also take ${o.role}: remove one on the machine first.`)];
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

const CONSENT_REASON = {
  provision_off: 'takes no runner orders yet',
  repo_not_allowed: "doesn't take runner orders for this repo yet",
};

// consentWords: one machine that could host a waiting group's runners.
export function consentWords(c, repo) {
  if (c.reason === 'roles_full') return `${c.machine} is idle and could host ${c.role} runners for ${repo}, but it already has the maximum of 8 roles for this repo: remove one on ${c.machine} first.`;
  const why = CONSENT_REASON[c.reason] || `doesn't take the role ${c.role} for this repo yet`;
  return `${c.machine} is idle and could host ${c.role} runners for ${repo}, but it ${why}. On ${c.machine}, as root:`;
}

// addRunnersLink: after consent the runners still need adding (slot 2 on
// #205): a link to the existing flow, never an automatic add.
// role prefills the dialog's role label (the suggestion's, e.g. mac-ci).
export function addRunnersLink(repo, role) {
  const r = String(repo || '').toLowerCase();
  if (!validRepo(r)) return null;
  const [owner, name] = r.split('/');
  const q = role && !roleError(role) ? `&role=${encodeURIComponent(role)}` : '';
  return h('div', { class: 'small consent-then' }, 'Then add the runners: ',
    h('a', { href: `#/repos/${encodeURIComponent(owner)}/${encodeURIComponent(name)}?fleet=1${q}` }, `Repos → ${r} → Run this repo on my fleet`));
}

// consentLines: at most max machines, each its words and the command, then
// one link to add the runners once a machine allows it.
export function consentLines(g, max = 2) {
  const shown = (g.consent || []).slice(0, max);
  const lines = shown.map((c, i) =>
    h('div', { class: 'consent-line' }, h('span', { class: 'small' }, consentWords(c, g.repo)),
      c.reason === 'roles_full' ? null : box(c.command, { label: `Copy the allow command for ${c.machine}`, id: `consent-${c.machine_id}-${i}` })));
  const fix = shown.find(c => c.reason !== 'roles_full');
  if (fix) {
    const link = addRunnersLink(g.repo, fix.role);
    if (link) lines.push(link);
  }
  return lines;
}
