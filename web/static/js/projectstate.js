// The project filter's state (SPEC §7.1), with no DOM: which repos are
// selected, given the URL, the filter remembered in this browser and the
// watched repos.
//
// - The URL's repos= wins; a link with it becomes the remembered filter.
// - Without repos=, the history entry's own filter (history.state, set when
//   the entry was shown) applies: Back to an unfiltered page means All
//   projects. It becomes the remembered filter.
// - Without either (a fresh visit), the remembered filter applies and is
//   written into the URL.
// - The old one-repo ?repo= (Jobs links) reads as repos= with that repo.
// - Names are lower case, sorted, at most MAX; anything that isn't
//   owner/repo, and any repo that isn't watched, is dropped.

export const KEY = 'agentsmith.projects';
export const MAX = 20;
// More watched repos than this and the picker gets a search box.
export const SEARCH_AT = 8;

const RE = /^[a-z0-9_.-]+\/[a-z0-9_.-]+$/;

function valid(p) {
  return RE.test(p) && p.split('/').every(s => s.replace(/\./g, '') !== '');
}

// "Acme/Web, acme/api,bad" → ['acme/api', 'acme/web'].
export function parse(raw) {
  const out = [];
  for (let p of String(raw || '').split(',')) {
    p = p.trim().toLowerCase();
    if (valid(p) && !out.includes(p)) out.push(p);
  }
  return out.sort().slice(0, MAX);
}

// resolve → { repos, url, remember, dropped }
//   entry     the filter recorded in this history entry ('' for All
//             projects), or null for a fresh entry
//   url       the repos= value the URL should carry ('' for none)
//   remember  the value to store ('' clears it), or null to leave it
//   dropped   well-formed names left out because they aren't watched (for a
//             short notice: a repo unwatched since it was picked)
// watched null (unknown, e.g. settings failed to load) keeps every name.
export function resolve({ urlRepos, urlRepo, entry = null, stored, watched }) {
  const fromURL = urlRepos !== null && urlRepos !== undefined;
  const fromLegacy = !fromURL && !!urlRepo;
  const fromEntry = !fromURL && !fromLegacy && typeof entry === 'string';
  let repos = parse(fromURL ? urlRepos : fromLegacy ? urlRepo : fromEntry ? entry : stored);
  let dropped = [];
  if (watched) {
    const w = new Set(watched.map(r => String(r).toLowerCase()));
    dropped = repos.filter(r => !w.has(r));
    repos = repos.filter(r => w.has(r));
  }
  const value = repos.join(',');
  let remember = null;
  if (fromURL || fromLegacy) remember = value;
  else if ((stored || '') !== value) remember = value;
  return { repos, url: value, remember, dropped };
}

// The picker's button and chip words: "All projects", "acme/web",
// "3 projects".
export function label(repos) {
  if (!repos || !repos.length) return 'All projects';
  return repos.length === 1 ? repos[0] : `${repos.length} projects`;
}

// Watched repos matching the picker's search box (substring, any case).
export function search(watched, term) {
  const t = String(term || '').trim().toLowerCase();
  return t ? watched.filter(r => r.toLowerCase().includes(t)) : watched.slice();
}
