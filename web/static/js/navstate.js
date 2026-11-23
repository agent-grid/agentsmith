// Which page load is current (SPEC §7.1). The router starts a new navigation
// for every route change; a load that finishes after the user has moved on
// (even back to the same URL) is no longer current and must write nothing:
// no URL, history entry or remembered filter. No imports, so any module and
// the node tests can use it.

let current = 0;
let route = null;

// The route of a hash: '#/jobs?repos=acme/web' → '#/jobs'.
const routeOf = hash => String(hash || '').split('?')[0];

// nextNavigation() → the id of the navigation that starts now, on the
// route the URL shows now.
export function nextNavigation() {
  current += 1;
  route = typeof location !== 'undefined' ? routeOf(location.hash) : null;
  return current;
}

// isCurrent(id): the load started under navigation id is still the current
// one. A navigation the router hasn't run yet counts too: the hash was
// assigned (the sign-in redirect, a click) but hashchange hasn't fired, so
// the id is unchanged while the route already differs. Query rewrites on the
// same route (the page's own) keep it current. A load with no id (a caller
// outside the router) counts as current.
export function isCurrent(id) {
  if (id === undefined || id === null) return true;
  return id === current && (route === null || typeof location === 'undefined' || routeOf(location.hash) === route);
}
