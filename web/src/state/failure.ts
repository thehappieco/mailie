import { ApiError, type ErrorCode } from '../api/http'
import { CeremonyError, type CeremonyCode } from '../crypto/errors'
import type { LinkFacts, ReasonFacts } from '../ui/reasons'

/**
 * What the console was doing when something failed. The same code means
 * different things to a person depending on this — a 403 while changing a
 * password is a wrong current password; while signing up it is an invitation
 * that does not fit — so a failure is always the pair, and ui/errors.ts turns
 * the pair into words.
 *
 * These are the core's. An edition names its own by augmenting the interface
 * (declare module '@core/state/failure' { interface Operations { … } }) and
 * says what they mean with ui/errors.ts addDescriber.
 */
export interface Operations {
  'sign-in': true; 'sign-up': true; 'restore': true; 'sign-out': true; 'profile': true; 'password': true
  'recover': true; 'reset': true; 'step-up': true; 'recovery-code': true
  'load-accounts': true; 'load-providers': true; 'add-account': true; 'test-login': true; 'test-login-icloud': true
  'start-auth': true; 'wait-auth': true; 'complete-auth': true; 'remove-account': true; 'rename-account': true; 'replace-password': true; 'folders': true
  'start-link': true; 'complete-link': true
  'load-removed': true; 'recover-mailbox': true; 'purge-mailbox': true; 'load-notices': true; 'dismiss-notice': true
  'sync-consent': true; 'grant-sync': true; 'withdraw-sync': true; 'sync-now': true; 'lift-held-sync': true
  'pause-sync': true; 'resume-sync': true
  'actions-consent': true; 'grant-actions': true; 'withdraw-actions': true
  'load-keys': true; 'create-key': true; 'revoke-key': true; 'change-key-access': true; 'load-key-sends': true; 'load-my-keys': true
  'load-storage': true
  'load-workspaces': true; 'create-team': true; 'rename-team': true; 'accept-invite': true
  'load-members': true; 'change-member': true; 'remove-member': true; 'leave-team': true
  'load-invites': true; 'create-invite': true; 'revoke-invite': true
  'load-access': true; 'change-access': true; 'team-sync-on': true; 'team-sync-off': true
  'give-read': true; 'load-mailbox-key': true; 'supply-key': true; 'first-key': true; 'new-key': true
}
export type Operation = keyof Operations

/**
 * Beyond the transport's codes, the ones only the console can know: the
 * consent window closed, the account left pending for a failed state, the
 * server offered a flow a browser cannot finish, or the provider's redirect
 * came back malformed or too late; a new key refused because the workspace
 * holds as many as it may, or because the text they were shown is no
 * longer the one the server asks about (a 409 on creating a key is either,
 * and state/apikeys.ts reads the list again to tell which); and what the key
 * scheme refused in this browser (crypto/errors.ts); a link at the
 * provider's return left unfinished because the person closed the step-up it
 * needed; a link not started because this browser would not keep it
 * until its return; and a page the browser showed again from its
 * back/forward cache while it was leaving for the provider, before the
 * authorization was finished.
 */
export type FailureCode = ErrorCode | 'flow_expired' | 'flow_failed' | 'flow_unsupported' | 'return_invalid' | 'return_expired' | 'key_limit' | 'terms_changed'
  | 'step_up_closed' | 'storage_refused' | 'came_back' | CeremonyCode

/**
 * account is set when the failure left an account failing (a consent that
 * ended in error, a grant the mail server refused): the server records why
 * on the account, and a reason the console knows (ui/reasons.ts) says more
 * to the person than the operation's own text. retryAfter is how many
 * seconds the server asked to wait before trying again (its Retry-After), on
 * a rate limit or on a server that could not confirm something elsewhere
 * yet: what a page may say, or wait for, before offering to try again.
 * link is set when a link at the provider failed: its provider, and the
 * reason the server recorded on it (GET /v1/accounts/oauth/links/{id}),
 * which says more than the callback's code.
 */
export interface Failure { op: Operation; code: FailureCode; account?: ReasonFacts; link?: LinkFacts; partial?: PartialChange; retryAfter?: number }

/**
 * An action on more messages than one request takes is sent in parts; when a
 * later part fails, the earlier ones were still made. done is how many
 * messages the server confirmed; left, how many it did not.
 */
export interface PartialChange { done: number; left: number }

export function failure(op: Operation, error: unknown): Failure {
  const found: Failure = { op, code: error instanceof ApiError || error instanceof CeremonyError ? error.code : 'internal' }
  if (error instanceof ApiError && error.retryAfter !== undefined) found.retryAfter = error.retryAfter
  return found
}
