// The one optional extra role label a new managed runner may carry (SPEC.md
// §3.2), checked here as the server and the agent check it: one label such
// as overflow-ci, never a default label or a release/sign/deploy/publish
// word. The server also refuses machine and repo names and reserved
// runners' labels, which only it knows. No imports, so it runs under Node.

export const EXTRA_LABEL_RULE = 'Optional. One role, such as overflow-ci: a lower-case letter, then lower-case letters, digits or -, 2 to 32 characters. Not a machine or repository name, not release, sign, deploy or publish.';

const DEFAULT_LABELS = new Set(['self-hosted', 'linux', 'macos', 'windows', 'x64', 'arm64', 'arm']);

// extraLabelError is '' for an acceptable label (or none), else why not.
export function extraLabelError(l) {
  if (!l) return '';
  if (!/^[a-z][a-z0-9-]{1,31}$/.test(l)) return 'An extra label is 2 to 32 characters: a lower-case letter, then lower-case letters, digits or -.';
  if (/^as-/.test(l) || l === 'agentsmith') return 'That is a rule label, not an extra label.';
  if (DEFAULT_LABELS.has(l)) return `${l} is one of GitHub's default labels, which every runner already has.`;
  const w = ['release', 'sign', 'deploy', 'publish'].find(x => l.includes(x));
  if (w) return `An extra label may not contain "${w}": release, signing, deploy and publish jobs never run on shared runners.`;
  return '';
}
