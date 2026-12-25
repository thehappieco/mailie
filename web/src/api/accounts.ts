// /v1/accounts: the mailboxes the caller holds a grant on, and those of a
// team they own or administer (by their role, without reading them), in every
// workspace or in the one named. Who sees what is decided by the server; this
// file only asks.

import { segment } from './endpoint'
import { checked, request } from './http'
import {
  isAccount, isAccountList, isAddAccountResult, isAuthFlow, isFolderList, isLink, isLinkStarted, isRemoval, isRemovedMailboxList,
  type Account, type AddAccountRequest, type AddAccountResult, type AuthFlow, type CompleteOAuthRequest, type FlowKind, type Folder, type Link,
  type LinkRequest, type LinkStarted, type Removal, type RemovedMailbox, type RenameAccountRequest, type ReplacePasswordRequest,
} from './types'

/**
 * A password account is signed in to before anything is stored, with a 30 s
 * budget on the server; the client waits a little longer than that so the
 * server's own answer, not our deadline, decides the outcome. A new password
 * is signed in with the same way.
 */
export const ADD_ACCOUNT_TIMEOUT_MS = 45_000
/** Listing folders dials the mail server live (60 s server budget). */
export const FOLDERS_TIMEOUT_MS = 70_000
/**
 * Completing consent exchanges the code with the provider: up to 40 s on the
 * server, after up to 20 s of checks for a link at the provider, inside a
 * 70 s route. The client waits longer, so the server's answer decides and a
 * slow provider is not reported as a failure that then succeeds.
 */
export const COMPLETE_OAUTH_TIMEOUT_MS = 75_000

/** The caller's mailboxes; with workspace, only that workspace's (?workspace=), so a view never reads another's. */
export async function listAccounts(token: string, workspace = '', signal?: AbortSignal): Promise<Account[]> {
  return checked(await request('/v1/accounts', { token, signal, query: workspace ? { workspace } : undefined }), isAccountList)
}

export async function getAccount(token: string, id: string, signal?: AbortSignal): Promise<Account> {
  return checked(await request(`/v1/accounts/${segment(id)}`, { token, signal }), isAccount)
}

/** Names a mailbox, or clears its name with "": answered as getAccount answers it. */
export async function renameAccount(token: string, id: string, displayName: string): Promise<Account> {
  const body: RenameAccountRequest = { display_name: displayName }
  return checked(await request(`/v1/accounts/${segment(id)}`, { token, method: 'PATCH', body }), isAccount)
}

/** Gives a password mailbox its new password, which the server signs in with before it keeps it: answered as getAccount answers it. */
export async function replacePassword(token: string, id: string, password: string): Promise<Account> {
  const body: ReplacePasswordRequest = { password }
  return checked(await request(`/v1/accounts/${segment(id)}/password`, { token, method: 'PUT', body, timeoutMS: ADD_ACCOUNT_TIMEOUT_MS }), isAccount)
}

export async function addAccount(token: string, body: AddAccountRequest): Promise<AddAccountResult> {
  return checked(await request('/v1/accounts', { token, body, timeoutMS: ADD_ACCOUNT_TIMEOUT_MS }), isAddAccountResult)
}

/** Starts consent again for an account that has none, or lost it. The reply is a bare flow, not {account, auth}. */
export async function startAuth(token: string, id: string, flow?: FlowKind): Promise<AuthFlow> {
  return checked(await request(`/v1/accounts/${segment(id)}/oauth/start`, { token, body: flow ? { flow } : {} }), isAuthFlow)
}

/**
 * Hands the provider's redirect back to the server, which checks it belongs
 * to this user before exchanging the code. A link at the provider's return
 * with a code carries the mailbox's first key, which the mailbox is created
 * with (docs/key-scheme.md section 12.11); a consent for a mailbox that
 * exists, and a return that carries the provider's refusal, carry none.
 */
export async function completeOAuth(token: string, redirectURL: string, key?: Omit<CompleteOAuthRequest, 'redirect_url'>): Promise<Account> {
  const body: CompleteOAuthRequest = { redirect_url: redirectURL, ...key }
  return checked(await request('/v1/accounts/oauth/callback', { token, body, timeoutMS: COMPLETE_OAUTH_TIMEOUT_MS }), isAccount)
}

/**
 * Starts a link at the provider: a Gmail or Microsoft mailbox whose address
 * the provider names once the person chose the account on its page. It
 * carries no address and no key, and the server stores no mailbox: the
 * answer is the link and where to send the browser.
 */
export async function startLink(token: string, body: LinkRequest): Promise<LinkStarted> {
  return checked(await request('/v1/accounts/oauth/links', { token, body }), isLinkStarted)
}

/** How a link this person started stands: never the mailbox it created, which getAccount reads. */
export async function getLink(token: string, id: string, signal?: AbortSignal): Promise<Link> {
  return checked(await request(`/v1/accounts/oauth/links/${segment(id)}`, { token, signal }), isLink)
}

/**
 * Deleting a removed mailbox for good deletes its index and then compacts
 * the files that held it; the route allows 150 s for that. The client waits
 * a little longer, so the server's answer decides the outcome.
 */
export const PURGE_TIMEOUT_MS = 160_000

/**
 * Removes a mailbox. The server removes nothing unless the id is repeated in
 * ?confirm=: the console sends it once the person typed the mailbox's
 * address. The answer says what it did: kept 30 days, recoverable until when,
 * or, for one that never connected, deleted at once. null is a daemon older
 * than removed mailboxes, which answered nothing and deleted it at once.
 */
export async function removeAccount(token: string, id: string): Promise<Removal | null> {
  const answer = await request<unknown>(`/v1/accounts/${segment(id)}`, { token, method: 'DELETE', query: { confirm: id } })
  return answer === undefined ? null : checked(answer, isRemoval)
}

/** The removed mailboxes of a workspace, for its owners: the oldest removal first. */
export async function listRemoved(token: string, workspace: string, signal?: AbortSignal): Promise<RemovedMailbox[]> {
  return checked(await request(`/v1/workspaces/${segment(workspace)}/removed-mailboxes`, { token, signal }), isRemovedMailboxList)
}

/** Recovers a removed mailbox within its 30 days: the answer is the mailbox, live again, its sync paused until it is resumed (or off, or held). */
export async function recoverAccount(token: string, id: string): Promise<Account> {
  return checked(await request(`/v1/accounts/${segment(id)}/recover`, { token, body: {} }), isAccount)
}

/**
 * Deletes a removed mailbox for good. As with removing it, the server deletes
 * nothing unless the id is repeated (in the body's confirm): the console
 * sends it once the person typed the mailbox's address.
 */
export async function purgeAccount(token: string, id: string): Promise<void> {
  await request<void>(`/v1/accounts/${segment(id)}/purge`, { token, body: { confirm: id }, timeoutMS: PURGE_TIMEOUT_MS })
}

export async function listFolders(token: string, id: string, signal?: AbortSignal): Promise<Folder[]> {
  return checked(await request(`/v1/accounts/${segment(id)}/folders`, { token, signal, timeoutMS: FOLDERS_TIMEOUT_MS }), isFolderList)
}
