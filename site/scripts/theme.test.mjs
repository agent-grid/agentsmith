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
