import { test } from 'node:test'
import assert from 'node:assert/strict'
import { erlangB, erlangC, meanWait, peakArrivalsPerMinute, sizeRunners, selfHostedCost, scenario, presetScenario, sliderToMinutes, minutesToSlider, RUNNERS, PRESETS, DEFAULT_PRESET, MACHINES, SIMPLE, OS_RUNNERS, PLANS, breakEvenMinutes, HOURS_PER_MONTH, runnerFor, runnerAllowed } from '../src/lib/ci-cost.mjs'

const close = (got, want, tol, msg) => assert.ok(Math.abs(got - want) <= tol, `${msg}: got ${got}, want ${want} ± ${tol}`)

// Erlang C straight from its definition, for small n only (a^n/n! overflows).
function erlangCDirect(n, a) {
  let sum = 0
  let term = 1
  for (let k = 0; k < n; k++) {
    sum += term
    term *= a / (k + 1)
  }
  const top = term * (n / (n - a))
  return top / (sum + top)
}

test('Erlang B matches published table values', () => {
  close(erlangB(10, 5), 0.018385, 1e-6, 'B(10, 5)')
  close(erlangB(1, 1), 0.5, 1e-12, 'B(1, 1)')
  close(erlangB(2, 1), 0.2, 1e-12, 'B(2, 1)')
  close(erlangB(5, 2), 0.036697, 1e-6, 'B(5, 2)')
  assert.equal(erlangB(0, 3), 1)
  assert.equal(erlangB(4, 0), 0)
})

test('Erlang C matches known values', () => {
  // M/M/1: P(wait) is the utilisation.
  close(erlangC(1, 0.7), 0.7, 1e-12, 'C(1, 0.7)')
  // Two servers, one Erlang: exactly 1/3.
  close(erlangC(2, 1), 1 / 3, 1e-12, 'C(2, 1)')
  // Ten servers, five Erlangs: 3.61% (standard Erlang C tables).
  close(erlangC(10, 5), 0.036105, 1e-5, 'C(10, 5)')
  // Call-centre textbook example: 10 Erlangs on 11 agents waits 68.2% of the time.
  close(erlangC(11, 10), 0.6821, 1e-4, 'C(11, 10)')
  assert.equal(erlangC(5, 5), 1)
  assert.equal(erlangC(3, 7), 1)
})

test('the B-recursion Erlang C agrees with the direct formula', () => {
  for (const [n, a] of [[3, 2.5], [8, 6.1], [20, 15], [40, 33.3], [60, 50]]) {
    close(erlangC(n, a), erlangCDirect(n, a), 1e-10, `C(${n}, ${a})`)
  }
})

test('large loads stay finite', () => {
  const c = erlangC(1100, 1000)
  assert.ok(Number.isFinite(c) && c > 0 && c < 1, `C(1100, 1000) = ${c}`)
  const r = sizeRunners({ arrivalsPerMinute: 200, durationMinutes: 5, maxWaitProb: 0.1, maxMeanWait: 1 })
  assert.ok(r.runners > 1000 && r.runners < 1100, `runners ${r.runners}`)
})

test('mean wait is C·h/(n − a)', () => {
  close(meanWait(2, 1, 6), (1 / 3) * 6 / 1, 1e-12, 'W(2, 1, 6)')
  assert.equal(meanWait(2, 2, 6), Infinity)
  assert.equal(meanWait(3, 0, 6), 0)
})

test('a target met exactly is met, despite rounding', () => {
  // 2 runners at 0.5 Erlangs wait exactly 10% of the time, but the float is 0.10000000000000002.
  assert.ok(erlangC(2, 0.5) > 0.1)
  assert.equal(sizeRunners({ arrivalsPerMinute: 0.05, durationMinutes: 10, maxWaitProb: 0.1, maxMeanWait: 1 }).runners, 2)
  // 1 runner at 1/11 Erlang of 10-minute jobs waits exactly 1 minute on average; the float is 1.0000000000000002.
  assert.ok(meanWait(1, 10 / 110, 10) > 1)
  assert.equal(sizeRunners({ arrivalsPerMinute: 1 / 110, durationMinutes: 10, maxWaitProb: 0.1, maxMeanWait: 1 }).runners, 1)
  // The same boundaries through the presets: Agent-heavy at 9,600 min and macOS builds at 1,000 min.
  const at = (id, minutes) => {
    const p = PRESETS[id]
    return scenario({ ...p, minutes, busyShare: p.busyShare / 100, maxWaitProb: 0.1, maxMeanWait: 1, machineMonthly: 75, runnersPerMachine: 3 })
  }
  assert.equal(at('agentHeavy', 9600).sizing.runners, 2)
  assert.equal(at('macos', 1000).sizing.runners, 1)
})

test('sizing picks the smallest runner count that meets both targets', () => {
  // 1 job a minute, 5 minutes each: 5 Erlangs.
  const r = sizeRunners({ arrivalsPerMinute: 1, durationMinutes: 5, maxWaitProb: 0.1, maxMeanWait: 1 })
  assert.equal(r.runners, 9)
  close(r.load, 5, 1e-12, 'load')
  assert.ok(erlangC(8, 5) > 0.1, 'one fewer runner misses the target')
  assert.ok(r.waitProb <= 0.1 && r.meanWait <= 1)
  close(r.utilisation, 5 / 9, 1e-12, 'utilisation')
  // A tight mean-wait target can need more runners than the probability target.
  const tight = sizeRunners({ arrivalsPerMinute: 1, durationMinutes: 5, maxWaitProb: 1, maxMeanWait: 0.01 })
  assert.ok(meanWait(tight.runners, 5, 5) <= 0.01 && meanWait(tight.runners - 1, 5, 5) > 0.01)
  assert.deepEqual(sizeRunners({ arrivalsPerMinute: 0, durationMinutes: 5, maxWaitProb: 0.1, maxMeanWait: 1 }).runners, 0)
})

test('peak arrivals spread working-hour jobs over working hours', () => {
  // 13,200 jobs, 22 days × 10 h, all in hours, no peak: 60 an hour, 1 a minute.
  close(peakArrivalsPerMinute({ jobsPerMonth: 13200, busyDays: 22, busyHours: 10, busyShare: 1, peakFactor: 1 }), 1, 1e-12, 'flat')
  close(peakArrivalsPerMinute({ jobsPerMonth: 13200, busyDays: 22, busyHours: 10, busyShare: 0.8, peakFactor: 2 }), 1.6, 1e-12, 'peak')
  assert.equal(peakArrivalsPerMinute({ jobsPerMonth: 100, busyDays: 0, busyHours: 10, busyShare: 1, peakFactor: 1 }), 0)
  // A low busy share: the 90% of jobs outside the 220 busy hours set the rate.
  close(peakArrivalsPerMinute({ jobsPerMonth: 13200, busyDays: 22, busyHours: 10, busyShare: 0.1, peakFactor: 2 }), (13200 * 0.9) / 510 / 60, 1e-12, 'off-hours')
  // The fleet always covers the monthly average load.
  for (const busyShare of [0, 0.05, 0.3, 0.8, 1]) {
    const perMin = peakArrivalsPerMinute({ jobsPerMonth: 13200, busyDays: 22, busyHours: 10, busyShare, peakFactor: 1 })
    assert.ok(perMin >= 13200 / 730 / 60 - 1e-12, `share ${busyShare}`)
  }
  // Busy hours covering the whole month put every job in them; peak factor is at least 1.
  close(peakArrivalsPerMinute({ jobsPerMonth: 43800, busyDays: 31, busyHours: 24, busyShare: 0.5, peakFactor: 1 }), 1, 1e-12, 'all hours busy')
  close(peakArrivalsPerMinute({ jobsPerMonth: 13200, busyDays: 22, busyHours: 10, busyShare: 1, peakFactor: 0.5 }), 1, 1e-12, 'peak factor floor')
})

test('self-hosted cost rounds machines up', () => {
  assert.deepEqual(selfHostedCost({ runners: 5, runnersPerMachine: 2, machineMonthly: 75 }), { machines: 3, monthly: 225 })
  assert.deepEqual(selfHostedCost({ runners: 0, runnersPerMachine: 2, machineMonthly: 75 }), { machines: 0, monthly: 0 })
})

test('the Linux 4-core rate matches docs/benchmarks.md', () => {
  assert.equal(RUNNERS.find((r) => r.id === 'linux-4').perMinute, 0.012)
})

test('presets: the agent-heavy default matches our fleet and the small cases stay honest', () => {
  assert.equal(DEFAULT_PRESET, 'agentHeavy')
  const heavy = presetScenario('agentHeavy')
  assert.equal(heavy.hosted, 2100) // 175,000 min × $0.012
  assert.equal(heavy.sizing.runners, 14)
  assert.equal(heavy.machines, 5) // 3 runners per Mac mini
  assert.ok(heavy.sizing.waitProb <= 0.1 && heavy.sizing.meanWait <= 1)
  const mac = presetScenario('macos')
  close(mac.hosted, 1860, 1e-9, 'macOS hosted') // 30,000 min × $0.062
  assert.ok(mac.savings > 0)
  for (const id of Object.keys(PRESETS)) assert.ok(presetScenario(id).sizing, id)
  // Few minutes: hosted is cheaper, and the result says so (negative savings).
  const tiny = scenario({ minutes: 3000, runner: 'linux-2', duration: 5, busyDays: 22, busyHours: 10, busyShare: 0.8, peakFactor: 1.5, maxWaitProb: 0.1, maxMeanWait: 1, machineMonthly: 75, runnersPerMachine: 3 })
  assert.ok(tiny.savings < 0, `savings ${tiny.savings}`)
  // A zero that sizing depends on is invalid input, never "0 runners, save 100%".
  const base = { minutes: 50000, runner: 'linux-4', duration: 6, busyDays: 22, busyHours: 10, busyShare: 0.8, peakFactor: 1.5, maxWaitProb: 0.1, maxMeanWait: 1, machineMonthly: 75, runnersPerMachine: 3 }
  for (const k of ['duration', 'busyDays', 'busyHours']) {
    const r = scenario({ ...base, [k]: 0 })
    assert.ok(r.invalid && r.sizing === null, `${k} = 0`)
  }
  assert.ok(scenario({ ...base, jobsPerMonth: 0 }).invalid, 'typed 0 jobs with minutes')
  assert.ok(scenario({ ...base, maxWaitProb: 0 }).invalid, 'wait-probability target 0')
  assert.ok(scenario({ ...base, maxMeanWait: 0 }).invalid, 'mean-wait target 0')
  assert.equal(scenario({ ...base, minutes: 0 }).sizing.runners, 0, 'no CI at all is valid: 0 runners')
  // A typed job count overrides minutes ÷ duration.
  assert.equal(scenario({ ...PRESETS.agentHeavy, busyShare: 1, jobsPerMonth: 100, maxWaitProb: 0.1, maxMeanWait: 1, machineMonthly: 75, runnersPerMachine: 3 }).jobs, 100)
})

test('the log minutes slider spans 1k to 500k and round-trips', () => {
  assert.equal(sliderToMinutes(0), 1000)
  assert.equal(sliderToMinutes(1000), 500000)
  assert.equal(sliderToMinutes(-5), 1000)
  assert.equal(sliderToMinutes(2000), 500000)
  let last = 0
  for (let p = 0; p <= 1000; p += 10) {
    const m = sliderToMinutes(p)
    assert.ok(m >= last, `monotone at ${p}`)
    assert.equal(m, Number(m.toPrecision(2)), `two significant figures at ${p}: ${m}`)
    last = m
  }
  for (const m of [1000, 20000, 175000, 500000]) close(sliderToMinutes(minutesToSlider(m)), m, m * 0.05, `round trip ${m}`)
})

test('the simple view defaults size a fleet and save money', () => {
  const m = MACHINES[SIMPLE.machine]
  const s = scenario({ ...SIMPLE, runner: OS_RUNNERS[SIMPLE.os], busyShare: SIMPLE.busyShare / 100, maxWaitProb: SIMPLE.maxWaitProb / 100, machineMonthly: m.monthly, runnersPerMachine: m.runners, included: PLANS[SIMPLE.plan].included })
  assert.equal(s.hostedList, 2100)
  assert.equal(s.hosted, 2082)
  assert.ok(s.sizing.waitProb <= 0.1 && s.sizing.meanWait <= 1)
  assert.ok(s.savings > 0)
})

// The simple view's inputs, with overrides.
const simple = (over = {}) => {
  const m = MACHINES[SIMPLE.machine]
  return { ...SIMPLE, runner: OS_RUNNERS[SIMPLE.os], busyShare: SIMPLE.busyShare / 100, maxWaitProb: SIMPLE.maxWaitProb / 100, machineMonthly: m.monthly, runnersPerMachine: m.runners, included: PLANS[SIMPLE.plan].included, ...over }
}

test('the plan allowance comes off the hosted bill, never below $0', () => {
  assert.deepEqual(Object.fromEntries(Object.entries(PLANS).map(([k, p]) => [k, p.included])), { free: 12, pro: 18, team: 18, enterprise: 300 })
  const s = scenario(simple({ minutes: 26000 }))
  assert.equal(s.hostedList, 312)
  assert.equal(s.hosted, 294)
  assert.equal(scenario(simple({ minutes: 1000 })).hosted, 0) // $12 of usage, $18 included
  assert.equal(scenario(simple({ minutes: 26000, included: 0 })).hosted, 312)
})

test('the volume-only count is minutes busy around the clock, at least 1 machine', () => {
  close(scenario(simple({ minutes: 43800 })).volumeRunners, 1, 1e-12, '43,800 min = 1 runner all month')
  assert.equal(scenario(simple({ minutes: 26000 })).volumeMachines, 1)
  assert.equal(scenario(simple({ minutes: 3 * HOURS_PER_MONTH * 60 + 1 })).volumeMachines, 2) // just over 3 runners' worth
  assert.equal(scenario(simple({ minutes: 0 })).volumeMachines, 0)
  // Peak sizing never needs fewer machines than volume alone.
  for (const minutes of [1000, 26000, 175000, 500000]) {
    const r = scenario(simple({ minutes }))
    assert.ok(r.machines >= r.volumeMachines, `${minutes}: ${r.machines} >= ${r.volumeMachines}`)
  }
})

test('break-even is the first volume at which self-hosting pays', () => {
  const be = breakEvenMinutes(simple({ minutes: 1000 }))
  assert.equal(be, 7800)
  assert.ok(scenario(simple({ minutes: be })).savings >= 0, 'pays at the break-even')
  assert.ok(scenario(simple({ minutes: be - 100 })).savings < 0, 'not 100 minutes below it')
  // Already paying: the current minutes, rounded up to 100.
  assert.equal(breakEvenMinutes(simple({ minutes: 26000 })), 26000)
  // A larger allowance moves the break-even up.
  assert.ok(breakEvenMinutes(simple({ minutes: 1000, included: 300 })) > be)
  // macOS minutes are dear, so it pays sooner.
  assert.ok(breakEvenMinutes(simple({ minutes: 100, runner: 'macos' })) < be)
  // Machines that never pay within the limit, and invalid inputs.
  assert.equal(breakEvenMinutes(simple({ minutes: 1000, machineMonthly: 1e9 })), null)
  assert.equal(breakEvenMinutes(simple({ minutes: 1000, duration: 0 })), null)
})

// The first paying minute by brute force, one minute at a time.
const firstPaying = (inputs, cap) => {
  for (let m = inputs.minutes; m <= cap; m++) {
    const s = scenario({ ...inputs, minutes: m, jobsPerMonth: null })
    if (s.sizing && s.savings >= 0) return m
  }
  return null
}

test('break-even matches a minute-by-minute search, never skipping a paying window', () => {
  const cases = []
  for (const runner of ['linux-4', 'windows-4', 'macos'])
    for (const machineMonthly of [75, 160, 400])
      for (const runnersPerMachine of [1, 3])
        for (const included of [0, 18])
          cases.push(simple({ minutes: 500, runner, machineMonthly, runnersPerMachine, included }))
  // Concentrated schedules make the machine staircase steep: narrow paying windows.
  cases.push(simple({ minutes: 500, busyDays: 1, busyHours: 1, machineMonthly: 75, runnersPerMachine: 1 }))
  cases.push(simple({ minutes: 500, busyDays: 4, busyHours: 2, peakFactor: 3, machineMonthly: 160, runnersPerMachine: 2 }))
  for (const c of cases) {
    const want = firstPaying(c, 120000)
    const got = breakEvenMinutes(c)
    const label = `${c.runner} $${c.machineMonthly} ×${c.runnersPerMachine} inc ${c.included} days ${c.busyDays}×${c.busyHours}`
    if (want === null) { assert.ok(got === null || got > 120000, `${label}: none found, got ${got}`); continue }
    assert.ok(got !== null, `${label}: want ${want}`)
    const s = scenario({ ...c, minutes: got, jobsPerMonth: null })
    assert.ok(s.sizing && s.savings >= 0, `${label}: pays at ${got}`)
    assert.ok(got === want || (got % 100 === 0 && got - want < 100), `${label}: got ${got}, first paying ${want}`)
  }
})

test('break-even never rounds up into a loss', () => {
  // A paying window narrower than 100 minutes: the exact minute is returned, not a rounded loss.
  for (let machineMonthly = 70; machineMonthly <= 90; machineMonthly++) {
    const c = simple({ minutes: 500, busyDays: 1, busyHours: 1, machineMonthly, runnersPerMachine: 1 })
    const got = breakEvenMinutes(c)
    if (got === null) continue
    const s = scenario({ ...c, minutes: got, jobsPerMonth: null })
    assert.ok(s.savings >= 0, `$${machineMonthly}: ${got} must pay`)
  }
})

test('sizing stays fast on a concentrated schedule', () => {
  const t = performance.now()
  const s = scenario(simple({ minutes: 500000, busyDays: 1, busyHours: 1 }))
  const be = breakEvenMinutes(simple({ minutes: 1000, busyDays: 1, busyHours: 1 }))
  const ms = performance.now() - t
  assert.ok(s.sizing.runners > 9000, `runners ${s.sizing.runners}`)
  assert.ok(be === null || be > 1000)
  assert.ok(ms < 500, `took ${ms.toFixed(0)} ms`)
})

test('plans without larger runners use standard runners', () => {
  assert.equal(runnerFor('linux', 'team'), 'linux-4')
  assert.equal(runnerFor('linux', 'free'), 'linux-2')
  assert.equal(runnerFor('windows', 'pro'), 'windows-2')
  assert.equal(runnerFor('macos', 'free'), 'macos')
  for (const id of ['linux-4', 'linux-8', 'linux-16', 'windows-4', 'windows-8', 'macos-12', 'macos-m2pro']) {
    assert.equal(runnerAllowed(id, 'free'), false, `${id} on Free`)
    assert.equal(runnerAllowed(id, 'pro'), false, `${id} on Pro`)
    assert.equal(runnerAllowed(id, 'team'), true, `${id} on Team`)
  }
  for (const id of ['linux-2', 'windows-2', 'macos']) assert.equal(runnerAllowed(id, 'free'), true, id)
  // Free at 10,000 minutes on its standard Linux runner: $48 hosted, below one $75 Mac mini.
  const s = scenario(simple({ minutes: 10000, runner: runnerFor('linux', 'free'), included: PLANS.free.included }))
  assert.equal(s.hosted, 48)
  assert.ok(s.savings < 0)
})

test('runners per machine below 1 is invalid input, not a quote', () => {
  assert.equal(scenario(simple({ minutes: 175000, runnersPerMachine: 0 })).invalid, true)
})

test('break-even reaches cases that only pay near the limit', () => {
  // Codex's reproduction: Windows 2-core on a concentrated schedule pays only near 10 million minutes.
  const c = simple({ minutes: 1000, runner: 'windows-2', busyDays: 27, busyHours: 3, busyShare: 0.95, peakFactor: 2 })
  const be = breakEvenMinutes(c)
  if (be !== null) assert.ok(scenario({ ...c, minutes: be }).savings >= 0, `pays at ${be}`)
  else assert.ok(scenario({ ...c, minutes: 10_000_000 }).savings < 0, 'null only if it does not pay at the limit')
  // Codex's reproductions with narrow windows.
  for (const [over, lo, hi] of [[{ busyHours: 3 }, 32750, 32902], [{ busyDays: 15 }, 7750, 7797]]) {
    const x = simple({ minutes: 1000, ...over })
    const got = breakEvenMinutes(x)
    assert.ok(got >= lo && got <= hi, `${JSON.stringify(over)}: ${got} in ${lo}..${hi}`)
  }
})
