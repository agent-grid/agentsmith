import { test } from 'node:test'
import assert from 'node:assert/strict'
import { LAUNCH, LAUNCH_END, THANKS_END, bannerText, left } from '../public/ph-banner.js'

const min = 60e3
const hour = 60 * min

test('the launch is 2026-12-15 08:01 UTC and the launch day lasts 24 hours', () => {
  assert.equal(new Date(LAUNCH).toISOString(), '2026-12-15T08:01:00.000Z')
  assert.equal(new Date(LAUNCH_END).toISOString(), '2026-12-16T08:01:00.000Z')
  assert.equal(new Date(THANKS_END).toISOString(), '2026-12-19T08:01:00.000Z')
})

test('time left is rounded up to the minute', () => {
  assert.equal(left(5 * hour + 12 * min), '5h 12m')
  assert.equal(left(5 * hour + 11 * min + 1), '5h 12m')
  assert.equal(left(2 * hour), '2h 0m')
  assert.equal(left(12 * min), '12m')
  assert.equal(left(1), '1m')
  assert.equal(left(24 * hour), '24h 0m')
})

test('the banner follows the launch: countdown, launch day, thanks, gone', () => {
  assert.equal(bannerText(LAUNCH - (5 * hour + 12 * min)), 'AgentSmith launches on Product Hunt in 5h 12m: get notified →')
  assert.equal(bannerText(LAUNCH - 1), 'AgentSmith launches on Product Hunt in 1m: get notified →')
  assert.equal(bannerText(LAUNCH), 'AgentSmith is live on Product Hunt: 24h 0m left to show some love →')
  assert.equal(bannerText(LAUNCH_END - (17 * hour + 40 * min)), 'AgentSmith is live on Product Hunt: 17h 40m left to show some love →')
  assert.equal(bannerText(LAUNCH_END), 'Thanks for the support on Product Hunt →')
  assert.equal(bannerText(THANKS_END - 1), 'Thanks for the support on Product Hunt →')
  assert.equal(bannerText(THANKS_END), null)
})

test('the banner never asks for votes', () => {
  for (const t of [LAUNCH - hour, LAUNCH + hour, LAUNCH_END + hour]) assert.doesNotMatch(bannerText(t), /vote/i)
})
