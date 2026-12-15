// The maths behind the landing page's CI cost calculator. Pure functions, no
// DOM, so scripts/ci-cost.test.mjs can check them under node --test.

// GitHub-hosted per-minute list prices in USD, from GitHub's Actions runner
// pricing page (PRICES_SOURCE), checked on PRICES_CHECKED. docs/benchmarks.md
// uses the same Linux 4-core rate.
export const PRICES_SOURCE = 'https://docs.github.com/en/billing/reference/actions-runner-pricing'
export const PRICES_CHECKED = '2026-12-15'
export const RUNNERS = [
  { id: 'linux-2', label: 'Linux, 2-core (standard)', perMinute: 0.006 },
  { id: 'linux-4', label: 'Linux, 4-core', perMinute: 0.012 },
  { id: 'linux-8', label: 'Linux, 8-core', perMinute: 0.022 },
  { id: 'linux-16', label: 'Linux, 16-core', perMinute: 0.042 },
  { id: 'windows-2', label: 'Windows, 2-core (standard)', perMinute: 0.010 },
  { id: 'windows-4', label: 'Windows, 4-core', perMinute: 0.022 },
  { id: 'windows-8', label: 'Windows, 8-core', perMinute: 0.042 },
  { id: 'macos', label: 'macOS, standard (3 or 4-core)', perMinute: 0.062 },
  { id: 'macos-12', label: 'macOS, 12-core', perMinute: 0.077 },
  { id: 'macos-m2pro', label: 'macOS, 5-core M2 Pro', perMinute: 0.102 },
]

// Erlang B blocking probability for n servers and an offered load of a
// Erlangs, by the recursion B(0) = 1, B(k) = a·B(k−1) / (k + a·B(k−1)). Every
// step stays in [0, 1], so it never overflows the way a·ⁿ/n! does.
export function erlangB(n, a) {
  if (!(a > 0)) return 0
  let b = 1
  for (let k = 1; k <= n; k++) b = (a * b) / (k + a * b)
  return b
}

// Erlang C: the probability that a job has to wait for a free runner, for n
// runners and an offered load of a Erlangs. 1 when n ≤ a (the queue grows
// without bound).
export function erlangC(n, a) {
  if (!(a > 0)) return 0
  if (n <= a) return 1
  const b = erlangB(n, a)
  return (n * b) / (n - a * (1 - b))
}

// Mean wait in queue (the same unit as the job duration) for n runners, an
// offered load of a Erlangs and a mean job duration of h.
export function meanWait(n, a, h) {
  if (!(a > 0)) return 0
  if (n <= a) return Infinity
  return (erlangC(n, a) * h) / (n - a)
}

// Peak-hour arrival rate in jobs per minute: the jobs that run in working
// hours, spread over the working hours of the month, times how much busier the
// busiest hour is than an average working hour.
export function peakArrivalsPerMinute({ jobsPerMonth, workDays, workHours, workShare, peakFactor }) {
  const hours = workDays * workHours
  if (!(jobsPerMonth > 0) || !(hours > 0)) return 0
  return (jobsPerMonth * workShare * peakFactor) / hours / 60
}

// The smallest number of runners at which a job waits with probability at
// most maxWaitProb and the mean wait is at most maxMeanWait minutes.
export function sizeRunners({ arrivalsPerMinute, durationMinutes, maxWaitProb, maxMeanWait, limit = 100000 }) {
  const a = arrivalsPerMinute * durationMinutes
  if (!(a > 0)) return { runners: 0, load: 0, waitProb: 0, meanWait: 0, utilisation: 0 }
  for (let n = Math.max(1, Math.floor(a) + 1); n <= limit; n++) {
    const p = erlangC(n, a)
    const w = meanWait(n, a, durationMinutes)
    if (p <= maxWaitProb && w <= maxMeanWait) {
      return { runners: n, load: a, waitProb: p, meanWait: w, utilisation: a / n }
    }
  }
  return null
}

// Machines and monthly cost for a number of runners.
export function selfHostedCost({ runners, runnersPerMachine, machineMonthly }) {
  const machines = runners > 0 ? Math.ceil(runners / Math.max(1, Math.floor(runnersPerMachine))) : 0
  return { machines, monthly: machines * machineMonthly }
}
