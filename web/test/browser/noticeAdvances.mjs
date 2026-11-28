// Measures what test/noticeLines.ts lays a passing notice's words out with,
// in a real browser, and writes it to test/fixtures/notice-advances.json:
// each character's advance at the notices' font (13px, the system's
// sans-serif stack every stack of notices uses), and the width the core's own
// stack (components/PassingNotices.vue) leaves its words at 26rem, beside its
// icon and its close button. Not a spec: run it again when that font, that
// stack or the characters the catalogs use change, then npm test.
//
//   QA_PLAYWRIGHT_MODULE=<playwright's index.mjs> node test/browser/noticeAdvances.mjs
//
// macOS draws the stack's first family (-apple-system); the fixture names the
// platform it was measured on.
import { readdirSync, readFileSync, writeFileSync } from 'node:fs'
import { platform, release } from 'node:os'
import { fileURLToPath } from 'node:url'

const playwright = await import(process.env.QA_PLAYWRIGHT_MODULE || 'playwright')
const web = fileURLToPath(new URL('../../', import.meta.url))
const read = path => readFileSync(web + path, 'utf8')

// Every character the catalogs' words hold, with the printable ASCII, Latin-1
// and the typographic marks a translation may bring.
const characters = new Set()
const add = text => { for (const ch of text) if (ch >= ' ') characters.add(ch) }
for (let code = 0x20; code < 0x7f; code++) add(String.fromCharCode(code))
for (let code = 0xa0; code <= 0xff; code++) add(String.fromCharCode(code))
add('\u2018\u2019\u201a\u201c\u201d\u201e\u2026\u2013\u2014\u2022\u2039\u203a\u20ac\u202f')
for (const file of readdirSync(web + 'src/ui/locales')) {
  for (const [key, translations] of Object.entries(JSON.parse(read('src/ui/locales/' + file)))) [key, ...translations].forEach(add)
}

// The core's stack, as PassingNotices.vue draws a notice with an icon (AppIcon), its words and its close button.
const styleOf = file => {
  const component = read(file)
  return component.slice(component.indexOf('<style scoped>') + '<style scoped>'.length, component.indexOf('</style>'))
}
const icon = size => `<svg class="app-icon" width="${size}" height="${size}" viewBox="0 0 24 24" aria-hidden="true"></svg>`
const html = `<!doctype html><html lang="en"><head><meta charset="utf-8">
<style>${read('src/ui/palette.css')}</style><style>${read('src/ui/styles.css')}</style>
<style>${styleOf('src/components/AppIcon.vue')}</style><style>${styleOf('src/components/PassingNotices.vue')}</style>
</head><body>
<div class="passing-stack"><div class="passing-notice is-success">${icon(20)}<span class="passing-body"> ${'words '.repeat(80)}</span><button type="button" class="icon-btn passing-close">${icon(16)}</button></div></div>
</body></html>`

const browser = await playwright.chromium.launch(process.env.QA_BROWSER_EXECUTABLE ? { executablePath: process.env.QA_BROWSER_EXECUTABLE } : {})
const page = await browser.newPage({ viewport: { width: 1280, height: 800 } })
await page.setContent(html)
await page.evaluate(() => document.fonts.ready)
const measured = await page.evaluate(list => {
  const body = document.querySelector('.passing-body')
  const style = getComputedStyle(body)
  const context = document.createElement('canvas').getContext('2d')
  context.font = `${style.fontSize} ${style.fontFamily}`
  const advances = {}
  for (const ch of list) advances[ch] = Math.round(context.measureText(ch).width * 1000) / 1000
  return { font: `${style.fontSize} ${style.fontFamily}`, lineHeight: style.lineHeight, coreBody: body.getBoundingClientRect().width, advances }
}, [...characters].sort())
const version = browser.version()
await browser.close()

const fixture = {
  about: 'Written by test/browser/noticeAdvances.mjs; read by test/noticeLines.ts. Never edited by hand.',
  measured: `${version}, ${platform()} ${release()}`,
  font: measured.font,
  coreBody: Math.floor(measured.coreBody),
  advances: measured.advances,
}
writeFileSync(web + 'test/fixtures/notice-advances.json', JSON.stringify(fixture, null, 1) + '\n')
console.log(`${Object.keys(fixture.advances).length} characters at ${fixture.font}; the core's stack leaves its words ${fixture.coreBody}px (${fixture.measured})`)
