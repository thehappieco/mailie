// How many lines a passing notice's words take, laid out as a browser lays
// them: each character's advance at the notices' font, measured in a browser
// (fixtures/notice-advances.json, which test/browser/noticeAdvances.mjs
// writes), summed along the words, each line taking as many words as fit,
// breaking only at a space. A browser may also break after a hyphen, so this
// never counts fewer lines than it would. A notice is a line or two
// (ui/passing.ts): a spec holds its words, in every language, to two lines at
// the width its stack leaves them at 26rem, beside its icon and close button.
import { readFileSync } from 'node:fs'

interface Fixture { font: string; coreBody: number; advances: Record<string, number> }

const fixture = JSON.parse(readFileSync(new URL('./fixtures/notice-advances.json', import.meta.url), 'utf8')) as Fixture

/** The font the advances were measured at: the system's sans-serif stack, 13px. */
export const NOTICE_FONT = fixture.font

/** The width the core's own stack (components/PassingNotices.vue) leaves a notice's words at 26rem, beside its icon and close button, in px. */
export const CORE_NOTICE_WORDS_PX = fixture.coreBody

function advance(word: string): number {
  let width = 0
  for (const ch of word) {
    const one = fixture.advances[ch]
    if (one === undefined) throw new Error(`no advance measured for ${JSON.stringify(ch)}: run test/browser/noticeAdvances.mjs again`)
    width += one
  }
  return width
}

/**
 * The lines words take at width px. Only a space breaks a line: a no-break space holds its words
 * together, and so does a space before a mark a browser never starts a line with (French puts one
 * before ; : ? !) or after an opening guillemet.
 */
export function noticeLines(words: string, width: number): number {
  const space = advance(' ')
  let lines = 0
  let used = 0
  const held = words.replace(/ (?=[;:?!»])/g, '\u00a0').replace(/« /g, '«\u00a0')
  for (const word of held.split(/[ \t\n]+/).filter(Boolean)) {
    const wide = advance(word)
    if (lines > 0 && used + space + wide <= width) {
      used += space + wide
      continue
    }
    // A word wider than the line is broken anywhere (overflow-wrap): it takes the lines it fills.
    lines += Math.max(1, Math.ceil(wide / width))
    used = wide - (Math.ceil(wide / width) - 1) * width
  }
  return lines
}
