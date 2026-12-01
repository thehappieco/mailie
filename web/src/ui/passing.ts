// Passing notices: a short line over the page that says what just happened
// and goes by itself. The core raises them through pass(). An edition may
// show them its own way (Edition.passingNotices); otherwise the core's own
// stack shows them (components/PassingNotices.vue, drawn by AppOverlays).
// Nothing here imports from state/: state/session.ts clears the notices at a
// change of person (clearPassing).
//
// A notice is news about something the person just did or asked for, or plain
// news: never the only place a lasting state is said (that stays inline), never
// a decision or anything to copy (a dialog), and never an address, a code, a
// secret or a server's words.
//
// The core's own stack behaves as every edition's must: four tones, each with
// its own time, which runs as a CSS animation (the life bar's) and stops under
// a mouse, with the focus inside and while the page is hidden; one stack, the
// notices in the order they came up; and two live regions, present from the
// start, that each notice is said through when it comes up and whenever its
// words or its tone change: an alert for an error, a status otherwise.
//
// A modal dialog makes everything outside it inert, a stack beside the root
// and its live regions included. The core raises no notice from inside one,
// and an act that closes one raises its notice once it has closed; news that
// comes while one is open is also said through the core's own live regions
// (sayUnderModal, below), an error through their assertive one, unless the
// dialog says the installed notices itself (PassingNotices.saidInDialogs).
import { computed, shallowRef, type ComputedRef } from 'vue'
import { announce, clearAnnouncements } from './announce'

export const PASSING_TONES = ['success', 'info', 'warning', 'danger'] as const
export type PassingTone = (typeof PASSING_TONES)[number]
/** short 4 s, normal 6 s, long 10 s, or until closed. A tone's own: success short, info normal, warning and danger long. */
export const PASSING_LIVES = ['short', 'normal', 'long', 'until-closed'] as const
export type PassingLife = (typeof PASSING_LIVES)[number]

/** Each tone's own time when a notice names none: good news goes soonest, an error stays longest. */
export const TONE_LIFE: Readonly<Record<PassingTone, PassingLife>> = Object.freeze({
  success: 'short',
  info: 'normal',
  warning: 'long',
  danger: 'long',
})

/** How many notices the core's own stack keeps up: a new one first closes the oldest that is not busy. */
export const PASSING_PLACES = 4

/** A notice's one action, such as Undo: pressing it runs it, then closes the notice (one whose run throws stays). */
export interface PassingAction { readonly label: string; readonly run: () => void }

export interface PassingNotice {
  /** info when left out. */
  readonly tone?: PassingTone
  /** A few words in bold before the text; empty is none. */
  readonly title?: string
  /** Shown as text, never parsed as HTML. Never an address, a code, a secret or a server's words. */
  readonly text: string
  /** A sentence after the text; empty is none. */
  readonly detail?: string
  /** The tone's own when left out; until changed while busy. */
  readonly life?: PassingLife
  /** A spinner: the thing still goes on, so the notice stays until it is updated. */
  readonly busy?: boolean
  readonly action?: PassingAction
}

export interface PassingHandle {
  /**
   * Merges next into what the notice says; its time starts again; nothing once it is closed. It
   * answers whether the notice was still up, where the notices installed can tell (the core's own
   * always do; false once its time ran out or the person closed it); nothing where they cannot.
   */
  update(next: Partial<PassingNotice>): boolean | void
  close(): void
}

export interface PassingNotices {
  show(notice: PassingNotice): PassingHandle
  /** Takes every notice it showed off the page: a change of person. */
  clear(): void
  /**
   * A selector for the live regions an open modal dialog may hold that say these notices themselves
   * (an edition's own, drawn inside dialogs that are not the core's). A dialog holding one is never
   * waited for, and while every open dialog holds one the core says nothing under them: they said
   * it. Unset: no dialog does.
   */
  readonly saidInDialogs?: string
}

/** A notice's words as one line: its title, text and detail. */
export function passingWords(notice: Pick<PassingNotice, 'title' | 'text' | 'detail'>): string {
  return [notice.title, notice.text, notice.detail].filter(words => words !== undefined && words !== '').join(' ').replace(/\s+/g, ' ').trim()
}

function toneOf(notice: Pick<PassingNotice, 'tone'>): PassingTone {
  return (PASSING_TONES as readonly unknown[]).includes(notice.tone) ? notice.tone! : 'info'
}

// --- The core's own notices, which components/PassingNotices.vue draws. ---

/** One notice of the core's own stack. restart changes each time its time starts again (a new life bar). */
export interface PassingEntry {
  readonly id: number
  readonly restart: number
  readonly tone: PassingTone
  readonly title?: string
  readonly text: string
  readonly detail?: string
  readonly life: PassingLife
  readonly busy: boolean
  readonly action?: PassingAction
}

/** What a live region says; n changes with each announcement, so the same words are said again. */
export interface PassingSaid { readonly n: number; readonly text: string }

const entries = shallowRef<readonly PassingEntry[]>([])
const said = shallowRef<{ readonly status: PassingSaid; readonly alert: PassingSaid }>({ status: { n: 0, text: '' }, alert: { n: 0, text: '' } })
let lastID = 0

/** The core's own notices, oldest first: what its stack draws. */
export const passingEntries: ComputedRef<readonly PassingEntry[]> = computed(() => entries.value)
/** What the stack's two live regions say now: an error in the alert, anything else in the status. */
export const passingSaid: ComputedRef<{ readonly status: PassingSaid; readonly alert: PassingSaid }> = computed(() => said.value)

function sayInStack(tone: PassingTone, words: string): void {
  if (words === '') return
  const region = tone === 'danger' ? 'alert' : 'status'
  said.value = { ...said.value, [region]: { n: said.value[region].n + 1, text: words } }
}

function entryOf(id: number, restart: number, notice: PassingNotice): PassingEntry {
  const tone = toneOf(notice)
  const busy = notice.busy === true
  return {
    id, restart, tone,
    ...notice.title ? { title: notice.title } : {},
    text: notice.text,
    ...notice.detail ? { detail: notice.detail } : {},
    life: busy ? 'until-closed' : notice.life ?? TONE_LIFE[tone],
    busy,
    ...notice.action ? { action: notice.action } : {},
  }
}

/** Adds entry, or changes it in place when it is up, and says it when it is new or its words or its tone changed. */
function put(entry: PassingEntry): void {
  const before = entries.value.find(one => one.id === entry.id)
  entries.value = before ? entries.value.map(one => one.id === entry.id ? entry : one) : [...entries.value, entry]
  const words = passingWords(entry)
  if (!before || words !== passingWords(before) || entry.tone !== before.tone) sayInStack(entry.tone, words)
}

/** Takes the core's notice id off its stack. Nothing if it went already. */
export function dropPassing(id: number): void {
  if (entries.value.some(entry => entry.id === id)) entries.value = entries.value.filter(entry => entry.id !== id)
}

/** The core's own (above), installed unless an edition brings its own. */
export const corePassing: PassingNotices = {
  show(notice) {
    const id = ++lastID
    let current = notice
    let restart = 0
    if (entries.value.length >= PASSING_PLACES) {
      const oldest = entries.value.find(entry => !entry.busy)
      if (oldest) dropPassing(oldest.id)
    }
    put(entryOf(id, restart, current))
    return {
      update(next) {
        if (!entries.value.some(entry => entry.id === id)) return false
        current = { ...current, ...next }
        put(entryOf(id, ++restart, current))
        return true
      },
      close: () => dropPassing(id),
    }
  },
  clear() { entries.value = [] },
}

// --- The seam. ---

const installed = shallowRef<PassingNotices>(corePassing)

/** Installs value (null: the core's own) and returns the one before. Only edition.ts calls it. */
export function setPassingNotices(value: PassingNotices | null): PassingNotices {
  const before = installed.value
  installed.value = value ?? corePassing
  return before
}

/** Whether the core's own stack is the one installed: AppOverlays draws it only then. */
export const corePassingShown: ComputedRef<boolean> = computed(() => installed.value === corePassing)

/** Raises a notice through the installed notices. The core's call sites use it, and so may an edition's. */
export function pass(notice: PassingNotice): PassingHandle {
  const handle = installed.value.show(notice)
  // Which notice the words waiting for a dialog to close are: only its latest wait.
  const own = {}
  let current = notice
  // Closed here, or gone by itself (its time, its close button) as the notices installed answer it.
  let closed = false
  sayUnderModal(passingWords(notice), own, toneOf(notice))
  return {
    update(next) {
      const up = handle.update(next)
      if (up === false && !closed) {
        closed = true
        waiting.delete(own)
      }
      if (closed) return false
      const before = current
      current = { ...current, ...next }
      const words = passingWords(current)
      if (words !== passingWords(before) || toneOf(current) !== toneOf(before)) sayUnderModal(words, own, toneOf(current))
      return up
    },
    close() {
      closed = true
      waiting.delete(own)
      handle.close()
    },
  }
}

/**
 * Takes every notice off the page, drops the words waiting to be said and empties the core's live
 * regions, which would otherwise still hold the last person's words. Only state/session.ts calls
 * it, at a change of person.
 */
export function clearPassing(): void {
  waiting.clear()
  clearAnnouncements()
  installed.value.clear()
}

// --- Under a modal dialog. ---

/** What waits for the dialogs that hold no LiveRegion to close, by the notice it is (only its latest words, with its tone). */
const waiting = new Map<object, { readonly words: string; readonly tone: PassingTone }>()
/** The dialogs a close is waited for. */
const watched = new Set<Element>()

/**
 * A region announce() writes, the core's LiveRegion's mark: only one of those hears what is said
 * here (another live region of a dialog's own is written by nothing of the core's).
 */
const CORE_REGION = '[data-live-region]'

function openDialogs(): Element[] {
  return [...document.querySelectorAll('dialog[open]')]
}

/** The open dialogs that do not say the installed notices themselves (saidInDialogs): the core says what they would not. */
function dialogsToSay(): Element[] {
  const own = installed.value.saidInDialogs
  return own ? openDialogs().filter(dialog => !dialog.querySelector(own)) : openDialogs()
}

/** Of those, the ones that hold no LiveRegion: the words said in the page's region are not heard while one is open. */
function silentDialogs(dialogs: readonly Element[]): Element[] {
  return dialogs.filter(dialog => !dialog.querySelector(CORE_REGION))
}

function waitForClose(dialog: Element): void {
  if (watched.has(dialog)) return
  watched.add(dialog)
  const closed = () => {
    dialog.removeEventListener('close', closed)
    watched.delete(dialog)
    release()
  }
  dialog.addEventListener('close', closed)
}

/** Says words in the core's regions: an error in the assertive one, anything else in the polite one. */
function sayInPage(words: string, tone: PassingTone): void {
  announce(words, { assertive: tone === 'danger' })
}

/**
 * Says what waits once no open dialog holds it back: every notice's latest words, in order, as one
 * line per region. Where the dialogs left open all say the notices themselves, nothing: the core's
 * regions would not be heard under them.
 */
function release(): void {
  if (!waiting.size) return
  const toSay = dialogsToSay()
  const silent = silentDialogs(toSay)
  if (silent.length) { silent.forEach(waitForClose); return }
  const said = [...waiting.values()]
  waiting.clear()
  if (!toSay.length && openDialogs().length) return
  const polite = said.filter(one => one.tone !== 'danger').map(one => one.words).join(' ')
  const assertive = said.filter(one => one.tone === 'danger').map(one => one.words).join(' ')
  if (polite) sayInPage(polite, 'info')
  if (assertive) sayInPage(assertive, 'danger')
}

/**
 * Says words through the core's live regions while a modal dialog makes the stack inert: at once
 * where every open dialog holds a LiveRegion, else once those that hold none have closed; an error
 * (tone danger) in their assertive region, as the stack would in its alert, anything else in
 * their polite one. A dialog that says the installed notices itself (saidInDialogs) is left out:
 * never waited for, and where every open dialog is one, nothing is said here. Nothing when no
 * dialog is open (the stack says it), and nothing without a document. pass() calls it; so does an
 * edition's own notice component. notice names the notice the words are, so that only its latest
 * words wait: the same object at every call for one notice (any object; pass() keeps one per
 * notice). Left out, the words are a notice of their own.
 */
export function sayUnderModal(words: string, notice: object = {}, tone: PassingTone = 'info'): void {
  if (typeof document === 'undefined' || words === '') return
  if (!openDialogs().length) return
  const toSay = dialogsToSay()
  if (!toSay.length) {
    waiting.delete(notice)
    return
  }
  const silent = silentDialogs(toSay)
  if (!silent.length) {
    waiting.delete(notice)
    sayInPage(words, toneOf({ tone }))
    return
  }
  waiting.set(notice, { words, tone: toneOf({ tone }) })
  silent.forEach(waitForClose)
}
