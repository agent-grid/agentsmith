// Mock answers for routing and placement (SPEC.md §3.5), for ?mock=1.
// Placeholder machines and repos only.

const T = () => new Date(Date.now() - 42 * 60e3).toISOString();

export function routing(repo, mode) {
  if (mode === 'empty') return { repo, as_of: new Date().toISOString(), items: [] };
  const line = (id, name, n, extra) => ({ machine_id: id, machine: name, eligible_runners: n, ...extra });
  return {
    repo,
    as_of: new Date().toISOString(),
    items: [
      {
        workflow: 'CI', job: 'test', labels: ['self-hosted', 'Linux', 'X64', 'ci'], hosted: false,
        eligible_runners: 4, possible_runners: 0, unplaced_eligible: 0, rules: [],
        machines: [
          line('m_mock000000000001', 'build-1', 3),
          line('m_mock000000000002', 'build-2', 1),
          line('m_mock000000000003', 'mac-1', 0, { reason: 'offline', offline_since: T() }),
        ],
      },
      {
        workflow: 'CI', job: 'test-overflow', labels: ['self-hosted', 'Linux', 'X64', 'overflow-ci'], hosted: false,
        eligible_runners: 3, possible_runners: 1, unplaced_eligible: 0, rules: [],
        machines: [
          line('m_mock000000000001', 'build-1', 3),
          line('m_mock000000000003', 'mac-1', 0, { reason: 'label_mismatch', missing_labels: ['Linux', 'X64', 'overflow-ci'] }),
          line('m_mock000000000004', 'build-3', 0, { reason: 'org_runner', possible_runners: 1 }),
          line('m_mock000000000002', 'build-2', 0, { reason: 'draining' }),
        ],
      },
      {
        workflow: 'Lint', job: 'lint', labels: ['ubuntu-latest'], hosted: true,
        eligible_runners: 0, possible_runners: 0, unplaced_eligible: 0, rules: [],
        machines: [line('m_mock000000000001', 'build-1', 0, { reason: 'label_mismatch', missing_labels: ['ubuntu-latest'] })],
      },
      {
        workflow: 'Release', job: 'publish', labels: ['self-hosted', 'gpu'], hosted: false,
        eligible_runners: 0, possible_runners: 0, unplaced_eligible: 0, rules: [],
        machines: [line('m_mock000000000005', 'build-4', 0, { reason: 'no_runner' })],
      },
    ],
  };
}

// placement says why the mock job j ran where its own data says.
export function placement(j) {
  const own = { job_id: j.id, labels: j.labels || [], queue_s: j.queue_s, ran_on: j.ran_on, runner: j.runner_name, runner_id: j.runner_id, machine: j.machine_name, machine_id: j.machine_id, idle_approximate: true };
  if (j.ran_on === 'hosted') return { ...own, eligible: 0, reason: 'hosted' };
  if (j.ran_on !== 'fleet') return { ...own, eligible: 0, reason: 'unknown' };
  return j.queue_s >= 60 ? { ...own, eligible: 4, idle: 0, reason: 'waited_busy' } : { ...own, eligible: 4, idle: 3, reason: 'matched' };
}
