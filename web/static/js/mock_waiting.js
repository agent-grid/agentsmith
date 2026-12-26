// Mock answers for waiting jobs beside idle runners (SPEC.md §7 "Waiting
// jobs"). Placeholder machines and repos only.
//
//   ?mock=waiting  six jobs on acme/web ask for [self-hosted, macos,
//                  mac-ci]; mac-1's two runners (the only ones with mac-ci)
//                  are busy. Idle beside them: release-1's release-only
//                  runner (reserved), build-1's two Linux runners and
//                  laptop-1's mac runner without mac-ci. build-2's Linux
//                  runners are busy with acme/api. Queue samples began 18 h
//                  ago: before that the chart's lane reads "No queue data".
//
//   ?mock=saturated  #187: seven acme/web jobs have waited 49 minutes for
//                  [self-hosted, macOS, mac-ci]. The two runners that match
//                  are busy on mac-1, whose disk is 94% full and which
//                  swaps (15.9 of 16 GiB, 35 GiB of swap). Idle: four Linux
//                  ARM64 runners registered to acme/api, two laptop-1
//                  runners without mac-ci, two release-only runners.
//
//   ?mock=labels  four acme/web jobs ask for [self-hosted, linux, x64,
//                  large]; big-1's two large runners are busy. build-1
//                  has three observed idle size-s runners and takes no
//                  runner orders: they can't take the jobs.
//
//   ?mock=orgbusy  #274: two acme/web jobs ask for [self-hosted, gpu]. The
//                  only runner with gpu is build-1's org runner (acme),
//                  busy: "1 org runner may match, busy, on build-1". Idle:
//                  five Linux and one macOS acme/web runner without gpu
//                  (one line each, never twice the same words), one kept
//                  for releases, and win-1's runner whose flattened service
//                  scope did not resolve ("registration unknown").
//
//   ?mock=idlematch  #496: an acme/web job has waited 14 minutes for
//                  [self-hosted, linux, big] while one of big-1's two big
//                  runners is idle (the problem case). Another asks for gpu,
//                  which no online runner has, an acme/api job for size-s,
//                  whose only runner serves acme/web, and two name no labels
//                  (they may ask for a runner group, #495).
//
//   ?mock=orgfleet  #499: every runner is registered to the org (acme), in
//                  two runner groups. Group ci is verified for acme/web and
//                  acme/api, so its runners are able: mac-1's two mac-ci
//                  runners are busy while three jobs wait, build-1 has a free
//                  size-s runner. Group lab is not verified for any watched
//                  repo, so its runners stay possible: a gpu job has waited
//                  longest while one of gpu-1's two gpu runners is idle (the
//                  Busy runners Details never call it unable), a big job waits
//                  while build-2's two are busy, and nothing waits for bench.
//
//   ?mock=unknownlabels  #501: GitHub refuses the runner list of acme/web, so
//                  the labels of the runners the agents only observe there
//                  are not known. build-1-release (custom labels only, no
//                  self-hosted) counts for release-linux, which a job it ran
//                  proves, and is busy while a release job waits. build-1-a
//                  has run nothing: it only might take the test job that has
//                  waited 14 minutes. release-1's runner is reported as
//                  registered to acme/api, but GitHub lists it as an org
//                  runner of acme, with the labels of its runner group.
//
//   ?mock=noagent  #561: three VMs registered runners in group ci and have no
//                  agent. build-1's four size-s runners are busy and so are
//                  the VMs': "7 runners, 3 without an agent", all busy, while
//                  five acme/web jobs wait. Nothing waits for bench: one runner
//                  of build-2 and one without an agent are idle. GitHub refuses
//                  the runner list of acme/api, so its size-m row says that
//                  there may be more. The on-demand dry run is on and counts
//                  the three VMs under its limit of 5.
//
//   ?mock=paused  #507: GitHub sync has been paused for 8 minutes (the shared
//                  hourly limit is down to the reserve) and resumes in 33.
//                  The last sync had 133 jobs waiting and 16 running on 17
//                  runners in three org machines; group ci's membership is
//                  as last verified. Everything of GitHub's reads as last
//                  known, never 0; runners and machines are live.
//
//   ?mock=finished  #556: the paused fixture, where three of the 16 jobs have
//                  probably finished: their agents reported the runner idle
//                  since. Two of those runners are idle now, one runs again.
//
//   ?mock=backlog  #507: 218 jobs wait and 30 run, more than the 200 the
//                  Overview's live list holds: every number is still exact,
//                  and only the Live jobs table says it is cut.
//
//   ?mock=rotation  #588: 167 jobs wait and 30 run in more open runs than one
//                  sync re-reads: 92 of the waiting and 8 of the running were
//                  last read 12 minutes ago. All count, and the dry run says so.
//   ?mock=queuestale  #648: the backlog, and the last queue read failed, the
//                  one before is over 4 minutes old, while the full sync is current.
//   ?mock=queuepending  #648: the backlog's 12 oldest jobs wait their turn in
//                  a concurrency group: in no waiting count.
//   ?mock=queueunread  #648: the backlog, and 3 open runs whose jobs the queue
//                  read did not get to: more may wait.
//   ?mock=labelsets  #602: 75 jobs wait in three label sets, all with chromium,
//                  which none of the 9 idle runners has. The largest set (54)
//                  is not the oldest: that one asks for macOS, and its three
//                  runners are busy on mac-1, which is overloaded.
//                  #/overview?runner_groups=acme:31 is the same picture
//                  under a runner filter (group lab's runner is left out).
//   ?mock=mixedidle  #607: 15 jobs wait in two label sets, and the 11 idle
//                  runners can't take them for four different reasons:
//                  another platform, labels, another repo, kept for releases.
//                  All of them lack macOS, so the card names it.
//                  ?mock=mixedidle#/overview?runner_groups=acme:41 leaves
//                  out those with pr-storybook, so it names that one too.
// Each answers the runner filters too (#503): ?mock=orgfleet#/overview?
// runner_groups=acme:21 scopes the Overview to group ci, whose mac-ci runners
// are busy while its free size-s runner can take none of the waiting jobs, and
// ?mock=waiting#/overview?runner_labels=linux to runners that can take none.
//
// classify() is the mock server's stand-in for internal/routing.Classify
// and Explain, capabilities() for internal/routing.Capabilities; the dashboard itself never matches labels.
import { suggestedSize, releaseLane } from './labels.js';
import { fullestDisk } from './pressure.js';

export const WAITING_MODE = 'waiting';
export const SATURATED_MODE = 'saturated';
export const LABELS_MODE = 'labels';
export const ORG_BUSY_MODE = 'orgbusy';
export const IDLE_MATCH_MODE = 'idlematch';
export const ORG_FLEET_MODE = 'orgfleet';
export const UNKNOWN_LABELS_MODE = 'unknownlabels';
export const PAUSED_MODE = 'paused';
export const FINISHED_MODE = 'finished';
export const BACKLOG_MODE = 'backlog';
export const ROTATION_MODE = 'rotation';
export const QUEUE_STALE_MODE = 'queuestale';
export const QUEUE_PENDING_MODE = 'queuepending';
export const QUEUE_UNREAD_MODE = 'queueunread';
export const NO_AGENT_MODE = 'noagent';
// The labels fixture with the on-demand dry run on (mock_burst.js).
export const BURST_MODE = 'burst';
export const LABEL_SETS_MODE = 'labelsets';
export const MIXED_IDLE_MODE = 'mixedidle';
export const WAITING_MODES = [PAUSED_MODE, FINISHED_MODE, BACKLOG_MODE, ROTATION_MODE, QUEUE_STALE_MODE, QUEUE_PENDING_MODE, QUEUE_UNREAD_MODE, WAITING_MODE, SATURATED_MODE, LABELS_MODE, ORG_BUSY_MODE, IDLE_MATCH_MODE, ORG_FLEET_MODE, UNKNOWN_LABELS_MODE, NO_AGENT_MODE, LABEL_SETS_MODE, MIXED_IDLE_MODE, BURST_MODE];

const S = 1000, MIN = 60 * S, HOUR = 60 * MIN, DAY = 24 * HOUR;
const GiB = 1024 ** 3;
const iso = ms => new Date(Math.round(ms / 1000) * 1000).toISOString().replace('.000Z', 'Z');
const T0 = Date.now();

// ---------------------------------------------------------------------------
// The mock server's classification (internal/routing): same rules, same
// output shape as Overview.waiting.

const eq = (a, b) => String(a).toLowerCase() === String(b).toLowerCase();
const hasAll = (have, want) => want.every(w => have.some(x => eq(x, w)));
const hosted = labels => labels.length > 0 && !labels.some(l => eq(l, 'self-hosted')) && labels.some(l => /^(ubuntu|windows|macos)-/i.test(l));
const reservedLabel = labels => labels.find(l => l.toLowerCase().split(/[-_.:/]/).some(w => w === 'release' || w === 'releases')) || '';

export const osWord = os => ({ darwin: 'macOS', linux: 'Linux', windows: 'Windows' })[os] || os || '';
export const archWord = a => ({ amd64: 'X64', arm64: 'ARM64', arm: 'ARM' })[a] || a || '';
const OS_WORDS = ['macOS', 'Linux', 'Windows'], ARCH_WORDS = ['X64', 'ARM64', 'ARM'];

// routing.AskOf: OS, arch and the other labels beyond self-hosted.
function askOf(labels) {
  const a = { os: '', arch: '', labels: [] };
  for (const l of labels) {
    const os = OS_WORDS.find(w => eq(w, l)), arch = ARCH_WORDS.find(w => eq(w, l));
    if (eq(l, 'self-hosted')) continue;
    if (!a.os && os) a.os = os;
    else if (!a.arch && arch) a.arch = arch;
    else a.labels.push(l);
  }
  return a;
}

// routing.Access: 'able' to serve repo (registered to it, or an org runner
// whose runner group is verified for it: r.repos), 'possible' (another org
// runner of its owner), or ''.
function access(r, repo) {
  const scope = r.scope || '';
  if (eq(scope, repo)) return 'able';
  if (!eq(scope, repo.split('/')[0])) return '';
  return (r.repos || []).some(x => eq(x, repo)) ? 'able' : 'possible';
}

// routing.Fits: 'yes' when labels cover want, else 'unknown' for a runner whose
// labels are not known (r.unknown: why; r.labels are then the proven ones),
// else 'no'.
const fits = (r, want) => (hasAll(r.labels, want) ? 'yes' : r.unknown ? 'unknown' : 'no');

// routing.Explain: why runner r can or can't take group g.
function explain(r, g) {
  const how = access(r, g.repo);
  const fit = fits(r, g.labels), ok = fit === 'yes';
  if (fit === 'unknown' && how) return { reason: 'labels_unknown' };
  if (ok && how === 'able') return { reason: 'can_take' };
  if (ok && how) return { reason: 'org_runner' };
  // Of a runner whose labels are not known, absence proves nothing.
  const missing = fit === 'no' ? g.labels.filter(l => !r.labels.some(x => eq(x, l))) : [];
  if (reservedLabel(r.labels)) return { reason: 'release_only', missing };
  // Another OS or arch label; a runner with none only lacks the label.
  if (how && missing.some(l => [OS_WORDS, ARCH_WORDS].some(ws => ws.some(w => eq(w, l)) && r.labels.some(x => ws.some(w => eq(w, x)))))) return { reason: 'wrong_platform', missing };
  if (how) return { reason: 'missing_labels', missing };
  return { reason: 'other_repo', missing };
}

// The server's machinePressure: fullest disk ≥ 90%; memory ≥ 90% with ≥ 1 GiB of
// swap; 5-minute load above 100% of the cores (a null load never is).
export function machinePressure(host, l) {
  const out = { pressure: [] };
  if (!l) return out;
  const disk = fullestDisk(l);
  if (disk) { out.disk_pct = disk.pct; if (disk.mount) out.disk_mount = disk.mount; if (out.disk_pct >= 90) out.pressure.push('disk_full'); }
  if (host.mem_total) {
    out.mem_pct = Math.min(100, (l.mem_used / host.mem_total) * 100); out.swap_used = l.swap_used || 0;
    if (out.mem_pct >= 90 && out.swap_used >= GiB) out.pressure.push('memory_swap');
  }
  // No load average (Windows: null) is never load_high, and has no load_pct.
  if (host.cores && typeof l.load5 === 'number') { out.load_pct = (l.load5 / host.cores) * 100; if (out.load_pct > 100) out.pressure.push('load_high'); }
  return out;
}

function idleOf(why, r) {
  const it = { reason: why.reason, runners: 1, os: OS_WORDS.includes(r.os) ? r.os : '', arch: ARCH_WORDS.includes(r.arch) ? r.arch : '' };
  if (why.reason === 'other_repo') it.scope = r.scope;
  if (why.reason === 'missing_labels') it.missing = why.missing;
  else if ((why.missing || []).length) it.lacks = why.missing;
  if (why.reason === 'release_only' || (why.reason === 'labels_unknown' && reservedLabel(r.labels))) it.reserved_label = reservedLabel(r.labels);
  return it;
}
function addIdle(list, it) {
  const k = x => [x.reason, x.os, x.arch, (x.scope || '').toLowerCase(), (x.missing || []).join(',').toLowerCase(), (x.reserved_label || '').toLowerCase()].join('\0');
  const hit = list.find(x => k(x) === k(it));
  if (!hit) { list.push(it); return; }
  hit.runners++;
  // The labels all of them lack.
  const both = (hit.lacks || []).filter(l => (it.lacks || []).some(x => eq(x, l)));
  if (both.length) hit.lacks = both; else delete hit.lacks;
}
const sortIdle = list => list.sort((a, b) => b.runners - a.runners || a.reason.localeCompare(b.reason));
function causeOf(group) {
  const g = { ...group, eligible: group.eligible + (group.eligible_no_agent || 0), eligible_busy: group.eligible_busy + (group.eligible_busy_no_agent || 0) };
  if (!g.eligible) return !g.possible ? 'no_match' : g.possible_labels_unknown === g.possible ? 'runner_labels_unknown' : 'org_only';
  if (g.eligible_busy < g.eligible) return 'idle_match';
  return g.matching.some(m => m.pressure.length) ? 'saturated' : 'busy';
}

// LabelsUnknown: the runners whose labels are not known, by scope and reason.
function unknownLabels(runners) {
  const out = [];
  for (const r of runners.filter(x => x.unknown)) {
    const hit = out.find(u => u.reason === r.unknown && eq(u.scope, r.scope || ''));
    if (hit) hit.runners++; else out.push({ scope: r.scope || '', reason: r.unknown, runners: 1 });
  }
  return out.length ? { labels_unknown: out.sort((a, b) => b.runners - a.runners) } : {};
}

// The server's fleetListing: runners without an agent ({ scope, labels, busy,
// repos }), and the scopes whose runner list was not read, with the reason.
export const NO_LISTING = { runners: [], unread: {} };
export const noAgentRead = (listing, repos) => {
  const scopes = [...new Set(repos.flatMap(r => [r.toLowerCase(), r.toLowerCase().split('/')[0]]))].sort().filter(s => listing.unread[s]);
  return { ...(listing.as_of ? { no_agent_as_of: listing.as_of } : {}), ...(scopes.length ? { no_agent_unknown: scopes.map(scope => ({ scope, reason: listing.unread[scope] })) } : {}) };
};
const count = (key, n) => (n ? { [key]: n } : {});

// runners: [{ machine_id, machine, os, arch, scope, labels, busy, unknown?, repos?, pressure? }]
// online and serving (os/arch in label words; repos: for an org runner, the
// repos its runner group is verified for; pressure: machinePressure).
// jobs: [{ repo, labels, created }] waiting. → { waiting, reserved, perMachine }
export function classify(runners, jobs, now, listing = NO_LISTING) {
  const groups = new Map();
  for (const j of jobs) {
    const labels = j.labels || [];
    const key = `${j.repo.toLowerCase()}\0${[...new Set(labels.map(l => l.toLowerCase()))].sort().join('\0')}`;
    let g = groups.get(key);
    if (!g) groups.set(key, g = { repo: j.repo, labels, jobs: 0, oldest: j.created, hosted: hosted(labels), eligible: 0, eligible_busy: 0, possible: 0, possible_busy: 0, unknown: 0, unknown_busy: 0 });
    g.jobs++;
    g.oldest = Math.min(g.oldest, j.created);
  }
  const list = [...groups.values()];
  const fleetWaits = list.some(g => !g.hosted && g.labels.length);
  const w = { jobs: jobs.length, idle_runners: 0, idle_can_take: 0, idle_possible: 0, idle_cant_take: 0, idle_cant_take_reserved: 0, idle_cant_take_labels: 0, idle_cant_take_scope: 0, ...unknownLabels(runners) };
  const perMachine = new Map(); // machine id → { reserved, cant, labels }
  const reservedLabels = new Set();
  let reservedN = 0;
  for (const r of runners) {
    const pm = perMachine.get(r.machine_id) || { reserved: 0, cant: 0, labels: [] };
    perMachine.set(r.machine_id, pm);
    const rl = reservedLabel(r.labels);
    const res = !!rl;
    if (res) {
      reservedN++; pm.reserved++; reservedLabels.add(rl);
      if (!pm.labels.includes(rl)) pm.labels = [...pm.labels, rl].sort();
    }
    let can = false, possible = false, unknown = false, inScope = false;
    for (const g of list) {
      if (g.hosted || !g.labels.length) continue;
      const how = access(r, g.repo);
      if (!how) continue;
      inScope = true;
      const fit = fits(r, g.labels);
      if (fit === 'no') continue;
      if (fit === 'unknown') { g.possible++; g.unknown++; if (r.busy) { g.possible_busy++; g.unknown_busy++; } unknown = true; continue; }
      if (how === 'possible') { g.possible++; if (r.busy) g.possible_busy++; possible = true; continue; }
      g.eligible++;
      if (r.busy) g.eligible_busy++;
      can = true;
    }
    if (r.busy) continue;
    w.idle_runners++;
    if (can) w.idle_can_take++;
    else if (possible) w.idle_possible++;
    else if (unknown) { w.idle_possible++; w.idle_possible_labels_unknown = (w.idle_possible_labels_unknown || 0) + 1; }
    else if (res) { if (fleetWaits) w.idle_cant_take_reserved++; }
    else if (!fleetWaits) { /* plain idle */ } else if (inScope) { w.idle_cant_take_labels++; pm.cant++; } else { w.idle_cant_take_scope++; pm.cant++; }
  }
  w.idle_cant_take = w.idle_cant_take_reserved + w.idle_cant_take_labels + w.idle_cant_take_scope;
  w.reserved_labels = [...reservedLabels].sort();
  list.sort((a, b) => a.oldest - b.oldest || a.repo.localeCompare(b.repo));
  const fleet = list.filter(g => !g.hosted && g.labels.length);
  w.groups = list.map(g => {
    const out = {
      repo: g.repo, labels: g.labels, jobs: g.jobs, oldest_created_at: iso(g.oldest), hosted: g.hosted,
      eligible: g.eligible, eligible_busy: g.eligible_busy, possible: g.possible, possible_busy: g.possible_busy,
      ...(g.unknown ? { possible_labels_unknown: g.unknown } : {}), ...(g.unknown_busy ? { possible_labels_unknown_busy: g.unknown_busy } : {}),
    };
    if (g.hosted) return { ...out, cause: 'hosted' };
    if (!g.labels.length) return { ...out, cause: 'labels_unknown' };
    out.ask = askOf(g.labels);
    out.matching = []; out.idle = [];
    for (const r of runners) {
      const why = explain(r, g);
      if (why.reason === 'org_runner' || why.reason === 'labels_unknown') {
        const pm = out.possible_matching || (out.possible_matching = []);
        let m = pm.find(x => x.machine_id === r.machine_id);
        if (!m) pm.push(m = { machine_id: r.machine_id, machine: r.machine || r.machine_id, runners: 0, busy: 0, ...(r.pressure || { pressure: [] }) });
        m.runners++; if (r.busy) m.busy++;
        if (why.reason === 'labels_unknown') m.labels_unknown = (m.labels_unknown || 0) + 1;
      }
      if (why.reason === 'can_take') {
        let m = out.matching.find(x => x.machine_id === r.machine_id);
        if (!m) out.matching.push(m = { machine_id: r.machine_id, machine: r.machine || r.machine_id, runners: 0, busy: 0, ...(r.pressure || { pressure: [] }) });
        m.runners++; if (r.busy) m.busy++;
        const rl = reservedLabel(r.labels);
        if (rl) { m.reserved = (m.reserved || 0) + 1; m.reserved_labels = [...new Set([...(m.reserved_labels || []), rl])].sort(); }
      } else {
        const rl = reservedLabel(r.labels);
        if ((why.reason === 'org_runner' || why.reason === 'labels_unknown') && rl) {
          const rp = out.reserved_possible || (out.reserved_possible = []);
          let x = rp.find(y => y.machine_id === r.machine_id);
          if (!x) rp.push(x = { machine_id: r.machine_id, machine: r.machine || r.machine_id, runners: 0, labels: [] });
          x.runners++; if (why.reason === 'labels_unknown') x.labels_unknown = (x.labels_unknown || 0) + 1;
          if (!x.labels.includes(rl)) x.labels = [...x.labels, rl].sort();
        }
        if (!r.busy) addIdle(out.idle, idleOf(why, r));
      }
    }
    sortIdle(out.idle);
    const bare = listing.runners.filter(r => access(r, g.repo) === 'able' && hasAll(r.labels, g.labels)), bareBusy = bare.filter(r => r.busy).length;
    Object.assign(out, count('eligible_no_agent', bare.length), count('eligible_busy_no_agent', bareBusy), noAgentRead(listing, [g.repo]));
    if (bare.length) out.matching.push({ no_agent: true, machine_id: '', machine: '', runners: bare.length, busy: bareBusy, pressure: [] });
    out.cause = causeOf(out);
    if (!out.matching.length) delete out.matching;
    if (!out.idle.length) delete out.idle;
    return out;
  });
  // Machine.waiting: against the oldest group each runner is registered
  // for, else the oldest (the server's machineWaiting).
  if (fleet.length) {
    for (const r of runners) {
      const pm = perMachine.get(r.machine_id);
      const mw = pm.waiting || (pm.waiting = { match_runners: 0, match_busy: 0, pressure: [], idle: [] });
      const whys = fleet.map(g => explain(r, g).reason);
      if (whys.includes('can_take')) {
        mw.match_runners++; if (r.busy) mw.match_busy++;
        mw.pressure = (r.pressure && r.pressure.pressure) || [];
        continue;
      }
      if (whys.includes('org_runner') || whys.includes('labels_unknown')) {
        if (!whys.includes('org_runner')) mw.possible_labels_unknown = (mw.possible_labels_unknown || 0) + 1;
        mw.possible_runners = (mw.possible_runners || 0) + 1; if (r.busy) mw.possible_busy = (mw.possible_busy || 0) + 1;
        if (!mw.match_runners) mw.pressure = (r.pressure && r.pressure.pressure) || [];
        continue;
      }
      if (r.busy) continue;
      const against = fleet.find(g => eq(r.scope || '', g.repo) || eq(r.scope || '', g.repo.split('/')[0])) || fleet[0];
      addIdle(mw.idle, idleOf(explain(r, against), r));
    }
    for (const pm of perMachine.values()) if (pm.waiting) sortIdle(pm.waiting.idle);
  }
  return { waiting: w, reserved: reservedN, perMachine };
}

// Overview.capability with its two counts, as the server's setCapability:
// runners and waiting as classify's, demand: [{ repo, labels, n }] the
// fleet's jobs in the window (n: how many, default 1).
export function capabilities(runners, waiting, demand, listing = NO_LISTING) {
  const sets = new Map();
  let unlabelled = 0;
  const add = (repo, labels, n, created) => {
    if (!labels.length) { unlabelled += n; return; }
    if (hosted(labels)) return;
    const key = [...new Set(labels.map(l => l.toLowerCase()))].sort().join('\0');
    let c = sets.get(key);
    if (!c) sets.set(key, c = { key, labels, repos: new Map(), waiting: 0, oldest: null, jobs: 0 });
    const k = repo.toLowerCase();
    if (!c.repos.has(k)) c.repos.set(k, { waiting: 0, oldest: null, matched: false });
    const a = c.repos.get(k);
    if (created) {
      c.waiting += n;
      a.waiting += n;
      c.oldest = Math.min(c.oldest || created, created);
      a.oldest = Math.min(a.oldest || created, created);
    } else c.jobs += n;
  };
  for (const j of waiting) add(j.repo, j.labels || [], 1, j.created);
  for (const j of demand) add(j.repo, j.labels || [], j.n || 1, null);
  const rows = [...sets.values()].sort((a, b) => (b.waiting > 0) - (a.waiting > 0) || (a.oldest || 0) - (b.oldest || 0) || b.jobs - a.jobs || (a.key < b.key ? -1 : 1))
    .map(c => {
      const out = { labels: c.labels, ask: askOf(c.labels), runners: 0, busy: 0, possible: 0, possible_busy: 0, waiting: c.waiting,
        oldest_created_at: c.oldest ? iso(c.oldest) : null, waiting_runners: 0, waiting_possible: 0, waiting_possible_busy: 0, waiting_unmatched: 0, idle_can_take: 0, takeable_since: null, jobs: c.jobs };
      let takeable = null;
      for (const r of runners) {
        const fit = fits(r, c.labels);
        if (fit === 'no') continue;
        const unknown = fit === 'unknown', add = k => { out[k] = (out[k] || 0) + 1; };
        // With labels not known, a runner of the repo only might, too.
        const access1 = k => { const how = access(r, k); return how && unknown ? 'possible' : how; };
        const of = how => [...c.repos].filter(([k]) => access1(k) === how).map(([, a]) => a);
        const able = of('able'), possible = of('possible'), oldest = able.filter(a => a.waiting).map(a => a.oldest);
        for (const a of able) a.matched = true;
        if (able.length) { out.runners++; if (r.busy) out.busy++; }
        else if (possible.length) {
          out.possible++; if (r.busy) out.possible_busy++;
          if (unknown) { add('possible_labels_unknown'); if (r.busy) add('possible_labels_unknown_busy'); }
        }
        if (oldest.length) {
          out.waiting_runners++;
          if (!r.busy) { out.idle_can_take++; takeable = Math.min(takeable || oldest[0], ...oldest); }
        }
        if (possible.some(a => a.waiting)) {
          out.waiting_possible++; if (r.busy) out.waiting_possible_busy++;
          if (unknown) { add('waiting_labels_unknown'); if (r.busy) add('waiting_labels_unknown_busy'); }
        }
      }
      for (const a of c.repos.values()) if (!a.matched) out.waiting_unmatched += a.waiting;
      if (takeable) out.takeable_since = iso(takeable);
      const repos = [...c.repos.keys()];
      const bare = listing.runners.filter(r => hasAll(r.labels, c.labels) && repos.some(k => access(r, k) === 'able'));
      const serves = r => repos.some(k => c.repos.get(k).waiting && access(r, k) === 'able');
      return { ...out, ...count('runners_no_agent', bare.length), ...count('busy_no_agent', bare.filter(r => r.busy).length), ...count('idle_no_agent', bare.filter(r => !r.busy).length),
        ...count('waiting_runners_no_agent', bare.filter(serves).length), ...count('idle_can_take_no_agent', bare.filter(r => serves(r) && !r.busy).length),
        ...count('waiting_matched_no_agent', [...c.repos].filter(([k, a]) => !a.matched && bare.some(r => access(r, k) === 'able')).reduce((n, [, a]) => n + a.waiting, 0)),
        ...noAgentRead(listing, repos) };
    });
  return { capability: rows.slice(0, 20), capability_more: Math.max(0, rows.length - 20), capability_unlabelled: unlabelled };
}

// Queue samples for a series of the other mock states: recording began
// `since`; before it every bucket is null ("No queue data"), never 0.
// jobs: [{ created, start }] ms; a job waits over [created, start).
// fleetJobs: every repo's, for idle_cant_take, which stays fleet-wide
// under a project filter (jobs: the filter's).
export function queueFields(bt, b1, jobs, since, now, idleCantTake = 0, fleetJobs = jobs) {
  if (b1 <= since || bt > now) return { waiting_jobs: null, waiting_oldest_s: null, idle_cant_take: null };
  const waits = j => j.created < b1 && j.start > Math.max(bt, since) && j.created <= now;
  let n = 0, oldest = 0;
  for (const j of jobs) {
    if (waits(j)) {
      n++;
      oldest = Math.max(oldest, Math.min(j.start, b1, now) - j.created);
    }
  }
  const fleetWaited = fleetJobs === jobs ? n > 0 : fleetJobs.some(waits);
  return { waiting_jobs: n, waiting_oldest_s: n ? Math.round(oldest / S) : 0, idle_cant_take: fleetWaited ? idleCantTake : 0 };
}

// Regroup the same simulated reads at every zoom. Between reads the
// previous sample holds. The simulator has no recorded idle-runner band.
export function queueSamples(a, b, jobs, since, interval) {
  const out = { waiting_jobs: null, waiting_oldest_s: null, idle_cant_take: null };
  if (a >= b || b <= since) return out;
  const step = interval * S;
  for (let t = since + Math.max(0, Math.floor((a - since) / step)) * step; t < b; t += step) {
    const read = queueFields(t, t + 1, jobs, since, t);
    out.waiting_jobs = Math.max(out.waiting_jobs, read.waiting_jobs);
    out.waiting_oldest_s = Math.max(out.waiting_oldest_s, read.waiting_oldest_s);
  }
  return out;
}

// ---------------------------------------------------------------------------
// Fixtures: ?mock=waiting and ?mock=saturated share every function below;
// useFixture(mode) picks the data.

const MAC = ['self-hosted', 'macOS', 'ARM64'];
const LNX = ['self-hosted', 'Linux', 'X64'];
const ARM = ['self-hosted', 'Linux', 'ARM64'];

const host = (name, os, arch, cpu, cores, mem) => ({ hostname: name, os, arch, cpu_model: cpu, cores, mem_total: mem * GiB, kernel: os === 'darwin' ? 'Darwin 24.6.0' : '6.8.0-49-generic', uptime_s: 3 * 86400, agent_version: 'v0.4.0', runs_as_root: false });

// Overview.live over every open job, before the live list is cut to LIVE_CAP
// (the server counts them in its database, store.OpenJobTotals).
// Only a job an earlier sync read has a confirmed_at here.
export const LIVE_CAP = 200;
const earlierRead = (name, jobs) => {
  const at = jobs.map(j => j.confirmed_at).filter(Boolean).sort();
  return at.length ? { [name]: { jobs: at.length, read_at: at[0] } } : {};
};
export function openTotals(jobs) {
  const finished = jobs.filter(j => j.probably_finished_at).length;
  const running = jobs.filter(j => j.status === 'in_progress' && !j.probably_finished_at), waiting = jobs.filter(j => j.status !== 'in_progress' && j.status !== 'pending');
  return { total: jobs.length, waiting: waiting.length, queued: waiting.filter(j => j.status === 'queued').length, pending: jobs.filter(j => j.status === 'pending').length,
    oldest_created_at: waiting.length ? waiting.map(j => j.created_at).sort()[0] : null,
    running: running.length, running_fleet: running.filter(j => j.ran_on === 'fleet').length,
    running_own_no_agent: running.filter(j => j.provider === 'own-no-agent').length, unconfirmed: 0, probably_finished: finished,
    ...earlierRead('waiting_earlier_read', waiting), ...earlierRead('running_earlier_read', running) };
}

// A waiting picture says whether its jobs are last known, as the server's does
// (waitingPicture); a picture made from it says so only when it carries it on.
export const staleWaiting = (w, g) => (g.stale ? { ...w, stale: true, ...(g.last_success_at ? { as_of: g.last_success_at } : {}), groups: w.groups.map(staleRow) } : w);
const staleRow = r => ({ stale: true, ...r });

// jobs_frozen_since, the first field of a reply built from job data; absent
// while the sync is current (GitHubStatus.JobsFrozenSince).
export const frozenSince = g => (g.stale ? { jobs_frozen_since: g.last_success_at || 'never_synced' } : {});

// While the mock's GitHub sync is not current, an overview's open jobs are
// last known, as the server marks them (store.SyncStale). Its waiting picture
// says so itself (staleWaiting).
export function markStale(out) {
  const g = out.github;
  if (!g.stale) return out;
  const at = g.last_success_at;
  // Never synced: no open job is known to be open, so none is counted.
  const live = at ? out.live : { ...openTotals([]), total: out.live.total, unconfirmed: out.live.total };
  return { ...frozenSince(g), ...out, live, capability: (out.capability || []).map(staleRow), running: out.running.map(j => staleJob(j, at)) };
}
export const staleJob = (j, at) => (j.status === 'completed' ? j : { ...j, unconfirmed: true, ...(at ? { ...(j.probably_finished_at ? {} : { last_known: true }), confirmed_at: at } : {}) });

const PAUSED_SINCE = T0 - 8 * MIN, PAUSED_UNTIL = T0 + 33 * MIN;
const fixtureGitHub = now => (FX.PAUSED
  ? { configured: true, watched_repos: 2, last_success_at: iso(PAUSED_SINCE), next_retry_at: iso(PAUSED_UNTIL), pause_reason: 'github_reserve', rate_remaining: 0, source: 'app', connection: 'connected', stale: true }
  : { configured: true, watched_repos: 2, last_success_at: iso(now - 20 * S), rate_remaining: 4800, source: 'app', connection: 'connected', ...(FX.QUEUE ? { queue: FX.QUEUE(now) } : {}) });

// GET /api/ui/jobs in ?mock=paused, ?mock=finished, ?mock=backlog and ?mock=rotation: the open jobs, newest first.
// GET /api/ui/jobs?status=: GitHub's own status, or one of the Overview's two
// counts (api.JobsRunning, api.JobsLikelyDone).
export function statusFits(j, want) {
  if (want === 'running') return j.status === 'in_progress' && !j.probably_finished_at && !j.unconfirmed;
  if (want === 'likely_done') return !!j.probably_finished_at;
  return j.status === want;
}

export function waitingJobs(q, only) {
  const limit = Math.min(200, Number(q.get('limit')) || 50), from = Number(q.get('cursor')) || 0;
  const g = fixtureGitHub(Date.now());
  const rows = LIVE.filter(j => inFilter(only, j.repo) && ['workflow', 'name', 'branch', 'provider', 'conclusion'].every(k => !q.get(k) || (j[k] || '') === q.get(k)) && (!q.get('status') || statusFits(j, q.get('status')))
    && (!q.get('machine') || j.machine_id === q.get('machine')))
    .sort((a, b) => b.created_at.localeCompare(a.created_at)).map(j => (g.stale ? staleJob(j, g.last_success_at) : j));
  return { ...frozenSince(g), items: rows.slice(from, from + limit), ...(rows.length > from + limit ? { next_cursor: String(from + limit) } : {}), github: g };
}

// One open job of these fixtures; undefined for another id.
export function waitingJob(id) {
  const g = fixtureGitHub(Date.now()), j = LIVE.find(x => x.id === id);
  return j && { ...(g.stale ? staleJob(j, g.last_success_at) : j), github: g };
}

const FIXTURES = {
  finished: () => {
    const fx = FIXTURES.paused();
    fx.RUNNERS[2].busy = fx.RUNNERS[7].busy = false;
    return { ...fx, FINISHED: [[2, 95], [7, 220], [4, 310]] };
  },
  paused: () => {
    const SMALL = [...LNX, 'size-s'], BIG = [...LNX, 'size-m'];
    const m = (n, cores) => ({ id: `m_paus0000000000${n}`, display_name: `build-${n}`, host: host(`build-${n}`, 'linux', 'amd64', 'AMD EPYC 9454P', cores, cores * 4) });
    const RUNNERS = Array.from({ length: 17 }, (_, i) => ({ machine: i < 6 ? 0 : i < 12 ? 1 : 2, name: `build-${i < 6 ? 1 : i < 12 ? 2 : 3}-${String.fromCharCode(97 + (i % 6))}`,
      scope: 'acme', group: 41, labels: i < 12 ? SMALL : BIG, busy: i !== 16 }));
    return {
      PAUSED: true, WANT: SMALL, LANE_REPO: 'acme/web', STALE_GROUPS: true,
      GROUPS: [{ owner: 'acme', id: 41, name: 'ci', repos: ['acme/web', 'acme/api'] }],
      MACHINES: [m(1, 32), m(2, 32), m(3, 48)],
      RUNNERS,
      RUNNING: RUNNERS.slice(0, 16).map((r, i) => [i, i % 4 ? 'acme/web' : 'acme/api', 'CI', i < 12 ? `test (${i + 1})` : 'build', r.labels, 1500 + i * 20, 900 + i * 30]),
      WAITING: Array.from({ length: 133 }, (_, i) => [600 + i * 25, i % 5 ? `test (${(i % 12) + 1})` : 'build', i % 5 ? SMALL : BIG, i % 3 ? 'acme/web' : 'acme/api']),
      EPISODES: [[70 * MIN, 8 * MIN, 133, 0]],
      ROUTING: () => [['CI', 'test (1)', SMALL], ['CI', 'build', BIG]],
    };
  },
  backlog: () => {
    const SMALL = [...LNX, 'size-s'], BIG = [...LNX, 'size-m'];
    const m = n => ({ id: `m_back0000000000${n}`, display_name: `build-${n}`, host: host(`build-${n}`, 'linux', 'amd64', 'AMD EPYC 9454P', 48, 192) });
    const RUNNERS = Array.from({ length: 30 }, (_, i) => ({ machine: Math.floor(i / 10), name: `build-${Math.floor(i / 10) + 1}-${String.fromCharCode(97 + (i % 10))}`,
      scope: 'acme', group: 41, labels: i < 20 ? SMALL : BIG, busy: true }));
    return {
      WANT: SMALL, LANE_REPO: 'acme/web',
      GROUPS: [{ owner: 'acme', id: 41, name: 'ci', repos: ['acme/web', 'acme/api'] }],
      MACHINES: [m(1), m(2), m(3)],
      RUNNERS,
      RUNNING: RUNNERS.map((r, i) => [i, i % 4 ? 'acme/web' : 'acme/api', 'CI', i < 20 ? `test (${(i % 12) + 1})` : 'build', r.labels, 200 + i * 50, 150 + i * 40]),
      WAITING: Array.from({ length: 218 }, (_, i) => [30 + i * 7, i % 5 ? `test (${(i % 12) + 1})` : 'build', i % 5 ? SMALL : BIG, i % 3 ? 'acme/web' : 'acme/api']),
      EPISODES: [[30 * MIN, 0, 218, 0]],
      ROUTING: () => [['CI', 'test (1)', SMALL], ['CI', 'build', BIG]],
    };
  },
  queuestale: () => ({ ...FIXTURES.backlog(), QUEUE: now => ({ interval_s: 60, read_at: iso(now - 250 * S), failed: true, last_error: 'GitHub answered 502', stale: true, display_stale: true }) }),
  queuepending: () => ({ ...FIXTURES.backlog(), PENDING: 12, QUEUE: now => ({ interval_s: 60, read_at: iso(now - 45 * S) }) }),
  queueunread: () => ({ ...FIXTURES.backlog(), QUEUE: now => ({ interval_s: 60, read_at: iso(now - 45 * S), runs_unread: 3 }) }),
  rotation: () => {
    const fx = FIXTURES.backlog();
    return { ...fx, WAITING: fx.WAITING.slice(0, 167), EPISODES: [[30 * MIN, 0, 167, 0]], EARLIER: { running: 8, waiting: 92, ago: 12 * MIN } };
  },
  unknownlabels: () => {
    const RELEASE = ['release-linux'], SIGN = ['signing-linux'], SMALL = [...LNX, 'size-s'];
    return {
      WANT: LNX, LANE_REPO: 'acme/web',
      GROUPS: [{ owner: 'acme', id: 31, name: 'signing', repos: ['acme/web', 'acme/api'] }],
      REFUSED: ['acme/web'],
      MACHINES: [
        { id: 'm_unkn00000000001', display_name: 'build-1', host: host('build-1', 'linux', 'amd64', 'AMD EPYC 7B13', 16, 64) },
        { id: 'm_unkn00000000002', display_name: 'release-1', host: host('release-1', 'linux', 'amd64', 'AMD EPYC 7B13', 8, 32) },
        { id: 'm_unkn00000000003', display_name: 'build-2', host: host('build-2', 'linux', 'amd64', 'AMD EPYC 7B13', 16, 64) },
      ],
      // unknown: why the labels could not be read; labels are then those the
      // jobs it ran prove. reported: the scope the agent sends when GitHub's
      // record (scope) says otherwise.
      RUNNERS: [
        { machine: 0, name: 'build-1-release', scope: 'acme/web', managed: false, unknown: 'list_refused', labels: RELEASE, busy: true },
        { machine: 0, name: 'build-1-a', scope: 'acme/web', managed: false, unknown: 'list_refused', labels: [], busy: false },
        { machine: 1, name: 'release-1-sign', scope: 'acme', reported: 'acme/api', group: 31, managed: false, labels: SIGN, busy: false },
        { machine: 2, name: 'build-2-a', scope: 'acme/api', labels: SMALL, busy: true },
        { machine: 2, name: 'build-2-b', scope: 'acme/api', labels: SMALL, busy: false },
      ],
      RUNNING: [[0, 'acme/web', 'Release', 'publish', RELEASE, 620, 600], [3, 'acme/api', 'Tests', 'go test', SMALL, 300, 296]],
      WAITING: [[840, 'test', LNX], [200, 'publish', RELEASE]],
      EPISODES: [[4 * HOUR, 3.5 * HOUR, 1, 1], [14 * MIN, 0, 2, 1]],
      ROUTING: repo => (repo.toLowerCase() === 'acme/api' ? [['Tests', 'go test', SMALL], ['Release', 'sign', SIGN]]
        : [['CI', 'test', LNX], ['Release', 'publish', RELEASE], ['Release', 'sign', SIGN]]),
    };
  },
  labelsets: () => {
    const WANT = ['self-hosted', 'general-ci', 'chromium'];
    const STORY = ['self-hosted', 'chromium', 'macOS', 'pr-storybook'], E2E = ['self-hosted', 'chromium', 'e2e'];
    const GENERAL = [...LNX, 'general-ci'], BENCH = [...LNX, 'bench'];
    const org = (machine, name, labels, busy = false, group = 31) => ({ machine, name, scope: 'acme', group, labels, busy });
    const build = n => ({ id: `m_sets0000000000${n + 1}`, display_name: `build-${n}`, host: host(`build-${n}`, 'linux', 'amd64', 'AMD EPYC 9454P', 32, 128) });
    return {
      WANT, LANE_REPO: 'acme/web',
      GROUPS: [
        { owner: 'acme', id: 31, name: 'ci', repos: ['acme/web', 'acme/api'] },
        { owner: 'acme', id: 32, name: 'lab', repos: ['acme/web'] },
      ],
      MACHINES: [
        { id: 'm_sets00000000001', display_name: 'mac-1', host: host('mac-1', 'darwin', 'arm64', 'Apple M2 Pro', 10, 32), latest: { load1: 34.1, load5: 32.7, cpu_pct: 98 } },
        build(1), build(2), build(3),
      ],
      RUNNERS: [
        ...['a1', 'b2', 'c3'].map(x => org(0, `mac-1-${x}`, [...MAC, 'chromium', 'pr-storybook'], true)),
        ...Array.from({ length: 9 }, (_, i) => org(i < 5 ? 1 : 2, `build-${i < 5 ? 1 : 2}-d${i + 1}`, GENERAL)),
        ...['e1', 'e2', 'e3'].map(x => org(3, `build-3-${x}`, [...GENERAL, 'chromium', 'e2e'], true)),
        org(3, 'build-3-f1', BENCH, true, 32),
      ],
      RUNNING: [...[0, 1, 2].map(i => [i, 'acme/web', 'Storybook', `pr-storybook (${i + 1})`, STORY, 7200 + i * 60, 2400 + i * 90]),
        ...[12, 13].map(i => [i, 'acme/web', 'CI', `browser (${i - 11})`, WANT, 1900 + i * 30, 500 + i * 20]),
        [14, 'acme/web', 'CI', 'e2e', E2E, 2100, 640], [15, 'acme/web', 'Nightly', 'bench', BENCH, 900, 890]],
      WAITING: [...Array.from({ length: 7 }, (_, i) => [6300 - i * 420, `pr-storybook (${i + 1})`, STORY]),
        ...Array.from({ length: 14 }, (_, i) => [1980 - i * 90, `e2e (${i + 1})`, E2E]),
        ...Array.from({ length: 54 }, (_, i) => [3120 - i * 50, `browser (${(i % 18) + 1})`, WANT])],
      EPISODES: [[105 * MIN, 0, 75, 9]],
      ROUTING: repo => (repo.toLowerCase() === 'acme/api' ? [['Tests', 'go test', GENERAL]]
        : [['CI', 'browser (1)', WANT], ['CI', 'e2e', E2E], ['Storybook', 'pr-storybook (1)', STORY], ['Nightly', 'bench', BENCH]]),
    };
  },
  mixedidle: () => {
    const WANT = ['chromium', 'macOS', 'pr-storybook'], E2E = ['general-ci', 'chromium', 'macOS'];
    const GENERAL = [...LNX, 'general-ci'], TEST = ['self-hosted', 'general-ci'];
    const org = (machine, name, labels, busy = false, group = 41) => ({ machine, name, scope: 'acme', group, labels, busy });
    const box = (n, name, os = 'linux', arch = 'amd64', cpu = 'AMD EPYC 9454P', more = {}) => ({ id: `m_mixd0000000000${n}`, display_name: name, host: host(name, os, arch, cpu, 16, 64), ...more });
    return {
      WANT, LANE_REPO: 'acme/web',
      GROUPS: [
        { owner: 'acme', id: 41, name: 'ci', repos: ['acme/web', 'acme/api'] },
        { owner: 'acme', id: 42, name: 'release', repos: ['acme/web'] },
      ],
      MACHINES: [
        box(1, 'mac-1', 'darwin', 'arm64', 'Apple M2 Pro', { latest: { load1: 52.3, load5: 50.9, cpu_pct: 99 } }),
        box(2, 'build-1'), box(3, 'build-2'), box(4, 'win-1', 'windows'),
      ],
      RUNNERS: [
        ...['a1', 'b2', 'c3'].map(x => org(0, `mac-1-${x}`, [...MAC, 'general-ci', 'chromium', 'pr-storybook'], true)),
        // Some with chromium: what they lack differs, the platform is the reason.
        ...['d1', 'd2', 'd3', 'd4', 'd5'].map((x, i) => org(1, `build-1-${x}`, i < 2 ? [...GENERAL, 'chromium'] : GENERAL)),
        // Registered without GitHub's default labels.
        ...['e1', 'e2', 'e3'].map(x => org(2, `build-2-${x}`, ['bench'])),
        org(2, 'build-2-f1', GENERAL, true),
        ...['g1', 'g2'].map(x => ({ machine: 3, name: `win-1-${x}`, scope: 'acme/api', labels: ['self-hosted', 'Windows', 'X64', 'pr-storybook'], busy: false })),
        org(3, 'win-1-release', ['self-hosted', 'Windows', 'X64', 'release-windows'], false, 42),
      ],
      RUNNING: [...[0, 1, 2].map(i => [i, 'acme/web', 'Storybook', `pr-storybook (${i + 1})`, WANT, 6900 + i * 60, 1500 + i * 90]),
        [11, 'acme/api', 'Tests', 'go test', TEST, 300, 290]],
      WAITING: [...Array.from({ length: 14 }, (_, i) => [5820 - i * 240, `pr-storybook (${i + 4})`, WANT]), [1500, 'e2e (safari)', E2E]],
      EPISODES: [[97 * MIN, 0, 15, 3]],
      ROUTING: repo => (repo.toLowerCase() === 'acme/api' ? [['Tests', 'go test', TEST]]
        : [['Storybook', 'pr-storybook (1)', WANT], ['CI', 'e2e (safari)', E2E]]),
    };
  },
  orgfleet: () => {
    const WANT = ['self-hosted', 'macOS', 'mac-ci'];
    const SMALL = ['self-hosted', 'linux', 'x64', 'size-s'], GPU = ['self-hosted', 'linux', 'gpu'];
    const BIG = ['self-hosted', 'linux', 'big'], BENCH = ['self-hosted', 'linux', 'bench'];
    const org = (machine, name, group, labels, busy = false) => ({ machine, name, scope: 'acme', group, labels, busy });
    return {
      WANT, LANE_REPO: 'acme/web',
      // Runner groups as GitHub lists them; repos: the watched repos each is
      // verified for.
      GROUPS: [
        { owner: 'acme', id: 21, name: 'ci', repos: ['acme/web', 'acme/api'] },
        { owner: 'acme', id: 22, name: 'lab', repos: [] },
      ],
      MACHINES: [
        { id: 'm_orgf00000000001', display_name: 'mac-1', host: host('mac-1', 'darwin', 'arm64', 'Apple M2 Pro', 10, 32) },
        { id: 'm_orgf00000000002', display_name: 'build-1', host: host('build-1', 'linux', 'amd64', 'AMD EPYC 7B13', 16, 64) },
        { id: 'm_orgf00000000003', display_name: 'build-2', host: host('build-2', 'linux', 'amd64', 'AMD EPYC 9454P', 32, 128) },
        { id: 'm_orgf00000000004', display_name: 'gpu-1', host: host('gpu-1', 'linux', 'amd64', 'AMD EPYC 7B13', 16, 64) },
      ],
      RUNNERS: [
        org(0, 'mac-1-a1', 21, [...MAC, 'mac-ci'], true),
        org(0, 'mac-1-b2', 21, [...MAC, 'mac-ci'], true),
        org(1, 'build-1-c1', 21, [...LNX, 'size-s'], true),
        org(1, 'build-1-c2', 21, [...LNX, 'size-s'], true),
        org(1, 'build-1-c3', 21, [...LNX, 'size-s']),
        org(2, 'build-2-d1', 22, [...LNX, 'big'], true),
        org(2, 'build-2-d2', 22, [...LNX, 'big'], true),
        org(2, 'build-2-e1', 22, [...LNX, 'bench']),
        org(3, 'gpu-1-f1', 22, [...LNX, 'gpu'], true),
        org(3, 'gpu-1-f2', 22, [...LNX, 'gpu']),
      ],
      RUNNING: [[0, 'acme/web', 'CI', 'e2e (safari)', WANT, 1530, 1490], [1, 'acme/web', 'CI', 'unit (macos)', WANT, 905, 880],
        [2, 'acme/web', 'CI', 'lint', SMALL, 210, 205], [3, 'acme/api', 'Tests', 'go test', SMALL, 300, 296],
        [5, 'acme/web', 'CI', 'build', BIG, 1200, 1150], [6, 'acme/web', 'CI', 'build', BIG, 700, 660], [8, 'acme/web', 'CI', 'train', GPU, 2400, 2390]],
      WAITING: [[840, 'e2e (safari)', WANT], [610, 'unit (macos)', WANT], [380, 'e2e (safari)', WANT], [900, 'train', GPU], [330, 'build', BIG]],
      EPISODES: [[5 * HOUR, 4 * HOUR + 40 * MIN, 2, 1], [15 * MIN, 0, 5, 2]],
      ROUTING: repo => (repo.toLowerCase() === 'acme/api' ? [['Tests', 'go test', SMALL]]
        : [['CI', 'e2e (safari)', WANT], ['CI', 'lint', SMALL], ['CI', 'build', BIG], ['CI', 'train', GPU], ['Nightly', 'bench', BENCH]]),
    };
  },
  noagent: () => {
    const SMALL = [...LNX, 'size-s'], MEDIUM = [...LNX, 'size-m'], BENCH = [...LNX, 'bench'];
    const vm = (name, labels, busy) => ({ name, scope: 'acme', group: 21, repos: ['acme/web'], labels, busy });
    return {
      WANT: SMALL, LANE_REPO: 'acme/web',
      GROUPS: [{ owner: 'acme', id: 21, name: 'ci', repos: ['acme/web'] }],
      MACHINES: [
        { id: 'm_noag00000000001', display_name: 'build-1', host: host('build-1', 'linux', 'amd64', 'AMD EPYC 9454P', 32, 128) },
        { id: 'm_noag00000000002', display_name: 'build-2', host: host('build-2', 'linux', 'amd64', 'AMD EPYC 7B13', 16, 64) },
      ],
      RUNNERS: [
        ...['a', 'b', 'c', 'd'].map(x => ({ machine: 0, name: `build-1-${x}`, scope: 'acme', group: 21, labels: SMALL, busy: true })),
        { machine: 1, name: 'build-2-a', scope: 'acme/api', labels: MEDIUM, busy: true },
        { machine: 1, name: 'build-2-b', scope: 'acme', group: 21, labels: BENCH, busy: false },
      ],
      NO_AGENT: { runners: [vm('tmp-1-1', SMALL, true), vm('tmp-1-2', SMALL, true), vm('tmp-1-3', SMALL, true), vm('tmp-bench-1', BENCH, false)], unread: { 'acme/api': 'list_refused' } },
      RUNNING: [[0, 'acme/web', 'CI', 'test (1)', SMALL, 1500, 900], [1, 'acme/web', 'CI', 'test (2)', SMALL, 1480, 890], [2, 'acme/web', 'CI', 'lint', SMALL, 1300, 700],
        [3, 'acme/web', 'CI', 'build', SMALL, 1200, 660], [4, 'acme/api', 'Tests', 'go test', MEDIUM, 800, 780]],
      WAITING: [[1260, 'test (3)', SMALL], [1100, 'test (4)', SMALL], [900, 'test (5)', SMALL], [760, 'lint', SMALL], [700, 'build', SMALL], [400, 'race', MEDIUM, 'acme/api']],
      EPISODES: [[21 * MIN, 0, 6, 0]],
      ROUTING: repo => (repo.toLowerCase() === 'acme/api' ? [['Tests', 'go test', MEDIUM]] : [['CI', 'test (1)', SMALL], ['Nightly', 'bench', BENCH]]),
    };
  },
  idlematch: () => {
    const WANT = ['self-hosted', 'linux', 'big'];
    const GPU = ['self-hosted', 'linux', 'gpu'];
    return {
      WANT, LANE_REPO: 'acme/web',
      MACHINES: [
        { id: 'm_idle00000000001', display_name: 'big-1', host: host('big-1', 'linux', 'amd64', 'AMD EPYC 9454P', 32, 128) },
        { id: 'm_idle00000000002', display_name: 'build-1', host: host('build-1', 'linux', 'amd64', 'AMD EPYC 7B13', 8, 16) },
        { id: 'm_idle00000000003', display_name: 'build-2', host: host('build-2', 'linux', 'amd64', 'AMD EPYC 7B13', 8, 16) },
      ],
      RUNNERS: [
        { machine: 0, name: 'big-1-a1', scope: 'acme/web', labels: [...LNX, 'big'], busy: true },
        { machine: 0, name: 'big-1-b2', scope: 'acme/web', labels: [...LNX, 'big'], busy: false },
        { machine: 1, name: 'build-1-c1', scope: 'acme/web', labels: [...LNX, 'size-s'], busy: false },
        { machine: 2, name: 'build-2-d1', scope: 'acme/api', labels: [...LNX], busy: true },
      ],
      RUNNING: [[0, 'acme/web', 'CI', 'e2e', WANT, 640, 610], [3, 'acme/api', 'Tests', 'go test', LNX, 300, 295]],
      // Per waiting job: seconds ago, name, labels and repo (acme/web).
      WAITING: [[840, 'build', WANT], [260, 'lint', ['self-hosted', 'linux', 'size-s'], 'acme/api'], [200, 'train', GPU], [150, 'changes', []], [90, 'lint', []]],
      EPISODES: [[14 * MIN, 0, 5, 1]],
      ROUTING: repo => (repo.toLowerCase() === 'acme/api' ? [['Tests', 'go test', LNX]]
        : [['CI', 'build', WANT], ['CI', 'unit', ['self-hosted', 'linux', 'size-s']]]),
    };
  },
  orgbusy: () => {
    const WANT = ['self-hosted', 'gpu'];
    const web = (machine, name, labels, busy = false) => ({ machine, name, scope: 'acme/web', labels, busy });
    return {
      WANT, LANE_REPO: 'acme/web', WAITING_NAMES: ['gpu-test'],
      MACHINES: [
        { id: 'm_orgb00000000001', display_name: 'build-1', host: host('build-1', 'linux', 'amd64', 'AMD EPYC 7B13', 8, 32) },
        { id: 'm_orgb00000000002', display_name: 'build-2', host: host('build-2', 'linux', 'amd64', 'AMD EPYC 7B13', 16, 64) },
        { id: 'm_orgb00000000003', display_name: 'mac-1', host: host('mac-1', 'darwin', 'arm64', 'Apple M2', 8, 16) },
        { id: 'm_orgb00000000004', display_name: 'release-1', host: host('release-1', 'linux', 'amd64', 'AMD EPYC 7B13', 4, 8) },
        { id: 'm_orgb00000000005', display_name: 'win-1', host: host('win-1', 'windows', 'amd64', 'AMD EPYC 7B13', 4, 16) },
      ],
      RUNNERS: [
        { machine: 0, name: 'build-1-gpu', scope: 'acme', labels: [...LNX, 'gpu'], busy: true },
        ...[1, 2, 3, 4, 5].map(i => web(1, `build-2-c${i}`, LNX)),
        web(2, 'mac-1-a1', MAC),
        web(3, 'release-1-r1', [...LNX, 'acme-release']),
        // A flattened service scope the server could not resolve: no scope.
        { machine: 4, name: 'win-1-a1', scope: '', labels: ['self-hosted', 'Windows', 'X64'], busy: false },
      ],
      RUNNING: [[0, 'acme/web', 'CI', 'gpu-test', WANT, 1300, 1250]],
      WAITING_AGES_S: [760, 410],
      EPISODES: [[15 * MIN, 0, 2, 8]],
      ROUTING: () => [['CI', 'gpu-test', WANT]],
    };
  },
  labels: () => {
    const WANT = ['self-hosted', 'linux', 'x64', 'large'];
    return {
      WANT, LANE_REPO: 'acme/web',
      MACHINES: [
        { id: 'm_lbls00000000001', display_name: 'big-1', host: host('big-1', 'linux', 'amd64', 'AMD EPYC 9454P', 32, 128) },
        { id: 'm_lbls00000000002', display_name: 'build-1', host: host('build-1', 'linux', 'amd64', 'AMD EPYC 7B13', 4, 16) },
        { id: 'm_lbls00000000003', display_name: 'ready-1', host: host('ready-1', 'linux', 'amd64', 'AMD EPYC 7B13', 4, 16),
          orders: { 'acme/web': ['ci', 'overflow-ci'] } },
      ],
      RUNNERS: [
        { machine: 0, name: 'big-1-a1', scope: 'acme/web', labels: [...LNX, 'large'], busy: true },
        { machine: 0, name: 'big-1-b2', scope: 'acme/web', labels: [...LNX, 'large'], busy: true },
        { machine: 1, name: 'build-1-c1', scope: 'acme/web', labels: [...LNX, 'size-s'], busy: false, managed: false },
        { machine: 1, name: 'build-1-c2', scope: 'acme/web', labels: [...LNX, 'size-s'], busy: false, managed: false },
        { machine: 1, name: 'build-1-c3', scope: 'acme/web', labels: [...LNX, 'size-s'], busy: false, managed: false },
      ],
      RUNNING: [[0, 'acme/web', 'CI', 'e2e', WANT, 1300, 1250], [1, 'acme/web', 'CI', 'build', WANT, 900, 870]],
      WAITING_AGES_S: [840, 610, 380, 120],
      EPISODES: [[5 * HOUR, 4 * HOUR + 40 * MIN, 2, 3], [15 * MIN, 0, 4, 3]],
      WAITING_NAMES: ['e2e', 'build'],
      ROUTING: () => [['CI', 'e2e', WANT], ['CI', 'build', WANT]],
    };
  },
  waiting: () => {
    const WANT = ['self-hosted', 'macos', 'mac-ci'];
    return {
      WANT, LANE_REPO: 'acme/web',
      MACHINES: [
        { id: 'm_wait00000000001', display_name: 'mac-1', host: host('mac-1', 'darwin', 'arm64', 'Apple M2 Pro', 10, 32) },
        { id: 'm_wait00000000002', display_name: 'release-1', host: host('release-1', 'darwin', 'arm64', 'Apple M2', 8, 16) },
        { id: 'm_wait00000000003', display_name: 'build-1', host: host('build-1', 'linux', 'amd64', 'AMD EPYC 7B13', 8, 16) },
        { id: 'm_wait00000000004', display_name: 'build-2', host: host('build-2', 'linux', 'amd64', 'AMD EPYC 7B13', 8, 16) },
        { id: 'm_wait00000000005', display_name: 'laptop-1', host: host('laptop-1', 'darwin', 'arm64', 'Apple M3', 8, 24) },
      ],
      RUNNERS: [
        { machine: 0, name: 'mac-1-a1', scope: 'acme/web', labels: [...MAC, 'mac-ci'], busy: true },
        { machine: 0, name: 'mac-1-b2', scope: 'acme/web', labels: [...MAC, 'mac-ci'], busy: true },
        { machine: 1, name: 'release-1-r1', scope: 'acme/web', labels: [...MAC, 'acme-release'], busy: false },
        { machine: 2, name: 'build-1-c3', scope: 'acme/web', labels: [...LNX], busy: false },
        { machine: 2, name: 'build-1-d4', scope: 'acme/web', labels: [...LNX], busy: false },
        { machine: 3, name: 'build-2-e5', scope: 'acme/api', labels: [...LNX], busy: true },
        { machine: 3, name: 'build-2-f6', scope: 'acme/api', labels: [...LNX], busy: true },
        { machine: 4, name: 'laptop-1-g7', scope: 'acme/web', labels: [...MAC], busy: false },
      ],
      // [runner index, repo, workflow, name, labels, created ago s, started ago s]
      RUNNING: [[0, 'acme/web', 'CI', 'e2e (safari)', WANT, 1530, 1490], [1, 'acme/web', 'CI', 'unit (macos)', WANT, 905, 880],
        [5, 'acme/api', 'Tests', 'go test', LNX, 400, 395], [6, 'acme/api', 'Tests', 'race', LNX, 400, 392]],
      // Waiting: oldest 11m 58s, then one every two minutes or so.
      WAITING_AGES_S: [718, 590, 455, 330, 205, 70],
      EPISODES: [
        [16 * HOUR, 15.5 * HOUR, 3, 4],
        [11 * HOUR + 20 * MIN, 10 * HOUR + 35 * MIN, 5, 4],
        [6 * HOUR, 5 * HOUR + 50 * MIN, 2, 3],
        [2 * HOUR + 40 * MIN, 2 * HOUR, 4, 4],
        [12 * MIN, 0, 6, 4],
      ],
      ROUTING: repo => (repo.toLowerCase() === 'acme/api'
        ? [['Tests', 'go test', LNX], ['Tests', 'race', LNX]]
        : [['CI', 'e2e (safari)', WANT], ['CI', 'unit (macos)', WANT], ['Release', 'publish', [...MAC, 'acme-release']]]),
    };
  },
  saturated: () => {
    const WANT = ['self-hosted', 'macOS', 'mac-ci'];
    // mac-1: 94% disk, 15.9 of 16 GiB, 35 GiB of swap: disk_full and memory_swap.
    const hot = { disk_total: 500 * GiB, disk_used: 470 * GiB, mem_used: Math.round(15.9 * GiB), swap_used: 35 * GiB, load1: 4.5, load5: 4.2, cpu_pct: 71 };
    return {
      WANT, LANE_REPO: 'acme/web',
      MACHINES: [
        { id: 'm_satd00000000001', display_name: 'mac-1', host: host('mac-1', 'darwin', 'arm64', 'Apple M2', 8, 16), latest: hot },
        { id: 'm_satd00000000002', display_name: 'build-1', host: host('build-1', 'linux', 'arm64', 'Ampere Altra', 8, 16) },
        { id: 'm_satd00000000003', display_name: 'build-2', host: host('build-2', 'linux', 'amd64', 'AMD EPYC 7B13', 8, 16) },
        { id: 'm_satd00000000004', display_name: 'laptop-1', host: host('laptop-1', 'darwin', 'arm64', 'Apple M3', 8, 24) },
        { id: 'm_satd00000000005', display_name: 'release-1', host: host('release-1', 'linux', 'amd64', 'AMD EPYC 7B13', 4, 8) },
        { id: 'm_satd00000000006', display_name: 'release-2', host: host('release-2', 'darwin', 'arm64', 'Apple M2', 8, 16) },
      ],
      RUNNERS: [
        { machine: 0, name: 'mac-1-a1', scope: 'acme/web', labels: [...MAC, 'mac-ci'], busy: true },
        { machine: 0, name: 'mac-1-b2', scope: 'acme/web', labels: [...MAC, 'mac-ci'], busy: true },
        { machine: 1, name: 'build-1-c1', scope: 'acme/api', labels: [...ARM], busy: false },
        { machine: 1, name: 'build-1-c2', scope: 'acme/api', labels: [...ARM], busy: false },
        { machine: 1, name: 'build-1-c3', scope: 'acme/api', labels: [...ARM], busy: false },
        { machine: 1, name: 'build-1-c4', scope: 'acme/api', labels: [...ARM], busy: false },
        { machine: 2, name: 'build-2-d1', scope: 'acme/api', labels: [...LNX], busy: true },
        { machine: 3, name: 'laptop-1-e1', scope: 'acme/web', labels: [...MAC], busy: false },
        { machine: 3, name: 'laptop-1-e2', scope: 'acme/web', labels: [...MAC], busy: false },
        { machine: 4, name: 'release-1-r1', scope: 'acme/web', labels: [...LNX, 'acme-release'], busy: false },
        { machine: 5, name: 'release-2-r2', scope: 'acme/web', labels: [...MAC, 'mac-release'], busy: false },
      ],
      RUNNING: [[0, 'acme/web', 'CI', 'e2e (safari)', WANT, 3900, 2980], [1, 'acme/web', 'CI', 'unit (macos)', WANT, 3600, 2950],
        [6, 'acme/api', 'Tests', 'go test', LNX, 300, 295]],
      // Seven waiting, the oldest 49 minutes.
      WAITING_AGES_S: [2940, 2700, 2410, 2100, 1500, 820, 240],
      EPISODES: [
        [20 * HOUR, 19.4 * HOUR, 4, 8],
        [9 * HOUR, 8 * HOUR + 10 * MIN, 5, 8],
        [55 * MIN, 0, 7, 8],
      ],
      ROUTING: repo => (repo.toLowerCase() === 'acme/api'
        ? [['Tests', 'go test', LNX], ['Tests', 'arm build', ARM]]
        : [['CI', 'e2e (safari)', WANT], ['CI', 'unit (macos)', WANT], ['Release', 'publish', [...LNX, 'acme-release']]]),
      // #188 on the same machine: disk 94% (warning), memory full and
      // swapping for 6 h (critical), jobs 3.2× their usual time.
      ALERTS: now => [
        { kind: 'memory_pressure', severity: 'critical', machine_id: 'm_satd00000000001', machine: 'mac-1', since: iso(now - 6 * HOUR),
          last_at: iso(now - 4 * S), mem_pct: 99.4, swap_used: 35 * GiB, hint: 'Run fewer runners or add memory.' },
        { kind: 'disk_full', severity: 'warning', machine_id: 'm_satd00000000001', machine: 'mac-1', since: iso(now - 3 * DAY),
          last_at: iso(now - 4 * S), disk_pct: 94, disk_free: 30 * GiB, hint: 'Free space or clear runner work dirs.' },
        { kind: 'jobs_slow', severity: 'warning', machine_id: 'm_satd00000000001', machine: 'mac-1', p50_s: 960, baseline_p50_s: 300,
          jobs: 14, baseline_jobs: 210, factor: 3.2, hint: 'Check disk, swap and load on this machine.' },
      ],
    };
  },
};

let FX, MACHINES, RUNNERS, LIVE, EPISODES, WANT, current = '';

// useFixture: the data for mode (waiting or saturated); a no-op when it
// is already the current one.
// suggestionFor is the oldest waiting group's consent suggestion naming
// machine id, with its repo (the server's waitPicture.consent).
export function suggestionFor(w, id) {
  for (const g of (w && w.groups) || []) {
    const c = (g.consent || []).find(x => x.machine_id === id);
    if (c) return { ...c, repo: g.repo };
  }
  return null;
}

// withSuggestion: runner_orders whose command, repo and role are the
// suggestion's (the server's consentInfo.of).
export function withSuggestion(o, sug) {
  if (!sug) return o;
  const out = { ...o, repo: sug.repo, role: sug.role, allow_command: sug.command || '' };
  if (sug.reason === 'roles_full') { out.roles_full = true; out.allow_command = ''; }
  return out;
}

// addConsent fills WaitingGroup.consent (#192) as the server does: idle
// online hosts of the asked platform, with no reserved runner and no
// pressure, not already matching, whose orders ({repo: roles}, null when
// off) don't allow the group's repo and role yet.
// hosts: [{ machine_id, machine, os, arch, idle, reserved, pressure, orders }]
export function addConsent(w, hosts) {
  const eqi = (a, b) => String(a).toLowerCase() === String(b).toLowerCase();
  for (const g of (w && w.groups) || []) {
    if (!g.ask || (g.ask.labels || []).length > 1 || !['no_match', 'org_only', 'runner_labels_unknown', 'busy', 'saturated'].includes(g.cause)) continue;
    // Never for release jobs: a reserved runner matches, or a label is a release word.
    if ((g.reserved_possible || []).some(x => x.runners > (x.labels_unknown || 0)) || (g.matching || []).some(x => x.reserved) || g.labels.some(l => releaseLane(l))) continue;
    const owner = g.repo.split('/')[0];
    const role = (g.ask.labels || [])[0];
    if (!suggestedSize(role)) continue;
    const out = [];
    for (const m of hosts) {
      if (!m.idle || m.reserved || (m.pressure || []).length || (g.matching || []).some(x => x.machine_id === m.machine_id)) continue;
      if (eqi(m.os, 'Windows')) continue; // never a Windows machine: it has no command (SPEC.md §3.6)
      // Only machines whose runners are all repo runners of the same owner.
      if ((m.scopes || []).some(s => !/^[^/]+\/[^/]+$/.test(s) || s.split('/')[0].toLowerCase() !== owner.toLowerCase())) continue;
      if ((g.ask.os && !eqi(g.ask.os, m.os)) || (g.ask.arch && !eqi(g.ask.arch, m.arch))) continue;
      const allowed = m.orders && m.orders[g.repo];
      const reason = !m.orders ? 'provision_off' : !allowed ? 'repo_not_allowed' : !allowed.includes(role) ? 'role_not_allowed' : '';
      if (!reason) continue;
      const roles = reason === 'role_not_allowed' ? [...allowed, role] : [role];
      if (!roles.every(suggestedSize)) continue;
      out.push({ machine_id: m.machine_id, machine: m.machine, reason, role, command: `sudo agentsmith agent provision allow ${g.repo} --labels ${roles.join(',')}` });
    }
    if (out.length) g.consent = out;
  }
  return w;
}

export function useFixture(mode) {
  const name = mode === PAUSED_MODE ? 'paused' : mode === FINISHED_MODE ? 'finished' : mode === BACKLOG_MODE ? 'backlog' : mode === ROTATION_MODE ? 'rotation' : mode === QUEUE_STALE_MODE ? 'queuestale' : mode === QUEUE_PENDING_MODE ? 'queuepending' : mode === QUEUE_UNREAD_MODE ? 'queueunread' : mode === SATURATED_MODE ? 'saturated' : mode === LABELS_MODE || mode === BURST_MODE ? 'labels' : mode === ORG_BUSY_MODE ? 'orgbusy' : mode === IDLE_MATCH_MODE ? 'idlematch' : mode === ORG_FLEET_MODE ? 'orgfleet' : mode === UNKNOWN_LABELS_MODE ? 'unknownlabels' : mode === NO_AGENT_MODE ? 'noagent' : mode === LABEL_SETS_MODE ? 'labelsets' : mode === MIXED_IDLE_MODE ? 'mixedidle' : 'waiting';
  if (current === name) return;
  current = name;
  FX = FIXTURES[name]();
  ({ MACHINES, RUNNERS, EPISODES, WANT } = FX);
  for (const r of RUNNERS) if (r.group) r.repos = groupOf(r).repos;
  LIVE = [
    ...FX.RUNNING.map(([ri, repo, wf, n, labels, c, st]) => job(repo, wf, n, labels, c, st, RUNNERS[ri])),
    ...(FX.WAITING || []).map(([age, n, labels, repo = 'acme/web']) => job(repo, 'CI', n, labels, age, null)),
    ...(FX.WAITING_AGES_S || []).map((age, i) => job('acme/web', 'CI', FX.WAITING_NAMES ? FX.WAITING_NAMES[i % FX.WAITING_NAMES.length] : i % 2 ? 'unit (macos)' : 'e2e (safari)', WANT, age, null)),
  ];
  for (const [i, ago] of FX.FINISHED || []) LIVE[i].probably_finished_at = iso(T0 - ago * S);
  if (FX.PENDING) for (const j of LIVE.slice(-FX.PENDING)) j.status = 'pending';
  if (FX.EARLIER) {
    const early = [...LIVE.slice(0, FX.RUNNING.length).slice(-FX.EARLIER.running), ...LIVE.slice(-FX.EARLIER.waiting)];
    for (const j of early) j.confirmed_at = iso(T0 - FX.EARLIER.ago);
  }
}

const groupOf = r => (FX.GROUPS || []).find(g => g.id === r.group);
const runnerId = r => 2000 + RUNNERS.indexOf(r);

// The fixture's runner groups, with their members' GitHub runner ids.
// When that membership was last verified: the paused fixture's last sync.
export const waitingGroupsAsOf = () => iso(PAUSED_SINCE);
export const waitingGroupsStatus = () => (FX.STALE_GROUPS ? 'stale' : 'available');
export function waitingRunnerGroups() {
  return (FX.GROUPS || []).map(g => ({ ...g, members: RUNNERS.filter(r => groupOf(r) === g).map(runnerId) }));
}

let jobSeq = 44100000000;
function job(repo, workflow, name, labels, createdAgoS, startedAgoS, runner) {
  const id = jobSeq++;
  const out = {
    id, run_id: 13300000000 + (id % 1000), repo, workflow, name, branch: 'feat/login-form', event: 'pull_request', head_sha: 'a1b2c3d4e5f6a7b8c9d0e1f2a3b4c5d6e7f8a9b0',
    status: 'queued', created_at: iso(T0 - createdAgoS * S), started_at: null, completed_at: null, queue_s: null, duration_s: null,
    runner_id: null, labels, html_url: `https://github.com/${repo}/actions/runs/${13300000000 + (id % 1000)}/job/${id}`,
  };
  if (startedAgoS !== null) {
    const m = MACHINES[runner.machine];
    Object.assign(out, {
      status: 'in_progress', started_at: iso(T0 - startedAgoS * S), queue_s: createdAgoS - startedAgoS, runner_name: runner.name,
      runner_id: runnerId(runner), runner_group: runner.group ? groupOf(runner).name : 'Default', ran_on: 'fleet', provider: 'fleet', machine_id: m.id, machine_name: m.display_name,
    });
  }
  return out;
}

// only: a project filter (a Set of repos) or null. Only its jobs wait; every
// runner is still classified against them (reserved stays fleet-wide).
const inFilter = (only, repo) => !only || only.has(repo.toLowerCase());

// The runners a runner filter selects (the server's runnersInScope), or null
// without one. filter: { labels: [label], groups: Set of "owner:id" }, lower
// case. A runner whose labels are not known counts for its proven ones.
export function selectedRunners(filter, only, runners = RUNNERS, group = groupOf) {
  if (!filter || (!filter.labels.length && !filter.groups.size)) return null;
  return runners.filter(r => {
    const g = group(r), viaGroup = !!g && (!only || g.repos.some(x => only.has(x)));
    if (filter.groups.size ? !(g && filter.groups.has(`${g.owner}:${g.id}`) && viaGroup) : !viaGroup && !inFilter(only, r.scope || '')) return false;
    return hasAll(r.labels || r.github_labels || [], filter.labels);
  });
}

// The fixture's runners without an agent, for Capacity and the mock's dry run.
const listingAt = now => (FX && FX.NO_AGENT ? { ...FX.NO_AGENT, as_of: iso(now - 3 * MIN) } : undefined);
export const waitingNoAgent = () => (listingAt(Date.now()) || NO_LISTING).runners;
export const waitingListing = listingAt;

// The server's fleetListing.named: them by name, as the page's filters select.
function noAgentNamed(now, only, filter) {
  const listing = listingAt(now);
  if (!listing || !filter) return {};
  const { labels, groups } = filter;
  const items = listing.runners.filter(r => hasAll(r.labels, labels) && (!only || [...only].some(repo => access(r, repo) === 'able'))
    && (!groups.size || groups.has(`${r.scope}:${r.group}`))).map(({ name, scope, labels: l, busy }) => ({ name, scope, labels: l, busy }));
  // A group's runners are only on its org's list.
  const orgs = [...groups].map(k => k.split(':')[0]);
  const unread = Object.fromEntries(Object.entries(listing.unread).filter(([scope]) => !orgs.length || orgs.includes(scope)));
  return { no_agent: { items, ...noAgentRead({ ...listing, unread }, only ? [...only] : Object.keys(JOBS)) } };
}

// scope: a runner filter's runners, or null. The same jobs are then matched
// against those only (the server's waitPicture.scoped).
function picture(now, only = null, scope = null, history = null) {
  const view = list => list.map(r => {
    const m = MACHINES[r.machine];
    return { machine_id: m.id, machine: m.display_name, os: osWord(m.host.os), arch: archWord(m.host.arch), scope: r.scope, labels: r.labels, unknown: r.unknown, busy: r.busy, repos: r.repos,
      pressure: machinePressure(m.host, latestOf(m, r.busy)) };
  });
  const jobs = LIVE.filter(j => j.status === 'queued' && inFilter(only, j.repo)).map(j => ({ repo: j.repo, labels: j.labels, created: Date.parse(j.created_at) }));
  const listing = listingAt(now);
  const runners = view(RUNNERS), pic = classify(runners, jobs, now, listing);
  pic.waiting = staleWaiting(pic.waiting, fixtureGitHub(now));
  // Window demand: each repo's jobs, spread over what its workflows ask for.
  const demand = history || Object.keys(JOBS).filter(repo => inFilter(only, repo)).flatMap(repo => {
    const rows = FX.ROUTING(repo);
    return rows.map(([, , labels]) => ({ repo, labels, n: Math.round(JOBS[repo].count / rows.length) }));
  });
  // Under a runner filter they are not among the selected runners.
  pic.capability = capabilities(scope ? view(scope) : runners, jobs, demand, scope ? undefined : listing);
  addConsent(pic.waiting, MACHINES.map(m => {
    const rs = RUNNERS.filter(r => MACHINES[r.machine] === m);
    return { machine_id: m.id, machine: m.display_name, os: osWord(m.host.os), arch: archWord(m.host.arch), idle: !rs.some(r => r.busy), scopes: rs.map(r => r.scope || ''),
      reserved: rs.some(r => r.labels.some(l => /(^|[-_.])releases?($|[-_.])/i.test(l))), pressure: machinePressure(m.host, latestOf(m, false)).pressure, orders: m.orders || null };
  }));
  if (!scope) return pic;
  const own = classify(view(scope), jobs, now), all = pic.capability.capability;
  const { stale, as_of } = pic.waiting;
  const waiting = { ...own.waiting, ...(stale ? { stale, as_of } : {}), scoped: true, groups: own.waiting.groups.map((g, i) => {
    const fleet = pic.waiting.groups[i], outside = fleet.eligible - g.eligible;
    return { ...(stale ? { stale } : {}), ...g, ...(outside ? { eligible_outside: outside } : {}),
      outside: { eligible_no_agent: fleet.eligible_no_agent || 0, possible: fleet.possible - g.possible, list_unknown: !!((fleet.no_agent_unknown || []).length || (fleet.no_agent_stale && fleet.no_agent_as_of)) }, ...(fleet.consent ? { consent: fleet.consent } : {}) };
  }) };
  const capability = all.filter(c => c.waiting || c.runners || c.possible), left = all.length - capability.length;
  return { ...own, waiting, capability: { ...pic.capability, capability, ...(left ? { capability_unmatched: left } : {}) } };
}

const WIN = { '1h': 3600, '24h': 86400, '7d': 7 * 86400 };
const STEP = { '1h': 60, '24h': 300, '7d': 3600 };
const QUEUE_SINCE = T0 - 18 * HOUR;

// Both Overview charts end at the last whole second or at the selected
// upper bound. Neither edge extends to an aligned minute or hour.
export function overviewBins(win, now, custom) {
  const to = custom ? custom.to : Math.floor(now / S) * S;
  const from = custom ? custom.sampleFrom : to - WIN[win] * S;
  const step = (custom ? custom.range.step_s : STEP[win]) * S;
  const bins = [];
  for (let t = from; t < to; t += step) bins.push([t, Math.min(t + step, to)]);
  return bins;
}

// Stretches where jobs waited (FX.EPISODES): [start ago, end ago, most
// waiting, idle that couldn't take them], newest last; the last one is now.

// Every waiting stretch is acme/web's: a filter without it has none, while
// the can't-take band (a runner band) stays fleet-wide.
function series(bins, now, only, history) {
  const lane = inFilter(only, FX.LANE_REPO);
  // Episodes are relative to fixture load. Zooming must not move an
  // episode from the present to the right edge of a historical selection.
  const origin = history ? T0 : now;
  const queue = history && FX.QUEUE?.(T0);
  const until = queue?.stale ? Date.parse(queue.read_at) : FX.PAUSED ? PAUSED_SINCE : now;
  const pts = [];
  for (const [bt, b1] of bins) {
    const x = bt / HOUR;
    // Busy 2–4 of 8: the chart's headroom the waiting jobs can't use.
    const busy = Math.round((3 + Math.sin(x * 0.9) * 0.8 + Math.sin(x * 2.3) * 0.4) * 100) / 100;
    const p = { t: iso(bt), jobs_started: Math.max(0, Math.round(2 + Math.sin(x * 1.7) * 2)), busy_runners: busy, online_runners: RUNNERS.length, cpu_pct: Math.round(busy * 9 + 8), outside_busy_runners: 0 };
    if (history) Object.assign(p, history.activity(bt, b1));
    // No queue sample while sync is paused: no data, never 0.
    if (b1 <= QUEUE_SINCE || bt >= until) Object.assign(p, { waiting_jobs: null, waiting_oldest_s: null, idle_cant_take: null });
    else {
      let n = 0, oldest = 0, cant = 0;
      const last = Math.min(b1, until);
      const read = history ? origin + Math.floor((last - 1 - origin) / MIN) * MIN : last;
      for (const [s, e, most, idle] of EPISODES) {
        const s0 = origin - s, e0 = origin - e;
        const end = Math.min(read, e0);
        if (bt < e0 && end > Math.max(s0, QUEUE_SINCE)) {
          // Rises to the most at the end of the stretch.
          const frac = Math.min(1, (end - s0) / (history ? e0 - s0 : Math.max(b1 - bt, e0 - s0)));
          n = Math.max(n, Math.max(1, Math.round(most * frac)));
          oldest = Math.max(oldest, Math.round((end - s0) / S));
          cant = Math.max(cant, idle);
        }
      }
      if (n) p.busy_runners = 4;
      Object.assign(p, { waiting_jobs: lane ? n : 0, waiting_oldest_s: lane ? oldest : 0, idle_cant_take: cant });
    }
    pts.push(p);
  }
  return pts;
}

// The job tiles per repo, so they follow ?repos= like the server's.
const JOBS = {
  'acme/web': { count: 150, failed: 7, cancelled: 2, duration_jobs: 150, success_pct: 95.3, minutes: 1390, queue_p5_s: 3, queue_p10_s: 5, queue_p50_s: 34, queue_p95_s: 610, queue_p99_s: 1180, queue_mean_s: 142, duration_p5_s: 48, duration_p10_s: 75, duration_p50_s: 340, duration_p95_s: 1120, duration_p99_s: 1640, duration_mean_s: 556, queue_jobs: 150, queue_over_5m: 14, queue_over_5m_pct: 9.3, duration_max_s: 2210, cancelled_waiting: { count: 0, superseded: 0, not_superseded: 0 } },
  'acme/api': { count: 62, failed: 1, cancelled: 1, duration_jobs: 62, success_pct: 98.4, minutes: 450, queue_p5_s: 2, queue_p10_s: 3, queue_p50_s: 6, queue_p95_s: 40, queue_p99_s: 95, queue_mean_s: 12, duration_p5_s: 40, duration_p10_s: 62, duration_p50_s: 250, duration_p95_s: 640, duration_p99_s: 910, duration_mean_s: 435, queue_jobs: 62, queue_over_5m: 0, queue_over_5m_pct: 0, duration_max_s: 1180, cancelled_waiting: { count: 0, superseded: 0, not_superseded: 0 } },
};
const ALL_JOBS = { count: 212, failed: 8, cancelled: 3, duration_jobs: 212, success_pct: 96.2, minutes: 1840, queue_p5_s: 2, queue_p10_s: 4, queue_p50_s: 21, queue_p95_s: 540, queue_p99_s: 1150, queue_mean_s: 104, duration_p5_s: 44, duration_p10_s: 70, duration_p50_s: 310, duration_p95_s: 1120, duration_p99_s: 1640, duration_mean_s: 521, queue_jobs: 212, queue_over_5m: 14, queue_over_5m_pct: 6.6, duration_max_s: 2210, cancelled_waiting: { count: 0, superseded: 0, not_superseded: 0 } };
function jobsFor(only) {
  if (!only) return ALL_JOBS;
  const picked = Object.keys(JOBS).filter(r => only.has(r));
  if (picked.length === Object.keys(JOBS).length) return ALL_JOBS;
  if (picked.length === 1) return JOBS[picked[0]];
  return { count: 0, failed: 0, cancelled: 0, duration_jobs: 0, success_pct: null, minutes: 0, queue_p5_s: null, queue_p10_s: null, queue_p50_s: null, queue_p95_s: null, queue_p99_s: null, queue_mean_s: null, duration_p5_s: null, duration_p10_s: null, duration_p50_s: null, duration_p95_s: null, duration_p99_s: null, duration_mean_s: null, queue_jobs: 0, queue_over_5m: 0, queue_over_5m_pct: null, duration_max_s: null, cancelled_waiting: { count: 0, superseded: 0, not_superseded: 0 } };
}

// The fixture's job history starts 9 days ago (SPEC.md §7 "Job history
// starts"): longer windows show the note and gaps before it.
const HISTORY_MS = 9 * DAY;
export const waitingHistoryStart = now => iso(now - HISTORY_MS);

// Overview.queue_trend for the fixture, for windows of 14 days and more
// (winMs): one entry per UTC day, gaps before job history starts, steady
// days after it around the fixture's own percentiles (deterministic).
export function waitingTrend(winMs, now, only = null) {
  if (winMs < 14 * DAY) return [];
  const j = jobsFor(only);
  const dayOf = t => { const d = new Date(t); return Date.UTC(d.getUTCFullYear(), d.getUTCMonth(), d.getUTCDate()); };
  const from = now - winMs, first = dayOf(from), last = dayOf(now), start = now - HISTORY_MS;
  const out = [];
  for (let t = first; t <= last; t += DAY) {
    const live = j.count > 0 && t + DAY > start;
    const f = 0.8 + ((Math.floor(t / DAY) * 37) % 9) / 20; // 0.8 to 1.2, the same for a day at any window
    const n = live ? Math.max(1, Math.round((j.count / 9) * f)) : 0;
    const day = { day: new Date(t).toISOString().slice(0, 10), jobs_started: n, n,
      p50_s: live ? Math.round(j.queue_p50_s * f) : null, p95_s: live ? Math.round(j.queue_p95_s * f) : null, p99_s: live ? Math.round(j.queue_p99_s * f) : null };
    if ((t === first && t < from) || t === last) day.partial = true;
    out.push(day);
  }
  return out;
}

// Overview.runner_scope for a runner filter's runners (scope).
export function runnerScope(filter, scope, runners = RUNNERS, groups = FX.GROUPS || []) {
  const hosts = new Set(scope.map(r => r.machine));
  return {
    labels: [...filter.labels].sort(),
    groups: [...filter.groups].sort().map(key => {
      const [owner, id] = key.split(':'), g = groups.find(x => x.owner === owner && x.id === Number(id));
      return { key, owner, id: Number(id), name: g ? g.name : '' };
    }),
    ...(filter.groups.size ? { groups_status: 'available' } : {}),
    scoped: true,
    shared_machines: [...hosts].filter(m => runners.some(r => r.machine === m && !scope.includes(r))).length,
  };
}

// filter: the request's runner filter (selectedRunners), or null.
export function waitingOverview(win, now, only = null, filter = null, custom = null, readHistory) {
  const open = LIVE.filter(j => inFilter(only, j.repo)).sort((a, b) => b.created_at.localeCompare(a.created_at));
  const history = custom && readHistory(open);
  const scope = selectedRunners(filter, only), pic = picture(now, only, scope, history?.fleet), runners = scope || RUNNERS;
  const online = runners.length, busy = runners.filter(r => r.busy).length;
  const hosts = scope ? new Set(scope.map(r => r.machine)).size : MACHINES.length;
  // Past buckets clipped to the runners in scope; can't take is fleet-wide only.
  const bins = overviewBins(win, now, custom);
  const points = series(bins, now, only, history).map(p => (!scope ? p : { ...p, online_runners: online ? Math.min(p.online_runners, online) : null,
    busy_runners: online ? Math.min(p.busy_runners, online) : null, cpu_pct: online ? p.cpu_pct : null, idle_cant_take: null }));
  const sampled = custom && online && points.length;
  const used = sampled && points.reduce((sum, p, i) => sum + p.busy_runners * (bins[i][1] - bins[i][0]), 0);
  return {
    window: win,
    ...(scope ? { runner_scope: runnerScope(filter, scope) } : {}),
    machines: { total: hosts, online: hosts, busy: new Set(runners.filter(r => r.busy).map(r => r.machine)).size, offline: 0, draining: 0 },
    runners: { total: online, online, busy, offline: 0, draining: 0, reserved: pic.reserved },
    jobs: jobsFor(only),
    utilization_pct: 41, coverage_pct: 100, hosted_minutes: 0, other_minutes: 0, providers: [],
    running: open.slice(0, LIVE_CAP), live: openTotals(open),
    recent: [],
    ...(custom && { range: custom.range, ...history.fields, coverage_pct: sampled ? 100 : 0,
      utilization_pct: sampled ? Math.round(1000 * used / (online * (custom.to - custom.sampleFrom))) / 10 : null }),
    timeseries: points,
    github: fixtureGitHub(now),
    agents: { behind: 0, ahead: 0, rejected: 0 },
    draining: [],
    exposed: [],
    setup: { github: true, machine: true, runners: true, job: true, provision_allowed: true, done: true },
    waiting: pic.waiting,
    ...pic.capability,
    machine_alerts: FX.ALERTS ? FX.ALERTS(now) : [],
  };
}

// The machine's latest sample: its fixture's, else calm (busier when busy).
function latestOf(m, busy) {
  const l = { cpu_pct: busy ? 62 : 6, load1: busy ? 5.1 : 0.4, load5: busy ? 4 : 0.3, mem_used: Math.round(m.host.mem_total * 0.45), swap_used: 0, disk_total: 400 * GiB, disk_used: 150 * GiB };
  return { ...l, ...(m.latest || {}) };
}

// An hourly series that climbs from `from` to `to` over the last 12 hours,
// so a pressured machine's chart ends at its current reading.
function sparkTo(hours, from, to) {
  return hours.map((t, i) => Math.round((i < 12 ? from : from + ((to - from) * (i - 11)) / (hours.length - 12)) * 10) / 10);
}

function machine(m, now, pic) {
  const rs = RUNNERS.filter(r => MACHINES[r.machine] === m);
  const busy = rs.filter(r => r.busy).length;
  const pm = pic.perMachine.get(m.id) || { reserved: 0, cant: 0, labels: [] };
  const hours = Array.from({ length: 24 }, (_, i) => now - (24 - i) * HOUR);
  const out = {
    id: m.id, display_name: m.display_name, host: m.host, status: busy ? 'busy' : 'online',
    created_at: iso(now - 30 * DAY), last_seen_at: iso(now - 4 * S),
    latest: { t: iso(now - 4 * S), load15: 2, ...latestOf(m, busy > 0), runners_online: rs.length, runners_busy: busy },
    runners: { total: rs.length, online: rs.length, busy, offline: 0, draining: 0, ...(pm.reserved ? { reserved: pm.reserved } : {}) },
    utilization_pct: busy ? 58 : 12,
    agent: { version: 'v0.4.0', protocol_version: 2, drift: 'current' },
    spark_t: hours.map(iso), cpu_spark: hours.map((t, i) => (busy ? 40 + (i % 5) * 6 : 5 + (i % 3))), mem_spark: sparkTo(hours, 45, m.latest ? (m.latest.mem_used / m.host.mem_total) * 100 : 45),
    disk_spark: sparkTo(hours, 37.5, m.latest ? (m.latest.disk_used / m.latest.disk_total) * 100 : 37.5),
  };
  // Mirror the server: use the waiting group's size suggestion or a template.
  const repo = rs.map(r => r.scope).find(s => /^[^/]+\/[^/]+$/.test(s || '')) || '';
  const allow = Object.entries(m.orders || {}).map(([entry, roles]) => ({ entry, roles }));
  out.runner_orders = m.host.os === 'windows' ? { state: 'unsupported', allow: [], allow_command: '' } : withSuggestion({ state: m.orders ? 'on' : 'off', allow, ...(repo ? { repo } : {}),
    allow_command: m.orders && !repo ? '' : `sudo agentsmith agent provision allow ${repo || 'OWNER/REPO'} --labels <size>`,
    deny_commands: allow.map(e => `sudo agentsmith agent provision deny ${e.entry}`) }, suggestionFor(pic.waiting, m.id));
  if (pm.cant) out.idle_cant_take = pm.cant;
  if (pm.labels.length) out.reserved_labels = pm.labels;
  if (pm.waiting) out.waiting = FX.PAUSED ? { ...pm.waiting, stale: true, as_of: iso(PAUSED_SINCE) } : pm.waiting;
  const alerts = (FX.ALERTS ? FX.ALERTS(now) : []).filter(a => a.machine_id === m.id);
  if (alerts.length) out.alerts = alerts;
  return out;
}

// The repo page's runners and Make it run for this fixture, laid over the
// fleet mock's answer (base) so the status line counts the same runners.
export function waitingRepoRunners(repo, base, now) {
  const runners = RUNNERS.filter(r => r.scope.toLowerCase() === repo.toLowerCase()).map(r => ({
    machine_id: MACHINES[r.machine].id, machine: MACHINES[r.machine].display_name, name: r.name, managed: r.managed !== false,
    status: 'online', busy: r.busy, labels: r.labels,
  }));
  return { ...base, runners, last_fleet_job_at: runners.some(r => r.busy) ? iso(now - 25 * S) : null };
}

export function waitingTestWorkflow(repo, base) {
  const pools = new Map();
  for (const r of RUNNERS.filter(x => x.scope.toLowerCase() === repo.toLowerCase())) {
    const h = MACHINES[r.machine].host, k = `${h.os}/${h.arch}`;
    pools.set(k, { os: h.os, arch: h.arch, runners: ((pools.get(k) || {}).runners || 0) + 1 });
  }
  const [workflow, job, labels] = FX.ROUTING(repo)[0];
  const busiest = { workflow, job, labels };
  return { ...base, busiest: { ...busiest, url: `https://github.com/${repo}/actions/runs/1` }, pools: [...pools.values()] };
}

// GET /api/ui/repos/{o}/{r}/routing for this fixture: the same machines and
// runners as the Overview, through the same reasons as the server's Routing
// (SPEC.md §3.5). Offline and draining don't occur here.
export function waitingRouting(repo, now) {
  const scoped = RUNNERS.filter(r => access(r, repo));
  const row = (workflow, job, labels) => {
    const machines = MACHINES.map(m => {
      const rs = scoped.filter(r => MACHINES[r.machine] === m);
      const line = { machine_id: m.id, machine: m.display_name, eligible_runners: 0 };
      if (!rs.length) return { ...line, reason: 'no_runner' };
      const able = rs.filter(r => fits(r, labels) === 'yes' && access(r, repo) === 'able').length;
      const unknown = rs.filter(r => fits(r, labels) === 'unknown').length;
      const possible = unknown + rs.filter(r => fits(r, labels) === 'yes' && access(r, repo) === 'possible').length;
      const might = { ...(possible ? { possible_runners: possible } : {}), ...(unknown ? { possible_labels_unknown: unknown } : {}) };
      if (able) return { ...line, eligible_runners: able, ...might };
      if (possible) return { ...line, ...might, reason: unknown === possible ? 'labels_unknown' : 'org_runner' };
      const missing = rs.map(r => labels.filter(l => !r.labels.some(x => eq(x, l)))).sort((a, b) => a.length - b.length)[0];
      return { ...line, reason: 'label_mismatch', missing_labels: missing };
    }).sort((a, b) => b.eligible_runners - a.eligible_runners);
    return { workflow, job, labels, hosted: hosted(labels), eligible_runners: machines.reduce((a, l) => a + l.eligible_runners, 0),
      possible_runners: machines.reduce((a, l) => a + (l.possible_runners || 0), 0),
      ...(machines.some(l => l.possible_labels_unknown) ? { possible_labels_unknown: machines.reduce((a, l) => a + (l.possible_labels_unknown || 0), 0) } : {}), unplaced_eligible: 0, rules: [], machines };
  };
  const items = FX.ROUTING(repo).map(([wf, j, labels]) => row(wf, j, labels));
  return { repo, as_of: iso(now), items, ...unknownLabels(scoped),
    ...((FX.REFUSED || []).some(x => eq(x, repo)) ? { runner_list: { checked_at: iso(now - 3 * MIN), http_status: 403 } } : {}) };
}

export function waitingMachines(now, only = null, filter = null) {
  const pic = picture(now, only);
  // Serves the filter: a runner able to serve one of its repos.
  const serves = m => RUNNERS.some(r => MACHINES[r.machine] === m && [...only].some(repo => access(r, repo) === 'able'));
  return { items: MACHINES.map(m => (only ? { ...machine(m, now, pic), serves_filter: serves(m) } : machine(m, now, pic))), ...noAgentNamed(now, only, filter) };
}

// Machine detail for the fixture's ids; undefined for any other id.
export function waitingMachineDetail(id, now) {
  const m = MACHINES.find(x => x.id === id);
  if (!m) return undefined;
  const base = machine(m, now, picture(now));
  const runnerList = RUNNERS.filter(r => MACHINES[r.machine] === m).map((r, i) => ({
    root_hash: `${m.id.slice(-6)}${String(i).padStart(6, '0')}`, name: r.name, scope: r.reported || r.scope, listener: true, busy: r.busy, managed: r.managed !== false,
    version: '2.321.0', machine_id: m.id, last_seen_at: iso(now - 4 * S), ...(r.reported ? { github_scope: r.scope } : {}),
    ...(r.unknown ? { labels_unknown: r.unknown, ...(r.labels.length ? { proven_labels: r.labels } : {}) } : { ...(r.managed === false ? {} : { labels: r.labels }), github_labels: r.labels, github_status: 'online' }), ...(r.group ? { github_runner_id: runnerId(r) } : {}),
  }));
  return { ...base, window: '24h', series: [], runner_list: runnerList, recent_jobs: LIVE.filter(j => j.machine_id === m.id) };
}

useFixture(WAITING_MODE);
