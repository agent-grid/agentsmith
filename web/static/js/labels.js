// The role label every new managed runner carries (SPEC.md §3.2): exactly
// one, ci unless the user names another such as overflow-ci, checked here as
// the server and the agent check it. Never a default label, never a
// release, signing, shipping, upload or deploy word. The server also refuses
// machine and repo names and reserved runners' labels, which only it knows,
// and each machine accepts only the roles its root-owned allowlist names.
// No imports, so it runs under Node.

export const DEFAULT_ROLE = 'ci';

export const ROLE_RULE = 'One role for these runners, ci unless you need another such as overflow-ci: a lower-case letter, then lower-case letters, digits or -, 2 to 32 characters. Not a machine or repository name, and no release-lane word (release, sign, deploy, publish, ship, prod, upload, promote, notarize). Each machine accepts only the roles it allows (sudo agentsmith agent provision allow OWNER/REPO --labels ci,…).';

const DEFAULT_LABELS = new Set(['self-hosted', 'linux', 'macos', 'windows', 'x64', 'arm64', 'arm']);
// Release-lane words, per '-'-separated part, as the server and agent check
// them: a part starting with a stem (signing, production, notarize…) or
// ending with a suffix (prerelease…) refuses the role; design-ci passes.
const STEMS = ['release', 'sign', 'deploy', 'publish', 'ship', 'prod', 'upload', 'promot', 'notar', 'codesign'];
const SUFFIXES = ['release', 'deploy', 'publish', 'upload'];
export function releaseWord(l) {
  for (const part of l.toLowerCase().split('-')) {
    const w = STEMS.find(x => part.startsWith(x)) || SUFFIXES.find(x => part.endsWith(x));
    if (w) return w;
  }
  return '';
}

// roleError is '' for an acceptable role (empty means the default, ci),
// else why not.
export function roleError(l) {
  if (!l) return '';
  if (!/^[a-z][a-z0-9-]{1,31}$/.test(l)) return 'A role label is 2 to 32 characters: a lower-case letter, then lower-case letters, digits or -.';
  if (/^as-/.test(l) || l === 'agentsmith') return 'Labels starting with as- and the label agentsmith are set by Agent Smith itself; pick a role name such as ci.';
  if (DEFAULT_LABELS.has(l)) return `${l} is one of GitHub's default labels, which every runner already has.`;
  const w = releaseWord(l);
  if (w) return `A role label may not use the word "${w}": release, signing, shipping, upload and deploy jobs never run on shared runners.`;
  return '';
}
