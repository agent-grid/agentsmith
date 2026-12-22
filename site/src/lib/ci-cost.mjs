// The maths behind the landing page's CI cost calculator. Pure functions, no
// DOM, so scripts/ci-cost.test.mjs can check them under node --test.

// GitHub-hosted per-minute list prices in USD, from GitHub's Actions runner
// pricing page (PRICES_SOURCE), checked on PRICES_CHECKED. docs/benchmarks.md
// uses the same Linux 4-core rate.
export const PRICES_SOURCE = 'https://docs.github.com/en/billing/reference/actions-runner-pricing'
export const PRICES_CHECKED = '2026-12-15'
export const RUNNERS = [
  // standard: a standard runner, on every plan. The others are larger
  // runners, for Team and Enterprise Cloud only.
  { id: 'linux-2', label: 'Linux, 2-core (standard)', short: 'Linux 2-core', perMinute: 0.006, standard: true },
  { id: 'linux-4', label: 'Linux, 4-core', short: 'Linux 4-core', perMinute: 0.012 },
  { id: 'linux-8', label: 'Linux, 8-core', short: 'Linux 8-core', perMinute: 0.022 },
  { id: 'linux-16', label: 'Linux, 16-core', short: 'Linux 16-core', perMinute: 0.042 },
  { id: 'windows-2', label: 'Windows, 2-core (standard)', short: 'Windows 2-core', perMinute: 0.010, standard: true },
  { id: 'windows-4', label: 'Windows, 4-core', short: 'Windows 4-core', perMinute: 0.022 },
  { id: 'windows-8', label: 'Windows, 8-core', short: 'Windows 8-core', perMinute: 0.042 },
  { id: 'macos', label: 'macOS, standard (3 or 4-core)', short: 'macOS', perMinute: 0.062, standard: true },
  { id: 'macos-12', label: 'macOS, 12-core', short: 'macOS 12-core', perMinute: 0.077 },
  { id: 'macos-m2pro', label: 'macOS, 5-core M2 Pro', short: 'macOS M2 Pro', perMinute: 0.102 },
]

// Machines a self-hosted fleet can run on. Runners per machine is what our own
// fleet runs (docs/benchmarks.md): 3 CI runners on a Mac mini (M4, 16 GB) and
// 2 to 4 on each 8-vCPU cloud VM. $160 a month is the average list price of
// our cloud VMs ($640 a month for four).
export const MACHINES = {
  macmini: { label: 'Mac mini, financed', monthly: 75, runners: 3 },
  vm: { label: 'Cloud VM, 8 vCPU', monthly: 160, runners: 3 },
}

// One-click scenarios. agentHeavy is our own fleet's usage (docs/benchmarks.md
// and the dashboard's job history): about 175,000 billed minutes a month, jobs
// averaging 8 minutes, spread over the whole day and week because coding agents
// push around the clock, with the busiest hour at about 2.25× the average hour.
// The team presets assume people push during a 10-hour working day.
export const PRESETS = {
  smallTeam: { label: 'Small team (20k min)', minutes: 20000, runner: 'linux-4', duration: 6, busyDays: 22, busyHours: 10, busyShare: 80, peakFactor: 1.5, machine: 'macmini' },
  agentHeavy: { label: 'Agent-heavy (175k min)', minutes: 175000, runner: 'linux-4', duration: 8, busyDays: 30, busyHours: 24, busyShare: 100, peakFactor: 2.25, machine: 'macmini' },
  macos: { label: 'macOS builds (30k min)', minutes: 30000, runner: 'macos', duration: 10, busyDays: 22, busyHours: 10, busyShare: 80, peakFactor: 1.5, machine: 'macmini' },
}
export const DEFAULT_PRESET = 'agentHeavy'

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

// Hours in an average month (365 × 24 ÷ 12).
export const HOURS_PER_MONTH = 730

// Peak-hour arrival rate in jobs per minute. The busy-hour jobs are spread
// over the busy hours of the month, times how much busier the busiest hour is
// than an average busy hour (at least 1). The other jobs are spread over the
// remaining hours, and the result is whichever rate is higher, so a low busy
// share can never size a fleet below the off-hours load.
export function peakArrivalsPerMinute({ jobsPerMonth, busyDays, busyHours, busyShare, peakFactor }) {
  const hours = Math.min(busyDays * busyHours, HOURS_PER_MONTH)
  if (!(jobsPerMonth > 0) || !(hours > 0)) return 0
  const offHours = HOURS_PER_MONTH - hours
  // With no hours left over, every job runs in a busy hour.
  const share = offHours > 0 ? Math.min(Math.max(busyShare, 0), 1) : 1
  const busyRate = (jobsPerMonth * share * Math.max(peakFactor, 1)) / hours
  const offRate = offHours > 0 ? (jobsPerMonth * (1 - share)) / offHours : 0
  return Math.max(busyRate, offRate) / 60
}

// Erlang C values near a target can land a hair above it from rounding alone.
const TOLERANCE = 1e-9

// The smallest number of runners at which a job waits with probability at
// most maxWaitProb and the mean wait is at most maxMeanWait minutes.
export function sizeRunners({ arrivalsPerMinute, durationMinutes, maxWaitProb, maxMeanWait, limit = 100000 }) {
  const a = arrivalsPerMinute * durationMinutes
  if (!(a > 0)) return { runners: 0, load: 0, waitProb: 0, meanWait: 0, utilisation: 0 }
  // Erlang B is carried from one candidate to the next (the same recursion as
  // erlangB), so sizing costs O(runners), not O(runners²), at large loads.
  const first = Math.max(1, Math.floor(a) + 1)
  let b = erlangB(first - 1, a)
  for (let n = first; n <= limit; n++) {
    b = (a * b) / (n + a * b)
    const p = (n * b) / (n - a * (1 - b))
    const w = (p * durationMinutes) / (n - a)
    if (p <= maxWaitProb + TOLERANCE && w <= maxMeanWait + TOLERANCE) {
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

// The whole calculation for one set of inputs. jobsPerMonth null means
// "auto": minutes ÷ duration. Shares and probabilities are fractions.
// invalid is true when there is CI to run but an input that sizing divides
// by or multiplies with is 0, so the page never shows "0 runners, save 100%",
// or a wait target is 0, which no finite fleet meets.
// included is the plan's monthly allowance in dollars (PLANS); it comes off
// the hosted bill, which never goes below $0. volumeMachines is the count
// that would run the minutes if every runner were busy around the clock:
// the floor beneath the peak-sized count.
export function scenario({ minutes, runner, duration, jobsPerMonth = null, busyDays, busyHours, busyShare, peakFactor, maxWaitProb, maxMeanWait, machineMonthly, runnersPerMachine, included = 0 }) {
  const rate = (RUNNERS.find((r) => r.id === runner) ?? RUNNERS[1]).perMinute
  const hostedList = minutes * rate
  const hosted = Math.max(0, hostedList - Math.max(0, included))
  const volumeRunners = minutes / (HOURS_PER_MONTH * 60)
  const volumeMachines = minutes > 0 ? Math.max(1, Math.ceil(volumeRunners / Math.max(1, Math.floor(runnersPerMachine)))) : 0
  const base = { rate, hostedList, hosted, volumeRunners, volumeMachines }
  const jobs = jobsPerMonth ?? (duration > 0 ? minutes / duration : 0)
  const arrivals = peakArrivalsPerMinute({ jobsPerMonth: jobs, busyDays, busyHours, busyShare, peakFactor })
  // A wait target of 0 needs infinitely many runners: no finite quote.
  const hasLoad = minutes > 0 || jobs > 0
  if (hasLoad && !(jobs > 0 && duration > 0 && arrivals > 0 && maxWaitProb > 0 && maxMeanWait > 0 && runnersPerMachine >= 1)) return { ...base, jobs, arrivals, sizing: null, invalid: true }
  const sizing = sizeRunners({ arrivalsPerMinute: arrivals, durationMinutes: duration, maxWaitProb, maxMeanWait })
  if (!sizing) return { ...base, jobs, arrivals, sizing: null, invalid: false }
  const { machines, monthly } = selfHostedCost({ runners: sizing.runners, runnersPerMachine, machineMonthly })
  return { ...base, jobs, arrivals, sizing, invalid: false, machines, selfHosted: monthly, savings: hosted - monthly }
}

// The smallest whole monthly minutes, at or above inputs.minutes, at which
// self-hosting costs no more than hosted, with every other input held (jobs
// follow minutes ÷ duration). Rounded up to the next 100 when that still pays.
// null if hosted stays cheaper up to BREAK_EVEN_LIMIT minutes, or the inputs
// are invalid.
//
// Exact, not sampled. The hosted bill rises steadily with minutes; the machine
// count never falls as minutes rise (more jobs, more load, never fewer
// runners), so the self-hosted cost is a staircase. With k machines,
// self-hosting pays from the first minute at which hosted ≥ k × machine cost.
// If the count there is still k, that minute is the answer, since every
// earlier minute needed at least k machines and billed less. Otherwise it
// jumps to the new count and repeats; the count only grows.
export const BREAK_EVEN_LIMIT = 10_000_000
export function breakEvenMinutes(inputs) {
  const at = (minutes) => scenario({ ...inputs, minutes, jobsPerMonth: null })
  const pays = (s) => s.sizing !== null && s.savings >= 0
  const start = Math.max(1, Math.ceil(inputs.minutes))
  const first = at(start)
  if (first.invalid || first.sizing === null) return null
  const answer = (m) => {
    const rounded = Math.ceil(m / 100) * 100
    return rounded <= BREAK_EVEN_LIMIT && pays(at(rounded)) ? rounded : m
  }
  if (pays(first)) return answer(start)
  const rate = first.rate
  const machineMonthly = Math.max(0, inputs.machineMonthly)
  const included = Math.max(0, inputs.included ?? 0)
  if (!(rate > 0)) return null
  let machines = first.machines
  for (;;) {
    let m = Math.max(start, Math.ceil((machines * machineMonthly + included) / rate))
    if (m > BREAK_EVEN_LIMIT) return null
    let s = at(m)
    if (s.sizing === null) return null
    if (s.machines > machines) {
      machines = s.machines
      continue
    }
    // Floating point can leave hosted a hair short at m: step to the next minute.
    if (!pays(s)) {
      m += 1
      s = at(m)
      if (s.sizing === null) return null
      if (s.machines > machines) {
        machines = s.machines
        continue
      }
    }
    return pays(s) ? answer(m) : null
  }
}

// The scenario a preset describes, with the default wait targets and its machine.
export function presetScenario(id) {
  const p = PRESETS[id]
  const m = MACHINES[p.machine]
  return scenario({
    minutes: p.minutes, runner: p.runner, duration: p.duration,
    busyDays: p.busyDays, busyHours: p.busyHours, busyShare: p.busyShare / 100, peakFactor: p.peakFactor,
    maxWaitProb: 0.1, maxMeanWait: 1, machineMonthly: m.monthly, runnersPerMachine: m.runners,
  })
}

// GitHub's included Actions usage per month, in dollars, by plan. Private
// repositories only: standard runners are free for public ones. Self-hosted
// minutes are free and don't use it. From PLANS_SOURCE, checked PLANS_CHECKED.
export const PLANS_SOURCE = 'https://docs.github.com/en/billing/concepts/product-billing/github-actions'
export const PLANS_CHECKED = '2026-12-21'
// larger: whether the plan can use larger runners (Team and Enterprise Cloud).
export const PLANS = {
  free: { label: 'Free', included: 12, larger: false },
  pro: { label: 'Pro', included: 18, larger: false },
  team: { label: 'Team', included: 18, larger: true },
  enterprise: { label: 'Enterprise Cloud', included: 300, larger: true },
}

// The calculator page's simple view: one minutes slider and an OS toggle; the
// rest are these assumptions, editable under Customise. Jobs of about 5
// minutes (also a good target to aim for), a team's working week with a 1.5×
// busiest hour, short queues, and Mac minis.
export const SIMPLE = {
  minutes: 175000,
  os: 'linux',
  duration: 5,
  busyDays: 22,
  busyHours: 10,
  busyShare: 80,
  peakFactor: 1.5,
  maxWaitProb: 10,
  maxMeanWait: 1,
  machine: 'macmini',
  plan: 'team',
}
// The OS toggle picks these runners; Customise offers every size.
export const OS_RUNNERS = { linux: 'linux-4', windows: 'windows-4', macos: 'macos' }
// On plans without larger runners, the toggle picks the standard runner.
export const STANDARD_RUNNERS = { linux: 'linux-2', windows: 'windows-2', macos: 'macos' }
export function runnerFor(os, plan) {
  return (PLANS[plan]?.larger ? OS_RUNNERS : STANDARD_RUNNERS)[os] ?? OS_RUNNERS.linux
}
export function runnerAllowed(runnerId, plan) {
  const r = RUNNERS.find((x) => x.id === runnerId)
  return Boolean(r && (r.standard || PLANS[plan]?.larger))
}

// The minutes slider is logarithmic: position 0..1000 maps to 1,000..500,000
// minutes, rounded to two significant figures so the value reads cleanly.
export const SLIDER = { steps: 1000, min: 1000, max: 500000 }
export function sliderToMinutes(pos) {
  const t = Math.min(Math.max(pos, 0), SLIDER.steps) / SLIDER.steps
  const raw = SLIDER.min * (SLIDER.max / SLIDER.min) ** t
  const unit = 10 ** (Math.floor(Math.log10(raw)) - 1)
  return Math.min(SLIDER.max, Math.max(SLIDER.min, Math.round(raw / unit) * unit))
}
export function minutesToSlider(minutes) {
  const m = Math.min(Math.max(minutes, SLIDER.min), SLIDER.max)
  return Math.round((Math.log(m / SLIDER.min) / Math.log(SLIDER.max / SLIDER.min)) * SLIDER.steps)
}
