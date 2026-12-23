// Waiting jobs beside idle runners (SPEC.md §7 "Waiting jobs"): the words
// for Overview.waiting and Machine.idle_cant_take. The server classifies
// (the Routing matcher, internal/routing); this only words it.
//
// Under a runner filter (WaitingNow.scoped, SPEC.md §7.4) the runners are the
// selected ones only. Words that would then read as about the whole fleet say
// "selected": sel is true in the functions that take one group.

import { fmtDur } from './dom.js';
import { clockOrStamp } from './clock.js';

const plural = (n, one, many) => `${n} ${n === 1 ? one : many}`;

// "3 don't have the jobs' labels, 1 is kept for releases": each reason with
// its count, in the order the server classifies them.
export function cantTakeReasons(w) {
  const theirs = w.jobs === 1 ? "the job's labels" : "the jobs' labels";
  return [
    w.idle_cant_take_labels > 0 ? plural(w.idle_cant_take_labels, `doesn't have ${theirs}`, `don't have ${theirs}`) : null,
    w.idle_cant_take_reserved > 0 ? plural(w.idle_cant_take_reserved, 'is kept for releases', 'are kept for releases') : null,
    w.idle_cant_take_scope > 0 ? plural(w.idle_cant_take_scope, 'is registered to another repo', 'are registered to another repo') : null,
  ].filter(Boolean).join(', ');
}

// "4 idle runners can't take them: 3 don't have the jobs' labels, 1 is kept
// for releases", or null when every idle runner could (or none is idle, or
// nothing self-hosted waits).
export function cantTakeWords(w) {
  if (!w || !w.jobs || !(w.idle_cant_take > 0)) return null;
  return `${plural(w.idle_cant_take, 'idle runner', 'idle runners')} can't take ${w.jobs === 1 ? 'it' : 'them'}: ${cantTakeReasons(w)}`;
}

// "1 reserved (acme-release)": the count with the labels that make it so.
export function reservedWords(n, labels) {
  if (!(n > 0)) return null;
  const l = (labels || []).filter(Boolean);
  return l.length ? `${n} reserved (${l.join(', ')})` : `${n} reserved`;
}

// The rule, for tips beside a reserved count.
export const RESERVED_RULE = 'Reserved: runners with a label that has the word "release" (such as acme-release). GitHub still gives them any job whose labels they all carry; here they are shown apart from spare capacity.';

// Which runners can take a job (routing.Access), for every tip that says it.
export const TAKE_RULE = "A runner can take a job only if it has all of the job's labels and serves its repo: it is registered to the repo, or it is an org runner and GitHub's recent list says its runner group may be used by the repo.";

// ---------------------------------------------------------------------------
// Runners that only might take a job: org runners that match, their group
// access not verified, and runners whose labels are not known (SPEC.md §3.5
// "Unknown labels"). n of them, unknown of n for their labels.
const NOT_VERIFIED = 'group access not verified';
const NOT_KNOWN = 'labels not known';
const mightWhy = (n, unknown) => !unknown ? NOT_VERIFIED : unknown >= n ? NOT_KNOWN : `${NOT_VERIFIED} or ${NOT_KNOWN}`;
const mightWho = (n, unknown, pre = '') => unknown ? plural(n, `${pre}runner`, `${pre}runners`) : plural(n, `${pre}org runner`, `${pre}org runners`);

// What a runner with unknown labels still counts for, for tips.
export const LABELS_RULE = 'Labels not known: GitHub did not give AgentSmith the runner\'s labels. It then counts as able only for a job whose labels are all on jobs it ran in the last 30 days, and as possible for any other.';

// Why GitHub's labels are missing for the runners at one scope (LabelsUnknown,
// or a runner's own code), and what would make them known. None starts with a
// name: a page may capitalise the first letter.
export function unknownReason(u) {
  const at = u.scope || '';
  switch (u.reason) {
    case 'list_refused': return `GitHub refuses AgentSmith the runner list of ${at}: its credential needs admin access to the repo (for a GitHub App, Administration: read)`;
    case 'list_not_read': return `the runner list of ${at} has not been read yet: AgentSmith reads it at its next sync with GitHub`;
    case 'list_too_old': return `the runner list of ${at} was last read at ${clockOrStamp(u.read_at)}, over 7 days ago: too old to use`;
    case 'repo_not_watched': return `the repo ${at} is not watched, so its runner list is not read: watch it in Settings`;
    case 'not_listed': return `GitHub's runner list of ${at} does not have them: if they have an observe entry on the machine, check its repo, name and ID; if they are org runners, give the credential read access to the organization's self-hosted runners`;
    case 'groups_not_read': return `the runner groups of ${at} could not be read: the credential needs read access to the organization's self-hosted runners`;
    case 'not_in_groups': return `the runner groups AgentSmith read in ${at} do not give their labels: check that GitHub still lists them in one of those groups and, if they have an observe entry on the machine, its name and ID`;
    default: return 'the agent cannot read where they are registered: give their repo or org, name and ID in an observe entry on the machine';
  }
}

// "The labels of 2 runners are not known: …; …", or null.
export function unknownWords(list) {
  if (!list || !list.length) return null;
  const n = list.reduce((a, u) => a + u.runners, 0);
  const why = list.slice(0, 3).map(unknownReason);
  if (list.length > 3) why.push(`and ${list.length - 3} more`);
  return `The labels of ${plural(n, 'runner', 'runners')} are not known: ${why.join('; ')}.`;
}

// ---------------------------------------------------------------------------
// Runners without an agent (SPEC.md §3.5): online runners GitHub lists that
// no agent reports. The server counts them apart from the agents' runners;
// here a row or group is said for both together, with the split beside it.
const NO_AGENT = 'without an agent';

// A label set's row (LabelCapability) and a waiting group with both summed.
const withAll = c => ({ ...c, runners: c.runners + (c.runners_no_agent || 0), busy: c.busy + (c.busy_no_agent || 0),
  waiting_runners: (c.waiting_runners || 0) + (c.waiting_runners_no_agent || 0), idle_can_take: (c.idle_can_take || 0) + (c.idle_can_take_no_agent || 0),
  waiting_unmatched: (c.waiting_unmatched || 0) - (c.waiting_matched_no_agent || 0) });
const allOf = g => ({ ...g, eligible: (g.eligible || 0) + (g.eligible_no_agent || 0), eligible_busy: (g.eligible_busy || 0) + (g.eligible_busy_no_agent || 0) });
// Only a runner without an agent is idle for the group.
const onlyNoAgentIdle = g => (g.eligible_no_agent || 0) > (g.eligible_busy_no_agent || 0) && (g.eligible || 0) === (g.eligible_busy || 0);

// A row's Matching, Busy and Idle numbers and the split under each: "7" over
// "3 without an agent". unread: said under Matching when a runner list is not
// known, or is old and has none of them, so the number is a minimum. While the
// whole row is only last known, that says it already.
export function matchingCells(c) {
  const all = withAll(c), old = c.no_agent_stale ? ', last known' : '';
  const part = n => (n > 0 ? `${n} ${NO_AGENT}${old}` : null);
  const list = c.no_agent_unknown || [];
  return {
    match: all.runners, busy: all.busy, idle: all.runners - all.busy, waiting: all.waiting_runners,
    noAgent: { match: part(c.runners_no_agent), busy: part(c.busy_no_agent), idle: part(c.idle_no_agent) },
    unread: list.length ? `maybe more: runner list ${list.every(u => u.reason === 'list_not_read') ? 'not read yet' : tooOld(list) ? 'too old to use' : 'not readable'}`
      : oldList(c) && !c.stale && !c.runners_no_agent ? `maybe more: runner list last read at ${clockOrStamp(c.no_agent_as_of)}` : null,
  };
}

const tooOld = list => list.every(u => u.reason === 'list_too_old');
// A list behind a count (NoAgentRead) is old, whatever is on it.
const oldList = r => !!(r && r.no_agent_stale && r.no_agent_as_of);
// What an old list means for a count, or null.
export const oldListWords = r => (oldList(r) ? `GitHub's runner list was last read at ${clockOrStamp(r.no_agent_as_of)}: runners ${NO_AGENT} that started since may be missing` : null);

// "Runners without an agent are not known: …; …", or null when every list
// was read.
export function noAgentUnknownWords(list) {
  if (!list || !list.length) return null;
  const why = list.slice(0, 3).map(unknownReason);
  if (list.length > 3) why.push(`and ${list.length - 3} more`);
  return `Runners ${NO_AGENT} may be missing: ${why.join('; ')}`;
}

// What they are, for the notes and tips beside a count.
export const NO_AGENT_RULE = 'Without an agent: online runners that GitHub lists and no AgentSmith agent reports. Whether they are busy is as GitHub said when their list was last read, every few minutes, and their load is not known.';

// One group: "6 waiting · 2 eligible runners, both busy".
export function groupWords(group) {
  const g = allOf(group), bare = g.eligible_no_agent > 0 ? ` (${g.eligible_no_agent} ${NO_AGENT})` : '';
  const head = `${g.jobs} waiting`;
  if (g.hosted) return `${head} · GitHub-hosted labels: no fleet runner takes them`;
  if (!g.labels || !g.labels.length) return `${head} · no labels, so what they ask for is not known (maybe a runner group)`;
  let el;
  if (!g.eligible) el = 'no eligible runner online';
  else if (g.eligible_busy === g.eligible) el = g.eligible === 1 ? '1 eligible runner, busy' : g.eligible === 2 ? '2 eligible runners, both busy' : `${g.eligible} eligible runners, all busy`;
  else el = `${plural(g.eligible, 'eligible runner', 'eligible runners')}, ${g.eligible - g.eligible_busy} idle`;
  el += bare;
  const unknown = g.possible_labels_unknown || 0;
  const org = g.possible ? ` · ${mightWho(g.possible, unknown)} may match${unknown ? ` (${mightWhy(g.possible, unknown)})` : ''}` : '';
  return `${head} · ${el}${org}`;
}

// The Routing tab of the one repo the self-hosted waiting jobs are in, or
// null when they span repos (the queue link covers that).
export function routingHref(w) {
  const repos = [...new Set((w && w.groups || []).filter(g => !g.hosted && g.labels && g.labels.length).map(g => g.repo))];
  if (repos.length !== 1) return null;
  const [o, r] = repos[0].split('/');
  if (!o || !r) return null;
  return `#/repos/${encodeURIComponent(o)}/${encodeURIComponent(r)}?tab=routing`;
}

// Busy runners tile: "0 of 3 idle can take the 6 waiting", only while
// self-hosted jobs wait beside idle runners.
// Under a project filter (repos) the card is fleet-wide but the waiting
// count is not, so the count names its scope: "can take acme/web's 6
// waiting", or "the selected repos' 6 waiting" for more than one. Only jobs
// that name self-hosted labels are counted: the rest are not matched.
export function freeWords(w, repos) {
  if (!w || !w.jobs || !(w.idle_runners > 0)) return null;
  if (!(w.idle_cant_take > 0) && !(w.idle_can_take > 0)) return null;
  const whose = !repos || !repos.length ? 'the' : repos.length === 1 ? `${repos[0]}'s` : "the selected repos'";
  return `${w.idle_can_take} of ${w.idle_runners} idle can take ${whose} ${jobsOf(fleetGroups(w))} waiting`;
}

// ---------------------------------------------------------------------------
// Why each group waits (#187), in plain words from the server's fixed codes
// (WaitingGroup.ask, cause, matching, idle). The server classifies with the
// Routing matcher; this only words it.

// Waits above these are a warning and critical: the same as MCP
// what_needs_attention's queue item.
export const WAIT_WARN_S = 10 * 60;
export const WAIT_CRIT_S = 30 * 60;

// The attention-row kind for a wait of s seconds.
export function waitKind(s) {
  if (s > WAIT_CRIT_S) return 'fail';
  if (s > WAIT_WARN_S) return 'warn';
  return 'queued';
}

// "macOS · mac-ci", "Linux ARM64", or the raw labels when none parse.
export function askWords(g) {
  const a = g && g.ask;
  if (!a) return (g && g.labels || []).filter(l => l.toLowerCase() !== 'self-hosted').join(', ');
  const plat = [a.os, a.arch].filter(Boolean).join(' ');
  return [plat, ...(a.labels || [])].filter(Boolean).join(' · ');
}

// "94% disk-full and swapping", from one matching machine's pressure codes.
export function pressureWords(m) {
  const p = (m && m.pressure) || [];
  const parts = [];
  if (p.includes('disk_full')) parts.push(`${m.disk_pct != null ? Math.round(m.disk_pct) : 90}% disk-full${m.disk_mount ? ` on ${m.disk_mount}` : ''}`);
  if (p.includes('memory_swap')) parts.push('swapping');
  if (p.includes('load_high')) parts.push(m.load_pct != null ? `at ${Math.round(m.load_pct)}% load` : 'overloaded');
  if (!parts.length) return '';
  return parts.length === 1 ? parts[0] : `${parts.slice(0, -1).join(', ')} and ${parts[parts.length - 1]}`;
}

const names = ms => {
  const n = ms.map(m => m.machine);
  return n.length <= 2 ? n.join(' and ') : `${n.slice(0, 2).join(', ')} and ${n.length - 2} more`;
};

// How many of a group's matching runners have no agent (the entry of
// matching without a machine).
const bareOf = ms => ms.filter(m => m.no_agent).reduce((a, m) => a + m.runners, 0);

// "on mac-1", "on mac-1; 3 of them have no agent", "without an agent".
function whereWords(ms) {
  const bare = bareOf(ms), on = ms.filter(m => !m.no_agent);
  if (!on.length) return NO_AGENT;
  return `on ${names(on)}${bare ? `; ${bare} of them ${bare === 1 ? 'has' : 'have'} no agent` : ''}`;
}

// "busy", "both busy", "1 idle", "all idle": n runners, busy of them busy.
const stateWords = (n, busy) => busy === n ? (n === 1 ? 'busy' : n === 2 ? 'both busy' : 'all busy')
  : busy ? `${n - busy} idle` : (n === 1 ? 'idle' : 'all idle');

// "2 match, both busy, on mac-1", "1 matches, idle, on mac-1", or when none
// is certain: "1 org runner may match, busy, on build-1", "1 runner may match
// (labels not known), busy, on build-1".
export function matchWords(g, sel = false) {
  const ms = (g && g.matching) || [];
  const n = ms.reduce((a, m) => a + m.runners, 0), busy = ms.reduce((a, m) => a + m.busy, 0);
  if (!n) {
    const ps = (g && g.possible_matching) || [];
    const pn = ps.reduce((a, m) => a + m.runners, 0), pb = ps.reduce((a, m) => a + m.busy, 0);
    const pu = ps.reduce((a, m) => a + (m.labels_unknown || 0), 0);
    if (pn) return `${mightWho(pn, pu, sel ? 'selected ' : '')} may match${pu ? ` (${mightWhy(pn, pu)})` : ''}, ${stateWords(pn, pb)}, on ${names(ps)}`;
    if (g && g.possible) return `none match for sure: ${mightWho(g.possible, g.possible_labels_unknown, sel ? 'selected ' : '')} might`;
    return `no ${sel ? 'selected ' : ''}online runner matches`;
  }
  const match = sel ? plural(n, 'selected runner matches', 'selected runners match') : n === 1 ? '1 matches' : `${n} match`;
  return `${match}, ${stateWords(n, busy)}, ${whereWords(ms)}`;
}

// "2 org runners might, 1 busy and 1 idle (group access not verified)", "1
// runner might, but it is busy (labels not known)": n runners that only might
// take the jobs, busy of them busy, unknown of them for their labels.
function mightWords(n, busy, unknown) {
  const state = n === 1 ? (busy ? ', but it is busy' : ', and it is idle')
    : busy === n ? (n === 2 ? ', both busy' : ', all busy')
      : busy ? `, ${busy} busy and ${n - busy} idle` : (n === 2 ? ', both idle' : ', all idle');
  return `${mightWho(n, unknown)} might${state} (${mightWhy(n, unknown)})`;
}

// The one-line cause: "the machine that can take them, mac-1, is 94%
// disk-full and swapping", or null when the match line says it all.
export function causeWords(g, sel = false) {
  if (!g) return null;
  if (g.cause === 'saturated') {
    const hot = (g.matching || []).filter(m => (m.pressure || []).length);
    const one = hot.length === 1 && (g.matching || []).length === 1;
    return one
      ? `the machine ${sel ? 'with the selected runners ' : ''}that can take them is ${pressureWords(hot[0])}`
      : hot.map(m => `${m.machine} is ${pressureWords(m)}`).join('; ');
  }
  if (g.cause === 'idle_match') return onlyNoAgentIdle(g) ? 'idle as of the last read' : 'GitHub should start one soon';
  if (g.cause === 'hosted') return 'GitHub-hosted labels: no fleet runner takes them';
  if (g.cause === 'labels_unknown') return 'they name no labels, so what they ask for is not known (maybe a runner group)';
  return null;
}

// One idle entry: "4 idle are Linux ARM64, registered to acme/api", "2 idle
// don't have the mac-ci label (macOS ARM64)", "2 idle are kept for releases
// (acme-release)".
// Every field can be empty with real data: scope is omitted for a runner
// whose repo the agent can't read (an observed runner), os and arch for an
// unknown platform, missing when no label is named. A line never ends on a
// dangling "registered to", "for" or comma (#197 review).
// No scope: the agent couldn't read the registration, or it was only a
// flattened Windows service hint (owner-repo) the server could not resolve.
const scopeWords = it => it.scope ? `registered to ${it.scope}` : 'registration unknown';
// "the mac-ci label", "the a and b labels", or the jobs' labels when none
// is named.
export function missingWords(it) {
  const l = it.missing || [];
  if (!l.length) return "some of the jobs' labels";
  if (l.length === 1) return `the ${l[0]} label`;
  return `the ${l.slice(0, -1).join(', ')} and ${l[l.length - 1]} labels`;
}
export function idleWords(it) {
  const are = it.runners === 1 ? 'is' : 'are';
  const what = `${it.runners} idle`;
  const plat = [it.os, it.arch].filter(Boolean).join(' ');
  switch (it.reason) {
    case 'other_repo': return `${what} ${are} ${plat ? `${plat}, ` : ''}${scopeWords(it)}`;
    case 'wrong_platform': return plat ? `${what} ${are} ${plat}` : `${what} ${are} on another platform`;
    case 'missing_labels': {
      // Registered without GitHub's OS and arch labels: the machine's platform
      // is not one of its labels.
      const bare = [it.os, it.arch].some(w => w && (it.missing || []).some(l => l.toLowerCase() === w.toLowerCase()));
      return `${what} ${it.runners === 1 ? "doesn't" : "don't"} have ${missingWords(it)}${plat ? ` (${bare ? `on a ${plat} machine` : plat})` : ''}`;
    }
    case 'release_only': return `${what} ${are} kept for releases${it.reserved_label ? ` (${it.reserved_label})` : ''}`;
    case 'org_runner': return `${what} ${are} ${it.runners === 1 ? 'an org runner' : 'org runners'} whose group access is not verified`;
    case 'labels_unknown': return `${what} might: ${it.runners === 1 ? 'its' : 'their'} labels are not known${it.reserved_label ? `, but ${it.runners === 1 ? 'it is' : 'they are'} kept for releases (${it.reserved_label})` : ''}`;
    default: return `${what} can't take them`;
  }
}

// Idle entries for words: release-only runners merged into one entry with
// all their labels, whatever their OS ("2 idle are kept for releases (a,
// b)"). With words (an entry's text), entries that would read the same
// apart from their count are merged too: the server groups by facts a
// line may not show (scope for missing labels), and a reason is never
// listed twice with the same words.
export function mergedIdle(list, words) {
  const out = [];
  let rel = null;
  for (const it of list || []) {
    if (it.reason !== 'release_only') { out.push({ ...it }); continue; }
    if (!rel) out.push(rel = { ...it, os: '', arch: '', labels: [] });
    else rel.runners += it.runners;
    if (it.reserved_label && !rel.labels.includes(it.reserved_label)) rel.labels.push(it.reserved_label);
    rel.reserved_label = rel.labels.join(', ');
  }
  if (!words) return out.sort((a, b) => b.runners - a.runners);
  const byText = new Map();
  for (const it of out) {
    const k = words({ ...it, runners: 2 });
    const hit = byText.get(k);
    if (hit) hit.runners += it.runners; else byText.set(k, it);
  }
  return [...byText.values()].sort((a, b) => b.runners - a.runners);
}

// A matching runner that is release-only is still a match (GitHub gives it
// these jobs), so it is flagged, never left to read as all-is-well:
// "can run on a release-only runner (mac-release)". Null when none.
export function reservedMatchWords(g) {
  const ms = (g && g.matching) || [];
  const n = ms.reduce((a, m) => a + (m.reserved || 0), 0);
  const labels = [...new Set(ms.flatMap(m => m.reserved_labels || []))];
  const p = (g && g.reserved_possible) || [];
  const pn = p.reduce((a, r) => a + r.runners, 0);
  const pl = [...new Set(p.flatMap(r => r.labels || []))];
  const kind = p.some(r => r.labels_unknown) ? 'release-only' : 'release-only org';
  const parts = [];
  if (n) parts.push(`can run on ${n === 1 ? 'a release-only runner' : `${n} release-only runners`}${labels.length ? ` (${labels.join(', ')})` : ''}`);
  if (pn) parts.push(`may run on ${pn === 1 ? `a ${kind} runner` : `${pn} ${kind} runners`}${pl.length ? ` (${pl.join(', ')})` : ''}`);
  if (!parts.length) return null;
  const s = parts.join('; ');
  return s[0].toUpperCase() + s.slice(1);
}

// Which queue attention rows to show (now in ms): one per self-hosted group
// (at most max, oldest first) that has waited over alertS, and one counting
// row for GitHub-hosted or unlabelled jobs from their own count and oldest
// wait, so an old hosted job neither hides nor raises a self-hosted row.
export function queueRowsPlan(w, now, alertS, max) {
  const waitOf = g => Math.max(0, (now - Date.parse(g.oldest_created_at)) / 1000);
  const fleet = fleetGroups(w);
  const rows = fleet.slice(0, max).map(g => ({ g, waitS: waitOf(g) })).filter(r => r.waitS > alertS);
  const others = ((w && w.groups) || []).filter(g => !fleet.includes(g));
  const jobs = others.reduce((a, g) => a + g.jobs, 0);
  const oldestS = others.reduce((a, g) => Math.max(a, waitOf(g)), 0);
  return { fleet, rows, other: jobs && oldestS > alertS ? { jobs, oldestS, groups: others } : null };
}

// The cause in the row's own words, for the tip: "the machine that can
// take them is 94% disk-full and swapping", else the match line.
export function causeText(g, sel = false) {
  const c = causeWords(g, sel);
  return c ? c[0].toUpperCase() + c.slice(1) : (() => { const m = matchWords(g, sel); return m[0].toUpperCase() + m.slice(1); })();
}

// " 2 runners outside the selection can.", or '' when none can.
const outsideWords = g => (g.eligible_outside > 0 ? ` ${plural(g.eligible_outside, 'runner', 'runners')} outside the selection can.` : '');

// One plain sentence for why a group waits, with no runner or label names
// (those are in whyLines, behind the row's toggle): "Every runner that can
// take them is busy." With sel it is about the selected runners, and says so
// when none of them is sure to take the jobs but a runner outside is.
export function plainWhy(g, sel = false) {
  if (!g) return null;
  const selected = sel ? 'selected ' : '', which = sel ? ' with the selected runners' : '';
  const them = g.jobs === 1 ? 'it' : 'them';
  if (g.cause === 'saturated') {
    const hot = (g.matching || []).filter(m => (m.pressure || []).length);
    const all = (g.matching || []).length;
    if (hot.length === 1 && all === 1) return `The machine${which} that can take ${them} is ${pressureWords(hot[0])}.`;
    return `${hot.length === all ? 'The machines' : 'Some of the machines'}${which} that can take ${them} are short of disk or memory, or overloaded.`;
  }
  if (g.cause === 'idle_match') return onlyNoAgentIdle(g) ? `A runner ${NO_AGENT} that can take ${them} was idle at the last read.` : `A ${selected}runner that can take ${them} is free: GitHub should start one soon.`;
  const one = g.jobs === 1;
  if (g.cause === 'hosted') return `${one ? 'It asks' : 'They ask'} for GitHub-hosted runners: none of your runners takes ${them}.`;
  if (g.cause === 'labels_unknown') {
    return one ? 'What it asks for is not known from its labels: it names none, and may ask for a runner group.'
      : 'What they ask for is not known from their labels: they name none, and may ask for a runner group.';
  }
  const ms = g.matching || [];
  const n = ms.reduce((a, m) => a + m.runners, 0), busy = ms.reduce((a, m) => a + m.busy, 0);
  if (!n) {
    if (g.possible) return `No ${selected}runner is sure to take ${them}: ${mightWords(g.possible, g.possible_busy || 0, g.possible_labels_unknown)}.${outsideWords(g)}`;
    return sel ? `None of the selected online runners can take ${them}.${outsideWords(g)}` : (g.no_agent_unknown || []).length ? `No online runner is known that can take ${them}: a runner list ${tooOld(g.no_agent_unknown) ? 'is too old to use' : 'could not be read'}.`
      : oldList(g) ? `No online runner is known that can take ${them}: GitHub's runner list is old.` : `No online runner can take ${them}.`;
  }
  const bare = bareOf(ms);
  if (busy === n) return n === 1 ? `The one ${selected}runner that can take ${them} is busy${bare ? ' (it has no agent)' : ''}.` : `Every ${selected}runner that can take ${them} is busy (${n} of ${n}${bare ? `, ${bare} ${NO_AGENT}` : ''}).`;
  return `${plural(n - busy, `${selected}runner`, `${selected}runners`)} that can take ${them} ${n - busy === 1 ? 'is' : 'are'} free: GitHub should start one soon.`;
}

// The detail lines of one group: the match (with the cause) and the idle.
export function whyLines(g, sel = false) {
  const cause = causeWords(g, sel), match = matchWords(g, sel);
  const lines = [cause && g.cause === 'saturated' ? `${match}. ${cause[0].toUpperCase()}${cause.slice(1)}` : [match, cause].filter(Boolean).join('; ')];
  const reserved = reservedMatchWords(g);
  if (reserved) lines.push(reserved);
  const idle = mergedIdle(g.idle, idleWords).map(idleWords);
  const unread = noAgentUnknownWords(g.no_agent_unknown);
  if (unread) lines.push(unread);
  if (oldList(g) && g.eligible_no_agent > 0) lines.push(`The runners ${NO_AGENT} are last known, as GitHub listed them at ${clockOrStamp(g.no_agent_as_of)}`);
  else if (oldList(g) && !g.stale) lines.push(oldListWords(g));
  if (idle.length) lines.push(`${sel ? 'Of the selected runners: ' : ''}${idle.join(' · ')}`);
  return lines;
}

// The self-hosted groups with labels, oldest first (the server's order).
export function fleetGroups(w) {
  return ((w && w.groups) || []).filter(g => !g.hosted && g.labels && g.labels.length);
}

// One key per label set: case, order and duplicates ignored.
const labelKey = labels => [...new Set((labels || []).map(l => l.toLowerCase()))].sort().join('\0');

const jobsOf = gs => gs.reduce((a, g) => a + g.jobs, 0);

// The waiting jobs that name no labels: they may ask for a runner group,
// and GitHub's job record does not say which (#495). Nothing says whether a runner can take
// them, so no sentence calls an idle runner able or unable to.
export function unlabelledGroups(w) {
  return ((w && w.groups) || []).filter(g => !g.hosted && !(g.labels && g.labels.length));
}

const waitS = (g, now) => Math.max(0, (now - Date.parse(g.oldest_created_at)) / 1000);
// A sentence's tone for a wait: none up to the warning mark.
const waitTone = s => (waitKind(s) === 'queued' ? null : waitKind(s));
// A long wait is said in words, never by the edge's colour alone.
export const longWait = s => ({ warn: ': a long wait.', fail: ': far too long.' })[waitKind(s)] || '.';
const lower = s => s[0].toLowerCase() + s.slice(1);

// " The oldest of those has waited 50m 00s: far too long.", only past the
// warning mark; "It has …" for a single job.
function waitedWords(gs, now, who = 'The oldest of those') {
  const s = Math.max(...gs.map(g => waitS(g, now)));
  return waitTone(s) ? ` ${jobsOf(gs) === 1 ? 'It' : who} has waited ${fmtDur(s)}${longWait(s)}` : '';
}

// Under a runner filter, the waiting jobs that no selected runner can or might
// take; [] without one.
export const outOfReach = w => (w && w.scoped ? fleetGroups(w).filter(g => !g.eligible && !g.possible) : []);

// " Runners outside the selection can.": whether others can take the n jobs of
// those groups. Singular while no job has more than one such runner (two
// groups may mean the same one, so it is not counted).
export function othersCan(groups) {
  const able = groups.filter(g => g.eligible_outside > 0);
  if (!able.length) return '';
  const who = able.every(g => g.eligible_outside === 1) ? 'A runner' : 'Runners';
  return ` ${who} outside the selection can${able.length === groups.length ? '' : ` take ${jobsOf(able)} of them`}.`;
}

// The Busy runners tile's tone at a time: the longest wait's of the jobs it is
// about (under a runner filter, those a selected runner can or might take).
export function runnersTone(w, at) {
  const apart = outOfReach(w), gs = ((w && w.groups) || []).filter(g => !apart.includes(g));
  return gs.length ? waitTone(Math.max(...gs.map(g => waitS(g, at)))) : null;
}

// The Busy runners tile's sentence (SPEC §7): whether a job waits while a
// runner that can take it idles. "N runners are idle." in the ok tone only
// when no job waits. The tone is the longest wait's, whichever group it is
// in, like the Waiting tile. idle: the tile's idle runners; waiting: whether
// the live list holds waiting jobs, which w may lack (read at another
// moment). Under a runner filter (w.scoped) it is about the selected runners:
// jobs none of them can take are counted apart, and set no tone.
export function runnersSentence(w, { idle, busy = 0, waiting = false, now = Date.now() }) {
  const groups = (w && w.groups) || [];
  const selected = w && w.scoped ? 'selected ' : '';
  const cant = outOfReach(w);
  if (cant.length) {
    const n = jobsOf(cant);
    const none = `one of the selected online runners can take ${n === 1 ? 'it' : 'them'}.${othersCan(cant)}`;
    const rest = groups.filter(g => !cant.includes(g));
    if (!rest.length) return { text: `${plural(n, 'job is', 'jobs are')} waiting. N${none}`, tone: null };
    const said = runnersSentence({ ...w, jobs: jobsOf(rest), groups: rest, apart: cant }, { idle, busy, waiting, now });
    return { ...said, text: `${said.text} ${plural(n, 'other job is', 'other jobs are')} waiting; n${none}` };
  }
  const fleet = fleetGroups(w), bare = unlabelledGroups(w), hosted = groups.filter(g => g.hosted);
  const nBare = jobsOf(bare), nHosted = jobsOf(hosted);
  const tone = groups.length ? waitTone(Math.max(...groups.map(g => waitS(g, now)))) : null;
  if (fleet.length) {
    // The other jobs, so a tone they set is explained: those without labels
    // always, GitHub-hosted ones once they have waited long.
    const hostedWait = nHosted ? waitedWords(hosted, now) : '';
    return { tone, text: [fleetSentence(w, fleet, busy, now),
      nBare ? ` ${plural(nBare, 'other job names no labels, so what it asks for is not known.', 'other jobs name no labels, so what they ask for is not known.')}${waitedWords(bare, now)}` : '',
      hostedWait ? ` ${plural(nHosted, 'other job asks', 'other jobs ask')} for GitHub-hosted runners.${hostedWait}` : ''].join('') };
  }
  // No fleet runner's state explains these waits, so a long one is said and
  // toned whether or not a runner is idle (#498).
  if (nBare) {
    const text = nHosted
      ? `Jobs are waiting. ${plural(nBare, 'names no labels, so what it asks for is not known: it may ask for a runner group.', 'name no labels, so what they ask for is not known: they may ask for a runner group.')}${waitedWords(bare, now)} ${plural(nHosted, 'asks', 'ask')} for GitHub-hosted runners.${waitedWords(hosted, now)}`
      : `${plural(nBare, 'job is', 'jobs are')} waiting. ${plainWhy({ jobs: nBare, cause: 'labels_unknown' })}${waitedWords(bare, now, 'The oldest')}`;
    return { text, tone };
  }
  if (nHosted) return { text: `${idle ? '' : `Every ${selected}runner is busy. `}${nHosted === 1 ? 'A job is' : 'Jobs are'} waiting. ${plainWhy({ jobs: nHosted, cause: 'hosted' })}${waitedWords(hosted, now, 'The oldest')}`, tone };
  if (!idle) return `Every ${selected}runner is busy.`;
  if (waiting) {
    const can = `whether ${idle === 1 ? `the idle ${selected}runner` : `one of the ${idle} idle ${selected}runners`} can take them.`;
    return { text: `Jobs are waiting. ${w ? 'They are not matched to runners yet: the next refresh says' : 'The server did not say'} ${can}`, tone: null };
  }
  return { text: `${idle} ${selected}${idle === 1 ? 'runner is' : 'runners are'} idle.`, tone: 'ok' };
}

// runnersSentence for the waiting jobs that name self-hosted labels (fleet,
// oldest first). w.apart: the groups it counts apart, which may be older.
function fleetSentence(w, fleet, busy, now) {
  const oldest = fleet[0], total = jobsOf(fleet), all = jobsOf(w.groups);
  const sel = !!w.scoped, selected = sel ? 'selected ' : '';
  const older = (g, gs = [...w.groups, ...(w.apart || [])]) => gs.some(x => waitS(x, now) > waitS(g, now));
  const waiting = all === 1 ? 'A job is waiting.' : 'Jobs are waiting.';
  // Why the oldest job waits, when it is one of several: "The oldest has
  // waited 40m 00s: far too long. No online runner can take it."
  const oldestWords = () => {
    const who = older(oldest, w.apart || []) ? 'The oldest of those' : older(oldest) ? 'The oldest with self-hosted labels' : 'The oldest';
    const s = waitS(oldest, now), why = plainWhy({ ...oldest, jobs: 1 }, sel);
    return waitTone(s) ? `${who} has waited ${fmtDur(s)}${longWait(s)} ${why}` : `${who}: ${lower(why)}`;
  };
  // An idle runner can take some of them: the problem case once one of those
  // has waited past the warning mark. An older blocked job is said too.
  // GitHub's word on one without an agent is minutes old: idle then is said, as
  // in its row, and never flagged beside a job that waits.
  const free = fleet.filter(g => g.cause === 'idle_match'), sure = free.filter(g => !onlyNoAgentIdle(g));
  const startable = sure.length ? sure : free;
  if (startable.length) {
    const n = jobsOf(startable), s = waitS(startable[0], now);
    const which = n < all ? `${n} of them` : all === 1 ? 'it' : 'them';
    const its = all === 1 ? 'it' : n === 1 ? 'that one' : older(startable[0]) ? 'the oldest of those' : 'the oldest';
    const tail = startable.includes(oldest) ? '' : ` ${oldestWords()}`;
    if (!sure.length) {
      return `${waiting} A runner ${NO_AGENT} that can take ${which} was idle at the last read.${waitTone(s) ? ` ${its[0].toUpperCase()}${its.slice(1)} has waited ${fmtDur(s)}${longWait(s)}` : ''}${tail}`;
    }
    const say = waitTone(s) ? `is idle, yet ${its} has waited ${fmtDur(s)}${longWait(s)}` : 'is free: GitHub should start one soon.';
    return `${waiting} A ${selected}runner that can take ${which} ${say}${tail}`;
  }
  const idle = w.idle_runners;
  if (!(idle > 0) || w.idle_can_take > 0) return `${waiting} ${oldest.jobs === all ? plainWhy(oldest, sel) : oldestWords()}`;
  // Runners idle, and none is known to be able to take these jobs.
  const them = total === 1 ? 'it' : 'them';
  const sets = new Set(fleet.map(g => labelKey(g.labels))).size;
  const need = `${plural(total, 'job waiting needs', 'jobs waiting need')} ${oldest.labels.join(', ')}${sets > 1 ? ` and ${plural(sets - 1, 'more label set', 'more label sets')}` : ''}`;
  if (w.idle_possible > 0) {
    // One group: its runners that might, busy and idle. Several: the
    // idle ones over all of them, then why the oldest waits.
    const one = fleet.length === 1;
    const unknown = w.idle_possible_labels_unknown || 0;
    const might = one ? mightWords(oldest.possible, oldest.possible_busy || 0, oldest.possible_labels_unknown)
      : `${mightWho(w.idle_possible, unknown, 'idle ')} might (${mightWhy(w.idle_possible, unknown)})`;
    const rest = !one ? ` ${oldestWords()}` : allOf(oldest).eligible > 0 ? ` ${plainWhy(oldest, sel)}` : outsideWords(oldest);
    return `${need}; ${idle === 1 ? `the one idle ${selected}runner is not` : `none of the ${idle} idle ${selected}runners is`} sure to take ${them}: ${might}.${rest}`;
  }
  let why = null;
  if (fleet.every(g => g.cause === 'no_match')) why = busy > 0 ? 'No busy runner can either.' : null;
  else why = fleet.length === 1 ? plainWhy(oldest, sel) : oldestWords();
  return `${need}; ${idle === 1 ? `the one idle ${selected}runner can't` : `none of the ${idle} idle ${selected}runners can`} take ${them}.${why ? ` ${why}` : ''}`;
}

// The runners of a row that only might take its jobs, for its Matching, Busy
// and Idle cells: said in words in each, apart from the runners that can take
// them ("not verified", "labels not known", or "not sure" for some of each:
// capabilityNotes explains them once). A cell without any has no entry; null
// when the row has none.
export function possibleCells(c) {
  const n = c.possible || 0, waiting = c.waiting > 0 ? c.waiting_possible || 0 : n;
  const jobs = c.waiting === 1 ? 'the waiting job' : 'the waiting jobs';
  // Each is verified for another repo that asks, so it is counted already.
  if (!n) return waiting ? { match: `${waiting} of them not verified for ${jobs}` } : null;
  const busy = c.possible_busy || 0, unknown = c.possible_labels_unknown || 0;
  const tag = !unknown ? 'not verified' : unknown >= n ? NOT_KNOWN : 'not sure';
  // Those that might take the waiting jobs can include runners verified for
  // another repo that asks: counted in runners, so not part of n. The bracket
  // says "of these n", so it is only for when that can't be: no runner is
  // counted as able, or none might take them.
  const among = waiting < n && (!c.runners || !waiting);
  const more = waiting === n ? '' : among ? ` (${waiting} for ${jobs})` : `; ${waiting} might take ${jobs}`;
  return {
    match: `+${n} ${tag}${more}`,
    ...(busy ? { busy: `+${busy} ${tag}` } : {}), ...(n > busy ? { idle: `+${n - busy} ${tag}` } : {}),
  };
}

// One row of the "what jobs ask for" table (Overview.capability) in words:
// [status shape, words]. While jobs wait the words are about the runners
// that serve those jobs' repos (waiting_*), never about matching runners
// of a repo that only asked for the labels before, and the shape is the
// longest wait's. With only runners that might (group access not verified, or
// labels not known), the words say so and whether one is idle. An idle runner beside a waiting
// job it can take is the flagged case once that job has waited past the
// warning mark. w is Overview.waiting: its groups say, per repo, which of the
// row's jobs such a runner might take, so none is said to maybe take another's.
// Under a runner filter (w.scoped) the row is about the selected runners: its
// shape is the longest wait's among the jobs one of them can or might take.
export function capabilityState(row, w, now = Date.now()) {
  const c = withAll(row);
  const since = t => Math.max(0, (now - Date.parse(t)) / 1000);
  const selected = w && w.scoped ? 'selected ' : '';
  const noneOnline = (c.no_agent_unknown || []).length || oldList(c) ? 'No known runner can take these' : `No ${selected}online runner can take these`;
  if (!c.waiting) {
    const unknown = c.possible_labels_unknown || 0;
    if (!c.runners && c.possible > 0) return ['neutral', unknown ? `No ${selected}runner is sure to match; ${mightWhy(c.possible, unknown)}` : `Only ${selected}org runners match; ${NOT_VERIFIED}`];
    if (!c.runners) return ['offline', noneOnline];
    return c.busy >= c.runners ? ['running', 'All busy'] : ['pass', 'Runner free'];
  }
  const might = c.waiting_possible || 0, mightIdle = might - (c.waiting_possible_busy || 0);
  const unk = c.waiting_labels_unknown || 0, unkBusy = c.waiting_labels_unknown_busy || 0;
  const groups = fleetGroups(w).filter(g => labelKey(g.labels) === labelKey(c.labels)).map(allOf);
  const takeable = groups.filter(g => g.eligible || g.possible);
  const kind = waitKind(!selected ? since(c.oldest_created_at) : Math.max(0, ...takeable.map(g => since(g.oldest_created_at))));
  // The jobs in a repo with no runner that can take them: some runner might
  // take some (unsure), nothing online the others.
  const unsure = jobsOf(groups.filter(g => !g.eligible && g.possible > 0)), none = c.waiting_unmatched - unsure;
  const noRunner = none > 0 ? ` · no ${selected}runner for ${none} of the ${c.waiting}` : '';
  if (!c.waiting_runners) {
    if (unk && mightIdle > 0) return [kind, `${plural(mightIdle, `${selected}runner that might match is`, `${selected}runners that might match are`)} idle; ${mightWhy(mightIdle, unk - unkBusy)}${noRunner}`];
    if (unk) return [kind, `${might === 1 ? `The one ${selected}runner that might match is` : `${might === 2 ? 'Both' : `All ${might}`} ${selected}runners that might match are`} busy; ${mightWhy(might, unk)}${noRunner}`];
    if (mightIdle > 0) return [kind, `${mightIdle === 1 ? `${selected ? 'A selected' : 'An'} org runner that matches is` : `${mightIdle} ${selected}org runners that match are`} idle; ${NOT_VERIFIED}${noRunner}`];
    if (might) return [kind, `${might === 1 ? `The ${selected}org runner that matches is` : `${might === 2 ? 'Both' : `All ${might}`} ${selected}org runners that match are`} busy; ${NOT_VERIFIED}${noRunner}`];
    return [kind, c.runners > 0 ? `No ${selected}runner can take these: matching ones serve other repos` : noneOnline];
  }
  let words;
  if (c.idle_can_take > 0) {
    // GitHub's word on a runner without an agent is minutes old: idle then is
    // said, never flagged as an idle runner beside a waiting job.
    if (!row.idle_can_take) words = `Runner ${NO_AGENT} was idle at the last read`;
    else if (waitTone(since(c.takeable_since))) words = 'Runner idle, job still waiting';
    else words = kind === 'queued' ? 'Runner idle: should start soon' : 'Runner idle for some, older jobs still wait';
  } else words = c.busy >= c.runners ? 'All busy' : 'Busy: the idle ones serve other repos';
  if (unsure > 0) words += ` · no ${selected}runner is sure to take ${unsure} of the ${c.waiting}`;
  words += noRunner;
  // None that can take them is idle, but one that might is: whose
  // jobs it might take.
  const whose = groups.filter(g => g.possible > (g.possible_busy || 0));
  if (!(c.idle_can_take > 0) && mightIdle > 0 && whose.length) {
    // At most two repos by name, those waiting longest: the cell stays short.
    const repos = whose.map(g => g.repo), left = repos.length - 2;
    const jobs = repos.length === 1 ? `${repos[0]}'s ${whose[0].jobs === 1 ? 'job' : 'jobs'}`
      : left > 0 ? `jobs of ${repos[0]}, ${repos[1]} and ${left} more` : `jobs of ${repos[0]} and ${repos[1]}`;
    words += ` · ${mightWho(mightIdle, unk - unkBusy, `idle ${selected}`)} might take ${jobs}`;
  }
  return [kind, words];
}

// The quiet lines under that table: what "not verified" and "labels not
// known" mean, when a row says them (with what would make the labels known),
// and the rows and the jobs it leaves out.
export function capabilityNotes(d) {
  const n = d.capability_unlabelled;
  const rows = (d.capability || []).filter(possibleCells);
  const some = c => c.possible_labels_unknown > 0;
  const all = d.capability || [], unread = new Map(all.flatMap(c => c.no_agent_unknown || []).map(u => [u.scope, u]));
  const old = all.filter(c => oldList(c) && !c.stale).sort((a, b) => Date.parse(a.no_agent_as_of) - Date.parse(b.no_agent_as_of))[0];
  return [
    all.some(c => c.runners_no_agent > 0) ? NO_AGENT_RULE : null,
    unread.size ? `${noAgentUnknownWords([...unread.values()])}.` : null,
    old ? `${oldListWords(old)}.` : null,
    rows.some(c => some(c) && c.possible_labels_unknown < c.possible) ? 'Not sure: some of these are not verified, and the labels of the others are not known.' : null,
    rows.some(c => !some(c) || c.possible_labels_unknown < c.possible) ? 'Not verified: org runners that match, whose runner group access to the repo is not verified.' : null,
    rows.some(some) ? [LABELS_RULE, unknownWords(d.waiting && d.waiting.labels_unknown)].filter(Boolean).join(' ') : null,
    d.capability_more > 0 ? `${plural(d.capability_more, 'more label set', 'more label sets')} not shown.` : null,
    d.capability_unmatched > 0 ? `${plural(d.capability_unmatched, 'label set', 'label sets')} that no selected runner matches and no job waits for ${d.capability_unmatched === 1 ? 'is' : 'are'} not shown.` : null,
    n > 0 ? `${plural(n, 'job', 'jobs')} asked for no label (for example a runner group), so ${n === 1 ? 'it is' : 'they are'} not in this table.` : null,
  ].filter(Boolean);
}

// The Busy runners tile while self-hosted jobs wait: the oldest group's
// match, e.g. "acme/web's 7 waiting need macOS · mac-ci: 2 match, both
// busy, on mac-1".
export function tileWords(w) {
  const gs = fleetGroups(w), g = tileGroup(w);
  if (!g) return null;
  const more = gs.length > 1 ? ` (+${plural(gs.length - 1, 'other group', 'other groups')})` : '';
  // Saturated is not "add runners": the tile says the machine's state too.
  const hot = g.cause === 'saturated' ? (g.matching || []).filter(m => (m.pressure || []).length) : [];
  const sat = hot.length === 1 && !bareOf(g.matching) ? `, which is ${pressureWords(hot[0])}` : hot.length ? `; ${hot.map(m => `${m.machine} is ${pressureWords(m)}`).join(', ')}` : '';
  return `${g.repo}'s ${g.jobs} waiting need ${askWords(g)}: ${matchWords(g, !!w.scoped)}${sat}${more}`;
}

// The group both Details lines are about: the oldest, or under a runner
// filter the oldest that a selected runner can or might take, if any.
function tileGroup(w) {
  const gs = fleetGroups(w);
  return (w && w.scoped && gs.find(g => g.eligible || g.possible)) || gs[0];
}

// The Busy runners tile's idle line: "8 idle runners can't take them: 4
// registered to acme/api · 2 without the mac-ci label · 2 kept for
// releases". An idle runner that only might (group access not verified, or
// labels not known) could take them, so it is never in this line. tileWords counts it only when
// no runner is sure to match; beside able runners that are all busy it names
// those alone, and the tile's sentence (runnersSentence) says that one might.
export function tileIdleWords(w) {
  const g = tileGroup(w);
  const idle = mergedIdle(((g && g.idle) || []).filter(it => it.reason !== 'org_runner' && it.reason !== 'labels_unknown'), shortIdle);
  const n = idle.reduce((a, it) => a + it.runners, 0);
  if (!n) return null;
  const selected = w.scoped ? 'selected ' : '';
  return `${plural(n, `idle ${selected}runner`, `idle ${selected}runners`)} can't take them: ${idle.map(shortIdle).join(' · ')}`;
}

// A Machines row's waiting line (Machine.waiting), short enough for the
// column (two or three lines) yet whole without its tip: "2 match the
// waiting jobs, both busy", "3 idle can't take the waiting jobs: they need
// the size-m label". Pressure stays in the tip: the row's RAM and disk
// cells already flag it.
export function machineWaitingWords(mw) {
  if (!mw) return null;
  // Non-breaking hyphens: "mac-ci" and "acme-release" never split.
  const nb = t => t.replace(/-/g, '\u2011');
  if (mw.match_runners) {
    const n = mw.match_runners, busy = mw.match_busy;
    const state = busy === n ? (n === 1 ? 'busy' : n === 2 ? 'both busy' : 'all busy') : `${n - busy} idle`;
    return nb(`${n} ${n === 1 ? 'matches' : 'match'} the waiting jobs, ${state}`);
  }
  if (mw.possible_runners) {
    const n = mw.possible_runners;
    const unknown = mw.possible_labels_unknown || 0;
    return nb(`${mightWho(n, unknown)} may match the waiting jobs${unknown ? ` (${mightWhy(n, unknown)})` : ''}, ${stateWords(n, mw.possible_busy || 0)}`);
  }
  const idle = mergedIdle(mw.idle, machineWhy);
  if (!idle.length) return null;
  const n = idle.reduce((a, x) => a + x.runners, 0);
  const head = `${n} idle can't take the waiting jobs`;
  return nb(idle.length > 1 ? head : `${head}: ${machineWhy(idle[0])}`);
}

// A Machines row's tip lines for Machine.waiting, in full: its runners that
// match (with the machine's agent-reported pressure), its runners that may
// match, and each idle entry. disk: the machine's fullest (fullestDisk).
// From an old sync (mw.stale) the jobs were waiting then, not now.
export function machineWaitingTip(mw, disk) {
  if (!mw) return [];
  const jobs = mw.stale ? 'jobs that were waiting at the last GitHub sync' : 'jobs waiting now';
  const press = (mw.pressure || []).length ? `; it is ${pressureWords({ pressure: mw.pressure, disk_pct: disk && disk.pct, disk_mount: disk && disk.mount })} (agent-reported)` : '';
  return [
    mw.match_runners ? `${mw.match_runners} of its runners can take ${jobs}, ${mw.match_busy} busy${press}.` : null,
    mw.possible_runners ? `${mightWho(mw.possible_runners, mw.possible_labels_unknown)} may take ${jobs} (${mightWhy(mw.possible_runners, mw.possible_labels_unknown)}), ${mw.possible_busy || 0} busy${mw.match_runners ? '' : press}.` : null,
    ...(mw.idle || []).map(it => `${idleWords(it)}: can't take the ${jobs}.`),
  ].filter(Boolean);
}

// Why one machine's idle runners can't take the waiting jobs, after "N idle
// can't take the waiting jobs: ".
function machineWhy(it) {
  const plat = [it.os, it.arch].filter(Boolean).join(' ');
  switch (it.reason) {
    case 'other_repo': return scopeWords(it);
    case 'wrong_platform': return plat ? `they are ${plat}` : 'another platform';
    case 'missing_labels': return `they need ${missingWords(it)}`;
    case 'release_only': return 'kept for releases';
    case 'labels_unknown': return NOT_KNOWN;
    default: return 'org runners, group access not verified';
  }
}

// One idle entry, short, for the Busy runners tile: "4 registered to
// acme/api", "5 Linux without the mac-ci label", "2 are Linux X64", "2 kept for
// releases", "1 org runner, group access not verified".
export function shortIdle(it) {
  const n = it.runners, plat = [it.os, it.arch].filter(Boolean).join(' ');
  switch (it.reason) {
    case 'other_repo': return it.scope ? `${n} registered to ${it.scope}` : `${n} whose registration is unknown`;
    case 'wrong_platform': return plat ? `${n} ${n === 1 ? 'is' : 'are'} ${plat}` : `${n} on another platform`;
    case 'missing_labels': return `${n}${it.os ? ` ${it.os}` : ''} without ${missingWords(it)}`;
    case 'release_only': return `${n} kept for releases`;
    case 'labels_unknown': return `${plural(n, 'runner', 'runners')}, ${NOT_KNOWN}${it.reserved_label ? ' (kept for releases)' : ''}`;
    default: return `${plural(n, 'org runner', 'org runners')}, group access not verified`;
  }
}
