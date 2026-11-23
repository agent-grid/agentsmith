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
