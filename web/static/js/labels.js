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
// them: short words that start ordinary ones (sign, prod, ship) only as whole
// tokens; unambiguous stems at the start (and some at the end) of a part.
// So ios-release, prod-ci and signing are refused; signal-ci, product-ci and
// design-ci pass.
const TOKENS = ['sign', 'signs', 'signed', 'signer', 'signers', 'signing', 'prod', 'prods', 'production', 'prd',
  'ship', 'ships', 'shipped', 'shipping', 'shipit', 'promote', 'promotes', 'promoted', 'promotion', 'codesign'];
const STEMS = ['release', 'deploy', 'publish', 'upload', 'notar', 'codesign', 'signing', 'promot'];
const SUFFIXES = ['release', 'deploy', 'publish', 'upload', 'codesign'];
// A fixed word followed by a platform word in one part (prodmac, shipios,
// signmac) counts too; trailing digits never hide one (prod1, ship2).
const PLATFORMS = ['mac', 'macos', 'osx', 'ios', 'ipados', 'tvos', 'watchos', 'linux', 'win', 'windows', 'android', 'arm', 'arm64', 'x64', 'x86', 'amd64'];
export function releaseWord(l) {
  for (const part of l.toLowerCase().split('-')) {
    const bare = part.replace(/[0-9]+$/, '');
    const w = TOKENS.find(x => bare === x || (bare.startsWith(x) && PLATFORMS.includes(bare.slice(x.length))))
      || STEMS.find(x => part.startsWith(x)) || SUFFIXES.find(x => part.endsWith(x));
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

// Provision commands (sudo agentsmith agent provision allow|deny), built and
// checked here for the UI as internal/provcmd does on the server: only a
// lower-case owner/repo (GitHub's name rules) and role labels ever reach a
// command a person copies. Anything else gets no command, only
// INVALID_ENTRY. Repos, roles and allowlist entries can come from an agent's
// heartbeat or a link.
export const INVALID_ENTRY = 'machine reported an invalid entry';
const OWNER_RE = /^[a-z0-9][a-z0-9-]{0,38}$/;
const NAME_RE = /^[a-z0-9._-]{1,100}$/;

export function validEntry(e) {
  const s = String(e || '');
  const i = s.indexOf('/');
  if (i < 0) return OWNER_RE.test(s);
  const owner = s.slice(0, i), name = s.slice(i + 1);
  return OWNER_RE.test(owner) && NAME_RE.test(name) && name !== '.' && name !== '..';
}
export const validRepo = r => String(r || '').includes('/') && validEntry(r);

// provisionAllow is the allow command, '' when any part is invalid.
export function provisionAllow(repo, roles = []) {
  if (!validRepo(repo) || roles.length > 8 || roles.some(r => roleError(r) || !r)) return '';
  const list = [...new Set(roles)];
  return `sudo agentsmith agent provision allow ${repo}${list.length ? ` --labels ${list.join(',')}` : ''}`;
}

export function provisionDeny(entry) {
  return validEntry(entry) ? `sudo agentsmith agent provision deny ${entry}` : '';
}

// safeProvisionCommand re-checks a provision command the server sent: it
// must be exactly one built from valid parts, else ''.
export function safeProvisionCommand(cmd) {
  const s = String(cmd || '');
  let m = s.match(/^sudo agentsmith agent provision allow (\S+)(?: --labels (\S+))?$/);
  if (m) return provisionAllow(m[1], m[2] ? m[2].split(',') : []) === s ? s : '';
  m = s.match(/^sudo agentsmith agent provision deny (\S+)$/);
  if (m) return provisionDeny(m[1]) === s ? s : '';
  return '';
}

// safeRunsOn: a runs-on value people paste into a workflow: "[" label words
// "]" only, else ''.
export function safeRunsOn(line) {
  return /^\[[A-Za-z0-9._-]+(?:, [A-Za-z0-9._-]+)*\]$/.test(String(line || '')) ? line : '';
}

// releaseLane is the release-lane word in a workflow, job or label name ("Release
// / build-linux", "deploy_prod"), split on anything not a letter or digit.
// Look-alikes are folded first (NFKC, then Cyrillic and Greek letters that
// look Latin); a word still mixing ASCII and other letters is "mixed-script".
const CONFUSABLES = { а: 'a', в: 'b', е: 'e', ё: 'e', к: 'k', м: 'm', н: 'h', о: 'o', р: 'p', с: 'c', т: 't', у: 'y', х: 'x', і: 'i', ї: 'i', ј: 'j',
  ѕ: 's', ԁ: 'd', ԛ: 'q', ԝ: 'w', һ: 'h', ɡ: 'g', ı: 'i', α: 'a', β: 'b', ε: 'e', η: 'n', ι: 'i', κ: 'k', ν: 'v', ο: 'o', ρ: 'p', τ: 't', υ: 'u', χ: 'x', ω: 'w' };
export function releaseLane(name) {
  const folded = [...String(name).normalize('NFKC').toLowerCase()].map(c => CONFUSABLES[c] || c).join('');
  for (const part of folded.split(/[^\p{L}\p{N}]+/u)) {
    if (!part) continue;
    if (/[a-z]/.test(part) && /[^\x00-\x7f]/.test(part) && /\p{L}/u.test(part.replace(/[a-z0-9]/g, ''))) return 'mixed-script';
    const w = releaseWord(part);
    if (w) return w;
  }
  return '';
}
