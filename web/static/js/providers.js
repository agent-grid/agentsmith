// Runner providers (SPEC.md §3.1.1): who supplied a job's runner. The ids
// and names match internal/provider; the server classifies, the UI names.
export const PROVIDERS = [
  ['fleet', 'Fleet'],
  ['own-no-agent', 'Your runners without an agent'],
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

// The operator's own self-hosted runners that no agent reports: theirs, not a
// third party's.
export const OWN_NO_AGENT = 'own-no-agent';
export const OWN_NO_AGENT_ONE = 'Your runner without an agent';
export const OWN_NO_AGENT_HELP = 'Jobs ran on self-hosted runners AgentSmith can\'t see a machine for. Install the agent to see them.';
// Where the names are a guess, and the provider rule that corrects each
// (SPEC.md §3.1.1). The rule names are PROVIDERS' own, so they map to them.
export const OWN_NO_AGENT_LIMITS = 'Any self-hosted runner that matches no known provider counts as yours. If a service runs it, name that service under Jobs → Manage providers. A GitHub larger runner with its own name, label and group also looks like yours, although GitHub bills it: add a rule named "GitHub larger runners".';
export const OTHER_HELP = 'Other: can\'t be identified. GitHub gave no runner name, or the job asked for a label that starts with ubuntu-, windows- or macos- without self-hosted, and a runner with its own name took it. If that runner is yours, add a rule named "Your runners without an agent" under Jobs → Manage providers.';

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

// The provider with the most minutes that is not the operator's own, by name;
// '' if none.
export function topProviderName(usage) {
  const [top] = byMinutes(usage).filter(u => u.provider !== OWN_NO_AGENT);
  return top ? top.name || providerName(top.provider) : '';
}

// What the runners outside the fleet are called together: the operator's own
// when it is only those, so nothing reads as a third party's.
export function outsideTitle(usage) {
  const own = (usage || []).some(u => u.provider === OWN_NO_AGENT);
  const others = (usage || []).some(u => u.provider !== OWN_NO_AGENT);
  if (own && !others) return providerName(OWN_NO_AGENT);
  return own || !others ? 'Runners without an agent' : 'Other runners';
}

// "Runners without an agent (yours, Blacksmith, …)": the two biggest
// providers by minutes, then an ellipsis when there are more.
export function outsideLabel(usage) {
  const title = outsideTitle(usage);
  if (title === providerName(OWN_NO_AGENT)) return title;
  const names = byMinutes(usage).map(u => (u.provider === OWN_NO_AGENT ? 'yours' : u.name || providerName(u.provider)));
  if (!names.length) return title;
  return `${title} (${names.slice(0, 2).join(', ')}${names.length > 2 ? ', …' : ''})`;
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
  return { fleet: 'fleet', 'own-no-agent': OWN_NO_AGENT, hosted: 'github', other: 'other' }[job.ran_on] || '';
}
