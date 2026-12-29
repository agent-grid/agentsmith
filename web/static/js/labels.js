// The role label every new managed runner carries (SPEC.md §3.2): exactly
// one, ci unless the user names another such as size-s, checked here as
// the server and the agent check it. Never a default label, never a
// release, signing, shipping, upload or deploy word. The server also refuses
// machine and repo names and reserved runners' labels, which only it knows,
// and each machine accepts only the roles its root-owned allowlist names.
// No imports, so it runs under Node.

export const DEFAULT_ROLE = 'ci';
export const SIZE_HINT = '<size>';
export const suggestedSize = role => role === 'size-s' || role === 'size-m';

export const ROLE_RULE = 'Choose a size label such as size-s or size-m. Leaving this blank uses the current default, ci. A role starts with a lower-case letter, then lower-case letters, digits or -, 2 to 32 characters. Not a machine or repository name, and no release-lane word (release, sign, deploy, publish, ship, prod, upload, promote, notarize). Each machine accepts only the roles it allows (sudo agentsmith agent provision allow OWNER/REPO --labels size-s,size-m).';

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
  if (/^as-/.test(l) || l === 'agentsmith') return 'Labels starting with as- and the label agentsmith are set by AgentSmith itself; pick a role label such as size-s.';
  if (l === 'stop-hold') return '"stop-hold" is what a runner gets while its machine is held before a stop; pick a role label such as size-s.';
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

export function provisionSizeTemplate(repo) {
  const command = provisionAllow(repo);
  return command ? `${command} --labels ${SIZE_HINT}` : '';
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
// releaseLane, as the server's ReleaseLane: words of letters, digits,
// format characters and combining marks; a word holding a format character
// (zero-width, soft hyphen) or a combining mark is "hidden-char"; then
// NFKC, accented Latin to its base letter and Cyrillic and Greek
// look-alikes to ASCII; a word with no ASCII letter or digit is
// "non-ascii", one mixing ASCII letters with others "mixed-script".
const CONFUSABLES = { а: 'a', в: 'b', е: 'e', ё: 'e', к: 'k', м: 'm', н: 'h', о: 'o', р: 'p', с: 'c', т: 't', у: 'y', х: 'x', і: 'i', ї: 'i', ј: 'j',
  ѕ: 's', ԁ: 'd', ԛ: 'q', ԝ: 'w', һ: 'h', ɡ: 'g', ı: 'i', α: 'a', β: 'b', ε: 'e', η: 'n', ι: 'i', κ: 'k', ν: 'v', ο: 'o', ρ: 'p', τ: 't', υ: 'u', χ: 'x', ω: 'w',
  ß: 'ss', æ: 'ae', œ: 'oe', ø: 'o', đ: 'd', ħ: 'h', ł: 'l', ŧ: 't' };
const foldWord = w => [...w.normalize('NFKC').toLowerCase().normalize('NFD').replace(/\p{M}/gu, '').normalize('NFC')].map(c => CONFUSABLES[c] || c).join('');
export function releaseLane(name) {
  for (const part of String(name).toLowerCase().split(/[^\p{L}\p{N}\p{Cf}\p{M}]+/u)) {
    if (!part) continue;
    if (/[\p{Cf}\p{M}]/u.test(part)) return 'hidden-char';
    const f = foldWord(part);
    const other = /[^\x00-\x7f]/.test(f) && /[\p{L}\p{N}]/u.test(f.replace(/[\x00-\x7f]/g, ''));
    if (other && !/[\x00-\x7f]/.test(f)) return 'non-ascii';
    if (other && /[a-z]/.test(f)) return 'mixed-script';
    const w = releaseWord(f);
    if (w) return w;
  }
  return '';
}
