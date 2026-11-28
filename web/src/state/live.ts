// Live updates: the event stream, kept open while the console is.
//
// The stream carries the journal's events for the mailboxes the person may
// read in the workspace the console shows (?workspace=; the server decides
// which, with access as it stands when each event is delivered), and is
// opened again for another workspace when the console shows one. When read
// access to a mailbox comes or goes, the server says so (`event: access`) and
// the list is read again, with what was read of the team shown (its people
// and who holds what, state/team.ts). A stream narrowed to a workspace the person is no
// longer in ends with not_found: their workspaces are read again, and the
// console shows another. The console does not rebuild its state from events:
// an event says "this account changed", and the account is read again, at
// most once a second per account, so whatever the events said and whatever
// arrived out of order, the card shows what the server holds. A folder list
// read from the index is read again the same way. When the person is given a
// notice (a mailbox they read removed, a team mailbox's sync turned off), the
// server says so (`event: notice`, which carries nothing) and their notices
// are read again (state/notices.ts). An edition hears every
// event too (onLiveEvent), and that events were lost (onLiveLagged): an
// edition that shows messages patches the row a message event names, or
// hands a send's outcome to whatever waits for it.
//
// Reconnection is the console's own: after the server ends the stream, or the
// network drops it, the next attempt sends Last-Event-ID — kept in memory,
// never stored — and the server replays what was missed. Failures back off
// (1 s doubling to 30 s, with jitter, or longer when a rate limit's
// Retry-After asks for it). A refused credential is never retried:
// authorized() ends the session, and with it this loop; only a token replaced
// in the meantime (a password change) reconnects, with the new token.

import { watch } from 'vue'
import { ApiError } from '../api/http'
import { readEventStream, type StreamMessage } from '../api/events'
import { isServerEvent, type ServerEvent, type eventTypes } from '../api/types'
import { t } from '../ui/i18n'
import { pass } from '../ui/passing'
import { accounts, loadAccounts, nudge, refreshAccount, refreshRemoved, reloadIndexedFolders } from './accounts'
import { setStream } from './connection'
import { noticesChanged } from './notices'
import { authorized, identity, session } from './session'
import { loadStorage, storage } from './storage'
import { refreshTeam } from './team'
import { loadWorkspaces, workspaces } from './workspaces'

export const RETRY_BASE_MS = 1_000
export const RETRY_MAX_MS = 30_000
/** A stream that lasted this long, or delivered anything, was healthy: the next failure starts the backoff over. */
export const HEALTHY_MS = 5_000
/** At most one read of an account per this interval, however many events name it. */
export const ACCOUNT_REFRESH_MS = 1_000
/** And of a folder list read from the index. */
export const FOLDERS_REFRESH_MS = 3_000
/** At most one read of the list (and of storage) per this interval, however many access changes arrive. */
export const ACCESS_REFRESH_MS = 1_000

/** What the server says when read access to a mailbox came or went: the stream follows it from then on. */
export interface AccessChange { account_id: string; read: boolean }

/** A seam for tests: the jitter. */
export const timing = { random: Math.random }

/** An event type of the journal (internal/events). */
export type EventType = typeof eventTypes[number]

const eventHandlers = new Map<string, Set<(event: ServerEvent) => void>>()
const laggedHandlers = new Set<() => void>()
const accessHandlers = new Set<(change: AccessChange) => void>()

/**
 * Hears every event of this type, after the core has scheduled its own
 * reads. A handler runs in the stream's loop: it only changes state, and
 * leaves any request to a timer or a promise of its own. Returns what stops
 * hearing.
 */
export function onLiveEvent(type: EventType, handler: (event: ServerEvent) => void): () => void {
  const handlers = eventHandlers.get(type) ?? new Set()
  handlers.add(handler)
  eventHandlers.set(type, handlers)
  return () => { handlers.delete(handler) }
}

/** Hears that events were lost (the server pruned past the cursor): what the page shows may be stale. */
export function onLiveLagged(handler: () => void): () => void {
  laggedHandlers.add(handler)
  return () => { laggedHandlers.delete(handler) }
}

/**
 * Hears that the person may now read a mailbox, or no longer may: what an
 * edition shows of one that went must go with it. The core reads the list
 * again either way.
 */
export function onLiveAccess(handler: (change: AccessChange) => void): () => void {
  accessHandlers.add(handler)
  return () => { accessHandlers.delete(handler) }
}

let generation = 0
let controller: AbortController | null = null
/** The last event id received, for Last-Event-ID. Memory only: a reload starts from now. */
let cursor = ''
let wake: (() => void) | null = null
/** The workspace the stream running now was opened for. */
let streaming = ''
const accountTimers = new Map<string, ReturnType<typeof setTimeout>>()
const folderTimers = new Map<string, ReturnType<typeof setTimeout>>()
let accessTimer: ReturnType<typeof setTimeout> | undefined

// Another person's stream must not resume from this one's cursor.
watch(identity, () => stopLive({ forget: true }), { flush: 'sync' })

// Another workspace shown: its stream starts from now, as the list it goes
// with is read whole; resuming the old one's cursor would replay what that
// list already holds.
watch(() => workspaces.currentID, id => {
  if (!controller || id === streaming) return
  stopLive({ forget: true })
  startLive()
})

/** The Last-Event-ID the next connection sends. */
export function lastEventID(): string {
  return cursor
}

/** Starts the stream, unless it is already running. */
export function startLive(): void {
  if (controller) return
  const run = ++generation
  controller = new AbortController()
  void loop(run, controller.signal)
}

/**
 * Stops the stream and forgets its cursor when the person changes. The same
 * person's cursor survives a stop, so a console shown again resumes where it
 * left off.
 */
export function stopLive(options: { forget?: boolean } = {}): void {
  generation++
  controller?.abort()
  controller = null
  wake?.()
  for (const timer of [...accountTimers.values(), ...folderTimers.values()]) clearTimeout(timer)
  accountTimers.clear()
  folderTimers.clear()
  clearTimeout(accessTimer)
  accessTimer = undefined
  if (options.forget) cursor = ''
  setStream('off')
}

/** Cuts a pending reconnection short: the network came back, the page became visible. */
export function wakeLive(): void {
  wake?.()
}

function backoff(attempt: number): number {
  const ceiling = Math.min(RETRY_MAX_MS, RETRY_BASE_MS * 2 ** Math.min(attempt, 10))
  return Math.round(ceiling * (0.5 + timing.random() / 2))
}

function pause(ms: number, run: number): Promise<boolean> {
  return new Promise(resolve => {
    const done = () => { clearTimeout(timer); wake = null; resolve(run === generation) }
    const timer = setTimeout(done, ms)
    wake = done
  })
}

async function loop(run: number, signal: AbortSignal): Promise<void> {
  let attempt = 0
  let refusals = 0
  while (run === generation) {
    setStream('connecting')
    let opened = 0
    let delivered = false
    /** A rate limit's Retry-After: the next attempt waits at least this long. */
    let asked = 0
    const workspace = workspaces.currentID
    streaming = workspace
    try {
      await authorized(token => readEventStream({
        token, lastEventID: cursor, signal, workspace,
        onOpen: () => { opened = Date.now(); setStream('open') },
        onMessage: message => { delivered = true; receive(message) },
      }))
      // The server ended the stream, as a restart does; resume from the cursor.
    } catch (error) {
      if (run !== generation) return
      const code = error instanceof ApiError ? error.code : 'internal'
      if (code === 'aborted') return
      if (code === 'unauthorized') {
        // authorized() has already ended the session if this was its token.
        // Still signed in means the token was replaced while the stream was
        // open; reconnect with the new one, but not forever.
        if (session.phase !== 'ready' || ++refusals > 2) { setStream('stopped'); return }
        continue
      }
      // A credential that may not read events will not start to: stop.
      if (code === 'not_authorized') { setStream('stopped'); return }
      // A cursor the server will not take is dropped; the next stream starts from now.
      if (code === 'bad_request') { cursor = ''; void loadAccounts() }
      // The workspace it was narrowed to is no longer the person's: reading
      // their workspaces again shows another, which opens its own stream.
      if (code === 'not_found' && workspace) void loadWorkspaces()
      if (code === 'rate_limited' && error instanceof ApiError) asked = Math.min(RETRY_MAX_MS * 10, (error.retryAfter ?? 0) * 1000)
    }
    if (run !== generation) return
    refusals = 0
    if (delivered || (opened && Date.now() - opened >= HEALTHY_MS)) attempt = 0
    const delay = Math.max(backoff(attempt++), asked)
    setStream('retrying')
    if (!await pause(delay, run)) return
  }
}

function receive(message: StreamMessage): void {
  if (message.event === 'access') {
    let change: unknown
    try { change = JSON.parse(message.data) } catch { return }
    if (!isAccessChange(change)) return
    // Its folders, read from an index the person may no longer read, go now;
    // the list says the rest once it is read again.
    if (!change.read) delete accounts.folders[change.account_id]
    scheduleAccess()
    for (const handler of accessHandlers) handler(change)
    return
  }
  if (message.event === 'notice') {
    // Given a notice: which one is the notices' own to read.
    noticesChanged()
    return
  }
  if (message.event === 'lagged') {
    // Events after the cursor were pruned: what the page shows may be
    // missing changes no event will bring back. Read it all again.
    void loadAccounts()
    for (const id of Object.keys(accounts.folders)) scheduleFolders(id)
    for (const handler of laggedHandlers) handler()
    return
  }
  let event: unknown
  try { event = JSON.parse(message.data) } catch { return }
  if (!isServerEvent(event)) return
  if (/^\d+$/.test(message.lastEventID)) cursor = message.lastEventID
  const id = event.account_id
  switch (event.type) {
    case 'account.state':
      // Ends a wait for an authorization at once, instead of at its next poll.
      nudge(id)
      scheduleAccount(id)
      break
    case 'folder.changed':
    case 'message.new':
    case 'message.moved':
    case 'message.deleted':
    case 'message.flags':
      scheduleAccount(id)
      scheduleFolders(id)
      break
    case 'send.finished':
      // A send settled: the account did not change, and whoever waits for it hears below.
      break
    default:
      scheduleAccount(id)
  }
  for (const handler of eventHandlers.get(event.type) ?? []) handler(event)
}

function isAccessChange(value: unknown): value is AccessChange {
  if (typeof value !== 'object' || value === null) return false
  const change = value as Record<string, unknown>
  return typeof change.account_id === 'string' && change.account_id.length > 0 && change.account_id.length <= 64 && typeof change.read === 'boolean'
}

/**
 * Reads the list again, storage if it was read, what was read of the team
 * shown (a mailbox removed leaves its directory, and keeps protecting its
 * last reader until it is deleted for good), the workspace's removed
 * mailboxes and the person's notices if they were read (a mailbox removed or
 * recovered elsewhere), once however many access changes arrive together.
 */
function scheduleAccess(): void {
  if (accessTimer) return
  const run = generation
  accessTimer = setTimeout(() => {
    accessTimer = undefined
    if (run !== generation) return
    void loadAccounts()
    if (storage.loaded) void loadStorage()
    refreshTeam()
    refreshRemoved()
    noticesChanged()
  }, ACCESS_REFRESH_MS)
}

function scheduleAccount(id: string): void {
  if (accountTimers.has(id)) return
  const run = generation
  accountTimers.set(id, setTimeout(() => {
    accountTimers.delete(id)
    if (run === generation) void refresh(id)
  }, ACCOUNT_REFRESH_MS))
}

function scheduleFolders(id: string): void {
  if (folderTimers.has(id) || !accounts.folders[id]?.loaded) return
  const run = generation
  folderTimers.set(id, setTimeout(() => {
    folderTimers.delete(id)
    if (run === generation) void reloadIndexedFolders(id)
  }, FOLDERS_REFRESH_MS))
}

/**
 * Reads the account again, and says so when its first sync has just finished:
 * plain news in a passing notice, which names no address (the mailbox's card
 * says which one is live).
 */
async function refresh(id: string): Promise<void> {
  const before = accounts.list.find(item => item.id === id)?.sync.state
  const after = await refreshAccount(id)
  if (before === 'initial' && after?.sync.state === 'live') pass({ tone: 'info', text: t('A mailbox finished its first sync.') })
}
