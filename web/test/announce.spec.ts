// What the polite live region is given (src/ui/announce.ts) when texts come
// close together: one replaces the one before, but news said only once and
// asked to be said beside other news is added to it, so that neither is lost.
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { nextTick } from 'vue'
import { alertAnnouncement, announce, announcement, BESIDE_MS, clearAnnouncements } from '../src/ui/announce'

beforeEach(() => { vi.useFakeTimers({ now: 1_790_000_000_000, toFake: ['setTimeout', 'clearTimeout', 'Date'] }) })
afterEach(() => {
  clearAnnouncements()
  vi.useRealTimers()
})

const said = async () => { await nextTick(); return announcement.value }

describe('a polite text', () => {
  it('replaces the one before, however young that one is', async () => {
    announce('3 suggestions')
    announce('1 suggestion')
    expect(await said()).toBe('1 suggestion')
    announce('2 suggestions')
    expect(await said()).toBe('2 suggestions')
  })

  it('said beside another is added to it, in the same turn or a moment later, whichever came first', async () => {
    announce('A notice.', { beside: true })
    announce('A card.', { beside: true })
    expect(await said()).toBe('A notice. A card.')
    vi.advanceTimersByTime(BESIDE_MS - 1)
    announce('Another.', { beside: true })
    expect(await said()).toBe('A notice. A card. Another.')
    // Counted from the first of them: what a screen reader took by now is not read again for ever.
    vi.advanceTimersByTime(1)
    announce('Much later.', { beside: true })
    expect(await said()).toBe('Much later.')
  })

  it('said beside one that was not is added to it too, and is replaced by the next that is not', async () => {
    announce('Signed in.')
    announce('A notice.', { beside: true })
    expect(await said()).toBe('Signed in. A notice.')
    announce('Something else.')
    expect(await said()).toBe('Something else.')
  })

  it('is said beside no error, nor by whoever was signed in before', async () => {
    announce('Could not send.', { assertive: true })
    announce('A notice.', { beside: true })
    expect([await said(), alertAnnouncement.value]).toEqual(['A notice.', 'Could not send.'])
    clearAnnouncements()
    announce('Another person’s notice.', { beside: true })
    expect(await said()).toBe('Another person’s notice.')
  })
})
