import { afterEach, describe, expect, it, vi } from 'vitest'
import { configureEdition, edition } from '../src/edition'
import { testEdition } from './edition'
import { draftRequest, emptyDraft, guessHosts, isICloudAddress, portForSecurity, signsInWithPassword } from '../src/ui/accountDraft'
import { describe as describeFailure, describeFolders } from '../src/ui/errors'
import { countdown, initials } from '../src/ui/format'
import { locale, type Locale } from '../src/ui/i18n'
import { needsAuthorization, providerChoice, providerIcon, providerName, stateDetail, stateTone, syncTierLabel } from '../src/ui/labels'
import { readFileSync, readdirSync } from 'node:fs'
import { fileURLToPath } from 'node:url'
import { REASON_MAILBOX_REFUSED, REASON_NOT_GRANTED, REASON_TOKEN_REJECTED, REASON_UNPROVED, linkReasonText, reasonText } from '../src/ui/reasons'
import { resetLink, signupLink, takeInvitation, takeReset } from '../src/ui/signupLink'
import { account, ORIGIN, syncing } from './support'

afterEach(() => { locale.value = 'en'; vi.unstubAllGlobals() })

const INVITE = 'SyntheticInviteCode_0123456789abcdefghijklmn'

describe('invitation links', () => {
  it('take the code and address from the fragment and hand back an address without them', () => {
    const found = signupLink(`${ORIGIN}/#invite=${INVITE}&email=new%40example.test&keep=1`)
    expect(found).toEqual({ invite: INVITE, email: 'new@example.test', cleanURL: `${ORIGIN}/#keep=1` })
  })
  it('ignore a code in the query, where it would reach server logs', () => {
    expect(signupLink(`${ORIGIN}/?invite=${INVITE}`).invite).toBe('')
  })
  it('refuse a malformed code', () => {
    expect(signupLink(`${ORIGIN}/#invite=%3Cscript%3E`).invite).toBe('')
  })
  it('are removed from the address bar the moment the page reads them', () => {
    const history = { state: null, replaceState: vi.fn() }
    vi.stubGlobal('history', history)
    vi.stubGlobal('location', new URL(`${ORIGIN}/#invite=${INVITE}&email=new%40example.test`))
    expect(takeInvitation()).toEqual({ invite: INVITE, email: 'new@example.test' })
    expect(history.replaceState).toHaveBeenCalledWith(null, '', `${ORIGIN}/`)
  })
})

describe('reset links', () => {
  const RESET = 'SyntheticResetCode_0123456789abcdefghijklmnop'
  it('take the code and address from the fragment and hand back an address without them', () => {
    expect(resetLink(`${ORIGIN}/#reset=${RESET}&email=ana%40example.test&keep=1`)).toEqual({ reset: RESET, email: 'ana@example.test', cleanURL: `${ORIGIN}/#keep=1` })
    expect(resetLink(`${ORIGIN}/#reset=%3Cscript%3E&email=ana%40example.test`).reset).toBe('')
  })
  it('are removed from the address bar the moment the page reads them, and are never read as an invitation', () => {
    const history = { state: null, replaceState: vi.fn() }
    vi.stubGlobal('history', history)
    vi.stubGlobal('location', new URL(`${ORIGIN}/#reset=${RESET}&email=ana%40example.test`))
    expect(takeInvitation()).toBeNull()
    expect(history.replaceState).not.toHaveBeenCalled()
    expect(takeReset()).toEqual({ reset: RESET, email: 'ana@example.test' })
    expect(history.replaceState).toHaveBeenCalledWith(null, '', `${ORIGIN}/`)
  })
  it('need both the code and the address', () => {
    vi.stubGlobal('history', { state: null, replaceState: vi.fn() })
    vi.stubGlobal('location', new URL(`${ORIGIN}/#reset=${RESET}`))
    expect(takeReset()).toBeNull()
  })
})

describe('the add-account form', () => {
  it('sends only what the person filled, and nothing IMAP-shaped for an OAuth provider', () => {
    const draft = { ...emptyDraft(), email: ' ana@example.test ', password: 'secret', imapHost: 'imap.example.test' }
    expect(draftRequest('gmail', draft)).toEqual({ email: 'ana@example.test', provider: 'gmail' })
    expect(draftRequest('imap', { ...draft, smtpHost: 'smtp.example.test' })).toEqual({
      email: 'ana@example.test', provider: 'imap', password: 'secret',
      imap_host: 'imap.example.test', imap_port: 993, smtp_host: 'smtp.example.test', smtp_port: 465, smtp_tls: 'implicit',
    })
  })
  it('sends an iCloud address with its password and nothing server-shaped, since the server fills in Apple’s servers', () => {
    const draft = { ...emptyDraft(), email: ' ana@icloud.com ', password: 'abcd-efgh-ijkl-mnop', imapHost: 'imap.elsewhere.example', smtpHost: 'smtp.elsewhere.example' }
    expect(draftRequest('icloud', draft)).toEqual({ email: 'ana@icloud.com', provider: 'icloud', password: 'abcd-efgh-ijkl-mnop' })
  })
  it('sends the iCloud address a custom domain signs in with, since Apple refuses the custom-domain one', () => {
    const draft = { ...emptyDraft(), email: 'ana@lima.example', password: 'abcd-efgh-ijkl-mnop', imapHost: 'imap.elsewhere.example', loginUser: ' ana@icloud.com ' }
    expect(draftRequest('icloud', draft)).toEqual({ email: 'ana@lima.example', provider: 'icloud', password: 'abcd-efgh-ijkl-mnop', login_user: 'ana@icloud.com' })
    expect(draftRequest('icloud', { ...draft, loginUser: '  ' })).not.toHaveProperty('login_user')
  })
  it('tests a password only for IMAP and iCloud; the others sign in at the provider', () => {
    expect((['gmail', 'microsoft', 'icloud', 'imap'] as const).filter(signsInWithPassword)).toEqual(['icloud', 'imap'])
  })
  it('recognizes Apple’s own addresses, and nothing that merely looks like them', () => {
    for (const email of ['ana@icloud.com', ' Ana@Me.com ', 'ana@MAC.COM']) expect(isICloudAddress(email), email).toBe(true)
    for (const email of ['ana@icloud.com.br', 'ana@mail.icloud.com', 'icloud.com', 'me.com@example.com', 'ana@example.com', '']) expect(isICloudAddress(email), email).toBe(false)
  })
  it('suggests conventional server names only for a plausible domain', () => {
    expect(guessHosts('vendas@Loja.Example.com')).toEqual({ imap: 'imap.loja.example.com', smtp: 'smtp.loja.example.com' })
    expect(guessHosts('vendas@localhost')).toEqual({ imap: '', smtp: '' })
    expect(guessHosts('ana@icloud.com')).toEqual({ imap: '', smtp: '' })
    expect(guessHosts('no-at-sign')).toEqual({ imap: '', smtp: '' })
  })
  it('moves the SMTP port with its security unless the person chose their own', () => {
    expect(portForSecurity(465, 'implicit', 'starttls')).toBe(587)
    expect(portForSecurity(2525, 'implicit', 'starttls')).toBe(2525)
  })
})

describe('provider names', () => {
  it('call iCloud by its product name, in the form Apple uses in each language, with a generic icon', () => {
    expect(providerName('icloud')).toBe('iCloud')
    expect(providerChoice('icloud')).toBe('iCloud Mail')
    expect(providerIcon('icloud')).toBe('cloud')
    expect(providerIcon('imap')).toBe('server')
    locale.value = 'pt'
    expect(providerName('icloud')).toBe('iCloud')
    expect(providerChoice('icloud')).toBe('Mail do iCloud')
    locale.value = 'fr'
    expect(providerChoice('icloud')).toBe('Mail iCloud')
  })
})

describe('account states', () => {
  it('offer re-authorization only for OAuth accounts that need it', () => {
    expect(needsAuthorization(account({ state: 'needs_reauth' }))).toBe(true)
    expect(needsAuthorization(account({ state: 'active' }))).toBe(false)
    expect(needsAuthorization(account({ state: 'error', auth_kind: 'password', provider: 'imap' }))).toBe(false)
  })
  it('are described in the console’s words, never in the server’s', () => {
    const detail = stateDetail(account({ state: 'error', state_reason: 'invalid_grant: token for user@x revoked', last_error: 'upstream: 535 5.7.8' }))
    expect(detail).toBe('The last attempt to connect failed. Try the authorization again.')
    expect(detail).not.toContain('invalid_grant')
    expect(detail).not.toContain('535')
    expect(stateTone('pending_auth')).toBe('warn')
  })
  it('say what to do when the provider or the mail server refused the grant, on the card and in the sheet', () => {
    const refused = account({ email: 'ana@gmail.example', state: 'needs_reauth', state_reason: REASON_MAILBOX_REFUSED })
    expect(stateDetail(refused)).toBe('The mail server refused this authorization. Try again and choose the account ana@gmail.example on Google’s sign-in screen. If you already did, check that IMAP is turned on for this mailbox.')
    expect(needsAuthorization(refused)).toBe(true)
    const notGranted = account({ state: 'error', state_reason: REASON_NOT_GRANTED })
    expect(stateDetail(notGranted)).toBe('Google did not give Mailie access to this mailbox. Try again and, on Google’s screen, allow access to Gmail (tick the box if one is shown).')
    expect(needsAuthorization(notGranted)).toBe(true)
    // A reason left on an account that works again says nothing about it.
    expect(stateDetail(account({ state: 'active', state_reason: REASON_NOT_GRANTED }))).toBe('Connected. Sync is off.')
  })
  it('tell someone who does not manage the mailbox that someone who does has to authorize it, never to do it themselves', () => {
    const uses = { read: true, act: true, send: true, manage: false }
    expect(stateDetail(account({ state: 'pending_auth', access: uses }))).toBe('Authorization was not finished. Someone who manages this mailbox has to finish it.')
    expect(stateDetail(account({ state: 'needs_reauth', state_reason: REASON_MAILBOX_REFUSED, access: uses }))).toBe('The provider asks for this mailbox to be authorized again, by someone who manages it. Mail is not syncing.')
    expect(stateDetail(account({ state: 'error', access: uses }))).toBe('The last attempt to connect failed. Someone who manages this mailbox has to authorize it again.')
    // Whoever manages it is told what to do, and so is anyone on a server older than grants.
    expect(stateDetail(account({ state: 'pending_auth', access: { ...uses, manage: true } }))).toBe('Authorization was not finished. Finish it, or remove this account.')
    expect(stateDetail(account({ state: 'pending_auth' }))).toBe('Authorization was not finished. Finish it, or remove this account.')
    // A password account is not authorized again by anyone.
    expect(stateDetail(account({ state: 'error', auth_kind: 'password', provider: 'imap', access: uses }))).toBe('The last attempt to connect failed. Check the account at the provider.')
  })
  it('say a password the mail server refuses before anything about sync, its state staying active', () => {
    const refused = account({ state: 'active', provider: 'icloud', auth_kind: 'password', password_refused: true, sync: syncing() })
    expect(stateDetail(refused)).toBe('The mail server refuses this mailbox’s password. Mail is not syncing.')
    expect(stateDetail({ ...refused, sync: { ...refused.sync, paused: true, paused_since: 1_790_000_100 } })).toBe(stateDetail(refused))
    // Nobody authorizes a password mailbox at its provider.
    expect(needsAuthorization(refused)).toBe(false)
  })
  it('say whether sync is on, and never promise one the person has not turned on', () => {
    expect(stateDetail(account({ state: 'active' }))).toBe('Connected. Sync is off.')
    expect(stateDetail(account({ state: 'active', sync: syncing() }))).toBe('Connected. Sync is on.')
    expect(syncTierLabel(undefined)).toBe('')
    expect(syncTierLabel('uidpoll')).toBe('Periodic check')
  })
})

describe('the reasons the console explains itself', () => {
  const locales: Locale[] = ['en', 'pt', 'es', 'fr', 'de']
  const cases = [
    { provider: 'gmail', state_reason: REASON_NOT_GRANTED, en: 'Google did not give Mailie access to this mailbox. Try again and, on Google’s screen, allow access to Gmail (tick the box if one is shown).' },
    { provider: 'microsoft', state_reason: REASON_NOT_GRANTED, en: 'Microsoft did not give Mailie access to this mailbox. Try again and accept every permission on Microsoft’s screen. For a work or school account, an administrator may have to allow Mailie first.' },
    { provider: 'imap', state_reason: REASON_NOT_GRANTED, en: 'The provider did not give Mailie access to this mailbox. Try again and allow access to the mailbox on the provider’s screen.' },
    { provider: 'gmail', state_reason: REASON_MAILBOX_REFUSED, en: 'The mail server refused this authorization. Try again and choose the account ana@example.test on Google’s sign-in screen. If you already did, check that IMAP is turned on for this mailbox.' },
    { provider: 'microsoft', state_reason: REASON_MAILBOX_REFUSED, en: 'The mail server refused this authorization. Try again and choose the account ana@example.test on Microsoft’s sign-in screen. If you already did, check that IMAP is turned on for this mailbox.' },
    { provider: 'imap', state_reason: REASON_MAILBOX_REFUSED, en: 'The mail server refused this authorization. Try again and choose the account ana@example.test on the provider’s sign-in screen. If you already did, check that IMAP is turned on for this mailbox.' },
  ] as const

  it('are fixed strings the daemon writes, matched exactly', () => {
    // The daemon's own constants, so a reason renamed there fails here rather
    // than quietly falling back to the state's general text.
    const dir = fileURLToPath(new URL('../../internal/account/', import.meta.url))
    const source = readdirSync(dir).filter(name => name.endsWith('.go') && !name.endsWith('_test.go')).map(name => readFileSync(dir + name, 'utf8')).join('\n')
    for (const reason of [REASON_NOT_GRANTED, REASON_MAILBOX_REFUSED, REASON_TOKEN_REJECTED, REASON_UNPROVED]) expect(source, reason).toContain(JSON.stringify(reason))
    for (const other of ['consent was declined', 'The provider did not grant access to the mailbox', `${REASON_NOT_GRANTED}.`, '', undefined]) {
      expect(reasonText(account({ state: 'error', state_reason: other })), String(other)).toBeUndefined()
    }
  })

  it('ask to start a consent again once the mail server answers, when it could not be reached to prove the grant', () => {
    const unproved = account({ email: 'ana@gmail.example', state: 'error', state_reason: REASON_UNPROVED })
    expect(reasonText(unproved)).toBe('The mail server could not be reached to check this authorization, so nothing was kept. Try again in a moment.')
    expect(stateDetail(unproved)).toBe(reasonText(unproved))
    expect(needsAuthorization(unproved)).toBe(true)
  })

  it('ask a working account the mail server stopped taking to be authorized again as the right account', () => {
    const rejected = account({ email: 'ana@gmail.example', state: 'needs_reauth', state_reason: REASON_TOKEN_REJECTED })
    expect(reasonText(rejected)).toBe(reasonText({ ...rejected, state_reason: REASON_MAILBOX_REFUSED }))
    expect(stateDetail(rejected)).toContain('choose the account ana@gmail.example on Google’s sign-in screen')
  })

  it('are said in each of the five languages, naming the provider’s screen and the address to choose', () => {
    for (const item of cases) {
      const failing = account({ provider: item.provider, email: 'ana@example.test', state: 'needs_reauth', state_reason: item.state_reason })
      const seen = new Set<string>()
      for (const language of locales) {
        locale.value = language
        const text = reasonText(failing)!
        expect(text, `${language} ${item.provider} ${item.state_reason}`).toBeTruthy()
        if (language === 'en') expect(text).toBe(item.en)
        if (item.state_reason === REASON_MAILBOX_REFUSED) expect(text, language).toContain('ana@example.test')
        if (item.provider === 'gmail') expect(text, language).toContain('Google')
        if (item.provider === 'microsoft') expect(text, language).toContain('Microsoft')
        seen.add(text)
      }
      // Translated, not the English falling through.
      expect(seen.size, `${item.provider} ${item.state_reason}`).toBe(locales.length)
    }
  })

  it('tell a link the provider granted without the mailbox to allow it on the provider’s screen, in each language', () => {
    const expected = {
      gmail: 'Google did not give Mailie access to Gmail, so nothing was connected. Start again and, on Google’s screen, allow access to Gmail (tick the box if one is shown).',
      microsoft: 'Microsoft did not give Mailie access to the mailbox, so nothing was connected. Start again and accept every permission on Microsoft’s screen. For a work or school account, an administrator may have to allow Mailie first.',
    } as const
    for (const provider of ['gmail', 'microsoft'] as const) {
      const seen = new Set<string>()
      for (const language of locales) {
        locale.value = language
        const text = linkReasonText({ provider, reason: REASON_NOT_GRANTED })!
        expect(text, `${language} ${provider}`).toBeTruthy()
        if (language === 'en') expect(text).toBe(expected[provider])
        expect(text, language).toContain(provider === 'gmail' ? 'Gmail' : 'Microsoft')
        seen.add(text)
      }
      // Translated, not the English falling through.
      expect(seen.size, provider).toBe(locales.length)
    }
  })

  it('explain only an account that is failing', () => {
    for (const state of ['active', 'pending_auth', 'disabled'] as const) {
      expect(reasonText(account({ state, state_reason: REASON_MAILBOX_REFUSED })), state).toBeUndefined()
    }
    expect(reasonText(account({ state: 'error', state_reason: REASON_MAILBOX_REFUSED }))).toBeDefined()
  })

  it('are in Portuguese what the person reads in the console', () => {
    locale.value = 'pt'
    expect(reasonText(account({ state: 'error', state_reason: REASON_NOT_GRANTED }))).toBe('O Google não deu ao Mailie acesso a esta caixa de email. Tente novamente e, na tela do Google, permita o acesso ao Gmail (marque a caixa, se aparecer uma).')
    expect(reasonText(account({ email: 'ana@gmail.example', state: 'needs_reauth', state_reason: REASON_MAILBOX_REFUSED }))).toBe('O servidor de email recusou esta autorização. Tente novamente e escolha a conta ana@gmail.example na tela de acesso do Google. Se você já fez isso, verifique se o IMAP está ativado para esta caixa de email.')
  })
})

describe('failure text', () => {
  it('says the team’s rules of the new model in the console’s words: the last reader, the mailbox removal’s confirmation, the team’s sync', () => {
    // The last reader of a mailbox is kept, wherever the change came from.
    for (const op of ['change-member', 'remove-member'] as const) expect(describeFailure({ op, code: 'conflict' }), op).toContain('a mailbox someone reads keeps someone who can read it')
    expect(describeFailure({ op: 'change-access', code: 'conflict' })).toBe('This is the only person who can read this mailbox: give someone else Read on it first.')
    expect(describeFailure({ op: 'leave-team', code: 'conflict' })).toContain('the only person who can read one of its mailboxes')
    expect(describeFailure({ op: 'leave-team', code: 'not_authorized' })).toBe('Only an owner leaves a team, while another owner remains.')
    // A removal whose id the server did not find repeated removed nothing.
    expect(describeFailure({ op: 'remove-account', code: 'bad_request' })).toContain('The server removed nothing')
    // Only an owner removes a team's mailbox: an admin no longer does.
    expect(describeFailure({ op: 'remove-account', code: 'not_authorized' })).toBe('Only an owner of the team removes its mailboxes.')
    // Members see none of the team's people or directory.
    expect(describeFailure({ op: 'load-members', code: 'not_authorized' })).toBe('Only the owners and admins of the team see its members.')
    expect(describeFailure({ op: 'load-access', code: 'not_authorized' })).toBe('Only the owners and admins of the team see who has access to its mailboxes.')
    expect(describeFailure({ op: 'team-sync-on', code: 'not_authorized' })).toBe('Only the owners and admins of the team turn its mailboxes’ sync on or off.')
    expect(describeFailure({ op: 'team-sync-off', code: 'not_authorized' })).toBe('Only the owners and admins of the team turn its mailboxes’ sync on or off.')
    // Turned on to a text the server no longer asks about: the edition says the text changed.
    expect(describeFailure({ op: 'team-sync-on', code: 'bad_request' })).toBe(edition().sync.changedWhileOpen())
    expect(describeFailure({ op: 'team-sync-on', code: 'conflict' })).toBe('Nobody in the team can read this mailbox, so its sync cannot be turned on. To use it again, an owner of the team removes it, deletes it for good and connects it again.')
    expect(describeFailure({ op: 'team-sync-off', code: 'unavailable' })).toContain('doing it twice is safe')
  })

  it('says what refuses a removed mailbox’s recovery or deletion, and that an address removed and kept cannot be connected again until then', () => {
    // A recovery refused: its 30 days over, its team closed, or nobody left who could read it.
    expect(describeFailure({ op: 'recover-mailbox', code: 'conflict' })).toBe('This mailbox cannot be recovered: its 30 days are over, its team is closed, or nobody in the team who could read it is left. To use it again, delete it for good and connect it again.')
    expect(describeFailure({ op: 'recover-mailbox', code: 'not_found' })).toBe('This mailbox is no longer kept: it was recovered or deleted for good meanwhile.')
    expect(describeFailure({ op: 'recover-mailbox', code: 'not_authorized' })).toBe('Only an owner of the workspace recovers its removed mailboxes.')
    // Deleting one for good that was recovered meanwhile; and twice is harmless.
    expect(describeFailure({ op: 'purge-mailbox', code: 'conflict' })).toBe('This mailbox was recovered meanwhile: it is in use again.')
    expect(describeFailure({ op: 'purge-mailbox', code: 'unavailable' })).toContain('doing it twice is safe')
    expect(describeFailure({ op: 'load-removed', code: 'internal' })).toBe('Could not load the removed mailboxes. Try again in a moment.')
    // The same conflict says an address connected already, or removed and still kept.
    for (const op of ['add-account', 'test-login'] as const) expect(describeFailure({ op, code: 'conflict' }), op).toContain('or was removed from it and is still kept')
    expect(describeFailure({ op: 'add-account', code: 'conflict' })).toContain('If it is waiting for authorization, finish it from its card')
  })

  it('depends on what was being done, not only on the code', () => {
    expect(describeFailure({ op: 'password', code: 'not_authorized' })).toBe('The current password is incorrect.')
    expect(describeFailure({ op: 'sign-up', code: 'not_authorized' })).toContain('invitation')
    expect(describeFailure({ op: 'profile', code: 'not_authorized' })).toBe('Your account is not allowed to do this.')
    // A grant without read: the mailbox is seen, its folders are not.
    expect(describeFailure({ op: 'folders', code: 'not_authorized' })).toBe('You do not have read access to this mailbox. It comes only from an owner or an admin of the team who reads it.')
    locale.value = 'pt'
    expect(describeFailure({ op: 'sign-in', code: 'unauthorized' })).toBe('O email ou a senha estão incorretos.')
  })
  it('words a refused sign-up invitation by whether people join teams here, signed in', () => {
    expect(describeFailure({ op: 'sign-up', code: 'not_authorized' })).toBe('This invitation cannot create an account for this address. It may have expired or been used, or it invites you to a team: sign in to the account you already have, and open the link again.')
    try {
      // Where workspaces come from elsewhere an invitation only ever creates an account: no step to send anyone to.
      configureEdition({ ...testEdition, teams: false })
      expect(describeFailure({ op: 'sign-up', code: 'not_authorized' })).toBe('This invitation cannot create an account for this address. It may have expired or been used: ask for a new one.')
    } finally {
      configureEdition(testEdition)
    }
  })
  it('says that the lists wait for the workspaces, whatever kept them from loading', () => {
    const waiting = 'Could not load your workspaces. Your mailboxes and what they take up are shown once they load: Mailie tries again by itself, or you can try now.'
    for (const code of ['unavailable', 'internal', 'rate_limited', 'invalid_response'] as const) expect(describeFailure({ op: 'load-workspaces', code })).toBe(waiting)
    expect(describeFailure({ op: 'load-workspaces', code: 'unauthorized' })).toBe('Your session ended. Sign in again.')
  })
  it('names the app-specific password when iCloud refuses the sign-in, and keeps the general texts for the rest', () => {
    expect(describeFailure({ op: 'test-login-icloud', code: 'bad_request' })).toBe('iCloud refused the sign-in. Check the address and that you used an app-specific password, not your Apple Account password.')
    expect(describeFailure({ op: 'test-login', code: 'bad_request' })).toContain('the server names')
    expect(describeFailure({ op: 'test-login-icloud', code: 'conflict' })).toBe('This address is already connected in this workspace, or was removed from it and is still kept: an owner of the workspace can recover it, or delete it for good to connect it again.')
    expect(describeFailure({ op: 'test-login-icloud', code: 'not_authorized' })).toBe('Your account is not allowed to connect mailboxes here. In a team, only its owners and admins connect them.')
    expect(describeFailure({ op: 'test-login-icloud', code: 'unavailable' })).toBe('Could not reach the server. Check your connection and try again.')
    locale.value = 'pt'
    expect(describeFailure({ op: 'test-login-icloud', code: 'bad_request' })).toBe('O iCloud recusou o acesso. Confira o endereço e se você usou uma senha específica de app, e não a senha da sua Conta Apple.')
  })
  it('names IMAP turned off where a password was refused, in every language: the code says no more than that', () => {
    const says = { en: 'IMAP is turned on for this mailbox.', pt: 'o IMAP está ativado para esta caixa de email.', es: 'IMAP esté activado para este buzón.', fr: 'IMAP est activé pour cette boîte mail.', de: 'IMAP für dieses Postfach aktiviert ist.' }
    for (const language of ['en', 'pt', 'es', 'fr', 'de'] as const) {
      locale.value = language
      for (const op of ['test-login', 'replace-password'] as const) expect(describeFailure({ op, code: 'bad_request' }), `${op} ${language}`).toContain(says[language])
      // iCloud has no switch to turn on.
      expect(describeFailure({ op: 'test-login-icloud', code: 'bad_request' }), language).not.toContain('IMAP')
    }
  })
  it('tells a new password the mail server refused from one that could not be checked, and from one that may have been saved', () => {
    expect(describeFailure({ op: 'replace-password', code: 'bad_request' })).toBe('The mail server did not accept the sign-in with this password, so nothing was changed. Check the password, that it is an app password if your provider needs one, and that IMAP is turned on for this mailbox.')
    expect(describeFailure({ op: 'replace-password', code: 'internal', retryAfter: 30 })).toBe('Mailie could not check this password right now, so nothing was changed. Try again in a moment.')
    expect(describeFailure({ op: 'replace-password', code: 'password_too_long' })).toBe('This password is too long, so it was not checked and nothing was changed. Check what you pasted.')
    expect(describeFailure({ op: 'replace-password', code: 'rate_limited', retryAfter: 13 })).toBe('Too many attempts. Wait a minute and try again.')
    const unconfirmed = 'Mailie could not confirm that the new password was saved. Try again: doing it twice is safe.'
    expect(describeFailure({ op: 'replace-password', code: 'internal' })).toBe(unconfirmed)
    expect(describeFailure({ op: 'replace-password', code: 'unavailable' })).toBe(unconfirmed)
    expect(describeFailure({ op: 'replace-password', code: 'not_authorized' })).toBe('Only someone who manages this mailbox can authorize it again.')
    expect(describeFailure({ op: 'replace-password', code: 'not_found' })).toBe('This account no longer exists.')
    expect(describeFailure({ op: 'replace-password', code: 'conflict' })).toBe('This conflicts with the current state. Reload and try again.')
  })
  it('says the reason a failing account records instead of the operation’s own text', () => {
    const left = { provider: 'gmail', email: 'ana@gmail.example', state: 'error', state_reason: REASON_NOT_GRANTED } as const
    expect(describeFailure({ op: 'wait-auth', code: 'flow_failed', account: left })).toBe(reasonText(left))
    expect(describeFailure({ op: 'complete-auth', code: 'bad_request', account: left })).toContain('allow access to Gmail')
    // Any other reason keeps the operation's text, and never shows the server's.
    const other = { ...left, state_reason: 'invalid_grant for token=abc' }
    expect(describeFailure({ op: 'complete-auth', code: 'bad_request', account: other })).toBe('The provider did not grant access. You can try again from the account.')
    expect(describeFailure({ op: 'wait-auth', code: 'flow_failed', account: other })).toBe('The provider did not complete the authorization. Try again.')
  })
  it('names the cause of a refused folder listing from the account, since the server answers 409 for all of them', () => {
    const conflict = { op: 'folders', code: 'conflict' } as const
    const password = account({ provider: 'imap', auth_kind: 'password', state: 'active' })
    expect(describeFolders(conflict, password)).toBe('The mail server did not accept the saved password, or cannot be reached from this server. If the password changed, someone who manages this mailbox enters the new one in Mailie.')
    expect(describeFolders(conflict, password)).not.toContain('authorized again')
    expect(describeFolders(conflict, account({ state: 'pending_auth' }))).toBe('Finish the authorization before listing folders.')
    expect(describeFolders(conflict, account({ state: 'needs_reauth' }))).toBe('This account needs to be authorized again before its folders can be listed.')
    expect(describeFolders(conflict, account({ state: 'active' }))).toContain('Check that IMAP is enabled')
    // The status above it says the reason; the listing says what it needs.
    expect(describeFolders(conflict, account({ state: 'needs_reauth', state_reason: REASON_MAILBOX_REFUSED }))).toBe('This account needs to be authorized again before its folders can be listed.')
    expect(describeFolders(conflict, account({ state: 'error', state_reason: REASON_NOT_GRANTED }))).toBe('This account needs to be authorized again before its folders can be listed.')
    expect(describeFolders({ op: 'folders', code: 'unavailable' }, password)).toBe('Could not list the folders. The mail server may be slow or unreachable.')
  })
})

describe('small formats', () => {
  it('count down to a deadline without going negative', () => {
    expect(countdown(1000, 1000 * 1000 - 61_000)).toBe('1:01')
    expect(countdown(1000, 2000 * 1000)).toBe('0:00')
  })
  it('make initials from a name or an address', () => {
    expect(initials('Ana Souza')).toBe('AS')
    expect(initials('bruno.lima@example.test')).toBe('BL')
    expect(initials('')).toBe('?')
  })
})

describe('an ordinary address', () => {
  it('is left alone: only an invitation fragment is rewritten', () => {
    const history = { state: null, replaceState: vi.fn() }
    vi.stubGlobal('history', history)
    vi.stubGlobal('location', new URL(`${ORIGIN}/#console-content`))
    expect(takeInvitation()).toBeNull()
    expect(history.replaceState).not.toHaveBeenCalled()
  })
})
