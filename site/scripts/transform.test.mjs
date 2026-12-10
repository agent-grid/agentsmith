import { test } from 'node:test'
import assert from 'node:assert/strict'
import { describe, pageFromDoc, plain, rewriteImages, rewriteLink } from './transform.mjs'

const opts = (diagram = () => 'x') => ({ slug: 'setup', base: '/agentsmith', diagram })

test('title from the one h1, removed from the body; description from the first paragraph', () => {
  const out = pageFromDoc('# Full **setup**\n\nInstall the [dashboard](how-it-works.md) on `build-1`.\n\n## Next\n\ntext\n', opts())
  assert.match(out, /^---\ntitle: "Full setup"\ndescription: "Install the dashboard on build-1."\n/)
  assert.doesNotMatch(out.split('---').slice(2).join('---'), /^# /m)
  assert.match(out, /## Next/)
})

test('more than one h1, or none, is refused', () => {
  assert.throws(() => pageFromDoc('# A\n\np\n\n# B\n', opts()), /more than one h1/)
  assert.throws(() => pageFromDoc('## A\n\np\n', opts()), /no h1/)
})

test('a # line inside a code block is not a heading', () => {
  const out = pageFromDoc('# T\n\np\n\n```sh\n# a comment\n```\n', opts())
  assert.match(out, /# a comment/)
})

test('links: published docs become site pages, other repo files go to GitHub', () => {
  assert.equal(rewriteLink('setup.md#full-setup', 'agents'), 'setup#full-setup')
  assert.equal(rewriteLink('setup.md#x', 'setup'), '#x')
  assert.equal(rewriteLink('../SPEC.md#34-draining-a-machine', 'setup'),
    'https://github.com/agent-grid/agentsmith/blob/main/SPEC.md#34-draining-a-machine')
  assert.equal(rewriteLink('../skills/agentsmith-setup/SKILL.md', 'agents'),
    'https://github.com/agent-grid/agentsmith/blob/main/skills/agentsmith-setup/SKILL.md')
  assert.equal(rewriteLink('https://example.com/a.md', 'setup'), 'https://example.com/a.md')
  assert.equal(rewriteLink('#local', 'setup'), '#local')
})

test('links inside code blocks are left alone', () => {
  const out = pageFromDoc('# T\n\np\n\n```md\n[a](setup.md)\n```\n', opts())
  assert.match(out, /\[a\]\(setup\.md\)/)
})

test('a Mermaid block becomes a light and a dark image under the base, with alt text from its section', () => {
  const seen = []
  const out = pageFromDoc('# T\n\np\n\n## 2. Labels\n\n```mermaid\nflowchart LR\n  a --> b\n```\n',
    opts((i, src) => { seen.push([i, src]); return 'labels' }))
  assert.deepEqual(seen, [[0, 'flowchart LR\n  a --> b']])
  assert.match(out, /<img class="diagram-light" src="\/agentsmith\/diagrams\/labels\.light\.svg" alt="Diagram 1: 2\. Labels"/)
  assert.match(out, /<img class="diagram-dark" src="\/agentsmith\/diagrams\/labels\.dark\.svg" alt="Diagram 1: 2\. Labels"/)
  assert.doesNotMatch(out, /```mermaid/)
})

test('descriptions stay under 160 characters', () => {
  const long = 'word '.repeat(80)
  assert.ok(describe(long).length <= 160)
  assert.equal(plain('**a** `b` [c](d) _e_'), 'a b c e')
})

test('a lead-in ending in a colon is skipped; a given description wins', () => {
  assert.match(pageFromDoc('# T\n\nUsed throughout:\n\nThe real summary.\n', opts()), /description: "The real summary."/)
  assert.match(pageFromDoc('# T\n\nFirst.\n', { ...opts(), description: 'Given.' }), /description: "Given."/)
})

test('titled, reference and HTML links are rewritten too', () => {
  const out = pageFromDoc('# T\n\np\n\n[a](setup.md "Setup") and <a href="agents.md#x">b</a>\n\n[ref]: ../SPEC.md\n', opts())
  assert.match(out, /\[a\]\(setup "Setup"\)/)
  assert.match(out, /href="agents#x"/)
  assert.match(out, /\[ref\]: https:\/\/github\.com\/agent-grid\/agentsmith\/blob\/main\/SPEC\.md/)
})

test('a fence line with an info string does not close a code block', () => {
  const out = pageFromDoc('# T\n\np\n\n````md\n```sh\n[a](setup.md)\n```\n````\n\n[b](setup.md)\n', opts())
  assert.match(out, /\[a\]\(setup\.md\)/)
  assert.match(out, /\[b\]\(setup\)/)
})

test('the edit link opens the GitHub editor', () => {
  assert.match(pageFromDoc('# T\n\np\n', opts()), /editUrl: "https:\/\/github\.com\/agent-grid\/agentsmith\/edit\/main\/docs\/setup\.md"/)
})

test('a light/dark <picture> becomes the themed image pair under the base, and its files are reported', () => {
  const seen = []
  const doc = '# T\n\np\n\n<picture>\n  <source media="(prefers-color-scheme: dark)" srcset="images/b/c.dark.svg">\n  <img src="images/b/c.light.svg" alt="A chart">\n</picture>\n'
  const out = pageFromDoc(doc, { ...opts(), image: (p) => seen.push(p) })
  assert.deepEqual(seen, ['images/b/c.light.svg', 'images/b/c.dark.svg'])
  assert.match(out, /<img class="diagram-light" src="\/agentsmith\/images\/b\/c\.light\.svg" alt="A chart"/)
  assert.match(out, /<img class="diagram-dark" src="\/agentsmith\/images\/b\/c\.dark\.svg" alt="A chart"/)
  assert.doesNotMatch(out, /<picture|<source/)
})

test('a <picture> outside docs/images, or without a dark source, is refused', () => {
  const pic = (src, media = '(prefers-color-scheme: dark)') =>
    `# T\n\n<picture>\n<source media="${media}" srcset="${src}">\n<img src="images/a.svg" alt="x">\n</picture>\n`
  assert.throws(() => pageFromDoc(pic('../brand/x.svg'), opts()), /under docs\/images/)
  assert.throws(() => pageFromDoc(pic('images/a.dark.svg', '(min-width: 1px)'), opts()), /dark <source/)
})

test('footnotes stay, angle-bracket and single-quoted targets are rewritten, inline code is left alone', () => {
  const out = pageFromDoc("# T\n\np\n\n[^1]: See the setup guide.\n\n[r]: <setup.md>\n\n[a](agents.md 'Agents') and `[b](setup.md)`\n", opts())
  assert.match(out, /\[\^1\]: See the setup guide\./)
  assert.match(out, /\[r\]: <setup>/)
  assert.match(out, /\[a\]\(agents 'Agents'\)/)
  assert.match(out, /`\[b\]\(setup\.md\)`/)
})

test('a relative Markdown image is refused; an absolute one is kept', () => {
  assert.throws(() => pageFromDoc('# T\n\np\n\n![shot](images/a.png)\n', opts()), /relative Markdown image/)
  assert.match(pageFromDoc('# T\n\np\n\n![shot](https://example.com/a.png)\n', opts()), /!\[shot\]\(https:\/\/example\.com\/a\.png\)/)
})

test('a bold lead line names the diagram after it', () => {
  const out = pageFromDoc('# T\n\np\n\n## 4. Machines\n\n**Joining a machine** (simplified)\n\n```mermaid\nflowchart LR\n```\n', opts(() => 'j'))
  assert.match(out, /alt="Diagram 1: Joining a machine"/)
})

test('a bold lead line names only the diagram right after it', () => {
  const out = pageFromDoc('# T\n\np\n\n## S\n\n**Note:** read this first.\n\nMore text.\n\n```mermaid\nflowchart LR\n```\n', opts(() => 'n'))
  assert.match(out, /alt="Diagram 1: S"/)
})

test('inline code in the alt text does not hide a relative image; an absolute <url> image is kept', () => {
  assert.throws(() => pageFromDoc('# T\n\np\n\n![`x`](images/a.png)\n', opts()), /relative Markdown image/)
  assert.match(pageFromDoc('# T\n\np\n\n![a](<https://example.com/a.png>)\n', opts()), /example\.com\/a\.png/)
})

test('a GitHub alert becomes a Starlight aside, links rewritten, and is no description', () => {
  const out = pageFromDoc('# T\n\n> [!WARNING]\n> Private repos only. See the [model](setup.md#security-model).\n>\n> Second line.\n\nThe summary.\n\n> [!TIP]\n> Last.\n', opts())
  assert.match(out, /\n:::caution\[Warning\]\nPrivate repos only\. See the \[model\]\(#security-model\)\.\n\nSecond line\.\n:::\n\nThe summary\.\n/)
  assert.match(out, /\n:::tip\nLast\.\n:::\n/)
  assert.match(out, /description: "The summary\."/)
  for (const [kind, aside] of [['NOTE', 'note'], ['IMPORTANT', 'note[Important]'], ['CAUTION', 'danger[Caution]']]) {
    assert.ok(pageFromDoc(`# T\n\np\n\n> [!${kind}]\n> x\n\nend\n`, opts()).includes(`\n:::${aside}\nx\n:::\n\nend`), kind)
  }
})

test('an alert that text follows directly still closes; a plain quote and an alert in a code block stay as they are', () => {
  assert.match(pageFromDoc('# T\n\np\n\n> [!NOTE]\n> x\nnext\n', opts()), /:::note\nx\n:::\n\nnext/)
  assert.match(pageFromDoc('# T\n\np\n\n> just a quote\n', opts()), /\n> just a quote\n/)
  assert.match(pageFromDoc('# T\n\np\n\n```md\n> [!NOTE]\n> x\n```\n', opts()), /```md\n> \[!NOTE\]\n> x\n```/)
})

test('an emoji heading written with &nbsp; keeps its words in alt text', () => {
  assert.equal(plain('🔒&nbsp;Security model'), '🔒 Security model')
  const out = pageFromDoc('# T\n\np\n\n## 🔒&nbsp;Security model\n\n```mermaid\nflowchart LR\n  A --> B\n```\n', opts())
  assert.match(out, /## 🔒&nbsp;Security model/)
  assert.match(out, /alt="Diagram 1: 🔒 Security model"/)
})

// A heading's anchor must not change when it gains an emoji: install.sh, the
// README and outside links point at these anchors. GitHub and the site both
// drop an emoji and a non-breaking space from the anchor, but keep a plain
// space (as a leading "-") and a variation selector or joiner (invisible).
test('docs and landing page headings: an emoji only as one code point followed by &nbsp;', async () => {
  const { readdirSync, readFileSync } = await import('node:fs')
  const dir = new URL('../../docs/', import.meta.url)
  const landing = new URL('../src/content/docs/index.mdx', import.meta.url)
  for (const file of [...readdirSync(dir).filter((f) => f.endsWith('.md')), landing]) {
    let fence = null
    for (const line of readFileSync(new URL(file, dir), 'utf8').split('\n')) {
      const open = line.match(/^\s*(`{3,}|~{3,})/)
      if (open) { fence = fence ? (line.trim().startsWith(fence) && /^\s*(`{3,}|~{3,})\s*$/.test(line) ? null : fence) : open[1]; continue }
      const h = !fence && line.match(/^#{1,6}\s+(.*)$/)
      if (!h) continue
      assert.doesNotMatch(h[1], /[️‍]/, `${file}: "${h[1]}" has a variation selector or joiner, which stays in the anchor`)
      const emoji = [...h[1].matchAll(/\p{Extended_Pictographic}/gu)]
      if (!emoji.length) continue
      assert.match(h[1], /^\p{Extended_Pictographic}&nbsp;[^\s\p{Extended_Pictographic}][^\p{Extended_Pictographic}]*$/u, `${file}: "${h[1]}" must be one emoji, then &nbsp;, then the heading`)
    }
  }
})

test('an HTML img into docs/images is published under the base and copied; other relative images are refused', () => {
  const copied = []
  const out = pageFromDoc(`# T

p

<p align="center">
  <a href="https://youtu.be/x"><img src="images/demo-video.jpg" width="640" alt="Demo"></a>
</p>

> [!NOTE]
> <img data-src="placeholder.jpg" title='Example: src="sample.jpg"' src = 'images/alert.jpg'>
`,
    { ...opts(), image: (p) => copied.push(p) })
  assert.match(out, /<a href="https:\/\/youtu\.be\/x"><img src="\/agentsmith\/images\/demo-video\.jpg" width="640" alt="Demo"><\/a>/)
  assert.ok(out.includes(":::note\n<img data-src=\"placeholder.jpg\" title='Example: src=\"sample.jpg\"' src = '/agentsmith/images/alert.jpg'>\n:::"))
  assert.deepEqual(copied, ['images/demo-video.jpg', 'images/alert.jpg'])
  const o = { slug: 'setup', base: '/agentsmith', image: () => {} }
  assert.equal(rewriteImages('<img src = "images/a.png">', o), '<img src = "/agentsmith/images/a.png">')
  assert.equal(rewriteImages('<img data-src="placeholder.jpg">', o), '<img data-src="placeholder.jpg">')
  assert.equal(rewriteImages('<img alt="A `code` example" src="images/a.png">', o), '<img alt="A `code` example" src="/agentsmith/images/a.png">')
  assert.equal(rewriteImages('<img\n src="images/a.png">', o), '<img\n src="images/a.png">')
  assert.equal(rewriteImages('<img src="https://example.com/a.png" alt="a">', o), '<img src="https://example.com/a.png" alt="a">')
  assert.equal(rewriteImages('`<img src="x.png">`', o), '`<img src="x.png">`')
  assert.throws(() => rewriteImages('<img src="../brand/mark.svg" alt="m">', o), /must point into docs\/images/)
})

test('HTML examples inside alert fences stay literal', () => {
  const copied = []
  const out = pageFromDoc([
    '# T', '', 'An intro.', '', '> [!NOTE]', '> ```html',
    '> <img src="example.png">', '> ```',
    '> <img src="images/guide.png" alt="Guide">', '',
  ].join('\n'), { ...opts(), image: (p) => copied.push(p) })
  assert.ok(out.includes('```html\n<img src="example.png">\n```'))
  assert.deepEqual(copied, ['images/guide.png'])
})
