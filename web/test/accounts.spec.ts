import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { nextTick, watch } from 'vue'
import { fromBase64URL } from '@thehappieco/kit/bytes'
import { importPrivateKey, type PrivateKey } from '@thehappieco/kit/hpke'
import { checkGrantShape, openGrant } from '@thehappieco/kit/profiles/mailie'
import type { Account, AddAccountRequest, SessionReply, User } from '../src/api/types'
import { draftRequest, emptyDraft } from '../src/ui/accountDraft'
import { REASON_MAILBOX_REFUSED, REASON_NOT_GRANTED, REASON_TOKEN_REJECTED } from '../src/ui/reasons'
import { account, ana, failure, freshModules, json, keepKeyHere, now, reply, type Route, serve, settle, stubPage, withAccountKey } from './support'

// Fresh modules per test: the session and the accounts store are module
// state, and the point of several tests is what happens when they change.
// The person's browser holds their account key, unless keyHere says not.
async function signedIn(route: Route, signedInAs: SessionReply = reply(), keyHere = true) {
  await freshModules()
  const session = await import('../src/state/session')
  const store = await import('../src/state/accounts')
  const stepUp = await import('../src/state/stepUp')
  const fetch = serve(request => {
    if (request.path === '/v1/auth/login') return json(reply())
    if (request.path === '/v1/auth/logout') return new Response(null, { status: 204 })
    // A server without workspaces: every list is the person's whole.
    if (request.path === '/v1/workspaces') return failure('not_found', 404)
    return route(request)
  })
  if (keyHere) await keepKeyHere(signedInAs.user)
  await session.adoptSession(signedInAs)
  // Only timers the polling uses are faked; IndexedDB runs on setImmediate.
  vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout', 'setInterval', 'clearInterval', 'Date'] })
  const navigate = vi.fn()
  store.navigation.assign = navigate
  return { session, store, stepUp, fetch, navigate }
}

/** A person with a real account key: the public half the server serves, and the private half only their browser holds. */
async function linker(): Promise<{ user: User; account: PrivateKey }> {
  const { user, raw } = await withAccountKey(ana)
  return { user, account: await importPrivateKey(raw) }
}

/** The mailbox's first key a link sent opens for its linker, at epoch 1, to the private half of the public key it sent: answers the mailbox key. */
async function opensForLinker(body: AddAccountRequest, person: { user: User; account: PrivateKey }): Promise<Uint8Array> {
  const grant = fromBase64URL(body.grant!, 88)
  checkGrantShape(grant, 1)
  return openGrant(person.account, body.namespace!, person.user.seal_id!, 1, fromBase64URL(body.public_key!, 32), grant)
}

/** A person's link carries exactly these fields beside the details: the first key, never a private one. */
const KEY_FIELDS = ['grant', 'namespace', 'public_key']

const polls = (fetch: ReturnType<typeof serve>, id = 'acc_0000000000000001') =>
  fetch.mock.calls.filter(([url, init]) => String(url).endsWith(`/v1/accounts/${id}`) && (init?.method ?? 'GET') === 'GET').length

const loopback = () => ({ flow: 'loopback', auth_url: 'https://accounts.google.com/o/oauth2/v2/auth?state=x', state: 'x', expires_at: now() + 600 })

const starts = (fetch: ReturnType<typeof serve>) => fetch.mock.calls.filter(([url]) => String(url).endsWith('/oauth/start')).length
const deletes = (fetch: ReturnType<typeof serve>) => fetch.mock.calls.filter(([, init]) => init?.method === 'DELETE').map(([url]) => String(url))

/** A daemon that creates one pending Gmail account and then answers polls from a script. */
function daemon(states: Account['state'][], flow: object = loopback()) {
  const script = [...states]
  return (({ path, method }) => {
    if (path === '/v1/accounts' && method === 'POST') return json({ account: account(), auth: flow }, 201)
    if (path === '/v1/accounts/acc_0000000000000001' && method === 'DELETE') return new Response(null, { status: 204 })
    if (path === '/v1/accounts/acc_0000000000000001') return json(account({ state: script.length > 1 ? script.shift()! : script[0]! }))
    return failure('not_found', 404)
  }) satisfies Route
}

beforeEach(() => { stubPage() })
afterEach(() => { vi.useRealTimers(); vi.restoreAllMocks(); vi.unstubAllGlobals() })

describe('waiting for a provider', () => {
  it('asks for the account every 3 seconds until it is active, and never sooner', async () => {
    const { store, fetch } = await signedIn(daemon(['pending_auth', 'pending_auth', 'active']))
    await store.connectOAuthAccount({ provider: 'gmail', email: 'suporte@example.test' })
    expect(store.connect.phase).toBe('waiting')
    expect(store.connect.authURL).toMatch(/^https:\/\/accounts\.google\.com\//)
    await vi.advanceTimersByTimeAsync(2_900)
    expect(polls(fetch)).toBe(0)
    await vi.advanceTimersByTimeAsync(100)
    expect(polls(fetch)).toBe(1)
    await vi.advanceTimersByTimeAsync(6_000)
    expect(polls(fetch)).toBe(3)
    expect(store.connect.phase).toBe('done')
    await vi.advanceTimersByTimeAsync(30_000)
    expect(polls(fetch)).toBe(3)
  })

  it('stops and says so when the account fails', async () => {
    const { store, fetch } = await signedIn(daemon(['pending_auth', 'error']))
    await store.connectOAuthAccount({ provider: 'gmail', email: 'suporte@example.test' })
    await vi.advanceTimersByTimeAsync(6_000)
    expect(store.connect.phase).toBe('failed')
    expect(store.connect.failure).toEqual({ op: 'wait-auth', code: 'flow_failed', account: { provider: 'gmail', email: 'suporte@example.test', state: 'error' } })
    await vi.advanceTimersByTimeAsync(30_000)
    expect(polls(fetch)).toBe(2)
  })

  it('says why the consent failed when the account records a reason the console knows', async () => {
    const { store } = await signedIn(({ path, method }) => {
      if (path === '/v1/accounts' && method === 'POST') return json({ account: account(), auth: loopback() }, 201)
      return json(account({ state: 'error', state_reason: REASON_NOT_GRANTED }))
    })
    const { describe: describeFailure } = await import('../src/ui/errors')
    await store.connectOAuthAccount({ provider: 'gmail', email: 'suporte@example.test' })
    await vi.advanceTimersByTimeAsync(3_000)
    expect(store.connect.phase).toBe('failed')
    expect(store.connect.failure).toEqual({ op: 'wait-auth', code: 'flow_failed', account: { provider: 'gmail', email: 'suporte@example.test', state: 'error', state_reason: REASON_NOT_GRANTED } })
    expect(describeFailure(store.connect.failure!)).toBe('Google did not give Mailie access to this mailbox. Try again and, on Google’s screen, allow access to Gmail (tick the box if one is shown).')
  })

  it('says which account to choose when a re-authorization was refused by the mail server again', async () => {
    const existing = account({ provider: 'microsoft', email: 'ana.souza@example.test', state: 'needs_reauth', state_reason: REASON_TOKEN_REJECTED })
    let polled = 0
    const { store } = await signedIn(({ path }) => {
      if (path.endsWith('/oauth/start')) return json(loopback())
      // Pending while the person is at the provider, then a failed consent:
      // the new grant does not open the mailbox either.
      return json(++polled === 1 ? { ...existing, state: 'pending_auth', state_reason: undefined } : { ...existing, state: 'error', state_reason: REASON_MAILBOX_REFUSED })
    })
    const { describe: describeFailure } = await import('../src/ui/errors')
    await store.resumeAuthorization(existing)
    await vi.advanceTimersByTimeAsync(6_000)
    expect(store.connect.phase).toBe('failed')
    expect(describeFailure(store.connect.failure!)).toBe('The mail server refused this authorization. Try again and choose the account ana.souza@example.test on Microsoft’s sign-in screen. If you already did, check that IMAP is turned on for this mailbox.')
  })

  it('stops when the flow window closes', async () => {
    const { store, fetch } = await signedIn(daemon(['pending_auth'], { ...loopback(), expires_at: now() + 5 }))
    await store.connectOAuthAccount({ provider: 'gmail', email: 'suporte@example.test' })
    await vi.advanceTimersByTimeAsync(6_000)
    expect(store.connect.failure).toEqual({ op: 'wait-auth', code: 'flow_expired' })
    const asked = polls(fetch)
    await vi.advanceTimersByTimeAsync(30_000)
    expect(polls(fetch)).toBe(asked)
  })

  it('stops the moment the person signs out, and forgets their accounts', async () => {
    const { session, store, fetch } = await signedIn(daemon(['pending_auth']))
    await store.connectOAuthAccount({ provider: 'gmail', email: 'suporte@example.test' })
    await vi.advanceTimersByTimeAsync(3_000)
    expect(polls(fetch)).toBe(1)
    await session.signOut()
    expect(store.connect.phase).toBe('idle')
    expect(store.accounts.list).toEqual([])
    await vi.advanceTimersByTimeAsync(60_000)
    expect(polls(fetch)).toBe(1)
  })

  it('waits as long as a rate limit asks before asking again', async () => {
    let asked = 0
    const { store, fetch } = await signedIn(request => {
      if (request.path === '/v1/accounts/acc_0000000000000001' && ++asked === 1) return failure('rate_limited', 429, { 'Retry-After': '10' })
      return daemon(['pending_auth'])(request)
    })
    await store.connectOAuthAccount({ provider: 'gmail', email: 'suporte@example.test' })
    await vi.advanceTimersByTimeAsync(3_000)
    expect(polls(fetch)).toBe(1)
    await vi.advanceTimersByTimeAsync(9_000)
    expect(polls(fetch)).toBe(1)
    await vi.advanceTimersByTimeAsync(1_000)
    expect(polls(fetch)).toBe(2)
    expect(store.connect.phase).toBe('waiting')
  })

  it('does not mistake an account that was already failing for a new failure', async () => {
    const failing = account({ state: 'error', state_reason: 'consent denied' })
    const { store, fetch } = await signedIn(({ path }) => {
      if (path.endsWith('/oauth/start')) return json(loopback())
      return json(polls(fetch) < 3 ? failing : account({ state: 'active' }))
    })
    await store.resumeAuthorization(failing)
    await vi.advanceTimersByTimeAsync(6_000)
    expect(store.connect.phase).toBe('waiting')
    await vi.advanceTimersByTimeAsync(3_000)
    expect(store.connect.phase).toBe('done')
  })
})

describe('an account removed while it was being authorized', () => {
  it('drops its card and does not offer to try again', async () => {
    const existing = account({ state: 'needs_reauth' })
    let polled = 0
    const { store, fetch } = await signedIn(({ path, method }) => {
      if (path === '/v1/accounts' && method === 'GET') return json([existing])
      if (path.endsWith('/oauth/start')) return json(loopback())
      // Removed in another browser after the first poll.
      if (path === '/v1/accounts/acc_0000000000000001' && ++polled === 1) return json(existing)
      return failure('not_found', 404)
    })
    await store.loadAccounts()
    await store.resumeAuthorization(existing)
    await vi.advanceTimersByTimeAsync(6_000)
    expect(store.connect.failure).toEqual({ op: 'wait-auth', code: 'not_found' })
    expect(store.accounts.list).toEqual([])
    expect(await store.retryConnect()).toBe(false)
    expect(starts(fetch)).toBe(1)
  })

  it('drops its card when consent cannot even start for it', async () => {
    const existing = account({ state: 'error' })
    const { store } = await signedIn(({ path, method }) => path === '/v1/accounts' && method === 'GET' ? json([existing]) : failure('not_found', 404))
    await store.loadAccounts()
    await store.resumeAuthorization(existing)
    expect(store.connect.failure).toEqual({ op: 'start-auth', code: 'not_found' })
    expect(store.accounts.list).toEqual([])
  })
})

describe('an add the server half made', () => {
  /** The server stored the pending row, then failed to start consent. */
  function halfMade(code: string, status: number) {
    return (({ path, method }) => {
      if (path === '/v1/accounts' && method === 'POST') return failure(code, status)
      if (path === '/v1/accounts' && method === 'GET') return json([account()])
      if (path.endsWith('/oauth/start')) return json(loopback())
      if (method === 'DELETE') return new Response(null, { status: 204 })
      return json(account())
    }) satisfies Route
  }

  it('finds the pending account left behind, so Try again resumes it and closing removes it', async () => {
    const { store, fetch } = await signedIn(halfMade('internal', 500))
    await store.connectOAuthAccount({ provider: 'gmail', email: 'Suporte@Example.test ' })
    expect(store.connect.failure).toEqual({ op: 'add-account', code: 'internal' })
    expect(store.accounts.list.map(item => item.email)).toEqual(['suporte@example.test'])
    expect(await store.retryConnect()).toBe(true)
    expect(starts(fetch)).toBe(1)
    expect(store.connect.phase).toBe('waiting')
    store.cancelConnect()
    await vi.advanceTimersByTimeAsync(0)
    expect(deletes(fetch)).toEqual([expect.stringMatching(/\/v1\/accounts\/acc_0000000000000001\?confirm=acc_0000000000000001$/)])
  })

  it('shows an address that was already there, but never takes it over', async () => {
    const { store, fetch } = await signedIn(halfMade('conflict', 409))
    await store.connectOAuthAccount({ provider: 'gmail', email: 'suporte@example.test' })
    expect(store.connect.failure).toEqual({ op: 'add-account', code: 'conflict' })
    expect(store.accounts.list).toHaveLength(1)
    expect(await store.retryConnect()).toBe(false)
    store.cancelConnect()
    await vi.advanceTimersByTimeAsync(0)
    expect(deletes(fetch)).toEqual([])
    expect(starts(fetch)).toBe(0)
  })

  it('does not look for a row when the request was refused before anything was stored', async () => {
    const { store, fetch } = await signedIn(halfMade('bad_request', 400))
    await store.connectOAuthAccount({ provider: 'gmail', email: 'suporte@example.test' })
    expect(store.connect.failure).toEqual({ op: 'add-account', code: 'bad_request' })
    expect(fetch.mock.calls.some(([url, init]) => String(url).endsWith('/v1/accounts') && (init?.method ?? 'GET') === 'GET')).toBe(false)
    expect(store.accounts.list).toEqual([])
  })
})

describe('abandoning a connection', () => {
  it('removes the account the attempt created, and stops asking about it', async () => {
    const { store, fetch } = await signedIn(daemon(['pending_auth']))
    await store.connectOAuthAccount({ provider: 'gmail', email: 'suporte@example.test' })
    store.cancelConnect()
    await vi.advanceTimersByTimeAsync(0)
    const deletes = fetch.mock.calls.filter(([, init]) => init?.method === 'DELETE').map(([url]) => String(url))
    expect(deletes).toEqual([expect.stringMatching(/\/v1\/accounts\/acc_0000000000000001\?confirm=acc_0000000000000001$/)])
    expect(store.accounts.list).toEqual([])
    await vi.advanceTimersByTimeAsync(30_000)
    expect(polls(fetch)).toBe(0)
  })

  it('never removes an existing account whose re-authorization was abandoned', async () => {
    const existing = account({ state: 'needs_reauth' })
    const { store, fetch } = await signedIn(({ path }) => path.endsWith('/oauth/start') ? json(loopback()) : json(existing))
    await store.resumeAuthorization(existing)
    store.cancelConnect()
    await vi.advanceTimersByTimeAsync(0)
    expect(fetch.mock.calls.some(([, init]) => init?.method === 'DELETE')).toBe(false)
  })

  it('removes a mailbox a trip left only while it never connected, never one that connected since and needs attention now', async () => {
    let shown = account()
    const { store, fetch } = await signedIn(({ path, method }) => {
      if (method === 'DELETE') return new Response(null, { status: 204 })
      return path === '/v1/accounts/acc_0000000000000001' ? json(shown) : failure('not_found', 404)
    })
    // Connected once: its grant revoked at the provider, its client gone, or authorized again (pending once more), it stays.
    for (const left of [
      account({ state: 'needs_reauth', connected: true }),
      account({ state: 'error', state_reason: 'client_missing', connected: true }),
      account({ state: 'pending_auth', connected: true }),
      account({ state: 'active', connected: true }),
    ]) {
      shown = left
      await store.removeUnconnected(left.id)
      expect(deletes(fetch), left.state).toEqual([])
    }
    // Never connected: pending its authorization, or failed (the consent declined), it goes.
    for (const left of [account({ state: 'pending_auth', connected: false }), account({ state: 'error', connected: false })]) {
      shown = left
      await store.removeUnconnected(left.id)
    }
    expect(deletes(fetch)).toHaveLength(2)
  })
})

describe('a page the browser restores from its back/forward cache', () => {
  const web = { flow: 'web', auth_url: 'https://login.microsoftonline.com/common/oauth2/v2.0/authorize?state=x', state: 'x', expires_at: now() + 600 }
  function restores() {
    const shown: ((event: { persisted: boolean }) => void)[] = []
    vi.stubGlobal('window', { addEventListener: (type: string, listener: (event: { persisted: boolean }) => void) => { if (type === 'pageshow') shown.push(listener) } })
    return () => { for (const listener of shown) listener({ persisted: true }) }
  }

  it('keeps an attempt that created its mailbox, as one that came back: Try again resumes it, and closing removes it', async () => {
    const restore = restores()
    const { store, fetch, navigate } = await signedIn(({ path, method }) => {
      if (path === '/v1/accounts' && method === 'POST') return json({ account: account({ provider: 'microsoft', email: 'compartilhada@example.test' }), auth: web }, 201)
      if (path.endsWith('/oauth/start')) return json(web)
      if (method === 'DELETE') return new Response(null, { status: 204 })
      return json(account({ provider: 'microsoft', email: 'compartilhada@example.test' }))
    })
    await store.connectOAuthAccount({ provider: 'microsoft', email: 'compartilhada@example.test' })
    expect(store.connect.phase).toBe('redirecting')
    restore()
    expect(store.connect).toMatchObject({ phase: 'failed', provider: 'microsoft', email: 'compartilhada@example.test', accountID: 'acc_0000000000000001', created: true })
    expect(store.connect.failure).toEqual({ op: 'wait-auth', code: 'came_back' })
    // Try again goes back to the provider for the same mailbox, still this attempt's.
    expect(await store.retryConnect()).toBe(true)
    expect(starts(fetch)).toBe(1)
    expect(navigate).toHaveBeenCalledTimes(2)
    restore()
    expect(store.connect).toMatchObject({ phase: 'failed', accountID: 'acc_0000000000000001', created: true })
    store.cancelConnect()
    await vi.advanceTimersByTimeAsync(0)
    expect(deletes(fetch)).toEqual([expect.stringMatching(/\/v1\/accounts\/acc_0000000000000001\?confirm=acc_0000000000000001$/)])
  })

  it('keeps a resumed authorization as one that came back, and never removes its mailbox when it is closed', async () => {
    const restore = restores()
    const existing = account({ provider: 'microsoft', state: 'needs_reauth', connected: true })
    const { store, fetch } = await signedIn(({ path }) => path.endsWith('/oauth/start') ? json(web) : json(existing))
    await store.resumeAuthorization(existing)
    expect(store.connect.phase).toBe('redirecting')
    restore()
    expect(store.connect).toMatchObject({ phase: 'failed', accountID: existing.id, created: false, failure: { op: 'wait-auth', code: 'came_back' } })
    store.cancelConnect()
    await vi.advanceTimersByTimeAsync(0)
    expect(deletes(fetch)).toEqual([])
  })
})

describe('leaving for the provider', () => {
  it('notes which mailbox it was for, then goes to the provider page', async () => {
    const web = { flow: 'web', auth_url: 'https://login.microsoftonline.com/common/oauth2/v2.0/authorize?state=x', state: 'x', expires_at: now() + 600 }
    const { store, navigate } = await signedIn(daemon(['pending_auth'], web))
    await store.connectOAuthAccount({ provider: 'microsoft', email: 'ana.souza@example.test' })
    expect(store.connect.phase).toBe('redirecting')
    expect(navigate).toHaveBeenCalledWith(web.auth_url)
    expect(JSON.parse(sessionStorage.getItem('mailie.oauthStart')!)).toMatchObject({ account_id: 'acc_0000000000000001', provider: 'microsoft', email: 'ana.souza@example.test' })
  })

  it('notes the path of the page it left from, never its query or fragment, for the return to come back to', async () => {
    stubPage('/settings/mailboxes?workspace=wsp_000000000000bbbb#add')
    const web = { flow: 'web', auth_url: 'https://accounts.google.com/o/oauth2/v2/auth?state=x', state: 'x', expires_at: now() + 600 }
    const { store, navigate } = await signedIn(daemon(['pending_auth'], web))
    await store.connectOAuthAccount({ provider: 'gmail', email: 'suporte@example.test' })
    expect(navigate).toHaveBeenCalledWith(web.auth_url)
    const kept = sessionStorage.getItem('mailie.oauthStart')!
    expect(JSON.parse(kept)).toMatchObject({ account_id: 'acc_0000000000000001', back: '/settings/mailboxes' })
    expect(kept).not.toContain('wsp_')
    expect(kept).not.toContain('add')
  })

  it.each(['javascript:alert(1)', 'http://accounts.google.com/', 'https://user:pass@evil.example/', 'not a url'])('never sends the page to %s', async auth_url => {
    const { store, navigate } = await signedIn(daemon(['pending_auth'], { flow: 'web', auth_url, state: 'x', expires_at: now() + 600 }))
    await store.connectOAuthAccount({ provider: 'gmail', email: 'suporte@example.test' })
    expect(navigate).not.toHaveBeenCalled()
    expect(store.connect.failure).toEqual({ op: 'start-auth', code: 'flow_unsupported' })
  })
})

describe('flows the person finishes elsewhere', () => {
  it('shows a device code and its https page, then waits like any other flow', async () => {
    const device = { flow: 'device', user_code: 'ABCD-EFGH', verification_uri: 'https://microsoft.com/devicelogin', state: 'x', expires_at: now() + 900 }
    const { store, fetch } = await signedIn(daemon(['pending_auth', 'active'], device))
    await store.connectOAuthAccount({ provider: 'microsoft', email: 'ana.souza@example.test' })
    expect(store.connect).toMatchObject({ phase: 'waiting', flow: 'device', userCode: 'ABCD-EFGH', verificationURI: 'https://microsoft.com/devicelogin' })
    await vi.advanceTimersByTimeAsync(6_000)
    expect(polls(fetch)).toBe(2)
    expect(store.connect.phase).toBe('done')
  })

  it('refuses the pasted flow, which needs a terminal to paste into', async () => {
    const { store, fetch } = await signedIn(daemon(['pending_auth'], { flow: 'pasted', auth_url: 'https://accounts.google.com/o/oauth2/v2/auth', state: 'x', expires_at: now() + 600 }))
    await store.connectOAuthAccount({ provider: 'gmail', email: 'suporte@example.test' })
    expect(store.connect.failure).toEqual({ op: 'start-auth', code: 'flow_unsupported' })
    await vi.advanceTimersByTimeAsync(30_000)
    expect(polls(fetch)).toBe(0)
  })
})

describe('a password account', () => {
  it('ends active, or with nothing stored and a reason', async () => {
    let refuse = true
    const { store } = await signedIn(({ path, body }) => {
      if (path !== '/v1/accounts') return failure('not_found', 404)
      if (refuse) return failure('bad_request', 400)
      return json({ account: account({ provider: 'imap', auth_kind: 'password', state: 'active', email: (body as { email: string }).email }) }, 201)
    })
    const body = { email: 'vendas@example.test', provider: 'imap' as const, password: 'app-password', imap_host: 'imap.example.test', imap_port: 993, smtp_host: 'smtp.example.test', smtp_port: 465, smtp_tls: 'implicit' as const }
    expect(await store.connectPasswordAccount(body)).toBe(false)
    expect(store.connect.failure).toEqual({ op: 'test-login', code: 'bad_request' })
    expect(store.accounts.list).toEqual([])
    refuse = false
    expect(await store.connectPasswordAccount(body)).toBe(true)
    expect(store.connect.phase).toBe('done')
    expect(store.accounts.list.map(item => item.state)).toEqual(['active'])
  })
})

describe('an iCloud account', () => {
  it('is sent as its address and password alone, and a refusal is described as iCloud’s', async () => {
    const sent: unknown[] = []
    let refuse = true
    const { store } = await signedIn(({ path, body }) => {
      if (path !== '/v1/accounts') return failure('not_found', 404)
      sent.push(body)
      if (refuse) return failure('bad_request', 400)
      return json({ account: account({ provider: 'icloud', auth_kind: 'password', state: 'active', email: 'ana@icloud.com', save_sent_copy: true }) }, 201)
    })
    const body = draftRequest('icloud', { ...emptyDraft(), email: 'ana@icloud.com', password: 'abcd-efgh-ijkl-mnop', imapHost: 'imap.icloud.com', smtpHost: 'smtp.icloud.com' })
    expect(await store.connectPasswordAccount(body)).toBe(false)
    expect(store.connect.failure).toEqual({ op: 'test-login-icloud', code: 'bad_request' })
    expect(store.accounts.list).toEqual([])
    // Nothing was stored, so Try again goes back to the form rather than resuming anything.
    expect(await store.retryConnect()).toBe(false)
    expect(store.connect.phase).toBe('idle')
    refuse = false
    expect(await store.connectPasswordAccount(body)).toBe(true)
    expect(sent).toEqual([
      { email: 'ana@icloud.com', provider: 'icloud', password: 'abcd-efgh-ijkl-mnop', public_key: expect.any(String), namespace: expect.any(String), grant: expect.any(String) },
      { email: 'ana@icloud.com', provider: 'icloud', password: 'abcd-efgh-ijkl-mnop', public_key: expect.any(String), namespace: expect.any(String), grant: expect.any(String) },
    ])
    expect(store.connect.phase).toBe('done')
    expect(store.accounts.list.map(item => item.provider)).toEqual(['icloud'])
  })
})

describe('listing an account’s folders', () => {
  it('asks for the account again before reporting a refused listing, so the sheet already knows it needs authorizing', async () => {
    const { store, fetch } = await signedIn(({ path, method }) => {
      if (path === '/v1/accounts' && method === 'GET') return json([account({ state: 'active' })])
      if (path.endsWith('/folders')) return failure('conflict', 409)
      return json(account({ state: 'needs_reauth', state_reason: REASON_TOKEN_REJECTED }))
    })
    await store.loadAccounts()
    const seen: Account['state'][] = []
    const stop = watch(() => store.accounts.folders['acc_0000000000000001']?.failure, found => { if (found) seen.push(store.accounts.list[0]!.state) }, { flush: 'sync' })
    await store.loadFolders('acc_0000000000000001')
    stop()
    expect(seen).toEqual(['needs_reauth'])
    expect(store.accounts.folders['acc_0000000000000001']).toMatchObject({ loading: false, failure: { op: 'folders', code: 'conflict' } })
    expect(store.accounts.list[0]).toMatchObject({ state: 'needs_reauth', state_reason: REASON_TOKEN_REJECTED })
    expect(polls(fetch)).toBe(1)
  })

  it('does not ask for the account again when the listing failed for another reason', async () => {
    const { store, fetch } = await signedIn(({ path, method }) => {
      if (path === '/v1/accounts' && method === 'GET') return json([account({ state: 'active' })])
      if (path.endsWith('/folders')) return failure('unavailable', 503)
      return json(account({ state: 'active' }))
    })
    await store.loadAccounts()
    await store.loadFolders('acc_0000000000000001')
    expect(store.accounts.folders['acc_0000000000000001']?.failure).toEqual({ op: 'folders', code: 'unavailable' })
    expect(polls(fetch)).toBe(0)
  })
})

describe('the accounts list', () => {
  it('drops a reply that arrives after the person signed out', async () => {
    let answer: ((response: Response) => void) | undefined
    const { session, store } = await signedIn(() => new Promise<Response>(resolve => { answer = resolve }))
    const loading = store.loadAccounts()
    // The list is asked for once the workspaces are known (none, on this server).
    await vi.waitFor(() => expect(answer).toBeTypeOf('function'))
    await session.signOut()
    answer!(json([account({ email: 'someone.else@example.test' })]))
    await loading
    expect(store.accounts.list).toEqual([])
    expect(store.accounts.loaded).toBe(false)
  })

  it('treats removing an account that is already gone as done', async () => {
    const { store } = await signedIn(({ method }) => method === 'DELETE' ? failure('not_found', 404) : json([account()]))
    await store.loadAccounts()
    expect(await store.removeAccount('acc_0000000000000001')).toBe(true)
    expect(store.accounts.list).toEqual([])
    expect(store.accounts.notice).toEqual({ kind: 'removed', email: 'suporte@example.test' })
  })

  it('says a removal through the live region, not only on screen', async () => {
    const { store } = await signedIn(({ method }) => method === 'DELETE' ? new Response(null, { status: 204 }) : json([account()]))
    const { announcement } = await import('../src/ui/announce')
    await store.loadAccounts()
    await store.removeAccount('acc_0000000000000001')
    await nextTick()
    expect(announcement.value).toBe('suporte@example.test was removed from Mailie.')
  })

  it('says until when a removed mailbox is kept, and that one that never connected was deleted at once', async () => {
    let purged = false
    const { store } = await signedIn(({ method, path }) => method === 'DELETE'
      ? json(purged ? { account_id: path.split('/').at(-1), purged: true } : { account_id: path.split('/').at(-1), purged: false, purge_after: 1_792_592_000 })
      : json([account({ state: 'active' }), account({ id: 'acc_0000000000000002', email: 'novo@example.test' })]))
    const { announcement } = await import('../src/ui/announce')
    await store.loadAccounts()
    expect(await store.removeAccount('acc_0000000000000001')).toBe(true)
    expect(store.accounts.notice).toEqual({ kind: 'removed', email: 'suporte@example.test', keptUntil: 1_792_592_000 })
    await nextTick()
    expect(announcement.value).toMatch(/^suporte@example\.test was removed\. Mailie keeps it until .*2026: until then it can be recovered, under Removed mailboxes\.$/)
    purged = true
    expect(await store.removeAccount('acc_0000000000000002')).toBe(true)
    expect(store.accounts.notice).toEqual({ kind: 'removed', email: 'novo@example.test' })
    expect(store.accounts.list).toEqual([])
  })

  it('survives a password change, which replaces the token but not the person', async () => {
    const { session, store } = await signedIn(({ path }) => {
      if (path === '/v1/accounts') return json([account({ state: 'active' })])
      if (path === '/v1/providers') return json([{ id: 'gmail', oauth: true, password: false, flows: ['web'] }])
      return failure('not_found', 404)
    })
    await store.loadAccounts()
    await store.loadProviders()
    const seen: string[] = []
    const stop = watch(session.identity, value => { seen.push(value) }, { flush: 'sync' })
    await session.replaceSession(reply('tok_second_000000000000000000000000000000000'), false)
    stop()
    expect(seen).toEqual([])
    expect(store.accounts.loaded).toBe(true)
    expect(store.accounts.list).toHaveLength(1)
    expect(store.accounts.providersLoaded).toBe(true)
  })
})

describe('linking a mailbox with its first key', () => {
  const imap = { email: 'vendas@example.test', provider: 'imap' as const, password: 'app-password', imap_host: 'imap.example.test', imap_port: 993, smtp_host: 'smtp.example.test', smtp_port: 465, smtp_tls: 'implicit' as const }
  const posted = (fetch: ReturnType<typeof serve>) => fetch.mock.calls
    .filter(([url, init]) => String(url).endsWith('/v1/accounts') && init?.method === 'POST')
    .map(([, init]) => JSON.parse(String(init!.body)) as AddAccountRequest)

  it('sends the key with the form, a fresh pair and namespace on every attempt, sealed to the linker alone', async () => {
    const person = await linker()
    let refuse = true
    const { store, fetch } = await signedIn(({ path, body }) => {
      if (path !== '/v1/accounts') return failure('not_found', 404)
      if (refuse) return failure('bad_request', 400)
      return json({ account: account({ provider: 'imap', auth_kind: 'password', state: 'active', email: (body as { email: string }).email }) }, 201)
    }, reply(undefined, person.user))
    expect(await store.connectPasswordAccount(imap)).toBe(false)
    refuse = false
    expect(await store.connectPasswordAccount(imap)).toBe(true)
    const [first, second] = posted(fetch)
    for (const body of [first!, second!]) {
      expect(Object.keys(body).filter(key => !(key in imap)).sort()).toEqual(KEY_FIELDS)
      expect(await opensForLinker(body, person)).toHaveLength(32)
    }
    expect(second!.public_key).not.toBe(first!.public_key)
    expect(second!.namespace).not.toBe(first!.namespace)
    // Another person's account key opens none of it.
    await expect(opensForLinker(second!, await linker().then(other => ({ ...other, user: person.user })))).rejects.toThrow()
  })

  it('sends the key with an OAuth link before leaving for the provider, and none when an abandoned link is resumed', async () => {
    const person = await linker()
    const web = { flow: 'web', auth_url: 'https://accounts.google.com/o/oauth2/v2/auth?state=x', state: 'x', expires_at: now() + 600 }
    const { store, fetch, navigate } = await signedIn(daemon(['pending_auth'], web), reply(undefined, person.user))
    await store.connectOAuthAccount({ provider: 'gmail', email: 'suporte@example.test' })
    expect(navigate).toHaveBeenCalledWith(web.auth_url)
    const [body] = posted(fetch)
    expect(Object.keys(body!).sort()).toEqual(['email', ...KEY_FIELDS, 'provider'].sort())
    expect(await opensForLinker(body!, person)).toHaveLength(32)
    await store.resumeAuthorization(account())
    const resumed = fetch.mock.calls.filter(([url]) => String(url).endsWith('/oauth/start')).map(([, init]) => JSON.parse(String(init!.body)))
    expect(resumed).toEqual([{}])
  })

  it('links nothing for a person without an account key, saying so before any step-up or request', async () => {
    const { store, stepUp, fetch } = await signedIn(daemon(['pending_auth']), reply(undefined, { ...ana, public_key: undefined }))
    await store.connectOAuthAccount({ provider: 'gmail', email: 'suporte@example.test' })
    expect(store.connect.failure).toEqual({ op: 'add-account', code: 'not_enrolled' })
    expect(await store.connectPasswordAccount(imap)).toBe(false)
    expect(store.connect.failure).toEqual({ op: 'test-login', code: 'not_enrolled' })
    expect(stepUp.stepUpPrompt.open).toBe(false)
    expect(posted(fetch)).toEqual([])
    const { describe: describeFailure } = await import('../src/ui/errors')
    expect(describeFailure(store.connect.failure!)).toBe('Your account has no account key yet. Ask the administrator of this server for a reset link to set one up, then try again.')
  })

  it('links nothing from a browser that does not hold the person’s account key, saying so before any step-up or request', async () => {
    const { store, stepUp, fetch } = await signedIn(daemon(['pending_auth']), { ...reply(), authenticated_at: 0 }, false)
    const oauth = store.connectOAuthAccount({ provider: 'gmail', email: 'suporte@example.test' })
    await settle()
    expect(stepUp.stepUpPrompt.open).toBe(false)
    await oauth
    expect(store.connect.failure).toEqual({ op: 'add-account', code: 'no_account_key' })
    const password = store.connectPasswordAccount(imap)
    await settle()
    expect(stepUp.stepUpPrompt.open).toBe(false)
    expect(await password).toBe(false)
    expect(store.connect.failure).toEqual({ op: 'test-login', code: 'no_account_key' })
    expect(posted(fetch)).toEqual([])
    const { describe: describeFailure } = await import('../src/ui/errors')
    expect(describeFailure(store.connect.failure!)).toBe('This browser does not hold your account key. Sign out, sign in again here, and try again.')
  })

  it('links nothing once this browser lost the account key, or the server names another one, since the page read it', async () => {
    const { session, store, fetch } = await signedIn(daemon(['pending_auth']))
    const vault = await import('../src/state/accountVault')
    // The storage cleared under the open page.
    await vault.wipeAccountKey()
    expect(session.session.keyed).toBe(true)
    expect(await store.connectPasswordAccount(imap)).toBe(false)
    expect(store.connect.failure).toEqual({ op: 'test-login', code: 'no_account_key' })
    expect(session.session.keyed).toBe(false)
    // The key is here again, but the server names a public key that is not its own.
    await keepKeyHere()
    const other = await linker()
    Object.assign(session.session, { keyed: true, user: other.user })
    expect(await store.connectPasswordAccount(imap)).toBe(false)
    expect(store.connect.failure).toEqual({ op: 'test-login', code: 'no_account_key' })
    expect(posted(fetch)).toEqual([])
  })

  it('asks for the step-up first when the session’s has less than two minutes left, and sends nothing until it is given', async () => {
    const person = await linker()
    const { session, store, stepUp, fetch } = await signedIn(daemon(['active']), { ...reply(undefined, person.user), authenticated_at: now() - 9 * 60 })
    const linking = store.connectOAuthAccount({ provider: 'gmail', email: 'suporte@example.test' })
    await vi.waitFor(() => expect(stepUp.stepUpPrompt.open).toBe(true))
    expect(posted(fetch)).toEqual([])
    // The prompt's step-up went through.
    session.steppedUp(person.user.id, now())
    stepUp.stepUpGiven()
    await linking
    expect(posted(fetch)).toHaveLength(1)
    expect(store.connect.phase).toBe('waiting')
  })

  it('leaves the form as it was, and sends nothing, when the step-up is closed', async () => {
    const person = await linker()
    const { store, stepUp, fetch } = await signedIn(daemon(['active']), { ...reply(undefined, person.user), authenticated_at: 0 })
    const linking = store.connectPasswordAccount(imap)
    await vi.waitFor(() => expect(stepUp.stepUpPrompt.open).toBe(true))
    stepUp.stepUpRefused()
    expect(await linking).toBe(false)
    expect(store.connect.phase).toBe('idle')
    expect(store.connect.failure).toBeNull()
    expect(posted(fetch)).toEqual([])
  })

  it('asks again and sends a new key when the server refuses a link whose step-up went stale on the way', async () => {
    const person = await linker()
    let refused = 0
    const { session, store, stepUp, fetch } = await signedIn(({ path, method }) => {
      if (path === '/v1/accounts' && method === 'POST' && ++refused === 1) {
        // The login took long enough for the step-up to pass its ten minutes.
        session.session.authenticatedAt = now() - 11 * 60
        return failure('not_authorized', 403)
      }
      return json({ account: account({ provider: 'imap', auth_kind: 'password', state: 'active', email: 'vendas@example.test' }) }, 201)
    }, reply(undefined, person.user))
    const linking = store.connectPasswordAccount(imap)
    await vi.waitFor(() => expect(stepUp.stepUpPrompt.open).toBe(true))
    session.steppedUp(person.user.id, now())
    stepUp.stepUpGiven()
    expect(await linking).toBe(true)
    const [first, second] = posted(fetch)
    expect(second!.public_key).not.toBe(first!.public_key)
    expect(await opensForLinker(second!, person)).toHaveLength(32)
  })

  it('takes a refusal while the step-up is still fresh as the server’s answer, and asks for nothing', async () => {
    const person = await linker()
    const { store, stepUp, fetch } = await signedIn(() => failure('not_authorized', 403), reply(undefined, person.user))
    expect(await store.connectPasswordAccount(imap)).toBe(false)
    expect(store.connect.failure).toEqual({ op: 'test-login', code: 'not_authorized' })
    expect(stepUp.stepUpPrompt.open).toBe(false)
    expect(posted(fetch)).toHaveLength(1)
  })
})

describe('linking a mailbox at the provider', () => {
  const TEAM = 'wsp_000000000000bbbb'
  const chooser = 'https://accounts.google.com/o/oauth2/auth?prompt=select_account+consent&scope=https%3A%2F%2Fmail.google.com%2F+openid+email&state=x'
  /** What the daemon answers a start: the link, waiting, and the provider's page with its account chooser. */
  const started = (provider: 'gmail' | 'microsoft', workspace?: string) => ({
    link: { id: 'lnk_0000000000000001', provider, state: 'waiting', expires_at: now() + 600, ...(workspace ? { workspace_id: workspace } : {}) },
    auth: { flow: 'web', auth_url: chooser, state: 'x', expires_at: now() + 600 },
  })
  const linkStarts = (fetch: ReturnType<typeof serve>) => fetch.mock.calls
    .filter(([url, init]) => String(url).endsWith('/v1/accounts/oauth/links') && init?.method === 'POST')
    .map(([, init]) => JSON.parse(String(init!.body)) as Record<string, unknown>)
  const starting: Route = ({ path, method, body }) => path === '/v1/accounts/oauth/links' && method === 'POST'
    ? json(started((body as { provider: 'gmail' | 'microsoft' }).provider, (body as { workspace_id?: string }).workspace_id), 201)
    : failure('not_found', 404)

  it('starts with no address and no key, stores no mailbox, and leaves for the provider’s account chooser', async () => {
    const { store, fetch, navigate } = await signedIn(starting)
    await store.connectAtProvider({ provider: 'gmail' })
    expect(linkStarts(fetch)).toEqual([{ provider: 'gmail', flow: 'web' }])
    // Nothing that creates a mailbox, and nothing sealed: the key goes with the return.
    expect(fetch.mock.calls.some(([url, init]) => String(url).endsWith('/v1/accounts') && init?.method === 'POST')).toBe(false)
    expect(navigate).toHaveBeenCalledWith(new URL(chooser).toString())
    expect(store.connect.phase).toBe('redirecting')
    expect(store.accounts.list).toEqual([])
  })

  it('asks for the step-up with five minutes to spare before it leaves for the provider, and starts nothing until it is given', async () => {
    const person = await linker()
    // Four minutes of the ten left: enough for a link that names its address, not for one that leaves for the provider first.
    const { session, store, stepUp, fetch, navigate } = await signedIn(starting, { ...reply(undefined, person.user), authenticated_at: now() - 6 * 60 })
    const linking = store.connectAtProvider({ provider: 'microsoft' })
    await vi.waitFor(() => expect(stepUp.stepUpPrompt.open).toBe(true))
    expect(linkStarts(fetch)).toEqual([])
    session.steppedUp(person.user.id, now())
    stepUp.stepUpGiven()
    await linking
    expect(linkStarts(fetch)).toEqual([{ provider: 'microsoft', flow: 'web' }])
    expect(navigate).toHaveBeenCalledTimes(1)
  })

  it('leaves the form as it was, and starts nothing, when the step-up is closed', async () => {
    const { store, stepUp, fetch, navigate } = await signedIn(starting, { ...reply(), authenticated_at: 0 })
    const linking = store.connectAtProvider({ provider: 'gmail' })
    await vi.waitFor(() => expect(stepUp.stepUpPrompt.open).toBe(true))
    stepUp.stepUpRefused()
    await linking
    expect(store.connect.phase).toBe('idle')
    expect(store.connect.failure).toBeNull()
    expect(linkStarts(fetch)).toEqual([])
    expect(navigate).not.toHaveBeenCalled()
  })

  it('remembers the link it left for, its team and the page it left from, and never an address', async () => {
    stubPage('/settings/mailboxes?workspace=wsp_000000000000bbbb#add')
    const { store, fetch } = await signedIn(starting)
    await store.connectAtProvider({ provider: 'microsoft', workspaceID: TEAM })
    expect(linkStarts(fetch)).toEqual([{ provider: 'microsoft', flow: 'web', workspace_id: TEAM }])
    const kept = JSON.parse(sessionStorage.getItem('mailie.oauthStart')!) as Record<string, unknown>
    expect(Object.keys(kept).sort()).toEqual(['back', 'link_id', 'provider', 'started_at', 'workspace_id'])
    expect(kept).toMatchObject({ link_id: 'lnk_0000000000000001', provider: 'microsoft', workspace_id: TEAM, back: '/settings/mailboxes' })
    // Into the personal workspace, the start names none.
    await store.connectAtProvider({ provider: 'gmail' })
    expect(JSON.parse(sessionStorage.getItem('mailie.oauthStart')!)).not.toHaveProperty('workspace_id')
  })

  it('leaves for no provider from a tab that cannot keep the link, whose return could not be finished, and says why', async () => {
    // Site storage refused: the start would be lost on the way, and the return taken for a consent's, without its key.
    vi.stubGlobal('sessionStorage', { getItem() { throw new Error('denied') }, setItem() { throw new Error('denied') }, removeItem() { throw new Error('denied') } })
    const { store, stepUp, fetch, navigate } = await signedIn(starting, { ...reply(), authenticated_at: 0 })
    expect(store.linksAtProvider('gmail')).toBe(false)
    await store.connectAtProvider({ provider: 'gmail' })
    expect(store.connect.failure).toEqual({ op: 'start-link', code: 'storage_refused' })
    expect(stepUp.stepUpPrompt.open).toBe(false)
    expect(linkStarts(fetch)).toEqual([])
    expect(navigate).not.toHaveBeenCalled()
    const { describe: describeFailure } = await import('../src/ui/errors')
    expect(describeFailure(store.connect.failure!)).toBe('This browser did not let Mailie keep what connecting needs while you are on the provider’s page. Allow this site to store data, then try again.')
  })

  it('links nothing for a person without an account key, saying so before any step-up or request', async () => {
    const { store, stepUp, fetch } = await signedIn(starting, { ...reply(undefined, { ...ana, public_key: undefined }), authenticated_at: 0 })
    await store.connectAtProvider({ provider: 'gmail' })
    expect(store.connect.failure).toEqual({ op: 'start-link', code: 'not_enrolled' })
    expect(stepUp.stepUpPrompt.open).toBe(false)
    expect(linkStarts(fetch)).toEqual([])
  })

  it('leaves for no provider from a browser that does not hold the person’s account key, saying so before any step-up or request', async () => {
    const { store, stepUp, fetch, navigate } = await signedIn(starting, { ...reply(), authenticated_at: 0 }, false)
    const linking = store.connectAtProvider({ provider: 'gmail' })
    await settle()
    expect(stepUp.stepUpPrompt.open).toBe(false)
    await linking
    expect(store.connect.failure).toEqual({ op: 'start-link', code: 'no_account_key' })
    expect(linkStarts(fetch)).toEqual([])
    expect(navigate).not.toHaveBeenCalled()
  })

  it('says a refused start in words that name no address', async () => {
    const answers: Record<string, Response> = {}
    const { store } = await signedIn(({ path }) => path === '/v1/accounts/oauth/links' ? answers.next! : failure('not_found', 404))
    const { describe: describeFailure } = await import('../src/ui/errors')
    const said: string[] = []
    for (const [code, status] of [['bad_request', 400], ['rate_limited', 429], ['not_authorized', 403]] as const) {
      answers.next = failure(code, status, code === 'rate_limited' ? { 'Retry-After': '120' } : {})
      await store.connectAtProvider({ provider: 'gmail' })
      expect(store.connect.failure).toMatchObject({ op: 'start-link', code })
      said.push(describeFailure(store.connect.failure!))
    }
    expect(said).toEqual([
      'The server did not accept this request. Reload the page and try again.',
      'Too many connections were started. Wait a few minutes and try again.',
      'Your account is not allowed to connect mailboxes here. In a team, only its owners and admins connect them.',
    ])
  })

  it('never sends the page to a provider page that is not https, nor through a flow that does not come back here', async () => {
    const { store, navigate } = await signedIn(() => json({ ...started('gmail'), auth: { flow: 'web', auth_url: 'javascript:alert(1)', state: 'x' } }, 201))
    await store.connectAtProvider({ provider: 'gmail' })
    expect(store.connect.failure).toEqual({ op: 'start-link', code: 'flow_unsupported' })
    const { store: again, navigate: navigateAgain } = await signedIn(() => json({ ...started('gmail'), auth: { flow: 'loopback', auth_url: chooser, state: 'x' } }, 201))
    await again.connectAtProvider({ provider: 'gmail' })
    expect(again.connect.failure).toEqual({ op: 'start-link', code: 'flow_unsupported' })
    expect(navigate).not.toHaveBeenCalled()
    expect(navigateAgain).not.toHaveBeenCalled()
    expect(sessionStorage.getItem('mailie.oauthStart')).toBeNull()
  })
})

describe('the short way to connect a mailbox', () => {
  const PERSONAL = 'wsp_000000000000aaaa'
  const chooser = 'https://accounts.google.com/o/oauth2/auth?prompt=select_account+consent&state=x'
  const starting: Route = ({ path, method, body }) => path === '/v1/accounts/oauth/links' && method === 'POST'
    ? json({
      link: { id: 'lnk_0000000000000001', provider: (body as { provider: string }).provider, state: 'waiting', expires_at: now() + 600 },
      auth: { flow: 'web', auth_url: chooser, state: 'x', expires_at: now() + 600 },
    }, 201)
    : failure('not_found', 404)
  const linkStarts = (fetch: ReturnType<typeof serve>) => fetch.mock.calls
    .filter(([url, init]) => String(url).endsWith('/v1/accounts/oauth/links') && init?.method === 'POST')
    .map(([, init]) => JSON.parse(String(init!.body)) as Record<string, unknown>)

  it('starts a link at the provider for the workspace shown, the personal one included, with no name and no team agreement', async () => {
    const { store, fetch } = await signedIn(starting)
    await store.connectAtProvider({ provider: 'gmail', workspaceID: PERSONAL })
    expect(linkStarts(fetch)).toEqual([{ provider: 'gmail', flow: 'web', workspace_id: PERSONAL }])
  })

  it('renames a mailbox and keeps the server’s answer, and forgets one the server no longer has', async () => {
    const mailbox = account({ id: 'acc_0000000000000001' })
    const renamed = { ...mailbox, display_name: 'Vendas' }
    let gone = false
    const { store, fetch } = await signedIn(({ path, method }) => {
      if (path === '/v1/accounts' && method === 'GET') return json([mailbox])
      if (path === `/v1/accounts/${mailbox.id}` && method === 'PATCH') return gone ? failure('not_found', 404) : json(renamed)
      return failure('not_found', 404)
    })
    await store.loadAccounts()
    expect(await store.renameAccount(mailbox.id, '  Vendas ')).toBeNull()
    const sent = fetch.mock.calls.filter(([url, init]) => String(url).endsWith(`/v1/accounts/${mailbox.id}`) && init?.method === 'PATCH')
    expect(sent.map(([, init]) => JSON.parse(String(init!.body)))).toEqual([{ display_name: 'Vendas' }])
    expect(store.accounts.list[0]!.display_name).toBe('Vendas')
    gone = true
    expect(await store.renameAccount(mailbox.id, 'Compras')).toEqual({ op: 'rename-account', code: 'not_found' })
    expect(store.accounts.list).toEqual([])
  })

  it('replaces a password as it was typed and keeps it nowhere, and forgets a mailbox the server no longer has', async () => {
    const PASSWORD = ' synthetic-password-9 '
    const mailbox = account({ id: 'acc_0000000000000001', provider: 'icloud', auth_kind: 'password', state: 'active', password_refused: true })
    const { password_refused: _refused, ...connected } = mailbox
    let answer: () => Response = () => json(connected)
    const { store, fetch } = await signedIn(({ path, method }) => {
      if (path === '/v1/accounts' && method === 'GET') return json([mailbox])
      if (path === `/v1/accounts/${mailbox.id}/password` && method === 'PUT') return answer()
      return failure('not_found', 404)
    })
    await store.loadAccounts()
    expect(store.accounts.list[0]!.password_refused).toBe(true)
    // Longer than the server takes, in bytes: never sent, so never said as the mail server's refusal.
    expect(await store.replacePassword(mailbox.id, 'é'.repeat(2049))).toEqual({ op: 'replace-password', code: 'password_too_long' })
    // Refused, or not checked: the mailbox stays as it was, and the failure says how long to wait.
    answer = () => failure('bad_request', 400)
    expect(await store.replacePassword(mailbox.id, PASSWORD)).toEqual({ op: 'replace-password', code: 'bad_request' })
    answer = () => failure('internal', 500, { 'Retry-After': '30' })
    expect(await store.replacePassword(mailbox.id, PASSWORD)).toEqual({ op: 'replace-password', code: 'internal', retryAfter: 30 })
    expect(store.accounts.list[0]!.password_refused).toBe(true)
    answer = () => json(connected)
    expect(await store.replacePassword(mailbox.id, PASSWORD)).toBeNull()
    expect(store.accounts.list[0]!.password_refused).toBeUndefined()
    const sent = fetch.mock.calls.filter(([url]) => String(url).endsWith('/password'))
    expect(sent.map(([, init]) => JSON.parse(String(init!.body)))).toEqual(Array(3).fill({ password: PASSWORD }))
    // In the request's body alone: no address, no state, no storage of the tab's or the browser's.
    for (const [url] of fetch.mock.calls) expect(String(url)).not.toContain('synthetic-password')
    const kept = [localStorage, sessionStorage].flatMap(storage => Array.from({ length: storage.length }, (_, at) => storage.getItem(storage.key(at)!)))
    expect(JSON.stringify([store.accounts, store.connect, kept])).not.toContain('synthetic-password')
    answer = () => failure('not_found', 404)
    expect(await store.replacePassword(mailbox.id, PASSWORD)).toEqual({ op: 'replace-password', code: 'not_found' })
    expect(store.accounts.list).toEqual([])
  })

  it('lets an edition keep what it needs with a provider trip, and leaves for no provider when it could not', async () => {
    const { store, navigate } = await signedIn(starting)
    const kept: unknown[] = []
    const stop = store.keepWithProviderTrip(start => { kept.push(start); return true })
    await store.connectAtProvider({ provider: 'gmail' })
    expect(kept).toEqual([expect.objectContaining({ link_id: 'lnk_0000000000000001', provider: 'gmail' })])
    expect(navigate).toHaveBeenCalledTimes(1)
    stop()
    const refuse = store.keepWithProviderTrip(() => false)
    await store.connectAtProvider({ provider: 'gmail' })
    expect(store.connect.failure).toEqual({ op: 'start-link', code: 'storage_refused' })
    expect(navigate).toHaveBeenCalledTimes(1)
    // The core's own start was taken back: a return could not be told whose it is.
    expect(sessionStorage.getItem('mailie.oauthStart')).toBeNull()
    refuse()
    await store.connectAtProvider({ provider: 'gmail' })
    expect(navigate).toHaveBeenCalledTimes(2)
  })

  it('shows a page that left for the provider again when the browser restores it from its back/forward cache', async () => {
    const shown: ((event: { persisted: boolean }) => void)[] = []
    vi.stubGlobal('window', { addEventListener: (type: string, listener: (event: { persisted: boolean }) => void) => { if (type === 'pageshow') shown.push(listener) } })
    const { store } = await signedIn(starting)
    await store.connectAtProvider({ provider: 'gmail' })
    expect(store.connect.phase).toBe('redirecting')
    expect(shown).toHaveLength(1)
    shown[0]!({ persisted: false })
    expect(store.connect.phase).toBe('redirecting')
    shown[0]!({ persisted: true })
    expect(store.connect.phase).toBe('idle')
    expect(store.connect.provider).toBe('')
    // Installed once, however many attempts leave.
    await store.connectAtProvider({ provider: 'gmail' })
    expect(shown).toHaveLength(1)
  })

  it('keeps the providers it read for the person when the workspace shown changes meanwhile', async () => {
    let answer: (() => void) | undefined
    const providers = [{ id: 'gmail', oauth: true, password: false, flows: ['web'] }]
    const { store } = await signedIn(({ path }) => path === '/v1/providers'
      ? new Promise<Response>(resolve => { answer = () => resolve(json(providers)) })
      : failure('not_found', 404))
    const { workspaces } = await import('../src/state/workspaces')
    const reading = store.loadProviders()
    await vi.waitFor(() => expect(answer).toBeDefined())
    // Another workspace shown while the providers are read: the list's generation moves, the person's does not.
    workspaces.currentID = 'wsp_000000000000bbbb'
    answer!()
    await reading
    expect(store.accounts.providersLoaded).toBe(true)
    expect(store.accounts.providers).toEqual(providers)
  })

})
