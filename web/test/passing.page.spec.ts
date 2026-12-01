// Passing notices on a page (test/dom.ts): the core's own stack, which
// AppOverlays draws where the edition shows none of its own, and what the seam
// says while a modal dialog makes that stack inert (ui/passing.ts).
import './dom'
import { afterEach, describe, expect, it, onTestFinished, vi } from 'vitest'
import { nextTick, watch } from 'vue'
import { click, fire, flush, page, words, type FakeElement } from './dom'
import { mount, type Mounted } from './mount'
import AppIcon from '../src/components/AppIcon.vue'
import AppOverlays from '../src/components/AppOverlays.vue'
import AppearanceMenu from '../src/components/AppearanceMenu.vue'
import LiveRegion from '../src/components/LiveRegion.vue'
import { configureEdition } from '../src/edition'
import { testEdition } from './edition'
import { session } from '../src/state/session'
import { ALERT_HOLD_MS, alertAnnouncement, announce, announcement } from '../src/ui/announce'
import { locale } from '../src/ui/i18n'
import { clearPassing, corePassing, pass, sayUnderModal, type PassingNotices } from '../src/ui/passing'
import { ana } from './support'

let mounted: Mounted[] = []
afterEach(() => {
  vi.useRealTimers()
  for (const one of mounted) one.unmount()
  mounted = []
  clearPassing()
  corePassing.clear()
  configureEdition(testEdition)
  locale.value = 'en'
  announcement.value = ''
  alertAnnouncement.value = ''
  Object.assign(session, { phase: 'restoring', user: null })
  delete (page as { visibilityState?: string }).visibilityState
  for (const leftover of page.querySelectorAll('dialog, #console-content')) leftover.remove()
  page.body.focus()
})

function overlays(): Mounted {
  const one = mount(AppOverlays, { finishing: false })
  mounted.push(one)
  return one
}

const notices = () => page.querySelectorAll('.passing-stack .passing-notice')
const notice = (text: string) => notices().find(one => words(one).includes(text)) ?? null

/** The d of one of the core's icons, as AppIcon draws it. */
function iconPath(name: string): string {
  const one = mount(AppIcon, { name })
  const d = one.root.querySelector('path')!.getAttribute('d')!
  one.unmount()
  return d
}

/** The page's visibility, as a browser reports it. */
function setVisibility(value: 'hidden' | 'visible'): void {
  Object.defineProperty(page, 'visibilityState', { configurable: true, value })
}

/** The mark of the live regions an edition's dialogs hold to say its notices themselves (PassingNotices.saidInDialogs). */
const EDITION_SAID = '.edition-said'

/** Installs notices shown as the core's own, which an edition's dialogs say themselves where they hold EDITION_SAID. */
function editionSaysInDialogs(): void {
  configureEdition({ ...testEdition, passingNotices: { show: corePassing.show, clear: corePassing.clear, saidInDialogs: EDITION_SAID } })
}

/**
 * A modal dialog open on the page: holding the core's LiveRegion (true), none
 * (false), only a live region of its own ('own'), which the core writes
 * nothing to, or the edition's own regions that say its notices ('edition',
 * EDITION_SAID), as the shell's drawer holds.
 */
function openDialog(region: boolean | 'own' | 'edition'): FakeElement {
  const dialog = page.createElement('dialog')
  if (region === 'edition') {
    for (const [role, live] of [['status', 'polite'], ['alert', 'assertive']]) {
      const said = page.createElement('div')
      said.className = 'edition-said'
      said.setAttribute('role', role!)
      said.setAttribute('aria-live', live!)
      dialog.appendChild(said)
    }
  } else if (region === 'own') {
    const own = page.createElement('p')
    own.setAttribute('role', 'status')
    own.setAttribute('aria-live', 'polite')
    own.textContent = 'Saving…'
    dialog.appendChild(own)
  } else if (region) {
    const one = mount(LiveRegion)
    mounted.push(one)
    dialog.appendChild(one.root)
  }
  page.body.appendChild(dialog)
  dialog.showModal()
  return dialog
}

/** What the LiveRegion inside a dialog says: its polite region's words and its assertive one's. */
function heardIn(dialog: FakeElement): { polite: string; assertive: string } {
  return {
    polite: words(dialog.querySelector('[data-live-region="polite"]')!),
    assertive: words(dialog.querySelector('[data-live-region="assertive"]')!),
  }
}

/** Closes a dialog as a browser does: open goes, then its close event. */
async function closeDialog(dialog: FakeElement): Promise<void> {
  dialog.close()
  await fire(dialog, 'close')
}

/** Every non-empty text the core's live regions say, in order: the polite ones', or the assertive ones'. */
function heard(region = announcement): string[] {
  const said: string[] = []
  onTestFinished(watch(region, text => { if (text) said.push(text) }, { flush: 'sync' }))
  return said
}

describe('the core’s own stack', () => {
  it('has both live regions from its mount, before any notice', () => {
    overlays()
    const regions = page.querySelectorAll('.passing-notices .passing-said')
    expect(regions.map(region => [region.getAttribute('role'), region.getAttribute('aria-live'), region.getAttribute('aria-atomic')])).toEqual([
      ['status', 'polite', 'true'],
      ['alert', 'assertive', 'true'],
    ])
    expect(regions.every(region => region.classList.contains('visually-hidden'))).toBe(true)
    expect(notices()).toEqual([])
  })

  it('draws each tone with its class and icon, and no role on the notice; the words reach the right region', async () => {
    overlays()
    const icons = { success: iconPath('check'), info: iconPath('info'), warning: iconPath('alert'), danger: iconPath('close') }
    for (const tone of ['success', 'info', 'warning', 'danger'] as const) {
      pass({ tone, text: `A ${tone} notice.` })
      await flush()
      const drawn = notice(`A ${tone} notice.`)!
      expect(drawn.classList.contains(`is-${tone}`), tone).toBe(true)
      expect(drawn.getAttribute('data-tone')).toBe(tone)
      expect(drawn.hasAttribute('role'), tone).toBe(false)
      expect(drawn.querySelector('.app-icon path')!.getAttribute('d'), tone).toBe(icons[tone])
      const region = page.querySelector(tone === 'danger' ? '.passing-said[role=alert]' : '.passing-said[role=status]')!
      expect(words(region)).toBe(`A ${tone} notice.`)
    }
    // Oldest first: the stack lays them out bottom up.
    expect(notices().map(one => one.getAttribute('data-tone'))).toEqual(['success', 'info', 'warning', 'danger'])
  })

  it('draws a busy notice with a spinner and no bar, and keeps it until it is changed', async () => {
    overlays()
    const handle = pass({ text: 'Undoing…', busy: true })
    await flush()
    const drawn = notice('Undoing…')!
    expect(drawn.querySelector('.loading-spinner')).not.toBeNull()
    // The close button's icon alone: the spinner stands in the tone's.
    expect(drawn.querySelectorAll('.app-icon')).toEqual([drawn.querySelector('.passing-close .app-icon')])
    expect(drawn.querySelector('.passing-life')).toBeNull()
    await fire(drawn, 'animationend')
    expect(notice('Undoing…')).not.toBeNull()
    handle.update({ tone: 'success', text: 'Moved back.', busy: false })
    await flush()
    // The same notice, its time started.
    expect(notices()).toEqual([drawn])
    expect(drawn.querySelector('.loading-spinner')).toBeNull()
    expect(drawn.querySelector('.passing-life')!.getAttribute('data-life')).toBe('short')
  })

  it('closes a notice when its own bar’s animation ends, and on no other animation’s end', async () => {
    overlays()
    pass({ text: 'Plain news.' })
    await flush()
    const drawn = notice('Plain news.')!
    const bar = drawn.querySelector('.passing-life')!
    expect(bar.getAttribute('data-life')).toBe('normal')
    expect(bar.getAttribute('aria-hidden')).toBe('true')
    // One bubbled up from something inside the bar, and the notice's own (its entrance).
    await fire(bar, 'animationend', { target: page.createElement('span') })
    await fire(drawn, 'animationend')
    expect(notice('Plain news.')).not.toBeNull()
    await fire(bar, 'animationend')
    expect(notice('Plain news.')).toBeNull()
  })

  it('starts a new bar at each change, so the time starts again', async () => {
    overlays()
    const handle = pass({ text: 'One.' })
    await flush()
    const first = notice('One.')!.querySelector('.passing-life')!
    handle.update({ text: 'Two.' })
    await flush()
    const second = notice('Two.')!.querySelector('.passing-life')!
    expect(second).not.toBe(first)
    expect(first.isConnected).toBe(false)
  })

  it('runs its action and closes it, and keeps a notice whose action throws', async () => {
    const one = overlays()
    const run = vi.fn()
    pass({ tone: 'success', text: 'Archived.', action: { label: 'Undo', run } })
    await flush()
    await click(notice('Archived.')!.querySelector('.passing-action'))
    expect(run).toHaveBeenCalledOnce()
    expect(notice('Archived.')).toBeNull()

    const caught: unknown[] = []
    one.app.config.errorHandler = error => { caught.push(error) }
    pass({ tone: 'success', text: 'Moved.', action: { label: 'Undo', run: () => { throw new Error('refused') } } })
    await flush()
    await click(notice('Moved.')!.querySelector('.passing-action'))
    expect(caught).toEqual([new Error('refused')])
    expect(notice('Moved.')).not.toBeNull()
  })

  it('names its close button in the page’s language, and closes the notice with it', async () => {
    overlays()
    locale.value = 'pt'
    pass({ text: 'Notícia.' })
    await flush()
    const close = notice('Notícia.')!.querySelector('.passing-close')!
    expect(close.getAttribute('aria-label')).toBe('Dispensar')
    locale.value = 'en'
    await flush()
    expect(close.getAttribute('aria-label')).toBe('Dismiss')
    await click(close)
    expect(notices()).toEqual([])
  })

  it('shows its words as text, never as HTML', async () => {
    overlays()
    pass({ title: '<b>x</b>', text: '<i>y</i>', detail: '<img src=z>' })
    await flush()
    const drawn = notices()[0]!
    expect(drawn.querySelector('.passing-title')!.textContent).toBe('<b>x</b>')
    expect(drawn.querySelector('.passing-detail')!.textContent).toBe('<img src=z>')
    expect(words(drawn.querySelector('.passing-body')!)).toBe('<b>x</b> <i>y</i> <img src=z>')
    expect(drawn.querySelectorAll('b, i, img')).toEqual([])
  })

  it('stops every notice’s time while the page is hidden', async () => {
    overlays()
    const html = page.documentElement
    expect(html.classList.contains('passing-paused')).toBe(false)
    setVisibility('hidden')
    await fire(page as unknown as FakeElement, 'visibilitychange')
    expect(html.classList.contains('passing-paused')).toBe(true)
    setVisibility('visible')
    await fire(page as unknown as FakeElement, 'visibilitychange')
    expect(html.classList.contains('passing-paused')).toBe(false)
  })

  it('is paused from its first frame when mounted in a hidden page, and leaves nothing behind once unmounted', async () => {
    setVisibility('hidden')
    const one = overlays()
    const html = page.documentElement
    expect(html.classList.contains('passing-paused')).toBe(true)
    one.unmount()
    mounted = []
    expect(html.classList.contains('passing-paused')).toBe(false)
    await fire(page as unknown as FakeElement, 'visibilitychange')
    expect(html.classList.contains('passing-paused')).toBe(false)
  })

  it('gives the focus to the page’s content when a pressed control that holds it goes with its notice', async () => {
    overlays()
    const content = page.createElement('main')
    content.id = 'console-content'
    page.body.appendChild(content)
    pass({ text: 'Archived.', action: { label: 'Undo', run: () => {} } })
    pass({ text: 'Sent.' })
    await flush()
    const undo = notice('Archived.')!.querySelector('.passing-action')!
    undo.focus()
    await click(undo)
    expect(page.activeElement).toBe(content)
    const close = notice('Sent.')!.querySelector('.passing-close')!
    close.focus()
    await click(close)
    expect(page.activeElement).toBe(content)

    // A press from elsewhere (a pointer that took no focus) leaves the focus where it is.
    const field = page.createElement('input')
    page.body.appendChild(field)
    field.focus()
    pass({ text: 'Again.' })
    await flush()
    await click(notice('Again.')!.querySelector('.passing-close'))
    expect(page.activeElement).toBe(field)
    field.remove()
  })

  it('is not drawn where the edition shows its notices its own way', async () => {
    const shown: string[] = []
    const own: PassingNotices = { show: notice => { shown.push(notice.text); return { update() {}, close() {} } }, clear() {} }
    configureEdition({ ...testEdition, passingNotices: own })
    overlays()
    pass({ text: 'Theirs.' })
    await flush()
    expect(page.querySelector('.passing-notices')).toBeNull()
    expect(shown).toEqual(['Theirs.'])
    // The page's own live region is still there.
    expect(page.querySelector('[role=status][aria-live=polite]')).not.toBeNull()
  })
})

describe('a notice raised while a modal dialog is open', () => {
  it('is said at once where every open dialog holds a live region, and again when its words change', async () => {
    const said = heard()
    const dialog = openDialog(true)
    const handle = pass({ text: 'A mailbox finished its first sync.' })
    await nextTick()
    expect(announcement.value).toBe('A mailbox finished its first sync.')
    await flush()
    expect(heardIn(dialog)).toEqual({ polite: 'A mailbox finished its first sync.', assertive: '' })
    handle.update({ busy: false })
    await nextTick()
    handle.update({ tone: 'success', text: 'Synced.' })
    await nextTick()
    expect(said).toEqual(['A mailbox finished its first sync.', 'Synced.'])
  })

  it('waits behind a dialog whose only live region is its own, which the core writes nothing to, and is said once it closes', async () => {
    overlays()
    const said = heard()
    const dialog = openDialog('own')
    pass({ text: 'A mailbox finished its first sync.' })
    await flush()
    expect(said).toEqual([])
    expect(words(dialog)).toBe('Saving…')
    await closeDialog(dialog)
    expect(said).toEqual(['A mailbox finished its first sync.'])
  })

  it('says an error assertively, as the stack would in its alert: at once inside a dialog that holds a live region, or once the dialogs that hold none have closed', async () => {
    const polite = heard()
    const assertive = heard(alertAnnouncement)
    const dialog = openDialog(true)
    const handle = pass({ text: 'Undoing…', busy: true })
    handle.update({ tone: 'danger', text: 'Could not undo.', busy: false, life: 'until-closed' })
    await flush()
    expect(polite).toEqual(['Undoing…'])
    expect(assertive).toEqual(['Could not undo.'])
    expect(heardIn(dialog)).toEqual({ polite: 'Undoing…', assertive: 'Could not undo.' })
    await closeDialog(dialog)
    // Behind one that holds none: each region gets its own words once it closes.
    const drawer = openDialog(false)
    pass({ tone: 'danger', text: 'Sending failed.' })
    pass({ tone: 'success', text: 'Sync requested.' })
    sayUnderModal('Moved back.', {}, 'success')
    await flush()
    expect(polite).toEqual(['Undoing…'])
    expect(assertive).toEqual(['Could not undo.'])
    await closeDialog(drawer)
    expect(polite).toEqual(['Undoing…', 'Sync requested. Moved back.'])
    expect(assertive).toEqual(['Could not undo.', 'Sending failed.'])
  })

  it('lets an error go from the assertive region ALERT_HOLD_MS after it was said, so no dialog opened later holds it', async () => {
    vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout'] })
    const dialog = openDialog(true)
    const handle = pass({ text: 'Undoing…', busy: true })
    handle.update({ tone: 'danger', text: 'Could not undo.', busy: false, life: 'until-closed' })
    await nextTick()
    expect(alertAnnouncement.value).toBe('Could not undo.')
    await closeDialog(dialog)
    vi.advanceTimersByTime(ALERT_HOLD_MS - 1)
    expect(alertAnnouncement.value).toBe('Could not undo.')
    vi.advanceTimersByTime(1)
    expect(alertAnnouncement.value).toBe('')
    expect(heardIn(openDialog(true)).assertive).toBe('')
    // A later error keeps its own time, whatever was said before it.
    announce('Sending failed.', { assertive: true })
    await nextTick()
    vi.advanceTimersByTime(ALERT_HOLD_MS - 1000)
    announce('Could not undo.', { assertive: true })
    await nextTick()
    vi.advanceTimersByTime(ALERT_HOLD_MS - 1)
    expect(alertAnnouncement.value).toBe('Could not undo.')
    vi.advanceTimersByTime(1)
    expect(alertAnnouncement.value).toBe('')
  })

  it('says nothing of a change to a notice that already went, by its close button or its time', async () => {
    overlays()
    const said = heard()
    const assertive = heard(alertAnnouncement)
    // Closed with the stack's own button, then changed under a dialog that hears.
    const closed = pass({ text: 'Undoing…', busy: true })
    await flush()
    await click(page.querySelector('.passing-stack .passing-close'))
    expect(notices()).toEqual([])
    const dialog = openDialog(true)
    expect(closed.update({ tone: 'danger', text: 'Could not undo.', busy: false })).toBe(false)
    await flush()
    expect(said).toEqual([])
    expect(assertive).toEqual([])
    await closeDialog(dialog)
    // Gone by its time, then changed under one that does not hear: nothing waits for it.
    const timed = pass({ text: 'Saved.' })
    await flush()
    await fire(page.querySelector('.passing-stack .passing-life'), 'animationend')
    expect(notices()).toEqual([])
    const drawer = openDialog(false)
    expect(timed.update({ text: 'Saved again.' })).toBe(false)
    await closeDialog(drawer)
    expect(said).toEqual([])
  })

  it('waits for the dialogs that hold none to close, and is said once, with its latest words', async () => {
    const said = heard()
    const first = openDialog(false)
    const second = openDialog(false)
    const handle = pass({ text: 'Undoing…', busy: true })
    await nextTick()
    handle.update({ tone: 'success', text: 'Moved back.', busy: false })
    await nextTick()
    expect(said).toEqual([])
    await closeDialog(first)
    expect(said).toEqual([])
    await closeDialog(second)
    expect(said).toEqual(['Moved back.'])
    await fire(second, 'close')
    expect(said).toEqual(['Moved back.'])
  })

  it('waits behind a dialog without a region even beside one with a region, and once it closes is said in the one left open', async () => {
    const said = heard()
    openDialog(true)
    const drawer = openDialog(false)
    pass({ text: 'Sync requested.' })
    pass({ text: 'Message sent.' })
    await nextTick()
    expect(said).toEqual([])
    await closeDialog(drawer)
    expect(said).toEqual(['Sync requested. Message sent.'])
  })

  it('says nothing of a notice closed while it waited', async () => {
    const said = heard()
    const drawer = openDialog(false)
    pass({ text: 'Message sent.' }).close()
    await closeDialog(drawer)
    expect(said).toEqual([])
  })

  it('is left to the stack when no dialog is open', async () => {
    overlays()
    const said = heard()
    pass({ text: 'Sync requested.' })
    await flush()
    expect(said).toEqual([])
    expect(words(page.querySelector('.passing-said[role=status]')!)).toBe('Sync requested.')
  })

  it('is left to a dialog that holds the edition’s own regions: said neither at once nor once it closes', async () => {
    // Without the field, the same dialog is one the core waits for, and says the notice once it has closed.
    const polite = heard()
    const assertive = heard(alertAnnouncement)
    const before = openDialog('edition')
    pass({ text: 'Sync requested.' })
    await flush()
    expect(polite).toEqual([])
    await closeDialog(before)
    expect(polite).toEqual(['Sync requested.'])
    // With it: the dialog says them, so the core says nothing, at once or once it closes, an error neither.
    editionSaysInDialogs()
    const drawer = openDialog('edition')
    const handle = pass({ text: 'Undoing…', busy: true })
    handle.update({ tone: 'danger', text: 'Could not undo.', busy: false, life: 'until-closed' })
    sayUnderModal('Moved back.', {}, 'success')
    await flush()
    expect(polite).toEqual(['Sync requested.'])
    expect(assertive).toEqual([])
    await closeDialog(drawer)
    await flush()
    expect(polite).toEqual(['Sync requested.'])
    expect(assertive).toEqual([])
  })

  it('still waits behind a dialog that holds none beside one that holds the edition’s, and is said at once in a LiveRegion beside it', async () => {
    editionSaysInDialogs()
    const said = heard()
    const drawer = openDialog('edition')
    const plain = openDialog(false)
    pass({ text: 'Sync requested.' })
    await nextTick()
    expect(said).toEqual([])
    // The edition's dialog closes first: the one that holds none is still open, so the words still wait.
    await closeDialog(drawer)
    expect(said).toEqual([])
    await closeDialog(plain)
    expect(said).toEqual(['Sync requested.'])
    // Beside a dialog that holds a LiveRegion, the core's rule for that one: said at once.
    const again = openDialog('edition')
    const dialog = openDialog(true)
    pass({ text: 'Message sent.' })
    await flush()
    expect(said).toEqual(['Sync requested.', 'Message sent.'])
    expect(heardIn(dialog).polite).toBe('Message sent.')
    await closeDialog(dialog)
    await closeDialog(again)
    expect(said).toEqual(['Sync requested.', 'Message sent.'])
    // One that holds none closing while the edition's stays open: the core's regions would not be heard under it, so nothing.
    const left = openDialog('edition')
    const shut = openDialog(false)
    pass({ text: 'Synced.' })
    await closeDialog(shut)
    await closeDialog(left)
    await flush()
    expect(said).toEqual(['Sync requested.', 'Message sent.'])
  })

  it('is said inside the core’s appearance dialog, which holds a live region of its own', async () => {
    mounted.push(mount(AppearanceMenu))
    await click(page.querySelector('.appearance-trigger'))
    const dialog = page.querySelector('dialog.appearance-dialog')!
    expect(dialog.open).toBe(true)
    pass({ tone: 'info', text: 'A mailbox finished its first sync.' })
    await flush()
    expect(heardIn(dialog)).toEqual({ polite: 'A mailbox finished its first sync.', assertive: '' })
  })
})

describe('a change of person', () => {
  it('takes every notice off the page, whoever shows them, and drops the words waiting for a dialog', async () => {
    const said = heard()
    const own: PassingNotices = { show: () => ({ update() {}, close() {} }), clear: vi.fn() }
    configureEdition({ ...testEdition, passingNotices: own })
    const drawer = openDialog(false)
    pass({ text: 'Sync requested.' })
    Object.assign(session, { phase: 'ready', user: ana })
    expect(own.clear).toHaveBeenCalledOnce()
    Object.assign(session, { phase: 'signed-out', user: null })
    expect(own.clear).toHaveBeenCalledTimes(2)
    await closeDialog(drawer)
    expect(said).toEqual([])
  })

  it('empties the core’s live regions, which hold the last person’s words, and drops what still waits for its tick', async () => {
    const dialog = openDialog(true)
    const handle = pass({ text: 'Undoing…', busy: true })
    handle.update({ tone: 'danger', text: 'Could not undo.', detail: 'Actions on your messages are off.', busy: false, life: 'until-closed' })
    await flush()
    expect(heardIn(dialog)).toEqual({ polite: 'Undoing…', assertive: 'Could not undo. Actions on your messages are off.' })
    await closeDialog(dialog)
    Object.assign(session, { phase: 'ready', user: ana })
    // Said just before the next person: written on the tick after, it would still be theirs to hear.
    announce('Sync requested.')
    announce('Sending failed.', { assertive: true })
    Object.assign(session, { phase: 'ready', user: { ...ana, id: 'usr_000000000000bbbb' } })
    await flush()
    expect(announcement.value).toBe('')
    expect(alertAnnouncement.value).toBe('')
    // A dialog opened afterwards holds nothing of it.
    expect(heardIn(openDialog(true))).toEqual({ polite: '', assertive: '' })
  })

  it('takes the core’s own off its stack', async () => {
    overlays()
    pass({ text: 'Sync requested.', busy: true })
    await flush()
    expect(notices()).toHaveLength(1)
    Object.assign(session, { phase: 'ready', user: ana })
    await flush()
    expect(notices()).toEqual([])
  })
})
