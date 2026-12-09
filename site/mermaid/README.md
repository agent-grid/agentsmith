Mermaid theme for the docs site's build-time diagrams. `light.json` and `dark.json` are the output of `theme_config` in `scripts/render-diagrams.sh`, so the site's diagrams match the committed ones in `docs/diagrams/`. If you change one, change both. `scripts/theme.test.mjs` checks that they match.

`puppeteer.json` runs the headless Chromium without its sandbox. GitHub's Ubuntu 24.04 runners block the unprivileged user namespaces the sandbox needs. The browser only renders our own Mermaid source.
