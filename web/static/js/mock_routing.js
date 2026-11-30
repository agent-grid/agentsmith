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

// placement varies by job id so every reason shows in the mock Jobs list.
export function placement(id) {
  const base = { job_id: id, labels: ['self-hosted', 'Linux', 'X64', 'ci'], eligible: 4, idle_approximate: true };
  switch (id % 4) {
    case 0: return { ...base, reason: 'matched', idle: 3, runner: 'linux-x64-1', runner_id: 11, machine: 'build-1', machine_id: 'm_mock000000000001', queue_s: 4, ran_on: 'fleet' };
    case 1: return { ...base, reason: 'waited_busy', idle: 0, runner: 'linux-x64-4', machine: 'build-2', machine_id: 'm_mock000000000002', queue_s: 360, ran_on: 'fleet' };
    case 2: return { ...base, labels: ['ubuntu-latest'], eligible: 0, reason: 'hosted', ran_on: 'hosted', queue_s: 8 };
    default: return { ...base, reason: 'observed', runner: 'ci-old', machine: 'mac-1', machine_id: 'm_mock000000000003', queue_s: 2, ran_on: 'fleet' };
  }
}
