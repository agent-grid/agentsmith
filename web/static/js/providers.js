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

// The provider's display name; an unknown id (a user rule) reads as itself.
export function providerName(id) {
  return NAMES[id] || id || '';
}

// Display order index; unknown ids sort before "other".
export function providerOrder(id) {
  const i = PROVIDERS.findIndex(([v]) => v === id);
  return i >= 0 ? i : PROVIDERS.length - 1.5;
}

// A job's provider, falling back to ran_on for jobs from an older server.
export function jobProvider(job) {
  if (job.provider) return job.provider;
  return { fleet: 'fleet', hosted: 'github', other: 'other' }[job.ran_on] || '';
}
