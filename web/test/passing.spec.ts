// Passing notices (src/ui/passing.ts) as the core keeps them, with no page:
// the core's own notices, what their two live regions say, and the seam an
// edition shows them through. The stack itself, on a page, is
// passing.page.spec.ts's.
import { afterEach, describe, expect, it, vi } from 'vitest'
import { nextTick } from 'vue'
import { configureEdition } from '../src/edition'
import { testEdition } from './edition'
import { announcement } from '../src/ui/announce'
import {
  corePassing, dropPassing, pass, PASSING_PLACES, passingEntries, passingSaid, passingWords, setPassingNotices, TONE_LIFE,
  type PassingHandle, type PassingNotice, type PassingNotices, type PassingTone,
} from '../src/ui/passing'

afterEach(() => {
  corePassing.clear()
  configureEdition(testEdition)
  announcement.value = ''
})

const only = () => passingEntries.value.at(-1)!

describe('the core’s own notices', () => {
  it('take an unknown or missing tone as info, and an empty title or detail as none', () => {
    corePassing.show({ text: 'Plain news.' })
    expect(only().tone).toBe('info')
    corePassing.show({ tone: 'sepia' as PassingTone, text: 'Odd.', title: '', detail: '' })
    expect(only()).toMatchObject({ tone: 'info', text: 'Odd.' })
    expect(only()).not.toHaveProperty('title')
    expect(only()).not.toHaveProperty('detail')
    corePassing.show({ tone: 'success', title: 'Sync', text: 'Done.', detail: 'Started now.' })
    expect(only()).toMatchObject({ tone: 'success', title: 'Sync', text: 'Done.', detail: 'Started now.' })
  })

  it('stay their tone’s time unless they name one, and until changed while busy', () => {
    expect(TONE_LIFE).toEqual({ success: 'short', info: 'normal', warning: 'long', danger: 'long' })
    for (const tone of ['success', 'info', 'warning', 'danger'] as const) {
      corePassing.show({ tone, text: tone })
      expect(only().life, tone).toBe(TONE_LIFE[tone])
    }
    corePassing.show({ tone: 'success', text: 'Long.', life: 'long' })
    expect(only().life).toBe('long')
    corePassing.show({ tone: 'success', text: 'Going…', life: 'short', busy: true })
    expect(only()).toMatchObject({ busy: true, life: 'until-closed' })
  })

  it('change in place: the words merged, the time started again, the life kept as given, and nothing once closed', () => {
    const handle = corePassing.show({ text: 'Undoing…', busy: true })
    const id = only().id
    expect(only().restart).toBe(0)
    handle.update({ tone: 'success', text: 'Moved back.', busy: false })
    expect(passingEntries.value).toHaveLength(1)
    // The life it was given was none, so success's own.
    expect(only()).toMatchObject({ id, restart: 1, tone: 'success', text: 'Moved back.', busy: false, life: 'short' })
    handle.update({ detail: 'All of them.' })
    expect(only()).toMatchObject({ restart: 2, tone: 'success', text: 'Moved back.', detail: 'All of them.' })
    const named = corePassing.show({ text: 'Kept.', life: 'long' })
    named.update({ tone: 'success' })
    expect(only()).toMatchObject({ tone: 'success', life: 'long' })
    handle.close()
    handle.update({ text: 'Back again?' })
    expect(passingEntries.value.map(entry => entry.text)).toEqual(['Kept.'])
    // A notice its stack dropped (its close button, its time) is closed too.
    dropPassing(only().id)
    named.update({ text: 'Again?' })
    expect(passingEntries.value).toEqual([])
  })

  it('answer each change with whether the notice was still up: false once closed, by its handle, its close button or its time', () => {
    const handle = corePassing.show({ text: 'Undoing…', busy: true })
    expect(handle.update({ text: 'Moved back.', busy: false })).toBe(true)
    handle.close()
    expect(handle.update({ text: 'Again?' })).toBe(false)
    const dropped = corePassing.show({ text: 'Sent.' })
    dropPassing(only().id)
    expect(dropped.update({ text: 'Sent again?' })).toBe(false)
    // Through the seam, the same answer.
    const raised = pass({ text: 'Plain news.' })
    expect(raised.update({ detail: 'More.' })).toBe(true)
    dropPassing(only().id)
    expect(raised.update({ detail: 'Gone?' })).toBe(false)
  })

  it('keep four up: a fifth closes the oldest that is not busy, and four busy ones let the list grow', () => {
    expect(PASSING_PLACES).toBe(4)
    corePassing.show({ text: 'one', busy: true })
    for (const text of ['two', 'three', 'four']) corePassing.show({ text })
    corePassing.show({ text: 'five' })
    expect(passingEntries.value.map(entry => entry.text)).toEqual(['one', 'three', 'four', 'five'])
    corePassing.clear()
    for (const text of ['a', 'b', 'c', 'd']) corePassing.show({ text, busy: true })
    corePassing.show({ text: 'e' })
    expect(passingEntries.value.map(entry => entry.text)).toEqual(['a', 'b', 'c', 'd', 'e'])
  })

  it('all go at a clear', () => {
    corePassing.show({ text: 'one' })
    corePassing.show({ text: 'two', busy: true })
    corePassing.clear()
    expect(passingEntries.value).toEqual([])
  })

  it('are said through the alert region for an error and the status region otherwise, the same words twice said twice', () => {
    const before = passingSaid.value
    corePassing.show({ tone: 'success', title: 'Sync', text: 'Requested.', detail: 'Soon.' })
    expect(passingSaid.value.status).toEqual({ n: before.status.n + 1, text: 'Sync Requested. Soon.' })
    expect(passingSaid.value.alert).toEqual(before.alert)
    corePassing.show({ tone: 'danger', text: 'Could not undo.' })
    expect(passingSaid.value.alert).toEqual({ n: before.alert.n + 1, text: 'Could not undo.' })
    for (const tone of ['info', 'warning'] as const) corePassing.show({ tone, text: tone })
    expect(passingSaid.value.status).toEqual({ n: before.status.n + 3, text: 'warning' })
    corePassing.show({ tone: 'warning', text: 'warning' })
    expect(passingSaid.value.status).toEqual({ n: before.status.n + 4, text: 'warning' })
  })

  it('are said again only when an update changes the words or the tone', () => {
    const handle = corePassing.show({ text: 'Undoing…', busy: true })
    const said = passingSaid.value
    handle.update({ busy: false, life: 'long' })
    expect(passingSaid.value).toEqual(said)
    handle.update({ tone: 'success' })
    expect(passingSaid.value.status).toEqual({ n: said.status.n + 1, text: 'Undoing…' })
    handle.update({ tone: 'danger', text: 'Could not undo.' })
    expect(passingSaid.value.alert).toEqual({ n: said.alert.n + 1, text: 'Could not undo.' })
  })

  it('read as one line: the title, the text and the detail', () => {
    expect(passingWords({ title: 'Sync', text: ' Done. ', detail: 'Now.' })).toBe('Sync Done. Now.')
    expect(passingWords({ title: '', text: 'Done.' })).toBe('Done.')
  })
})

/** Notices an edition shows its own way, as a spec records them: what each was shown, and its updates. */
function recorder() {
  const shown: { notice: PassingNotice; updates: Partial<PassingNotice>[]; closed: boolean }[] = []
  const notices: PassingNotices = {
    show(notice): PassingHandle {
      const one = { notice, updates: [] as Partial<PassingNotice>[], closed: false }
      shown.push(one)
      return { update: next => { one.updates.push(next) }, close: () => { one.closed = true } }
    },
    clear: vi.fn(),
  }
  return { shown, notices }
}

describe('the seam', () => {
  it('raises a notice through the edition’s notices, where the page has no document: nothing said, nothing thrown', async () => {
    expect(typeof document).toBe('undefined')
    const { shown, notices } = recorder()
    configureEdition({ ...testEdition, passingNotices: notices })
    const handle = pass({ tone: 'success', text: 'Sync requested.' })
    handle.update({ text: 'Sync started.' })
    handle.close()
    await nextTick()
    expect(shown).toEqual([{ notice: { tone: 'success', text: 'Sync requested.' }, updates: [{ text: 'Sync started.' }], closed: true }])
    expect(passingEntries.value).toEqual([])
    expect(announcement.value).toBe('')
  })

  it('is the core’s own again once the edition is set without its notices', () => {
    const { notices } = recorder()
    configureEdition({ ...testEdition, passingNotices: notices })
    expect(setPassingNotices(notices)).toBe(notices)
    configureEdition(testEdition)
    pass({ text: 'Mine.' })
    expect(passingEntries.value.map(entry => entry.text)).toEqual(['Mine.'])
  })

  it('loads without a cycle whichever module comes first: the session, then the edition and the notices', async () => {
    vi.resetModules()
    const session = await import('../src/state/session')
    const { configureEdition: configure } = await import('../src/edition')
    const passing = await import('../src/ui/passing')
    configure(testEdition)
    expect(session.identity()).toBe('')
    expect(passing.setPassingNotices(null)).toBe(passing.corePassing)
  })
})
