// Build-time sync: turns ../docs/*.md into Starlight pages without copying
// them into git. Everything this writes is gitignored (see site/.gitignore):
//   src/content/docs/docs/<slug>.md   one page per doc, front matter added
//   public/diagrams/                  how-it-works' committed SVGs, plus SVGs
//                                     rendered here for other Mermaid blocks
//   public/images/                    docs/images files a <picture> uses
//   public/docs/images/demo-video.jpg the guide's GitHub-relative video poster
//   public/social-card-v2.jpg, social-card.png, favicons  from brand/
// The docs stay the single source; GitHub and the in-app docs read them as is.
import { execFileSync } from 'node:child_process'
import { copyFileSync, existsSync, mkdirSync, readFileSync, readdirSync, rmSync, writeFileSync } from 'node:fs'
import { dirname, join } from 'node:path'
import { fileURLToPath } from 'node:url'
import { pageFromDoc, PAGES, REPO_URL } from './transform.mjs'

const site = dirname(dirname(fileURLToPath(import.meta.url)))
const root = dirname(site)
const docs = join(root, 'docs')
const outPages = join(site, 'src/content/docs/docs')
const outDiagrams = join(site, 'public/diagrams')
const outImages = join(site, 'public/images')
const base = (process.env.DOCS_BASE ?? '/agentsmith').replace(/\/$/, '')

rmSync(outPages, { recursive: true, force: true })
rmSync(outDiagrams, { recursive: true, force: true })
rmSync(outImages, { recursive: true, force: true })
mkdirSync(outPages, { recursive: true })
mkdirSync(outDiagrams, { recursive: true })

// how-it-works.md's Mermaid blocks are pre-rendered in docs/diagrams as
// NN-name.{light,dark}.svg, in document order (scripts/render-diagrams.sh).
const committed = readdirSync(join(docs, 'diagrams'))
  .filter((f) => f.endsWith('.light.svg'))
  .sort()
  .map((f) => f.replace(/\.light\.svg$/, ''))

// Mermaid blocks of other docs are rendered here, with the same theme as
// scripts/render-diagrams.sh (site/mermaid/*.json).
function render(slug, index, source) {
  const name = `${slug}-${String(index + 1).padStart(2, '0')}`
  const tmp = join(site, '.mermaid-tmp')
  mkdirSync(tmp, { recursive: true })
  const input = join(tmp, `${name}.mmd`)
  writeFileSync(input, source)
  for (const theme of ['light', 'dark']) {
    const config = join(site, 'mermaid', `${theme}.json`)
    const bg = JSON.parse(readFileSync(config, 'utf8')).themeVariables.background
    execFileSync(join(site, 'node_modules/.bin/mmdc'),
      ['--quiet', '-i', input, '-o', join(outDiagrams, `${name}.${theme}.svg`), '-c', config, '-b', bg,
        '-p', join(site, 'mermaid', 'puppeteer.json')],
      { stdio: ['ignore', 'ignore', 'inherit'] })
  }
  rmSync(tmp, { recursive: true, force: true })
  return name
}

for (const page of PAGES) {
  const text = readFileSync(join(docs, `${page.slug}.md`), 'utf8')
  let used = 0
  const out = pageFromDoc(text, {
    slug: page.slug,
    base,
    description: page.description,
    label: page.label,
    image: (path) => {
      mkdirSync(dirname(join(site, 'public', path)), { recursive: true })
      copyFileSync(join(docs, path), join(site, 'public', path))
    },
    diagram: (index, source) => {
      if (page.slug === 'how-it-works') {
        const name = committed[index]
        if (!name) throw new Error(`how-it-works.md has more Mermaid blocks than docs/diagrams has SVGs`)
        for (const theme of ['light', 'dark']) {
          copyFileSync(join(docs, 'diagrams', `${name}.${theme}.svg`), join(outDiagrams, `${name}.${theme}.svg`))
        }
        used++
        return name
      }
      return render(page.slug, index, source)
    },
  })
  if (page.slug === 'how-it-works' && used !== committed.length) {
    throw new Error(`how-it-works.md has ${used} Mermaid blocks, docs/diagrams has ${committed.length}`)
  }
  writeFileSync(join(outPages, `${page.slug}.md`), out)
}

for (const file of ['social-card-v2.jpg', 'social-card.png', 'favicon.svg', 'favicon.ico', 'apple-touch-icon.png']) {
  copyFileSync(join(root, 'brand', file), join(site, 'public', file))
}
// The guide is served at <base>/docs/<slug>, so its GitHub-relative poster
// resolves under <base>/docs/images on the site too.
const demoPoster = 'docs/images/demo-video.jpg'
const publishedPoster = join(site, 'public', demoPoster)
mkdirSync(dirname(publishedPoster), { recursive: true })
copyFileSync(join(root, demoPoster), publishedPoster)
if (!existsSync(join(outPages, 'setup.md'))) throw new Error('sync wrote no pages')
console.log(`sync-docs: ${PAGES.length} pages from docs/ (links to other repo files go to ${REPO_URL})`)
