// Puppeteer looks for its config from its own folder upwards and stops at the
// first one it finds. This file is that one, so a config planted above the
// checkout on a shared runner is never loaded. The values are Puppeteer's
// defaults. pages.yml sets PUPPETEER_CACHE_DIR to put the browser in the
// build's own directory.
module.exports = { defaultBrowser: 'chrome' }
