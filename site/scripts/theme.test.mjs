import { test } from 'node:test'
import assert from 'node:assert/strict'
import { execFileSync } from 'node:child_process'
import { readFileSync } from 'node:fs'

// site/mermaid/*.json must stay the theme scripts/render-diagrams.sh uses, so
// diagrams rendered at build time match the committed ones in docs/diagrams.
test('the Mermaid theme matches scripts/render-diagrams.sh', () => {
  const script = new URL('../../scripts/render-diagrams.sh', import.meta.url).pathname
  for (const theme of ['light', 'dark']) {
    const fn = execFileSync('sed', ['-n', '/^theme_config()/,/^JSON$/p', script], { encoding: 'utf8' }) + '}\n'
    const want = execFileSync('bash', ['-c', `eval "$1"; theme_config ${theme}`, 'bash', fn], { encoding: 'utf8' })
    const got = readFileSync(new URL(`../mermaid/${theme}.json`, import.meta.url), 'utf8')
    assert.deepEqual(JSON.parse(got), JSON.parse(want), theme)
  }
})

// src/styles/site.css repeats brand/tokens.css (Starlight's dark theme is its
// :root, so the file can't be imported as is). Every --as-* colour it sets
// must be the brand's value for that theme.
test('the site theme uses the colours of brand/tokens.css', () => {
  const colours = (block) => Object.fromEntries([...block.matchAll(/(--as-[a-z-]+):\s*(#[0-9A-Fa-f]{6})/g)].map((m) => [m[1], m[2].toUpperCase()]))
  const tokens = readFileSync(new URL('../../brand/tokens.css', import.meta.url), 'utf8')
  const css = readFileSync(new URL('../src/styles/site.css', import.meta.url), 'utf8')
  const brand = {
    light: colours(tokens.match(/:root, \[data-theme="light"\] \{[^}]*\}/)[0]),
    dark: colours(tokens.match(/\n\[data-theme="dark"\] \{[^}]*\}/)[0]),
  }
  const site = {
    dark: colours(css.match(/\n:root \{[^}]*\}/)[0]),
    light: colours(css.match(/\n:root\[data-theme='light'\] \{[^}]*\}/)[0]),
  }
  for (const theme of ['light', 'dark']) {
    assert.ok(Object.keys(site[theme]).length >= 10, `${theme}: brand colours found in site.css`)
    for (const [name, value] of Object.entries(site[theme])) assert.equal(value, brand[theme][name], `${theme} ${name}`)
  }
})
