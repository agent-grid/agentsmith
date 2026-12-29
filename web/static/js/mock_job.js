// GET /api/ui/jobs/{id} in the mock: any job of the lists, and at #/jobs/1 to
// #/jobs/19 one job in each state its page tells apart (pages/job.js).
import { staleJob } from './mock_waiting.js';

const MIN = 60e3, S = 1e3, GiB = 1024 ** 3;
const iso = t => new Date(t).toISOString();
const LINUX = ['self-hosted', 'Linux', 'X64'];

const FLEET = { runner_id: 104, runner_name: 'box-1-a1b2', runner_group: 'Default', ran_on: 'fleet', provider: 'fleet', machine_id: 'm-c41d8e09', machine_name: 'box-1' };
const HOSTED = { runner_id: 900001, runner_name: 'GitHub Actions 12', runner_group: 'GitHub Actions', ran_on: 'hosted', provider: 'github', labels: ['ubuntu-latest'] };
const OWN = { runner_id: 4401, runner_name: 'staging-runner-1', runner_group: 'Default', ran_on: 'own-no-agent', provider: 'own-no-agent', labels: ['self-hosted', 'staging'] };
const PAUSED = { configured: true, stale: true, pause_reason: 'github_reserve', rate_remaining: 70 };

export function jobStates(now) {
  const at = min => iso(now - min * MIN);
  // Queued, started and finished: minutes ago; null: not (yet).
  const job = (id, [queued, started, finished], more) => ({
    id, run_id: 11873500000 + id, run_attempt: 1, repo: 'acme/web', workflow: 'CI', name: 'unit (linux)', branch: 'feat/dark-mode', event: 'pull_request',
    head_sha: 'a1b2c3d4e5f6a7b8c9d0e1f2a3b4c5d6e7f8a9b0', labels: LINUX, html_url: `https://github.com/acme/web/actions/runs/${11873500000 + id}/job/${id}`,
    status: finished !== null ? 'completed' : started !== null ? 'in_progress' : 'queued', ...(finished !== null ? { conclusion: 'success' } : {}),
    created_at: at(queued), started_at: started === null ? null : at(started), completed_at: finished === null ? null : at(finished),
    queue_s: started === null ? null : (queued - started) * 60, duration_s: started === null || finished === null ? null : (started - finished) * 60,
    runner_id: null, started_by: 'alice', github: { configured: true, last_success_at: iso(now - 20 * S) }, ...more,
  });
  return [
    job(1, [20, 18, 12], { ...FLEET, started_by: 'dependabot[bot]', branch: 'dependabot/npm_and_yarn/vite-6.0.1', usage: {
      started_at: at(18), ended_at: at(12), avg_cores: 2.4, cpu_s: 864, peak_cores: 7.8, mem_peak: 6.2 * GiB, mem_avg: 3.1 * GiB, mem_peak_sampled: true, disk_read: 0.4 * GiB, disk_written: 1.9 * GiB } }),
    job(2, [20, 18, 12], { ...HOSTED, conclusion: 'failure', event: 'push', branch: 'main' }),
    job(3, [6, null, null], { fork: true }),
    job(4, [90, null, null], { status: 'waiting', name: 'deploy', event: 'workflow_dispatch', branch: 'main', labels: ['ubuntu-latest'] }),
    job(5, [6, 5, null], { ...FLEET, event: 'schedule', branch: 'main' }),
    job(6, [30, null, 19], { conclusion: 'cancelled', queue_s: 660 }),
    job(7, [10, 40, 36], { ...FLEET, run_attempt: 2, copied: true, queue_s: null }),
    job(8, [200, 190, null], { ...FLEET, unconfirmed: true, confirmed_at: at(150) }),
    job(9, [30, 28, null], { ...FLEET, probably_finished_at: at(4), confirmed_at: iso(now - 20 * S) }),
    staleJob(job(10, [42, null, null], { github: { ...PAUSED, last_success_at: at(40), next_retry_at: at(-20) } }), at(40)),
    job(11, [20, 19, 12], { ...OWN, run_attempt: 2, conclusion: 'timed_out' }),
    job(12, [3, 2, null], { started_by: undefined, event: 'merge_group' }),
    job(13, [30, null, 30], { conclusion: 'cancelled' }),
    job(14, [200, null, null], { unconfirmed: true, github: { configured: false, stale: true } }),
    job(15, [6, null, null], { labels: [] }),
    job(16, [6, null, 6], { conclusion: 'skipped' }),
    job(17, [6, null, 5], { name: 'coverage', labels: [] }),
    job(18, [5 * 24 * 60, null, null], { name: 'deploy', event: 'push', branch: 'main', released_at: at(6), confirmed_at: at(1) }), // approved after 5 days
    staleJob(job(19, [5 * 24 * 60, null, null], { name: 'deploy', event: 'push', branch: 'main', released_at: at(46), github: { ...PAUSED, last_success_at: at(40), next_retry_at: at(-20) } }), at(40)), // so too, before a pause
    job(20, [5 * 24 * 60, 4, 2], { ...FLEET, name: 'deploy', event: 'push', branch: 'main', released_at: at(6), queue_s: 120 }), // so too, and finished
  ];
}

// GitHub names one person a run; a made-up one for each.
export const startedBy = j => ['alice', 'bob', 'dependabot[bot]'][j.run_id % 3];
