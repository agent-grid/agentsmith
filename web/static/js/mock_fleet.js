import { mockAdmission } from './admission.js';
// Mock answers for "Run this repo on my fleet" (SPEC.md §3.5), kept apart
// from mock.js. Scenarios (?mock=…):
//   fleet0     no machine allows provisioning yet: step 0 shows
//   fleet      eligible machines, one same-owner and one other-owner trust line
//   fleetlive  a request in progress whose lines advance on each poll
//   fleetdone  runners online and the first job landed
//   fleetbare  the only runner has none of GitHub's default labels
// Placeholder names only: mini-1, mini-2, box-1, box-2, acme/web, acme/api.
import { ApiError } from './api.js';
import { provisionSizeTemplate, releaseLane, roleError } from './labels.js';

export const FLEET_MODES = ['fleet0', 'fleet', 'fleetlive', 'fleetdone', 'fleetbare'];

const iso = t => new Date(t).toISOString();
const MACHINES = [
  { id: 'm-1a2b3c4d', name: 'mini-1', os: 'darwin', arch: 'arm64' },
  { id: 'm-2b3c4d5e', name: 'mini-2', os: 'darwin', arch: 'arm64' },
  { id: 'm-3c4d5e6f', name: 'box-1', os: 'linux', arch: 'amd64' },
  { id: 'm-4d5e6f70', name: 'box-2', os: 'linux', arch: 'amd64' },
];
// A Windows machine is listed in every scenario, never eligible and with no
// fix (SPEC.md §3.6): AgentSmith can't create runners there yet.
const WINDOWS = { id: 'm-5e6f7081', name: 'win-1', os: 'windows', arch: 'amd64' };

const st = { request: null, polls: 0 };

function machineLines(mode, repo) {
  const now = Date.now();
  const base = m => ({ id: m.id, name: m.name, os: m.os, arch: m.arch, eligible: false, default: false, other_repos: [], managed_runners: 0 });
  const allowFix = provisionSizeTemplate(repo);
  if (mode === 'fleet0') {
    return [
      { ...base(MACHINES[0]), reason: 'provision_off', fix: allowFix },
      { ...base(MACHINES[1]), reason: 'provision_off', fix: allowFix },
      { ...base(MACHINES[2]), reason: 'repo_not_allowed', fix: allowFix, other_repos: ['acme/api'], trust_warning: 'same_owner' },
      { ...base(MACHINES[3]), reason: 'offline', offline_since: iso(now - 3 * 3600e3) },
      { ...base(WINDOWS), reason: mockAdmission() ? mockAdmission() : 'windows_unsupported' },
    ];
  }
  const busy = st.request && st.request.open;
  return [
    { ...base(MACHINES[0]), eligible: !busy, default: !busy, reason: busy ? 'in_progress' : undefined },
    { ...base(MACHINES[1]), eligible: true, default: true, other_repos: ['acme/api'], trust_warning: 'same_owner', managed_runners: 1 },
    { ...base(MACHINES[2]), eligible: true, default: false, other_repos: ['other-org/site'], trust_warning: 'other_owner', managed_runners: 2 },
    { ...base(MACHINES[3]), reason: 'root', fix: 'sudo agentsmith service install agent --user USER' },
    { ...base(WINDOWS), reason: mockAdmission() ? mockAdmission() : 'windows_unsupported' },
  ];
}

function runnersFor(mode) {
  // ?mock=1: the runners the Routing mock counts, so the status line agrees.
  if (!FLEET_MODES.includes(mode) && mode !== 'empty') {
    const r = (id, machine, name) => ({ machine_id: id, machine, name, managed: true, status: 'online', busy: false, labels: ['self-hosted', 'Linux', 'X64', 'ci'] });
    return [r('m_mock000000000001', 'build-1', 'linux-x64-1'), r('m_mock000000000001', 'build-1', 'linux-x64-2'), r('m_mock000000000001', 'build-1', 'linux-x64-3'), r('m_mock000000000002', 'build-2', 'linux-x64-4')];
  }
  if (mode === 'fleetbare') return [{ machine_id: MACHINES[2].id, machine: 'box-1', name: 'linux-x64-1', managed: true, status: 'online', busy: false, labels: [DEMO_SIZE] }];
  if (mode !== 'fleetdone') return [];
  return [
    { machine_id: MACHINES[0].id, machine: 'mini-1', name: 'macos-arm64-1', managed: true, status: 'online', busy: false, labels: ['self-hosted', 'macOS', 'ARM64', DEMO_SIZE] },
    { machine_id: MACHINES[0].id, machine: 'mini-1', name: 'macos-arm64-2', managed: true, status: 'online', busy: true, labels: ['self-hosted', 'macOS', 'ARM64', DEMO_SIZE] },
    { machine_id: MACHINES[1].id, machine: 'mini-2', name: 'macos-arm64-3', managed: true, status: 'offline', busy: false, labels: ['self-hosted', 'macOS', 'ARM64', DEMO_SIZE] },
  ];
}

// linesFor are the runs-on lines that reach these runners, as the server makes
// them: none for one without a role (?mock= has at most one role per runner).
export function linesFor(runners) {
  return [...new Set(runners.filter(r => r.labels.some(l => !roleError(l)) && !r.labels.some(releaseLane)).map(r => `[${r.labels.join(', ')}]`))];
}

// The capability line per OS/arch pool, as the server builds it.
const OSL = { linux: 'Linux', darwin: 'macOS' };
const ARCHL = { amd64: 'X64', arm64: 'ARM64' };
const NAMEOS = { linux: 'linux', darwin: 'macos' };
const NAMEARCH = { amd64: 'x64', arm64: 'arm64' };
const DEMO_SIZE = 'size-s';

function newRequest(repo, machines, now, label = 'ci') {
  const ms = machines.map(c => MACHINES.find(x => x.id === c.machine_id) || MACHINES[0]);
  const extra = `, ${label}`;
  const runsOn = [...new Set(ms.map(m => `[self-hosted, ${OSL[m.os]}, ${ARCHL[m.arch]}${extra}]`))].sort();
  // Indexes per <os>-<arch> prefix across the request, as the server assigns them.
  const next = {};
  return {
    id: '0123456789abcdef0123456789abcdef', repo, created_at: iso(now), created_by: 'dashboard',
    labels: [label], runs_on: runsOn, open: true,
    machines: machines.map((c, i) => {
      const m = ms[i];
      const prefix = `${NAMEOS[m.os]}-${NAMEARCH[m.arch]}`;
      const names = Array.from({ length: c.count }, () => `${prefix}-${(next[prefix] = (next[prefix] || 0) + 1)}`);
      return { machine_id: m.id, name: m.name, os: m.os, arch: m.arch, count: c.count, state: 'waiting', planned: names, updated_at: iso(now), expires_at: iso(now + 3600e3) };
    }),
  };
}

// Each poll moves every line one step: waiting → creating → registered → online.
const NEXT = { waiting: 'creating', creating: 'registered', registered: 'online' };
function advance(req) {
  const now = Date.now();
  req.machines = req.machines.map((m, i) => {
    const state = NEXT[m.state] || m.state;
    const names = state === 'registered' || state === 'online' ? m.planned : undefined;
    return { ...m, state, runner_names: names, updated_at: iso(now) };
  });
  req.open = req.machines.some(m => m.state === 'waiting' || m.state === 'creating');
  if (req.machines.every(m => m.state === 'online') && !req.first_job) {
    const m = req.machines[0];
    req.first_job = { job_id: 9001, name: 'hello', machine: m.name, machine_id: m.machine_id, started_at: iso(now - 42e3), duration_s: 42, url: 'https://github.com/acme/web/actions/runs/1/job/9001' };
  }
  return req;
}

function doneRequest(repo) {
  const now = Date.now();
  const req = newRequest(repo, [{ machine_id: MACHINES[0].id, count: 2 }], now - 600e3, DEMO_SIZE);
  req.machines[0] = { ...req.machines[0], state: 'online', runner_names: ['macos-arm64-1', 'macos-arm64-2'] };
  req.open = false;
  req.first_job = { job_id: 9001, name: 'test', machine: 'mini-1', machine_id: MACHINES[0].id, started_at: iso(now - 120e3), duration_s: 42, url: 'https://github.com/acme/web/actions/runs/1/job/9001' };
  return req;
}

// The mock repo's jobs of the last 30 days, latest label set per job.
const MOCK_JOBS = [
  { workflow: 'CI', job: 'test', labels: ['self-hosted', 'macOS'] },
  { workflow: 'CI', job: 'lint', labels: ['ubuntu-latest'] },
  { workflow: 'CI', job: 'ui', labels: ['self-hosted', 'macOS', 'ARM64', 'ci'] },
  { workflow: 'Release', job: 'notarize', labels: ['self-hosted', 'macOS', 'ARM64'] },
  { workflow: 'Nightly', job: 'gpu', labels: ['self-hosted', 'gpu'] },
];

function jobMatches(repo, q) {
  const label = (q && q.get('label')) || 'ci';
  const plats = (q && q.getAll('platform')) || [];
  const items = [];
  let lane = false;
  for (const j of MOCK_JOBS) {
    for (const p of plats) {
      const [os, arch] = p.split('/');
      const have = ['self-hosted', OSL[os] || os, ARCHL[arch] || arch, label].map(x => x.toLowerCase());
      if (!j.labels.every(l => have.includes(l.toLowerCase()))) continue;
      const word = [j.workflow, j.job, ...j.labels].map(releaseLane).find(Boolean) || '';
      if (word) lane = true;
      items.push({ workflow: j.workflow, job: j.job, labels: j.labels, runner_labels: have, release_word: word || undefined });
      break;
    }
  }
  items.sort((a, b) => (!!b.release_word - !!a.release_word) || (a.workflow + a.job).localeCompare(b.workflow + b.job));
  return { repo, window_days: 30, items, release_lane: lane };
}

// handleFleet answers the fleet routes, or returns undefined for others.
export function handleFleet(method, p, body, mode, q) {
  const jm = p.match(/^\/api\/ui\/repos\/([^/]+)\/([^/]+)\/job-matches$/);
  if (jm && method === 'GET') return jobMatches(`${decodeURIComponent(jm[1])}/${decodeURIComponent(jm[2])}`.toLowerCase(), q);
  let m = p.match(/^\/api\/ui\/repos\/([^/]+)\/([^/]+)\/(runners|provision|test-workflow)$/);
  if (m) {
    const repo = `${decodeURIComponent(m[1])}/${decodeURIComponent(m[2])}`.toLowerCase();
    if (m[3] === 'runners' && method === 'GET') {
      let requests = [];
      if (mode === 'fleetlive') {
        if (!st.request) st.request = newRequest(repo, [{ machine_id: MACHINES[0].id, count: 2 }, { machine_id: MACHINES[1].id, count: 1 }], Date.now(), DEMO_SIZE);
        requests = [st.request];
      } else if (mode === 'fleetdone') {
        requests = [doneRequest(repo)];
      } else if (st.request) {
        requests = [st.request];
      }
      return {
        repo, watched: true, runners: runnersFor(mode), machines: machineLines(mode, repo),
        last_fleet_job_at: mode === 'fleetdone' ? iso(Date.now() - 120e3) : null,
        credential: 'none', requests,
      };
    }
    if (m[3] === 'provision' && method === 'POST') {
      if (!body || !(body.machines || []).length) throw new ApiError(400, 'bad_request', 'Choose between 1 and 50 machines.');
      if (!body.token) throw new ApiError(400, 'token_required', `Paste a GitHub token for ${repo}.`);
      if (body.token === 'public') throw new ApiError(409, 'public_repo', `${repo} is public: a pull request from a fork could run its code on your machines, so AgentSmith doesn't add self-hosted runners to public repos.`);
      if (body.remember && (!body.password || body.password === 'wrong')) throw new ApiError(401, 'wrong_password', 'Wrong admin password.');
      const label = body.label || 'ci';
      if ((!/^[a-z][a-z0-9-]{1,31}$/.test(label) || !!releaseLane(label) || ['self-hosted', 'linux', 'macos', 'x64', 'arm64'].includes(label) ||
          MACHINES.some(x => x.name === label) || repo.split('/').includes(label))) {
        throw new ApiError(400, 'bad_label', `Extra label "${label}" is not allowed: it should describe a role, such as size-m.`);
      }
      if (!body.ack_release_jobs) {
        const plats = [...new Set(body.machines.map(c => MACHINES.find(x => x.id === c.machine_id)).filter(Boolean).map(x => `${x.os}/${x.arch}`))];
        const r = jobMatches(repo, new URLSearchParams([['label', label], ...plats.map(x => ['platform', x])]));
        if (r.release_lane) throw new ApiError(409, 'release_jobs', `These release-lane jobs of ${repo} could run on the new runners: ${r.items.filter(i => i.release_word).map(i => i.workflow + ' / ' + i.job).join(', ')}. Change those workflows first, or acknowledge to continue.`);
      }
      st.request = newRequest(repo, body.machines, Date.now(), label);
      return st.request;
    }
    if (m[3] === 'test-workflow' && method === 'GET') {
      const own = runnersFor(mode);
      const lines = own.length ? linesFor(own) : (st.request ? st.request.runs_on : []);
      const pool = own.some(r => /^linux/.test(r.name)) ? { os: 'linux', arch: 'amd64' } : { os: 'darwin', arch: 'arm64' };
      return {
        path: '.github/workflows/agentsmith-hello.yml', exists: mode === 'fleetdone',
        run_url: `https://github.com/${repo}/actions/workflows/agentsmith-hello.yml`,
        yaml: !lines.length ? '' : `name: agentsmith hello\non: workflow_dispatch\njobs:\n  hello:\n    runs-on: ${lines[0]}\n    steps:\n      - run: uname -a && echo "runner: $RUNNER_NAME"\n`,
        busiest: { workflow: 'CI', job: 'test', labels: ['ubuntu-latest'], url: `https://github.com/${repo}/actions/runs/1` },
        runs_on: lines, pools: lines.length ? [{ ...pool, runners: own.length || 1 }] : [],
      };
    }
  }
  m = p.match(/^\/api\/ui\/provision-requests\/([0-9a-f]{32})$/);
  if (m) {
    if (!st.request && mode === 'fleetdone') return doneRequest('acme/web');
    if (!st.request) throw new ApiError(404, 'not_found', 'not found');
    if (method === 'GET') return advance(st.request);
    if (method === 'DELETE') {
      st.request.machines = st.request.machines.map(x => (x.state === 'waiting' ? { ...x, state: 'cancelled' } : x));
      st.request.open = st.request.machines.some(x => x.state === 'creating');
      return null;
    }
  }
  if (p === '/api/ui/setup/dismiss' && method === 'POST') {
    st.setupDismissed = true;
    return null;
  }
  return undefined;
}

// setupFor is Overview.setup per scenario.
export function setupFor(mode) {
  if (st.setupDismissed) return { github: true, machine: true, runners: true, job: true, provision_allowed: true, done: true };
  switch (mode) {
    case 'empty': return { github: false, machine: false, runners: false, job: false, provision_allowed: false, done: false };
    case 'fleet0': return { github: true, machine: true, runners: false, job: false, provision_allowed: false, done: false };
    case 'fleetbare': return { github: true, machine: true, runners: true, job: false, provision_allowed: true, done: false };
    case 'fleet': case 'fleetlive': return { github: true, machine: true, runners: false, job: false, provision_allowed: true, done: false };
    default: return { github: true, machine: true, runners: true, job: true, provision_allowed: true, done: true };
  }
}

// exposedFor is Overview.exposed: ?mock=fleetdone shows a repo that turned
// public after runners were added.
export function exposedFor(mode) {
  if (mode !== 'fleetdone') return [];
  return [{ repo: 'acme/web', state: 'public', checked_at: iso(Date.now() - 20 * 60e3),
    machines: [{ id: MACHINES[0].id, name: 'mini-1', draining: false }, { id: MACHINES[1].id, name: 'mini-2', draining: true }] }];
}
