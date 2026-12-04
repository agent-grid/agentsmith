// Which page load is current (SPEC §7.1). The router starts a new navigation
// for every route change; a load that finishes after the user has moved on
// (even back to the same URL) is no longer current and must write nothing:
// no URL, history entry or remembered filter. No imports, so any module and
// the node tests can use it.

let current = 0;
let hash = null;

export function nextNavigation() {
  current += 1;
  hash = typeof location !== 'undefined' ? location.hash : null;
  return current;
}

export function isCurrent(id) {
  if (id === undefined || id === null) return true;
  return id === current && (hash === null || location.hash === hash);
}

// A page may canonicalize its own query without starting a new navigation.
export function replaceCurrent(id, state, url) {
  if (!isCurrent(id)) return;
  history.replaceState(state, '', url);
  if (id != null && hash !== null) hash = location.hash;
}
