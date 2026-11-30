// Waiting jobs beside idle runners (SPEC.md §7 "Waiting jobs"): the words
// for Overview.waiting and Machine.idle_cant_take. The server classifies
// (the Routing matcher, internal/routing); this only words it.

const plural = (n, one, many) => `${n} ${n === 1 ? one : many}`;


// "3 lack the jobs' labels, 1 is kept for releases": each reason with its
// count, in the order the server classifies them.
export function cantTakeReasons(w) {
  const theirs = w.jobs === 1 ? "the job's labels" : "the jobs' labels";
  return [
    w.idle_cant_take_labels > 0 ? plural(w.idle_cant_take_labels, `lacks ${theirs}`, `lack ${theirs}`) : null,
    w.idle_cant_take_reserved > 0 ? plural(w.idle_cant_take_reserved, 'is kept for releases', 'are kept for releases') : null,
    w.idle_cant_take_scope > 0 ? plural(w.idle_cant_take_scope, 'is registered to another repo', 'are registered to another repo') : null,
  ].filter(Boolean).join(', ');
}

// "4 idle runners can't take them: 3 lack the jobs' labels, 1 is kept for
// releases", or null when every idle runner could (or none is idle, or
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

// One group: "6 waiting · 2 eligible runners, both busy".
export function groupWords(g) {
  const head = `${g.jobs} waiting`;
  if (g.hosted) return `${head} · GitHub-hosted labels: no fleet runner takes them`;
  if (!g.labels || !g.labels.length) return `${head} · labels not known yet`;
  let el;
  if (!g.eligible) el = 'no eligible runner online';
  else if (g.eligible_busy === g.eligible) el = g.eligible === 1 ? '1 eligible runner, busy' : g.eligible === 2 ? '2 eligible runners, both busy' : `${g.eligible} eligible runners, all busy`;
  else el = `${plural(g.eligible, 'eligible runner', 'eligible runners')}, ${g.eligible - g.eligible_busy} idle`;
  const org = g.possible ? ` · ${plural(g.possible, 'org runner', 'org runners')} may match` : '';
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
// waiting", or "the selected repos' 6 waiting" for more than one.
export function freeWords(w, repos) {
  if (!w || !w.jobs || !(w.idle_runners > 0)) return null;
  if (!(w.idle_cant_take > 0) && !(w.idle_can_take > 0)) return null;
  const whose = !repos || !repos.length ? 'the' : repos.length === 1 ? `${repos[0]}'s` : "the selected repos'";
  return `${w.idle_can_take} of ${w.idle_runners} idle can take ${whose} ${w.jobs} waiting`;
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
  if (p.includes('disk_full')) parts.push(`${m.disk_pct != null ? Math.round(m.disk_pct) : 90}% disk-full`);
  if (p.includes('memory_swap')) parts.push('swapping');
  if (p.includes('load_high')) parts.push(m.load_pct != null ? `at ${Math.round(m.load_pct)}% load` : 'overloaded');
  if (!parts.length) return '';
  return parts.length === 1 ? parts[0] : `${parts.slice(0, -1).join(', ')} and ${parts[parts.length - 1]}`;
}

const names = ms => {
  const n = ms.map(m => m.machine);
  return n.length <= 2 ? n.join(' and ') : `${n.slice(0, 2).join(', ')} and ${n.length - 2} more`;
};

// "2 match, both busy, on mac-1", "1 matches, idle, on mac-1", "none match".
export function matchWords(g) {
  const ms = (g && g.matching) || [];
  const n = ms.reduce((a, m) => a + m.runners, 0), busy = ms.reduce((a, m) => a + m.busy, 0);
  if (!n) return g && g.possible ? `none match for sure: ${plural(g.possible, 'org runner', 'org runners')} might` : 'no online runner matches';
  const verb = n === 1 ? '1 matches' : `${n} match`;
  let state;
  if (busy === n) state = n === 1 ? 'busy' : n === 2 ? 'both busy' : 'all busy';
  else state = busy ? `${n - busy} idle` : (n === 1 ? 'idle' : 'all idle');
  return `${verb}, ${state}, on ${names(ms)}`;
}

// The one-line cause: "the machine that can take them, mac-1, is 94%
// disk-full and swapping", or null when the match line says it all.
export function causeWords(g) {
  if (!g) return null;
  if (g.cause === 'saturated') {
    const hot = (g.matching || []).filter(m => (m.pressure || []).length);
    const one = hot.length === 1 && (g.matching || []).length === 1;
    return one
      ? `the machine that can take them is ${pressureWords(hot[0])}`
      : hot.map(m => `${m.machine} is ${pressureWords(m)}`).join('; ');
  }
  if (g.cause === 'idle_match') return 'GitHub should start one soon';
  if (g.cause === 'hosted') return 'GitHub-hosted labels: no fleet runner takes them';
  if (g.cause === 'labels_unknown') return 'their labels are not known yet';
  return null;
}

// One idle entry: "4 idle are Linux ARM64, registered to acme/api".
export function idleWords(it) {
  const are = it.runners === 1 ? 'is' : 'are';
  const what = `${it.runners} idle`;
  const plat = [it.os, it.arch].filter(Boolean).join(' ');
  switch (it.reason) {
    case 'other_repo': return `${what} ${are} ${plat}, registered to ${it.scope}`;
    case 'missing_labels': return `${what} ${it.runners === 1 ? 'lacks' : 'lack'} ${(it.missing || []).join(', ')}${plat ? ` (${plat})` : ''}`;
    case 'release_only': return `${what} ${are} release-only${it.reserved_label ? ` (${it.reserved_label})` : ''}`;
    case 'org_runner': return `${what} ${are} org runners whose group access is unknown`;
    default: return `${what} can't take them`;
  }
}

// Idle entries for words: release-only runners merged into one entry with
// all their labels, whatever their OS ("2 idle are release-only (a, b)").
export function mergedIdle(list) {
  const out = [];
  let rel = null;
  for (const it of list || []) {
    if (it.reason !== 'release_only') { out.push(it); continue; }
    if (!rel) out.push(rel = { ...it, os: '', arch: '', labels: [] });
    else rel.runners += it.runners;
    if (it.reserved_label && !rel.labels.includes(it.reserved_label)) rel.labels.push(it.reserved_label);
    rel.reserved_label = rel.labels.join(', ');
  }
  return out.sort((a, b) => b.runners - a.runners);
}

// The detail lines of one group: the match (with the cause) and the idle.
export function whyLines(g) {
  const cause = causeWords(g);
  const lines = [cause && g.cause === 'saturated' ? `${matchWords(g)}. ${cause[0].toUpperCase()}${cause.slice(1)}` : [matchWords(g), cause].filter(Boolean).join('; ')];
  const idle = mergedIdle(g.idle).map(idleWords);
  if (idle.length) lines.push(idle.join(' · '));
  return lines;
}

// The self-hosted groups with labels, oldest first (the server's order).
export function fleetGroups(w) {
  return ((w && w.groups) || []).filter(g => !g.hosted && g.labels && g.labels.length);
}

// The Busy runners tile while self-hosted jobs wait: the oldest group's
// match, e.g. "acme/web's 7 waiting need macOS · mac-ci: 2 match, both
// busy, on mac-1".
export function tileWords(w) {
  const gs = fleetGroups(w);
  if (!gs.length) return null;
  const g = gs[0];
  const more = gs.length > 1 ? ` (+${plural(gs.length - 1, 'other group', 'other groups')})` : '';
  return `${g.repo}'s ${g.jobs} waiting need ${askWords(g)}: ${matchWords(g)}${more}`;
}

// The Busy runners tile's idle line: "8 idle can't: 4 other repo · 2 lack
// mac-ci · 2 release-only".
export function tileIdleWords(w) {
  const g = fleetGroups(w)[0];
  const idle = mergedIdle(g && g.idle);
  const n = idle.reduce((a, it) => a + it.runners, 0);
  if (!n) return null;
  const short = it => it.reason === 'other_repo' ? `${it.runners} for ${it.scope}`
    : it.reason === 'missing_labels' ? `${it.runners} lack ${(it.missing || []).join(', ')}`
      : it.reason === 'release_only' ? `${it.runners} release-only` : `${it.runners} org`;
  return `${n} idle can't take them: ${idle.map(short).join(' · ')}`;
}

// A Machines row's waiting line (Machine.waiting), short to fit the column:
// "2 match waiting, busy", "4 for acme/api", "2 lack mac-ci",
// "release-only". Pressure stays in the tip: the row's RAM and disk cells
// already flag it.
export function machineWaitingWords(mw) {
  if (!mw) return null;
  if (mw.match_runners) {
    const busy = mw.match_busy === mw.match_runners ? 'busy' : `${mw.match_runners - mw.match_busy} idle`;
    return `${mw.match_runners} match waiting, ${busy}`;
  }
  const idle = mergedIdle(mw.idle);
  if (!idle.length) return null;
  if (idle.length > 1) return `${idle.reduce((a, x) => a + x.runners, 0)} can't take waiting`;
  const it = idle[0];
  return it.reason === 'other_repo' ? `${it.runners} for ${it.scope}` : it.reason === 'missing_labels' ? `${it.runners} lack ${(it.missing || []).join(', ')}`
    : it.reason === 'release_only' ? `${it.runners} release-only` : `${it.runners} org runner${it.runners > 1 ? 's' : ''}`;
}
