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
// classify() is the mock server's stand-in for internal/routing.Classify;
// the dashboard itself never matches labels.

export const WAITING_MODE = 'waiting';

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

// runners: [{ machine_id, scope, labels, busy }] online and serving.
// jobs: [{ repo, labels, created }] waiting. → { waiting, reserved, perMachine }
export function classify(runners, jobs) {
  const groups = new Map();
  for (const j of jobs) {
    const labels = j.labels || [];
    const key = `${j.repo.toLowerCase()}\0${[...new Set(labels.map(l => l.toLowerCase()))].sort().join('\0')}`;
    let g = groups.get(key);
    if (!g) groups.set(key, g = { repo: j.repo, labels, jobs: 0, oldest: j.created, hosted: hosted(labels), eligible: 0, eligible_busy: 0, possible: 0 });
    g.jobs++;
    g.oldest = Math.min(g.oldest, j.created);
  }
  const list = [...groups.values()];
  const fleetWaits = list.some(g => !g.hosted && g.labels.length);
  const w = { jobs: jobs.length, idle_runners: 0, idle_can_take: 0, idle_possible: 0, idle_cant_take: 0, idle_cant_take_reserved: 0, idle_cant_take_labels: 0, idle_cant_take_scope: 0 };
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
    let can = false, possible = false, inScope = false;
    for (const g of list) {
      if (g.hosted || !g.labels.length) continue;
      const repoRunner = eq(r.scope || '', g.repo), org = eq(r.scope || '', g.repo.split('/')[0]);
      if (!repoRunner && !org) continue;
      inScope = true;
      if (!hasAll(r.labels, g.labels)) continue;
      if (org) { g.possible++; possible = true; continue; }
      g.eligible++;
      if (r.busy) g.eligible_busy++;
      can = true;
    }
    if (r.busy) continue;
    w.idle_runners++;
    if (can) w.idle_can_take++;
    else if (possible) w.idle_possible++;
    else if (res) { if (fleetWaits) w.idle_cant_take_reserved++; }
    else if (!fleetWaits) { /* plain idle */ } else if (inScope) { w.idle_cant_take_labels++; pm.cant++; } else { w.idle_cant_take_scope++; pm.cant++; }
  }
  w.idle_cant_take = w.idle_cant_take_reserved + w.idle_cant_take_labels + w.idle_cant_take_scope;
  w.reserved_labels = [...reservedLabels].sort();
  w.groups = list.sort((a, b) => a.oldest - b.oldest || a.repo.localeCompare(b.repo)).map(g => ({
    repo: g.repo, labels: g.labels, jobs: g.jobs, oldest_created_at: iso(g.oldest), hosted: g.hosted,
    eligible: g.eligible, eligible_busy: g.eligible_busy, possible: g.possible,
  }));
  return { waiting: w, reserved: reservedN, perMachine };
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

// ---------------------------------------------------------------------------
// ?mock=waiting fixture.

const MAC = ['self-hosted', 'macOS', 'ARM64'];
const LNX = ['self-hosted', 'Linux', 'X64'];
const WANT = ['self-hosted', 'macos', 'mac-ci'];

const host = (name, os, arch, cpu, cores, mem) => ({ hostname: name, os, arch, cpu_model: cpu, cores, mem_total: mem * GiB, kernel: os === 'darwin' ? 'Darwin 24.6.0' : '6.8.0-49-generic', uptime_s: 3 * 86400, agent_version: 'v0.4.0', runs_as_root: false });
const MACHINES = [
  { id: 'm_wait00000000001', display_name: 'mac-1', host: host('mac-1', 'darwin', 'arm64', 'Apple M2 Pro', 10, 32) },
  { id: 'm_wait00000000002', display_name: 'release-1', host: host('release-1', 'darwin', 'arm64', 'Apple M2', 8, 16) },
  { id: 'm_wait00000000003', display_name: 'build-1', host: host('build-1', 'linux', 'amd64', 'AMD EPYC 7B13', 8, 16) },
  { id: 'm_wait00000000004', display_name: 'build-2', host: host('build-2', 'linux', 'amd64', 'AMD EPYC 7B13', 8, 16) },
  { id: 'm_wait00000000005', display_name: 'laptop-1', host: host('laptop-1', 'darwin', 'arm64', 'Apple M3', 8, 24) },
];
const RUNNERS = [
  { machine: 0, name: 'mac-1-a1', scope: 'acme/web', labels: [...MAC, 'mac-ci'], busy: true },
  { machine: 0, name: 'mac-1-b2', scope: 'acme/web', labels: [...MAC, 'mac-ci'], busy: true },
  { machine: 1, name: 'release-1-r1', scope: 'acme/web', labels: [...MAC, 'acme-release'], busy: false },
  { machine: 2, name: 'build-1-c3', scope: 'acme/web', labels: [...LNX], busy: false },
  { machine: 2, name: 'build-1-d4', scope: 'acme/web', labels: [...LNX], busy: false },
  { machine: 3, name: 'build-2-e5', scope: 'acme/api', labels: [...LNX], busy: true },
  { machine: 3, name: 'build-2-f6', scope: 'acme/api', labels: [...LNX], busy: true },
  { machine: 4, name: 'laptop-1-g7', scope: 'acme/web', labels: [...MAC], busy: false },
];
// Waiting: oldest 11m 58s, then one every two minutes or so.
const WAITING_AGES_S = [718, 590, 455, 330, 205, 70];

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
      runner_id: 2000 + RUNNERS.indexOf(runner), runner_group: 'Default', ran_on: 'fleet', provider: 'fleet', machine_id: m.id, machine_name: m.display_name,
    });
  }
  return out;
}
const LIVE = [
  job('acme/web', 'CI', 'e2e (safari)', WANT, 1530, 1490, RUNNERS[0]),
  job('acme/web', 'CI', 'unit (macos)', WANT, 905, 880, RUNNERS[1]),
  job('acme/api', 'Tests', 'go test', LNX, 400, 395, RUNNERS[5]),
  job('acme/api', 'Tests', 'race', LNX, 400, 392, RUNNERS[6]),
  ...WAITING_AGES_S.map((age, i) => job('acme/web', 'CI', i % 2 ? 'unit (macos)' : 'e2e (safari)', WANT, age, null)),
];

// only: a project filter (a Set of repos) or null. Only its jobs wait; every
// runner is still classified against them (reserved stays fleet-wide).
const inFilter = (only, repo) => !only || only.has(repo.toLowerCase());
function picture(now, only = null) {
  const runners = RUNNERS.map(r => ({ machine_id: MACHINES[r.machine].id, scope: r.scope, labels: r.labels, busy: r.busy }));
  const jobs = LIVE.filter(j => j.status === 'queued' && inFilter(only, j.repo)).map(j => ({ repo: j.repo, labels: j.labels, created: Date.parse(j.created_at) }));
  return classify(runners, jobs, now);
}

const WIN = { '1h': 3600, '24h': 86400, '7d': 7 * 86400 };
const STEP = { '1h': 60, '24h': 300, '7d': 3600 };
const QUEUE_SINCE = T0 - 18 * HOUR;

// Stretches where jobs waited, as [start ago, end ago, most waiting, idle
// that couldn't take them], newest last; the last one is now.
const EPISODES = [
  [16 * HOUR, 15.5 * HOUR, 3, 4],
  [11 * HOUR + 20 * MIN, 10 * HOUR + 35 * MIN, 5, 4],
  [6 * HOUR, 5 * HOUR + 50 * MIN, 2, 3],
  [2 * HOUR + 40 * MIN, 2 * HOUR, 4, 4],
  [12 * MIN, 0, 6, 4],
];

// Every waiting stretch is acme/web's: a filter without it has none, while
// the can't-take band (a runner band) stays fleet-wide.
function series(win, now, only = null) {
  const lane = inFilter(only, 'acme/web');
  const step = STEP[win] * S;
  const from = now - WIN[win] * S;
  const pts = [];
  for (let bt = from; bt < now - 1; bt += step) {
    const b1 = bt + step;
    const x = bt / HOUR;
    // Busy 2–4 of 8: the chart's headroom the waiting jobs can't use.
    const busy = Math.round((3 + Math.sin(x * 0.9) * 0.8 + Math.sin(x * 2.3) * 0.4) * 100) / 100;
    const p = { t: iso(bt), jobs_started: Math.max(0, Math.round(2 + Math.sin(x * 1.7) * 2)), busy_runners: busy, online_runners: 8, cpu_pct: Math.round(busy * 9 + 8), outside_busy_runners: 0 };
    if (b1 <= QUEUE_SINCE) Object.assign(p, { waiting_jobs: null, waiting_oldest_s: null, idle_cant_take: null });
    else {
      let n = 0, oldest = 0, cant = 0;
      for (const [s, e, most, idle] of EPISODES) {
        const s0 = now - s, e0 = now - e;
        if (bt < e0 && b1 > s0) {
          // Rises to the most at the end of the stretch.
          const frac = Math.min(1, (Math.min(b1, e0) - s0) / Math.max(step, e0 - s0));
          n = Math.max(n, Math.max(1, Math.round(most * frac)));
          oldest = Math.max(oldest, Math.round((Math.min(b1, e0) - s0) / S));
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
  'acme/web': { count: 150, success_pct: 95.3, minutes: 1390, queue_p50_s: 34, queue_p95_s: 610, duration_p50_s: 340, duration_p95_s: 1120 },
  'acme/api': { count: 62, success_pct: 98.4, minutes: 450, queue_p50_s: 6, queue_p95_s: 40, duration_p50_s: 250, duration_p95_s: 640 },
};
const ALL_JOBS = { count: 212, success_pct: 96.1, minutes: 1840, queue_p50_s: 21, queue_p95_s: 540, duration_p50_s: 310, duration_p95_s: 1120 };
function jobsFor(only) {
  if (!only) return ALL_JOBS;
  const picked = Object.keys(JOBS).filter(r => only.has(r));
  if (picked.length === Object.keys(JOBS).length) return ALL_JOBS;
  if (picked.length === 1) return JOBS[picked[0]];
  return { count: 0, success_pct: null, minutes: 0, queue_p50_s: null, queue_p95_s: null, duration_p50_s: null, duration_p95_s: null };
}

export function waitingOverview(win, now, only = null) {
  const pic = picture(now, only);
  const online = RUNNERS.length, busy = RUNNERS.filter(r => r.busy).length;
  return {
    window: win,
    machines: { total: MACHINES.length, online: MACHINES.length, busy: 2, offline: 0, draining: 0 },
    runners: { total: online, online, busy, offline: 0, draining: 0, reserved: pic.reserved },
    jobs: jobsFor(only),
    utilization_pct: 41, coverage_pct: 100, hosted_minutes: 0, other_minutes: 0, providers: [],
    running: LIVE.filter(j => inFilter(only, j.repo)),
    recent: [],
    timeseries: series(win, now, only),
    github: { configured: true, watched_repos: 2, last_success_at: iso(now - 20 * S), rate_remaining: 4800, source: 'app', connection: 'connected' },
    agents: { behind: 0, ahead: 0, rejected: 0 },
    draining: [],
    exposed: [],
    setup: { github: true, machine: true, runners: true, job: true, provision_allowed: true, done: true },
    waiting: pic.waiting,
  };
}

function machine(m, now, pic) {
  const rs = RUNNERS.filter(r => MACHINES[r.machine] === m);
  const busy = rs.filter(r => r.busy).length;
  const pm = pic.perMachine.get(m.id) || { reserved: 0, cant: 0 };
  const hours = Array.from({ length: 24 }, (_, i) => now - (24 - i) * HOUR);
  const out = {
    id: m.id, display_name: m.display_name, host: m.host, status: busy ? 'busy' : 'online',
    created_at: iso(now - 30 * DAY), last_seen_at: iso(now - 4 * S),
    latest: { t: iso(now - 4 * S), cpu_pct: busy ? 62 : 6, load1: busy ? 5.1 : 0.4, load5: 3, load15: 2, mem_used: Math.round(m.host.mem_total * 0.45), swap_used: 0, disk_total: 400 * GiB, disk_used: 150 * GiB, runners_online: rs.length, runners_busy: busy },
    runners: { total: rs.length, online: rs.length, busy, offline: 0, draining: 0, ...(pm.reserved ? { reserved: pm.reserved } : {}) },
    utilization_pct: busy ? 58 : 12,
    agent: { version: 'v0.4.0', protocol_version: 2, drift: 'current' },
    spark_t: hours.map(iso), cpu_spark: hours.map((t, i) => (busy ? 40 + (i % 5) * 6 : 5 + (i % 3))), mem_spark: hours.map(() => 45), disk_spark: hours.map(() => 37.5),
  };
  if (pm.cant) out.idle_cant_take = pm.cant;
  if (pm.labels.length) out.reserved_labels = pm.labels;
  return out;
}

// The repo page's runners and Make it run for this fixture, laid over the
// fleet mock's answer (base) so the status line counts the same runners.
export function waitingRepoRunners(repo, base, now) {
  const runners = RUNNERS.filter(r => r.scope.toLowerCase() === repo.toLowerCase()).map(r => ({
    machine_id: MACHINES[r.machine].id, machine: MACHINES[r.machine].display_name, name: r.name, managed: true,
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
  const busiest = repo.toLowerCase() === 'acme/api'
    ? { workflow: 'Tests', job: 'go test', labels: LNX }
    : { workflow: 'CI', job: 'e2e (safari)', labels: WANT };
  return { ...base, busiest: { ...busiest, url: `https://github.com/${repo}/actions/runs/1` }, pools: [...pools.values()] };
}

// GET /api/ui/repos/{o}/{r}/routing for this fixture: the same machines and
// runners as the Overview, through the same reasons as the server's Routing
// (SPEC.md §3.5). Offline, draining and org runners don't occur here.
export function waitingRouting(repo, now) {
  const scoped = RUNNERS.filter(r => r.scope.toLowerCase() === repo.toLowerCase());
  const row = (workflow, job, labels) => {
    const machines = MACHINES.map(m => {
      const rs = scoped.filter(r => MACHINES[r.machine] === m);
      const line = { machine_id: m.id, machine: m.display_name, eligible_runners: 0 };
      if (!rs.length) return { ...line, reason: 'no_runner' };
      const ok = rs.filter(r => hasAll(r.labels, labels));
      if (ok.length) return { ...line, eligible_runners: ok.length };
      const missing = rs.map(r => labels.filter(l => !r.labels.some(x => eq(x, l)))).sort((a, b) => a.length - b.length)[0];
      return { ...line, reason: 'label_mismatch', missing_labels: missing };
    }).sort((a, b) => b.eligible_runners - a.eligible_runners);
    return { workflow, job, labels, hosted: hosted(labels), eligible_runners: machines.reduce((a, l) => a + l.eligible_runners, 0),
      possible_runners: 0, unplaced_eligible: 0, rules: [], machines };
  };
  const items = repo.toLowerCase() === 'acme/api'
    ? [row('Tests', 'go test', LNX), row('Tests', 'race', LNX)]
    : [row('CI', 'e2e (safari)', WANT), row('CI', 'unit (macos)', WANT), row('Release', 'publish', [...MAC, 'acme-release'])];
  return { repo, as_of: iso(now), items };
}

export function waitingMachines(now, only = null) {
  const pic = picture(now, only);
  // Serves the filter: a runner registered to one of its repos.
  const serves = m => RUNNERS.some(r => MACHINES[r.machine] === m && only.has(r.scope.toLowerCase()));
  return { items: MACHINES.map(m => (only ? { ...machine(m, now, pic), serves_filter: serves(m) } : machine(m, now, pic))) };
}

// Machine detail for the fixture's ids; undefined for any other id.
export function waitingMachineDetail(id, now) {
  const m = MACHINES.find(x => x.id === id);
  if (!m) return undefined;
  const base = machine(m, now, picture(now));
  const runnerList = RUNNERS.filter(r => MACHINES[r.machine] === m).map((r, i) => ({
    root_hash: `${m.id.slice(-6)}${String(i).padStart(6, '0')}`, name: r.name, scope: r.scope, listener: true, busy: r.busy, managed: true,
    version: '2.321.0', labels: r.labels, machine_id: m.id, last_seen_at: iso(now - 4 * S), github_labels: r.labels, github_status: 'online',
  }));
  return { ...base, window: '24h', series: [], runner_list: runnerList, recent_jobs: LIVE.filter(j => j.machine_id === m.id) };
}
