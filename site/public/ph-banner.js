// The Product Hunt launch banner on the landing page. Without JavaScript the
// banner keeps its static text, "AgentSmith on Product Hunt →". With it, the
// text counts down to the launch, then through the 24-hour launch day, then
// thanks visitors for three days, and after that the banner is hidden.
//
// Every instant below is UTC, and Date.now() is UTC too, so a visitor sees the
// same countdown in every timezone. The text changes once a minute, in place:
// no animation (nothing for prefers-reduced-motion to turn off) and no
// aria-live region, so a screen reader is never interrupted by the clock.
//
// Remove this file, its <script> in src/routeData.ts, the `banner` in
// src/content/docs/index.mdx and the .sl-banner rules once the launch is over.
export const LAUNCH = Date.UTC(2026, 11, 15, 8, 1) // 2026-12-15T08:01:00Z
export const LAUNCH_END = LAUNCH + 24 * 3600e3
export const THANKS_END = LAUNCH_END + 3 * 24 * 3600e3

// "5h 12m", "12m". Rounded up to the minute, so it never reads "0m" early.
export const left = (ms) => {
  const mins = Math.max(1, Math.ceil(ms / 60e3))
  const h = Math.floor(mins / 60)
  return h ? `${h}h ${mins % 60}m` : `${mins}m`
}

// The banner text at `now` (ms since the epoch), or null when it is over.
export const bannerText = (now) => {
  if (now < LAUNCH) return `AgentSmith launches on Product Hunt in ${left(LAUNCH - now)}: get notified →`
  if (now < LAUNCH_END) return `AgentSmith is live on Product Hunt: ${left(LAUNCH_END - now)} left to show some love →`
  if (now < THANKS_END) return 'Thanks for the support on Product Hunt →'
  return null
}

if (typeof document !== 'undefined') {
  const link = document.getElementById('ph-banner')
  // Show the text for this moment, or hide the banner when it is over.
  // Returns false once there is nothing left to update.
  const render = () => {
    const text = bannerText(Date.now())
    if (text === null) {
      const banner = link.closest('.sl-banner')
      if (banner) banner.hidden = true
      return false
    }
    if (link.textContent !== text) link.textContent = text
    return true
  }
  const tick = () => {
    // Wake just after the next whole minute of the wall clock.
    if (render()) setTimeout(tick, 60e3 - (Date.now() % 60e3) + 50)
  }
  if (link) {
    tick()
    // A background tab's timers are throttled; catch up when it is shown again.
    document.addEventListener('visibilitychange', () => {
      if (!document.hidden) render()
    })
  }
}
