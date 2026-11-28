// A passing notice is a line or two (ui/passing.ts): the core's own, in every
// language it offers, take two lines at most where its own stack draws them,
// at 26rem beside its icon and close button, as a browser lays their words out
// (test/noticeLines.ts, from advances measured in one).
import { afterEach, describe, expect, it } from 'vitest'
import { notifySync } from '../src/state/accounts'
import { languageOptions, locale } from '../src/ui/i18n'
import { corePassing, passingWords, setPassingNotices, type PassingNotice } from '../src/ui/passing'
import { CORE_NOTICE_WORDS_PX, noticeLines } from './noticeLines'

afterEach(() => {
  setPassingNotices(null)
  corePassing.clear()
  locale.value = 'en'
})

/** What the core raised through pass() while run ran, in each language it offers. */
function raised(run: () => void): { language: string; words: string }[] {
  const shown: { language: string; words: string }[] = []
  setPassingNotices({
    show(notice: PassingNotice) {
      shown.push({ language: locale.value, words: passingWords(notice) })
      return { update() {}, close() {} }
    },
    clear() {},
  })
  for (const { value } of languageOptions) {
    locale.value = value
    run()
  }
  return shown
}

describe('the lines a notice takes', () => {
  it('are counted as a browser lays the words out, breaking only at a space', () => {
    expect(noticeLines('Sync requested.', CORE_NOTICE_WORDS_PX)).toBe(1)
    // The words the person's sync off had before: three lines in Portuguese.
    expect(noticeLines('A sincronização das suas caixas de email pessoais está desligada, e o que o Mailie indexou delas foi apagado.', CORE_NOTICE_WORDS_PX)).toBe(3)
    expect(() => noticeLines('\u{1F600}', CORE_NOTICE_WORDS_PX)).toThrow(/no advance measured/)
  })
})

describe('the core’s notices', () => {
  it('say the person’s sync turned on or off in two lines at most, in every language', () => {
    const shown = raised(() => { notifySync('sync-on'); notifySync('sync-off') })
    expect(shown).toHaveLength(languageOptions.length * 2)
    const longer = shown.filter(one => noticeLines(one.words, CORE_NOTICE_WORDS_PX) > 2)
    expect(longer).toEqual([])
  })
})
