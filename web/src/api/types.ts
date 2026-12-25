// The HTTP contract (SPEC §4), as types and as the checks that hold a reply to
// them. The checks run on every reply the console reads, and test/contract
// runs them in strict mode over the JSON the Go handlers actually produce, so
// a field renamed on one side fails a test instead of a screen.
//
// Strict mode also refuses keys this file does not know; the running console
// tolerates them, because a daemon adding a field is not a daemon breaking one.

import { counter, filled, flag, headerText, known, oneOf, optional, record, rowID, seconds, text, type Fields } from './checks'
import { serverCodes, type ServerCode } from './http'

export type Role = 'owner' | 'member'
/**
 * icloud is stored by the daemon as an IMAP account with Apple's servers and
 * presented as its own provider; the console never sees the difference.
 */
export type ProviderID = 'gmail' | 'microsoft' | 'icloud' | 'imap'
export type AuthKind = 'oauth2' | 'password'
export type AccountState = 'pending_auth' | 'active' | 'needs_reauth' | 'disabled' | 'error'
export type FlowKind = 'web' | 'loopback' | 'pasted' | 'device'
export type SMTPSecurity = 'implicit' | 'starttls'

export interface User {
  id: string
  email: string
  name: string
  role: Role
  created_at: number
  /**
   * False for a person who signs in only through an edition's own sign-in
   * (an identity provider), with no password to change. A server older than
   * the field leaves it out: a password, as every person had one then.
   */
  has_password?: boolean
  /**
   * The UUID every wrap and grant binds the person by (docs/key-scheme.md
   * section 3.1): the browser keeps the account key under it.
   */
  seal_id?: string
  /**
   * The person's account public key, base64url of 32 bytes, written once at
   * their enrolment; absent only for a person from before the key scheme who
   * never enrolled (one who signs in through an extension gets a session only
   * once their key is written, docs/key-scheme.md section 12.10). The browser
   * compares the key it opens with it.
   */
  public_key?: string
}
/**
 * What sign-up, a reset and a password change answer: a fresh bearer token. authenticated_at is the session's step-up
 * time (unix seconds; 0 is none), which what the step-up guards needs within
 * the last ten minutes.
 */
export interface SessionReply { token: string; expires_at: number; authenticated_at?: number; user: User }
/**
 * What a sign-in answers: the session, and the account key under the
 * password, which only the password opens; and, when the account is not at
 * its target, what to derive the same password under again.
 */
export interface LoginReply extends SessionReply { password_wrap: string; rederive?: Rederive }
export interface SessionInfo { id: string; created_at: number; expires_at: number; authenticated_at?: number }
export interface Me { user: User; session: SessionInfo }
/** Argon2id parameters as the server names them; crypto/mailie.ts checkKDF decides whether a browser derives with them. */
export interface KDFWire { alg: string; m: number; t: number; p: number }
/** A salt (base64url, 16 bytes) and parameters to derive a password under. */
export interface Target { salt: string; kdf: KDFWire }
/**
 * POST /v1/auth/challenge: what an address's password is derived under, and
 * nothing more. The release that brought the key scheme also answered
 * upgrade; a console of this one ignores it, as it ignores any member it does
 * not know, and sends no password anywhere.
 */
export type Challenge = Target
/** Login's rederive: the account's target, and the ticket that stores the same password under it. */
export interface Rederive extends Target { ticket: string }
/** POST /v1/auth/signup/open and /v1/auth/reset/open: the target, and the seal id the wraps are bound to. */
export interface Opening extends Target { seal_id: string }
/** POST /v1/auth/password/begin: the current password wrap, the target of the new password, and its ticket. */
export interface PasswordBegin extends Target { password_wrap: string; ticket: string }
/** POST /v1/auth/recover/open: the account key under the recovery code, whose it is, the target, and the ticket. */
export interface RecoverOpen extends Opening { public_key: string; recovery_wrap: string; ticket: string }
/** POST /v1/auth/stepup: the session's new step-up time. */
export interface StepUpReply { authenticated_at: number }
export interface Account {
  id: string
  email: string
  display_name?: string
  provider: ProviderID
  auth_kind: AuthKind
  state: AccountState
  state_reason?: string
  sync_tier?: string
  save_sent_copy: boolean
  last_ok_at?: number
  last_error?: string
  /**
   * The mail server refused the stored password twice in a row, and no
   * sign-in worked since: nothing syncs until PUT /v1/accounts/{id}/password
   * gives a new one, though state stays active. Only a password mailbox's,
   * and absent otherwise.
   */
  password_refused?: boolean
  /** The login a password mailbox's password is for, and the server it is given to: said to whoever manages it alone. */
  login?: AccountLogin
  created_at: number
  /**
   * Whether it connected once: something to sign in to it with was stored.
   * One that never did is deleted at once when it is removed, never kept,
   * and the admin who linked it may abandon it. Its state does not say:
   * authorizing a mailbox again puts it back to pending_auth. Absent from a
   * daemon older than removed mailboxes, which deleted every one at once.
   */
  connected?: boolean
  /** Where the account's sync stands; the same block GET /v1/accounts/{id}/sync answers. */
  sync: AccountSync
  /**
   * Which moves the mailbox has somewhere to make. Absent from a daemon older
   * than actions, which then offers neither.
   */
  actions?: AccountActions
  /**
   * Whether Mailie can send from the mailbox, when the daemon says. Absent,
   * a mailbox that works can send; the server decides either way.
   */
  send?: AccountSend
  /** The workspace the mailbox belongs to. Absent from a daemon older than workspaces. */
  workspace_id?: string
  /**
   * What the caller may do with the mailbox: their grant, as far as their
   * credential reaches, and manage, which an owner or an admin of a team
   * holds on every mailbox of it by their role (seeing its card without
   * reading it). Absent from a daemon older than workspaces; the server
   * decides either way.
   */
  access?: AccountAccess
  /**
   * The mailbox's key pair at its current epoch (docs/key-scheme.md section
   * 8), for a person signed in: what a grant of it opens to. Absent for a
   * mailbox without a key, which is read by the flag alone.
   */
  mailbox_key?: MailboxKeyPair
}
/** Whose password a mailbox's is: the user Mailie signs in as, and the IMAP server. */
export interface AccountLogin { user: string; server: string }
/**
 * What a caller may do with a mailbox: read its index, act on its messages,
 * send from it, manage it. read is reading it now: the flag, and on a mailbox
 * that has a key a grant at its current epoch. waiting_key marks a person who
 * holds the flag on such a mailbox without the grant: they read nothing of it
 * until someone who reads it supplies the key.
 */
export interface AccountAccess { read: boolean; act: boolean; send: boolean; manage: boolean; waiting_key?: boolean }
/**
 * A mailbox's key pair at one epoch, as the server holds it: the public half
 * (base64url of 32 bytes) and the namespace, the same at every epoch. The
 * private key is only ever sealed, in grants.
 */
export interface MailboxKeyPair { epoch: number; public_key: string; namespace: string }
/** A person a grant may be sealed to: their seal id binds it, their account public key is what it is sealed to. */
export interface KeyRecipient { user_id: string; email: string; name: string; seal_id: string; public_key: string }
/** A person who reads a mailbox and may hand its key on. */
export interface KeySupplier { user_id: string; email: string; name: string }
/**
 * GET /v1/accounts/{id}/mailbox-key: a mailbox's key as the console of a
 * person who holds read on it needs it. The key pair and the person's own
 * grant (absent while they wait for it); waiting, to whom a reader may supply
 * the key; suppliers, who may supply it to a person waiting; keyless_readers,
 * on a mailbox without a key, whom its first key is sealed to beside its
 * writer.
 */
export interface MailboxKeyState {
  epoch?: number
  public_key?: string
  namespace?: string
  grant?: string
  waiting: KeyRecipient[]
  suppliers: KeySupplier[]
  keyless_readers: KeyRecipient[]
}
/** A grant the server stored: a mailbox's private key at one epoch sealed to one person, 88 bytes it cannot open. */
export interface SealedGrant {
  account_id: string
  user_id: string
  epoch: number
  grant: string
  /** Who sealed it; absent once that person is deleted. */
  granted_by?: string
  created_at: number
}
/**
 * The body of POST /v1/accounts/{id}/mailbox-key: a mailbox's first key, with
 * a grant for everyone who holds read with an account key, each naming the
 * account public key it was sealed to, which the server holds to theirs now.
 */
export interface FirstKeyRequest { public_key: string; namespace: string; grants: { user_id: string; grant: string; public_key: string }[] }
/** The body of PUT /v1/accounts/{id}/mailbox-key: a personal mailbox's next key, at the epoch after its current one. */
export interface NewKeyRequest { epoch: number; public_key: string; grant: string }
/**
 * The body of PUT /v1/accounts/{id}/grants/{user}: the key handed to a member
 * who holds read without it, naming the account public key it was sealed to,
 * which the server holds to theirs now.
 */
export interface SupplyKeyRequest { epoch: number; grant: string; public_key: string }
/**
 * available false: the mailbox cannot send now, for a short reason (such as
 * needs_reauth, or no SMTP server) the console never shows as it is.
 */
export interface AccountSend {
  available: boolean
  reason?: string
  /** The name its messages go out under: the owner's profile name. Absent: the address alone. */
  from_name?: string
}
/**
 * archive: the account has an archive target (Gmail's All Mail, or a folder
 * marked Archive); trash: a Trash folder. archive_reason: why archive is
 * false, when it is something the person can change; absent otherwise, and
 * from a daemon older than it.
 */
export interface AccountActions { archive: boolean; trash: boolean; archive_reason?: ArchiveReason | (string & {}) }
/**
 * all_mail_hidden: the mailbox archives to Gmail's All Mail, and its Show in
 * IMAP setting hides it. The running console reads any other reason as none;
 * the contract check holds the daemon to these.
 */
export type ArchiveReason = 'all_mail_hidden'
/**
 * The sync states the daemon reports: off (not permitted, account not active,
 * or no engine), initial (the first pass over the last 90 days), live,
 * backoff (waiting to retry) and stopped. The running console reads any other
 * as text; the contract check holds the daemon to these.
 */
export type SyncState = 'off' | 'initial' | 'live' | 'backoff' | 'stopped'
export interface AccountSync {
  /**
   * Sync is allowed: for a personal mailbox, its person agreed to it; for a
   * team's, the team's agreement stands and someone can read it; for the
   * operator's, the operator switched it on.
   */
  enabled: boolean
  running: boolean
  state: SyncState | (string & {})
  tier?: string
  folders_synced: number
  folders_total: number
  messages: number
  /** 0..100 while the initial sync runs, 100 after. */
  initial_progress: number
  last_synced_at?: number
  /** A short fixed class (needs_reauth, rate_limited, …), never the server's words. */
  error_class?: string
  next_retry_at?: number
  /**
   * A personal mailbox whose sync the operator turned off, and since when:
   * nothing syncs until its person turns it on again, never beside enabled
   * nor paused. The server's operator's turn-off deleted its index; a hold
   * an upgrade kept, over no index, reads the same, so the words name
   * nobody. Only ever true; held_since says since when. Absent from a daemon
   * older than removed mailboxes.
   */
  held?: true
  held_since?: number
  /**
   * A mailbox whose sync is paused, by someone who may (POST
   * /v1/accounts/{id}/sync/pause) or by its recovery: nothing new is
   * indexed, and what was indexed stays, read, searched and acted on, until
   * it is resumed (…/sync/resume) or its consent ends. Its consent stood when
   * it was paused, so enabled keeps its meaning; what it kept may be nothing
   * (messages 0), and a resume then indexes the last 90 days. Only ever
   * true, never beside held; paused_since says since when. Who paused it is
   * in the access directory. Absent from a daemon older than pauses.
   */
  paused?: true
  paused_since?: number
}
/** A person's answer about sync, and the revision of the text the server asks about. */
export interface SyncConsent { consented: boolean; version?: string; consented_at?: number; current_version: string }
/**
 * A person's answer about actions on their messages: sync's shape, its own
 * revision, and withdrawn_at, when the person last took it back while they
 * have not given it again (absent for a person who consents, who never
 * answered, or whose withdrawal the server did not record). Sending's answer
 * has this shape too.
 */
export interface ActionsConsent extends SyncConsent { withdrawn_at?: number }
/** One journal entry, as the event stream's data lines and the long poll both carry it. */
export interface ServerEvent { seq: number; type: string; account_id: string; at: number; payload: Record<string, unknown> }
export interface WaitResult { timed_out: boolean; lagged: boolean; events: ServerEvent[]; next_cursor: number }
/** message.new's payload. from is null when the header had no sender. */
export interface MessageNew {
  account_id: string
  message_id: number
  folder_id: number
  folder_role: string
  subject: string
  from: { name?: string; email: string } | null
  internal_date: number
  first_copy: boolean
  first_inbox_copy: boolean
}
export interface AuthFlow {
  flow: FlowKind
  auth_url?: string
  state?: string
  user_code?: string
  verification_uri?: string
  expires_at?: number
}
export interface AddAccountResult { account: Account; auth?: AuthFlow }
/**
 * Where a link at the provider stands: waiting for the provider's return;
 * finishing, its return taken and its mailbox being created; connected; or
 * failed.
 */
export type LinkState = 'waiting' | 'finishing' | 'connected' | 'failed'
/**
 * The body of POST /v1/accounts/oauth/links: a Gmail or Microsoft mailbox
 * linked without its address, which the provider names once the person chose
 * the account on its page. It carries no address and no key: the mailbox's
 * key goes with the return (CompleteOAuthRequest), which creates it.
 */
/**
 * A link at the provider's start, as this console sends it: no name and no
 * team agreement, which come once the mailbox is connected (renameAccount, a
 * team's sync switch). The server still takes both, from a console of the
 * release before and from API callers.
 */
export interface LinkRequest {
  provider: 'gmail' | 'microsoft'
  /** web, the only flow a link takes; left out, it is the one. */
  flow?: 'web'
  /** The workspace shown: the caller's personal workspace, or a team they own or administer; left out, the personal one. */
  workspace_id?: string
}
/** The longest name a mailbox keeps, in characters: the server's one name rule. */
export const MAILBOX_NAME_MAX = 200
/** A mailbox renamed (PATCH /v1/accounts/{id}): "" clears its name. */
export interface RenameAccountRequest { display_name: string }
/** The longest password a mailbox is given, in bytes of UTF-8: the server refuses a longer one before it asks the mail server. */
export const MAILBOX_PASSWORD_MAX_BYTES = 4096
/** A password mailbox's new password (PUT /v1/accounts/{id}/password): signed in with once, and stored only if that worked. */
export interface ReplacePasswordRequest { password: string }
/**
 * A link at the provider as its starter reads it (GET
 * /v1/accounts/oauth/links/{id}): never the mailbox it created, which GET
 * /v1/accounts/{id} shows to whoever may see it. workspace_id is absent for
 * the starter's personal workspace; account_id is there only while
 * connected, and email (once the provider named one) and reason only while
 * failed. reason is the server's fixed English text (ui/reasons.ts), matched
 * and never shown.
 */
export interface Link {
  id: string
  provider: 'gmail' | 'microsoft'
  workspace_id?: string
  state: LinkState
  expires_at: number
  account_id?: string
  email?: string
  reason?: string
}
/** What starting a link answers: the link, and where to send the browser. */
export interface LinkStarted { link: Link; auth: AuthFlow }
/**
 * The body of POST /v1/accounts/oauth/callback: the address the browser
 * landed on and, for a link at the provider's return with a code, the
 * mailbox's first key, made and sealed then (docs/key-scheme.md section
 * 12.11); a consent for a mailbox that exists carries none.
 */
export interface CompleteOAuthRequest {
  redirect_url: string
  public_key?: string
  namespace?: string
  grant?: string
}
export interface Provider { id: ProviderID; oauth: boolean; password: boolean; flows: FlowKind[] }
export interface Folder {
  /**
   * The folder's id in Mailie's index: what GET /v1/messages filters by.
   * Present only when the listing comes from the index; a live listing has
   * nothing indexed to filter.
   */
  id?: number
  name: string
  display_name: string
  role?: string
  role_source?: string
  selectable: boolean
  synced: boolean
  messages?: number
  unseen?: number
  /** Present only when the listing comes from the index: new, initial, live, resync, error or disabled. */
  sync_state?: string
}
export interface Invite { email: string; role: Role; url: string; expires_at: number }
export interface ErrorBody { code: ServerCode; message: string }
/**
 * What a workspace key may do at most (docs/workspaces.md, "API keys"): read
 * (search and read), write (read, and the actions on messages), or send
 * (write, and sending email). What it does on each mailbox is what it holds
 * there (KeyMailbox), within its scope.
 */
export type KeyScope = 'read' | 'write' | 'send'
/** How long a new key lives, in days: the three lifetimes a key may be created with. */
export type KeyLifetime = 30 | 90 | 365
/** What a key holds on one mailbox: read its index, act on its messages, send from it. act never comes without read. */
export interface KeyFlags { read: boolean; act: boolean; send: boolean }
/**
 * What a key holds on one mailbox, as its workspace lists it: who set it last
 * ("usr_…" or "migration"; absent once that person is deleted) and when.
 */
export interface KeyMailbox extends KeyFlags {
  account_id: string
  workspace_id: string
  granted_by?: string
  updated_at: number
}
/**
 * How a key came to be in its workspace: "person" for a person's key made for
 * mailboxes they chose, "person-all" for one made for every mailbox of
 * theirs, which the upgrade to workspace keys moved into their workspace
 * (the second with the mailboxes its person read then, and none linked
 * since). Absent for a key made as keys are now.
 */
export type KeyOrigin = 'person' | 'person-all'
/**
 * Why a key stopped (docs/workspaces.md, "API keys"), as the server recorded
 * it in the write that revoked the key, once: someone revoked it ("manual");
 * the person who created it left its workspace, was disabled on this server,
 * suspended, or deleted, or their account was recovered; the last mailbox it
 * could reach was removed ("restriction_emptied"); or an upgrade of the
 * server stopped it ("migration").
 */
export type KeyStopReason = 'manual' | 'creator_left' | 'creator_disabled' | 'creator_suspended' | 'creator_deleted'
  | 'account_recovered' | 'restriction_emptied' | 'migration'
/**
 * A key of a workspace, as its owners and admins list it (GET
 * /v1/workspaces/{id}/apikeys), and as the person who created it does (GET
 * /v1/me/apikeys). Never the secret: that exists once, in the answer to the
 * call that created the key.
 *
 * carried_over: a person's key the upgrade found reaching mailboxes of
 * several workspaces, with no workspace of its own: it keeps exactly those,
 * gains none, and is revoked with its last; a workspace lists it with its own
 * mailboxes and counts the others (other_workspaces) without naming them.
 * created_by: the person who created it, absent once they are deleted.
 * sends: whether it can send at all (the send scope, on a server whose keys
 * may send, under the current key terms). terms_version: the revision of the
 * key terms its creator agreed to. stop_reason: why a revoked key stopped;
 * absent on a live key, and on one revoked before the server recorded why.
 */
export interface WorkspaceKey {
  prefix: string
  name: string
  /** The running console reads a scope it does not know as its identifier. */
  scope: KeyScope | (string & {})
  workspace_id?: string
  carried_over?: boolean
  origin?: KeyOrigin | (string & {})
  mailboxes: KeyMailbox[]
  other_workspaces?: number
  created_by?: string
  created_at: number
  expires_at: number
  last_used_at?: number
  revoked_at?: number
  /** The running console reads a reason it does not know as its identifier. */
  stop_reason?: KeyStopReason | (string & {})
  /** Neither revoked nor expired, by the server's clock. */
  live: boolean
  terms_version: string
  sends: boolean
}
/** The answer to creating a key: the key as listed, and its secret, "<prefix>.<secret>", this once. */
export interface CreatedKey extends WorkspaceKey { key: string }
/**
 * A live API key holding something on a mailbox, as the access directory
 * lists it to the workspace's owners and admins. Keys never count as readers.
 */
export interface MailboxKey extends KeyFlags {
  prefix: string
  name: string
  scope: KeyScope | (string & {})
  created_by?: string
  granted_by?: string
  updated_at: number
  carried_over?: boolean
}
/**
 * One of a key's sends, as its workspace's owners and admins list them (GET
 * /v1/workspaces/{id}/apikeys/{prefix}/sends): what Mailie keeps of a send for
 * 30 days. Never who it went to, its subject or its text: how many
 * recipients, how many attempts, and where the copy Mailie files in Sent
 * stands.
 */
export interface KeySend {
  account_id: string
  idempotency_key: string
  state: SendState | (string & {})
  message_id: string
  reason?: string
  attempts: number
  recipients: number
  sent_copy: string
  created_at: number
  updated_at: number
  sent_at?: number
}
/**
 * Where a send stands: sending, sent (the server accepted it), failed
 * (nothing was delivered), or unknown (the connection dropped after the
 * message was handed over: it may have been delivered, and it is never
 * sent again by itself).
 */
export type SendState = 'sending' | 'sent' | 'failed' | 'unknown'
/**
 * What one of the caller's mailboxes holds in this server's database, as GET
 * /v1/me/storage reports it, under the answer's rule_version.
 *
 * messages: the copies indexed, one in each folder a message is in. bytes:
 * what the database holds for the mailbox, counted by the rule (its live
 * messages' rows, their parts, its folders and its open drafts, each value
 * by its bytes; never the full-text index). provider_bytes: those copies'
 * sizes as the mail server reports them, not what the index keeps of them.
 * Zeros, but for its folders' bytes, for a mailbox whose index is gone or
 * was never made. removed: a mailbox removed and kept until it is deleted for
 * good, which still counts until then (docs/workspaces.md, "Removed
 * mailboxes"); listed only to whoever lists it on the removed mailboxes' own
 * paths. A daemon older than the rule says neither provider_bytes nor
 * removed, and lists no removed mailbox.
 */
export interface MailboxStorage {
  account_id: string
  /** The workspace the mailbox belongs to. Absent from a daemon older than workspaces. */
  workspace_id?: string
  email: string
  removed?: boolean
  messages: number
  bytes: number
  provider_bytes?: number
}
/**
 * The caller's mailboxes of one workspace, summed, the removed ones among
 * them (mailboxes counts them too): never a workspace's whole usage.
 */
export interface WorkspaceStorage { workspace_id: string; mailboxes: number; messages: number; bytes: number; provider_bytes?: number }
/** What the caller's mailboxes hold, summed: every one listed, the removed ones included. */
export interface StorageTotal { messages: number; bytes: number; provider_bytes?: number }
/**
 * GET /v1/me/storage: the caller's mailboxes and their sums, per workspace
 * and in all, every bytes counted by one rule (rule_version: compare figures
 * only under one version; absent from a daemon older than the rule).
 *
 * database_bytes, the size of the database file and its write-ahead log on
 * disk (everyone's), is told to the operator alone: an unrestricted instance
 * key with the admin scope. A person's session is never told it.
 */
export interface Storage {
  rule_version?: number
  mailboxes: MailboxStorage[]
  /** mailboxes summed per workspace. Absent from a daemon older than workspaces. */
  workspaces?: WorkspaceStorage[]
  total: StorageTotal
  database_bytes?: number
}
/** What a key is given on one mailbox when it is created. */
export interface KeyMailboxRequest extends KeyFlags { account_id: string }
/** The body of POST /v1/workspaces/{id}/apikeys. mailboxes is left out for a key that reaches nothing yet. */
export interface CreateKeyRequest {
  name: string
  scope: KeyScope
  ttl_days: KeyLifetime
  terms_version: string
  mailboxes?: KeyMailboxRequest[]
}

/** The body of POST /v1/accounts. Unknown fields are refused by the daemon, so only these are ever sent. */
export interface AddAccountRequest {
  email: string
  display_name?: string
  provider: ProviderID
  /** The workspace to link it into: a team the caller owns or administers. Left out, the caller's personal workspace. */
  workspace_id?: string
  /**
   * Into a team only: the revision of the sync text the owner or admin was
   * shown, which gives the team's agreement to sync it with the link. Left
   * out, the mailbox is linked with sync off.
   */
  sync_consent_version?: string
  password?: string
  imap_host?: string
  imap_port?: number
  smtp_host?: string
  smtp_port?: number
  smtp_tls?: SMTPSecurity
  login_user?: string
  flow?: FlowKind
  /**
   * The mailbox's first key, which the linking browser made
   * (docs/key-scheme.md section 12.11): the public half, base64url of 32
   * bytes; a fresh namespace; and the linker's own grant at epoch 1,
   * base64url of 88 bytes. A person's link carries all three.
   */
  public_key?: string
  namespace?: string
  grant?: string
}

/**
 * Where a mailbox belongs (docs/workspaces.md): a person's own (personal),
 * one shared by people (team), or the one the operator's instance keys reach
 * (operator), which no person is ever a member of.
 */
export type WorkspaceKind = 'personal' | 'team' | 'operator'
/**
 * Where a workspace and its memberships come from: created and changed here
 * (local), or mirrored from elsewhere and never changed here (platform).
 */
export type WorkspaceSource = 'local' | 'platform'
/** A person's role in a workspace: owners and admins administer people and grants, and manage every mailbox, and read none by it. */
export type WorkspaceRole = 'owner' | 'admin' | 'member'
/** A membership that is disabled is listed and reaches nothing. */
export type MemberStatus = 'active' | 'disabled'

/**
 * A workspace as the caller sees it (GET /v1/workspaces). role and status
 * are the caller's own membership; name is a team's, and empty for a
 * personal workspace, which the console names itself.
 */
export interface Workspace {
  id: string
  kind: WorkspaceKind | (string & {})
  source: WorkspaceSource | (string & {})
  name: string
  role?: WorkspaceRole | (string & {})
  status?: MemberStatus | (string & {})
  /** Counts, in the operator's listing only. */
  members?: number
  mailboxes?: number
  created_at: number
  /**
   * When a team closed: nothing in it is used until it reopens, its
   * mailboxes reach nobody and nothing of it changes. Absent while it is
   * open, and for every workspace that is not a team.
   */
  closed_at?: number
  /**
   * A team on a server whose edition does not offer teams yet: nothing in
   * it is used there, and nothing of it is lost. Only ever true, and only on
   * a team.
   */
  withheld?: true
}
/**
 * A membership of a workspace. last_owner and last_reader_of mark the
 * protections in advance: the last active owner is never demoted, disabled
 * or removed, and the last person who can read a mailbox of the team keeps
 * Read, and is neither disabled nor removed, while it is so.
 */
export interface Member {
  user_id: string
  email: string
  name: string
  role: WorkspaceRole | (string & {})
  status: MemberStatus | (string & {})
  /** Switched off on the server: the membership counts for nothing until they are back. */
  person_disabled?: boolean
  /**
   * Switched off by a suspension, which only lifts where it was decided:
   * person_disabled is set too. Their grants are kept, unusable, until it
   * lifts. Absent otherwise, and from a daemon older than suspensions.
   */
  person_suspended?: boolean
  last_owner: boolean
  /**
   * The team's mailboxes this person alone can read, and any removed one they
   * alone would read once recovered, until it is deleted for good: by its id
   * alone, not in the person's own list (the team's owners find it among its
   * removed mailboxes). Absent from a daemon older than the rule.
   */
  last_reader_of?: string[]
  /**
   * What a grant to the person is bound by and sealed to: their seal id, and
   * their account public key, absent until they enrol (who is then given
   * read by the flag alone, and the key later). Absent from a daemon older
   * than mailbox keys.
   */
  seal_id?: string
  public_key?: string
  joined_at: number
}
/** What one person holds on one mailbox. act never comes without read. */
export interface Grant {
  account_id: string
  user_id: string
  read: boolean
  act: boolean
  send: boolean
  manage: boolean
  /** Who set it last: a person's id, a key's, or the migration's; absent once that person is deleted. */
  granted_by?: string
  updated_at: number
  /**
   * The person holds the mailbox's key at its current epoch: on a mailbox
   * that has a key, what reading takes beside read; never on one without.
   * Absent from a daemon older than mailbox keys.
   */
  sealed?: boolean
}
/**
 * A mailbox's own agreement to sync, as its workspace's owners and admins
 * see it: a team mailbox's is the team's, given by one of them on its behalf;
 * an operator mailbox's is the operator's switch. enabled_by is who gave it
 * ("usr_…", "key:<prefix>" or "cli"; absent once that person is deleted) and
 * version the revision of the sync text it was given to, which current says
 * is the one the server asks about now. migrated: an agreement the upgrade
 * carried over from the person who linked the mailbox, still tied to them
 * until an owner or an admin gives it again for the team (with enabled false,
 * a mailbox kept stopped, with its index, because that person was disabled).
 */
export interface MailboxConsent {
  enabled: boolean
  enabled_at?: number
  enabled_by?: string
  version?: string
  migrated?: boolean
  current: boolean
}
/**
 * One mailbox of a workspace and who holds what on it: the access directory,
 * addresses and grants, never what the mailbox holds. linked_by says who
 * connected it, for the record only. readers counts the active members who
 * can read it (keys and roles never count), and no_reader marks a team
 * mailbox nobody can read: it syncs nothing, and only removing it gives
 * anyone Read on it again. sync is its own agreement to sync; absent for a
 * personal mailbox, which syncs under its person's. keys are the API keys
 * holding something on it, which never count as readers.
 */
export interface MailboxAccess {
  account_id: string
  email: string
  provider: ProviderID | (string & {})
  state: AccountState | (string & {})
  linked_by?: string
  sync?: MailboxConsent
  /**
   * The mailbox's sync paused, when (paused_at) and by whom (paused_by:
   * "usr_…", "key:<prefix>" or "cli", whoever paused or recovered it;
   * absent once that person is deleted, and for a pause an upgrade made of a
   * recovery's hold). Both absent when it is not paused, and from a daemon
   * older than pauses.
   */
  paused_at?: number
  paused_by?: string
  /** Absent from a daemon older than the last-reader rule. */
  readers?: number
  no_reader?: boolean
  /** The mailbox key's current epoch; absent for a mailbox without a key, which is read by the flag alone. */
  epoch?: number
  grants: Grant[]
  /** The live API keys holding something on it. Absent from a daemon older than workspace keys. */
  keys?: MailboxKey[]
}
/**
 * The body of PUT /v1/accounts/{id}/sync: a team's agreement on or off, on
 * to the sync text revision shown; and, from a personal mailbox's person,
 * {enabled: true} alone, which lifts the hold of the operator's turn-off and
 * nothing more (a pause is ended by POST …/sync/resume). removed_only, with
 * enabled false, turns off only a removed mailbox's kept index: one
 * recovered since is a 409, nothing of it turned off.
 */
export interface MailboxSyncRequest { enabled: boolean; version?: string; removed_only?: boolean }
/**
 * What removing a mailbox did (DELETE /v1/accounts/{id}): kept 30 days,
 * recoverable by its workspace's owners until purge_after (unix seconds),
 * then deleted for good; or, for one that never connected, deleted at once
 * (purged), with nothing kept.
 */
export interface Removal { account_id: string; purged: boolean; purge_after?: number }
/**
 * A removed mailbox, as its workspace's owners see it
 * (GET /v1/workspaces/{id}/removed-mailboxes): when it was removed and by
 * whom ("usr_…", "key:<prefix>" or "cli"; absent once that person is
 * deleted), until when it is kept, whether it keeps an index a recovery
 * catches up from (none once its sync was turned off meanwhile), and how
 * many people would read it again. A team mailbox nobody would read
 * (no_reader) is not recovered: it is deleted for good and connected again.
 * One that only someone suspended on the server would read, once resumed,
 * is not no_reader: it waits for them, and is recovered paused, resumed once someone reads it.
 */
export interface RemovedMailbox {
  id: string
  workspace_id: string
  email: string
  display_name?: string
  provider: ProviderID | (string & {})
  removed_at: number
  removed_by?: string
  purge_after: number
  index_kept: boolean
  readers: number
  /** A team mailbox nobody would read once recovered, someone suspended who would once resumed aside. Absent from an older daemon, where readers alone says. */
  no_reader?: boolean
}
/**
 * What a person's notice is about: a mailbox they read removed, a team
 * mailbox's sync turned off (its index deleted), or a team mailbox's sync
 * paused (its index kept), each by someone else.
 */
export type NoticeKind = 'removed' | 'sync_off' | 'paused'
/** Where the mailbox a notice is about stands now: removed (kept, recoverable), deleted for good, or live. */
export type NoticeStanding = 'removed' | 'deleted' | 'live'
/**
 * One of a person's notices (GET /v1/me/notices): something someone else
 * did to a mailbox they read, kept until they dismiss it, a recovery (of a
 * removal) or the pause's end (of a pause) withdraws it, or the journal
 * entry it belongs to goes (90 days at most).
 * mailbox is its
 * address while it is kept, and a masked hint of it ("a…@example.com"), or
 * its name, once it is deleted for good; workspace_name is a team's, absent
 * for a personal workspace and once the team is gone; recoverable_until,
 * for a mailbox removed and still kept, is when it is deleted for good.
 */
export interface PersonNotice {
  id: string
  kind: NoticeKind | (string & {})
  workspace_id: string
  workspace_name?: string
  account_id: string
  mailbox: string
  at: number
  state: NoticeStanding | (string & {})
  recoverable_until?: number
}
/**
 * An invitation into a team, as its owners and admins see it. url, the link
 * to send, is in the answer that creates it and nowhere else.
 */
export interface TeamInvite {
  id: string
  email: string
  workspace_id: string
  role: WorkspaceRole | (string & {})
  url?: string
  created_by?: string
  created_at: number
  expires_at: number
}
/** The four flags of a grant, as a request sets them: exactly these. */
export interface GrantFlags { read: boolean; act: boolean; send: boolean; manage: boolean }
/**
 * The body of PUT /v1/accounts/{id}/access/{user}: the flags, and with read
 * given on a mailbox that has a key to a person with an account key, their
 * grant at its current epoch and the account public key it was sealed to,
 * which the server holds to theirs now. from, when sent, is what the page
 * drew the person holding: the server sets the flags only while they hold
 * exactly that, and is a conflict otherwise.
 */
export interface GrantChange extends GrantFlags { grant?: string; public_key?: string; from?: GrantFlags }
/** A change to a membership: a field left out stays as it is. */
export interface MemberChange { role?: WorkspaceRole; status?: MemberStatus }

export const roles: readonly Role[] = ['owner', 'member']
export const workspaceKinds: readonly WorkspaceKind[] = ['personal', 'team', 'operator']
export const workspaceSources: readonly WorkspaceSource[] = ['local', 'platform']
export const workspaceRoles: readonly WorkspaceRole[] = ['owner', 'admin', 'member']
export const memberStatuses: readonly MemberStatus[] = ['active', 'disabled']
export const providerIDs: readonly ProviderID[] = ['gmail', 'microsoft', 'icloud', 'imap']
export const authKinds: readonly AuthKind[] = ['oauth2', 'password']
export const accountStates: readonly AccountState[] = ['pending_auth', 'active', 'needs_reauth', 'disabled', 'error']
export const flowKinds: readonly FlowKind[] = ['web', 'loopback', 'pasted', 'device']
export const linkProviders: readonly Link['provider'][] = ['gmail', 'microsoft']
export const linkStates: readonly LinkState[] = ['waiting', 'finishing', 'connected', 'failed']
export const syncStates: readonly SyncState[] = ['off', 'initial', 'live', 'backoff', 'stopped']
export const archiveReasons: readonly ArchiveReason[] = ['all_mail_hidden']
export const noticeKinds: readonly NoticeKind[] = ['removed', 'sync_off', 'paused']
export const noticeStandings: readonly NoticeStanding[] = ['removed', 'deleted', 'live']
export const keyScopes: readonly KeyScope[] = ['read', 'write', 'send']
export const keyOrigins: readonly KeyOrigin[] = ['person', 'person-all']
export const keyStopReasons: readonly KeyStopReason[] = ['manual', 'creator_left', 'creator_disabled', 'creator_suspended',
  'creator_deleted', 'account_recovered', 'restriction_emptied', 'migration']
export const sendStates: readonly SendState[] = ['sending', 'sent', 'failed', 'unknown']
export const sentCopyStates = ['n/a', 'pending', 'appended', 'failed'] as const
export const keyLifetimes: readonly KeyLifetime[] = [30, 90, 365]
/** internal/events: the closed vocabulary of the journal. */
export const eventTypes = ['message.new', 'message.flags', 'message.moved', 'message.deleted', 'folder.changed', 'account.state', 'send.finished', 'sync.progress'] as const
export const folderSyncStates = ['new', 'initial', 'live', 'resync', 'error', 'disabled'] as const

/** A seal id or a namespace in its one spelling: a lowercase UUIDv4 (crypto/mailie.ts isSealID decides what is bound). */
export const isSealIDText = (v: unknown): v is string => typeof v === 'string' && /^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/.test(v)
/** base64url without padding of n bytes. */
export const isB64 = (n: number) => (v: unknown): v is string => typeof v === 'string' && v.length === Math.ceil(n * 4 / 3) && /^[A-Za-z0-9_-]+$/.test(v)
/** A single-use ticket of a ceremony: base64url of 32 bytes. */
const isTicket = isB64(32)

export function isUser(v: unknown, strict = false): v is User {
  return record(v) && known(v, ['id', 'email', 'name', 'role', 'created_at', 'has_password', 'seal_id', 'public_key'], strict)
    && filled(v.id, 64) && filled(v.email, 320) && text(v.name, 1024) && oneOf(roles)(v.role) && seconds(v.created_at)
    // The daemon that writes the fixtures always says; an older one may not.
    && (strict ? flag(v.has_password) && isSealIDText(v.seal_id) : optional(v.has_password, flag) && optional(v.seal_id, isSealIDText))
    && optional(v.public_key, isB64(32))
}

/**
 * Whether a mailbox never connected: nothing to sign in to it with was ever
 * stored, so removing it deletes it at once. The server says (connected); its
 * state does not, since authorizing a mailbox that connected again puts it
 * back to pending_auth. A daemon that does not say leaves its state alone to
 * tell.
 */
export function neverConnected(account: Pick<Account, 'state' | 'connected'>): boolean {
  return account.connected === undefined ? account.state === 'pending_auth' : !account.connected
}

/** Whether the person holds an account key: enrolled in the key scheme, with a public key the server serves. */
export function enrolled(user: User | null | undefined): boolean {
  return !!user?.public_key && !!user.seal_id
}

/** Whether the person signs in with a password here, which they may change: every person, but one who signs in only another way. */
export function hasPassword(user: User | null | undefined): boolean {
  return user?.has_password !== false
}

/** Bearer tokens are opaque here; the bounds only keep a corrupt value out of a header. */
export function isToken(v: unknown): v is string {
  return filled(v, 4096) && !/\s/.test(v)
}

export function isSessionReply(v: unknown, strict = false): v is SessionReply {
  return record(v) && known(v, ['token', 'expires_at', 'authenticated_at', 'user'], strict)
    && isToken(v.token) && seconds(v.expires_at) && isUser(v.user, strict)
    && (strict ? seconds(v.authenticated_at) : optional(v.authenticated_at, seconds))
}

export function isLoginReply(v: unknown, strict = false): v is LoginReply {
  if (!record(v) || !known(v, ['token', 'expires_at', 'authenticated_at', 'user', 'password_wrap', 'rederive'], strict)) return false
  const { password_wrap, rederive, ...session } = v
  return isSessionReply(session, strict) && isB64(61)(password_wrap) && optional(rederive, x => isRederive(x, strict))
    // A sign-in names the person it signed in, with the key it opens.
    && isSealIDText((v.user as User).seal_id) && isB64(32)((v.user as User).public_key)
}

export function isMe(v: unknown, strict = false): v is Me {
  if (!record(v) || !known(v, ['user', 'session'], strict) || !isUser(v.user, strict)) return false
  const s = v.session
  return record(s) && known(s, ['id', 'created_at', 'expires_at', 'authenticated_at'], strict)
    && filled(s.id, 64) && seconds(s.created_at) && seconds(s.expires_at)
    && (strict ? seconds(s.authenticated_at) : optional(s.authenticated_at, seconds))
}

/** The shape of KDF parameters; whether a browser derives with them is crypto/mailie.ts checkKDF's to say. */
export function isKDFWire(v: unknown, strict = false): v is KDFWire {
  return record(v) && known(v, ['alg', 'm', 't', 'p'], strict) && filled(v.alg, 32) && counter(v.m) && counter(v.t) && counter(v.p)
}

function isTarget(v: Fields, strict: boolean): boolean {
  return isB64(16)(v.salt) && isKDFWire(v.kdf, strict)
}

export function isChallenge(v: unknown, strict = false): v is Challenge {
  return record(v) && known(v, ['salt', 'kdf'], strict) && isTarget(v, strict)
}

export function isRederive(v: unknown, strict = false): v is Rederive {
  return record(v) && known(v, ['salt', 'kdf', 'ticket'], strict) && isTarget(v, strict) && isTicket(v.ticket)
}

export function isOpening(v: unknown, strict = false): v is Opening {
  return record(v) && known(v, ['salt', 'kdf', 'seal_id'], strict) && isTarget(v, strict) && isSealIDText(v.seal_id)
}

export function isPasswordBegin(v: unknown, strict = false): v is PasswordBegin {
  return record(v) && known(v, ['salt', 'kdf', 'password_wrap', 'ticket'], strict) && isTarget(v, strict)
    && isB64(61)(v.password_wrap) && isTicket(v.ticket)
}

export function isRecoverOpen(v: unknown, strict = false): v is RecoverOpen {
  return record(v) && known(v, ['salt', 'kdf', 'seal_id', 'public_key', 'recovery_wrap', 'ticket'], strict) && isTarget(v, strict)
    && isSealIDText(v.seal_id) && isB64(32)(v.public_key) && isB64(61)(v.recovery_wrap) && isTicket(v.ticket)
}

export function isStepUpReply(v: unknown, strict = false): v is StepUpReply {
  return record(v) && known(v, ['authenticated_at'], strict) && seconds(v.authenticated_at)
}

export function isAccount(v: unknown, strict = false): v is Account {
  return record(v) && known(v, ['id', 'email', 'display_name', 'provider', 'auth_kind', 'state', 'state_reason', 'sync_tier', 'save_sent_copy', 'last_ok_at', 'last_error', 'password_refused', 'login', 'created_at', 'connected', 'sync', 'actions', 'send', 'workspace_id', 'access', 'mailbox_key'], strict)
    && filled(v.id, 64) && filled(v.email, 320) && optional(v.display_name, x => text(x, 1024))
    && oneOf(providerIDs)(v.provider) && oneOf(authKinds)(v.auth_kind) && oneOf(accountStates)(v.state)
    && optional(v.state_reason, text) && optional(v.sync_tier, x => text(x, 64)) && flag(v.save_sent_copy)
    && optional(v.last_ok_at, seconds) && optional(v.last_error, text) && seconds(v.created_at)
    && optional(v.password_refused, flag) && optional(v.login, x => isAccountLogin(x, strict))
    && (strict ? flag(v.connected) : optional(v.connected, flag))
    && isAccountSync(v.sync, strict)
    // The daemon that writes the fixtures always says; an older one may not.
    && (strict ? isAccountActions(v.actions, strict) : optional(v.actions, x => isAccountActions(x)))
    && optional(v.send, x => isAccountSend(x, strict))
    && (strict ? filled(v.workspace_id, 64) && isAccountAccess(v.access, strict)
      : optional(v.workspace_id, x => filled(x, 64)) && optional(v.access, x => isAccountAccess(x)))
    && optional(v.mailbox_key, x => isMailboxKeyPair(x, strict))
    // Only a mailbox that has a key keeps anyone waiting for it.
    && (!strict || !(v.access as AccountAccess | undefined)?.waiting_key || v.mailbox_key !== undefined)
    // Only a password is refused, and only who manages the mailbox is told whose it is.
    && (!strict || v.auth_kind === 'password' || (v.password_refused === undefined && v.login === undefined))
    && (!strict || v.login === undefined || (v.access as AccountAccess).manage)
}

function isAccountLogin(v: unknown, strict = false): v is AccountLogin {
  return record(v) && known(v, ['user', 'server'], strict) && filled(v.user) && filled(v.server)
}

export function isAccountAccess(v: unknown, strict = false): v is AccountAccess {
  return record(v) && known(v, ['read', 'act', 'send', 'manage', 'waiting_key'], strict)
    && flag(v.read) && flag(v.act) && flag(v.send) && flag(v.manage) && optional(v.waiting_key, flag)
    // Waiting for the key is reading nothing, and so acting on nothing.
    && (!strict || !v.waiting_key || (!v.read && !v.act))
}

/** A grant on the wire: base64url of 88 bytes. */
export const isGrantText = isB64(88)

export function isMailboxKeyPair(v: unknown, strict = false): v is MailboxKeyPair {
  return record(v) && known(v, ['epoch', 'public_key', 'namespace'], strict)
    && epochOf(v.epoch) && isB64(32)(v.public_key) && isSealIDText(v.namespace)
}

/** An epoch of a mailbox key: 1 to 65535. */
const epochOf = (v: unknown): v is number => Number.isInteger(v) && (v as number) >= 1 && (v as number) <= 65535

export function isKeyRecipient(v: unknown, strict = false): v is KeyRecipient {
  return record(v) && known(v, ['user_id', 'email', 'name', 'seal_id', 'public_key'], strict)
    && filled(v.user_id, 64) && filled(v.email, 320) && text(v.name, 1024) && isSealIDText(v.seal_id) && isB64(32)(v.public_key)
}

export function isKeySupplier(v: unknown, strict = false): v is KeySupplier {
  return record(v) && known(v, ['user_id', 'email', 'name'], strict)
    && filled(v.user_id, 64) && filled(v.email, 320) && text(v.name, 1024)
}

export function isMailboxKeyState(v: unknown, strict = false): v is MailboxKeyState {
  if (!record(v) || !known(v, ['epoch', 'public_key', 'namespace', 'grant', 'waiting', 'suppliers', 'keyless_readers'], strict)) return false
  const keyed = v.epoch !== undefined
  return optional(v.epoch, epochOf) && optional(v.public_key, isB64(32)) && optional(v.namespace, isSealIDText)
    && optional(v.grant, isGrantText)
    && Array.isArray(v.waiting) && v.waiting.every(item => isKeyRecipient(item, strict))
    && Array.isArray(v.suppliers) && v.suppliers.every(item => isKeySupplier(item, strict))
    && Array.isArray(v.keyless_readers) && v.keyless_readers.every(item => isKeyRecipient(item, strict))
    // A key pair is whole or absent; a grant, the waiting and the suppliers
    // only beside one, and the first key's recipients only without one.
    && (!strict || ((v.public_key !== undefined) === keyed && (v.namespace !== undefined) === keyed
      && (keyed || (v.grant === undefined && v.waiting.length === 0 && v.suppliers.length === 0))
      && (!keyed || v.keyless_readers.length === 0)
      // Whoever reads it is offered the waiting, whoever waits the suppliers: never both.
      && (v.grant === undefined || v.suppliers.length === 0) && (v.grant !== undefined || v.waiting.length === 0)))
}

export function isSealedGrant(v: unknown, strict = false): v is SealedGrant {
  return record(v) && known(v, ['account_id', 'user_id', 'epoch', 'grant', 'granted_by', 'created_at'], strict)
    && filled(v.account_id, 64) && filled(v.user_id, 64) && epochOf(v.epoch) && isGrantText(v.grant)
    && optional(v.granted_by, x => filled(x, 128)) && seconds(v.created_at)
}

export function isAccountSend(v: unknown, strict = false): v is AccountSend {
  // A reason is only ever why a mailbox cannot send.
  return record(v) && known(v, ['available', 'reason', 'from_name'], strict) && flag(v.available)
    && optional(v.reason, x => filled(x, 64)) && (!strict || v.reason === undefined || v.available === false)
    && optional(v.from_name, x => filled(x, 256))
}

export function isAccountActions(v: unknown, strict = false): v is AccountActions {
  return record(v) && known(v, ['archive', 'trash', 'archive_reason'], strict) && flag(v.archive) && flag(v.trash)
    // A reason is only ever why there is no archive.
    && (strict ? optional(v.archive_reason, oneOf(archiveReasons)) && (v.archive_reason === undefined || v.archive === false)
      : optional(v.archive_reason, x => filled(x, 64)))
}

export function isAccountSync(v: unknown, strict = false): v is AccountSync {
  return record(v) && known(v, ['enabled', 'running', 'state', 'tier', 'folders_synced', 'folders_total', 'messages', 'initial_progress', 'last_synced_at', 'error_class', 'next_retry_at', 'held', 'held_since', 'paused', 'paused_since'], strict)
    && flag(v.enabled) && flag(v.running) && (strict ? oneOf(syncStates)(v.state) : filled(v.state, 32))
    && optional(v.tier, x => text(x, 32)) && counter(v.folders_synced) && counter(v.folders_total) && counter(v.messages)
    && counter(v.initial_progress) && v.initial_progress <= 100
    && optional(v.last_synced_at, seconds) && optional(v.error_class, x => text(x, 64)) && optional(v.next_retry_at, seconds)
    && optional(v.held, x => x === true) && optional(v.held_since, seconds)
    && optional(v.paused, x => x === true) && optional(v.paused_since, seconds)
    // A hold says since when, and holds a sync that is not enabled.
    && (!strict || ((v.held === true) === (v.held_since !== undefined) && (v.held !== true || v.enabled === false)))
    // A pause says since when, and is never beside a hold.
    && (!strict || ((v.paused === true) === (v.paused_since !== undefined) && !(v.paused === true && v.held === true)))
}

export function isSyncConsent(v: unknown, strict = false): v is SyncConsent {
  return record(v) && known(v, ['consented', 'version', 'consented_at', 'current_version'], strict)
    && flag(v.consented) && optional(v.version, x => text(x, 128)) && optional(v.consented_at, seconds) && filled(v.current_version, 128)
}

/** Actions' and sending's answer: sync's, and when it was withdrawn, never beside a consent. */
export function isActionsConsent(v: unknown, strict = false): v is ActionsConsent {
  if (!record(v)) return false
  const { withdrawn_at: withdrawnAt, ...rest } = v
  return isSyncConsent(rest, strict) && optional(withdrawnAt, seconds)
    && (!strict || withdrawnAt === undefined || (typeof withdrawnAt === 'number' && withdrawnAt > 0 && v.consented === false))
}

export function isServerEvent(v: unknown, strict = false): v is ServerEvent {
  return record(v) && known(v, ['seq', 'type', 'account_id', 'at', 'payload'], strict)
    && counter(v.seq) && v.seq > 0 && (strict ? oneOf(eventTypes)(v.type) : filled(v.type, 64))
    && filled(v.account_id, 64) && seconds(v.at) && record(v.payload)
}

export function isWaitResult(v: unknown, strict = false): v is WaitResult {
  return record(v) && known(v, ['timed_out', 'lagged', 'events', 'next_cursor'], strict)
    && flag(v.timed_out) && flag(v.lagged) && counter(v.next_cursor)
    && Array.isArray(v.events) && v.events.every(item => isServerEvent(item, strict))
}

export function isMessageNew(v: unknown, strict = false): v is MessageNew {
  if (!record(v) || !known(v, ['account_id', 'message_id', 'folder_id', 'folder_role', 'subject', 'from', 'internal_date', 'first_copy', 'first_inbox_copy'], strict)) return false
  const from = v.from
  const sender = from === null || (record(from) && known(from, ['name', 'email'], strict) && optional(from.name, headerText) && headerText(from.email))
  return filled(v.account_id, 64) && counter(v.message_id) && counter(v.folder_id) && text(v.folder_role, 32) && headerText(v.subject)
    && sender && seconds(v.internal_date) && flag(v.first_copy) && flag(v.first_inbox_copy)
}

export function isAccountList(v: unknown): v is Account[] {
  return Array.isArray(v) && v.every(item => isAccount(item))
}

export function isAuthFlow(v: unknown, strict = false): v is AuthFlow {
  return record(v) && known(v, ['flow', 'auth_url', 'state', 'user_code', 'verification_uri', 'expires_at'], strict)
    && oneOf(flowKinds)(v.flow) && optional(v.auth_url, x => filled(x, 8192)) && optional(v.state, x => filled(x, 512))
    && optional(v.user_code, x => filled(x, 64)) && optional(v.verification_uri, x => filled(x, 2048)) && optional(v.expires_at, seconds)
}

export function isAddAccountResult(v: unknown, strict = false): v is AddAccountResult {
  return record(v) && known(v, ['account', 'auth'], strict) && isAccount(v.account, strict) && optional(v.auth, x => isAuthFlow(x, strict))
}

export function isLink(v: unknown, strict = false): v is Link {
  return record(v) && known(v, ['id', 'provider', 'workspace_id', 'state', 'expires_at', 'account_id', 'email', 'reason'], strict)
    && pathID(v.id) && word(linkProviders, strict)(v.provider) && optional(v.workspace_id, pathID)
    && oneOf(linkStates)(v.state) && seconds(v.expires_at) && optional(v.account_id, pathID)
    && optional(v.email, x => filled(x, 320)) && optional(v.reason, x => filled(x, 1024))
    // The mailbox only while connected, and why only while failed: never an address beside a mailbox.
    && (!strict || (v.account_id === undefined || v.state === 'connected'))
    && (!strict || ((v.reason !== undefined) === (v.state === 'failed')))
    && (!strict || v.email === undefined || v.state === 'failed')
}

export function isLinkStarted(v: unknown, strict = false): v is LinkStarted {
  return record(v) && known(v, ['link', 'auth'], strict) && isLink(v.link, strict) && isAuthFlow(v.auth, strict)
    // Started is waiting, and it leaves for the provider through the web flow.
    && (!strict || (v.link.state === 'waiting' && v.auth.flow === 'web'))
}

export function isProvider(v: unknown, strict = false): v is Provider {
  return record(v) && known(v, ['id', 'oauth', 'password', 'flows'], strict)
    && oneOf(providerIDs)(v.id) && flag(v.oauth) && flag(v.password)
    && Array.isArray(v.flows) && v.flows.every(oneOf(flowKinds))
}

export function isProviderList(v: unknown, strict = false): v is Provider[] {
  return Array.isArray(v) && v.every(item => isProvider(item, strict))
}

export function isFolder(v: unknown, strict = false): v is Folder {
  return record(v) && known(v, ['id', 'name', 'display_name', 'role', 'role_source', 'selectable', 'synced', 'messages', 'unseen', 'sync_state'], strict)
    && optional(v.id, rowID) && filled(v.name, 2048) && text(v.display_name, 2048) && optional(v.role, x => text(x, 64)) && optional(v.role_source, x => text(x, 64))
    && flag(v.selectable) && flag(v.synced) && optional(v.messages, counter) && optional(v.unseen, counter)
    && optional(v.sync_state, x => strict ? oneOf(folderSyncStates)(x) : text(x, 32))
}

export function isFolderList(v: unknown): v is Folder[] {
  return Array.isArray(v) && v.every(item => isFolder(item))
}

export function isInvite(v: unknown, strict = false): v is Invite {
  return record(v) && known(v, ['email', 'role', 'url', 'expires_at'], strict)
    && filled(v.email, 320) && oneOf(roles)(v.role) && filled(v.url, 4096) && seconds(v.expires_at)
}

const keyFields = ['prefix', 'name', 'scope', 'workspace_id', 'carried_over', 'origin', 'mailboxes', 'other_workspaces', 'created_by',
  'created_at', 'expires_at', 'last_used_at', 'revoked_at', 'stop_reason', 'live', 'terms_version', 'sends'] as const

/**
 * A key's prefix names it in a path (DELETE …/apikeys/{prefix}), so the
 * running console holds it to a short run without a separator; the contract
 * check, to the hex the daemon issues.
 */
const keyPrefix = (v: unknown, strict: boolean): v is string => filled(v, 64) && (strict ? /^[0-9a-f]+$/.test(v) : /^[^\s./\\?#]+$/.test(v))

export function isKeyMailbox(v: unknown, strict = false): v is KeyMailbox {
  return record(v) && known(v, ['account_id', 'workspace_id', 'read', 'act', 'send', 'granted_by', 'updated_at'], strict)
    && pathID(v.account_id) && pathID(v.workspace_id) && flag(v.read) && flag(v.act) && flag(v.send)
    && optional(v.granted_by, x => filled(x, 128)) && seconds(v.updated_at)
    // Never act without read, and never a hold of nothing: taking the last flag away takes the mailbox out.
    && (!strict || ((!v.act || v.read) && (v.read || v.act || v.send)))
}

function keyListed(v: Fields, strict: boolean): boolean {
  const mailboxes = v.mailboxes
  return keyPrefix(v.prefix, strict) && filled(v.name, 1024) && (strict ? oneOf(keyScopes)(v.scope) : filled(v.scope, 32))
    && optional(v.workspace_id, pathID) && optional(v.carried_over, flag)
    && optional(v.origin, x => strict ? oneOf(keyOrigins)(x) : filled(x, 32))
    && Array.isArray(mailboxes) && mailboxes.every(item => isKeyMailbox(item, strict))
    && optional(v.other_workspaces, counter) && optional(v.created_by, x => filled(x, 128))
    && seconds(v.created_at) && seconds(v.expires_at) && optional(v.last_used_at, seconds) && optional(v.revoked_at, seconds)
    && optional(v.stop_reason, x => strict ? oneOf(keyStopReasons)(x) : filled(x, 64))
    && flag(v.live) && text(v.terms_version, 128) && flag(v.sends)
    // Only a key that stopped says why.
    && (!strict || v.stop_reason === undefined || v.revoked_at !== undefined)
    // A key has its workspace, or was carried over without one; only a carried-over key counts other workspaces.
    && (!strict || ((v.workspace_id === undefined) === (v.carried_over === true) && (v.other_workspaces === undefined || v.carried_over === true)))
    // A key's mailboxes are its workspace's.
    && (!strict || v.workspace_id === undefined || (mailboxes as KeyMailbox[]).every(item => item.workspace_id === v.workspace_id))
}

export function isWorkspaceKey(v: unknown, strict = false): v is WorkspaceKey {
  return record(v) && known(v, keyFields, strict) && keyListed(v, strict)
}

export function isWorkspaceKeyList(v: unknown, strict = false): v is WorkspaceKey[] {
  return Array.isArray(v) && v.every(item => isWorkspaceKey(item, strict))
}

export function isKeySend(v: unknown, strict = false): v is KeySend {
  if (!record(v) || !known(v, ['account_id', 'idempotency_key', 'state', 'message_id', 'reason', 'attempts', 'recipients', 'sent_copy', 'created_at', 'updated_at', 'sent_at'], strict)) return false
  return filled(v.account_id, 64) && filled(v.idempotency_key, 128) && (strict ? oneOf(sendStates)(v.state) : filled(v.state, 32))
    && text(v.message_id, 1024) && optional(v.reason, x => filled(x, 64)) && counter(v.attempts) && counter(v.recipients)
    && (strict ? oneOf(sentCopyStates)(v.sent_copy) : text(v.sent_copy, 32)) && seconds(v.created_at) && seconds(v.updated_at)
    && optional(v.sent_at, seconds)
}

export function isKeySendList(v: unknown, strict = false): v is KeySend[] {
  return Array.isArray(v) && v.every(item => isKeySend(item, strict))
}

/** A field the daemon that writes the fixtures always says, and an older one may leave out: required in strict mode alone. */
const requiredWhenStrict = (v: unknown, check: (v: unknown) => boolean, strict: boolean): boolean => strict ? check(v) : optional(v, check)

export function isMailboxStorage(v: unknown, strict = false): v is MailboxStorage {
  return record(v) && known(v, ['account_id', 'workspace_id', 'email', 'removed', 'messages', 'bytes', 'provider_bytes'], strict)
    && filled(v.account_id, 64) && filled(v.email, 320) && counter(v.messages) && counter(v.bytes)
    && requiredWhenStrict(v.workspace_id, x => filled(x, 64), strict)
    && requiredWhenStrict(v.removed, flag, strict) && requiredWhenStrict(v.provider_bytes, counter, strict)
}

export function isWorkspaceStorage(v: unknown, strict = false): v is WorkspaceStorage {
  return record(v) && known(v, ['workspace_id', 'mailboxes', 'messages', 'bytes', 'provider_bytes'], strict)
    && filled(v.workspace_id, 64) && counter(v.mailboxes) && counter(v.messages) && counter(v.bytes)
    && requiredWhenStrict(v.provider_bytes, counter, strict)
}

export function isStorageTotal(v: unknown, strict = false): v is StorageTotal {
  return record(v) && known(v, ['messages', 'bytes', 'provider_bytes'], strict)
    && counter(v.messages) && counter(v.bytes) && requiredWhenStrict(v.provider_bytes, counter, strict)
}

export function isStorage(v: unknown, strict = false): v is Storage {
  const workspaces = (x: unknown) => Array.isArray(x) && x.every(item => isWorkspaceStorage(item, strict))
  return record(v) && known(v, ['rule_version', 'mailboxes', 'workspaces', 'total', 'database_bytes'], strict)
    && requiredWhenStrict(v.rule_version, rowID, strict)
    && Array.isArray(v.mailboxes) && v.mailboxes.every(item => isMailboxStorage(item, strict))
    && requiredWhenStrict(v.workspaces, workspaces, strict)
    && isStorageTotal(v.total, strict)
    && optional(v.database_bytes, counter)
}

/** The one answer that carries a secret: "<prefix>.<secret>", under the prefix it is listed by. */
export function isCreatedKey(v: unknown, strict = false): v is CreatedKey {
  return record(v) && known(v, [...keyFields, 'key'], strict) && keyListed(v, strict)
    && isToken(v.key) && v.key.length <= 512 && v.key.startsWith(`${v.prefix as string}.`) && v.key.length > (v.prefix as string).length + 1
    && (!strict || /^[0-9a-f]+\.[A-Za-z0-9_-]+$/.test(v.key))
}

/** An identifier the console puts in a path: bounded, and never a separator. */
const pathID = (v: unknown): v is string => filled(v, 64) && !/[\s/\\?#]/.test(v)
/** A closed vocabulary: the contract check holds the daemon to it; the running console reads another word as text. */
const word = <T extends string>(options: readonly T[], strict: boolean) => (v: unknown): boolean => strict ? oneOf(options)(v) : filled(v, 32)

export function isWorkspace(v: unknown, strict = false): v is Workspace {
  return record(v) && known(v, ['id', 'kind', 'source', 'name', 'role', 'status', 'members', 'mailboxes', 'created_at', 'closed_at', 'withheld'], strict)
    && pathID(v.id) && word(workspaceKinds, strict)(v.kind) && word(workspaceSources, strict)(v.source) && text(v.name, 1024)
    && optional(v.role, word(workspaceRoles, strict)) && optional(v.status, word(memberStatuses, strict))
    && optional(v.members, counter) && optional(v.mailboxes, counter) && seconds(v.created_at)
    && optional(v.closed_at, seconds) && optional(v.withheld, x => x === true)
    // A team has a name; the others are named by the console. Only a team closes, or is withheld.
    && (!strict || ((v.kind === 'team') === (v.name !== '')
      && (v.closed_at === undefined || v.kind === 'team') && (v.withheld === undefined || v.kind === 'team')))
}

export function isWorkspaceList(v: unknown, strict = false): v is Workspace[] {
  return Array.isArray(v) && v.every(item => isWorkspace(item, strict))
}

/** Mailbox ids, each one a path may carry. */
const pathIDs = (v: unknown): v is string[] => Array.isArray(v) && v.every(pathID)

export function isMember(v: unknown, strict = false): v is Member {
  return record(v) && known(v, ['user_id', 'email', 'name', 'role', 'status', 'person_disabled', 'person_suspended', 'last_owner', 'last_reader_of', 'seal_id', 'public_key', 'joined_at'], strict)
    && pathID(v.user_id) && filled(v.email, 320) && text(v.name, 1024) && word(workspaceRoles, strict)(v.role)
    && word(memberStatuses, strict)(v.status) && optional(v.person_disabled, flag) && optional(v.person_suspended, flag)
    // A suspended person is switched off on the server.
    && (!strict || v.person_suspended !== true || v.person_disabled === true)
    && flag(v.last_owner)
    // The daemon that writes the fixtures always says, [] for none; an older one may not.
    && (strict ? pathIDs(v.last_reader_of) : optional(v.last_reader_of, pathIDs))
    // Every person has a seal id; an account public key once they enrol.
    && (strict ? isSealIDText(v.seal_id) : optional(v.seal_id, isSealIDText)) && optional(v.public_key, isB64(32))
    && seconds(v.joined_at)
}

export function isMemberList(v: unknown, strict = false): v is Member[] {
  return Array.isArray(v) && v.every(item => isMember(item, strict))
}

export function isGrant(v: unknown, strict = false): v is Grant {
  return record(v) && known(v, ['account_id', 'user_id', 'read', 'act', 'send', 'manage', 'granted_by', 'updated_at', 'sealed'], strict)
    && pathID(v.account_id) && pathID(v.user_id) && flag(v.read) && flag(v.act) && flag(v.send) && flag(v.manage)
    && optional(v.granted_by, x => filled(x, 128)) && seconds(v.updated_at)
    // The daemon that writes the fixtures always says; an older one may not.
    && (strict ? flag(v.sealed) : optional(v.sealed, flag))
    // Never act without read, and never a grant of nothing: the server deletes those. Taking read takes the key.
    && (!strict || ((!v.act || v.read) && (v.read || v.act || v.send || v.manage) && (!v.sealed || v.read)))
}

/**
 * Whether a person reads a mailbox now, as the directory lists them: read,
 * and on a mailbox that has a key (an epoch) its key at the current epoch
 * (docs/key-scheme.md section 12.13). A member who holds read without the key
 * waits for it, and is no reader.
 */
export function readsNow(entry: Pick<MailboxAccess, 'epoch'>, grant: Grant): boolean {
  return grant.read && (!entry.epoch || grant.sealed === true)
}

/** Who did something, as the server records it: a person's id, a key's ("key:<prefix>"), or "cli". */
const actor = (v: unknown): v is string => filled(v, 128) && !/\s/.test(v)

export function isMailboxConsent(v: unknown, strict = false): v is MailboxConsent {
  return record(v) && known(v, ['enabled', 'enabled_at', 'enabled_by', 'version', 'migrated', 'current'], strict)
    && flag(v.enabled) && optional(v.enabled_at, seconds) && optional(v.enabled_by, actor) && optional(v.version, x => filled(x, 128))
    && optional(v.migrated, flag) && flag(v.current)
    // Current names a revision; an agreement that stands says when it was given.
    && (!strict || ((!v.current || v.version !== undefined) && (!v.enabled || v.enabled_at !== undefined)))
}

export function isMailboxKey(v: unknown, strict = false): v is MailboxKey {
  return record(v) && known(v, ['prefix', 'name', 'scope', 'read', 'act', 'send', 'created_by', 'granted_by', 'updated_at', 'carried_over'], strict)
    && keyPrefix(v.prefix, strict) && filled(v.name, 1024) && (strict ? oneOf(keyScopes)(v.scope) : filled(v.scope, 32))
    && flag(v.read) && flag(v.act) && flag(v.send) && optional(v.created_by, x => filled(x, 128)) && optional(v.granted_by, x => filled(x, 128))
    && seconds(v.updated_at) && optional(v.carried_over, flag)
    && (!strict || ((!v.act || v.read) && (v.read || v.act || v.send)))
}

export function isMailboxAccess(v: unknown, strict = false): v is MailboxAccess {
  return record(v) && known(v, ['account_id', 'email', 'provider', 'state', 'linked_by', 'sync', 'paused_at', 'paused_by', 'readers', 'no_reader', 'epoch', 'grants', 'keys'], strict)
    && pathID(v.account_id) && filled(v.email, 320) && word(providerIDs, strict)(v.provider) && word(accountStates, strict)(v.state)
    && optional(v.linked_by, actor) && optional(v.sync, x => isMailboxConsent(x, strict)) && optional(v.epoch, epochOf)
    && optional(v.paused_at, seconds) && optional(v.paused_by, actor)
    // Who paused it is said only of a mailbox that is paused.
    && (!strict || v.paused_by === undefined || v.paused_at !== undefined)
    // Nobody holds the key of a mailbox that has none.
    && (!strict || v.epoch !== undefined || (Array.isArray(v.grants) && v.grants.every(grant => !(grant as Grant).sealed)))
    // The daemon that writes the fixtures always says; an older one may not.
    && (strict ? counter(v.readers) && flag(v.no_reader) : optional(v.readers, counter) && optional(v.no_reader, flag))
    // Nobody can read a mailbox only when it has no reader.
    && (!strict || !v.no_reader || v.readers === 0)
    && Array.isArray(v.grants) && v.grants.every(grant => isGrant(grant, strict) && grant.account_id === v.account_id)
    // The daemon that writes the fixtures always lists them, [] for none; an older one may not.
    && (strict ? mailboxKeys(v.keys, strict) : optional(v.keys, x => mailboxKeys(x, false)))
}

const mailboxKeys = (v: unknown, strict: boolean): boolean => Array.isArray(v) && v.every(item => isMailboxKey(item, strict))

export function isMailboxAccessList(v: unknown, strict = false): v is MailboxAccess[] {
  return Array.isArray(v) && v.every(item => isMailboxAccess(item, strict))
}

export function isTeamInvite(v: unknown, strict = false): v is TeamInvite {
  return record(v) && known(v, ['id', 'email', 'workspace_id', 'role', 'url', 'created_by', 'created_at', 'expires_at'], strict)
    && pathID(v.id) && filled(v.email, 320) && pathID(v.workspace_id) && word(workspaceRoles, strict)(v.role)
    && optional(v.url, x => filled(x, 4096)) && optional(v.created_by, x => filled(x, 128))
    && seconds(v.created_at) && seconds(v.expires_at)
}

export function isTeamInviteList(v: unknown, strict = false): v is TeamInvite[] {
  return Array.isArray(v) && v.every(item => isTeamInvite(item, strict))
}

export function isRemoval(v: unknown, strict = false): v is Removal {
  return record(v) && known(v, ['account_id', 'purged', 'purge_after'], strict)
    && pathID(v.account_id) && flag(v.purged) && optional(v.purge_after, seconds)
    // Kept says until when; deleted at once keeps nothing.
    && (!strict || (v.purged === (v.purge_after === undefined)))
}

export function isRemovedMailbox(v: unknown, strict = false): v is RemovedMailbox {
  return record(v) && known(v, ['id', 'workspace_id', 'email', 'display_name', 'provider', 'removed_at', 'removed_by', 'purge_after', 'index_kept', 'readers', 'no_reader'], strict)
    && pathID(v.id) && pathID(v.workspace_id) && filled(v.email, 320) && optional(v.display_name, x => text(x, 1024))
    && word(providerIDs, strict)(v.provider) && seconds(v.removed_at) && optional(v.removed_by, actor)
    && seconds(v.purge_after) && flag(v.index_kept) && counter(v.readers)
    && (strict ? flag(v.no_reader) : optional(v.no_reader, flag))
    // Nobody would read it: nobody is counted as reading it again.
    && (!strict || !v.no_reader || v.readers === 0)
    // Kept 30 days at least, from its removal.
    && (!strict || (v.purge_after as number) - (v.removed_at as number) >= 30 * 86_400)
}

export function isRemovedMailboxList(v: unknown, strict = false): v is RemovedMailbox[] {
  return Array.isArray(v) && v.every(item => isRemovedMailbox(item, strict))
}

export function isPersonNotice(v: unknown, strict = false): v is PersonNotice {
  return record(v) && known(v, ['id', 'kind', 'workspace_id', 'workspace_name', 'account_id', 'mailbox', 'at', 'state', 'recoverable_until'], strict)
    && pathID(v.id) && word(noticeKinds, strict)(v.kind) && pathID(v.workspace_id) && optional(v.workspace_name, x => filled(x, 1024))
    && pathID(v.account_id) && filled(v.mailbox, 1024) && seconds(v.at) && word(noticeStandings, strict)(v.state)
    && optional(v.recoverable_until, seconds)
    // Only a mailbox removed and kept says until when it is recovered, and it always does.
    && (!strict || ((v.state === 'removed') === (v.recoverable_until !== undefined)))
    // A removal and a deletion withdraw a pause's notices: one is always about a live mailbox.
    && (!strict || v.kind !== 'paused' || v.state === 'live')
}

export function isPersonNoticeList(v: unknown, strict = false): v is PersonNotice[] {
  return Array.isArray(v) && v.every(item => isPersonNotice(item, strict))
}

export function isErrorBody(v: unknown, strict = false): v is ErrorBody {
  return record(v) && known(v, ['code', 'message'], strict) && oneOf(serverCodes)(v.code) && text(v.message)
}
