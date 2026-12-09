// Agent version drift and refusals (SPEC.md §9.1): the marker words, the
// "Upgrade required" status, and the upgrade command or the one line that
// says why no command applies. Shared by Machines, machine detail and
// Overview. Every string here is written with textContent.
import { h, fmtAgo, fmtISO } from './dom.js';
import { pill } from './status.js';
import * as kit from './kit/index.js';

// Marker words, never colour alone. No marker when current.
const DRIFT = {
  behind: ['warn', 'behind server'],
  ahead: ['neutral', 'ahead of server'],
  different: ['neutral', 'different build'],
  unknown: ['neutral', 'unknown build'],
};

const REASON = {
  agent_too_old: 'agent too old',
  agent_too_new: 'agent too new',
};

export const agentOf = m => m.agent || {};
export const rejectionOf = m => agentOf(m).rejected || null;
export const isRefused = m => !!rejectionOf(m);
export const isBehind = m => agentOf(m).drift === 'behind';

export function driftMarker(m) {
  const d = DRIFT[agentOf(m).drift];
  return d ? pill(d[0], d[1]) : null;
}

export function reasonWord(reason) {
  return REASON[reason] || 'outside the protocol window';
}

// The machine's status pill: "Upgrade required" replaces "offline" for a
// refused machine (its status is offline by the one "current" rule).
export function refusedPill(m) {
  const r = rejectionOf(m);
  return pill('fail', 'Upgrade required', r ? reasonWord(r.reason) : null);
}

// Two separate times: the last accepted heartbeat and the last refused
// contact.
export function refusedTimes(m) {
  const r = rejectionOf(m);
  return [
    h('span', { class: 'seen-badge', title: m.last_seen_at ? fmtISO(m.last_seen_at) : null },
      m.last_seen_at ? `last accepted ${fmtAgo(m.last_seen_at)}` : 'never accepted'),
    r ? h('span', { class: 'seen-badge', title: fmtISO(r.last_at) }, `refused ${fmtAgo(r.last_at)}`) : null,
  ];
}

const target = m => `${(m.host && m.host.os) || '?'}/${(m.host && m.host.arch) || '?'}`;
const distReady = rel => rel && rel.dist === 'current' && rel.installer === 'ok';
const isWindows = m => ((m.host && m.host.os) || '').toLowerCase() === 'windows';

// What fixes this machine: { command } when the upgrade line works for it,
// { text } when it cannot, null when nothing is needed or the release is
// unknown. agent_too_new: the installer would refuse the downgrade. A
// Windows machine gets the elevated PowerShell line (SPEC.md §3.6), which
// needs no install.sh.
export function remedyFor(m, rel) {
  const r = rejectionOf(m);
  if (r && r.reason === 'agent_too_new') return { text: downgradeText() };
  if (!r && !isBehind(m)) return null;
  if (!rel) return null;
  return isWindows(m) ? windowsRemedy([m], rel) : unixRemedy([m], rel);
}

// The installer line for macOS and Linux machines.
function unixRemedy(ms, rel) {
  if (!distReady(rel)) return { text: distText(rel) };
  if (!ms.some(m => hasTarget(m, rel))) {
    return { text: ms.length === 1 ? [`No ${target(ms[0])} build in `, code('<data-dir>/dist')] : ['No matching build in ', code('<data-dir>/dist')] };
  }
  if (!rel.upgrade_command) return { text: noCommandText() };
  return { command: rel.upgrade_command };
}

// The elevated PowerShell line for Windows machines.
function windowsRemedy(ms, rel) {
  if (!rel || rel.dist !== 'current') return { text: distText(rel) };
  if (!ms.some(m => hasTarget(m, rel))) {
    return { text: ms.length === 1 ? [`No ${target(ms[0])} build in `, code('<data-dir>/dist')] : ['No matching Windows build in ', code('<data-dir>/dist')] };
  }
  if (!rel.upgrade_command_windows) return { text: noCommandText() };
  return { command: rel.upgrade_command_windows, note: 'On Windows, in PowerShell run as administrator:' };
}

const hasTarget = (m, rel) => (rel.targets || []).includes(target(m));

// A code phrase never breaks inside a token (not at "--" either); the line
// wraps only between its words.
const code = text => h('code', null, text.split(' ').map((w, i) => [i ? ' ' : null, h('span', { class: 'nobr' }, w)]));

function downgradeText() {
  return ['Upgrade this server, or run ', code('agentsmith upgrade --allow-downgrade'), ' on the machine'];
}

// dist current and installer ok, but the server built no command: its
// public_url cannot be used in a shell command.
function noCommandText() {
  return ['No upgrade command: ', code('public_url'), ' can’t be used in a shell command'];
}

// dist not current or installer not ok: what to copy where, in one line.
export function distText(rel) {
  if (rel && rel.dist === 'current' && rel.installer !== 'ok') {
    return ['Copy the release ', code('install.sh'), ' into ', code('<data-dir>/dist')];
  }
  return ['Copy the release into ', code('<data-dir>/dist')];
}

// The banner's remedy. The upgrade line is offered only when at least one
// machine can use it: behind or refused as too old, with its target in the
// release. Machines that are only too new get the downgrade line instead.
// With Windows machines among them, the Windows line comes as well
// ({ parts }), or alone when every such machine runs Windows.
export function fleetRemedy(items, rel) {
  const fixable = items.filter(m => isBehind(m) || (isRefused(m) && rejectionOf(m).reason === 'agent_too_old'));
  if (!fixable.length) {
    return items.some(m => isRefused(m) && rejectionOf(m).reason === 'agent_too_new') ? { text: downgradeText() } : null;
  }
  if (!rel) return null;
  const win = fixable.filter(isWindows);
  const unix = fixable.filter(m => !isWindows(m));
  if (!win.length) return unixRemedy(unix, rel);
  if (!unix.length) return windowsRemedy(win, rel);
  return { parts: [unixRemedy(unix, rel), windowsRemedy(win, rel)] };
}

// The command with a copy button (the kit's, as for the join command).
export function commandBox(command, id) {
  return kit.commandBox({ text: command, label: 'Copy command', id });
}

export function remedyNode(rem, id) {
  if (!rem) return null;
  if (rem.parts) return h('div', { class: 'remedy-parts' }, rem.parts.map((p, i) => remedyNode(p, i ? `${id}-windows` : id)));
  if (rem.command && rem.note) return h('div', null, h('div', { class: 'remedy-line small' }, rem.note), commandBox(rem.command, id));
  if (rem.command) return commandBox(rem.command, id);
  return h('div', { class: 'remedy-line small' }, rem.text);
}
