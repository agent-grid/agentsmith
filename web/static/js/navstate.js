// Which page load is current (SPEC §7.1). The router starts a new navigation
// for every route change; a load that finishes after the user has moved on
// (even back to the same URL) is no longer current and must write nothing:
// no URL, history entry or remembered filter. No imports, so any module and
// the node tests can use it.

let current = 0;

// nextNavigation() → the id of the navigation that starts now.
export function nextNavigation() {
  current += 1;
  return current;
}

// isCurrent(id): the load started under navigation id is still the current
// one. A load with no id (a caller outside the router) counts as current.
export function isCurrent(id) {
  return id === undefined || id === null || id === current;
}
