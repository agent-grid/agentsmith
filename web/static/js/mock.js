import { mockAdmission } from './admission.js';
// In-browser mock of /api/ui (SPEC.md §5.2) for ?mock=1. Every response
// matches internal/api/types.go: field names, nullability and envelopes.
// Placeholder names only: mini-1, mini-2, box-1, box-2, acme/web, acme/api.
import { handleFleet, setupFor, exposedFor } from './mock_fleet.js';
import { BURST_DEFAULT, burstAct, burstCredentials, burstScene, burstSettings, burstStatus, overviewBurst } from './mock_burst.js';
import { statusFits, LIVE_CAP, openTotals, WAITING_MODES, useFixture, waitingNoAgent, waitingListing, NO_AGENT_MODE, osWord, archWord, selectedRunners, runnerScope, waitingOverview, waitingHistoryStart, waitingMachines, waitingMachineDetail, waitingRouting, waitingRepoRunners, waitingTestWorkflow, waitingRunnerGroups, waitingGroupsStatus, waitingGroupsAsOf, waitingJobs, waitingJob, markStale, frozenSince, staleJob, staleWaiting, classify, capabilities, queueSamples, addConsent, suggestionFor, withSuggestion } from './mock_waiting.js';
import { mockDemand } from './mock_demand.js';
import { timingSummary, timingRows } from './mock_timing.js';
import { COST_SETTINGS, costs, cloudCosts, putBill, seedBill } from './mock_costs.js';
import { ApiError, OPERATE_TOOLS } from './api.js';
import { alarms } from './mock_alarms.js';
import { scalerLimit, scalerPatch, scalerSettings, scalerStatus } from './mock_scaler.js';
import { fmtDur } from './dom.js'; // hint text uses the UI's duration format
import { TS_SUFFIX } from './reach.js';
import { fullestDisk } from './pressure.js';

// ---------------------------------------------------------------------------
// Deterministic randomness

function mulberry32(seed) {
  return function () {
    seed |= 0; seed = (seed + 0x6d2b79f5) | 0;
    let t = Math.imul(seed ^ (seed >>> 15), 1 | seed);
    t = (t + Math.imul(t ^ (t >>> 7), 61 | t)) ^ t;
    return ((t ^ (t >>> 14)) >>> 0) / 4294967296;
  };
}
const rnd = mulberry32(20261120);
const pick = arr => arr[Math.floor(rnd() * arr.length)];
const between = (a, b) => a + rnd() * (b - a);
const gauss = () => {
  let u = 0, v = 0;
  while (u === 0) u = rnd();
  while (v === 0) v = rnd();
  return Math.sqrt(-2 * Math.log(u)) * Math.cos(2 * Math.PI * v);
};
const hex = n => Array.from({ length: n }, () => Math.floor(rnd() * 16).toString(16)).join('');
// smooth deterministic noise in [-1, 1] from a number
const wobble = x => Math.sin(x * 12.9898) * 0.5 + Math.sin(x * 0.37 + 1.3) * 0.5;

const iso = ms => new Date(Math.round(ms / 1000) * 1000).toISOString().replace('.000Z', 'Z');
const S = 1000, MIN = 60 * S, HOUR = 60 * MIN, DAY = 24 * HOUR;
const GiB = 1024 ** 3;

const T0 = Date.now();
// ?mock=healthy: the same fleet with every machine and runner up and no
// backlog. Read once, because the history is simulated at load.
// ?mock=stopped is healthy plus build-1, one of whose runners is stopped on purpose.
// ?mock=stopped, heldall, heldmixed: build-1 and its five observed runners. on:
// the runners whose service is disabled; off: those that are down without it.
// ?mock=helddown: none online, two stopped on purpose and three down.
// ?mock=heldmachine: build-1 is offline and marked as stopped on purpose.
const HELD = { stopped: { on: [5], off: [] }, heldall: { on: [1, 2, 3, 4, 5], off: [] }, heldmixed: { on: [1, 2], off: [3] }, helddown: { on: [1, 2], off: [3, 4, 5] },
  // ?mock=downsome, downall: none stopped on purpose; one of the five is down, or all are.
  downsome: { on: [], off: [3] }, downall: { on: [], off: [1, 2, 3, 4, 5] },
  // ?mock=undrainedsome, undrainedall: build-1 was undrained on the machine itself
  // and is up; one of its five runners is down, or all are.
  // ?mock=undraineddown: the same machine, then itself offline.
  undrainedsome: { on: [], off: [3], undrained: true }, undrainedall: { on: [], off: [1, 2, 3, 4, 5], undrained: true },
  // ?mock=undrainedwaiting: the same machine, up; two jobs wait for size-l, which
  // only its runners have: four run such a job and one is idle.
  undrainedwaiting: { on: [], off: [], undrained: true, jobs: 'size-l' },
  undraineddown: { on: [], off: [], undrained: true, down: true },
  // ?mock=undrainedexposed: build-1, undrained the same way and up, has runners
  // for a repo that turned public.
  undrainedexposed: { on: [], off: [], undrained: true, exposed: true }, heldmachine: { on: [], off: [], marked: true } };
const HEALTHY = (() => { try { return ['healthy', 'timing', 'scalerbudget', 'scalerrecovered', ...Object.keys(HELD)].includes(sessionStorage.getItem('agentsmith.mock')); } catch { return false; } })();
// ?mock=toonew: the only agent that needs action is refused as too new, so
// no upgrade command applies. ?mock=nocmd: dist current and installer ok,
// but the server built no upgrade command (an unusable public_url).
const SCENARIO = (() => { try { return sessionStorage.getItem('agentsmith.mock') || ''; } catch { return ''; } })();
// The state 'offline' (set by scripts/ui-check, no ?mock= name): no machine
// drains, so those that are down count as offline.
// ?mock=ownrunners: every job without an agent ran on the operator's own
// self-hosted runners: no GitHub-hosted, no third party, nothing unknown.
const OWN_ONLY = SCENARIO === 'ownrunners';
const HISTORY_DAYS = 10;
const DATA_START = T0 - HISTORY_DAYS * DAY;
// A fleet-wide sample gap (a network outage) 8 h before load, 45 min long,
// so the Overview runner chart shows "no data". ?mock=healthy has none.
const OUTAGE = HEALTHY ? null : [T0 - 8 * HOUR, T0 - 8 * HOUR + 45 * MIN];
const inOutage = t => !!OUTAGE && t >= OUTAGE[0] && t < OUTAGE[1];
const PUBLIC_URL = 'https://agentsmith.example.com';
// ?mock=tailnet: a plain-http dashboard on a tailnet name.
const TAILNET_URL = `http://dashboard.example${TS_SUFFIX}:7878`;
// This server's build and protocol window (SPEC.md §9.1).
const SERVER_VERSION = 'v0.4.0';
const PROTOCOL = 2, PROTOCOL_MIN = 1;
// The bootstrap prefix the server's join and upgrade commands share: the
// script is fetched from this origin only (no redirect) and runs only when
// the fetch succeeded.
const fetchScript = url => `if as_sh=$(curl -fsS --connect-timeout 10 --proto '=https' -L --max-redirs 0 -w '%{http_code}' '${url}/install.sh'); then case $as_sh in *200) printf '%s\\n' "\${as_sh%200}" |`;
const fetchScriptEnd = `;; *) echo 'agentsmith: install.sh was not served with HTTP 200' >&2; false;; esac; else case $? in 6|7|28) echo 'agentsmith: Can'\\''t reach the dashboard at ${PUBLIC_URL}. Is this machine on the same network (Tailscale)?' >&2;; *) echo 'agentsmith: install.sh was not served with HTTP 200' >&2;; esac; false; fi`;
const UPGRADE_COMMAND = `${fetchScript(PUBLIC_URL)} sh -s -- --upgrade '${PUBLIC_URL}'${fetchScriptEnd}`;

// ---------------------------------------------------------------------------
// Fleet

const MACHINES = [
  {
    id: 'm-7f3a1c20', display_name: 'mini-1', perf: 1.0, idle: 6, disk_total: 494 * GiB, disk_used: 211 * GiB,
    host: { swap_total: 2 * GiB, hostname: 'mini-1', os: 'darwin', arch: 'arm64', cpu_model: 'Apple M2 Pro', cores: 10, mem_total: 32 * GiB, kernel: 'Darwin 24.6.0', uptime_s: 0, agent_version: 'v0.4.0' },
    agent: { protocol_version: 2 },
    offlineSince: null,
  },
  {
    id: 'm-2b9e4d71', display_name: 'mini-2', perf: 1.22, idle: 5, discoveryFailed: true, disk_total: 228 * GiB, disk_used: 149 * GiB,
    host: { hostname: 'mini-2', os: 'darwin', arch: 'arm64', cpu_model: 'Apple M2', cores: 8, mem_total: 16 * GiB, kernel: 'Darwin 24.6.0', uptime_s: 0, agent_version: 'v0.3.2' },
    agent: { protocol_version: 1 }, // legacy: behind this server, still accepted
    offlineSince: null,
  },
  {
    id: 'm-c41d8e09', display_name: 'box-1', perf: 0.92, idle: 3, disk_total: 160 * GiB, disk_used: 71 * GiB, data_disk: { mount: '/mnt/data', total: 1024 * GiB, used: 942 * GiB },
    host: { swap_total: 6 * GiB, hostname: 'box-1', os: 'linux', arch: 'amd64', cpu_model: 'AMD EPYC 7B13', cores: 8, mem_total: 16 * GiB, kernel: '6.8.0-49-generic', uptime_s: 0, agent_version: '9f3c2ab' },
    agent: { protocol_version: 2 }, // a self-built binary: cannot be ordered
    offlineSince: null,
  },
  {
    id: 'm-5e0f6a3b', display_name: 'box-2', perf: 1.38, idle: 4, disk_total: 80 * GiB, disk_used: 66 * GiB,
    host: { hostname: 'box-2', os: 'linux', arch: 'amd64', cpu_model: 'Intel Xeon E-2276G', cores: 4, mem_total: 8 * GiB, kernel: '6.1.0-26-amd64', uptime_s: 0, agent_version: 'v0.5.0' },
    // Ahead of this server and above its protocol: refused since it went dark.
    agent: { protocol_version: 3, rejected: 'agent_too_new' },
    offlineSince: HEALTHY ? null : T0 - 3 * HOUR - 17 * MIN,
  },
  // Drain scenarios (SPEC.md §3.4): drained, undrained locally, and a drain
  // requested while the machine was down.
  {
    id: 'm-9d4c7b12', display_name: 'mini-3', perf: 1.05, idle: 2, disk_total: 494 * GiB, disk_used: 120 * GiB,
    host: { swap_total: 2 * GiB, hostname: 'mini-3', os: 'darwin', arch: 'arm64', cpu_model: 'Apple M2 Pro', cores: 10, mem_total: 32 * GiB, kernel: 'Darwin 24.6.0', uptime_s: 0, agent_version: 'v0.4.0' },
    agent: { protocol_version: 2 },
    offlineSince: null,
  },
  {
    id: 'm-3e8a5f60', display_name: 'box-3', perf: 1.1, idle: 4, disk_total: 160 * GiB, disk_used: 52 * GiB,
    host: { swap_total: 8 * GiB, hostname: 'box-3', os: 'linux', arch: 'arm64', cpu_model: 'Ampere Altra', cores: 8, mem_total: 16 * GiB, kernel: '6.8.0-49-generic', uptime_s: 0, agent_version: 'v0.4.0' },
    agent: { protocol_version: 2 },
    offlineSince: null,
  },
  {
    id: 'm-6b1f0e47', display_name: 'box-4', perf: 1.2, idle: 3, disk_total: 160 * GiB, disk_used: 88 * GiB,
    host: { hostname: 'box-4', os: 'linux', arch: 'amd64', cpu_model: 'Intel Xeon E-2276G', cores: 4, mem_total: 8 * GiB, kernel: '6.1.0-26-amd64', uptime_s: 0, agent_version: 'v0.4.0' },
    agent: { protocol_version: 2 },
    offlineSince: HEALTHY ? null : T0 - 41 * MIN,
  },
  // ?mock=windows: a Windows machine (SPEC.md §3.3). Windows has no load
  // average, so its samples carry load1/5/15 null, never 0.
  ...(SCENARIO === 'windows' ? [{
    id: 'm-8a2d4c19', display_name: 'win-1', perf: 1.15, idle: 4, disk_total: 476 * GiB, disk_used: 190 * GiB,
    host: { hostname: 'win-1', os: 'windows', arch: 'amd64', cpu_model: 'AMD Ryzen 9 7950X', cores: 16, mem_total: 64 * GiB, kernel: '10.0.26100.2314 Build 26100.2314', uptime_s: 0, agent_version: 'v0.4.0' },
    agent: { protocol_version: 2 },
    offlineSince: null,
  }] : []),
  ...(HELD[SCENARIO] ? [{
    id: 'm-1c5e9a37', display_name: 'build-1', perf: 1.0, idle: 4, disk_total: 476 * GiB, disk_used: 190 * GiB,
    host: { swap_total: 8 * GiB, hostname: 'build-1', os: 'linux', arch: 'amd64', cpu_model: 'AMD EPYC 7B13', cores: 16, mem_total: 64 * GiB, kernel: '6.8.0-49-generic', uptime_s: 0, agent_version: 'v0.4.0' },
    agent: { protocol_version: 2 },
    offlineSince: HELD[SCENARIO].marked || HELD[SCENARIO].down ? T0 - 2 * HOUR : null,
  }] : []),
].map((m, i) => ({ ...m, created_at: DATA_START - (2 + i) * HOUR, revoked: false }));

// Load averages as the agent reports them: null on Windows (none there).
const loadOf = (m, v) => (m.host.os === 'windows' ? null : round1(v));

// Drains by machine id (SPEC.md §3.4). from: the request; kind picks the
// scenario drainView renders. ?mock=healthy has none. Mutated by PUT and
// DELETE /drain.
const DRAINS = new Map(HELD[SCENARIO]?.undrained ? [
  ['m-1c5e9a37', { kind: 'overridden', from: T0 - 4 * HOUR, until: 'undrain', by: 'dashboard', overriddenAt: T0 - 3 * HOUR }],
] : HEALTHY || SCENARIO === 'offline' ? [] : [
  ['m-7f3a1c20', { kind: 'draining', from: T0 - 18 * MIN, until: 'reboot', by: 'dashboard' }],
  ['m-c41d8e09', { kind: 'idle', from: T0 - 25 * MIN, until: 'undrain', by: 'cli' }],
  ['m-5e0f6a3b', { kind: 'drained', from: T0 - 4 * HOUR, until: 'undrain', by: 'dashboard', drainedAt: T0 - 3 * HOUR - 40 * MIN }],
  ['m-9d4c7b12', { kind: 'drained', from: T0 - 35 * MIN, until: 'reboot', by: 'dashboard', drainedAt: T0 - 28 * MIN }],
  ['m-3e8a5f60', { kind: 'overridden', from: T0 - 2 * HOUR, until: 'undrain', by: 'dashboard', overriddenAt: T0 - HOUR - 48 * MIN }],
  ['m-6b1f0e47', { kind: 'pending', from: T0 - 12 * MIN, until: 'reboot', by: 'cli' }],
]);
// Closed drain intervals by machine id, kept when a drain ends so past
// buckets stay clipped (SPEC §6).
const DRAIN_HISTORY = new Map();
function closeDrain(id, d, now) {
  const list = DRAIN_HISTORY.get(id) || [];
  list.push({ from: d.from, to: d.overriddenAt || now });
  DRAIN_HISTORY.set(id, list);
}
let nextRev = T0;
for (const d of DRAINS.values()) d.rev = Math.round(d.from);

const MAC = ['self-hosted', 'macOS', 'ARM64'];
const LNX = ['self-hosted', 'Linux', 'X64'];

// RunnerState fields + machine. failingSince: runner stops listening.
const RUNNERS = [
  { machine: 'mini-1', root_hash: '3f9c2a7e1b04', name: 'mini-1-a1b2', scope: 'acme/web', github_runner_id: 101, managed: true, version: '2.321.0', labels: [...MAC, 'mac-fleet'] },
  { machine: 'mini-1', root_hash: '8d21e0c4f7a9', name: 'ci-mac-legacy', scope: 'acme/api', github_runner_id: 57, managed: false, github_labels: [...MAC] },
  { machine: 'mini-2', root_hash: 'c0ffee12ab34', name: 'mini-2-c3d4', scope: 'acme/web', github_runner_id: 102, managed: true, version: '2.321.0', labels: [...MAC, 'mac-fleet'] },
  { machine: 'mini-2', root_hash: '5e6f7a8b9c0d', name: '', managed: false },
  { machine: 'box-1', root_hash: 'a41b2c3d4e5f', name: 'box-1-e5f6', scope: 'acme/api', github_runner_id: 103, managed: true, version: '2.321.0', labels: [...LNX, 'linux-fleet'] },
  { machine: 'box-1', root_hash: '9a0b1c2d3e4f', name: 'box-1-9a0b', scope: 'acme/web', github_runner_id: 104, managed: true, version: '2.321.0', labels: [...LNX, 'linux-fleet'] },
  { machine: 'box-1', root_hash: '7c8d9e0f1a2b', name: 'box-1-7c8d', scope: 'acme/web', github_runner_id: 105, managed: true, version: '2.321.0', labels: [...LNX, 'linux-fleet'], failingSince: HEALTHY ? undefined : T0 - 2 * DAY },
  { machine: 'box-2', root_hash: '1f2e3d4c5b6a', name: 'box-2-1f2e', scope: 'acme/web', github_runner_id: 106, managed: true, version: '2.320.0', labels: [...LNX, 'linux-fleet'] },
  { machine: 'box-2', root_hash: '6b5a4c3d2e1f', name: 'ci-linux-2', scope: 'acme/api', github_runner_id: 61, managed: false, github_labels: [...LNX], stoppedAt: HEALTHY ? undefined : T0 - 3 * HOUR - 50 * MIN },
  // These runners don't take simulated repo jobs. Organization membership
  // and repository access for the inventory are supplied separately below.
  { machine: 'box-1', root_hash: 'e1d2c3b4a596', name: 'ci-linux-svc', managed: false },
  { machine: 'mini-3', root_hash: '4c5d6e7f8091', name: 'mini-3-4c5d', scope: 'acme', github_runner_id: 107, managed: true, version: '2.321.0', labels: [...MAC, 'mac-fleet', 'self-hosted-ci'] },
  { machine: 'box-3', root_hash: '8e9fa0b1c2d3', name: 'box-3-8e9f', scope: 'acme', github_runner_id: 108, managed: true, version: '2.321.0', labels: [...LNX, 'linux-fleet'] },
  { machine: 'box-4', root_hash: '2a3b4c5d6e7f', name: 'box-4-2a3b', scope: 'acme', github_runner_id: 109, managed: true, version: '2.321.0', labels: [...LNX, 'linux-fleet'] },
  // ?mock=stopped: five observed runners, the last one's service disabled.
  ...(HELD[SCENARIO] ? [1, 2, 3, 4, 5].map(n => ({ machine: 'build-1', root_hash: `b1d0c0de000${n}`, name: `build-1-${n}`,
    scope: 'acme/web', github_runner_id: 200 + n, managed: false, github_labels: [...LNX, ...(HELD[SCENARIO].jobs ? [HELD[SCENARIO].jobs] : [])], ...(HELD[SCENARIO].on.includes(n) ? { stoppedAt: DATA_START, disabled: true } : HELD[SCENARIO].off.includes(n) ? { stoppedAt: DATA_START } : {}) })) : []),
];

const RUNNER_GROUPS = [
  { owner: 'acme', id: 11, name: 'self-hosted-ci', members: [108, 109], repos: ['acme/web'] },
  { owner: 'acme', id: 12, name: 'Apple builds', members: [107], repos: ['acme/web', 'acme/api'] },
];

// The repos an org runner's group is verified for (the server's
// routing.Runner.Repos); empty for a repo runner.
const verifiedRepos = r => RUNNER_GROUPS.filter(g => g.owner === r.scope && g.members.includes(r.github_runner_id)).flatMap(g => g.repos);

// When a managed runner stopped for its machine's drain (stops land 20 s
// apart after the request). Undefined: still running.
function drainStop(r) {
  if (r.stoppedAt) return r.stoppedAt;
  const m = runnerMachine(r);
  const d = DRAINS.get(m.id);
  if (!r.managed || !d || d.kind === 'overridden' || d.kind === 'pending' || d.kind === 'draining') return undefined;
  const i = RUNNERS.filter(x => x.machine === r.machine && x.managed).indexOf(r);
  // Busy runners are never stopped: the stop waits for the job's end.
  return Math.max(d.from + (i + 1) * 20 * S, (runnerFree.get(r.name) || 0) + 5 * S);
}

const machineByName = name => MACHINES.find(m => m.display_name === name || m.host.hostname === name);
const runnerMachine = r => MACHINES.find(m => m.host.hostname === r.machine);

// ---------------------------------------------------------------------------
// Workflows. kind: mac | linux | hosted | own (a self-hosted runner without
// an agent). stage 2 jobs start after stage 1.
// alt: a provider outside the fleet (SPEC.md §3.1.1) that runs 40% of the job's
// runs, picked by job id so the random sequence is unchanged.

const WORKFLOWS = {
  'acme/web': {
    CI: [
      { name: 'lint', kind: 'linux', base: 70, stage: 1 },
      { name: 'unit (linux)', kind: 'linux', base: 290, stage: 1, alt: 'blacksmith' },
      { name: 'unit (macos)', kind: 'mac', base: 340, stage: 1 },
      { name: 'build', kind: 'linux', base: 230, stage: 2, alt: 'github' },
      { name: 'e2e (safari)', kind: 'mac', base: 560, stage: 2, skipOnPR: 0.15 },
    ],
    Deploy: [
      { name: 'deploy', kind: 'hosted', base: 170, stage: 1 },
      { name: 'smoke', kind: 'own', base: 110, stage: 2, alt: 'depot' },
    ],
  },
  'acme/api': {
    Tests: [
      { name: 'go test', kind: 'linux', base: 380, stage: 1 },
      { name: 'race', kind: 'linux', base: 610, stage: 1 },
      { name: 'ios-client', kind: 'mac', base: 470, stage: 1 },
    ],
    Release: [
      { name: 'package (darwin)', kind: 'mac', base: 290, stage: 1 },
      { name: 'package (linux)', kind: 'linux', base: 220, stage: 1, alt: 'other' },
      { name: 'publish', kind: 'hosted', base: 85, stage: 2, alt: 'github-larger' },
    ],
  },
};

const BRANCHES = ['feat/login-form', 'fix/cache-key', 'chore/deps', 'feat/billing-export', 'fix/flaky-e2e', 'agent/refactor-auth', 'agent/add-metrics', 'docs/readme', 'agent/retry-queue', 'feat/dark-mode'];
// Attacker-influenced strings render as text, never markup.
const HOSTILE_BRANCH = 'fix/"><img src=x onerror=alert(1)>';

// ---------------------------------------------------------------------------
// Simulation: runs → jobs, assigned to runners with real contention.

const runnerFree = new Map(); // runner name → ms when free

// Mock runners outside the fleet, shaped like GitHub's jobs API reports them.
const PROVIDER_RUNNERS = {
  github: { label: 'ubuntu-latest', group: 'GitHub Actions', perf: 1.45 },
  blacksmith: { label: 'blacksmith-4vcpu-ubuntu-2404', group: 'blacksmith scale sets - blacksmith-4vcpu-ubuntu-2404', perf: 0.85 },
  depot: { label: 'depot-ubuntu-24.04-4', group: 'Default', perf: 0.9 },
  'github-larger': { label: 'macos-14-large', group: 'GitHub Actions', perf: 1.2 },
  // Asked for a GitHub image, taken by a runner with a name of its own: a
  // larger runner or a self-hosted one, nothing says which.
  other: { label: 'ubuntu-24.04', runner: 'pool-a', group: 'Pool A', perf: 1.1 },
};
// Self-hosted runners without an agent.
const OWN_RUNNERS = OWN_ONLY ? 8 : 2;
function eligibleRunners(repo, kind, at) {
  return RUNNERS.filter(r => {
    if (!r.name || r.scope !== repo) return false;
    if (r.machine === 'build-1' && HELD[SCENARIO].jobs) return false; // only the jobs added for it
    const m = runnerMachine(r);
    if (m.offlineSince && at >= m.offlineSince - 10 * MIN) return false;
    if (r.failingSince && at >= r.failingSince) return false;
    // Drain: managed runners take nothing after the request; a stopped
    // runner takes nothing once stopped.
    const d = DRAINS.get(m.id);
    if (r.managed && d && d.kind !== 'overridden' && at >= d.from - 10 * MIN) return false;
    if (r.stoppedAt && at >= r.stoppedAt - 10 * MIN) return false;
    const os = m.host.os;
    return (kind === 'mac' && os === 'darwin') || (kind === 'linux' && os === 'linux');
  });
}

let nextRunID = 11873400000;
let nextJobID = 33150000000;
const RUNS = [];
const JOBS = [];
// Jobs cancelled before a runner took them, by job id: superseded
// or not_superseded (SPEC.md §6 "Jobs that never started").
const CANCELLED_WAITING = new Map();

function simulateRun(repo, workflow, at, event, branch, sha) {
  const run = { id: nextRunID += Math.floor(between(3, 40)), repo, workflow, event, branch, sha, created: at, attempt: rnd() < 0.04 ? 2 : 1 };
  RUNS.push(run);
  const defs = WORKFLOWS[repo][workflow];
  let stage1End = at;
  const stages = [1, 2];
  for (const stage of stages) {
    const created = stage === 1 ? at + between(1, 4) * S : stage1End + between(2, 8) * S;
    for (const d of defs.filter(x => x.stage === stage)) {
      const job = {
        id: nextJobID += Math.floor(between(2, 30)), run_id: run.id, run_attempt: run.attempt, repo, workflow, name: d.name,
        branch, event, head_sha: sha, created, kind: d.kind,
      };
      if (event === 'pull_request' && d.skipOnPR && rnd() < d.skipOnPR) {
        job.skipped = true; job.start = created; job.end = created;
        JOBS.push(job);
        continue;
      }
      let perf = 1, runner = null, machine = null, labels;
      let start = created + between(2, 9) * S;
      const own = OWN_ONLY && (d.kind === 'hosted' || (d.alt && job.id % 10 < 4));
      if (own) job.kind = 'own';
      const alt = !own && d.alt && job.id % 10 < 4 ? PROVIDER_RUNNERS[d.alt] : null;
      if (alt) {
        job.kind = 'provider';
        job.provider = d.alt;
        labels = [alt.label];
        perf = alt.perf;
        start = created + between(3, 15) * S;
      } else if (!own && (d.kind === 'mac' || d.kind === 'linux')) {
        labels = d.kind === 'mac' ? MAC : LNX;
        const cands = eligibleRunners(repo, d.kind, created);
        if (cands.length) {
          cands.sort((a, b) => (runnerFree.get(a.name) || 0) - (runnerFree.get(b.name) || 0));
          runner = cands[0];
          machine = runnerMachine(runner);
          perf = machine.perf;
          start = Math.max(start, (runnerFree.get(runner.name) || 0) + between(1, 4) * S);
        } else job.kind = 'own'; // no fleet runner is up: one without an agent takes it
      } else if (!own && d.kind === 'hosted') {
        // Two GitHub-hosted images, so Benchmarks has one column for each.
        const arm = job.id % 3 === 0;
        labels = [arm ? 'ubuntu-24.04-arm' : 'ubuntu-latest'];
        perf = arm ? 1.3 : 1.45;
        start = created + between(4, 25) * S;
      } else {
        labels = ['self-hosted', 'staging'];
        perf = 1.1;
        start = created + between(2, 40) * S;
      }
      let dur = d.base * (d.kind === 'mac' ? 1.5 : d.kind === 'linux' ? 1.25 : 1) * perf * Math.exp(gauss() * 0.13);
      const roll = rnd();
      let conclusion = 'success';
      if (roll < 0.055) { conclusion = 'failure'; dur *= between(0.3, 0.9); }
      else if (roll < 0.07) { conclusion = 'cancelled'; dur *= between(0.1, 0.6); }
      else if (roll < 0.075) { conclusion = 'timed_out'; dur = d.base * 3; }
      Object.assign(job, { start, end: start + dur * S, conclusion, labels, runner, machine });
      if (runner) runnerFree.set(runner.name, job.end);
      stage1End = Math.max(stage1End, job.end);
      JOBS.push(job);
    }
  }
}

function diurnal(ms) {
  const h = new Date(ms).getUTCHours();
  return 0.45 + 0.55 * Math.max(0, Math.sin(((h - 6) / 24) * Math.PI * 2));
}

(function generate() {
  const events = [];
  for (const [repo, perDay] of [['acme/web', [13, 19]], ['acme/api', [7, 11]]]) {
    for (let d = HISTORY_DAYS; d >= 0; d--) {
      const nightly = T0 - d * DAY - 6 * HOUR;
      if (nightly > DATA_START) events.push({ repo, at: nightly, event: 'schedule', branch: 'main', sha: hex(40) });
      // The merge rate grows over the history: agents merge more every day.
      const ramp = 0.35 + 0.65 * (1 - d / HISTORY_DAYS);
      const merges = Math.round(between(perDay[0], perDay[1]) * ramp);
      for (let i = 0; i < merges; i++) {
        let at = T0 - d * DAY - between(0, DAY);
        if (at < DATA_START + HOUR) continue;
        if (rnd() > diurnal(at) + 0.25) at -= between(2, 6) * HOUR;
        if (at > T0 - 25 * MIN || at < DATA_START + HOUR) continue;
        let branch = pick(BRANCHES);
        if (repo === 'acme/web' && d === 3 && i === 0) branch = HOSTILE_BRANCH;
        const prRuns = rnd() < 0.5 ? 1 : 2;
        for (let p = 0; p < prRuns; p++) {
          const pat = at - between(20, 150) * MIN * (prRuns - p);
          if (pat > DATA_START) events.push({ repo, at: pat, event: 'pull_request', branch, sha: hex(40) });
        }
        events.push({ repo, at, event: 'push', branch: 'main', sha: hex(40) });
      }
    }
  }
  // Current activity: a burst of PRs so some jobs are running and some wait.
  if (HEALTHY) {
    events.push({ repo: 'acme/web', at: T0 - 3 * MIN, event: 'pull_request', branch: 'feat/dark-mode', sha: hex(40) });
  } else {
    events.push({ repo: 'acme/web', at: T0 - 7 * MIN, event: 'pull_request', branch: 'agent/add-metrics', sha: hex(40) });
    events.push({ repo: 'acme/web', at: T0 - 4 * MIN, event: 'pull_request', branch: 'feat/dark-mode', sha: hex(40) });
    events.push({ repo: 'acme/web', at: T0 - 90 * S, event: 'pull_request', branch: 'agent/retry-queue', sha: hex(40) });
    events.push({ repo: 'acme/api', at: T0 - 5 * MIN, event: 'pull_request', branch: 'fix/cache-key', sha: hex(40) });
    events.push({ repo: 'acme/web', at: T0 - 12 * MIN, event: 'push', branch: 'main', sha: hex(40) });
  }
  events.sort((a, b) => a.at - b.at);
  for (const e of events) {
    const wfs = Object.keys(WORKFLOWS[e.repo]);
    simulateRun(e.repo, wfs[0], e.at, e.event, e.branch, e.sha);
    if (e.event === 'push' && (e.repo === 'acme/web' || rnd() < 0.35)) {
      simulateRun(e.repo, wfs[1], e.at + between(1, 3) * S, 'push', 'main', e.sha);
    }
  }
  // mini-1 drains while its managed runner runs a long job.
  const d1 = DRAINS.get('m-7f3a1c20');
  if (d1) {
    const runner = RUNNERS.find(r => r.name === 'mini-1-a1b2');
    const created = d1.from - 3 * MIN;
    const start = Math.max(created + 40 * S, runnerFree.get(runner.name) || 0);
    const sha = hex(40);
    const run = { id: nextRunID += 17, repo: 'acme/web', workflow: 'CI', event: 'pull_request', branch: 'feat/billing-export', sha, created, attempt: 1 };
    RUNS.push(run);
    JOBS.push({
      id: nextJobID += 11, run_id: run.id, run_attempt: 1, repo: 'acme/web', workflow: 'CI', name: 'e2e (safari)', branch: run.branch,
      event: run.event, head_sha: sha, created, kind: 'mac', start, end: T0 + 25 * MIN, conclusion: 'success', labels: MAC, runner, machine: runnerMachine(runner),
    });
    runnerFree.set(runner.name, T0 + 25 * MIN);
  }
  if (HELD[SCENARIO]?.jobs) {
    const created = T0 - 12 * MIN, sha = 'cd'.repeat(20);
    const run = { id: nextRunID += 17, repo: 'acme/web', workflow: 'CI', event: 'pull_request', branch: 'feat/dark-mode', sha, created, attempt: 1 };
    RUNS.push(run);
    for (let n = 1; n <= 6; n++) {
      // 1 to 4 run on build-1's first four runners; 5 and 6 wait.
      const waits = n > 4, runner = RUNNERS.find(r => r.name === `build-1-${waits ? 5 : n}`), at = waits ? T0 - 2 * MIN : created;
      JOBS.push({ id: nextJobID += 11, run_id: run.id, run_attempt: 1, repo: run.repo, workflow: run.workflow, name: `build (${n})`, branch: run.branch,
        event: run.event, head_sha: sha, created: at, kind: 'linux', start: waits ? T0 + DAY : at + 5 * S, end: T0 + 2 * DAY, conclusion: 'success',
        labels: [...LNX, HELD[SCENARIO].jobs], runner, machine: runnerMachine(runner) });
    }
  }
  // The demo always has a finished fleet job in its last hour: the history
  // alone leaves none at some times of day, and 1h would read 0 minutes. No
  // rnd() here, so the rest of the fleet's history does not move.
  if (!JOBS.some(j => j.machine && !j.skipped && j.created >= T0 - 55 * MIN && j.end <= T0)) {
    for (let ago = 10; ago <= 50; ago++) {
      const created = T0 - ago * MIN, start = created + 5 * S, end = start + 90 * S;
      const runner = eligibleRunners('acme/web', 'linux', created)
        .find(r => JOBS.every(j => j.runner !== r || j.end <= created || j.start >= end));
      if (!runner) continue;
      const sha = 'ab'.repeat(20);
      const run = { id: nextRunID += 17, repo: 'acme/web', workflow: 'CI', event: 'push', branch: 'main', sha, created, attempt: 1 };
      RUNS.push(run);
      JOBS.push({
        id: nextJobID += 11, run_id: run.id, run_attempt: 1, repo: run.repo, workflow: run.workflow, name: 'lint', branch: run.branch,
        event: run.event, head_sha: sha, created, kind: 'linux', start, end, conclusion: 'success', labels: LNX, runner, machine: runnerMachine(runner),
      });
      break;
    }
  }
  // Jobs cancelled while they waited: replaced by a push and by a second
  // run of the same commit, and by hand. No rnd(), as above.
  if (!HEALTHY) {
    const cancelled = (by, kind, repo, branch, event, created, end, sha, names) => {
      const run = { id: nextRunID += 17, repo, workflow: Object.keys(WORKFLOWS[repo])[0], event, branch, sha, created, attempt: 1 };
      RUNS.push(run);
      for (const name of names) {
        const id = nextJobID += 11;
        JOBS.push({ id, run_id: run.id, run_attempt: 1, repo, workflow: run.workflow, name, branch, event: run.event, head_sha: sha,
          created, start: end, end, neverStarted: true, conclusion: 'cancelled', labels: kind });
        CANCELLED_WAITING.set(id, by);
      }
    };
    const next = branch => RUNS.findLast(r => r.branch === branch && r.workflow === Object.keys(WORKFLOWS[r.repo])[0] && r.created >= T0 - 7 * MIN);
    const push = next('agent/add-metrics'), again = next('agent/retry-queue');
    if (push) cancelled('superseded', LNX, push.repo, push.branch, push.event, push.created - 390 * S, push.created + S, 'cd'.repeat(20), ['lint', 'unit (linux)']);
    if (again) cancelled('superseded', LNX, again.repo, again.branch, again.event, again.created - 250 * S, again.created + S, again.sha, ['unit (linux)']);
    cancelled('not_superseded', MAC, 'acme/api', 'fix/cache-key', 'pull_request', T0 - 55 * MIN, T0 - 44 * MIN, 'ef'.repeat(20), ['ios-client']);
  }
  // Defence in depth: one non-GitHub URL that must not become a link.
  const victim = JOBS.find(j => j.repo === 'acme/api' && j.created < T0 - 4 * DAY && !j.skipped);
  if (victim) victim.badURL = true;
})();

// ---------------------------------------------------------------------------
// Job view at time `now`

function jobAt(j, now) {
  if (j.created > now) return null;
  const out = {
    id: j.id, run_id: j.run_id, repo: j.repo, workflow: j.workflow, name: j.name,
    branch: j.branch, event: j.event, head_sha: j.head_sha,
    status: 'completed', created_at: iso(j.created), started_at: null, completed_at: null,
    queue_s: null, duration_s: null, runner_id: null,
  };
  if (j.run_attempt > 1) out.run_attempt = j.run_attempt;
  out.html_url = j.badURL ? 'javascript:alert(1)' : `https://github.com/${j.repo}/actions/runs/${j.run_id}/job/${j.id}`;
  if (j.skipped) {
    out.conclusion = 'skipped';
    out.started_at = out.completed_at = iso(j.created);
    return out;
  }
  if (j.labels) out.labels = j.labels;
  if (j.start > now) {
    out.status = 'queued';
    return out;
  }
  if (j.neverStarted) { // no runner took it: it waited until it was cancelled
    out.conclusion = j.conclusion;
    out.completed_at = iso(j.end);
    out.queue_s = Math.round((j.end - j.created) / S);
    return out;
  }
  out.started_at = iso(j.start);
  out.queue_s = Math.round((j.start - j.created) / S);
  if (j.kind === 'hosted') {
    out.runner_id = 900000 + (j.id % 5000);
    out.runner_name = `GitHub Actions ${(j.id % 90) + 10}`;
    out.runner_group = 'GitHub Actions';
    out.ran_on = 'hosted';
    out.provider = 'github';
  } else if (j.kind === 'provider') {
    const p = PROVIDER_RUNNERS[j.provider];
    out.runner_id = 700000 + (j.id % 5000);
    out.runner_name = p.group === 'GitHub Actions' ? `GitHub Actions ${(j.id % 90) + 10}` : `${p.runner || p.label}-${(j.id % 46656).toString(36)}`;
    out.runner_group = p.group;
    out.ran_on = p.group === 'GitHub Actions' ? 'hosted' : 'other';
    out.provider = j.provider;
  } else if (j.kind === 'own') {
    // One Benchmarks column each.
    const n = j.id % OWN_RUNNERS;
    out.runner_id = 4401 + n;
    out.runner_name = `staging-runner-${n + 1}`;
    out.runner_group = 'Default';
    out.ran_on = out.provider = 'own-no-agent';
  } else if (j.runner) {
    out.runner_id = j.runner.github_runner_id;
    out.runner_name = j.runner.name;
    out.runner_group = 'Default';
    out.ran_on = 'fleet';
    out.provider = 'fleet';
    const m = j.machine;
    out.machine_id = m.id;
    out.machine_name = m.display_name;
  }
  applyRules(out);
  if (j.end > now) {
    out.status = 'in_progress';
    return out;
  }
  out.completed_at = iso(j.end);
  out.duration_s = Math.round((j.end - j.start) / S);
  out.conclusion = j.conclusion;
  return out;
}

// ---------------------------------------------------------------------------
// State

const state = {
  authed: sessionStorage.getItem('agentsmith.mock.authed') !== '0',
  cur: null, // settings of the current scenario, set per request
  settings: {
    watched_repos: ['acme/web', 'acme/api'],
    poll_interval_s: 60,
    github_requests_per_hour: 0,
    github_app_requests_per_hour: 0,
    backfill_hours: 72,
    merges_per_day_target: 0,
    provider_rules: [],
    vm_prices: [],
    vm_limit: scalerLimit(SCENARIO),
    scaler: scalerSettings(SCENARIO),
    // ?mock=costs lists two machines of its own; the rest of the scaler is the default.
    ...(SCENARIO === 'costs' ? { ...COST_SETTINGS, scaler: { ...scalerSettings(''), ...COST_SETTINGS.scaler } } : {}),
    burst: burstSettings(SCENARIO),
    github_token_set: true,
    provision_token_set: false,
    ...burstCredentials(SCENARIO),
    mcp_operate: false,
    public_url: PUBLIC_URL,
  },
};
if (SCENARIO === 'costs') seedBill(Date.now());
// The empty scenario has its own settings, so setup can leave the empty state.
state.emptySettings = { ...state.settings, watched_repos: [], github_token_set: false, provision_token_set: false };

function scenarioData(mode) {
  if (mode === 'empty') {
    return { machines: [], runners: [], jobs: [] };
  }
  return { machines: MACHINES.filter(m => !m.revoked), runners: RUNNERS.filter(r => !runnerMachine(r).revoked), jobs: JOBS };
}

const WIN = { '1h': 3600, '24h': 86400, '7d': 7 * 86400, '14d': 14 * 86400, '30d': 30 * 86400 };
function windowOf(q, def = '24h') {
  const w = q.get('window') || def;
  if (!(w in WIN)) throw new ApiError(400, 'bad_request', 'window must be one of 1h, 24h, 7d, 14d, 30d');
  return w;
}

// ---------------------------------------------------------------------------
// Analytics helpers

function pctl(values, p) {
  const v = values.filter(x => typeof x === 'number').sort((a, b) => a - b);
  if (!v.length) return null;
  const idx = (p / 100) * (v.length - 1);
  const lo = Math.floor(idx), hi = Math.ceil(idx);
  return Math.round((v[lo] + (v[hi] - v[lo]) * (idx - lo)) * 10) / 10;
}
// The mean of the numbers among values, null with none (never 0).
function mean(values) {
  const v = values.filter(x => typeof x === 'number');
  return v.length ? round1(v.reduce((a, x) => a + x, 0) / v.length) : null;
}
const round1 = v => (v === null || v === undefined ? null : Math.round(v * 10) / 10);
const round2 = v => Math.round(v * 100) / 100;

function successPct(jobs) {
  let ok = 0, all = 0;
  for (const j of jobs) {
    if (j.status !== 'completed') continue;
    if (j.conclusion === 'success') { ok++; all++; }
    else if (j.conclusion === 'failure' || j.conclusion === 'timed_out') all++;
  }
  return all ? round1((ok / all) * 100) : null;
}

// The jobs that count in every wait figure (SPEC.md §6 "Which waits count",
// the server's store.Waits): started on one of your own runners, or cancelled
// before a runner took it, by when the wait ended (`ended`).
function waitsIn(data, from, now, only, views) {
  const out = [];
  for (const j of views || data.jobs) {
    const v = views ? j : jobAt(j, now);
    if (!v || v.copied || v.conclusion === 'skipped' || typeof v.queue_s !== 'number' || v.queue_s < 0 || !inFilter(only, v.repo)) continue;
    const cancelled = CANCELLED_WAITING.has(v.id);
    if (cancelled && !v.queue_s) continue;
    if (!cancelled && v.ran_on !== 'fleet' && v.ran_on !== 'own-no-agent') continue;
    const ended = Date.parse(cancelled ? v.completed_at : v.started_at);
    if (ended >= from && ended <= now) out.push({ ...v, ended });
  }
  return out;
}

// Of the queue times, those over 5 minutes, and their share.
function over5m(queues) {
  const qs = queues.filter(q => typeof q === 'number'), n = qs.filter(q => q > 300).length;
  return { n, pct: qs.length ? round1((n / qs.length) * 100) : null, of: qs.length };
}

// waits: the queue times' own jobs (waitsIn), not in the other numbers.
function summary(jobs, waits = []) {
  const done = jobs.filter(j => j.status === 'completed');
  const queues = waits.map(j => j.queue_s);
  const over = over5m(queues);
  const by = kind => waits.filter(j => CANCELLED_WAITING.get(j.id) === kind).length;
  return {
    count: jobs.length,
    success_pct: successPct(jobs),
    minutes: round1(done.reduce((a, j) => a + (j.duration_s || 0), 0) / 60),
    queue_p5_s: pctl(queues, 5),
    queue_p10_s: pctl(queues, 10),
    queue_mean_s: mean(queues),
    cancelled_waiting: { count: waits.filter(j => CANCELLED_WAITING.has(j.id)).length, superseded: by('superseded'), not_superseded: by('not_superseded') },
    duration_p5_s: pctl(done.map(j => j.duration_s), 5),
    duration_p10_s: pctl(done.map(j => j.duration_s), 10),
    queue_p50_s: pctl(queues, 50),
    queue_p95_s: pctl(queues, 95),
    queue_p99_s: pctl(queues, 99),
    duration_p50_s: pctl(done.map(j => j.duration_s), 50),
    duration_p95_s: pctl(done.map(j => j.duration_s), 95),
    duration_p99_s: pctl(done.map(j => j.duration_s), 99),
    duration_mean_s: mean(done.map(j => j.duration_s)),
    duration_max_s: pctl(done.map(j => j.duration_s), 100), duration_jobs: done.filter(j => typeof j.duration_s === 'number').length,
    failed: done.filter(j => j.conclusion === 'failure' || j.conclusion === 'timed_out').length, cancelled: done.filter(j => j.conclusion === 'cancelled').length,
    queue_jobs: over.of, queue_over_5m: over.n, queue_over_5m_pct: over.pct,
  };
}

// Raw jobs that count in a window (created in it, not skipped), as views.
function jobsInWindow(data, from, now) {
  const out = [];
  for (const j of data.jobs) {
    if (j.created < from || j.created > now) continue;
    const v = jobAt(j, now);
    if (v) out.push(v);
  }
  return out;
}

function machineOnline(m, now) {
  return !m.offlineSince || now < m.offlineSince;
}

function runnerListening(r, at) {
  const m = runnerMachine(r);
  if (!machineOnline(m, at) || at < DATA_START) return false;
  if (r.failingSince && at >= r.failingSince) return false;
  const stop = drainStop(r);
  if (stop && at >= stop) return false;
  return true;
}

function overlap(a0, a1, b0, b1) {
  return Math.max(0, Math.min(a1, b1) - Math.max(a0, b0));
}

// Fleet jobs sorted by start, for fast overlap queries.
const FLEET = JOBS.filter(j => j.machine && !j.skipped).sort((a, b) => a.start - b.start);
const MAX_DUR = FLEET.reduce((a, j) => Math.max(a, j.end - j.start), 0);
function firstStartAtOrAfter(t) {
  let lo = 0, hi = FLEET.length;
  while (lo < hi) {
    const mid = (lo + hi) >> 1;
    if (FLEET[mid].start < t) lo = mid + 1; else hi = mid;
  }
  return lo;
}

// Average busy runners on machines (null = all) in [b0, b1).
function busyAvg(data, b0, b1, machineIds, now) {
  if (!data.jobs.length) return 0;
  let busy = 0;
  for (let i = firstStartAtOrAfter(b0 - MAX_DUR); i < FLEET.length; i++) {
    const j = FLEET[i];
    if (j.start >= b1) break;
    if (machineIds && !machineIds.has(j.machine.id)) continue;
    if (j.start >= b1 || j.start > now) continue;
    const end = Math.min(j.end, now);
    if (end <= b0) continue;
    busy += overlap(j.start, end, b0, b1);
  }
  return busy / (b1 - b0);
}

function onlineAvg(data, b0, b1, machineIds) {
  const mid = (b0 + b1) / 2;
  let n = 0;
  for (const r of data.runners) {
    const m = runnerMachine(r);
    if (machineIds && !machineIds.has(m.id)) continue;
    if (runnerListening(r, mid)) n++;
  }
  return n;
}

// Buckets covering [now - window, now), clipped at both ends so the oldest
// partial bucket is kept. Each is [b0, b1, alignedStart].
function buckets(win, now, size) {
  const from = now - WIN[win] * S;
  const out = [];
  for (let b = Math.floor(from / size) * size; b < now; b += size) {
    const b0 = Math.max(b, from), b1 = Math.min(b + size, now);
    if (b1 > b0) out.push([b0, b1, b]);
  }
  return out;
}

// Sample-based numbers cover at most 7 days (SPEC §6); echo the effective window.
// Machine samples are kept 7 days: a longer window's sample-based fields
// cover the last 7 days (SPEC.md §5.2).
function sampleWindow(win) {
  return WIN[win] > WIN['7d'] || win === '90d' ? '7d' : win;
}

// The Overview's windows (SPEC.md §7): the shared ones plus 90d, offered
// once job history reaches back 60 days.
const OVERVIEW_WIN = { ...WIN, '90d': 90 * 86400 };
function overviewWindowOf(q) {
  const w = q.get('window') || '24h';
  if (!Object.hasOwn(OVERVIEW_WIN, w)) throw new ApiError(400, 'bad_request', 'window must be one of 1h, 24h, 7d, 14d, 30d, 90d');
  return w;
}

// Runner counts and queue time can use different steps. Even without archived samples, a
// whole UTC hour starting before the raw cutoff aligns both grids.
function overviewBins(from, to, step, aligned) {
  const origin = aligned ? Math.floor(from / step) * step : from;
  const bins = [];
  for (let t = origin; t < to; t += step) bins.push([Math.max(t, from), Math.min(t + step, to)]);
  // A preset includes events at the right endpoint in the last bucket.
  const at = t => Math.min(bins.length - 1, Math.floor((t - origin) / step));
  return { bins, at };
}

function customRawStep(span) {
  if (span <= 30 * MIN) return 10 * S;
  if (span <= 4 * HOUR) return MIN;
  if (span <= DAY) return 5 * MIN;
  if (span <= 3 * DAY) return 15 * MIN;
  return 30 * MIN;
}

function runnerStep(win, span, aligned) {
  if (span > 30 * DAY) return 6 * HOUR;
  if (span > 14 * DAY) return 3 * HOUR;
  if (aligned || span > 7 * DAY) return HOUR;
  if (win === 'custom') return customRawStep(span);
  if (win === '1h') return MIN;
  return win === '24h' ? 5 * MIN : HOUR;
}

function queueTimeStep(span) {
  if (span <= 30 * MIN) return MIN;
  if (span <= HOUR) return 5 * MIN;
  if (span <= 4 * HOUR) return 10 * MIN;
  if (span <= DAY) return HOUR;
  if (span <= 3 * DAY) return 3 * HOUR;
  if (span <= 14 * DAY) return 6 * HOUR;
  if (span <= 30 * DAY) return 12 * HOUR;
  return DAY;
}

function overviewPeriod(q, now) {
  const end = Math.floor(now / S) * S, cutoff = end - 7 * DAY;
  const custom = q.has('from') || q.has('to');
  const win = custom ? 'custom' : overviewWindowOf(q);
  const instant = key => {
    const values = q.getAll(key), t = Date.parse(values[0]);
    return values.length === 1 && Number.isFinite(t) && values[0].length === 20 && iso(t) === values[0] ? t : NaN;
  };
  const from = custom ? instant('from') : end - OVERVIEW_WIN[win] * S;
  const to = custom ? instant('to') : end, span = to - from;
  if (custom && (q.has('window') || !(from >= 0 && span >= 10 * S && span <= 90 * DAY && to <= end))) {
    throw new ApiError(400, 'bad_request', 'Use from and to in whole UTC seconds instead of window, 10s to 90d apart, ending no later than now.');
  }
  const aligned = Math.ceil(from / HOUR) * HOUR + HOUR <= Math.min(to, Math.ceil(cutoff / HOUR) * HOUR);
  const sampleFrom = Math.max(from, cutoff);
  const step = runnerStep(win, span, aligned);
  const queueStep = queueTimeStep(span);
  const chart = overviewBins(from, to, step, aligned);
  // Calculate utilization and coverage just as for the retained range alone.
  const stats = sampleFrom === from ? chart.bins : overviewBins(sampleFrom, to, custom ? customRawStep(to - sampleFrom) : HOUR, false).bins;
  const range = custom ? { from: iso(from), to: iso(to), step_s: step / S, sample_from: sampleFrom < to ? iso(sampleFrom) : null } : null;
  return { win, from, to, last: custom ? to - S : to, step, cutoff, sampleFrom, range, chart, stats, queue: overviewBins(from, to, queueStep, aligned) };
}

function offeredWindows(oldest, now) {
  const out = ['1h', '24h', '7d', '14d', '30d'];
  if (oldest !== null && oldest <= now - 60 * DAY) out.push('90d');
  return out;
}

// Overview.queue_trend (SPEC.md §5.2): one entry per UTC day of the window.
// n and the percentiles from the queue tile's waits, by the day each ended; a
// day with none is a gap (null). starts: fleet jobs (any creation time) that
// started in [from, last], by start day, as the server's FleetStarts.
function queueTrend(waits, { from, last, to }, starts) {
  const dayOf = t => Math.floor(t / DAY) * DAY;
  const first = dayOf(from), final = dayOf(last);
  const days = [];
  for (let t = first; t <= final; t += DAY) days.push({ t, q: [], started: 0 });
  const at = t => days[Math.floor((t - first) / DAY)];
  for (const w of waits) at(w.ended).q.push(w.queue_s);
  for (const st of starts) at(st).started++;
  return days.map(d => {
    const out = { day: new Date(d.t).toISOString().slice(0, 10), jobs_started: d.started, n: d.q.length,
      p50_s: pctl(d.q, 50), p95_s: pctl(d.q, 95), p99_s: pctl(d.q, 99), over_5m: over5m(d.q).n, over_5m_pct: over5m(d.q).pct };
    if (d.t < from || d.t + DAY > to) out.partial = true;
    return out;
  });
}

// Did machine m report samples at b0? Offline time and time before the
// history starts have none.
function hasSamples(m, b0) {
  return b0 >= DATA_START && b0 >= m.created_at && machineOnline(m, b0) && !inOutage(b0);
}

// A drain interval runs from the request to its end (SPEC §6); an
// overridden drain ended when the machine undrained locally. Ended drains
// keep their closed interval, so history does not change on undrain.
function inDrain(m, t) {
  // Buckets and the server's drain intervals use whole Unix seconds.
  const covers = (from, to) => t >= Math.floor(from / S) * S && (!to || t < Math.floor(to / S) * S);
  const d = DRAINS.get(m.id);
  if (d && covers(d.from, d.overriddenAt)) return true;
  return (DRAIN_HISTORY.get(m.id) || []).some(iv => covers(iv.from, iv.to));
}

// Machines whose runner samples count at b0: sampled and not draining.
// Drains clip the runner series only; host telemetry (CPU) is kept whole.
function runnerEligible(machines, b0) {
  return new Set(machines.filter(m => hasSamples(m, b0) && !inDrain(m, b0)).map(m => m.id));
}

function cpuFor(m, busyFrac, b0) {
  return Math.max(0.5, Math.min(100, m.idle + busyFrac * 78 + wobble(b0 / 600000 + m.perf) * 4));
}

// Utilization weights each bucket by its length. Coverage is observed
// machine-seconds / (window x machines), so one chatty host cannot hide gaps
// on another (SPEC §6).
function utilFrom(series, machines) {
  let busy = 0, online = 0, seen = 0, possible = 0;
  for (const p of series) {
    const dt = p.b1 - p.b0;
    busy += p.busy * dt; online += p.online * dt;
    for (const m of machines) {
      possible += dt;
      if (hasSamples(m, p.b0)) seen += dt;
    }
  }
  return { util: online > 0 ? round1((busy / online) * 100) : null, coverage: possible ? round1((seen / possible) * 100) : 0 };
}

// ---------------------------------------------------------------------------
// Endpoints

function me() {
  return { authenticated: true, version: SERVER_VERSION, public_url: PUBLIC_URL };
}

function githubStatus(now) {
  const token = tokenSource(now);
  if (!token) return loginStatus(now);
  if (!token.in_use && token.fallback === 'none') {
    return { configured: false, stale: true, last_success_at: iso(now - 26 * MIN), watched_repos: state.cur.watched_repos.length, token_source: token, retry_pending: !!gh.retrying };
  }
  return {
    configured: true, source: token.in_use ? 'app_token' : token.fallback, watched_repos: state.cur.watched_repos.length,
    last_success_at: iso(now - 23 * S), queue: { interval_s: token.in_use ? 60 : 120, read_at: iso(now - 23 * S) }, rate_remaining: token.in_use ? 4310 : 4812, token_source: token, retry_pending: !!gh.retrying,
    poll_interval_s: syncLimits().poll_interval_s, requests_per_hour: syncLimits().requests_per_hour, requests_used: requestsUsed(),
  };
}

function requestsUsed() {
  const cap = syncLimits().requests_per_hour;
  return { sync: 212, sync_cap: cap, queue: 96, queue_cap: appTokenInUse() ? Math.min(cap, 3000) : cap };
}

function loginStatus(now) {
  const f = typeof gh !== 'undefined' && gh.flow;
  const confirmPending = !!(f && f.candidate && f.state === 'awaiting_confirmation');
  if (confirmPending && !(state.cur === state.settings && gh.conn === 'connected')) {
    return { configured: false, stale: true, last_success_at: iso(now - 40 * MIN), confirm_pending: true, watched_repos: state.cur.watched_repos.length };
  }
  if (!state.cur.github_token_set && !(state.cur === state.settings && gh.conn === 'connected')) {
    return { configured: false, stale: true, ...(state.cur === state.settings ? { last_success_at: iso(now - 40 * MIN) } : {}), watched_repos: state.cur.watched_repos.length };
  }
  if (gh.pauseUntil > now && gh.conn === 'connected') {
    return {
      configured: true, stale: true, watched_repos: state.cur.watched_repos.length,
      last_success_at: iso(now - 40 * MIN), next_retry_at: iso(gh.pauseUntil),
      pause_reason: 'github_reserve', rate_remaining: 70, poll_interval_s: syncLimits().poll_interval_s, requests_per_hour: syncLimits().requests_per_hour, requests_used: requestsUsed(), retry_pending: !!gh.retrying,
    };
  }
  return {
    configured: true,
    watched_repos: state.cur.watched_repos.length,
    last_success_at: iso(now - 23 * S),
    queue: { interval_s: 120, read_at: iso(now - 23 * S) },
    rate_remaining: 4812,
    ...(SCENARIO === 'slowed' ? { last_success_at: iso(now - 90 * S), rate_remaining: 1810, slowed_by: 'github_reserve', next_sync_at: iso(now + 3.5 * MIN), current_until: iso(now + 5.5 * MIN) } : {}),
    poll_interval_s: syncLimits().poll_interval_s,
    requests_per_hour: syncLimits().requests_per_hour,
    requests_used: requestsUsed(),
  };
}

const OVERVIEW_FLEET_WIDE = ['machines', 'runners', 'utilization_pct', 'coverage_pct', 'agents', 'draining', 'exposed', 'setup',
  'timeseries.busy_runners', 'timeseries.online_runners', 'timeseries.cpu_pct', 'timeseries.idle_cant_take',
  'timeseries.from_jobs.busy_runners', 'waiting.idle_runners', 'waiting.reserved_labels'];
// Those a runner filter narrows (the server's overviewRunnerScoped).
const OVERVIEW_RUNNER_SCOPED = /^(machines|runners|utilization_pct|coverage_pct|timeseries\..*|waiting\..*)$/;

// Both demos use the same job records before and after a zoom.
function overviewJobs(data, period, now, only, fixture) {
  const { from, to, last, step, range } = period;
  const github = fixture?.github || githubStatus(now);
  const source = fixture?.jobs || data.jobs;
  const selected = only ? source.filter(j => inFilter(only, j.repo)) : source;
  // History is project-wide, even when the selection has no starts.
  const historyStart = fixture ? waitingHistoryStart(selected)
    : selected.length ? iso(Math.min(...selected.map(j => j.created))) : null;
  // A start or wait end can fall inside even when creation was earlier.
  // Avoid constructing job views for runs entirely outside the selection.
  const rows = fixture ? selected : selected.filter(j => !j.skipped && j.end >= from - S && j.created <= now && Math.min(j.start, j.created) < last + S)
    .map(j => jobAt(j, now));
  const first = iso(from), earliest = iso(from - 35 * DAY), latest = iso(last);
  const records = rows.filter(j => !j.copied && j.conclusion !== 'skipped' && (!j.completed_at || j.completed_at >= first)
    && (j.created_at <= latest || (j.started_at && j.started_at <= latest)));
  const candidates = records.filter(j => j.created_at >= earliest && j.created_at <= latest);
  const all = candidates.filter(j => j.created_at >= first);
  const fleet = all.filter(j => j.ran_on === 'fleet');
  const waits = waitsIn(data, from, last, only, candidates);
  const outsideFrom = github.configured && historyStart ? Date.parse(historyStart) : Infinity;
  const { activity, times, starts } = chartJobs(records, waits, period, outsideFrom, range ? earliest : first);
  const jobs = summary(fleet, waits), providers = providerUsage(all);
  const minutesOn = kind => round1(all.filter(j => j.ran_on === kind && j.status === 'completed').reduce((a, j) => a + (j.duration_s || 0), 0) / 60);
  const recent = all.filter(j => j.completed_at)
    .sort((a, b) => b.completed_at.localeCompare(a.completed_at) || b.id - a.id).slice(0, 20);
  const fields = {
    github, history_start: historyStart,
    chart_end: iso(to), chart_step_s: step / S, ...(range && { range }),
    queue_times: times, queue_trend: to - from >= 14 * DAY ? queueTrend(waits, period, starts) : [],
    jobs, recent, hosted_minutes: minutesOn('hosted'),
    other_minutes: round1(minutesOn('other') + minutesOn('own-no-agent')),
    providers, runner_minutes: runnerMinutes(jobs.minutes, providers),
  };
  return { fleet, activity, fields };
}

// Assign each event once. Only a run spanning buckets visits more than
// one, weighted by the actual length of each clipped interval.
function chartJobs(records, waits, { chart, queue, from, to, last, cutoff }, outsideFrom, createdFrom) {
  const activity = chart.bins.map(() => ({ jobs_started: 0, outside_busy_runners: 0 }));
  const groups = queue.bins.map(() => ({ values: [], started: 0 }));
  const starts = [];
  // OverviewJobStarts counts all providers, with a creation lookback
  // only for custom ranges. FleetStarts has no creation bound.
  const createdTo = iso(last);
  for (const w of waits) groups[queue.at(w.ended)].values.push(w.queue_s);
  for (const j of records) {
    if (!j.started_at) continue;
    const s = Date.parse(j.started_at);
    if (s > last) continue;
    if (s >= from) {
      if (j.created_at >= createdFrom && j.created_at <= createdTo) activity[chart.at(s)].jobs_started++;
      if (j.ran_on === 'fleet') {
        starts.push(s);
        groups[queue.at(s)].started++;
      }
    }
    if (outsideFrom >= to || !j.provider || j.provider === 'fleet' || j.created_at > createdTo || Date.parse(j.created_at) < from - 3 * DAY) continue;
    const e = j.completed_at ? Date.parse(j.completed_at) : to;
    for (let i = chart.at(Math.max(s, from)); i < chart.bins.length; i++) {
      const [a, b] = chart.bins[i];
      if (a >= e) break;
      activity[i].outside_busy_runners += overlap(s, e, a, b) / (b - a);
    }
  }
  // Keep the bucket containing the first job. Earlier buckets, including
  // one ending exactly at history_start, have no outside-runner evidence.
  activity.forEach((p, i) => {
    p.outside_busy_runners = chart.bins[i][1] > outsideFrom ? round2(p.outside_busy_runners) : null;
  });
  // The demo keeps no hourly history: everything before the raw cutoff is
  // what the server calls "before recording" (SPEC §6 "Rebuilt from job
  // records"). One look a minute at the waits, like the server.
  activity.forEach((p, i) => {
    const [a, b] = chart.bins[i];
    if (b > cutoff || b <= outsideFrom) return;
    const busy = records.filter(j => j.ran_on === 'fleet' && j.started_at && j.completed_at)
      .reduce((n, j) => n + overlap(Date.parse(j.started_at), Date.parse(j.completed_at), a, b), 0) / (b - a);
    const open = waits.map(w => [w.ended - w.queue_s * S, w.ended]).filter(([s, e]) => s < b && e > a);
    let most = 0, oldest = null;
    for (let t = a; open.length && t < b; t += MIN) {
      const now = open.filter(([s, e]) => s <= t && t < e);
      most = Math.max(most, now.length);
      for (const [s] of now) oldest = Math.max(oldest || 0, (t - s) / S);
    }
    p.from_jobs = { busy_runners: round2(busy), waiting_jobs: most, waiting_oldest_s: oldest };
  });
  const times = groups.map(({ values, started }, i) => {
    const n = values.length;
    return { t: iso(queue.bins[i][0]), n, jobs_started: started,
      p50_s: n >= 3 ? pctl(values, 50) : null, p95_s: n >= 20 ? pctl(values, 95) : null, p99_s: n >= 100 ? pctl(values, 99) : null };
  });
  return { activity, times, starts };
}

function overview(q, mode, now, period) {
  const { win: jobWin, sampleFrom: from, range: custom, chart, stats } = period;
  const win = sampleWindow(jobWin);
  const data = scenarioData(mode);
  const only = repoFilter(q);
  const filter = runnerFilter(q);
  const scope = selectedRunners(filter, only, data.runners, r =>
    RUNNER_GROUPS.find(g => g.owner === r.scope && g.members.includes(r.github_runner_id)));
  const machines = scope ? data.machines.filter(m => scope.some(r => runnerMachine(r) === m)) : data.machines;
  const selected = scope ? { ...data, machines, runners: scope } : data;
  const status = m => machineStatus(selected, m, now);
  // Machines with a drain that holds and their runners count as draining only (SPEC §6).
  const mc = { total: machines.length, online: 0, busy: 0, offline: 0, draining: 0 };
  for (const m of machines) {
    const st = status(m);
    if (drainHeld(m)) mc.draining++;
    else if (st === 'offline' && STOP_MARKS.has(m.id)) mc.stopped = (mc.stopped || 0) + 1;
    else if (st === 'offline') mc.offline++;
    else { mc.online++; if (st === 'busy') mc.busy++; }
  }
  const rc = { total: selected.runners.length, online: 0, busy: 0, offline: 0, draining: 0 };
  for (const r of selected.runners) {
    // Held on purpose, each runner once: draining, machine stopped, service stopped.
    if (drainHeld(runnerMachine(r))) rc.draining++;
    else if (status(runnerMachine(r)) === 'offline' && STOP_MARKS.has(runnerMachine(r).id)) rc.machine_stopped = (rc.machine_stopped || 0) + 1;
    else if (r.disabled) rc.stopped = (rc.stopped || 0) + 1;
    else if (runnerListening(r, now)) {
      rc.online++;
      if (runnerBusy(data, r, now)) rc.busy++;
    } else rc.offline++;
  }
  const { fleet, activity, fields } = overviewJobs(data, period, now, only);
  // Queue samples began 3 h before load (SPEC §6 "Waiting jobs"): earlier
  // buckets are "No data", never filled in.
  const { github } = fields;
  const interval = github.queue?.interval_s || 60;
  const firstRead = T0 - 3 * HOUR, readStep = interval * S;
  const expiredReads = Math.max(0, Math.ceil((period.cutoff - firstRead) / readStep));
  const queueSince = github.configured ? firstRead + expiredReads * readStep : Infinity;
  const queueUntil = github.stale ? Date.parse(github.last_success_at) || 0 : now;
  // The lane follows a project filter; can't-take is a runner band, fleet-wide.
  const queueJobs = data.jobs.filter(j => !j.skipped && j.start > queueSince && j.created <= now && inFilter(only, j.repo));
  const pic = waitingPicture(selected, now, only);
  if (scope) pic.waiting.scoped = true;
  const fleetPic = only && !custom ? waitingPicture(data, now) : pic;
  // Clip only the telemetry read. The timestamp and the job activity
  // still describe the whole bucket, including time before retention.
  const runnerSample = ([t, b1]) => {
    const b0 = Math.max(t, from);
    if (b0 >= b1) return { t, b0, b1, online: null, busy: null };
    // No eligible runner sample (none sampled, or all draining): no data
    // (null), never 0 (SPEC §5.2).
    const eligible = runnerEligible(machines, b0);
    const online = eligible.size ? onlineAvg(selected, b0, b1, eligible) : null;
    const busy = !eligible.size ? null : online ? busyAvg(data, b0, b1, eligible, now) : 0;
    return { t, b0, b1, online, busy: scope && busy !== null ? Math.min(online, busy) : busy };
  };
  const samples = chart.bins.map(runnerSample);
  const { util, coverage } = utilFrom(stats === chart.bins ? samples : stats.map(runnerSample), machines);
  const series = samples.map(({ t, b0, b1, online, busy }, i) => {
    let cpu = null;
    const ms = b0 < b1 ? machines.filter(m => hasSamples(m, b0)) : [];
    if (ms.length) {
      cpu = round1(ms.reduce((a, m) => {
        const ids = new Set([m.id]);
        const on = onlineAvg(data, b0, b1, ids);
        return a + cpuFor(m, on ? busyAvg(data, b0, b1, ids, now) / on : 0, b0);
      }, 0) / ms.length);
    }
    // Only a preset includes the current read. The simulator has no
    // historical measurements of idle runners unable to take a job.
    const live = !custom && b1 === period.to && !github.stale && github.configured;
    const queue = queueSamples(b0, Math.min(b1, queueUntil), queueJobs, queueSince, interval, live ? now : undefined);
    if (live && !scope) queue.idle_cant_take = fleetPic.waiting.idle_cant_take;
    if (scope && activity[i].from_jobs) activity[i].from_jobs.busy_runners = null;
    return { t: iso(t), ...activity[i],
      busy_runners: busy === null ? null : round2(busy), online_runners: round1(online), cpu_pct: cpu, ...queue };
  });
  // Live: active jobs from the last 72 h, independent of the window; the list stops at 200, the counts don't.
  const live = data.jobs.map(j => (j.created <= now && j.created >= now - 3 * DAY ? jobAt(j, now) : null)).filter(j => j && j.status !== 'completed' && inFilter(only, j.repo));
  live.sort((a, b) => (a.status === b.status ? b.created_at.localeCompare(a.created_at) : a.status === 'in_progress' ? -1 : 1));
  const serving = new Set(machinesList(new URLSearchParams(), mode).items.filter(isServing).map(m => m.id));
  const down = r => (r.stoppedAt && now >= r.stoppedAt) || (r.failingSince && now >= r.failingSince);
  const totals = openTotals(live, j => serving.has(j.machine_id) && !RUNNERS.some(r => r.github_runner_id === j.runner_id && down(r)));
  live.splice(LIVE_CAP);
  const allOldest = data.jobs.length ? Math.min(...data.jobs.map(j => j.created)) : null;
  const out = {
    window: jobWin,
    ...(mode === 'timing' && timingSummary(T0, period.from, period.to, pctl)),
    ...(scope && { runner_scope: runnerScope(filter, scope, data.runners, RUNNER_GROUPS) }),
    windows: offeredWindows(allOldest, now),
    sample_window: win,
    machines: mc,
    runners: rc,
    ...fields,
    utilization_pct: util,
    coverage_pct: coverage,
    running: live, live: totals,
    timeseries: series,
    ...(only ? { repos: [...only].sort(), fleet_wide: OVERVIEW_FLEET_WIDE.filter(f => !scope || !OVERVIEW_RUNNER_SCOPED.test(f)) } : {}),
    agents: agentCounts(data.machines, now),
    draining: data.machines.filter(hasDrain).map(m => drainSummary(m, drainView(data, m, now)))
      .sort((a, b) => a.machine_name.localeCompare(b.machine_name)),
    setup: setupFor(mode),
    exposed: HELD[SCENARIO]?.exposed ? data.machines.filter(m => m.id === 'm-1c5e9a37').map(m => ({ repo: 'acme/web', state: 'public', checked_at: iso(now - 20 * MIN),
      machines: [{ id: m.id, name: m.display_name, draining: drainHeld(m) }] })) : exposedFor(mode),
    waiting: pic.waiting,
    ...capabilities(pic.runners, pic.jobs, fleet),
    machine_alerts: diskAlerts(data.machines.map(m => machineView(data, m, now))),
  };
  if (pic.reserved) out.runners.reserved = pic.reserved;
  return markStale(out);
}

// Overview.waiting for the simulated fleet: confirmed jobs not started,
// and online runners of serving machines (mock_waiting.classify).
// only: a project filter (a Set of repos) or null: only its jobs wait.
// Runner orders per mock machine (#192): mini-1 takes orders for acme/api
// with the role size-s; the others take none.
const MOCK_ORDERS = { 'm-7f3a1c20': { 'acme/api': ['size-s'] } };
function runnerOrdersOf(data, m, now) {
  // As the server: a Windows machine is watch-only, with no command.
  if (m.host.os === 'windows' && mockAdmission()) return { state: 'unsupported', admission_closed: mockAdmission(), degraded: ['admin_pipe_taken', 'runners_pipe_taken'].includes(mockAdmission()) ? [mockAdmission()] : [], allow: [] };
  if (m.host.os === 'windows') return { state: 'unsupported', allow: [], allow_command: '' };
  const allow = MOCK_ORDERS[m.id] || {};
  const scopes = data.runners.filter(r => runnerMachine(r) === m && /^[^/]+\/[^/]+$/.test(r.scope || '')).map(r => r.scope);
  const repo = scopes[0] || '';
  const entries = Object.entries(allow).map(([entry, roles]) => ({ entry, roles }));
  // An allowed repo keeps its roles; otherwise the <size> placeholder.
  const roles = (repo && allow[repo]) || [];
  const o = {
    state: entries.length ? 'on' : 'off', allow: entries, repo: repo || undefined,
    allow_command: entries.length && !repo ? '' : `sudo agentsmith agent provision allow ${repo || 'OWNER/REPO'} --labels ${roles.length ? roles.join(',') : '<size>'}`,
    deny_commands: entries.map(e => `sudo agentsmith agent provision deny ${e.entry}`),
  };
  return withSuggestion(o, suggestionFor(waitingPicture(data, now).waiting, m.id));
}

// Consent suggestions for each waiting group (WaitingGroup.consent). hasDrain,
// not drainHeld: a machine undrained locally gets no order while the intent
// stands.
function consentHosts(data, now) {
  return data.machines.filter(m => machineOnline(m, now) && !hasDrain(m)).map(m => {
    const rs = data.runners.filter(r => runnerMachine(r) === m);
    return { machine_id: m.id, machine: m.display_name, os: osWord(m.host.os), arch: archWord(m.host.arch),
      idle: !rs.some(r => runnerBusy(data, r, now)), scopes: rs.map(r => r.scope || ''), reserved: rs.some(r => (r.labels || []).some(l => /(^|[-_.])releases?($|[-_.])/i.test(l))),
      pressure: [], orders: MOCK_ORDERS[m.id] || null };
  });
}

function waitingPicture(data, now, only = null) {
  const runners = data.runners
    .filter(r => !drainHeld(runnerMachine(r)) && machineOnline(runnerMachine(r), now) && runnerListening(r, now))
    .map(r => {
      const m = runnerMachine(r);
      return { machine_id: m.id, machine: m.display_name, os: osWord(m.host.os), arch: archWord(m.host.arch), scope: r.scope || '',
        labels: r.labels || r.github_labels || [], busy: runnerBusy(data, r, now), repos: verifiedRepos(r), pressure: { pressure: [] } };
    });
  const jobs = data.jobs.filter(j => !j.skipped && j.created <= now && j.created >= now - 3 * DAY && j.start > now && (!only || only.has(j.repo)))
    .map(j => ({ repo: j.repo, labels: j.labels || [], created: j.created }));
  const pic = classify(runners, jobs);
  pic.waiting = staleWaiting(pic.waiting, githubStatus(now));
  addConsent(pic.waiting, consentHosts(data, now));
  return { ...pic, runners, jobs };
}

function runnerBusy(data, r, now) {
  if (!r.name) return false;
  return data.jobs.some(j => j.runner === r && j.start <= now && j.end > now);
}

function machineStatus(data, m, now) {
  if (!machineOnline(m, now)) return 'offline';
  return data.runners.some(r => runnerMachine(r) === m && runnerListening(r, now) && runnerBusy(data, r, now)) ? 'busy' : 'online';
}

// The last check-in, on a whole second (as it serialises), and for an
// offline machine strictly before it went dark. The sample and the runner
// snapshot both use this one instant.
function lastCheckIn(m, now) {
  if (machineOnline(m, now)) return Math.floor(now / S) * S - ((Math.floor(now / S) % 9) + 1) * S;
  return Math.floor((m.offlineSince - 2 * S) / S) * S;
}

// ---------------------------------------------------------------------------
// Drain (SPEC.md §3.4): MachineDrain, DrainSummary, counts.

const RUNNER_WAITING = ['job', 'stopping', 'stuck', 'uncertain'];
const RUNNER_LISTENING = ['listening', 'wrapper'];

function runnerJobsNow(data, r, now) {
  return data.jobs.filter(j => j.runner === r && j.start <= now && j.end > now).map(j => jobAt(j, now));
}

// One runner's drain state now, from the simulation.
function drainRunner(data, m, r, d, now) {
  const out = { root_hash: r.root_hash, managed: !!r.managed, state: 'stopped' };
  if (r.name) out.name = r.name;
  const jobs = runnerJobsNow(data, r, now);
  if (d.kind === 'pending') return { ...out, state: '' };
  // Serving again by a local undrain: the agent reports no drain states.
  if (d.kind === 'overridden') return { ...out, state: '' };
  if (jobs.length) return { ...out, state: 'job', jobs };
  const stop = drainStop(r);
  if (r.managed && !r.stoppedAt) {
    if (stop && now >= stop + 30 * S) return { ...out, state: 'stopped', signalled_at: iso(stop - 5 * S) };
    if (stop) return { ...out, state: 'stopping', signalled_at: iso(stop - 5 * S) };
    return { ...out, state: runnerListening(r, now) ? 'stopping' : 'stopped' };
  }
  if (r.stoppedAt && now >= r.stoppedAt) return out;
  return { ...out, state: runnerListening(r, now) ? 'listening' : 'stopped' };
}

function drainView(data, m, now) {
  const d = DRAINS.get(m.id);
  if (!d) return null;
  const online = machineOnline(m, now);
  const lastSeen = lastCheckIn(m, now);
  const runners = data.runners.filter(r => runnerMachine(r) === m).map(r => drainRunner(data, m, r, d, online ? now : lastSeen));
  const out = {
    state: 'draining', until: d.until, rev: d.rev, requested_at: iso(d.from), requested_by: d.by,
    runners, jobs_started_since: data.jobs.filter(j => j.machine === m && j.start >= d.from && j.start <= now).length,
  };
  const age = now - d.from;
  if (d.kind === 'draining' && m.id === 'm-7f3a1c20') {
    // A stop that outlived its runner: removed after a possible interruption.
    const at = d.from + 50 * S;
    runners.push({
      root_hash: 'b7e6d5c4a3f2', name: 'mini-1-0e9d', managed: true, state: 'stopped', signalled_at: iso(at), interrupted: true,
      jobs: [{
        id: 33159990001, run_id: 11873499001, repo: 'acme/web', workflow: 'CI', name: 'unit (macos)', branch: 'agent/add-metrics', event: 'pull_request',
        status: 'completed', conclusion: 'cancelled', created_at: iso(at - 9 * S), started_at: iso(at - 2 * S), completed_at: iso(at + 3 * S),
        queue_s: 7, duration_s: 5, runner_id: 108, runner_name: 'mini-1-0e9d', runner_group: 'Default', ran_on: 'fleet',
        machine_id: m.id, machine_name: m.display_name, html_url: 'https://github.com/acme/web/actions/runs/11873499001/job/33159990001',
      }],
    });
  }
  const waiting = runners.filter(r => RUNNER_WAITING.includes(r.state)).length;
  const listening = runners.filter(r => RUNNER_LISTENING.includes(r.state)).length;
  switch (d.kind) {
    case 'pending':
      out.state = 'pending';
      out.reason = online ? (age < 12 * S ? 'waiting' : m.agent.protocol_version < 2 ? 'unsupported' : 'waiting') : 'offline';
      return out;
    case 'overridden':
      out.state = 'overridden';
      out.reported_at = iso(d.overriddenAt);
      break;
    case 'drained':
      out.state = 'drained';
      out.reported_at = iso(online ? lastSeen : lastSeen);
      out.drained_at = iso(d.drainedAt);
      break;
    default:
      out.reported_at = iso(lastSeen);
      if (d.kind === 'new' && online && age < 12 * S) {
        out.state = 'pending'; out.reason = m.agent.protocol_version < 2 ? 'unsupported' : 'waiting';
        delete out.reported_at;
        return out;
      }
      if (waiting) out.state = 'draining';
      else if (listening) { out.state = 'idle'; out.reason = runners.some(r => r.state === 'listening') ? 'listening' : 'wrapper'; }
      else if (d.kind === 'new' && age < 2 * MIN) { out.state = 'idle'; out.reason = 'quiet'; }
      else { out.state = 'drained'; out.drained_at = iso(d.from + 2 * MIN); }
  }
  if (!online) out.stale = true;
  if (!online && !out.reported_at) out.reported_at = iso(lastSeen);
  return out;
}

function drainSummary(m, d) {
  const out = {
    machine_id: m.id, machine_name: m.display_name, state: d.state, until: d.until,
    waiting: d.runners.filter(r => RUNNER_WAITING.includes(r.state)).length,
    listening: d.runners.filter(r => RUNNER_LISTENING.includes(r.state)).length,
  };
  if (d.reason) out.reason = d.reason;
  if (d.stale) out.stale = true;
  if (d.reported_at) out.reported_at = d.reported_at;
  return out;
}

const hasDrain = m => DRAINS.has(m.id);
// The counts' rule, as the server's: a drain undone on the machine holds nothing.
const drainHeld = m => hasDrain(m) && DRAINS.get(m.id).kind !== 'overridden';

// Stop marks set in this tab (POST and DELETE …/stop-mark).
const STOP_MARKS = new Map(HELD[SCENARIO]?.marked ? [['m-1c5e9a37', { at: iso(T0 - 2 * HOUR), by: 'user' }]] : []);

function machineView(data, m, now) {
  const online = machineOnline(m, now);
  const lastSeen = lastCheckIn(m, now);
  const ids = new Set([m.id]);
  const rs = data.runners.filter(r => runnerMachine(r) === m);
  const at = lastSeen;
  const rOnline = rs.filter(r => runnerListening(r, at)).length;
  const rBusy = rs.filter(r => runnerListening(r, at) && runnerBusy(data, r, at)).length;
  const counts = { total: rs.length, online: online ? rOnline : 0, busy: online ? rBusy : 0, offline: rs.length - (online ? rOnline : 0) };
  // A marked machine holds all its runners; otherwise the disabled ones are held.
  const stopped = rs.filter(r => r.disabled).length;
  if (!online && STOP_MARKS.has(m.id)) Object.assign(counts, { machine_stopped: rs.length, offline: 0 });
  else if (stopped) { counts.stopped = stopped; counts.offline -= stopped; }
  // last 24 h, hourly: one entry per clock hour with samples (spark_t is
  // the hour's start), so all three series stay aligned and null-free.
  const hours = buckets('24h', now, HOUR);
  const spark = [], memSpark = [], diskSpark = [], sparkT = [];
  let busySum = 0, onSum = 0;
  for (const [b0, b1, bt] of hours) {
    if (!hasSamples(m, b0)) continue;
    const on = onlineAvg(data, b0, b1, ids);
    const busy = on ? busyAvg(data, b0, b1, ids, now) : 0;
    busySum += busy * (b1 - b0); onSum += on * (b1 - b0);
    const frac = on ? busy / on : 0;
    sparkT.push(iso(bt));
    spark.push(round1(cpuFor(m, frac, b0)));
    memSpark.push(round1(38 + frac * 30 + wobble(b0 / 900000) * 5));
    // Disk creeps up through the day as build caches grow.
    diskSpark.push(round1(Math.max(0, m.disk_used - ((now - b0) / HOUR) * 0.12 * GiB) / m.disk_total * 100));
  }
  const busyFrac = rOnline ? rBusy / rOnline : 0;
  const cpu = cpuFor(m, busyFrac, lastSeen);
  const memPct = 38 + busyFrac * 30 + wobble(lastSeen / 900000) * 5;
  return {
    id: m.id,
    display_name: m.display_name,
    host: { ...m.host, agent_version: agentView(m, now).version, uptime_s: Math.round((lastSeen - m.created_at) / S) + 86400 * 3 },
    status: machineStatus(data, m, now),
    created_at: iso(m.created_at),
    last_seen_at: iso(lastSeen),
    stopped: machineStatus(data, m, now) === 'offline' ? STOP_MARKS.get(m.id) : undefined,
    latest: {
      t: iso(lastSeen),
      cpu_pct: round1(cpu),
      load1: loadOf(m, (cpu / 100) * m.host.cores * 1.1),
      load5: loadOf(m, (cpu / 100) * m.host.cores * 0.9),
      load15: loadOf(m, (cpu / 100) * m.host.cores * 0.8),
      mem_used: Math.round((m.host.mem_total * memPct) / 100),
      swap_used: m.host.os === 'darwin' ? Math.round(1.2 * GiB) : 0,
      disk_total: m.disk_total,
      disk_used: m.disk_used,
      // mini-2's older agent reports neither swap_total nor disks.
      ...('swap_total' in m.host ? { disks: [{ mount: '/', total: m.disk_total, used: m.disk_used }, ...(m.data_disk ? [m.data_disk] : [])] } : {}),
      ...('swap_total' in m.host ? { cpu: cpuStats(m, cpu), pressure: pressureOf(m, cpu) } : {}),
      // null when runner discovery failed at that tick (mini-2's last one did)
      runners_online: m.discoveryFailed ? null : rOnline,
      runners_busy: m.discoveryFailed ? null : rBusy,
    },
    runners: counts,
    utilization_pct: onSum ? round1((busySum / onSum) * 100) : null,
    agent: agentView(m, now),
    runner_orders: runnerOrdersOf(data, m, now),
    ...(() => {
      const d = drainView(data, m, now);
      if (d) return { drain: d };
      return m.returningUntil && now < m.returningUntil ? { returning: true } : {};
    })(),
    spark_t: sparkT,
    cpu_spark: spark,
    mem_spark: memSpark,
    disk_spark: diskSpark,
  };
}

// Sample.cpu: the first cores work hardest. Only Linux counts iowait, steal
// and the run queue.
function cpuStats(m, cpu) {
  const n = m.host.cores, avg = [], max = [];
  for (let i = 0; i < n; i++) {
    const v = Math.min(100, cpu * 1.6 * (1 - (i / n) * 0.75));
    avg.push(Math.round(v));
    max.push(Math.round(Math.min(100, v * 1.4 + 5)));
  }
  return {
    seconds: 10, max_pct: round1(Math.min(100, cpu * 1.35 + 4)), saturated_pct: saturated(cpu),
    user_pct: round1(cpu * 0.8), system_pct: round1(cpu * 0.2),
    ...(m.host.os === 'linux' ? { iowait_pct: round1((100 - cpu) * 0.04), steal_pct: 0, run_queue_max: Math.round(cpu / 6) } : {}),
    cores_avg: avg, cores_max: max,
  };
}
// Sample.pressure: stall shares on Linux, levels on macOS.
function pressureOf(m, cpu) {
  if (m.host.os === 'windows') return undefined;
  const swap = m.host.os === 'linux' ? { swap_in_bps: 0, swap_out_bps: 0 } : { swap_in_bps: Math.round(cpu * 4096), swap_out_bps: Math.round(cpu * 1024) };
  if (m.host.os !== 'linux') return { ...swap, mem_level: 1, thermal: cpu > 80 ? 1 : 0 };
  return { ...swap, cpu_some_pct: round1((cpu * cpu) / 250), mem_some_pct: round1(cpu / 90), mem_full_pct: round1(cpu / 200), io_some_pct: round1(2 + cpu / 12), io_full_pct: round1(1 + cpu / 25) };
}
const pressurePoint = (p = {}) => ({
  psi_cpu_pct: p.cpu_some_pct ?? null, psi_mem_pct: p.mem_some_pct ?? null, psi_io_pct: p.io_some_pct ?? null,
  swap_in_bps: p.swap_in_bps ?? null, swap_out_bps: p.swap_out_bps ?? null, mem_level: p.mem_level ?? null, thermal: p.thermal ?? null,
});
const saturated = cpu => round1(Math.max(0, Math.min(100, (cpu - 55) * 2)));

// internal/version.Compare, for the mock's strings.
function drift(agent, server) {
  const re = /^v?(\d+)\.(\d+)\.(\d+)(?:-(\d+)-g[0-9a-f]+)?(-dirty)?$/;
  const a = re.exec(agent || ''), b = re.exec(server || '');
  if (!a || !b) return 'unknown';
  if (agent === server) return 'current';
  for (let i = 1; i <= 4; i++) {
    const x = +(a[i] || 0), y = +(b[i] || 0);
    if (x !== y) return x < y ? 'behind' : 'ahead';
  }
  return 'different';
}

// Machine.agent. ?mock=healthy: every agent on this server's build.
function agentView(m, now) {
  if (HEALTHY) return { version: SERVER_VERSION, protocol_version: PROTOCOL, drift: 'current' };
  // toonew: every agent but the refused one is on this server's build.
  const version = SCENARIO === 'toonew' && !m.agent.rejected ? SERVER_VERSION : m.host.agent_version;
  const out = { version, protocol_version: m.agent.protocol_version, drift: drift(version, SERVER_VERSION) };
  if (m.agent.rejected && m.offlineSince && now >= m.offlineSince) {
    // A refused agent backs off to one heartbeat every 5 minutes.
    out.rejected = { reason: m.agent.rejected, since: iso(m.offlineSince), last_at: iso(Math.floor(now / (5 * MIN)) * 5 * MIN - 40 * S) };
  }
  return out;
}

function agentCounts(machines, now) {
  const c = { behind: 0, ahead: 0, rejected: 0 };
  for (const m of machines) {
    const a = agentView(m, now);
    if (a.drift === 'behind') c.behind++;
    if (a.drift === 'ahead') c.ahead++;
    if (a.rejected) c.rejected++;
  }
  return c;
}

function release() {
  return {
    version: SERVER_VERSION, protocol_version: PROTOCOL, protocol_min: PROTOCOL_MIN,
    dist: 'current', installer: 'ok',
    targets: ['darwin/amd64', 'darwin/arm64', 'linux/amd64', 'linux/arm64'],
    upgrade_command: SCENARIO === 'nocmd' ? '' : UPGRADE_COMMAND,
    upgrade_command_windows: SCENARIO === 'nocmd' ? '' : `& "$env:ProgramFiles\\agentsmith\\agentsmith.exe" upgrade --server '${PUBLIC_URL}'`,
  };
}

// The server's disk_full for the simulated fleet (SPEC.md §6): warning at
// 90%, critical at 95%. The simulation has no memory pressure or slow jobs.
function diskAlerts(views) {
  const out = [];
  for (const v of views) {
    const l = v.latest;
    const d = fullestDisk(l);
    if (!d) continue;
    const pct = d.pct;
    // Only a fresh reading: an offline machine has only its offline row.
    if (v.status === 'offline') continue;
    if (pct >= 90) out.push({ kind: 'disk_full', severity: pct >= 95 ? 'critical' : 'warning', machine_id: v.id, machine: v.display_name, disk_pct: round1(pct),
      disk_free: d.total - d.used, ...(d.mount ? { disk_mount: d.mount } : {}), last_at: l.t, hint: 'Free space or clear runner work dirs.' });
  }
  return out;
}

function machinesList(q, mode) {
  const data = scenarioData(mode);
  const now = Date.now();
  const only = repoFilter(q);
  // Serves a repo: a runner registered to it, or a job of it in the last 24 h.
  const serves = m => data.runners.some(r => r.machine === m.host.hostname && r.scope && only.has(r.scope.toLowerCase())) ||
    data.jobs.some(j => j.machine === m && j.created >= now - DAY && j.created <= now && only.has(j.repo));
  // Can't take: against the filter's waiting jobs; reserved stays fleet-wide.
  const pic = waitingPicture(data, now, only);
  const items = data.machines.map(m => {
    const v = only ? { ...machineView(data, m, now), serves_filter: serves(m) } : machineView(data, m, now);
    const pm = pic.perMachine.get(m.id);
    if (pm && v.status !== 'offline') {
      if (pm.reserved) { v.runners.reserved = pm.reserved; v.reserved_labels = pm.labels; }
      if (pm.cant) v.idle_cant_take = pm.cant;
    }
    const alerts = diskAlerts([v]);
    if (alerts.length) v.alerts = alerts;
    return v;
  });
  if (joinedYet(now)) items.push(joinedMachine(machineView(scenarioData(''), MACHINES[0], now), now));
  return { items };
}

// A request's runner filter, lower case.
function runnerFilter(q) {
  const list = k => (q.get(k) || '').toLowerCase().split(',').filter(Boolean);
  return { labels: list('runner_labels'), groups: new Set(list('runner_groups')) };
}

function runnerLabels(q, mode, waiting = false) {
  const now = Date.now();
  const only = repoFilter(q);
  const { labels: selected, groups: groupKeys } = runnerFilter(q);
  const groups = waiting ? waitingRunnerGroups() : mode === 'empty' ? [] : RUNNER_GROUPS;
  const options = new Set();
  const empty = () => ({ total: 0, online: 0, busy: 0, reserved: 0 });
  const matching = empty();
  const by_machine = {};
  const items = waiting ? waitingMachines(now).items : machinesList(q, mode).items;
  for (const m of items) {
    const detail = waiting ? waitingMachineDetail(m.id, now) : machineDetail(m.id, new URLSearchParams(), mode);
    const counts = empty();
    for (const r of detail.runner_list || []) {
      const known = (r.github_labels || r.labels || r.proven_labels || []).map(label => label.toLowerCase());
      for (const label of known) options.add(label);
      const fit = selected.every(label => known.includes(label));
      if ((!selected.length && !groupKeys.size) || (!fit && !r.labels_unknown)) continue;
      const scope = (r.github_scope || r.scope)?.toLowerCase();
      if (groupKeys.size) {
        if (!groups.some(g => groupKeys.has(`${g.owner}:${g.id}`) && g.owner === scope
          && g.members.includes(r.github_runner_id) && (!only || g.repos.some(repo => only.has(repo))))) continue;
      } else if (only && !only.has(scope) && !groups.some(g => g.owner === scope && g.members.includes(r.github_runner_id) && g.repos.some(repo => only.has(repo)))) continue;
      if (!fit) { counts.labels_unknown = (counts.labels_unknown || 0) + 1; continue; }
      counts.total++;
      if (groupKeys.size && waiting && waitingGroupsStatus() === 'stale') counts.membership_last_known = (counts.membership_last_known || 0) + 1;
      // As the server: draining, then machine stopped, then service stopped.
      // A drain undone on the machine holds nothing, also once it is offline.
      if (m.drain && m.drain.state !== 'overridden') counts.draining = (counts.draining || 0) + 1;
      else if (m.stopped) counts.machine_stopped = (counts.machine_stopped || 0) + 1;
      else if (r.service_state === 'disabled') counts.stopped = (counts.stopped || 0) + 1;
      if (m.status !== 'offline' && (!m.drain || m.drain.state === 'overridden') && r.listener) {
        counts.online++;
        if (r.busy) counts.busy++;
        if (known.some(label => /(?:^|[-_.:/])releases?(?:$|[-_.:/])/.test(label))) counts.reserved++;
      }
    }
    if (!counts.total && !counts.labels_unknown) continue;
    by_machine[m.id] = counts;
    for (const k of Object.keys(counts)) matching[k] = (matching[k] || 0) + counts[k];
  }
  const group_options = groups.map(({ owner, id, name }) => ({ key: `${owner}:${id}`, owner, id, name }));
  return { options: [...options].sort(), matching, by_machine, ...(matching.membership_last_known ? { membership_as_of: waitingGroupsAsOf() } : {}), group_options, groups_status: waiting ? waitingGroupsStatus() : 'available' };
}

const drains = m => m.drain && m.drain.state !== 'overridden', isServing = m => m.status !== 'offline' && !drains(m);

// Overview.live_runners, by the server's rules (live_runners.go). inPage: the
// machines a runner filter leaves on the page, null without one.
function liveRunners(q, mode, waiting) {
  const now = Date.now(), only = repoFilter(q), filter = runnerFilter(q);
  const inPage = filter.labels.length || filter.groups.size ? runnerLabels(q, mode, waiting).by_machine : null;
  const groups = waiting ? waitingRunnerGroups() : RUNNER_GROUPS, out = { busy: 0, busy_draining: 0, idle_machines: 0 };
  for (const m of (waiting ? waitingMachines(now) : machinesList(new URLSearchParams(), mode)).items) {
    if (m.status === 'offline') continue;
    const list = (waiting ? waitingMachineDetail(m.id, now) : machineDetail(m.id, new URLSearchParams(), mode)).runner_list || [];
    if (!drains(m) && (!inPage || inPage[m.id]?.total) && list.some(r => r.listener) && !list.some(r => r.busy)) out.idle_machines++;
    for (const r of list) {
      if (!r.listener || !r.busy) continue;
      const scope = (r.github_scope || r.scope || '').toLowerCase(), group = groups.find(g => g.owner === scope && g.members.includes(r.github_runner_id));
      const repos = scope.includes('/') ? [scope] : group && (!waiting || waitingGroupsStatus() === 'available') ? group.repos : null;
      const sure = !only || scope.includes('/') && only.has(scope);
      if (!sure && repos && !repos.some(x => only.has(x))) continue;
      if (drains(m)) out.busy_draining++;
      else if (sure) out.busy++;
      else out.busy_maybe = (out.busy_maybe || 0) + 1;
    }
  }
  return out;
}

// A machine joins about 8 s after an Add machine command is made, in every
// scenario (an empty fleet too). Its first heartbeat lands about 5 s later.
// ?mock=rootagent: its agent runs as root (observe-only). The list and the
// detail page build it from the same seed machine.
function joinedYet(now) {
  return !!state.joinAt && now >= state.joinAt;
}

function joinedMachine(base, now) {
  const beat = now >= state.joinAt + 5000;
  return {
    ...base, id: JOINED_ID, display_name: JOINED_ID, created_at: iso(state.joinAt), drain: undefined, returning: false,
    status: beat ? 'online' : 'offline', last_seen_at: beat ? iso(now) : null, latest: beat ? base.latest : null,
    host: { ...base.host, hostname: JOINED_ID, runs_as_root: SCENARIO === 'rootagent' },
  };
}

function findMachine(mode, id) {
  const data = scenarioData(mode);
  const m = data.machines.find(x => x.id === id);
  if (!m) throw new ApiError(404, 'not_found', 'No machine with that id.');
  return { data, m };
}

// The machine a mock Add machine command enrolled (see machinesList).
const JOINED_ID = 'build-5';

function machineJobHistory(jobs, win, now) {
  const from = now - WIN[win] * S;
  const started = jobs.filter(j => j.started_at && Date.parse(j.started_at) >= from &&
    Date.parse(j.started_at) <= now && j.conclusion !== 'skipped')
    .sort((a, b) => Date.parse(b.started_at) - Date.parse(a.started_at) || b.id - a.id);
  const durations = started.map(j => j.duration_s).filter(v => typeof v === 'number');
  return {
    recent_jobs: started.slice(0, 20),
    job_stats: {
      started: started.length, timed: durations.length, duration_mean_s: mean(durations),
      duration_p50_s: pctl(durations, 50), duration_p95_s: pctl(durations, 95), duration_p99_s: pctl(durations, 99),
    },
  };
}

function machineDetail(id, q, mode) {
  const now = Date.now();
  const win = windowOf(q);
  if (id === JOINED_ID && joinedYet(now)) {
    const seed = machineDetail(MACHINES[0].id, q, '');
    return joinedMachine({ ...seed, ...machineJobHistory([], win, now) }, now);
  }
  const { data, m } = findMachine(mode, id);
  const base = machineView(data, m, now);
  if (mode === 'timing') base.machine_timing = timingRows(T0, m.host.hostname).slice(0, 12);
  const ids = new Set([m.id]);
  const size = win === '1h' ? MIN : win === '24h' ? 5 * MIN : HOUR;
  const series = [];
  for (const [b0, b1, bt] of buckets(sampleWindow(win), now, size)) {
    if (!hasSamples(m, b0)) continue;
    const on = onlineAvg(data, b0, b1, ids);
    const busy = on ? busyAvg(data, b0, b1, ids, now) : 0;
    const cpu = cpuFor(m, on ? busy / on : 0, b0);
    series.push({
      t: iso(bt),
      cpu_pct: round1(cpu),
      cpu_max_pct: round1(Math.min(100, cpu * 1.35 + 4)),
      cpu_saturated_pct: 'swap_total' in m.host ? saturated(cpu) : null,
      samples: Math.round((b1 - b0) / (10 * S)),
      mem_pct: round1(38 + (on ? busy / on : 0) * 30 + wobble(b0 / 900000) * 5),
      load1: loadOf(m, (cpu / 100) * m.host.cores * 1.1),
      busy_runners: round1(busy),
      ...pressurePoint('swap_total' in m.host ? pressureOf(m, cpu) : undefined),
    });
  }
  const lastSeen = lastCheckIn(m, now);
  const runnerList = data.runners.filter(r => runnerMachine(r) === m).map(r => {
    const listening = runnerListening(r, lastSeen);
    const st = { root_hash: r.root_hash, listener: listening, busy: listening && runnerBusy(data, r, lastSeen), managed: r.managed };
    if (r.name) st.name = r.name;
    if (r.scope) st.scope = r.scope;
    if (r.github_runner_id) st.github_runner_id = r.github_runner_id;
    if (r.failingSince && now >= r.failingSince) st.failing = true;
    if (r.disabled) st.service_state = 'disabled';
    if (r.managed) { st.version = r.version; st.labels = r.labels; }
    const out = { ...st, machine_id: m.id, last_seen_at: iso(lastSeen) };
    if (r.name && r.github_runner_id) {
      out.github_labels = r.labels || r.github_labels;
      out.github_status = listening && machineOnline(m, now) ? 'online' : 'offline';
    }
    return out;
  });
  const jobs = data.jobs.filter(j => j.machine === m && j.created <= now).map(j => jobAt(j, now));
  return { ...base, window: win, series, runner_list: runnerList, ...machineJobHistory(jobs, win, now) };
}

function renameMachine(id, body, mode) {
  const { data, m } = findMachine(mode, id);
  const name = (body && typeof body.display_name === 'string' ? body.display_name : '').trim();
  if (!name || name.length > 64) throw new ApiError(400, 'bad_request', 'display_name must be 1 to 64 characters.');
  m.display_name = name;
  return machineView(data, m, Date.now());
}

// Revoke needs drained by the one rule, or force (SPEC §3.4); 409 otherwise.
function revokeMachine(id, body, mode) {
  const { data, m } = findMachine(mode, id);
  const d = drainView(data, m, Date.now());
  const safe = d && d.state === 'drained' && !d.stale;
  if (!safe && !(body && body.force === true)) {
    throw new ApiError(409, 'conflict', 'This machine is not drained. Drain it first, or disconnect without draining.');
  }
  m.revoked = true;
  DRAINS.delete(m.id);
  return null;
}

// PUT /drain: start, change until, or drain again after a local undrain.
// Only a start is limited: 6 per machine per hour.
function drainMachine(id, body, mode) {
  const { data, m } = findMachine(mode, id);
  const until = body && body.until;
  if (until !== 'reboot' && until !== 'undrain') throw new ApiError(400, 'bad_request', 'until must be reboot or undrain.');
  const now = Date.now();
  const cur = DRAINS.get(m.id);
  if (cur && cur.kind !== 'overridden') {
    cur.until = until;
    return machineView(data, m, now);
  }
  m.drainStarts = (m.drainStarts || []).filter(t => t > now - HOUR);
  if (m.drainStarts.length >= 6) {
    const wait = Math.ceil((m.drainStarts[0] + HOUR - now) / MIN);
    throw new ApiError(429, 'rate_limited', `Too many drains of this machine; retry in ${wait} min.`);
  }
  m.drainStarts.push(now);
  if (cur) closeDrain(m.id, cur, now);
  nextRev = Math.max(nextRev + 1, now);
  DRAINS.set(m.id, { kind: 'new', from: now, until, by: 'dashboard', rev: nextRev });
  delete m.returningUntil;
  return machineView(data, m, now);
}

// DELETE /drain: undrain; never refused, a serving machine is unchanged.
function undrainMachine(id, mode) {
  const { data, m } = findMachine(mode, id);
  const now = Date.now();
  const cur = DRAINS.get(m.id);
  if (cur) {
    closeDrain(m.id, cur, now);
    DRAINS.delete(m.id);
    m.returningUntil = now + 15 * S;
    for (const r of RUNNERS) if (r.machine === m.host.hostname && r.managed) r.stoppedAt = undefined;
  }
  return machineView(data, m, now);
}

function encodeCursor(n) { return btoa(`o:${n}`); }
function decodeCursor(c) {
  try {
    const s = atob(c);
    if (!s.startsWith('o:')) throw new Error();
    const n = parseInt(s.slice(2), 10);
    if (!(n >= 0)) throw new Error();
    return n;
  } catch {
    throw new ApiError(400, 'bad_request', 'Invalid cursor.');
  }
}

// The project filter (SPEC §7.1), checked like the server: repos= is
// watched owner/repo names, at most 20; the one-repo repo= is any repo.
// null: all projects.
function repoFilter(q) {
  const raw = q.get('repos') || '', one = q.get('repo') || '';
  if (raw && one) throw new ApiError(400, 'bad_request', 'send repos or repo, not both');
  const names = [...new Set((raw || one).split(',').map(s => s.trim().toLowerCase()).filter(Boolean))];
  if (!names.length) return null;
  if (!names.every(n => REPO_RE.test(n) && n.split('/').every(p => p.replace(/\./g, '')))) throw new ApiError(400, 'bad_request', 'repos must be owner/repo names');
  if (names.length > 20) throw new ApiError(400, 'bad_request', 'at most 20 repos');
  if (raw) {
    const watched = new Set(state.cur.watched_repos.map(r => r.toLowerCase()));
    // Its own code, like the server's, so the dashboard recovers once.
    if (!names.every(n => watched.has(n))) throw new ApiError(400, 'unwatched_repo', 'repos must be watched repos');
  }
  return new Set(names);
}
const inFilter = (set, repo) => !set || set.has(String(repo).toLowerCase());

function jobsList(q, mode) {
  const now = Date.now();
  const fixture = WAITING_MODES.includes(mode) ? waitingJobs(now) : null;
  const limit = Math.min(200, Math.max(1, parseInt(q.get('limit') || '50', 10) || 50));
  const w = q.get('window');
  if (w && !(w in WIN)) throw new ApiError(400, 'bad_request', 'window must be one of 1h, 24h, 7d, 14d, 30d');
  const from = w ? now - WIN[w] * S : -Infinity;
  const offset = q.get('cursor') ? decodeCursor(q.get('cursor')) : 0;
  const f = k => q.get(k) || '';
  const want = {
    repos: repoFilter(q), workflow: f('workflow'), name: f('name'), machine: f('machine'),
    ran_on: f('ran_on'), provider: f('provider'), status: f('status'), conclusion: f('conclusion'), branch: f('branch'),
  };
  const rows = [];
  const views = fixture ? fixture.jobs.filter(j => Date.parse(j.released_at || j.created_at) >= from) : jobsInWindow(scenarioData(mode), from, now);
  for (const v of views) {
    if (v.conclusion === 'skipped' || !inFilter(want.repos, v.repo)) continue;
    if (want.workflow && v.workflow !== want.workflow) continue;
    if (want.name && v.name !== want.name) continue;
    if (want.machine && v.machine_id !== want.machine) continue;
    if (want.ran_on && v.ran_on !== want.ran_on) continue;
    if (want.provider && v.provider !== want.provider) continue;
    if (want.status && !statusFits(v, want.status)) continue;
    if (want.conclusion && v.conclusion !== want.conclusion) continue;
    if (want.branch && v.branch !== want.branch) continue;
    rows.push(v);
  }
  rows.sort((a, b) => b.created_at.localeCompare(a.created_at) || b.id - a.id);
  const github = fixture?.github || githubStatus(now);
  const items = rows.slice(offset, offset + limit).map(j => (github.stale ? staleJob(j, github.last_success_at) : j));
  const out = { ...frozenSince(github), items, github };
  if (offset + limit < rows.length) out.next_cursor = encodeCursor(offset + limit);
  return out;
}

async function jobDetail(id, mode) {
  const { jobStates, startedBy } = await import('./mock_job.js');
  const now = Date.now(), n = Number(id), github = githubStatus(now);
  const listed = scenarioData(mode).jobs.find(j => j.id === n && !j.skipped), v = listed && jobAt(listed, now);
  const job = (WAITING_MODES.includes(mode) && waitingJob(n)) || (v && { ...(github.stale ? staleJob(v, github.last_success_at) : v), github });
  if (job) return { ...frozenSince(job.github), started_by: startedBy(job), ...job };
  const state = jobStates(now).find(j => j.id === n);
  if (!state) throw new ApiError(404, 'not_found', 'not found');
  return { ...frozenSince(state.github), ...state };
}

function rollupStats(jobs, waits) {
  const done = jobs.filter(j => j.status === 'completed');
  return {
    runs: new Set(jobs.map(j => j.run_id)).size,
    jobs: jobs.length,
    success_pct: successPct(jobs),
    p50_s: pctl(done.map(j => j.duration_s), 50),
    p95_s: pctl(done.map(j => j.duration_s), 95),
    minutes: round1(done.reduce((a, j) => a + (j.duration_s || 0), 0) / 60),
    queue_p95_s: pctl(waits.map(j => j.queue_s), 95),
  };
}

function groupBy(arr, key) {
  const m = new Map();
  for (const x of arr) {
    const k = key(x);
    if (!m.has(k)) m.set(k, []);
    m.get(k).push(x);
  }
  return m;
}

// Overview.runner_minutes (SPEC.md §3.1.1): the fleet's job minutes and every
// other provider's, from the same durations as summary() and
// providerUsage(); total is fleet + outside, and own_no_agent is part of
// outside.
function runnerMinutes(fleet, providers) {
  const outside = round1(providers.reduce((a, u) => a + u.minutes, 0));
  const own = providers.find(u => u.provider === 'own-no-agent');
  return { fleet, outside, own_no_agent: own ? own.minutes : 0, total: round1(fleet + outside) };
}

// Overview.providers (SPEC.md §3.1.1): jobs and minutes per provider outside
// the fleet, in provider order.
const PROVIDER_ORDER = ['own-no-agent', 'github', 'github-larger', 'blacksmith', 'depot', 'namespace', 'warpbuild', 'buildjet', 'ubicloud', 'other'];
const PROVIDER_NAMES = { 'own-no-agent': 'Your runners without an agent', github: 'GitHub-hosted', 'github-larger': 'GitHub larger runners', blacksmith: 'Blacksmith', depot: 'Depot', namespace: 'Namespace', warpbuild: 'WarpBuild', buildjet: 'BuildJet', ubicloud: 'Ubicloud', other: 'Other' };
function providerUsage(jobs) {
  const custom = [...new Set(jobs.map(j => j.provider).filter(p => p && p.startsWith('custom:')))].sort();
  const order = [...PROVIDER_ORDER.slice(0, -1), ...custom, 'other'];
  return order.map(provider => {
    const pj = jobs.filter(j => j.provider === provider);
    const u = { provider, name: PROVIDER_NAMES[provider] || provider.replace(/^custom:/, ''), jobs: pj.length, minutes: round1(pj.reduce((a, j) => a + (j.duration_s || 0), 0) / 60) };
    if (provider === 'own-no-agent') {
      const names = [...groupBy(pj.filter(j => j.runner_name), j => j.runner_name)]
        .sort(([a, x], [b, y]) => y.length - x.length || (a < b ? -1 : 1)).map(([n]) => n);
      u.runners = names.slice(0, 5);
      if (names.length > 5) u.runners_more = names.length - 5;
    }
    return u;
  }).filter(u => u.jobs > 0);
}

// PATCH provider_rules validation (SPEC.md §3.1.1), as on the server.
function cleanRules(list) {
  if (!Array.isArray(list)) throw new ApiError(400, 'bad_request', 'provider_rules must be a list');
  if (list.length > 50) throw new ApiError(400, 'bad_request', 'at most 50 provider rules');
  const seen = new Set();
  return list.map((r, i) => {
    const prefix = String(r.prefix || '').trim(), name = String(r.name || '').trim();
    const n = i + 1;
    if (!prefix || prefix.length > 100) throw new ApiError(400, 'bad_request', `rule ${n}: prefix must be 1–100 characters`);
    if (/[\s\x00-\x1f]/.test(prefix)) throw new ApiError(400, 'bad_request', `rule ${n}: prefix must not contain spaces or control characters`);
    if (!name || name.length > 40) throw new ApiError(400, 'bad_request', `rule ${n}: name must be 1–40 characters`);
    if (name.toLowerCase() === 'fleet') throw new ApiError(400, 'bad_request', `rule ${n}: the fleet is not a provider rule; jobs on your machines are always the fleet`);
    if (seen.has(prefix.toLowerCase())) throw new ApiError(400, 'bad_request', `rule ${n}: prefix "${prefix}" is already in another rule`);
    seen.add(prefix.toLowerCase());
    return { prefix, name };
  });
}

// A user rule's provider: a built-in one when the name is theirs, else
// "custom:<name>".
function ruleProvider(name) {
  const hit = Object.entries(PROVIDER_NAMES).find(([, n]) => n.toLowerCase() === name.toLowerCase());
  return hit ? hit[0] : `custom:${name}`;
}

// Apply user rules to a job outside the fleet (they come before the mapping).
function applyRules(out) {
  if (!out.provider || out.provider === 'fleet') return;
  const names = [out.runner_name || '', ...(out.labels || [])].map(s => s.toLowerCase());
  for (const r of (state.cur && state.cur.provider_rules) || []) {
    if (names.some(s => s.startsWith(r.prefix.toLowerCase()))) {
      out.provider = ruleProvider(r.name);
      if (out.provider === 'own-no-agent') out.ran_on = 'own-no-agent';
      else if (out.ran_on === 'own-no-agent') out.ran_on = 'other';
      return;
    }
  }
}

function shareName(j) {
  if (j.ran_on === 'fleet') return j.machine_name;
  if (j.provider && j.provider !== 'github' && j.provider !== 'other') return PROVIDER_NAMES[j.provider] || j.provider.replace(/^custom:/, '');
  if (j.ran_on === 'hosted') return 'GitHub-hosted';
  if (j.ran_on === 'other') return 'other';
  return null;
}

function repos(q, mode) {
  const win = windowOf(q, '7d');
  const now = Date.now();
  const data = scenarioData(mode);
  const only = repoFilter(q);
  const all = jobsInWindow(data, now - WIN[win] * S, now).filter(j => j.conclusion !== 'skipped' && inFilter(only, j.repo));
  const byRepo = groupBy(all, j => j.repo);
  const waits = waitsIn(data, now - WIN[win] * S, now, only);
  const names = only ? [...only].sort() : [...new Set([...state.cur.watched_repos, ...byRepo.keys()])];
  const items = names.map(repo => {
    const rj = byRepo.get(repo) || [], rw = waits.filter(w => w.repo === repo);
    const workflows = [...groupBy(rj, j => j.workflow)].map(([workflow, wj]) => ({
      workflow,
      stats: rollupStats(wj, rw.filter(w => w.workflow === workflow)),
      jobs: [...groupBy(wj, j => j.name)].map(([name, jj]) => ({
        name,
        stats: rollupStats(jj, rw.filter(w => w.workflow === workflow && w.name === name)),
        machines: [...groupBy(jj.filter(j => shareName(j)), j => j.machine_id || shareName(j))].map(([, mj]) => {
          const share = {
            machine_name: shareName(mj[0]),
            provider: mj[0].provider,
            count: mj.length,
            p50_s: pctl(mj.filter(j => j.status === 'completed').map(j => j.duration_s), 50),
          };
          if (mj[0].machine_id) share.machine_id = mj[0].machine_id;
          return share;
        }).sort((a, b) => b.count - a.count),
      })).sort((a, b) => b.stats.minutes - a.stats.minutes),
    })).sort((a, b) => b.stats.minutes - a.stats.minutes);
    return { repo, stats: rollupStats(rj, rw), workflows };
  });
  return { items };
}

function benchmarks(q, mode) {
  const win = windowOf(q, '7d');
  const now = Date.now();
  const data = scenarioData(mode);
  // Columns: fleet machines, and outside the fleet one per runs-on label
  // set of a hosted service, one per runner name of a self-hosted runner
  // without an agent (or other), one per user rule; like the server
  // (SPEC.md §6 "Benchmark").
  const extKey = j => {
    if (j.provider.startsWith('custom:')) return '';
    if (j.provider === 'other' || j.provider === 'own-no-agent') return (j.runner_name || '').trim();
    return [...new Set((j.labels || []).map(l => l.trim().toLowerCase()).filter(l => l && l !== 'self-hosted'))].sort().join(' ');
  };
  const extCols = new Map();
  const col = j => {
    if (j.provider === 'fleet') return j.machine_id;
    const key = extKey(j);
    const name = PROVIDER_NAMES[j.provider] || j.provider.replace(/^custom:/, '');
    const id = key ? `provider:${j.provider}:${key}` : `provider:${j.provider}`;
    extCols.set(id, { id, display_name: key || name, provider: j.provider, provider_name: name });
    return id;
  };
  // repo= is the page's pick; with repos= it must be one of them.
  const only = repoFilter(new URLSearchParams({ repos: q.get('repos') || '' }));
  if (only && q.get('repo') && !only.has(q.get('repo').toLowerCase())) throw new ApiError(400, 'bad_request', 'repo must be one of repos');
  const scheduled = q.get('scheduled') === '1';
  const all = jobsInWindow(data, now - WIN[win] * S, now)
    .filter(j => !scheduled || j.event === 'schedule')
    .filter(j => j.provider && (j.provider !== 'fleet' || j.machine_id) && !j.copied && j.conclusion !== 'skipped' && inFilter(only, j.repo))
    .map(j => ({ ...j, col: col(j) }));
  const ok = all.filter(j => j.conclusion === 'success' && Number.isFinite(j.duration_s));
  // Options: pairs where at least one job has 3+ successful runs on a machine.
  const qualifying = new Set([...groupBy(ok, j => `${j.repo}\u0000${j.workflow}\u0000${j.name}\u0000${j.col}`)]
    .filter(([, js]) => js.length >= 3).map(([k]) => k.split('\u0000').slice(0, 2).join('\u0000')));
  const pairs = [...groupBy(all, j => `${j.repo}\u0000${j.workflow}`)].filter(([k]) => qualifying.has(k)).map(([k, js]) => {
    const [repo, workflow] = k.split('\u0000');
    return { repo, workflow, jobs: js.length };
  }).sort((a, b) => a.repo.localeCompare(b.repo) || a.workflow.localeCompare(b.workflow));
  let repo = q.get('repo') || '';
  let workflow = q.get('workflow') || '';
  const best = pairs.filter(o => (!repo || repo === o.repo) && (!workflow || workflow === o.workflow))
    .sort((a, b) => b.jobs - a.jobs)[0];
  if (best) ({ repo, workflow } = best);
  const sel = ok.filter(j => j.repo === repo && j.workflow === workflow);
  const allSel = all.filter(j => j.repo === repo && j.workflow === workflow);
  const machineSet = new Set();
  const rows = [...groupBy(sel, j => j.name)].map(([job, js]) => {
    const cells = {};
    const under = {};
    for (const [mid, mj] of groupBy(js, j => j.col)) {
      if (mj.length < 3) {
        under[mid] = mj.length;
        continue;
      }
      const durs = mj.map(j => j.duration_s);
      cells[mid] = {
        n: mj.length,
        p50_s: pctl(durs, 50),
        p90_s: pctl(durs, 90),
        queue_p50_s: pctl(allSel.filter(j => j.name === job && j.col === mid).map(j => j.queue_s), 50),
        success_pct: successPct(allSel.filter(j => j.name === job && j.col === mid)),
        ratio: null,
      };
      machineSet.add(mid);
    }
    const ids = Object.keys(cells);
    let fastest = '';
    if (ids.length) {
      fastest = ids.reduce((a, b) => (cells[b].p50_s < cells[a].p50_s ? b : a));
      const min = cells[fastest].p50_s;
      for (const id of ids) cells[id].ratio = min > 0 ? Math.round((cells[id].p50_s / min) * 100) / 100 : null;
    }
    const row = { job, cells, under_threshold: under };
    if (fastest) row.fastest = fastest;
    return row;
  }).filter(r => Object.keys(r.cells).length > 0).sort((a, b) => a.job.localeCompare(b.job));
  for (const row of rows) {
    for (const id of Object.keys(row.under_threshold)) {
      if (!machineSet.has(id)) delete row.under_threshold[id];
    }
    if (!Object.keys(row.under_threshold).length) delete row.under_threshold;
  }
  const machines = data.machines.filter(m => machineSet.has(m.id))
    .sort((a, b) => a.display_name.localeCompare(b.display_name))
    .map(m => ({ id: m.id, display_name: m.display_name, os: m.host.os, provider: 'fleet' }))
    .concat([...extCols.values()].filter(c => machineSet.has(c.id)).sort((a, b) => {
      const order = p => (PROVIDER_ORDER.includes(p) ? PROVIDER_ORDER.indexOf(p) * 2 : PROVIDER_ORDER.length * 2 - 3);
      // Code-unit order, like the server's cmp.Compare on strings.
      const byte = (x, y) => (x < y ? -1 : x > y ? 1 : 0);
      return order(a.provider) - order(b.provider) || byte(a.provider_name, b.provider_name) ||
        byte(a.display_name, b.display_name) || byte(a.id, b.id);
    }));
  return { window: win, repo, workflow, options: pairs, machines, rows };
}

// Capacity under a filter, like the server (SPEC §7.1): the answer is the
// fleet's, from all demand; only queue_by_labels narrows, and project is
// the selected repos' own demand and share.
function capacity(q, mode) {
  const only = repoFilter(q);
  const full = capacityFor(q, mode, null);
  if (!only) return full;
  const part = capacityFor(q, mode, only);
  const used = full.fleet.runner_minutes_per_day_used;
  const share = used > 0 ? (part.fleet.runner_minutes_per_day_used / used) * 100 : null;
  return {
    ...full,
    queue_by_labels: part.queue_by_labels,
    repos: [...only].sort(),
    fleet_wide: CAPACITY_FLEET_WIDE,
    project: {
      merges_per_day_observed: part.fleet.merges_per_day_observed,
      runner_minutes_per_merge: part.fleet.runner_minutes_per_merge,
      runner_minutes_per_day_used: part.fleet.runner_minutes_per_day_used,
      runner_minutes_share_pct: round1(share),
      load_pts: share !== null && full.fleet.load_pct !== null ? round1(full.fleet.load_pct * share / 100) : null,
    },
  };
}

// The server's fleetListing.capacityNoAgent: the fixture's are Linux.
function capacityNoAgent(c, listed) {
  const add = p => ({ ...p, runners_no_agent: listed.length, busy_no_agent: listed.filter(r => r.busy).length });
  return { ...c, fleet: add(c.fleet), pools: c.pools.map(p => (p.name === 'linux' ? add(p) : p)),
    no_agent_as_of: new Date(Date.now() - 3 * MIN).toISOString(), no_agent_unknown: [{ scope: 'acme/api', reason: 'list_refused' }] };
}

function capacityFor(q, mode, only) {
  // Built from machine samples, kept 7 days: 14d and 30d are answered for
  // the last 7 days, and effective_window says so (as on the server).
  const asked = windowOf(q, '7d');
  const win = sampleWindow(asked);
  const now = Date.now();
  const from = now - WIN[win] * S;
  const data = scenarioData(mode);
  const effFrom = Math.max(from, DATA_START);
  const days = Math.max(1 / 24, (now - effFrom) / DAY);
  const all = jobsInWindow(data, from, now).filter(j => j.conclusion !== 'skipped' && inFilter(only, j.repo));
  const waits = waitsIn(data, from, now, only);
  const merges = new Set(data.jobs.filter(j => j.event === 'push' && j.branch === 'main' && j.created >= from && j.created <= now && inFilter(only, j.repo)).map(j => j.head_sha)).size;
  const mergesPerDay = mode === 'empty' ? 0 : round1(merges / days);
  const target = state.cur.merges_per_day_target > 0 ? state.cur.merges_per_day_target : mergesPerDay;
  const hours = buckets(win, now, HOUR);
  const pool = (name, machines) => {
    const ids = new Set(machines.map(m => m.id));
    let onSum = 0, busySum = 0, total = 0, peak = null;
    for (const [b0, b1] of hours) {
      const dt = b1 - b0;
      const on = onlineAvg(data, b0, b1, ids);
      const busy = on ? busyAvg(data, b0, b1, ids, now) : 0;
      onSum += on * dt; busySum += busy * dt; total += dt;
      if (on > 0) peak = Math.max(peak ?? 0, (busy / on) * 100);
    }
    const onAvg = total ? onSum / total : 0;
    const minutes = all.filter(j => j.ran_on === 'fleet' && ids.has(j.machine_id) && j.status === 'completed').reduce((a, j) => a + j.duration_s / 60, 0);
    const perMerge = merges ? minutes / merges : null;
    const available = onAvg * 1440;
    const load = perMerge !== null && available > 0 ? (target * perMerge / available) * 100 : null;
    const headroom = perMerge ? (0.7 * available) / perMerge - target : null;
    return {
      name,
      machines: machines.filter(m => !drainHeld(m)).length,
      machines_draining: machines.filter(drainHeld).length,
      runners_online_avg: round1(onAvg),
      merges_per_day_observed: mergesPerDay,
      runner_minutes_per_merge: round1(perMerge),
      runner_minutes_per_day_used: round1(minutes / days),
      runner_minutes_per_day_available: Math.round(available),
      load_pct: round1(load),
      headroom_merges_per_day: round1(headroom),
      utilization_pct: onSum ? round1((busySum / onSum) * 100) : null,
      peak_hour_utilization_pct: round1(peak),
    };
  };
  const fleet = pool('fleet', data.machines);
  const pools = ['darwin', 'linux'].map(os => [os, data.machines.filter(m => m.host.os === os)]).filter(([, ms]) => ms.length).map(([os, ms]) => pool(os, ms));
  // critical path: busiest PR-triggered workflow
  const pr = all.filter(j => j.event === 'pull_request');
  const byWf = [...groupBy(pr, j => `${j.repo}\u0000${j.workflow}`)].sort((a, b) => new Set(b[1].map(j => j.run_id)).size - new Set(a[1].map(j => j.run_id)).size);
  let critical = '', criticalP95 = null;
  if (byWf.length) {
    const [key, js] = byWf[0];
    critical = key.split('\u0000')[1];
    const walls = [...groupBy(js, j => `${j.run_id}:${j.run_attempt || 1}`)].map(([, rj]) => {
      if (rj.some(j => j.status !== 'completed')) return null;
      const start = Math.min(...rj.map(j => Date.parse(j.created_at)));
      const end = Math.max(...rj.map(j => Date.parse(j.completed_at)));
      return (end - start) / S;
    });
    criticalP95 = pctl(walls, 95);
  }
  const queueByLabels = [...groupBy(waits, j => (j.labels || []).join(','))].map(([, js]) => ({
    labels: js[0].labels || [],
    jobs: js.length,
    queue_p50_s: pctl(js.map(j => j.queue_s), 50),
    queue_p95_s: pctl(js.map(j => j.queue_s), 95),
  })).sort((a, b) => b.jobs - a.jobs);
  const hints = [];
  const qp95 = pctl(waits.map(j => j.queue_s), 95);
  if (fleet.load_pct !== null && fleet.load_pct > 70) hints.push({ level: 'bad', text: `At ${target} merges a day the fleet would be ${fleet.load_pct}% loaded. Above 70% jobs start to queue; add runners.` });
  for (const p of pools) {
    if (p.peak_hour_utilization_pct !== null && p.peak_hour_utilization_pct > 85) hints.push({ level: 'warn', text: `The ${p.name} pool hit ${Math.round(p.peak_hour_utilization_pct)}% utilization in its busiest hour. Jobs wait at peak times.` });
    if (p.machines === 1) hints.push({ level: 'warn', text: `The ${p.name} pool has one machine. If it goes down, its jobs wait.` });
  }
  if (qp95 !== null && qp95 > 120) hints.push({ level: 'warn', text: `Queue time p95 is ${fmtDur(qp95)}. Jobs wait more than two minutes for a runner at the slow end.` });
  if (criticalP95 !== null && criticalP95 > 600) hints.push({ level: 'warn', text: `Workflow wall time p95 for ${critical} is ${fmtDur(criticalP95)} (first job created to last job done, per attempt).` });
  const minsOn = kind => all.filter(j => j.ran_on === kind).reduce((a, j) => a + (j.duration_s || 0) / 60, 0);
  const hostedMin = minsOn('hosted'), otherMin = minsOn('other'), ownMin = minsOn('own-no-agent');
  if (hostedMin > 0) hints.push({ level: 'warn', text: `${Math.round(hostedMin)} job minutes ran on GitHub-hosted runners, outside this fleet.` });
  if (otherMin > 0) hints.push({ level: 'warn', text: `${Math.round(otherMin)} job minutes ran on other runners this dashboard cannot see (unclassified).` });
  if (ownMin > 0) hints.push({ level: 'warn', text: 'Some jobs ran on your runners without an agent; load and headroom leave them out.' });
  if (!hints.length && mode !== 'empty') hints.push({ level: 'ok', text: 'The fleet has headroom at the current merge rate.' });
  const out = {
    window: asked,
    effective_window: win,
    merges_per_day_target: target,
    fleet,
    pools,
    wall_p95_s: criticalP95,
    queue_by_labels: queueByLabels,
    jobs_started: all.filter(j => j.started_at).length,
    hints,
  };
  if (critical) out.wall_workflow = critical;
  // Fleet-wide: only the unfiltered answer carries it (capacity() keeps it).
  if (!only) {
    // Jobs created up to 72 h earlier may still be running in the window,
    // as the server reads them; samples start at DATA_START.
    const demand = mockDemand(jobsInWindow(data, from - 72 * HOUR, now), from, now, (t0, t1) => (t1 <= DATA_START ? null : onlineAvg(data, t0, t1, null)));
    if (demand) out.demand = demand;
  }
  return out;
}
const CAPACITY_FLEET_WIDE = ['merges_per_day_target', 'fleet', 'pools', 'wall_workflow', 'wall_p95_s', 'jobs_started', 'hints', 'demand'];

const REPO_RE = /^[A-Za-z0-9_.-]+\/[A-Za-z0-9_.-]+$/;

function putSettings(body) {
  if (gh.savefail && body && JSON.stringify([...(body.watched_repos || [])].sort()) !== JSON.stringify([...state.cur.watched_repos].sort())) {
    throw new ApiError(503, 'unavailable', 'The server could not save just now. Try again.');
  }
  const b = body || {};
  const s = state.cur;
  if (!Array.isArray(b.watched_repos) || !b.watched_repos.every(r => typeof r === 'string' && REPO_RE.test(r))) {
    throw new ApiError(400, 'bad_request', 'watched_repos must be a list of owner/repo.');
  }
  if (b.poll_interval_s !== undefined && !(b.poll_interval_s >= 30 && b.poll_interval_s <= 3600)) throw new ApiError(400, 'bad_request', 'poll_interval_s must be 30 to 3600.');
  if (b.github_requests_per_hour !== undefined) checkRequests(b.github_requests_per_hour);
  if (b.github_app_requests_per_hour !== undefined) checkAppRequests(b.github_app_requests_per_hour);
  if (!(b.backfill_hours >= 1 && b.backfill_hours <= 168)) throw new ApiError(400, 'bad_request', 'backfill_hours must be 1 to 168.');
  if (!(b.merges_per_day_target >= 0)) throw new ApiError(400, 'bad_request', 'merges_per_day_target must be 0 or more.');
  s.watched_repos = [...new Set(b.watched_repos)];
  if (b.poll_interval_s !== undefined) s.poll_interval_s = b.poll_interval_s;
  if (b.github_requests_per_hour !== undefined) s.github_requests_per_hour = b.github_requests_per_hour;
  if (b.github_app_requests_per_hour !== undefined) s.github_app_requests_per_hour = b.github_app_requests_per_hour;
  s.backfill_hours = b.backfill_hours;
  s.merges_per_day_target = b.merges_per_day_target;
  return getSettings();
}

function checkRequests(n) {
  if (n !== 0 && !(n >= 60 && n <= 5000)) throw new ApiError(400, 'bad_request', 'github_requests_per_hour must be 60–5000, or 0 for the default');
}

function checkAppRequests(n) {
  if (n !== 0 && !(n >= 60 && n <= 15000)) throw new ApiError(400, 'bad_request', 'github_app_requests_per_hour must be 60–15000, or 0 for the default');
}

// What the poller works with: both mock logins act as a GitHub user, the App
// token (?gh=apptoken) does not.
function syncLimits() {
  const app = state.cur.github_app_requests_per_hour || 4000;
  const source = gh.appToken ? { app_requests_per_hour: app, default_app_requests_per_hour: 4000 } : {};
  if (appTokenInUse() || tokenSource(0)?.fallback === 'none') return { user_login: false, poll_interval_s: state.cur.poll_interval_s, min_poll_interval_s: 1, requests_per_hour: app, default_requests_per_hour: 400, ...source };
  return { ...source, user_login: true, poll_interval_s: Math.max(state.cur.poll_interval_s, 120), min_poll_interval_s: 120,
    requests_per_hour: state.cur.github_requests_per_hour || 400, default_requests_per_hour: 400 };
}

function getSettings() {
  const out = { ...state.cur, github_sync: syncLimits(), watched_repos: [...state.cur.watched_repos], provider_rules: (state.cur.provider_rules || []).map(r => ({ ...r })), github_app: ghConnection() };
  const token = tokenSource(Date.now());
  if (token) out.github_token_source = token;
  // ?mock=tailnet: a dashboard on a tailnet name (Add machine shows the hint).
  if (SCENARIO === 'tailnet') out.public_url = TAILNET_URL;
  return out;
}

// ---------------------------------------------------------------------------
// Connect GitHub. ?gh= picks the starting state (persisted for the tab):
//   not_configured  no app, no token: Connect GitHub opens "Set up GitHub"
//   candidate       set up: a Client ID pasted, step 3 (Connect) next
//   wide            connected, but the installation grants more than read
//   connect         an app, no token: the one Connect GitHub button
//   pending|confirm connecting: the device code, then the account to confirm
//   midflow         reloaded mid-flow: the code screen comes back (GitHub
//                   "approves" 20 s after load)
//   connected       an app connection, no poll token
//   paused          shared account near its limit, recovered on retry
//   cooldown        the same pause; Retry sync is refused for a few seconds (429)
//   listlimited     synced, but the repository list is rate-limited: cached repos
//   listempty       the same with nothing cached
//   noinstall       connected, but the app is installed on no repo yet
//   savefail        connected; every tick fails to save (the tick reverts)
//   own             a Client ID pasted from the ⋯ menu (confirm the account)
//   runners         connected, with a remembered runner token (provision)
//   ownconfirm      your own app approved on GitHub, waiting for the confirm
//                   (Settings: One more step; Overview: one more step bar)
//   connected_own   connected, and a Client ID saved from the ⋯ menu:
//                   Connect with this app (confirm; the connection stays until then)
//   connected_pending  connected, Connect with this app clicked, reloaded mid-flow:
//                   the code screen comes back and the connection stays
//   connected_ownconfirm  the same after GitHub approved: the "Connect as" confirm
//   token           no app, a poll token: "Connected with a token"
//   disconnected    an app and a poll token (the default)
//   reconnect|demo  reconnect needed; server run --demo
//   apptoken        a GitHub App token in use (SPEC §4.1.1); the connected
//                   account is the fallback
//   apptokenfail    its renewal fails and it has expired: the connected
//                   account syncs. "Try again now" brings the App token back
//   apptokendown    the same without any login: nothing syncs
//   apptokennotinstalled  the App is on none of the watched repositories: the
//                   connected account syncs
//   apptokenrestart the token source was changed and the server not restarted:
//                   the last token still works

const GH_KEY = 'agentsmith.mock.gh';
const gh = (() => {
  let start = 'disconnected';
  try {
    const q = new URLSearchParams(location.search);
    if (q.has('gh')) sessionStorage.setItem(GH_KEY, q.get('gh'));
    start = sessionStorage.getItem(GH_KEY) || start;
  } catch { /* default */ }
  const conn = { apptoken: 'connected', apptokenfail: 'connected', apptokennotinstalled: 'connected', apptokenrestart: 'connected', runners: 'connected', connected: 'connected', listlimited: 'connected', listempty: 'connected', wide: 'connected', noinstall: 'connected', savefail: 'connected', connected_own: 'connected', connected_pending: 'connected', connected_ownconfirm: 'connected', reconnect: 'reconnect_needed', not_configured: 'not_configured', candidate: 'not_configured', token: 'not_configured', demo: 'demo_disabled' }[start] || 'disconnected';
  // candidate: a pasted Client ID not yet connected; uiApp: the connected
  // dashboard-created app ({client_id, slug}).
  const s = { conn, flow: null, repoError: '', candidate: null, uiApp: null, wide: start === 'wide', listLimited: start === 'listlimited' ? 'cached' : start === 'listempty' ? 'empty' : '', noinstall: start === 'noinstall', savefail: start === 'savefail' };
  if (start === 'candidate' || start === 'own' || start === 'ownconfirm' || start === 'connected_own' || start === 'connected_pending' || start === 'connected_ownconfirm') s.candidate = { client_id: 'Iv23liMOCKAPP001' };
  // These start without a poll token, so the card shows the app path alone.
  if (start === 'paused' || start === 'cooldown') {
    s.cooldown = start === 'cooldown';
    state.settings.github_token_set = false;
    s.conn = 'connected';
    s.pauseUntil = Date.now() + 20 * MIN;
  }
  if (start.startsWith('apptoken')) s.appToken = { apptoken: 'ok', apptokennotinstalled: 'not_installed', apptokenrestart: 'restart_needed' }[start] || 'failed';
  if (start === 'runners') state.settings.provision_token_set = true;
  if (['apptoken', 'apptokenfail', 'apptokendown', 'apptokennotinstalled', 'apptokenrestart', 'runners', 'not_configured', 'candidate', 'connect', 'pending', 'confirm', 'connected', 'listlimited', 'listempty', 'wide', 'noinstall', 'savefail', 'own', 'ownconfirm', 'midflow', 'connected_own', 'connected_pending', 'connected_ownconfirm'].includes(start)) state.settings.github_token_set = false;
  if (start === 'midflow') s.flow = { state: 'pending', started: Date.now() + 14e3, expires: Date.now() + 15 * 60e3, id: mockFlowId() };
  if (start === 'ownconfirm') s.flow = { state: 'awaiting_confirmation', started: Date.now(), expires: Date.now() + 15 * 60e3, id: mockFlowId(), candidate: true };
  // Connected, own app clicked, reloaded mid-flow: the flow is still this
  // session's and the old connection stays active until the confirm.
  if (start === 'connected_pending') s.flow = { state: 'pending', started: Date.now() + 14e3, expires: Date.now() + 15 * 60e3, id: mockFlowId(), candidate: true };
  if (start === 'connected_ownconfirm') s.flow = { state: 'awaiting_confirmation', started: Date.now(), expires: Date.now() + 15 * 60e3, id: mockFlowId(), candidate: true };
  if (start === 'pending' || start === 'confirm') s.flow = { state: start === 'confirm' ? 'awaiting_confirmation' : 'pending', started: Date.now(), expires: Date.now() + 15 * 60e3, id: mockFlowId() };
  return s;
})();

const GH_REPOS = [
  { id: 101, full_name: 'acme/web', private: true, installation_id: 7 },
  { id: 102, full_name: 'acme/api', private: true, installation_id: 7 },
  { id: 103, full_name: 'acme/docs', private: false, installation_id: 7 },
  { id: 104, full_name: 'acme/infra', private: true, installation_id: 7 },
];
const isPublicRepo = repo => GH_REPOS.some(g => !g.private && g.full_name === repo.toLowerCase());

// The GitHub App token source (api.GitHubTokenSource), null without one.
function tokenSource(now) {
  if (!gh.appToken) return null;
  const fallback = gh.conn === 'connected' ? 'app' : state.cur.github_token_set ? 'poll_token' : 'none';
  if (gh.appToken === 'ok') return { kind: 'command', in_use: true, expires_at: iso(now + 42 * MIN), renews_at: iso(now + 37 * MIN), fallback };
  if (gh.appToken === 'restart_needed') return { kind: 'url', in_use: true, expires_at: iso(now + 42 * MIN), renews_at: iso(now + 37 * MIN), error: 'restart_needed', failing_since: iso(now - 4 * MIN), fallback };
  return { kind: 'command', in_use: false, error: gh.appToken, failing_since: iso(now - 26 * MIN), next_attempt_at: iso(now + 9 * MIN), fallback };
}
const appTokenInUse = () => gh.appToken === 'ok' || gh.appToken === 'restart_needed';

function ghSources() {
  const s = state.cur;
  const app = gh.conn === 'connected' || gh.conn === 'reconnect_needed';
  if (appTokenInUse()) return { polling: 'app_token', runners: 'app_token', registration: s.provision_token_set ? 'provision_token' : 'none' };
  return {
    polling: app ? 'app' : s.github_token_set ? 'poll_token' : 'none',
    runners: app ? 'app' : s.github_token_set ? 'poll_token' : 'none',
    registration: s.provision_token_set ? 'provision_token' : (!app && s.github_token_set) ? 'poll_token' : 'none',
  };
}

function ghConnection() {
  // The built-in app (SPEC §4.1): the shared Agent Smith CI app.
  const c = { state: gh.conn, client_id: 'Iv23liSxKSwA1fXRMZZ9', app_slug: 'agent-smith-ci', app_owner: 'agent-grid', client_id_source: 'built_in', sources: ghSources() };
  if (gh.uiApp) Object.assign(c, { client_id: gh.uiApp.client_id, app_slug: gh.uiApp.slug || '', client_id_source: 'dashboard' });
  if (gh.conn === 'not_configured') { delete c.client_id; delete c.app_slug; delete c.client_id_source; }
  if (gh.candidate) c.candidate = { ...gh.candidate };
  if (gh.wide && gh.conn === 'connected') c.extra_permissions = ['administration:write'];
  if (gh.conn === 'connected' || gh.conn === 'reconnect_needed') {
    Object.assign(c, { login: 'octo-admin', user_id: 4242, connected_at: new Date(Date.now() - 3 * 86400e3).toISOString() });
  }
  if (gh.conn === 'reconnect_needed') c.reason = 'refresh_rejected';
  return c;
}

function ghFlowState() {
  const f = gh.flow;
  if (!f) return { state: 'none' };
  if (['pending', 'awaiting_confirmation'].includes(f.state) && Date.now() > f.expires) f.state = 'expired';
  // The mock "approves" on GitHub six seconds after the start.
  if (f.state === 'pending' && Date.now() - f.started > 6000) f.state = 'awaiting_confirmation';
  const out = { state: f.state };
  if (['pending', 'awaiting_confirmation'].includes(f.state)) out.expires_at = new Date(f.expires).toISOString();
  // A reload mid-flow shows this session its code again (SPEC §4.1).
  if (f.state === 'pending') Object.assign(out, { user_code: 'WDJB-MJHT', interval_s: 5 });
  if (f.state === 'awaiting_confirmation') Object.assign(out, { login: 'octo-admin', user_id: 4242, flow_id: f.id });
  // B2: only a pasted Client ID needs a person to confirm the account.
  if (f.state === 'awaiting_confirmation' && f.candidate) out.confirm_required = true;
  return out;
}

function mockFlowId() {
  return [...crypto.getRandomValues(new Uint8Array(16))].map(b => b.toString(16).padStart(2, '0')).join('');
}

function githubRoute(method, p, body) {
  if (gh.conn === 'demo_disabled') throw new ApiError(403, 'forbidden', 'GitHub is disabled in demo mode');
  const route = `${method} ${p}`;
  if (route === 'POST /api/ui/github/device') {
    if (gh.conn === 'not_configured' && !gh.candidate) throw new ApiError(400, 'bad_request', 'no GitHub App is configured on this server');
    const cur = ghFlowState();
    if (['pending', 'awaiting_confirmation'].includes(cur.state)) throw new ApiError(409, 'conflict', 'a GitHub connection is already pending');
    gh.flow = { state: 'pending', started: Date.now(), expires: Date.now() + 15 * 60e3, id: mockFlowId(), candidate: !!gh.candidate };
    if (gh.candidate) return { user_code: 'WDJB-MJHT', verification_uri: 'https://github.com/login/device', expires_at: new Date(gh.flow.expires).toISOString(), interval_s: 5, app_slug: gh.candidate.slug || '' };
    return { user_code: 'WDJB-MJHT', verification_uri: 'https://github.com/login/device', expires_at: new Date(gh.flow.expires).toISOString(), interval_s: 5, app_slug: 'agent-smith-ci', app_owner: 'agent-grid' };
  }
  if (route === 'GET /api/ui/github/device') return ghFlowState();
  if (route === 'DELETE /api/ui/github/device') {
    if (gh.flow && ['pending', 'awaiting_confirmation'].includes(gh.flow.state)) gh.flow.state = 'cancelled';
    return null;
  }
  if (route === 'POST /api/ui/github/device/confirm') {
    if (ghFlowState().state !== 'awaiting_confirmation') throw new ApiError(409, 'conflict', 'nothing to confirm');
    if (!body || body.flow_id !== gh.flow.id) throw new ApiError(409, 'conflict', 'this confirmation is for another connection attempt; reload');
    gh.flow.state = 'connected';
    gh.conn = 'connected';
    if (gh.candidate) { gh.uiApp = { client_id: gh.candidate.client_id, slug: gh.candidate.slug || '' }; gh.candidate = null; }
    return ghConnection();
  }
  if (route === 'GET /api/ui/github/repos') {
    if (gh.conn !== 'connected') return { items: [], error: gh.conn === 'reconnect_needed' ? 'reconnect_needed' : 'not_connected' };
    // A new dashboard-created app is installed nowhere yet.
    if (gh.uiApp && !gh.uiApp.installed) {
      const out = { items: [], error: 'no_installations' };
      if (gh.uiApp.slug) { out.install_url = `https://github.com/apps/${gh.uiApp.slug}/installations/new`; gh.uiApp.installed = true; }
      return out;
    }
    if (gh.noinstall) return { items: [], error: 'no_installations', install_url: 'https://github.com/apps/agent-smith-ci/installations/new' };
    const out = { items: GH_REPOS, install_url: 'https://github.com/apps/agent-smith-ci/installations/new' };
    if (gh.pauseUntil > Date.now()) Object.assign(out, { error: 'rate_limited', incomplete: true });
    if (gh.listLimited) Object.assign(out, { error: 'rate_limited', incomplete: true }, gh.listLimited === 'empty' ? { items: [] } : null);
    if (gh.wide) out.extra_permissions = ['administration:write'];
    return out;
  }
  if (route === 'GET /api/ui/github/connection') return ghConnection();
  if (route === 'GET /api/ui/github/sync') return { ...githubStatus(Date.now()), ...(SCENARIO === 'syncing' ? { retry_pending: true } : {}) };
  if (route === 'POST /api/ui/github/sync') {
    if (SCENARIO === 'syncrefused') throw Object.assign(new ApiError(429, 'rate_limited', 'Try again in 24 seconds.'), { retryAfter: 24 });
    if (SCENARIO === 'synclow') throw new ApiError(429, 'rate_limited', 'The GitHub allowance is low: 1412 requests are left and a sync on request needs 1600. It refills in 23 min; the regular sync goes on.');
    if (gh.cooldown && Date.now() < (gh.cooldownUntil ||= Date.now() + 8000)) throw new ApiError(429, 'rate_limited', 'Try again in 8 seconds.');
    if (['failed', 'not_installed'].includes(gh.appToken) && !gh.retrying) {
      gh.retrying = true;
      setTimeout(() => { gh.appToken = 'ok'; gh.retrying = false; }, 1000);
    }
    if (gh.pauseUntil && !gh.retrying) {
      gh.retrying = true;
      setTimeout(() => { gh.pauseUntil = 0; gh.retrying = false; }, 1000);
    }
    return null;
  }
  if (route === 'PUT /api/ui/github/app') {
    const b = body || {};
    if (b.client_id && !b.app_url) {
      if (!/^Iv[0-9A-Za-z.]{1,64}$/.test(b.client_id)) throw new ApiError(400, 'bad_request', 'a Client ID starts with Iv and has only letters, digits and dots');
      gh.candidate = { client_id: b.client_id };
      return ghConnection();
    }
    if (b.app_url && !b.client_id) {
      const m = /^https:\/\/github\.com\/(?:apps|settings\/apps|organizations\/[A-Za-z0-9-]+\/settings\/apps)\/([a-z0-9-]+)\/?$/.exec(b.app_url);
      if (!m) throw new ApiError(400, 'bad_request', "paste the app's address, like https://github.com/apps/agent-smith-1a2b");
      if (gh.candidate) gh.candidate.slug = m[1];
      else if (gh.uiApp) gh.uiApp.slug = m[1];
      else throw new ApiError(409, 'conflict', 'paste the Client ID first');
      return ghConnection();
    }
    throw new ApiError(400, 'bad_request', 'send client_id or app_url');
  }
  if (route === 'DELETE /api/ui/github/app') { gh.candidate = null; return null; }
  if (route === 'DELETE /api/ui/github/connection') {
    if (gh.uiApp && !gh.candidate) gh.candidate = { client_id: gh.uiApp.client_id, slug: gh.uiApp.slug };
    if (gh.uiApp) { gh.uiApp = null; gh.conn = 'not_configured'; if (gh.flow) gh.flow.state = 'cancelled'; return null; }
    gh.conn = 'disconnected';
    if (gh.flow) gh.flow.state = 'cancelled';
    return null;
  }
  throw new ApiError(404, 'not_found', `No mock for ${route}.`);
}

// The server's pasted PowerShell line (powerShellCommand in
// internal/server/join_powershell.go), character for character; a server test
// compares the two. It reads the whole HTTP 200 body before invoking it, and a
// failure prints one fixed line that never repeats the command.
export function mockPowerShellCommand(url, token, short) {
  const plain = url.startsWith('http://');
  const target = short ? url + '/join/' + token.slice(4) + '.ps1' : url + '/install.ps1';
  const notServed = short
    ? 'agentsmith: the join link was not served as a complete HTTP 200 response'
    : 'agentsmith: install.ps1 was not served as a complete HTTP 200 response';
  const languageGuard = "if ($ExecutionContext.SessionState.LanguageMode -ne 'FullLanguage') { Write-Warning 'agentsmith: this PowerShell session is restricted (constrained language mode); the installer needs an unrestricted elevated PowerShell'; $global:LASTEXITCODE=1; return }; ";
  const gone = short ? "if ($c -eq 404) { $e+=': it may have expired, been used or been revoked' }; " : '';
  let cmd = "& { $ErrorActionPreference='Stop'; " + languageGuard + "$body=$null; $c=0; try { $r=[Net.HttpWebRequest][Net.WebRequest]::Create('" + target + "'); $r.AllowAutoRedirect=$false; $r.Timeout=10000; $r.ReadWriteTimeout=30000; ";
  if (plain) cmd += '$r.Proxy=$null; ';
  cmd += "$p=$r.GetResponse(); try { $c=[int]$p.StatusCode; if ($c -ne 200) { throw 'HTTP status' }; $s=[IO.StreamReader]::new($p.GetResponseStream(),[Text.UTF8Encoding]::new($false),$false); try { $t=$s.ReadToEnd() } finally { $s.Dispose() }; if ($p.ContentLength -ge 0 -and [Text.Encoding]::UTF8.GetByteCount($t) -ne $p.ContentLength) { throw 'Incomplete download' }; $body=$t } finally { $p.Dispose() } } "
    + "catch { $body=$null; $x=$_.Exception; while ($x -and $x -isnot [Net.WebException]) { $x=$x.InnerException }; $e='" + notServed + "'; "
    + 'if ($x -and $x.Response) { $c=[int]$x.Response.StatusCode }; '
    + "if ($c -and $c -ne 200) { $e+=' (HTTP '+$c+')'; " + gone + '} '
    + "elseif ($x -and ([string]$x.Status -in 'TrustFailure','SecureChannelFailure' -or $x.GetBaseException() -is [Security.Authentication.AuthenticationException])) { $e='agentsmith: this machine does not trust the TLS certificate of " + url + "' } "
    + "elseif ($x -and ([string]$x.Status -in 'ConnectFailure','NameResolutionFailure','Timeout' -or $x.GetBaseException() -is [Net.Sockets.SocketException])) { $e='agentsmith: Can''t reach the dashboard at " + url + ". Is this machine on the same network (Tailscale)?' }; "
    + '$Host.UI.WriteErrorLine($e); $global:LASTEXITCODE=1 }; '
    + 'if ($null -ne $body) { try { ';
  if (short) cmd += '& ([scriptblock]::Create($body))';
  else {
    cmd += "$old=$env:AGENTSMITH_JOIN_TOKEN; try { $env:AGENTSMITH_JOIN_TOKEN='" + token + "'; & ([scriptblock]::Create($body))";
    if (plain) cmd += ' -AllowHttp';
    cmd += ' } finally { $env:AGENTSMITH_JOIN_TOKEN=$old }';
  }
  return cmd + " } catch { $Host.UI.WriteErrorLine('agentsmith: installation failed'); $global:LASTEXITCODE=1 } } }";
}

// Join tokens made in this tab: id → { kind, expires, revoked, created }.
const joinCodes = new Map();

function joinToken(body) {
  const b = body || {};
  const short = b.kind === 'short';
  const ttl = b.ttl_minutes || (short ? 15 : 60);
  const uses = b.uses || 1;
  if (short && (uses !== 1 || ttl > 60)) throw new ApiError(400, 'bad_request', 'a short join code is single use and expires within 1–60 minutes');
  // ?mock=oldinstaller: the server's dist/install.sh predates short links.
  if (short && SCENARIO === 'oldinstaller') throw new ApiError(409, 'installer_outdated', 'short join links need the current install.sh in the server\'s dist/: refresh dist (make dist)');
  if (!(ttl >= 1 && ttl <= 10080)) throw new ApiError(400, 'bad_request', 'ttl_minutes must be 1 to 10080.');
  if (!(uses >= 1 && uses <= 50)) throw new ApiError(400, 'bad_request', 'uses must be 1 to 50.');
  if (b.runner) {
    if (uses !== 1) throw new ApiError(400, 'bad_request', 'a join token that creates a runner must be single-use (uses 1): it registers a runner on your repo');
    if (ttl > 60) throw new ApiError(400, 'bad_request', 'a join token that creates a runner must expire within 60 minutes (ttl_minutes 1–60): it registers a runner on your repo');
    // A one-time runner token (SPEC §4): "github_pat_bad…" is refused, any
    // other is used once; Remember stores it as the provision token.
    if (b.runner_token) {
      if (/^github_pat_bad/.test(b.runner_token)) throw new ApiError(400, 'bad_request', `GitHub refused the token for this repo: it needs Administration: write on ${b.runner.repo}`);
      if (b.remember_runner_token) state.cur.provision_token_set = true;
    }
    if (!state.cur.watched_repos.includes(b.runner.repo)) throw new ApiError(400, 'bad_request', 'The runner repo must be on the watch list.');
    const c = b.runner.count || 1;
    if (!(c >= 1 && c <= 8)) throw new ApiError(400, 'bad_request', 'count must be 1 to 8.');
  }
  const token = short ? 'asc_testcodetestcode' : 'asj_TESTTOKEN'; // obviously fake
  const id = joinCodes.size + 1;
  // The first command made in the tab is used by build-5 about 8 s later.
  if (!state.joinAt) state.joinAt = Date.now() + 8000;
  joinCodes.set(id, { kind: short ? 'short' : 'long', expires: Date.now() + ttl * MIN, revoked: false, joins: id === 1 });
  const out = {
    id,
    token,
    expires_at: iso(Date.now() + ttl * MIN),
    command: SCENARIO === 'tailnet'
      ? `if as_sh=$(curl -fsS --connect-timeout 10 --noproxy '*' -L --max-redirs 0 -w '%{http_code}' '${TAILNET_URL}/install.sh'); then case $as_sh in *200) printf '%s\\n' "\${as_sh%200}" | AGENTSMITH_JOIN_TOKEN=${token} sh -s -- --join '${TAILNET_URL}' --allow-http${fetchScriptEnd.replace(PUBLIC_URL, TAILNET_URL)}`
      : `${fetchScript(PUBLIC_URL)} AGENTSMITH_JOIN_TOKEN=${token} sh -s -- --join '${PUBLIC_URL}'${fetchScriptEnd}`,
  };
  const windowsURL = SCENARIO === 'tailnet' ? TAILNET_URL : PUBLIC_URL;
  const windowsStatus = new URLSearchParams(location.search).get('windows') || 'ok';
  out.windows = ['ok', 'binaries_missing', 'installer_missing', 'installer_outdated'].includes(windowsStatus) ? windowsStatus : 'ok';
  // As the server: an invitation that creates a runner has no Windows command.
  if (b.runner) out.windows = 'runner_unsupported';
  if (out.windows === 'ok') {
    out.powershell_command = mockPowerShellCommand(windowsURL, token, false);
    if (short) out.powershell_short_command = mockPowerShellCommand(windowsURL, token, true);
  }
  if (short) {
    out.short_command = SCENARIO === 'tailnet'
      ? `curl -fsS --connect-timeout 10 -x '' ${TAILNET_URL}/join/${token.slice(4)} | sh`
      : `curl -fsS --connect-timeout 10 ${PUBLIC_URL}/join/${token.slice(4)} | sh`;
  }
  return out;
}

function joinCodeStatus(id) {
  const c = joinCodes.get(id);
  if (!c) throw new ApiError(404, 'not_found', 'No join token with that id.');
  const out = { id, kind: c.kind, state: 'unused', expires_at: iso(c.expires) };
  if (c.joins && state.joinAt && Date.now() >= state.joinAt && !c.revoked) {
    return { ...out, state: 'used', machine_id: 'build-5', machine_name: 'build-5', from_ip: '192.0.2.15', used_at: iso(state.joinAt) };
  }
  if (c.revoked) return { ...out, state: 'revoked' };
  if (Date.now() >= c.expires) return { ...out, state: 'expired' };
  return out;
}

// ---------------------------------------------------------------------------
// MCP API tokens (SPEC §5.5). The mock password is anything but 'wrong'.

const apiTokens = [
  { id: 'tk_0a1b2c3d4e5f6071', name: 'claude-laptop', created_at: new Date(Date.now() - 9 * 24 * HOUR).toISOString(),
    expires_at: new Date(Date.now() + 81 * 24 * HOUR).toISOString(), last_used_at: new Date(Date.now() - 2 * HOUR).toISOString() },
  { id: 'tk_1b2c3d4e5f607182', name: 'codex-ci', created_at: new Date(Date.now() - 3 * HOUR).toISOString(),
    expires_at: new Date(Date.now() + 30 * 24 * HOUR).toISOString() },
  { id: 'tk_2c3d4e5f60718293', name: 'old-worker', created_at: new Date(Date.now() - 40 * 24 * HOUR).toISOString(),
    expires_at: new Date(Date.now() - 10 * 24 * HOUR).toISOString(), last_used_at: new Date(Date.now() - 12 * 24 * HOUR).toISOString() },
];

function apiTokenView(t) {
  const now = Date.now();
  const state = t.revoked_at ? 'revoked' : new Date(t.expires_at).getTime() <= now ? 'expired' : 'active';
  const out = { id: t.id, name: t.name, scope: t.scope || 'read', created_at: t.created_at, expires_at: t.expires_at, state };
  if (t.tools) out.tools = [...t.tools];
  if (t.last_used_at) out.last_used_at = t.last_used_at;
  if (state === 'active' && now - new Date(t.created_at).getTime() < 24 * HOUR) out.new = true;
  return out;
}

function createAPIToken(b) {
  b = b || {};
  if (!b.password || b.password === 'wrong') throw new ApiError(401, 'wrong_password', 'Wrong admin password.');
  const name = String(b.name || '').trim();
  if (!name || name.length > 64) throw new ApiError(400, 'bad_request', 'name must be 1-64 bytes');
  const scope = b.scope || 'read', tools = b.tools || [];
  const operate = scope === 'operate';
  if (operate) {
    if (!state.cur.mcp_operate) throw new ApiError(400, 'bad_request', 'MCP operate is disabled.');
    if (!tools.length || new Set(tools).size !== tools.length || tools.some(t => !OPERATE_TOOLS.includes(t))) {
      throw new ApiError(400, 'bad_request', 'Choose at least one distinct operate tool.');
    }
  } else if (scope !== 'read' || tools.length) throw new ApiError(400, 'bad_request', 'Invalid token scope or grants.');
  const days = b.expires_days || (operate ? 7 : 90);
  if (!(operate ? [7, 30] : [30, 90, 365]).includes(days)) throw new ApiError(400, 'bad_request', 'Invalid token expiry.');
  const demo = gh.conn === 'demo_disabled';
  if (apiTokens.filter(t => apiTokenView(t).state === 'active').length >= (demo ? 3 : 20)) throw new ApiError(409, 'conflict', 'Too many active tokens; revoke one first.');
  const made = Date.now(); // read once: two readings can differ by a millisecond
  const t = { id: 'tk_' + Math.random().toString(16).slice(2, 18).padEnd(16, '0'), name, scope,
    created_at: new Date(made).toISOString(), expires_at: new Date(made + (demo ? 1 : days) * DAY).toISOString() };
  if (operate) t.tools = [...tools];
  apiTokens.unshift(t);
  return { ...apiTokenView(t), token: 'ask_MOCKTOKENNOTREAL', mcp_url: PUBLIC_URL + '/mcp' };
}

// ---------------------------------------------------------------------------
// Router

const sleep = ms => new Promise(r => setTimeout(r, ms));

// The Overview with the on-demand decision on it, made for the whole fleet
// whatever the project or runner filter: waiting() is the unfiltered queue,
// earlier() its jobs from an earlier read.
function withBurst(d, waiting, earlier = () => undefined) {
  const set = state.cur.burst;
  if (set.mode === 'off') return d;
  return { ...d, burst: overviewBurst(set, waiting(), Date.now(), isPublicRepo, earlier(), waitingListing(Date.now())), ...(d.fleet_wide ? { fleet_wide: [...d.fleet_wide, 'burst'] } : {}) };
}

export async function handle(method, path, body, mode) {
  await sleep(90 + Math.random() * 140);
  state.cur = mode === 'empty' ? state.emptySettings : state.settings;
  const url = new URL(path, 'http://mock.invalid');
  const p = url.pathname;
  const q = url.searchParams;
  const route = `${method} ${p}`;

  if (route === 'POST /api/ui/login') {
    if (!body || !body.password) throw new ApiError(400, 'bad_request', 'Enter the admin password.');
    if (body.password === 'wrong') throw new ApiError(401, 'unauthorized', 'Wrong password.');
    state.authed = true;
    sessionStorage.setItem('agentsmith.mock.authed', '1');
    return me();
  }
  if (route === 'POST /api/ui/logout') {
    state.authed = false;
    sessionStorage.setItem('agentsmith.mock.authed', '0');
    return null;
  }
  if (!state.authed) throw new ApiError(401, 'unauthorized', 'Sign in to continue.');
  if (route === 'GET /api/ui/me') return me();
  if (mode === 'error') throw new ApiError(500, 'internal', 'Mock error: the server could not load this data.');
  const now = Date.now();
  const period = route === 'GET /api/ui/overview' && overviewPeriod(q, now);
  if (WAITING_MODES.includes(mode)) {
    useFixture(mode);
    if (route === 'GET /api/ui/runner-labels') return runnerLabels(q, mode, true);
    if (route === 'GET /api/ui/overview') {
      const only = repoFilter(q);
      const history = overviewJobs(null, period, now, only, waitingJobs(now));
      const base = waitingOverview(period.win, now, only, runnerFilter(q), period, history);
      return withBurst({ ...markStale(base), live_runners: liveRunners(q, mode, true), sample_window: sampleWindow(period.win), windows: offeredWindows(null, 0),
        ...(only ? { repos: [...only].sort(), fleet_wide: OVERVIEW_FLEET_WIDE.filter(f => !base.runner_scope || !OVERVIEW_RUNNER_SCOPED.test(f)) } : {}) },
      () => waitingOverview('1h', now).waiting, () => waitingOverview('1h', now).live.waiting_earlier_read);
    }
    if (route === 'GET /api/ui/machines') return waitingMachines(Date.now(), repoFilter(q), q.get('no_agent') === '1' ? runnerFilter(q) : null);
    if (route === 'GET /api/ui/capacity' && mode === NO_AGENT_MODE) return capacityNoAgent(capacity(q, mode), waitingNoAgent());
    const wm = p.match(/^\/api\/ui\/machines\/([^/]+)$/);
    const detail = wm && method === 'GET' ? waitingMachineDetail(decodeURIComponent(wm[1]), Date.now()) : undefined;
    if (detail) {
      const win = windowOf(q);
      return { ...detail, window: win, ...machineJobHistory(detail.recent_jobs, win, Date.now()) };
    }
    const wr = p.match(/^\/api\/ui\/repos\/([^/]+)\/([^/]+)\/routing$/);
    if (wr && method === 'GET') return waitingRouting(`${decodeURIComponent(wr[1])}/${decodeURIComponent(wr[2])}`, Date.now());
    const rr = p.match(/^\/api\/ui\/repos\/([^/]+)\/([^/]+)\/(runners|test-workflow)$/);
    if (rr && method === 'GET') {
      const repo = `${decodeURIComponent(rr[1])}/${decodeURIComponent(rr[2])}`;
      const base = handleFleet(method, p, body, mode);
      return rr[3] === 'runners' ? waitingRepoRunners(repo, base, Date.now()) : waitingTestWorkflow(repo, base);
    }
  }
  const fleet = handleFleet(method, p, body, mode, q);
  if (fleet !== undefined) return fleet;

  if (route === 'GET /api/ui/overview') {
    const d = overview(q, mode, now, period);
    if (SCENARIO === 'scalerbudget' || SCENARIO === 'scalerrecovered') {
      d.scaler_alerts = scalerStatus(state.cur.scaler, SCENARIO, state.cur.vm_limit, now).alerts;
    }
    if (SCENARIO === 'nottaken') {
      const gaveUp = (id, min, more) => ({ code: 'job_not_taken', severity: 'critical', event_id: String(id), job_id: id, repo: 'acme/web', since: iso(now - min * MIN), text: 'GitHub gave up on a job because no runner took it. Run it again.', ...more });
      d.scaler_alerts = [gaveUp(41, 5), gaveUp(42, 90, { severity: 'warning', text: 'GitHub gave up on a job because no runner took it. The run was started again afterwards.' })];
      Object.assign(d.github, { source: 'app', checks_refused: true, checks_unread: 3 });
    }
    d.live_runners = liveRunners(q, mode, false);
    return withBurst(d, () => waitingPicture(scenarioData(mode), now).waiting);
  }
  if (route === 'GET /api/ui/machines') return machinesList(q, mode);
  if (route === 'GET /api/ui/runner-labels') return runnerLabels(q, mode);
  let m = p.match(/^\/api\/ui\/machines\/([^/]+)$/);
  if (m && method === 'GET') return machineDetail(decodeURIComponent(m[1]), q, mode);
  if (m && method === 'PATCH') return renameMachine(decodeURIComponent(m[1]), body, mode);
  m = p.match(/^\/api\/ui\/machines\/([^/]+)\/revoke$/);
  if (m && method === 'POST') return revokeMachine(decodeURIComponent(m[1]), body, mode);
  m = p.match(/^\/api\/ui\/machines\/([^/]+)\/stop-mark$/);
  if (m && (method === 'POST' || method === 'DELETE')) {
    const id = decodeURIComponent(m[1]);
    if (method === 'POST') STOP_MARKS.set(id, { at: new Date().toISOString(), by: 'user' });
    else STOP_MARKS.delete(id);
    return {};
  }
  m = p.match(/^\/api\/ui\/machines\/([^/]+)\/drain$/);
  if (m && method === 'PUT') return drainMachine(decodeURIComponent(m[1]), body, mode);
  if (m && method === 'DELETE') return undrainMachine(decodeURIComponent(m[1]), mode);
  if (route === 'GET /api/ui/jobs') return jobsList(q, mode);
  m = p.match(/^\/api\/ui\/jobs\/([^/]+)$/);
  if (m && method === 'GET') return jobDetail(m[1], mode);
  if (route === 'GET /api/ui/repos') return repos(q, mode);
  if (route === 'GET /api/ui/benchmarks') return benchmarks(q, mode);
  if (route === 'GET /api/ui/capacity') return capacity(q, mode);
  m = p.match(/^\/api\/ui\/repos\/([^/]+)\/([^/]+)\/routing$/);
  if (m && method === 'GET') return (await import('./mock_routing.js')).routing(`${decodeURIComponent(m[1])}/${decodeURIComponent(m[2])}`, mode);
  m = p.match(/^\/api\/ui\/jobs\/(\d+)\/placement$/);
  if (m && method === 'GET') return (await import('./mock_routing.js')).placement(await jobDetail(m[1], mode));
  if (route === 'GET /api/ui/costs') {
    const c = costs(state.cur, (await handle('GET', '/api/ui/machines', null, mode)).items, Date.now());
    if (SCENARIO !== 'costs') return c;
    // Over the limit at any time of the day.
    const limit = c.limit && { ...c.limit, usd: Math.max(c.limit.usd, 27.4), reached: true };
    return { ...c, runs_today: 86, ...(limit ? { limit } : {}) };
  }
  if (route === 'PUT /api/ui/cloud-costs') putBill(body.rows);
  if (route === 'PUT /api/ui/cloud-costs' || route === 'GET /api/ui/cloud-costs') return cloudCosts(SCENARIO === 'costs' ? 12.8 : null);
  if (route === 'GET /api/ui/settings') return getSettings();
  const refuse = (status, code, msg) => { throw new ApiError(status, code, msg); };
  if (route === 'GET /api/ui/scaler') return scalerStatus(state.cur.scaler || scalerSettings(''), SCENARIO, state.cur.vm_limit || scalerLimit(''), Date.now(), refuse);
  if (p.startsWith('/api/ui/alarms')) return alarms(method, p, body, SCENARIO, refuse);
  if (p.startsWith('/api/ui/burst')) state.burst ||= burstScene(SCENARIO, Date.now());
  if (route === 'GET /api/ui/burst') {
    if (SCENARIO === 'burstfail') throw new ApiError(500, 'internal', 'internal error');
    return burstStatus(state.cur.burst, state.burst, githubStatus(Date.now()).stale);
  }
  if (route === 'POST /api/ui/burst/resume' || route === 'POST /api/ui/burst/delete-all') {
    if (!body?.password || body.password === 'wrong') throw new ApiError(401, 'wrong_password', 'Wrong admin password.');
    if (SCENARIO === 'burstfail' && route.endsWith('delete-all')) throw new ApiError(500, 'burst_state_unknown', 'No new on-demand VM starts, and this request sent no delete, but what is left could not be read. Ask again in a minute.');
    return burstAct(state.cur.burst, state.burst, route.endsWith('delete-all'), githubStatus(Date.now()).stale);
  }
  if (route === 'GET /api/ui/release') return release();
  if (route === 'PUT /api/ui/settings') return putSettings(body);
  if (route === 'PATCH /api/ui/settings') {
    const b = body || {};
    // The scaler is sent on its own (SPEC.md §3.10).
    if (b.scaler) {
      state.cur.scaler = scalerPatch(state.cur.scaler || scalerSettings(''), b.scaler, b.password, SCENARIO, state.cur.vm_limit || scalerLimit(''), refuse);
      return getSettings();
    }
    const t = b.merges_per_day_target;
    const { poll_interval_s: every, github_requests_per_hour: hourly, github_app_requests_per_hour: appHourly } = b;
    if (t === undefined && !b.watch && !b.provider_rules && !b.burst && !b.vm_prices && !b.vm_limit && every === undefined && hourly === undefined && appHourly === undefined) throw new ApiError(400, 'bad_request', 'nothing to change: send poll_interval_s, github_requests_per_hour, github_app_requests_per_hour, merges_per_day_target, watch, provider_rules, vm_prices, vm_limit or burst');
    if (every !== undefined && !(every >= 30 && every <= 3600)) throw new ApiError(400, 'bad_request', 'poll_interval_s must be 30–3600');
    if (hourly !== undefined) checkRequests(hourly);
    if (appHourly !== undefined) checkAppRequests(appHourly);
    // The mode alone changes nothing else.
    if (b.burst && Object.keys(b.burst).length === 1 && b.burst.mode) b.burst = { ...state.cur.burst, mode: b.burst.mode };
    if (b.burst) {
      if (!(Number.isInteger(b.burst.max_vms) && b.burst.max_vms >= 1 && b.burst.max_vms <= 50)) throw new ApiError(400, 'bad_request', 'burst max_vms must be 1–50');
      const bad = (b.burst.pools || []).findIndex(p => !p.repos.length || !p.repos.every(r => REPO_RE.test(r)));
      if (bad >= 0) throw new ApiError(400, 'bad_request', `pool ${bad + 1}: name 1–20 repos`);
      const saved = state.cur.burst.pools.flatMap(p => p.repos);
      (b.burst.pools || []).forEach((p, i) => p.repos.map(r => r.toLowerCase()).forEach(r => {
        if (isPublicRepo(r) && !saved.includes(r)) throw new ApiError(409, 'burst_public_repo', `pool ${i + 1}: ${r} is public. Public repositories get no on-demand VMs.`);
      }));
      if (b.burst.mode === 'on') throw new ApiError(409, 'burst_unavailable', 'This version can only show what it would start (dry run). It can\'t create cloud VMs yet.');
    }
    // Validate rules before writing anything, like the server.
    const rules = b.provider_rules ? cleanRules(b.provider_rules) : null;
    if (t !== undefined) {
      if (typeof t !== 'number' || !(t >= 0)) throw new ApiError(400, 'bad_request', 'merges_per_day_target must be ≥ 0');
      state.cur.merges_per_day_target = t;
    }
    if (b.watch) {
      // One repo, merged into the stored list (SPEC §5.2).
      const repo = String(b.watch.repo || '').toLowerCase();
      if (!REPO_RE.test(repo)) throw new ApiError(400, 'bad_request', `watched repo "${b.watch.repo}" is not owner/repo`);
      if (gh.savefail) throw new ApiError(503, 'unavailable', 'The server could not save just now. Try again.');
      const cur = state.cur.watched_repos;
      const has = cur.includes(repo);
      if (b.watch.watch && !has) {
        if (cur.length >= 50) throw new ApiError(400, 'bad_request', 'at most 50 watched repos');
        cur.push(repo);
      }
      if (!b.watch.watch && has) state.cur.watched_repos = cur.filter(r => r !== repo);
    }
    const row = (b.vm_prices || []).findIndex(x => !x.names.length);
    if (row >= 0) throw new ApiError(400, 'bad_request', `price row ${row + 1}: name at least one machine`);
    if (rules) state.cur.provider_rules = rules;
    if (b.vm_prices) state.cur.vm_prices = b.vm_prices;
    if (b.vm_limit) state.cur.vm_limit = b.vm_limit;
    if (every !== undefined) state.cur.poll_interval_s = every;
    if (hourly !== undefined) state.cur.github_requests_per_hour = hourly;
    if (appHourly !== undefined) state.cur.github_app_requests_per_hour = appHourly;
    // A missing azure keeps the stored one; null removes it.
    if (b.burst?.azure) b.burst.azure = { vm_size: 'Standard_D8ads_v6', ...b.burst.azure };
    if (b.burst) state.cur.burst = { azure: state.cur.burst.azure, ...b.burst, pools: (b.burst.pools || []).map(p => ({ ...p, repos: p.repos.map(r => r.toLowerCase()) })) };
    return getSettings();
  }
  if (p === '/api/ui/settings/github-token' && (method === 'PUT' || method === 'DELETE')) {
    const kind = q.get('kind') || (body && body.kind) || 'poll';
    if (kind !== 'poll' && kind !== 'provision') throw new ApiError(400, 'bad_request', 'kind must be poll or provision.');
    const field = kind === 'provision' ? 'provision_token_set' : 'github_token_set';
    if (method === 'PUT') {
      if (!body || typeof body.token !== 'string' || body.token.trim().length < 10) throw new ApiError(400, 'bad_request', 'That does not look like a GitHub token.');
      state.cur[field] = true;
    } else {
      if (!body || !body.password || body.password === 'wrong') throw new ApiError(401, 'wrong_password', 'Wrong admin password.');
      state.cur[field] = false;
    }
    return null;
  }
  if (route === 'PUT /api/ui/settings/mcp-operate') {
    if (!body || !body.password || body.password === 'wrong') throw new ApiError(401, 'wrong_password', 'Wrong admin password.');
    if (typeof body.mcp_operate !== 'boolean') throw new ApiError(400, 'bad_request', 'mcp_operate must be a boolean');
    state.cur.mcp_operate = body.mcp_operate;
    return null;
  }
  if (route === 'GET /api/ui/api-tokens') return { items: apiTokens.map(apiTokenView) };
  if (route === 'POST /api/ui/api-tokens') return createAPIToken(body);
  m = p.match(/^\/api\/ui\/api-tokens\/([^/]+)$/);
  if (m && method === 'DELETE') {
    const t = apiTokens.find(x => x.id === decodeURIComponent(m[1]));
    if (t && !t.revoked_at) t.revoked_at = new Date().toISOString();
    return null;
  }
  if (route === 'POST /api/ui/join-tokens') return joinToken(body);
  m = p.match(/^\/api\/ui\/join-tokens\/(\d+)$/);
  if (m && method === 'GET') return joinCodeStatus(Number(m[1]));
  if (m && method === 'DELETE') {
    const c = joinCodes.get(Number(m[1]));
    if (!c || c.revoked || joinCodeStatus(Number(m[1])).state === 'used') throw new ApiError(409, 'conflict', 'this join token was already used or revoked');
    c.revoked = true;
    return null;
  }
  if (p.startsWith('/api/ui/github/')) return githubRoute(method, p, body);
  throw new ApiError(404, 'not_found', `No mock for ${route}.`);
}
