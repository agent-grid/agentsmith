// Can a new machine reach the dashboard? The Add machine dialog says which
// address it must reach and, for a dashboard on a tailnet, how to join one.
// No imports, so the rules run under Node in web/reach_ui_test.go.

// Tailscale hands out IPv4 addresses from 100.64.0.0/10 (the CGNAT range),
// IPv6 addresses from fd7a:115c:a1e0::/48, and MagicDNS names under ts.net.
export const TS_SUFFIX = '.ts.net';
const TS_V4_FIRST = 100;
const TS_V4_SECOND_MIN = 64;
const TS_V4_SECOND_MAX = 127;
const TS_V6_PREFIX = 'fd7a:115c:a1e0:';

// dashboardAddress(publicURL) → "host:port" as a person would type it, or ''.
export function dashboardAddress(publicURL) {
  try {
    return new URL(publicURL).host;
  } catch {
    return '';
  }
}

// isTailnet(publicURL): the dashboard's host is a Tailscale address or name.
export function isTailnet(publicURL) {
  let host;
  try {
    host = new URL(publicURL).hostname.toLowerCase().replace(/\.$/, '');
  } catch {
    return false;
  }
  if (host.endsWith(TS_SUFFIX)) return true;
  if (host.startsWith('[')) return host.slice(1).startsWith(TS_V6_PREFIX);
  const m = /^(\d{1,3})\.(\d{1,3})\.(\d{1,3})\.(\d{1,3})$/.exec(host);
  if (!m || m.slice(1).some(x => Number(x) > 255)) return false;
  const second = Number(m[2]);
  return Number(m[1]) === TS_V4_FIRST && second >= TS_V4_SECOND_MIN && second <= TS_V4_SECOND_MAX;
}

// The two commands that put a Linux machine on a tailnet (macOS: the app).
export const TAILNET_STEPS = ['curl -fsSL https://tailscale.com/install.sh | sh', 'sudo tailscale up'];
