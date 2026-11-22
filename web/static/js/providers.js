// Runner providers (SPEC.md §3.1.1): who supplied a job's runner. The ids
// and names match internal/provider; the server classifies, the UI names.
export const PROVIDERS = [
  ['fleet', 'Fleet'],
  ['github', 'GitHub-hosted'],
  ['github-larger', 'GitHub larger runners'],
  ['blacksmith', 'Blacksmith'],
  ['depot', 'Depot'],
  ['namespace', 'Namespace'],
  ['warpbuild', 'WarpBuild'],
  ['buildjet', 'BuildJet'],
  ['ubicloud', 'Ubicloud'],
  ['other', 'Other'],
];

const NAMES = Object.fromEntries(PROVIDERS);

// The provider's display name; a user rule's "custom:<name>" reads as the
// name, and an unknown id as itself.
export function providerName(id) {
  if (NAMES[id]) return NAMES[id];
  return (id || '').replace(/^custom:/, '');
}

// Display order index; unknown ids sort before "other".
export function providerOrder(id) {
  const i = PROVIDERS.findIndex(([v]) => v === id);
  return i >= 0 ? i : PROVIDERS.length - 1.5;
}

// Overview.providers sorted by minutes, most first (ties keep their order).
function byMinutes(usage) {
  return (usage || []).filter(u => u.minutes > 0).map((u, i) => [u, i])
    .sort((a, b) => b[0].minutes - a[0].minutes || a[1] - b[1]).map(([u]) => u);
}

// The provider with the most minutes outside the fleet, by name; '' if none.
export function topProviderName(usage) {
  const [top] = byMinutes(usage);
  return top ? top.name || providerName(top.provider) : '';
}

// "Outside fleet (Blacksmith, Depot, …)": the two biggest providers by
// minutes, then an ellipsis when there are more.
export function outsideLabel(usage) {
  const names = byMinutes(usage).map(u => u.name || providerName(u.provider));
  if (!names.length) return 'Outside fleet';
  return `Outside fleet (${names.slice(0, 2).join(', ')}${names.length > 2 ? ', …' : ''})`;
}

// A user rule's provider id: a built-in one when the name is theirs
// (case-insensitive, never the fleet), else "custom:<name>" (SPEC §3.1.1).
export function ruleProviderID(name) {
  const n = String(name || '').trim();
  const hit = PROVIDERS.find(([id, label]) => id !== 'fleet' && label.toLowerCase() === n.toLowerCase());
  return hit ? hit[0] : `custom:${n}`;
}

// Filter choices: the built-ins, then each custom provider the user rules
// name (once, in rule order), then Other.
export function providerOptions(rules) {
  const custom = [];
  for (const r of rules || []) {
    const id = ruleProviderID(r.name);
    if (id.startsWith('custom:') && !custom.some(([v]) => v === id)) custom.push([id, providerName(id)]);
  }
  return [...PROVIDERS.slice(0, -1), ...custom, PROVIDERS[PROVIDERS.length - 1]];
}

// A job's provider, falling back to ran_on for jobs from an older server.
export function jobProvider(job) {
  if (job.provider) return job.provider;
  return { fleet: 'fleet', hosted: 'github', other: 'other' }[job.ran_on] || '';
}
