// Pure text transform from a docs/*.md file to a Starlight page. Tested by
// transform.test.mjs; used by sync-docs.mjs.
import { posix } from 'node:path'

export const REPO_URL = 'https://github.com/agent-grid/agentsmith'

// The docs the site publishes, in sidebar order. slug = file name without .md,
// description overrides the doc's first paragraph where that reads badly as a
// search snippet.
// so a page's URL is <base>/docs/<slug> and never changes with its title.
export const PAGES = [
  { slug: 'self-hosted-runners-in-5-minutes' },
  { slug: 'setup', description: 'Full setup and reference for Agent Smith: install the dashboard, connect GitHub, add machines, the security model and every CLI command.' },
  { slug: 'fleet-setup' },
  { slug: 'how-it-works', description: 'How Agent Smith works, in diagrams: the dashboard, the agent on each machine, heartbeats, storage and the security model.' },
  { slug: 'agents' },
  { slug: 'connect-an-agent' },
  { slug: 'benchmarks', description: 'What we have measured so far comparing CI run times on self-hosted runners with GitHub-hosted runners, with the method and caveats.' },
]
const SLUGS = new Set(PAGES.map((p) => p.slug))

const DESCRIPTION_MAX = 160

// Markdown inline syntax to plain text, for descriptions and alt text.
export function plain(md) {
  return md
    .replace(/!\[([^\]]*)\]\([^)]*\)/g, '$1')
    .replace(/\[([^\]]*)\]\([^)]*\)/g, '$1')
    .replace(/`([^`]*)`/g, '$1')
    .replace(/(\*\*|__|\*|_)(\S[^*_]*?)\1/g, '$2')
    .replace(/<[^>]+>/g, '')
    .replace(/&nbsp;/g, ' ')
    .replace(/\s+/g, ' ')
    .trim()
}

export function describe(paragraph) {
  const text = plain(paragraph)
  if (text.length <= DESCRIPTION_MAX) return text
  const cut = text.slice(0, DESCRIPTION_MAX - 1)
  const sentence = cut.lastIndexOf('. ')
  if (sentence > 80) return cut.slice(0, sentence + 1)
  return cut.slice(0, cut.lastIndexOf(' ')) + '…'
}

const yamlString = (s) => JSON.stringify(s)

// A link target inside docs/ (from a doc) to its URL on the site or on GitHub.
export function rewriteLink(target, slug) {
  if (/^([a-z][a-z0-9+.-]*:|#|\/\/)/i.test(target)) return target
  const [path, hash = ''] = target.split('#')
  const anchor = hash ? `#${hash}` : ''
  const resolved = posix.normalize(posix.join('docs', path))
  const doc = resolved.match(/^docs\/([^/]+)\.md$/)
  // Pages are <base>/docs/<slug> (no trailing slash), so a sibling is just its slug.
  if (doc && SLUGS.has(doc[1])) return doc[1] === slug ? anchor || doc[1] : `${doc[1]}${anchor}`
  if (resolved.startsWith('..')) return target
  const kind = resolved.endsWith('/') ? 'tree' : 'blob'
  return `${REPO_URL}/${kind}/main/${resolved}${anchor}`
}

// Every link form the docs may use: inline [t](x) with or without a title,
// reference definitions [r]: x, and HTML href="x".
// Inline code spans are left as they are. A relative Markdown image is refused:
// a GitHub page URL is no image, so use a <picture> or an absolute URL.
export function rewriteLinks(line, slug) {
  const definition = line.match(/^(\s{0,3}\[(?!\^)[^\]]+\]:\s*)(<[^>]*>|\S+)(.*)$/)
  if (definition) {
    const [, lead, raw, rest] = definition
    const target = raw.startsWith('<') ? raw.slice(1, -1) : raw
    const out = rewriteLink(target, slug)
    return `${lead}${raw.startsWith('<') ? `<${out}>` : out}${rest}`
  }
  // Images are checked on the whole line, so inline code in the alt text can't hide one.
  for (const [, raw] of line.matchAll(/!\[(?:`[^`]*`|[^\]])*\]\(\s*(<[^>]*>|[^)\s]+)/g)) {
    const t = raw.startsWith('<') ? raw.slice(1, -1) : raw
    if (!/^([a-z][a-z0-9+.-]*:|\/\/)/i.test(t)) throw new Error(`${slug}.md: relative Markdown image ${t} can't be published; use a <picture> or an absolute URL`)
  }
  return line.split(/(`+[^`]*`+)/).map((part) => part.startsWith('`') ? part : part
    .replace(/\]\((<[^>]*>|[^)\s]+)((?:\s+(?:"[^"]*"|'[^']*'|\([^)]*\)))?)\)/g, (_, raw, title) => {
      const target = raw.startsWith('<') ? raw.slice(1, -1) : raw
      return `](${rewriteLink(target, slug)}${title})`
    })
    .replace(/\bhref="([^"]+)"/g, (_, t) => `href="${rewriteLink(t, slug)}"`)).join('')
}

// A GitHub alert ("> [!WARNING]" and the quoted lines after it) becomes a
// Starlight aside, so one source reads as a callout on GitHub and on the site.
// Top level only: an alert inside a list is left as a plain quote.
const ASIDES = {
  NOTE: 'note',
  TIP: 'tip',
  IMPORTANT: 'note[Important]',
  WARNING: 'caution[Warning]',
  CAUTION: 'danger[Caution]',
}
const ALERT = /^> ?\[!(NOTE|TIP|IMPORTANT|WARNING|CAUTION)\]\s*$/
const openingFence = /^\s*(`{3,}|~{3,})/
const closesFence = (line, fence) => line.trim().startsWith(fence) && /^\s*(`{3,}|~{3,})\s*$/.test(line)

// A standalone <img> tag must fit on one line and use a single- or double-quoted
// src. Publish docs/images under the base and tell image(path) to copy the file.
// <picture> blocks are handled separately.
export function rewriteImages(line, { slug, base, image }) {
  const token = /`+[^`]*`+|<img(?=[ \t\f])(?:[^"'<>\r\n]|"[^"\r\n]*"|'[^'\r\n]*')*>/gi
  const source = /^(<img(?:[^"'<>]|"[^"]*"|'[^']*')*?\ssrc\s*=\s*)(["'])(.*?)\2/i
  return line.replace(token, (part) => part.replace(source, (all, lead, quote, src) => {
    if (!src || /^([a-z][a-z0-9+.-]*:|\/\/)/i.test(src)) return all
    const resolved = posix.normalize(posix.join('docs', src))
    if (!resolved.startsWith('docs/images/')) throw new Error(`${slug}.md: <img src="${src}"> must point into docs/images or be an absolute URL`)
    image(resolved.slice('docs/'.length))
    return `${lead}${quote}${base}/${resolved.slice('docs/'.length)}${quote}`
  }))
}

function escapeAttr(s) {
  return s.replace(/&/g, '&amp;').replace(/"/g, '&quot;').replace(/</g, '&lt;')
}

// pageFromDoc(text, {slug, base, diagram(index, source) -> name}) returns the
// page: front matter (title from the doc's one h1, description from its first
// paragraph), the body without that h1 (Starlight renders the title as the
// page's only h1), links rewritten, and each Mermaid block replaced by a light
// and a dark image that switch with the theme.
// A <picture> whose dark <source> and light <img> point into docs/images
// becomes the same light/dark image pair as a diagram, so it follows the
// site's theme toggle (GitHub shows the <picture> itself). image(path) is told
// each docs/images path so the build can copy it.
export function themedPicture(block, { base, image }) {
  const attr = (tag, name) => (block.match(new RegExp(`<${tag}\\b[^>]*\\b${name}="([^"]*)"`, 'i')) || [])[1]
  const dark = attr('source', 'srcset')
  const light = attr('img', 'src')
  const alt = attr('img', 'alt') ?? ''
  if (!/prefers-color-scheme:\s*dark/.test(block) || !dark || !light) throw new Error('a <picture> needs a dark <source srcset> and an <img src>')
  const src = (path) => {
    const resolved = posix.normalize(posix.join('docs', path))
    if (!resolved.startsWith('docs/images/')) throw new Error(`a <picture> image must be under docs/images: ${path}`)
    image(resolved.slice('docs/'.length))
    return `${base}/${resolved.slice('docs/'.length)}`
  }
  return `<p class="diagram"><img class="diagram-light" src="${src(light)}" alt="${escapeAttr(alt)}" loading="lazy" decoding="async" />` +
    `<img class="diagram-dark" src="${src(dark)}" alt="${escapeAttr(alt)}" loading="lazy" decoding="async" /></p>`
}

export function pageFromDoc(text, { slug, base, diagram, image = () => {}, description: given = '' }) {
  const lines = text.replace(/\r\n/g, '\n').split('\n')
  let title = ''
  let description = given
  let heading = ''
  let caption = ''
  let mermaid = null
  let fence = null
  let index = 0
  let picture = null
  let aside = false
  const body = []
  let para = []
  const rewriteLine = (line) => rewriteImages(rewriteLinks(line, slug), { slug, base, image })

  const flushPara = () => {
    // A lead-in that ends in a colon introduces a list or table; it is no summary.
    if (!description && para.length && title && !/:\s*$/.test(para.join(' '))) description = describe(para.join(' '))
    para = []
  }

  for (const line of lines) {
    if (mermaid) {
      if (/^```\s*$/.test(line)) {
        const name = diagram(index, mermaid.join('\n'))
        const alt = escapeAttr(`Diagram ${index + 1}: ${caption || heading || title}`)
        const src = (theme) => `${base}/diagrams/${name}.${theme}.svg`
        body.push(
          `<p class="diagram"><img class="diagram-light" src="${src('light')}" alt="${alt}" loading="lazy" decoding="async" />` +
            `<img class="diagram-dark" src="${src('dark')}" alt="${alt}" loading="lazy" decoding="async" /></p>`,
        )
        index++
        mermaid = null
      } else mermaid.push(line)
      continue
    }
    if (aside) {
      if (/^>/.test(line)) {
        const quote = line.replace(/^> ?/, '')
        const open = quote.match(openingFence)
        body.push(fence || open ? quote : rewriteLine(quote))
        if (fence && closesFence(quote, fence)) fence = null
        else if (!fence && open) fence = open[1]
        continue
      }
      // The first line that is no quote ends the alert.
      body.push(':::')
      if (line.trim() !== '') body.push('')
      aside = false
      fence = null
    }
    if (fence) {
      body.push(line)
      if (closesFence(line, fence)) fence = null
      continue
    }
    if (ALERT.test(line)) {
      flushPara()
      caption = ''
      if (body.length && body[body.length - 1].trim() !== '') body.push('')
      body.push(`:::${ASIDES[line.match(ALERT)[1]]}`)
      aside = true
      continue
    }
    if (picture) {
      picture.push(line)
      if (/<\/picture>/i.test(line)) {
        body.push(themedPicture(picture.join('\n'), { base, image }))
        picture = null
      }
      continue
    }
    if (/^\s*<picture\b/i.test(line)) {
      flushPara()
      picture = [line]
      if (/<\/picture>/i.test(line)) {
        body.push(themedPicture(line, { base, image }))
        picture = null
      }
      continue
    }
    if (/^```mermaid\s*$/.test(line)) {
      flushPara()
      mermaid = []
      continue
    }
    const open = line.match(openingFence)
    if (open) {
      flushPara()
      fence = open[1]
      body.push(line)
      continue
    }
    const h = line.match(/^(#{1,6})\s+(.*)$/)
    if (h) {
      flushPara()
      if (h[1] === '#') {
        if (title) throw new Error(`${slug}.md has more than one h1`)
        title = plain(h[2])
        continue
      }
      heading = plain(h[2])
      caption = ''
    } else if (line.trim() === '') {
      flushPara()
    } else if (/^\*\*[^*]+\*\*/.test(line)) {
      // A bold lead line ("**Topology**" or "**Joining a machine** (simplified)")
      // names the diagram that follows it.
      caption = plain(line.match(/^\*\*([^*]+)\*\*/)[1]).replace(/[.:]$/, '')
      para.push(line)
    } else if (!/^(\s*[-*>|]|\s*\d+\.|<)/.test(line)) {
      // Any other text between a bold lead line and a diagram means the lead
      // line named that text, not the diagram.
      caption = ''
      para.push(line)
    } else {
      caption = ''
      flushPara()
    }
    body.push(rewriteLine(line))
  }
  if (aside) body.push(':::')
  flushPara()
  if (!title) throw new Error(`${slug}.md has no h1`)
  if (!description) throw new Error(`${slug}.md has no first paragraph to describe it`)
  while (body.length && body[0].trim() === '') body.shift()

  const source = `${REPO_URL}/edit/main/docs/${slug}.md`
  return [
    '---',
    `title: ${yamlString(title)}`,
    `description: ${yamlString(description)}`,
    `editUrl: ${yamlString(source)}`,
    '---',
    '',
    `<!-- Generated from docs/${slug}.md by site/scripts/sync-docs.mjs. Edit that file, not this one. -->`,
    '',
    ...body,
    '',
  ].join('\n')
}
