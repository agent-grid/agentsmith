// Load averages (SPEC.md §3.3): load1/load5/load15 are null where the OS has
// none (Windows). Null is said in words, never drawn or written as 0.
import { isNum, fmtNum } from './dom.js';

export function hasLoad(l) {
  return !!l && (isNum(l.load1) || isNum(l.load5) || isNum(l.load15));
}

// "No load on Windows", or "No load average" for another OS without one.
export function noLoadText(host) {
  return host && host.os === 'windows' ? 'No load on Windows' : 'No load average';
}

// "load 1.2 1.0 0.9" (1, 5 and 15 minutes), or the no-load words.
export function loadLine(l, host) {
  if (!hasLoad(l)) return noLoadText(host);
  return `load ${fmtNum(l.load1, 1)} ${fmtNum(l.load5, 1)} ${fmtNum(l.load15, 1)}`;
}

export const LOAD_INFO = 'Load: the 1-, 5- and 15-minute load averages.';
export const NO_LOAD_INFO = 'Windows has no load average, so none is shown. CPU % shows how busy the machine is.';
