// The mailboxes the signed-in person sees in the workspace the console shows
// (state/workspaces.ts), and connecting new ones.
//
// Everything here resets when the person changes: a sign-out, a different
// sign-in; and the list, when the console shows another workspace. Every
// async step captures a generation first and drops its result if the
// generation moved on, so a slow reply for one person, or one workspace, can
// never be drawn in front of the next.
//
// Connecting is a conversation with a provider, so it has phases rather than a
// result: starting → (redirecting | waiting) → done | failed. Waiting means
// asking for the account until it leaves pending_auth or the flow's window
// closes: every 3 s, or, while the event stream is open (state/live.ts), as
// soon as an account.state event names it, with a slow poll kept only as a
// safety net. The request that creates a mailbox carries its first key
// (docs/key-scheme.md section 12.11), made and sealed to the person here on
// every attempt, after a fresh step-up (state/stepUp.ts); resuming an
// abandoned link sends none, since the mailbox has the one its link wrote.
//
// A Gmail or Microsoft mailbox is linked at the provider where the server
// offers the web flow (docs/console.md, "Linking at the provider"): no
// address is typed, the person chooses the account on the provider's page,
// and the provider names its address. The start sends no address and no key
// and stores no mailbox, after a step-up with five minutes to spare for the
// provider's page; the return, posted as a consent's is, carries the
// mailbox's first key, made then, after a step-up still fresh enough for the
// server's own checks, asked before the return is taken from the tab. A
// return refused, or unanswered, is followed by asking the link how it
// ended, every 2 s while it is finishing; one the server asked to wait for
// while it took nothing is posted again, once. A tab that cannot keep the
// start until the return (a browser that refuses site storage) links
// nothing at the provider, and asks for the address instead. The start goes
// into the workspace shown, always named, and carries no name and no team
// agreement: a mailbox this tab connected is its arrival, which asks for
// both once it is connected (components/NewMailbox.vue). An edition that
// keeps something of its own across the provider's trip says so
// (keepWithProviderTrip), and reads how the last return ended (lastReturn).
// A page the browser restores from its back/forward cache while it was
// leaving for the provider shows itself again: a link's start back where it
// began, an attempt that made or resumes a mailbox failed as one that came
// back, its mailbox kept for Try again or Close.
//
// Removing a mailbox keeps it 30 days, recoverable by its workspace's owners
// (docs/workspaces.md, "Removed mailboxes"), or, for one that never
// connected, deletes it at once: the answer says which, and the notice says
// it. The workspace's owners see its removed mailboxes in a list of their own
// (removed, below), read for the workspace shown, from which they recover
// one or delete it for good.

import { reactive, shallowRef, watch } from 'vue'
import * as api from '../api/accounts'
import { ApiError } from '../api/http'
import { listProviders } from '../api/providers'
import { MAILBOX_PASSWORD_MAX_BYTES, neverConnected, type Account, type AccountState, type AccountSync, type AddAccountRequest, type AddAccountResult, type AuthFlow, type Folder, type Link, type LinkRequest, type Provider, type ProviderID, type RemovedMailbox } from '../api/types'
import { CeremonyError } from '../crypto/errors'
import { linkKey } from '../crypto/mailbox'
import { announce } from '../ui/announce'
import { t } from '../ui/i18n'
import { noticeText } from '../ui/notices'
import { pass } from '../ui/passing'
import { REASON_EXPIRED, type LinkFacts, type ReasonFacts } from '../ui/reasons'
import { server } from './connection'
import { failure, type Failure, type Operation } from './failure'
import { requireAccountKeyHere } from './grants'
import {
  canKeepOAuthStart, FLOW_LIFETIME_MS, isLinkStart, oauthStartRef, peekOAuthReturn, peekOAuthStart, rememberOAuthStart, routableOAuthStart, takeOAuthReturn,
  takeOAuthStart, type ConsentStart, type LinkStart, type OAuthReturn, type OAuthStart, type OAuthStartInput, type OAuthStartRef,
} from './oauthReturn'
import { authorized, identity } from './session'
import { StepUpCancelled, withStepUp } from './stepUp'
import { loadWorkspaces, selectWorkspace, settleWorkspace, workspaces, workspaceVanished, WorkspacesUnknown } from './workspaces'

export const POLL_INTERVAL_MS = 3_000
/** While the event stream is open, account.state events end the wait; this poll only covers one that went missing. */
export const STREAM_POLL_INTERVAL_MS = 15_000

export interface FolderView { loading: boolean; loaded: boolean; list: Folder[]; failure: Failure | null }

/** The state a recovered mailbox's sync came back in. */
export type RecoveredSync = 'paused' | 'held' | 'off'

export type Notice =
  /** syncing: the new mailbox starts syncing at once, under its person's agreement or its team's. */
  | { kind: 'connected'; email: string; syncing: boolean }
  /**
   * keptUntil: kept until then (unix seconds), recoverable by the workspace's
   * owners; absent, deleted at once (one that never connected, or a server
   * that keeps nothing), or gone already.
   */
  | { kind: 'removed'; email: string; keptUntil?: number }
  /**
   * A removed mailbox recovered by its owner, its sync paused until it is
   * resumed, off while its consent is off, or held by the server's
   * operator's turn-off: sync says which, as the recovered account does.
   */
  | { kind: 'recovered'; email: string; sync: RecoveredSync }
  /** A removed mailbox deleted for good by its owner. */
  | { kind: 'purged'; email: string }
  | { kind: 'failed'; email: string; failure: Failure }

interface AccountsState {
  list: Account[]
  /** The workspace the list was read for; empty for every workspace (a server without them). */
  workspace: string
  loaded: boolean
  loading: boolean
  failure: Failure | null
  providers: Provider[]
  providersLoaded: boolean
  providersFailure: Failure | null
  /** The one message at the top of the accounts section: a connection finished, failed, or an account went. */
  notice: Notice | null
  /** The account whose sheet is open, by id; the sheet reads the live row from the list. */
  detailID: string
  removing: boolean
  removeFailure: Failure | null
  folders: Record<string, FolderView>
}

/**
 * The removed mailboxes of the workspace shown, which only its owners list
 * (the server refuses everyone else), and what was last done to one of them.
 */
interface RemovedState {
  list: RemovedMailbox[]
  /** The workspace the list was read for. */
  workspace: string
  loaded: boolean
  loading: boolean
  failure: Failure | null
  /** The removed mailbox a recovery or a deletion for good is under way for. */
  busy: string
  /** What the last recovery or deletion failed with, for the mailbox it was. */
  problem: { id: string; failure: Failure } | null
}

export type ConnectPhase = 'idle' | 'starting' | 'redirecting' | 'waiting' | 'done' | 'failed'

export interface ConnectState {
  phase: ConnectPhase
  provider: ProviderID | ''
  email: string
  accountID: string
  /**
   * This attempt created the account: abandoning it before it connected
   * removes the account again, and once it connected the form asks for its
   * nickname and a team's agreement to sync it (NewMailbox), which a resumed
   * authorization never does.
   */
  created: boolean
  flow: AuthFlow['flow'] | ''
  /** The provider page, for a flow the person opens themselves (loopback). Always https. */
  authURL: string
  userCode: string
  verificationURI: string
  /** Unix seconds when the provider flow stops being accepted. */
  expiresAt: number
  failure: Failure | null
}

const freshAccounts = (): AccountsState => ({
  list: [], workspace: '', loaded: false, loading: false, failure: null,
  providers: [], providersLoaded: false, providersFailure: null,
  notice: null, detailID: '', removing: false, removeFailure: null, folders: {},
})
const freshRemoved = (): RemovedState => ({ list: [], workspace: '', loaded: false, loading: false, failure: null, busy: '', problem: null })
const freshConnect = (): ConnectState => ({
  phase: 'idle', provider: '', email: '', accountID: '', created: false, flow: '',
  authURL: '', userCode: '', verificationURI: '', expiresAt: 0, failure: null,
})

export const accounts = reactive<AccountsState>(freshAccounts())
export const connect = reactive<ConnectState>(freshConnect())
export const removed = reactive<RemovedState>(freshRemoved())

/**
 * A mailbox this tab just connected, by its id: a link at the provider's
 * return that connected it, or a consent's return for a mailbox the attempt
 * that left created. The accounts section draws it with what comes after a
 * link (components/NewMailbox.vue) until it is done with (dismissArrival);
 * it goes with the person.
 */
export const arrival = reactive<{ accountID: string }>({ accountID: '' })

/**
 * Done with the mailbox this tab just connected: its card goes, and so does
 * the notice that said it connected, which the card stood for while it was
 * drawn: shown after it, it would repeat the card, or say sync is off just
 * after the card turned it on.
 */
export function dismissArrival(): void {
  arrival.accountID = ''
  if (accounts.notice?.kind === 'connected') accounts.notice = null
}

/**
 * How the last provider return this tab finished ended, for an edition's
 * page to say: the start it was (by its id, as oauthStartRef named it when
 * the return was taken, a trip past its ten minutes included; null when the
 * tab kept none), whether that attempt created its mailbox, and the mailbox
 * connected, or the failure and the address it named. It goes with the
 * person.
 */
export type ProviderReturn =
  | { start: OAuthStartRef | null; created: boolean; outcome: 'connected'; account: Account }
  | { start: OAuthStartRef | null; created: boolean; outcome: 'failed'; email: string; failure: Failure }
export const lastReturn = shallowRef<ProviderReturn | null>(null)

/** What an edition keeps with a provider's trip, once the core kept its start: false when it could not, and nothing leaves. */
export type TripKeeper = (start: OAuthStart) => boolean
let tripKeeper: TripKeeper | null = null

/**
 * Registers what an edition keeps with each trip to the provider this tab
 * starts: called with the start right after the core kept it, before the
 * page leaves; when it answers false, the start is taken back and the
 * attempt fails (storage_refused) without leaving. One at a time; the
 * function returned unregisters it. Without one, nothing changes.
 */
export function keepWithProviderTrip(keep: TripKeeper): () => void {
  tripKeeper = keep
  return () => { if (tripKeeper === keep) tripKeeper = null }
}

/**
 * Keeps a start for the trip, the core's and the edition's: false when
 * either could not, the start taken back.
 */
function keepStart(start: OAuthStartInput): boolean {
  if (!rememberOAuthStart(start)) return false
  if (!tripKeeper) return true
  const kept = peekOAuthStart()
  if (kept && tripKeeper(kept)) return true
  takeOAuthStart()
  return false
}

/**
 * A page that left for the provider and that the browser shows again from
 * its back/forward cache (the person pressed Back there) is no longer
 * leaving. A link's start stored nothing: its attempt is back where it
 * started, so the page offers it again. An attempt that made a mailbox, or
 * resumes one, keeps it: it failed as one that came back (came_back), so Try
 * again goes back to the provider for that mailbox, and closing it removes
 * what it created, as for any other failure. Installed once, by the first
 * attempt that leaves.
 */
let restoreWatched = false
function watchRestore(): void {
  if (restoreWatched || typeof window === 'undefined') return
  restoreWatched = true
  window.addEventListener('pageshow', event => {
    if (!event.persisted || connect.phase !== 'redirecting') return
    const { provider, email, accountID, created } = connect
    stopConnect()
    if (accountID) Object.assign(connect, freshConnect(), { provider, email, accountID, created, phase: 'failed', failure: { op: 'wait-auth', code: 'came_back' } })
    else Object.assign(connect, freshConnect())
  })
}

/** How the page leaves for the provider. A seam, so tests can watch it instead of navigating. */
export const navigation = { assign: (url: string) => { location.assign(url) } }

let accountsGeneration = 0
let connectGeneration = 0
let wake: (() => void) | null = null
/** Ends the wait's current pause early, to ask for the account now. */
let poke: (() => void) | null = null
/** A nudge that came while the wait was asking, not pausing: the next pause is skipped. */
let nudged = false

watch(identity, () => {
  accountsGeneration++
  removedGeneration++
  stopConnect()
  Object.assign(accounts, freshAccounts())
  Object.assign(connect, freshConnect())
  Object.assign(removed, freshRemoved())
  arrival.accountID = ''
  lastReturn.value = null
}, { flush: 'sync' })

let removedGeneration = 0
// Another workspace shown: its removed mailboxes are its own, and whether
// they are asked for at all is for the edition that shows them to its owners:
// a person who does not own it is never asked about them.
watch(() => workspaces.currentID, id => {
  if (removed.workspace === id && removed.loaded) return
  removedGeneration++
  Object.assign(removed, freshRemoved())
}, { flush: 'sync' })

/** The read of the list in flight, if any: what a caller that switched workspaces waits for. */
let reading: Promise<void> | null = null
/** The workspace the read in flight asks for; null while it is still learning which, and will ask for the one shown then. */
let asking: string | null = null

// Another workspace shown: what was listed belongs to the one before. A list
// that was read, was being read, or failed (waiting for the workspaces too) is
// read again for the new one; one never asked for is left for whoever asks,
// and a first read still learning which workspace to ask for asks for this
// one. A connection in progress is not this list's: it goes on.
watch(() => workspaces.currentID, (id, before) => {
  if (accounts.loaded && accounts.workspace === id) return
  if (!accounts.loaded && accounts.loading && asking === null) return
  const wanted = accounts.loaded || accounts.loading || accounts.failure !== null
  accountsGeneration++
  Object.assign(accounts, {
    list: [], workspace: '', loaded: false, loading: false, failure: null,
    detailID: '', removing: false, removeFailure: null, folders: {},
  })
  // A notice belongs to the workspace it was said in; the first one known
  // is where the page already was (a provider's return says it there).
  if (before) accounts.notice = null
  if (wanted) void loadAccounts()
}, { flush: 'sync' })

/** Settles once the list being read, if any, has arrived: after a switch of workspace, the new one's. */
export async function accountsSettled(): Promise<void> {
  while (reading) await reading
}

/** Whether a mailbox belongs in the list shown: the console's workspace, when it has one. */
function shown(account: Account): boolean {
  return !workspaces.currentID || !account.workspace_id || account.workspace_id === workspaces.currentID
}

function currentAccounts(): () => boolean {
  const generation = accountsGeneration
  return () => generation === accountsGeneration
}

function stopConnect(): void {
  connectGeneration++
  nudged = false
  wake?.()
}

/**
 * Replaces the row with the server's latest copy, or adds it. A mailbox of
 * another workspace than the one shown is not this list's: it is left out.
 */
export function upsert(account: Account): void {
  const index = accounts.list.findIndex(item => item.id === account.id)
  if (!shown(account)) {
    if (index >= 0) accounts.list.splice(index, 1)
    return
  }
  if (index >= 0) accounts.list.splice(index, 1, account)
  else accounts.list.push(account)
}

function forget(id: string): void {
  accounts.list = accounts.list.filter(item => item.id !== id)
  delete accounts.folders[id]
  if (accounts.detailID === id) accounts.detailID = ''
}

/**
 * Reads the mailboxes of the workspace shown (the person's workspaces are
 * read first, the first time), or every one on a server without workspaces.
 * While the workspaces cannot be read the list waits, and says why: it is
 * read once the workspace shown is known.
 */
export function loadAccounts(): Promise<void> {
  const read = readAccounts()
  reading = read
  void read.then(() => { if (reading === read) reading = null })
  return read
}

async function readAccounts(): Promise<void> {
  const current = currentAccounts()
  accounts.loading = true
  accounts.failure = null
  asking = null
  let workspace = ''
  try {
    workspace = await settleWorkspace()
    if (!current()) return
    asking = workspace
    const list = await authorized(token => api.listAccounts(token, workspace))
    // Read for a workspace no longer shown: the read for the one shown lands instead.
    if (!current() || workspace !== workspaces.currentID) return
    accounts.list = list.filter(shown)
    accounts.workspace = workspace
    accounts.loaded = true
  } catch (error) {
    // The workspace is gone from under the session: another is shown, and
    // its list read instead.
    if (current() && error instanceof ApiError && error.code === 'not_found' && await workspaceVanished(workspace)) return
    if (current()) accounts.failure = error instanceof WorkspacesUnknown ? error.failure : failure('load-accounts', error)
  } finally {
    if (current()) accounts.loading = false
  }
}

/**
 * Reads which providers the server connects for the person. The answer is
 * the person's, not the workspace shown's: another workspace shown
 * meanwhile keeps it.
 */
export async function loadProviders(): Promise<void> {
  const person = identity()
  const current = () => identity() === person
  accounts.providersFailure = null
  try {
    const providers = await authorized(token => listProviders(token))
    if (!current()) return
    accounts.providers = providers
    accounts.providersLoaded = true
  } catch (error) {
    if (current()) accounts.providersFailure = failure('load-providers', error)
  }
}

/** Asks for one account again, quietly: the card simply updates. Answers the new row, if there is one. */
export async function refreshAccount(id: string): Promise<Account | undefined> {
  const current = currentAccounts()
  try {
    const account = await authorized(token => api.getAccount(token, id))
    if (!current()) return undefined
    upsert(account)
    return account
  } catch (error) {
    if (current() && error instanceof ApiError && error.code === 'not_found') forget(id)
    return undefined
  }
}

/**
 * Names a mailbox (trimmed; "" clears its name), as whoever manages it: the
 * card takes the server's answer. A mailbox gone meanwhile leaves the list.
 * Answers the failure, or null.
 */
export async function renameAccount(id: string, name: string): Promise<Failure | null> {
  const current = currentAccounts()
  try {
    const account = await authorized(token => api.renameAccount(token, id, name.trim()))
    if (current()) upsert(account)
    return null
  } catch (error) {
    if (current() && error instanceof ApiError && error.code === 'not_found') forget(id)
    return failure('rename-account', error)
  }
}

/**
 * Gives a password mailbox its new password, as whoever manages it, exactly
 * as it was typed: the server signs in with it once, and answers the mailbox
 * only once it kept it. It is kept nowhere here. One longer than the server
 * takes is not sent: its answer would read as the mail server's refusal. A
 * mailbox gone meanwhile leaves the list. Answers the failure, or null.
 */
export async function replacePassword(id: string, password: string): Promise<Failure | null> {
  if (new TextEncoder().encode(password).length > MAILBOX_PASSWORD_MAX_BYTES) return { op: 'replace-password', code: 'password_too_long' }
  const current = currentAccounts()
  try {
    const account = await authorized(token => api.replacePassword(token, id, password))
    if (current()) upsert(account)
    return null
  } catch (error) {
    if (current() && error instanceof ApiError && error.code === 'not_found') forget(id)
    return failure('replace-password', error)
  }
}

/**
 * Reads a link at the provider this person started, once: null when it is
 * forgotten, someone else's, or not answered. What an edition's page reads
 * for a trip it finds it left with.
 */
export async function readLink(id: string): Promise<Link | null> {
  try {
    return await authorized(token => api.getLink(token, id))
  } catch {
    return null
  }
}

/**
 * Removes a mailbox a trip left unconnected (pending its authorization, or
 * failed), as closing the attempt that created it does: only one that never
 * connected (neverConnected). One that connected meanwhile stays, whatever it
 * needs now (its grant revoked, authorized again): it is a mailbox its
 * workspace uses, never this trip's to undo. Already gone is what was asked
 * for.
 */
export async function removeUnconnected(id: string): Promise<void> {
  let account: Account
  try {
    account = await authorized(token => api.getAccount(token, id))
  } catch {
    return
  }
  if (account.state !== 'active' && neverConnected(account)) await removeQuietly(id)
}

/** Replaces an account's sync block with a newer one the server answered. */
export function mergeSync(id: string, sync: AccountSync): void {
  const row = accounts.list.find(item => item.id === id)
  if (row) upsert({ ...row, sync })
}

/**
 * The index of every mailbox was deleted (sync turned off): folder lists read
 * from it are gone too. A sheet showing one goes back to "Show folders".
 */
export function forgetIndexedFolders(): void {
  for (const [id, view] of Object.entries(accounts.folders)) {
    if (view.list.some(folder => folder.sync_state)) delete accounts.folders[id]
  }
}

/**
 * Sync was turned on: folder lists read live from the mail server give way
 * to the index's, which an edition that lists messages needs (only an indexed
 * folder has an id to list by). They are read again when next wanted; a list still being read live is
 * left to land, and is replaced as the index lists the folders
 * (reloadIndexedFolders).
 */
export function forgetLiveFolders(): void {
  for (const [id, view] of Object.entries(accounts.folders)) {
    if (!view.loading && !view.list.some(folder => folder.sync_state)) delete accounts.folders[id]
  }
}

/**
 * One mailbox's sync was switched (a team's agreement given or withdrawn):
 * what was read of its folders, from the index or live, is read again when
 * next wanted. A list still being read is left to land.
 */
export function forgetFolders(id: string): void {
  if (!accounts.folders[id]?.loading) delete accounts.folders[id]
}

/**
 * What the sync store says when the person's consent is given or withdrawn:
 * news of what they just did, in a passing notice. The lasting state is the
 * consent's own, which the screens draw. Withdrawn, it says exactly what went:
 * the sync and the index of the person's personal mailboxes, never a team's,
 * whose sync is its workspace's (a team mailbox on the same page may still
 * sync).
 */
export function notifySync(kind: 'sync-on' | 'sync-off'): void {
  const text = kind === 'sync-on'
    ? t('Sync is on; Mailie is indexing the last 90 days first.')
    : t('Sync of your personal mailboxes is off; their index is deleted.')
  pass({ tone: 'success', life: 'normal', text })
}

export function openDetail(id: string): void {
  accounts.detailID = id
  accounts.removeFailure = null
}

export function closeDetail(): void {
  if (accounts.removing) return
  accounts.detailID = ''
  accounts.removeFailure = null
}

export function dismissNotice(): void {
  accounts.notice = null
}

/**
 * Shows a notice and, when it is good news, says it too. A failure is drawn as
 * role="alert", which screen readers announce on their own.
 */
function notify(notice: Notice): void {
  accounts.notice = notice
  if (notice.kind !== 'failed') announce(noticeText(notice))
}

/**
 * Removes a mailbox: kept 30 days, recoverable, unless it never connected,
 * which the server deletes at once. The notice says which, and until when;
 * the workspace's removed mailboxes, when they were read, are read again.
 */
export async function removeAccount(id: string): Promise<boolean> {
  const current = currentAccounts()
  const email = accounts.list.find(item => item.id === id)?.email ?? ''
  accounts.removing = true
  accounts.removeFailure = null
  let keptUntil: number | undefined
  try {
    const removal = await authorized(token => api.removeAccount(token, id))
    if (removal && !removal.purged) keptUntil = removal.purge_after
  } catch (error) {
    // Already gone is what was asked for.
    if (!(error instanceof ApiError && error.code === 'not_found')) {
      if (current()) { accounts.removeFailure = failure('remove-account', error); accounts.removing = false }
      return false
    }
  }
  if (!current()) return false
  accounts.removing = false
  forget(id)
  notify(keptUntil ? { kind: 'removed', email, keptUntil } : { kind: 'removed', email })
  if (keptUntil) refreshRemoved()
  return true
}

// --- removed mailboxes ----------------------------------------------------------

function currentRemoved(): () => boolean {
  const generation = removedGeneration
  return () => generation === removedGeneration
}

/**
 * Reads the removed mailboxes of the workspace shown, which only its owners
 * may: a person their personal workspace's, an owner a team's. A server older
 * than removed mailboxes, or a workspace that is no longer the person's,
 * answers not_found, and one the person no longer owns not_authorized: an
 * empty list, said nowhere, and for the second their workspaces are read
 * again, so what the console offers follows the role they have now.
 */
export async function loadRemoved(): Promise<void> {
  const workspace = workspaces.currentID
  if (!workspace) return
  const current = currentRemoved()
  removed.loading = true
  removed.failure = null
  try {
    const list = await authorized(token => api.listRemoved(token, workspace))
    if (!current() || workspace !== workspaces.currentID) return
    Object.assign(removed, { list, workspace, loaded: true })
  } catch (error) {
    if (!current()) return
    const found = failure('load-removed', error)
    if (found.code === 'not_found' || found.code === 'not_authorized') {
      Object.assign(removed, { list: [], workspace, loaded: true })
      if (found.code === 'not_authorized') void loadWorkspaces()
    } else removed.failure = found
  } finally {
    if (current()) removed.loading = false
  }
}

/** Reads the removed mailboxes again when they were read, or asked for: something may have come or gone. */
export function refreshRemoved(): void {
  if (removed.loaded || removed.loading || removed.failure) void loadRemoved()
}

/**
 * Recovers a removed mailbox: it is back in the list, its sync paused until
 * someone who may resumes it (off where its consent is off, held where the
 * server's operator turned it off). Refused once its 30 days are over, in a closed
 * team, and for a team mailbox nobody who could read it is left to read
 * (conflict); gone meanwhile (not_found), the list is read again.
 */
export async function recoverRemoved(id: string): Promise<boolean> {
  if (removed.busy) return false
  const current = currentRemoved()
  const email = removed.list.find(item => item.id === id)?.email ?? ''
  removed.busy = id
  removed.problem = null
  try {
    const recovered = await authorized(token => api.recoverAccount(token, id))
    if (!current()) return false
    removed.list = removed.list.filter(item => item.id !== id)
    upsert(recovered)
    notify({ kind: 'recovered', email: recovered.email || email, sync: recovered.sync.paused ? 'paused' : recovered.sync.held ? 'held' : 'off' })
    return true
  } catch (error) {
    if (!current()) return false
    removed.problem = { id, failure: failure('recover-mailbox', error) }
    if (removed.problem.failure.code === 'not_found' || removed.problem.failure.code === 'conflict') void loadRemoved()
    return false
  } finally {
    if (current()) removed.busy = ''
  }
}

/**
 * Deletes a removed mailbox for good, with what it kept, once the person
 * typed its address. Already gone is what was asked for.
 */
export async function purgeRemoved(id: string): Promise<boolean> {
  if (removed.busy) return false
  const current = currentRemoved()
  const email = removed.list.find(item => item.id === id)?.email ?? ''
  removed.busy = id
  removed.problem = null
  try {
    await authorized(token => api.purgeAccount(token, id))
  } catch (error) {
    if (!(error instanceof ApiError && error.code === 'not_found')) {
      if (current()) {
        removed.problem = { id, failure: failure('purge-mailbox', error) }
        removed.busy = ''
        // Recovered meanwhile: the lists say where it is now.
        if (removed.problem.failure.code === 'conflict') { void loadRemoved(); void loadAccounts() }
      }
      return false
    }
  }
  if (!current()) return false
  removed.busy = ''
  removed.list = removed.list.filter(item => item.id !== id)
  notify({ kind: 'purged', email })
  return true
}

/** The removed mailbox of the workspace shown with this address, as last listed. */
export function removedByEmail(email: string): RemovedMailbox | undefined {
  const wanted = email.trim().toLowerCase()
  return wanted ? removed.list.find(item => item.email.toLowerCase() === wanted) : undefined
}

/**
 * Asks for a folder list read from the index again, without the loading
 * state: counts that moved just change. Only a list that came from the index
 * is refreshed this way, or a live one of a mailbox that syncs now: live.ts
 * calls this on the account's folder and message events, and the first of
 * those (folder.changed, as the index lists the folders) means the index can
 * answer, cheaply. A live listing of a mailbox that does not sync dials the
 * mail server, and is only done when asked for.
 */
export async function reloadIndexedFolders(id: string): Promise<void> {
  const view = accounts.folders[id]
  if (!view?.loaded || view.loading) return
  const indexed = view.list.some(folder => folder.sync_state)
  if (!indexed && !accounts.list.find(item => item.id === id)?.sync.enabled) return
  const current = currentAccounts()
  try {
    const list = await authorized(token => api.listFolders(token, id))
    const now = accounts.folders[id]
    if (current() && now?.loaded && !now.loading) accounts.folders[id] = { loading: false, loaded: true, list, failure: null }
  } catch { /* The list on screen stays; the next change, or the Refresh button, asks again. */ }
}

export async function loadFolders(id: string): Promise<void> {
  const current = currentAccounts()
  const view: FolderView = accounts.folders[id] ?? { loading: false, loaded: false, list: [], failure: null }
  accounts.folders[id] = { ...view, loading: true, failure: null }
  try {
    const list = await authorized(token => api.listFolders(token, id))
    if (current() && accounts.folders[id]) accounts.folders[id] = { loading: false, loaded: true, list, failure: null }
  } catch (error) {
    const failed = failure('folders', error)
    // A mail server that refuses the grant moves the account to needs_reauth
    // as the 409 is sent. The account is asked for before the failure is
    // shown, so the sheet explains it and offers the authorization at once,
    // rather than first blaming a mailbox that looked active.
    if (failed.code === 'conflict' && current()) await refreshAccount(id)
    if (current() && accounts.folders[id]) accounts.folders[id] = { ...accounts.folders[id]!, loading: false, failure: failed }
  }
}

// --- connecting ---------------------------------------------------------------

/**
 * The provider pages this console will send a person to. Only https, and never
 * a URL carrying credentials: the address comes from the server, and a server
 * that has been tampered with must not be able to point the page at a
 * javascript: URL or somewhere that looks like a sign-in but is not.
 */
export function providerURL(value: string | undefined): string {
  if (!value) return ''
  try {
    const url = new URL(value)
    return url.protocol === 'https:' && !url.username && !url.password ? url.toString() : ''
  } catch { return '' }
}

/**
 * The account a failure left failing, as far as its text needs it; nothing for
 * one that is not failing, whose state_reason says nothing about this attempt.
 */
function failing(account: Account | undefined): ReasonFacts | undefined {
  if (!account || (account.state !== 'error' && account.state !== 'needs_reauth')) return undefined
  return { provider: account.provider, email: account.email, state: account.state, state_reason: account.state_reason }
}

function begin(fields: Partial<ConnectState>): number {
  stopConnect()
  Object.assign(connect, freshConnect(), fields, { phase: 'starting' })
  return connectGeneration
}

function fail(generation: number, op: Operation, code: Failure['code'], account?: ReasonFacts): void {
  if (generation !== connectGeneration) return
  connect.phase = 'failed'
  connect.failure = account ? { op, code, account } : { op, code }
}

/**
 * Sleeps between polls. Stopping the attempt wakes it at once and it answers
 * false; a nudge (an account.state event for the account) ends it early and
 * it answers true, so the poll happens now.
 */
function sleep(ms: number, generation: number): Promise<boolean> {
  if (nudged) { nudged = false; return Promise.resolve(generation === connectGeneration) }
  return new Promise(resolve => {
    const done = (value: boolean) => { clearTimeout(timer); wake = null; poke = null; resolve(value) }
    const timer = setTimeout(() => done(generation === connectGeneration), ms)
    wake = () => done(false)
    poke = () => done(generation === connectGeneration)
  })
}

/** The account changed state on the server: a wait for it asks now instead of at its next poll. */
export function nudge(accountID: string): void {
  if (connect.phase !== 'waiting' || connect.accountID !== accountID) return
  if (poke) poke()
  else nudged = true
}

function pollInterval(): number {
  return server.stream === 'open' ? STREAM_POLL_INTERVAL_MS : POLL_INTERVAL_MS
}

interface Baseline { state: AccountState; reason: string }

/**
 * follow takes the flow the server chose and does what it needs.
 *
 * web: the page leaves for the provider, having noted which mailbox it was,
 * and the path of the page it left from, where the return comes back to.
 * loopback and device: the person opens the provider themselves (a link a
 * popup blocker cannot eat, a code to type) and this page waits for the
 * account to change. pasted is a CLI flow; a console has nowhere to paste.
 */
function follow(generation: number, flow: AuthFlow, baseline: Baseline): void {
  if (generation !== connectGeneration) return
  connect.flow = flow.flow
  connect.expiresAt = flow.expires_at ?? 0
  switch (flow.flow) {
    case 'web': {
      const url = providerURL(flow.auth_url)
      if (!url || !connect.provider) { fail(generation, 'start-auth', 'flow_unsupported'); return }
      const start: Omit<ConsentStart, 'started_at'> = { account_id: connect.accountID, provider: connect.provider, email: connect.email, back: location.pathname }
      if (connect.created) start.created = true
      // Without storage a consent's return still finishes on the page that receives it; only an edition's keeper can refuse.
      if (!keepStart(start) && tripKeeper) { fail(generation, connect.created ? 'add-account' : 'start-auth', 'storage_refused'); return }
      connect.phase = 'redirecting'
      watchRestore()
      navigation.assign(url)
      return
    }
    case 'loopback': {
      connect.authURL = providerURL(flow.auth_url)
      if (!connect.authURL) { fail(generation, 'start-auth', 'flow_unsupported'); return }
      break
    }
    case 'device': {
      connect.verificationURI = providerURL(flow.verification_uri)
      connect.userCode = flow.user_code ?? ''
      if (!connect.verificationURI || !connect.userCode) { fail(generation, 'start-auth', 'flow_unsupported'); return }
      break
    }
    default:
      fail(generation, 'start-auth', 'flow_unsupported')
      return
  }
  connect.phase = 'waiting'
  void wait(generation, connect.accountID, baseline)
}

/**
 * wait polls the account until the flow ends one way or the other.
 *
 * Success is the account turning active. Failure is the account moving to a
 * failed state — after having been pending, or to a state or reason different
 * from the one it had when "finish authorization" was pressed, because an
 * account that was already in error must not read as a new failure on the
 * first poll. A transient failure to ask is just another poll; a rate limit
 * waits as long as the server says.
 */
async function wait(generation: number, accountID: string, baseline: Baseline): Promise<void> {
  const deadline = connect.expiresAt > 0 ? connect.expiresAt * 1000 : Date.now() + FLOW_LIFETIME_MS
  let sawPending = baseline.state === 'pending_auth'
  let delay = pollInterval()
  for (;;) {
    if (!await sleep(Math.min(delay, Math.max(0, deadline - Date.now())), generation)) return
    delay = pollInterval()
    if (Date.now() >= deadline) { fail(generation, 'wait-auth', 'flow_expired'); return }
    let account: Account
    try {
      account = await authorized(token => api.getAccount(token, accountID))
    } catch (error) {
      if (generation !== connectGeneration) return
      if (error instanceof ApiError) {
        // A refused token already sent the person to sign in; the reset follows.
        if (error.code === 'unauthorized' || error.code === 'aborted') return
        // Removed elsewhere (another tab, the CLI): the card goes too, or every
        // action on it would answer 404 again.
        if (error.code === 'not_found') { forget(accountID); fail(generation, 'wait-auth', 'not_found'); return }
        if (error.code === 'rate_limited') delay = Math.max(pollInterval(), (error.retryAfter ?? 0) * 1000)
      }
      continue
    }
    if (generation !== connectGeneration) return
    upsert(account)
    if (account.state === 'active') { connect.phase = 'done'; return }
    if (account.state === 'pending_auth') { sawPending = true; continue }
    if (sawPending || account.state !== baseline.state || (account.state_reason ?? '') !== baseline.reason) {
      // The account records why; the dialog says it when it is a reason the console knows.
      fail(generation, 'wait-auth', 'flow_failed', failing(account))
      return
    }
  }
}

const refusedBeforeStoring: string[] = ['bad_request', 'not_authorized', 'unauthorized', 'rate_limited', 'aborted']

/**
 * The step-up a link needs left to spare when it is sent, in seconds: the
 * server checks it before it signs in to the mail server and again in the
 * transaction that stores the mailbox, after a login of up to 30 s
 * (docs/key-scheme.md section 11).
 */
export const LINK_STEP_UP_MARGIN_S = 120

/**
 * The step-up a link at the provider needs left to spare when the page
 * leaves for the provider's page, in seconds: the person chooses the account
 * and consents there, and its return asks for the step-up again only when
 * less than LINK_STEP_UP_MARGIN_S is left by then.
 */
export const PROVIDER_LINK_STEP_UP_MARGIN_S = 300
/** How often a link whose return went unanswered is asked about while it is finishing. */
export const LINK_POLL_INTERVAL_MS = 2_000
/**
 * How long a link still finishing is asked about at least, past its expiry
 * if need be: the server ends a finish within 50 s of taking its return.
 */
export const LINK_FINISH_WAIT_MS = 60_000

/**
 * addWithKey sends the request that creates a mailbox with its first key
 * (docs/key-scheme.md sections 8 and 12.11): a fresh key pair and namespace
 * on every attempt, its private key sealed to the linker's own account key
 * at epoch 1 and zeroed before anything is sent, after a fresh step-up
 * (state/stepUp.ts). A person without an account key links nothing
 * (not_enrolled), nor does one whose key this browser does not hold
 * (no_account_key: signing in again here brings it), before a step-up is
 * asked for.
 */
async function addWithKey(body: AddAccountRequest): Promise<AddAccountResult> {
  const linker = await requireAccountKeyHere()
  return withStepUp('link', async () => {
    const key = await linkKey(linker)
    return authorized(token => api.addAccount(token, { ...body, ...key }))
  }, LINK_STEP_UP_MARGIN_S)
}

/** The person closed the step-up a link asked for: the form is back, as it was, and nothing was sent. */
function backToForm(generation: number): void {
  if (generation !== connectGeneration) return
  connect.phase = 'idle'
  connect.failure = null
}

/**
 * Connects a mailbox that signs in with Google or Microsoft by its address:
 * into the workspace workspaceID names (the workspace shown: the person's
 * personal workspace, or a team they own or administer), or, with none, a
 * server without workspaces. No name and no team agreement: a team mailbox
 * is connected with sync off, and both are asked once it is connected.
 */
export async function connectOAuthAccount(input: { provider: ProviderID; email: string; workspaceID?: string }): Promise<void> {
  const generation = begin({ provider: input.provider, email: input.email })
  const body: AddAccountRequest = { email: input.email, provider: input.provider }
  if (input.workspaceID) body.workspace_id = input.workspaceID
  let result
  try {
    result = await addWithKey(body)
  } catch (error) {
    if (generation !== connectGeneration) return
    if (error instanceof StepUpCancelled) { backToForm(generation); return }
    const code = error instanceof ApiError ? error.code : ''
    // These are refused before anything is stored, as is whatever this
    // browser refused before sending (crypto/errors.ts). Anything else
    // (internal, unavailable, conflict) may have left a row behind: the
    // server creates the account before it starts consent, and the reply
    // never said its id.
    if (!(error instanceof CeremonyError) && !refusedBeforeStoring.includes(code)) {
      await loadAccounts()
      if (generation !== connectGeneration) return
      const email = input.email.trim().toLowerCase()
      const row = accounts.list.find(item => item.email.toLowerCase() === email)
      if (row && code !== 'conflict' && row.auth_kind === 'oauth2' && row.state === 'pending_auth') {
        // Made by this attempt: Try again resumes it, and closing removes it.
        connect.accountID = row.id
        connect.created = true
      }
    }
    connect.phase = 'failed'
    connect.failure = failure('add-account', error)
    return
  }
  if (generation !== connectGeneration) {
    // Abandoned while the server was creating it: nothing may be left behind.
    void removeQuietly(result.account.id)
    return
  }
  upsert(result.account)
  connect.accountID = result.account.id
  connect.created = true
  if (result.account.state === 'active') { connect.phase = 'done'; return }
  if (!result.auth) { fail(generation, 'add-account', 'flow_unsupported'); return }
  follow(generation, result.auth, { state: result.account.state, reason: result.account.state_reason ?? '' })
}

/**
 * Whether this provider's mailboxes are linked at the provider here: the
 * server offers the web flow, which a link takes, and this tab keeps the
 * link's start until its return, without which the return cannot be told
 * from a consent's (state/oauthReturn.ts). Otherwise the mailbox's address is
 * asked, as before.
 */
export function linksAtProvider(provider: ProviderID | ''): provider is Link['provider'] {
  if (provider !== 'gmail' && provider !== 'microsoft') return false
  return accounts.providersLoaded && !!accounts.providers.find(item => item.id === provider)?.flows.includes('web') && canKeepOAuthStart()
}

/**
 * Connects a Gmail or Microsoft mailbox at the provider: into the workspace
 * workspaceID names (the workspace shown, the person's personal one
 * included), as connectOAuthAccount does, with no address, no name and no
 * team agreement. The page leaves for the provider's account chooser, having
 * noted the link (not an address) and the path it left from, and anything an
 * edition keeps with the trip (keepWithProviderTrip); the return finishes it
 * (finishOAuthReturn). Nothing is stored before then, so nothing is left to
 * clean up when the person stops here or never comes back.
 */
export async function connectAtProvider(input: { provider: Link['provider']; workspaceID?: string }): Promise<void> {
  const generation = begin({ provider: input.provider })
  const body: LinkRequest = { provider: input.provider, flow: 'web' }
  if (input.workspaceID) body.workspace_id = input.workspaceID
  // A tab that would lose the start on the way leaves for no provider: its return could not be finished.
  if (!canKeepOAuthStart()) { fail(generation, 'start-link', 'storage_refused'); return }
  let started
  try {
    // Without their account key in this browser a person links nothing, and is told so before any step-up:
    // the return seals the mailbox's key to it.
    await requireAccountKeyHere()
    if (generation !== connectGeneration) return
    started = await withStepUp('link', () => authorized(token => api.startLink(token, body)), PROVIDER_LINK_STEP_UP_MARGIN_S)
  } catch (error) {
    if (generation !== connectGeneration) return
    if (error instanceof StepUpCancelled) { backToForm(generation); return }
    connect.phase = 'failed'
    connect.failure = failure('start-link', error)
    return
  }
  if (generation !== connectGeneration) return
  const { link, auth } = started
  const url = providerURL(auth.auth_url)
  if (!url || auth.flow !== 'web') { fail(generation, 'start-link', 'flow_unsupported'); return }
  connect.flow = 'web'
  connect.expiresAt = auth.expires_at ?? link.expires_at
  if (!keepStart({ link_id: link.id, provider: link.provider, ...(link.workspace_id ? { workspace_id: link.workspace_id } : {}), back: location.pathname })) {
    // Nothing waits on it: the link expires on its own.
    fail(generation, 'start-link', 'storage_refused')
    return
  }
  connect.phase = 'redirecting'
  watchRestore()
  navigation.assign(url)
}

/**
 * Connects a mailbox by IMAP and SMTP with a password: a server the person
 * named, or iCloud's. The server signs in before it stores anything, so this
 * either ends with an active account or with nothing to clean up.
 */
export async function connectPasswordAccount(body: AddAccountRequest): Promise<boolean> {
  const generation = begin({ provider: body.provider, email: body.email })
  try {
    const result = await addWithKey(body)
    if (generation !== connectGeneration) return false
    upsert(result.account)
    // Made by this attempt: the form asks for its nickname once it is connected.
    connect.accountID = result.account.id
    connect.created = true
    connect.phase = 'done'
    return true
  } catch (error) {
    if (error instanceof StepUpCancelled) { backToForm(generation); return false }
    // iCloud's refusal has one likely cause worth naming; a server the person typed has several.
    if (generation === connectGeneration) { connect.phase = 'failed'; connect.failure = failure(body.provider === 'icloud' ? 'test-login-icloud' : 'test-login', error) }
    return false
  }
}

/**
 * Starts consent again for an existing account: one that never finished, lost
 * its grant, or failed. It keeps whether this dialog created the account, so a
 * retry after a failure is still cleaned up if abandoned.
 */
export async function resumeAuthorization(account: Account, created = false): Promise<void> {
  const generation = begin({ provider: account.provider, email: account.email, accountID: account.id, created })
  try {
    const flow = await authorized(token => api.startAuth(token, account.id))
    follow(generation, flow, { state: account.state, reason: account.state_reason ?? '' })
  } catch (error) {
    if (generation !== connectGeneration) return
    if (error instanceof ApiError && error.code === 'not_found') forget(account.id)
    connect.phase = 'failed'
    connect.failure = failure('start-auth', error)
  }
}

/** Try again after a failure: the same account if one exists, otherwise back to the form. */
export async function retryConnect(): Promise<boolean> {
  const account = accounts.list.find(item => item.id === connect.accountID)
  if (!account || account.auth_kind !== 'oauth2') { Object.assign(connect, freshConnect()); return false }
  await resumeAuthorization(account, connect.created)
  return true
}

async function removeQuietly(id: string): Promise<void> {
  const current = currentAccounts()
  try { await authorized(token => api.removeAccount(token, id)) }
  catch (error) { if (!(error instanceof ApiError && error.code === 'not_found')) return }
  if (current()) forget(id)
}

/**
 * cancelConnect stops waiting and, when this attempt created the account and
 * it never became active, removes it — like an abandoned pairing, an abandoned
 * connection leaves nothing behind. The server stops its loopback listener
 * when the account goes.
 */
export function cancelConnect(): void {
  const { accountID, created, phase } = connect
  stopConnect()
  if (created && accountID && phase !== 'done') {
    const account = accounts.list.find(item => item.id === accountID)
    if (!account || account.state !== 'active') void removeQuietly(accountID)
  }
  Object.assign(connect, freshConnect())
}

/** Closes a finished attempt without touching the account. */
export function resetConnect(): void {
  stopConnect()
  Object.assign(connect, freshConnect())
}

/**
 * Shows the workspace a mailbox just authorized belongs to, so the notice
 * about it sits above its card: the page came back from the provider in the
 * workspace remembered, which another tab may have changed meanwhile (and
 * a page whose address names its workspace came back to its path alone,
 * oauthReturn.ts). The person's workspaces were read before the exchange.
 */
function showWorkspaceOf(account: Account): void {
  const id = account.workspace_id
  if (id && id !== workspaces.currentID && workspaces.list.some(item => item.id === id)) selectWorkspace(id)
}

/**
 * finishOAuthReturn posts the provider's redirect, which this tab captured on
 * load, and reports the outcome at the top of the accounts section. It runs
 * once there is a session: straight after restoring one, or after sign-in.
 * A link at the provider's return is finishLinkReturn's; a consent's is taken
 * from the tab before it is posted.
 */
export async function finishOAuthReturn(now = Date.now()): Promise<void> {
  const waiting = peekOAuthReturn()
  if (!waiting) return
  const started = peekOAuthStart(now)
  // The start the return was routed by, a trip past its ten minutes included: what lastReturn names.
  const routed = routableOAuthStart(now)
  const ref = oauthStartRef(now)
  if (isLinkStart(started) && waiting.url && now - waiting.at <= FLOW_LIFETIME_MS) { await finishLinkReturn(waiting, started, ref); return }
  const found = takeOAuthReturn()
  takeOAuthStart(now)
  if (!found) return
  const start = started && !isLinkStart(started) ? started : null
  const created = start?.created === true
  const person = identity()
  const email = start?.email ?? ''
  const op = isLinkStart(started) || isLinkStart(routed) ? 'complete-link' : 'complete-auth'
  const failed = (failure: Failure, address = email) => {
    accounts.notice = { kind: 'failed', email: address, failure }
    lastReturn.value = { start: ref, created, outcome: 'failed', email: address, failure }
  }
  // A link whose start is past its ten minutes expired at the server with it: nothing to post, and no step-up to ask for.
  if (isLinkStart(routed) && !isLinkStart(started)) {
    showLinkWorkspace(routed.workspace_id)
    failed({ op: 'complete-link', code: 'return_expired', link: { provider: routed.provider, reason: REASON_EXPIRED } }, '')
    return
  }
  if (now - found.at > FLOW_LIFETIME_MS) { failed({ op, code: 'return_expired' }); return }
  if (!found.url) { failed({ op, code: 'return_invalid' }); return }
  // Which workspaces there are, to show the one the mailbox lands in; read
  // first, so nothing waits on it once the provider's code is exchanged. Not
  // knowing them is no reason to let the code expire. A page that comes back
  // from the provider has seldom read them yet: the workspace shown is first
  // known now, which is no change of the list under this return, so what
  // follows is held to the list from here on (and to the same person).
  await settleWorkspace().catch(() => '')
  if (identity() !== person) return
  const current = currentAccounts()
  try {
    const account = await authorized(token => api.completeOAuth(token, found.url))
    if (!current()) return
    showWorkspaceOf(account)
    upsert(account)
    if (account.state === 'active') connected(account, ref, created)
    // A grant the server stored and then found unusable is not a connection.
    else failed({ op: 'complete-auth', code: 'flow_failed', account: failing(account) }, account.email)
  } catch (error) {
    if (!current()) return
    const refused = failure('complete-auth', error)
    if (start?.account_id) {
      // The server records a refused consent on the account, with a reason
      // the notice may be able to name; and no answer, or a broken one, says
      // nothing about the exchange: the server may have stored the grant
      // after this page stopped waiting. Either way the account decides.
      await refreshAccount(start.account_id)
      if (!current()) return
      const account = accounts.list.find(item => item.id === start.account_id)
      if (account?.state === 'active' && (refused.code === 'unavailable' || refused.code === 'internal')) {
        connected(account, ref, created)
        return
      }
      const left = failing(account)
      if (left) refused.account = left
    }
    failed(refused)
  }
}

/**
 * A provider's return connected a mailbox: said, and kept for an edition's
 * page; when the attempt created it (a link, or a consent for a mailbox the
 * address form made), it is this tab's arrival, which asks for its nickname
 * and a team's agreement to sync it.
 */
function connected(account: Account, ref: OAuthStartRef | null, created: boolean): void {
  if (created) arrival.accountID = account.id
  notify({ kind: 'connected', email: account.email, syncing: account.sync.enabled })
  lastReturn.value = { start: ref, created, outcome: 'connected', account }
}

/** The workspace a link went into, when the person still has it: a team's, or their personal one. */
function showLinkWorkspace(workspaceID: string | undefined): void {
  const id = workspaceID ?? workspaces.list.find(item => item.kind === 'personal')?.id
  if (id && id !== workspaces.currentID && workspaces.list.some(item => item.id === id)) selectWorkspace(id)
}

/** Pauses between asking about a link still finishing. */
function pauseFor(ms: number): Promise<void> {
  return new Promise(resolve => { setTimeout(resolve, ms) })
}

/**
 * How a link ended, as its starter reads it: asked again every 2 s while it
 * is finishing, until its expiry (and at least LINK_FINISH_WAIT_MS); null
 * when it cannot be read (forgotten, ended with its starter's place, or no
 * answer), or the person changed.
 */
async function linkOutcome(id: string, same: () => boolean): Promise<Link | null> {
  let deadline = Date.now() + LINK_FINISH_WAIT_MS
  for (;;) {
    let link: Link
    try {
      link = await authorized(token => api.getLink(token, id))
    } catch {
      return null
    }
    if (!same()) return null
    deadline = Math.max(deadline, link.expires_at * 1000)
    if (link.state !== 'finishing' || Date.now() >= deadline) return link
    await pauseFor(LINK_POLL_INTERVAL_MS)
    if (!same()) return null
  }
}

/**
 * The longest a link's return waits, as its server asked, before it is
 * posted again: the server refused it before taking the link, so nothing was
 * spent.
 */
export const LINK_RETRY_MAX_WAIT_S = 60
/** How soon after it is posted the server takes a link's return at the latest: its checks first (20 s at most), then the take (5 s). */
const LINK_TAKEN_WITHIN_MS = 25_000

/**
 * Whether a refusal of a link's return is one to post the same return again
 * after: the server's own trouble with a wait it named (it could not confirm
 * the person in time, or was too busy to take the link), never an answer
 * about the person or the link.
 */
function retryLater(error: unknown): error is ApiError & { retryAfter: number } {
  return error instanceof ApiError && (error.code === 'internal' || error.code === 'unavailable') && error.retryAfter !== undefined
}

/**
 * finishLinkReturn posts a link at the provider's return, with the mailbox's
 * first key when it carries a code, and says how it ended.
 *
 * The provider's refusal (an error= return) is posted at once, with no key
 * and no step-up: it only records why the link ended. A code needs a fresh
 * step-up, which is asked first, before the return is taken from the tab:
 * one the person closes leaves the return there, and so does an edition's
 * step-up that sends the whole tab elsewhere, for the page that comes back.
 * Before that step-up, a browser that does not hold the person's account key
 * (its storage cleared meanwhile, or another session in the tab) leaves the
 * return there too, nothing sent (no_account_key): the sign-in that brings
 * the key finishes it. The mailbox's key is made then, sealed to the
 * person's own account key, and made anew if the server asks for the step-up
 * again. Once the server answered, the return goes, but for one answer: a
 * refusal that asks to wait while the link still waits, nothing taken, is
 * posted again once, after that wait (at most LINK_RETRY_MAX_WAIT_S, and
 * while the link and the return are both still open), the return kept in the
 * tab meanwhile. A refusal, or no answer, is
 * followed by the link: a mailbox it connected is read as the person may see
 * it (GET /v1/accounts/{id}), and one it failed says why, with the address
 * once the provider named one. Either way, the workspace it went into is
 * shown when the person still has it.
 */
async function finishLinkReturn(found: OAuthReturn, start: LinkStart, ref: OAuthStartRef | null): Promise<void> {
  const person = identity()
  const same = () => identity() === person
  const settleReturn = () => { takeOAuthReturn(); takeOAuthStart() }
  await settleWorkspace().catch(() => '')
  if (!same()) return
  const declined = new URL(found.url).searchParams.has('error')
  const post = async (): Promise<Account> => {
    if (declined) {
      settleReturn()
      return authorized(token => api.completeOAuth(token, found.url))
    }
    const linker = await requireAccountKeyHere()
    return withStepUp('link', async () => {
      const key = await linkKey(linker)
      return authorized(token => api.completeOAuth(token, found.url, key))
    }, LINK_STEP_UP_MARGIN_S)
  }
  let account: Account
  let retried = false
  for (;;) {
    try {
      account = await post()
      break
    } catch (error) {
      // A session that ended keeps the return for the person's next sign-in in this tab.
      if (!same()) return
      const facts: LinkFacts = { provider: start.provider }
      // The person closed the step-up, or this browser lacks their account key: nothing was sent, and the return waits in the tab.
      const kept = error instanceof StepUpCancelled ? 'step_up_closed' : error instanceof CeremonyError && error.code === 'no_account_key' ? error.code : ''
      if (kept) {
        showLinkWorkspace(start.workspace_id)
        linkFailed(ref, '', { op: 'complete-link', code: kept, link: facts })
        return
      }
      const failed = failure('complete-link', error)
      // Refused in this browser: nothing was sent, and the link has nothing to say.
      const link = error instanceof CeremonyError ? null : await linkOutcome(start.link_id, same)
      if (!same()) return
      if (!retried && !declined && retryLater(error) && link?.state === 'waiting') {
        const wait = Math.min(Math.max(error.retryAfter, 1), LINK_RETRY_MAX_WAIT_S) * 1000
        // Posted again only while the provider's code and the link may both still be taken by then.
        const open = Math.min(link.expires_at * 1000, found.at + FLOW_LIFETIME_MS) - Date.now()
        if (open > wait + LINK_TAKEN_WITHIN_MS) {
          retried = true
          await pauseFor(wait)
          if (!same()) return
          continue
        }
      }
      settleReturn()
      const made = link?.state === 'connected' && link.account_id ? await refreshAccount(link.account_id) : undefined
      if (!same()) return
      showLinkWorkspace(made?.workspace_id ?? link?.workspace_id ?? start.workspace_id)
      if (made) {
        upsert(made)
        if (made.state === 'active') connected(made, ref, true)
        else linkFailed(ref, made.email, { op: 'complete-link', code: 'flow_failed', account: failing(made) })
        return
      }
      if (link?.state === 'failed') facts.reason = link.reason
      linkFailed(ref, link?.state === 'failed' ? link.email ?? '' : '', { ...failed, link: facts })
      return
    }
  }
  settleReturn()
  if (!same()) return
  showWorkspaceOf(account)
  upsert(account)
  if (account.state === 'active') connected(account, ref, true)
  // A grant the server stored and then found unusable is not a connection.
  else linkFailed(ref, account.email, { op: 'complete-link', code: 'flow_failed', account: failing(account) })
}

/** A link's return that connected nothing: said at the top of the accounts section, and kept for an edition's page. */
function linkFailed(ref: OAuthStartRef | null, email: string, failure: Failure): void {
  accounts.notice = { kind: 'failed', email, failure }
  lastReturn.value = { start: ref, created: true, outcome: 'failed', email, failure }
}
