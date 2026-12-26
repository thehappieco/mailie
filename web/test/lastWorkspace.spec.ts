// The workspace a person last chose, in this browser's local storage
// (ui/preferences.ts, mailie_workspace:usr_…): it is there for their next page
// and their next tab while they are signed in, and goes with their account key
// at every ending of the session (state/session.ts, state/accountVault.ts),
// whoever left one here; it stays only past an expiry the key outlives. Each
// tab is a module graph of its own over one browser's storage and channel.
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { toBase64URL } from '@thehappieco/kit/bytes'
import { generateAccountKeys } from '@thehappieco/kit/account'
import { watch } from 'vue'
import type { User, Workspace } from '../src/api/types'
import { ana, failure, freshModules, json, memoryStorage, now, reply, serve, settle, stubPage, type Route } from './support'

const PERSONAL = 'wsp_000000000000aaaa'
const TEAM = 'wsp_000000000000bbbb'
const OTHER_TEAM = 'wsp_000000000000cccc'
const workspace = (id: string, kind: Workspace['kind'], name = ''): Workspace => ({ id, kind, source: 'local', name, role: 'owner', status: 'active', created_at: 1_790_000_000 })
const LIST = [workspace(PERSONAL, 'personal'), workspace(TEAM, 'team', 'Support'), workspace(OTHER_TEAM, 'team', 'Sales')]
const bea: User = { ...ana, id: 'usr_00000000000000b2', email: 'bea@example.test', name: 'Bea Lima', seal_id: '0f4c2a1e-7d3b-4e8a-9c61-52b7e0d9a3f4' }

const ANAS = `mailie_workspace:${ana.id}`
const BEAS = `mailie_workspace:${bea.id}`
/** Somebody who used this browser under an earlier release, which kept their choice for good. */
const SOMEBODYS = 'mailie_workspace:usr_00000000000000c3'
const EXPIRES_IN = 3600

let storage: Storage
/** The workspaces kept here, by key. */
const kept = () => Object.fromEntries(Array.from({ length: storage.length }, (_, i) => storage.key(i)!).filter(key => key.startsWith('mailie_workspace')).map(key => [key, storage.getItem(key)]))

/** A browser at the dev origin: its storage, which is empty, and the channel its tabs hear each other on. */
function browser(): void {
  stubPage()
  storage = memoryStorage()
  vi.stubGlobal('localStorage', storage)
  vi.stubGlobal('window', new EventTarget())
}
beforeEach(browser)
afterEach(() => { vi.restoreAllMocks(); vi.unstubAllGlobals() })

/** What the daemon answers a signed-in page, unless route answers first. */
const daemon = (route: (request: Parameters<Route>[0]) => Response | Promise<Response> | undefined = () => undefined) =>
  serve(request => route(request) ?? (request.path === '/v1/workspaces' ? json(LIST) : new Response(null, { status: 204 })))
/** The daemon refusing every token, its clock aheadS seconds ahead of this browser's, as its Date says. */
const refusing = (aheadS = 0) => serve(() => failure('unauthorized', 401, { Date: new Date(Date.now() + aheadS * 1000).toUTCString() }))

/** A tab of this browser; outlivesExpiry is an edition that keeps the account key past a session that merely expires. */
async function tab(options: { outlivesExpiry?: boolean } = {}) {
  await freshModules()
  const { configureEdition, edition } = await import('../src/edition')
  if (options.outlivesExpiry) configureEdition({ ...edition(), accountKey: { outlivesExpiry: true } })
  const [session, vault, sessionVault, workspaces, auth, http] = await Promise.all([
    import('../src/state/session'), import('../src/state/accountVault'), import('../src/state/sessionVault'),
    import('../src/state/workspaces'), import('../src/api/auth'), import('../src/api/http'),
  ])
  return { ...session, vault, sessionVault, ...workspaces, me: auth.me, ApiError: http.ApiError }
}
type Tab = Awaited<ReturnType<typeof tab>>

/** Signs a person in on a tab, their account key kept as a sign-in keeps it, and reads their workspaces. */
async function signIn(on: Tab, person: User = ana, token = `tok_${crypto.randomUUID()}`): Promise<User> {
  const pair = await generateAccountKeys()
  const user = { ...person, public_key: toBase64URL(pair.publicKey) }
  await on.vault.keepAccountKey(pair.privateKey, pair.publicKey, user.seal_id!)
  await on.adoptSession({ ...reply(token, user), expires_at: now() + EXPIRES_IN })
  await on.loadWorkspaces()
  return user
}
/** Another page of the same browser, which restores the session it remembers. */
async function restored(user: User, options: Parameters<typeof tab>[0] = {}): Promise<Tab> {
  const next = await tab(options)
  daemon(({ path }) => path === '/v1/auth/me'
    ? json({ user, session: { id: 'ses_0000000000000001', created_at: now() - 60, expires_at: now() + EXPIRES_IN, authenticated_at: now() } })
    : undefined)
  await next.restore()
  await next.loadWorkspaces()
  return next
}
const holdsKey = async (user: User) => (await (await tab()).vault.accountKeyOf(user.seal_id!, user.public_key!)) !== null

describe('the workspace last chosen, while signed in', () => {
  it('is where a reload and a new tab open, and alone: what somebody before them left is gone', async () => {
    storage.setItem(SOMEBODYS, TEAM)
    storage.setItem('mailie_theme', 'dark')
    daemon()
    const page = await tab()
    const user = await signIn(page)
    expect(kept()).toEqual({})
    page.selectWorkspace(TEAM)
    expect(kept()).toEqual({ [ANAS]: TEAM })
    // An earlier release's page left another person's; the next page of hers forgets that one, and only it.
    storage.setItem(SOMEBODYS, TEAM)
    const next = await restored(user)
    expect(next.session.phase).toBe('ready')
    expect(next.workspaces.currentID).toBe(TEAM)
    expect(kept()).toEqual({ [ANAS]: TEAM })
    expect(storage.getItem('mailie_theme')).toBe('dark')
  })

  it('stays when the server cannot be asked, and when another session of the same person replaces theirs', async () => {
    daemon()
    const page = await tab()
    const user = await signIn(page)
    page.selectWorkspace(TEAM)
    // The page is offline when it loads: nothing is known to have ended.
    const offline = await tab()
    vi.spyOn(globalThis, 'fetch').mockRejectedValue(new TypeError('Failed to fetch'))
    await offline.restore()
    expect(offline.session.restoreFailed).toBe(true)
    expect(kept()).toEqual({ [ANAS]: TEAM })
    // A password changed in another tab ends this one's login, and Ana is signed in all the same.
    daemon()
    const other = await restored(user)
    expect(await other.replaceSession(reply('tok_second_000000000000000000000000000000000', user), true)).toBe(true)
    await vi.waitFor(() => expect(page.session.phase).toBe('signed-out'))
    await settle(20)
    expect(kept()).toEqual({ [ANAS]: TEAM })
    expect((await restored(user)).workspaces.currentID).toBe(TEAM)
  })
})

describe('the workspace last chosen goes', () => {
  /** Ana signed in with a workspace chosen, beside what an earlier release kept of somebody else, a theme and a language. */
  async function chosen(options: Parameters<typeof tab>[0] = {}) {
    daemon()
    const page = await tab(options)
    const user = await signIn(page)
    page.selectWorkspace(TEAM)
    storage.setItem(SOMEBODYS, OTHER_TEAM)
    storage.setItem('mailie_theme', 'dark')
    storage.setItem('mailie_locale', 'es')
    expect(kept()).toEqual({ [ANAS]: TEAM, [SOMEBODYS]: OTHER_TEAM })
    return { page, user }
  }
  /** Nobody's workspace is kept any more, and what is the browser's own still is. */
  function forgotten(): void {
    expect(kept()).toEqual({})
    expect([storage.getItem('mailie_theme'), storage.getItem('mailie_locale')]).toEqual(['dark', 'es'])
  }

  it('at a sign-out, everyone’s, before anything is waited for, and the same person’s next sign-in opens on their own', async () => {
    for (const outlivesExpiry of [false, true]) {
      browser()
      const { page } = await chosen({ outlivesExpiry })
      const leaving = page.signOut()
      // The page may leave now: the server has not answered, nor has the browser's database.
      forgotten()
      // Nothing left in this page writes it again.
      page.selectWorkspace(TEAM)
      await leaving
      forgotten()
      await signIn(page)
      expect(page.workspaces.currentID).toBe(PERSONAL)
    }
  })

  it('at a sign-out everywhere, once the server confirmed it, whatever was chosen meanwhile', async () => {
    const { page } = await chosen()
    vi.spyOn(globalThis, 'fetch').mockRejectedValue(new TypeError('offline'))
    await expect(page.signOut({ everywhere: true })).rejects.toMatchObject({ code: 'unavailable' })
    expect(kept()[ANAS]).toBe(TEAM)
    daemon()
    const leaving = page.signOut({ everywhere: true })
    page.selectWorkspace(OTHER_TEAM)
    await leaving
    forgotten()
  })

  it('at a sign-out in another tab, though this one chooses again before it hears of it', async () => {
    const { page, user } = await chosen({ outlivesExpiry: true })
    const other = await restored(user, { outlivesExpiry: true })
    const leaving = other.signOut()
    expect(kept()).toEqual({})
    page.selectWorkspace(OTHER_TEAM)
    expect(kept()).toEqual({ [ANAS]: OTHER_TEAM })
    await leaving
    await vi.waitFor(() => expect(page.session.phase).toBe('signed-out'))
    await vi.waitFor(() => expect(kept()).toEqual({}))
    page.selectWorkspace(TEAM)
    await settle(20)
    expect(kept()).toEqual({})
  })

  it('at a sign-out in another tab this one could not hear of, once it is shown again', async () => {
    vi.stubGlobal('BroadcastChannel', undefined)
    const { page, user } = await chosen()
    const other = await restored(user)
    await other.signOut()
    page.selectWorkspace(OTHER_TEAM)
    expect(kept()).toEqual({ [ANAS]: OTHER_TEAM })
    await page.recheckRemembered()
    expect(page.session.phase).toBe('signed-out')
    forgotten()
    // Its own copy of the account key goes the same way.
    expect(await page.vault.accountKeyOf(user.seal_id!, user.public_key!)).toBeNull()
  })

  it('when the server ends the session in the middle of use, before its expiry', async () => {
    for (const outlivesExpiry of [false, true]) {
      // Refused by an answer whose Date judges it, and by the event stream's error event, which has none.
      for (const dated of [true, false]) {
        browser()
        const { page } = await chosen({ outlivesExpiry })
        refusing()
        const refused = page.authorized(token => dated ? page.me(token) : Promise.reject(new page.ApiError('unauthorized')))
        await expect(refused).rejects.toMatchObject({ code: 'unauthorized' })
        await vi.waitFor(() => expect(kept()).toEqual({}))
        forgotten()
      }
    }
  })

  it('when the server ended the session of a page that loads, whose person only the stored record names', async () => {
    for (const outlivesExpiry of [false, true]) {
      browser()
      const { user } = await chosen({ outlivesExpiry })
      const next = await tab({ outlivesExpiry })
      refusing()
      await next.restore()
      expect(next.session.user).toBeNull()
      forgotten()
      expect(await holdsKey(user)).toBe(false)
    }
  })

  it('when a remembered session is given up on unchecked', async () => {
    for (const outlivesExpiry of [false, true]) {
      browser()
      await chosen({ outlivesExpiry })
      const next = await tab({ outlivesExpiry })
      vi.spyOn(globalThis, 'fetch').mockRejectedValue(new TypeError('Failed to fetch'))
      await next.restore()
      expect(kept()[ANAS]).toBe(TEAM)
      await next.forgetRemembered()
      forgotten()
    }
  })

  it('when a page finds no session at all, as after one that stopped halfway through an ending', async () => {
    for (const outlivesExpiry of [false, true]) {
      browser()
      const { page } = await chosen({ outlivesExpiry })
      await page.sessionVault.clearLocalSession((await page.sessionVault.loadLocalSession())!.id)
      await vi.waitFor(() => expect(page.session.phase).toBe('signed-out'))
      await settle(20)
      storage.setItem(ANAS, TEAM)
      await (await tab({ outlivesExpiry })).restore()
      forgotten()
    }
  })

  it('when somebody else signs in on this browser, though her tab chooses again before it hears of it', async () => {
    for (const outlivesExpiry of [false, true]) {
      browser()
      const { page } = await chosen({ outlivesExpiry })
      const beas = await tab({ outlivesExpiry })
      // As soon as Bea's session began, before the browser stored it: Ana's tab has not heard of it.
      const seen: unknown[] = []
      const stop = watch(() => beas.session.phase, () => queueMicrotask(() => {
        seen.push(kept())
        page.selectWorkspace(OTHER_TEAM)
        seen.push(kept())
      }), { flush: 'sync' })
      await signIn(beas, bea)
      stop()
      expect(seen).toEqual([{}, { [ANAS]: OTHER_TEAM }])
      beas.selectWorkspace(TEAM)
      await vi.waitFor(() => expect(page.session.phase).toBe('signed-out'))
      await vi.waitFor(() => expect(kept()).toEqual({ [BEAS]: TEAM }))
      // Ana's tab, settling late, leaves Bea's alone.
      await settle(20)
      expect(kept()).toEqual({ [BEAS]: TEAM })
    }
  })

  it('with the account key an edition’s own sign-in wipes, which ends no session of the core’s', async () => {
    const { page } = await chosen()
    page.showSignIn()
    expect(kept()[ANAS]).toBe(TEAM)
    await page.vault.wipeAccountKey()
    forgotten()
  })

  it('where the browser refuses its database, and a local storage that refuses never keeps anyone signed in', async () => {
    vi.stubGlobal('indexedDB', undefined)
    let { page } = await chosen()
    expect(page.session.notRemembered).toBe(true)
    await page.signOut()
    forgotten()

    // One entry it refuses to remove: the others go.
    browser()
    page = (await chosen()).page
    vi.stubGlobal('localStorage', { ...storage, get length() { return storage.length }, removeItem: (key: string) => { if (key === ANAS) throw new DOMException('denied', 'SecurityError'); storage.removeItem(key) } })
    await page.signOut()
    expect(page.session.phase).toBe('signed-out')
    expect(kept()).toEqual({ [ANAS]: TEAM })

    // No local storage to read at all: the session and the account key go all the same, and signing in goes on.
    browser()
    const last = await chosen()
    page = last.page
    vi.stubGlobal('localStorage', { get length(): number { throw new DOMException('denied', 'SecurityError') } })
    await page.signOut()
    expect(page.session.phase).toBe('signed-out')
    expect(await page.sessionVault.loadLocalSession()).toBeNull()
    expect(await holdsKey(last.user)).toBe(false)
    await signIn(page)
    expect(page.session.phase).toBe('ready')
  })
})

describe('the workspace last chosen, past a session that merely expired', () => {
  /** Ana's session refused once the server's clock passed its expiry, in the middle of use, with what an earlier release kept beside hers. */
  async function expired(outlivesExpiry: boolean) {
    daemon()
    const page = await tab({ outlivesExpiry })
    const user = await signIn(page)
    page.selectWorkspace(TEAM)
    storage.setItem(SOMEBODYS, OTHER_TEAM)
    refusing(2 * EXPIRES_IN)
    await expect(page.authorized(token => page.me(token))).rejects.toMatchObject({ code: 'unauthorized' })
    return { page, user }
  }

  it('stays beside the account key the edition keeps, hers alone, for her next sign-in', async () => {
    const { page, user } = await expired(true)
    await vi.waitFor(() => expect(kept()).toEqual({ [ANAS]: TEAM }))
    await settle(20)
    expect(await holdsKey(user)).toBe(true)
    // The next page finds no session, and keeps both.
    const next = await tab({ outlivesExpiry: true })
    await next.restore()
    expect(next.session.phase).toBe('signed-out')
    expect(kept()).toEqual({ [ANAS]: TEAM })
    // She signs in again, by the identity alone: the key is hers, and so is the workspace.
    daemon()
    await next.adoptSession(reply('tok_second_000000000000000000000000000000000', user))
    expect(next.session.keyed).toBe(true)
    await next.loadWorkspaces()
    expect(next.workspaces.currentID).toBe(TEAM)
    // It goes when she signs out, as ever.
    await next.signOut()
    expect(kept()).toEqual({})
    expect(page.session.phase).toBe('signed-out')
  })

  it('stays for a page that loads after the expiry, and for a tab another one told of it', async () => {
    daemon()
    const page = await tab({ outlivesExpiry: true })
    const user = await signIn(page)
    page.selectWorkspace(TEAM)
    storage.setItem(SOMEBODYS, OTHER_TEAM)
    const next = await tab({ outlivesExpiry: true })
    refusing(2 * EXPIRES_IN)
    await next.restore()
    expect(next.session.phase).toBe('signed-out')
    await vi.waitFor(() => expect(page.session.phase).toBe('signed-out'))
    await settle(20)
    expect(kept()).toEqual({ [ANAS]: TEAM })
    expect(await holdsKey(user)).toBe(true)
  })

  it('goes once somebody else signs in, with her account key', async () => {
    const { user } = await expired(true)
    await vi.waitFor(() => expect(kept()).toEqual({ [ANAS]: TEAM }))
    await settle(20)
    daemon()
    await signIn(await tab({ outlivesExpiry: true }), bea)
    expect(kept()).toEqual({})
    expect(await holdsKey(user)).toBe(false)
  })

  it('goes with the account key where the edition keeps none past it', async () => {
    const { user } = await expired(false)
    expect(kept()).toEqual({})
    expect(await holdsKey(user)).toBe(false)
  })

  it('goes where no account key outlived it', async () => {
    daemon()
    const page = await tab({ outlivesExpiry: true })
    await page.adoptSession(reply())
    await page.loadWorkspaces()
    page.selectWorkspace(TEAM)
    refusing(15 * 86_400)
    await expect(page.authorized(token => page.me(token))).rejects.toMatchObject({ code: 'unauthorized' })
    await vi.waitFor(() => expect(kept()).toEqual({}))
  })

  it('leaves alone what a session begun since chose, when the one that ended is settled late', async () => {
    // The event stream's refusal has no Date, so the page asks the server again, whose answer is slow.
    for (const past of [false, true]) {
      browser()
      const at = Date.now()
      let answer: (response: Response) => void = () => {}
      const slow = new Promise<Response>(resolve => { answer = resolve })
      const first = `tok_${crypto.randomUUID()}`
      daemon(({ path, token }) => path === '/v1/auth/me' && token === first ? slow : undefined)
      const page = await tab({ outlivesExpiry: true })
      await signIn(page, ana, first)
      const ended = (await page.sessionVault.loadLocalSession())!.id
      page.selectWorkspace(TEAM)
      await expect(page.authorized(() => Promise.reject(new page.ApiError('unauthorized')))).rejects.toMatchObject({ code: 'unauthorized' })
      const other = await tab({ outlivesExpiry: true })
      await signIn(other)
      other.selectWorkspace(OTHER_TEAM)
      answer(failure('unauthorized', 401, { Date: new Date(at + (past ? 2 * EXPIRES_IN * 1000 : 0)).toUTCString() }))
      await vi.waitFor(async () => expect(await page.sessionVault.localSessionWasCleared(ended)).toBe(true))
      await settle(20)
      expect(kept()).toEqual({ [ANAS]: OTHER_TEAM })
      vi.restoreAllMocks()
    }
  })
})
