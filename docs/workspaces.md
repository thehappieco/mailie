# Workspaces

**Status:** phase 2 (approved by the owner on 2026-10-05) is implemented on the server and in the
console: migrations 0008 and 0009 and the runner's rebuild procedure, `internal/workspace`, the
service's authorization on workspaces and grants for every path (REST, MCP, the event stream and
the long poll), the routes, the command line and the contract fixtures. **The workspace model of
2026-10-06** — Mailie follows Wappie's: a team's mailbox belongs to the team, its owners and admins
manage it by their role, the last reader is protected, and every API key belongs to a workspace —
was approved by the owner on 2026-10-06. Its first step (migration 0011, team mailboxes) and its
third (**migration 0012, the workspace's API keys**: `key_access`, the routes, sending by key, the
command line, the contract fixtures and the open key terms' revision) are implemented on the
server; the console follows them. Phase 3 of the key scheme adds **mailbox keys and sealed
grants** (step 4, migration 0014, [`key-scheme.md`](key-scheme.md) sections 8, 9 and 12.11 to
12.15): on a mailbox that has a key, reading takes the flag and the person's grant at its current
epoch ([Mailbox keys and sealed grants](#mailbox-keys-and-sealed-grants)); the server's half is
implemented, the console's sealing follows. Not yet: the platform's workspace source, of which only
the stub is here. [`console.md`](console.md) describes the routes as the console reads them, and its
screens. Where this document had to choose between readings of the plan, or found a rule that
conflicts with the code or with another rule, it says so in
[Conflicts and resolutions](#conflicts-and-resolutions).

**On a self-hosted server** (platform decision 0065) there are no people: its operator acts with
instance keys on the operator workspace's mailboxes, nobody signs in (`MAIL_PASSWORD_SIGN_IN` off,
the default: the password and invitation routes are `not_authorized` and every session
`unauthorized`), and the command line creates and widens nothing of people and teams
([Command line](#command-line)). Personal and team workspaces, their members, grants and keys are
the core's all the same: the hosted service, built on it, signs its people in through an extension,
and a database the open console of earlier releases made still holds them, which the README's
"Moving from the open console" empties. Where this document says MCP, it means `internal/mcp`, the
tools kept as a library that nothing in this repository mounts ([`mcp.md`](mcp.md)): the rules
they follow are the service's, as REST's are.

## In short

- Every mailbox belongs to a **workspace**: a person's **personal** workspace, a **team**
  workspace, or the one **operator** workspace, which has no members and is what instance keys and
  the command line act on. A personal mailbox is its person's; a team's mailbox is the **team's**,
  whoever linked it; who linked it is attribution only.
- Using a mailbox takes **active membership** in its workspace and a **grant** on it: `read`,
  `act` and `send` each open one use. On a mailbox that has a **key**, `read` also takes the
  person's **sealed grant** at its current epoch, the mailbox's private key sealed to them by the
  browser of someone who reads it; a member who holds the flag without one **waits for the key**,
  sees the card and reads nothing ([Mailbox keys](#mailbox-keys-and-sealed-grants)). **Owners and admins manage every mailbox of their workspace
  by their role** — its card, re-authorizing it, who holds what; only owners remove one — and
  **read none of them by being one**. `read` passes only from an owner or an admin who reads the mailbox now;
  `act` (to someone who reads) and `send` from any owner or admin. `manage` is stored only for
  members, where it means the card and re-authorizing.
- **Consents.** A personal mailbox syncs under its person's consent; a team mailbox under its
  **workspace's**, which an owner or an admin gives on the team's behalf, to the current sync text,
  and any of them withdraws, deleting its index for everyone. A team mailbox also syncs only while
  someone can read it. An action needs the actor's own consent and the `act` flag; a send the
  sender's consent and the `send` flag, and goes out under the sender's name.
- **Protections:** a team keeps an active owner, and a team mailbox someone reads keeps a
  **reader**. Nobody is protected for having linked a mailbox; there is no taking a link over.
- Members see only the mailboxes they hold a grant on; only owners and admins (and the operator)
  see the team's members and who holds what, invite, and remove; a member or an admin does not
  leave by themselves; an owner leaves while another owner remains.
- **API keys belong to their workspace**, as Wappie's: only its owners and admins, signed in,
  create, list and revoke them (in a personal workspace, its person). A key acts as nobody and
  reaches exactly the mailboxes it holds `read`, `act` or `send` on (`key_access`): `read` only from
  an owner or an admin who reads the mailbox then, `act` and `send` from any of them. What a key
  holds stands on its own, whoever gave it; keys never count as readers and never pass `read`. A key
  may send, with the `send` scope and flag and `confirm: true`, unless the server says keys may not
  (`MAIL_KEYS_MAY_SEND=false`). It stops when its creator leaves the workspace, is disabled,
  suspended or deleted on the instance, or recovers their account (with their recovery code or a
  reset invitation). See [API keys](#api-keys).
- **Removing a mailbox keeps it 30 days**, used by nothing and found by nobody, recoverable by its
  workspace's owners, and then deletes it for good; everyone who read it, but whoever removed it,
  is told with a notice. A link that never connected is deleted at once. See
  [Removed mailboxes](#removed-mailboxes).
- A **closed team** is used by nobody until it reopens: its mailboxes reach nobody, its keys
  included, and sync nothing, keeping their index, consent and grants, and nothing in it changes.
  The operator closes a local team; a team from another source closes where it is managed. See
  [Closed teams](#closed-teams).
- The same address may be linked in several workspaces; each link is an independent mailbox with
  its own credentials, worker and index. Within one workspace an address is linked at most once,
  and a Gmail account once under every spelling of its address.
- `users.role` (`owner`, `member`) is purely the **instance role** of a server whose people sign
  in with a password here. It gives no mailbox visibility. The first owner comes only from an
  owner's invitation (`POST /v1/users/invites` with `role: owner`).
- Migration 0008 created the workspaces and rebuilt `accounts`; 0009 set right what 0008 could not
  change; **0011** makes team mailboxes their team's (see [Migration 0011](#migration-0011));
  **0012** moves every key into its workspace (see [Migration 0012](#migration-0012)).

## The model

### Workspaces

| Kind | How many | Members | Created by |
|---|---|---|---|
| `personal` | one per person | exactly that person, as `owner`; nobody else, ever | the person's creation, in the same transaction |
| `team` | any number | people with role `owner`, `admin` or `member`; always at least one active `owner` | a person in the console (who becomes its owner), or the operator for a named owner |
| `operator` | exactly one | none | migration 0008 |

```sql
workspaces(id, kind, source, name, person_id, created_at, updated_at, closed_at)
```

- `id` is `wsp_` and 16 hex characters for a workspace created here, the platform's own id for
  one the platform source sends, and the fixed `wsp_operator` for the operator's. Ids are never
  reused.
- `source` is `local` (created and changed from the console and the command line) or `platform`
  (mirrored from the platform; see [The workspace source](#the-workspace-source)). The operator
  workspace is always `local`.
- `name` is 1–80 characters for a team; empty for the personal and operator workspaces, which a
  client names itself ("Personal", "Operator").
- `person_id` names the person of a personal workspace and is `NULL` otherwise (`UNIQUE`, and a
  `CHECK` ties it to the kind). It has no `ON DELETE` action: deleting a person deletes their
  personal workspace explicitly, in the deletion's transaction, as their mailboxes are today.
- A unique partial index on `kind` where `kind = 'operator'` keeps the operator workspace single.
- `kind`, `source` and `person_id` never change once the row is written: a trigger refuses any
  update that changes one of them (`workspaces_fixed`, migration 0016). Only a team's `name`, its
  `closed_at` and `updated_at` ever change.
- `closed_at` is when a team closed, 0 while it is open (migration 0019); only a team closes (a
  CHECK). See [Closed teams](#closed-teams).

A local team is deleted only with its last member (`user delete`), with its mailboxes; a team whose
source is not local outlives every person here, its last one included (see
[The workspace source](#the-workspace-source)). Moving a mailbox from one workspace to another is
not part of this phase.

### Members

```sql
workspace_members(workspace_id, user_id, role, status, created_at, updated_at)  -- PK (workspace_id, user_id)
```

- `role` is `owner`, `admin` or `member`; `status` is `active` or `disabled`.
- An **active member** is a membership with `status = 'active'` whose person is active on the
  instance (`users.status = 'active'`: neither disabled here nor suspended, see
  [People on the instance](#people-on-the-instance)). Every rule below that says "member" means an
  active one.
- A disabled membership stays listed but carries no access: disabling deletes the person's grants
  in that workspace in the same transaction, and enabling again restores the membership only, never
  the grants (as Wappie does).
- Any real change of a member's role or status **expires the invites they created** in that team
  that are still waiting: each was made under a standing they may no longer have. Being made an
  owner or an admin takes a stored `manage` away (the role gives it; a schema trigger does it, and
  a grant that held nothing else goes); losing that role ends the consent attempts they started on
  the team's mailboxes, and a mailbox that waited for one says so
  ([Who may change a grant](#who-may-change-a-grant)).
- A personal workspace's single membership never changes; the operator workspace has none. A
  trigger refuses a membership in the operator workspace, and one in a personal workspace for
  anyone but its person, beside the repository's own check.
- Memberships cascade on the person (`ON DELETE CASCADE`), after the deletion has checked the
  protections below.

### Mailboxes

- `accounts.workspace_id` is required and never changes (a trigger refuses an update).
- `accounts.owner_user_id` means what its name says: **the person whose mailbox it is**. It is set
  exactly for a mailbox of a personal workspace, to that workspace's person, and `NULL` for a team's
  and for the operator's; a trigger refuses any other combination (0011 replaced 0008's "linker"
  triggers). A team's mailbox belongs to the team.
- `accounts.linked_by` is **attribution only**: who linked the mailbox (`usr_…`, `key:<prefix>` or
  `cli`). It decides nothing, is shown only in the access directory, and is blanked when that
  person is deleted.
- Addresses are unique per workspace, `UNIQUE (workspace_id, email)` with `email COLLATE NOCASE`,
  instead of across the daemon. A second link of an address already linked in the same workspace is
  `409` with the generic "that address is already connected".
- **One Gmail account, one mailbox.** Gmail delivers every spelling of a consumer address to one
  account — any case, dots anywhere in the local part, a `+tag` after it, `googlemail.com` for
  `gmail.com` — and Google keeps one grant per account and Cloud project. So a Gmail mailbox is
  refused (`409`, as above) where its workspace holds a Gmail mailbox, live or removed and kept,
  under another spelling of the same account (`account.canonicalAddress`): asked before anything is
  dialled, and again in the transaction that would insert it, which the database's one writer
  orders against every other. Mailboxes linked before the rule are left as they are. A Google
  Workspace domain's addresses are compared without regard to case only, as its dots count. The
  same rule says which mailboxes hold one Google grant when one is deleted for good
  ([Removed mailboxes](#removed-mailboxes)).
- Each link is a mailbox of its own: its own id, credentials and OAuth grant, sync worker with its
  three connections, index, events and send records. Nothing is shared between two links of one
  address, and nothing says to anyone that an address is linked in another workspace.
- Linking the same address in several workspaces multiplies the connections against the provider's
  per-user limit (three per link; Gmail allows 15 for all of a user's apps). The engine already
  backs off on `too many connections`; there is no cap, because refusing a link "because the address
  is linked elsewhere" would tell a stranger where an address is linked.

Who may link a mailbox:

| Into | Who | With |
|---|---|---|
| a personal workspace | its person | a session |
| a team workspace | an `owner` or `admin` of it | a session |
| the operator workspace | the operator | an unrestricted instance admin key |

An extension of the daemon may also add a password mailbox for a person it proved signed in
elsewhere, into the workspaces that person may link into, with that proof in place of the session
and with no key ([A person an extension proved signed in
elsewhere](#a-person-an-extension-proved-signed-in-elsewhere)).

The person who links a mailbox gets `read`, `act` and `send` on it in the transaction that creates
it, which re-checks their membership and role there (like `CheckOwnersWith`); they manage it by
their role. They also start, and own, its OAuth consent flow: only they finish it, whoever else
manages the mailbox. `POST /v1/accounts` takes an optional `workspace_id`; without it a person links
into their personal workspace and an instance key into the operator workspace. Into a team it also
takes `sync_consent_version`: naming the current revision of the sync text gives the team's consent
to sync it, on the team's behalf, in the same transaction; left out, the mailbox is linked with sync
off, until an owner or an admin turns it on, which is how the console gives it now, once the
mailbox is connected. A personal or operator link refuses it. The console always names the
workspace shown, the person's personal one included, which lands there as one that names none.

**A link at the provider** (`POST /v1/accounts/oauth/links`, a person signed in, Gmail and Microsoft
through the web flow; [`console.md`](console.md#linking-at-the-provider)) follows the same rules
with no address typed: the person chooses the account on the provider's page, and the provider's
answer names the address. Nothing of the mailbox exists until that answer comes back: the link
keeps where it goes (a team's id, or none for the starter's personal workspace, which is the one
they have at the return), and a name and, into a team, a sync text when the request carried them:
the console sends neither, and asks for both once the mailbox is connected (a rename, and the
team's turn-on).
Who may link there is asked at its start, again at its return before the code is taken, and in the
transaction that creates the mailbox, which is the answer that counts; the team's agreement is
recorded then, by whoever finishes the link, to the text that is current then, and a text that
changed meanwhile is refused. A mailbox the workspace holds under the address, live or removed and
kept, under any spelling of one Gmail account, is one `409` whatever it is, so an admin who is not
an owner learns nothing of a removed one. A link ends, in the same transaction, wherever its
starter's consent attempts end, and with a reset, a recovery and a sign-out everywhere.

**Naming a mailbox.** A mailbox's name (`display_name`, shown in place of its address wherever it is
listed) is whoever manages it's to change (`PATCH /v1/accounts/{id}` `{"display_name": "…"}`,
`RenameAccount`): a personal mailbox's person, a team's active owners and admins by their role and
its members holding a stored `manage`, the operator for an operator mailbox; never a key, never a
removed mailbox (`404`), nothing in a closed (`404`, or `409` when it closed meanwhile) or withheld
team (`403`). One name rule for a rename, an add and a link (`checkMailboxName`): trimmed of the
white space around it, at most 200 characters, valid UTF-8 with no control character; `""` clears
it; anything else is `400` and nothing changes. The answer is the mailbox as `GET
/v1/accounts/{id}` shows it. A name widens nobody's access: the freshness hook is never asked, and
nothing is journaled; a followed workspace's change mark rises in the rename's transaction
(migration 0025's trigger), so an extension reports the new label in the next snapshot. A
person's rename an extension carries runs the same act
([`PersonActs.Rename`](#acts-an-extension-runs-for-a-person)), recorded once in its write, a name
the mailbox holds already as a no-op that writes nothing else. The console
links a mailbox with no name and asks for one once it is connected; `display_name` on `POST
/v1/accounts` and on a link is still taken, for a console of the release before and for API callers.

**A new password.** A mailbox that signs in with a password takes its new one from whoever may
authorize a provider's mailbox again, under the same rule (`PUT /v1/accounts/{id}/password`,
`ReplacePassword`): whoever manages it, with no step-up, no key and no link gate; never a workspace
key; a removed mailbox and one of a closed team are `404`. The freshness hook is asked about a
team's (`reauthorize`), outside every write, and who may is asked again after it, before anything is
dialled, and once more in the write. One IMAP login proves the password before it replaces the old
one, in the mailbox's interactive slot, so three connections stay the most it holds; a refused one,
one the server answers by saying that IMAP is turned off for the mailbox (`account.ErrIMAPOff`) and
one that could not be checked are answered apart, and none changes anything. The write that
stores it also ends what the old password's refusals left, and touches nothing of the mailbox's
consent, pause, hold, index, key or grants; nobody is told and nothing is journaled, as for a new
grant. Past a few refused ones none is taken for a while, and the mail server is asked nothing
([`console.md`](console.md#a-new-password)).

**Tries at a mail server's logins.** An add with a password and a new password each log in once with
what somebody typed, so each is a guess at a mailbox's password, made from this server's address,
which the mail server counts against it too. Three budgets bound what mail servers refuse
(`internal/service/logintries.go`), in memory, one set for the whole server whether the person is
signed in here or an extension proved them:

| Budget | At once, then a minute | Spent by |
|---|---|---|
| a mailbox's | 5, then 5 | its new passwords, whoever gives them |
| a person's | 10, then 10 | every add and every new password of theirs, whichever servers and mailboxes they try |
| a login's | 5, then 5 | adds by a person, by the server and the name they log in with, whoever adds |

The operator is no person: an instance key's add spends none, and its new password the mailbox's
alone. A login is the IMAP server and the login name (the address where no name was given), kept as
a hash: neither the case of the two nor a trailing dot of the server's name makes another, and at
Apple's server, however it was named, a login name is one with any of iCloud's domains
(`icloud.com`, `me.com`, `mac.com`) or with none. A new password does not spend a login's, so that
somebody guessing at an address through adds never keeps its owner from giving their mailbox a new
password.

An act takes one try from every budget it names, or from none, right before its login; where one is
empty it is `rate_limited`, with how long to wait, and the mail server is asked nothing. The try
comes back unless the server refused the login (`account.ErrLoginRefused`) or was sent it and never
answered (`provider.ErrLoginUnanswered`): a caller who left before the answer would otherwise guess
for free. A server's `NO` to a login refuses it whatever its words, "try again" beside a wrong
password included, unless they say something else is wrong: IMAP turned off for the mailbox, too
many connections, too many requests, or a failure that will pass. Those, a login that worked and an
address the workspace holds already say nothing of a password, and never count.

Nor does a login that was never sent. The password goes only to a server that greeted as an IMAP
server does: one that never opens the connection, never greets, says goodbye there or speaks
something else, as a POP3 or SMTP port does, was sent nothing and could not be reached. And no login
is begun with too little of the request's time left for it, 3 seconds, beside the 10 that storing
what it proved may take (`account.TimeToProve`): that is `account.ErrNoTime`, `500` with
`Retry-After: 5`, which says nothing of the mail server.

Removing a mailbox repeats its id (`DELETE /v1/accounts/{id}?confirm=<id>`), or nothing is removed
(`400`). A team's mailbox is its owners' to remove, a personal one its person's, an operator one the
operator's; an admin abandons only their own link that never connected. A removed mailbox is kept 30
days, recoverable, and then deleted for good ([Removed mailboxes](#removed-mailboxes)).

### Grants

```sql
mailbox_access(account_id, workspace_id, user_id, read, act, send, manage, granted_by, created_at, updated_at)
  PRIMARY KEY (account_id, user_id)
  FOREIGN KEY (account_id, workspace_id) REFERENCES accounts(id, workspace_id) ON DELETE CASCADE
  FOREIGN KEY (workspace_id, user_id) REFERENCES workspace_members(workspace_id, user_id) ON DELETE CASCADE
  CHECK (act = 0 OR read = 1)
  CHECK (read + act + send + manage > 0)
```

`workspace_id` is carried on the grant so that the two composite foreign keys make "a grant only
for a member of the mailbox's own workspace" a property of the schema, and make removing a member
or a mailbox take the grants with it. A row with no flag left is deleted, never stored. Since 0011
a trigger refuses a stored `manage` for an owner or an admin of the grant's workspace.

| Flag | Lets the holder | Requires |
|---|---|---|
| `read` | search and read messages, fetch originals and attachments, list folders, receive the mailbox's events, see its storage, ask for a sync pass (with the `write` scope) | |
| `act` | mark read or unread, star, archive, move, trash, undo a move | `read` (an action names messages the caller can read), and the actor's actions consent |
| `send` | send from the mailbox, read the records of their own sends | the sender's send consent; a reply or forward also needs `read` on the original |
| `manage` | see the mailbox's card and re-authorize it | held by owners and admins through their role, on every mailbox of their workspace, who also change who holds what on it (owners also remove it); stored only for members |

**Effective manage** is one SQL expression, as Wappie's `role IN ('owner','admin') OR can_manage`:
the role, or a stored `manage` of a member. It never opens the index.

Two levels of seeing follow from this:

- **Any grant, or managing it by the role**, shows the mailbox in `GET /v1/accounts`,
  `GET /v1/accounts/{id}` and `GET /v1/accounts/{id}/sync`: its card — address, provider, state,
  sync counters, `access` — and nothing it holds: no subject, no correspondent, no folder name.
- **`read`** opens its index: folders, messages, events, storage. On a mailbox that has a key, the
  flag opens it only beside the person's grant at its current epoch (the one rule below).

Without any grant or role the mailbox does not exist for the caller (`404`). With the card but
without the flag an operation needs, it is `403 not_authorized`.

### Mailbox keys and sealed grants

Phase 3 of the key scheme, step 4 ([`key-scheme.md`](key-scheme.md) sections 8, 9 and 12.11 to
12.15; migration 0014). A mailbox's **key pair** is made by a browser, never by the server: an
X25519 key pair, a **namespace** (a lowercase UUIDv4, the same at every epoch and used by no other
mailbox) and an **epoch** (1 first, each new key the one after). The server stores the public half
and the namespace, and **grants**: the private key sealed to one person's account public key, 88
bytes it checks only for their shape and cannot open. The private key never reaches it.

```sql
mailbox_keys(account_id, epoch, public_key, namespace, created_by, created_at)
  PRIMARY KEY (account_id, epoch)                      -- written once; epoch 1, then max + 1
  FOREIGN KEY (account_id) REFERENCES accounts(id) ON DELETE CASCADE
mailbox_grants(account_id, workspace_id, user_id, epoch, grant, granted_by, created_at)
  PRIMARY KEY (account_id, user_id, epoch)             -- written once
  FOREIGN KEY (account_id, epoch) REFERENCES mailbox_keys(account_id, epoch) ON DELETE CASCADE
  FOREIGN KEY (workspace_id, user_id) REFERENCES workspace_members(workspace_id, user_id) ON DELETE CASCADE
  FOREIGN KEY (account_id, workspace_id) REFERENCES accounts(id, workspace_id) ON DELETE CASCADE
```

The current epoch is the highest row of `mailbox_keys`; older rows stay, and only their grants go.
Triggers refuse every update but the blanking of `created_by` and `granted_by` when that person is
deleted, an epoch skipped or written twice, a second namespace for a mailbox or one another uses,
and a key for an operator mailbox, which has none in phase 3 (nobody holds it). A grant is 88 bytes
starting with `ML`, for a member of the mailbox's own workspace only.

**Who reads** (section 12.13), one rule in one place (`store.ReaderSQL`, SQL fragments every
reader of access builds on: `account.Visibility`, `workspace.Access`, the last reader, the
directory's `readers`, sync eligibility and the team's consent): the `read` flag, as an active
member active on the instance, and, **on a mailbox that has a key, a grant at its current epoch**.
On a mailbox without one, the flag alone, as before. `act` counts only where its holder reads. A
member who holds the flag without the grant **waits for the key**: their card stays, `access.read`
is false and `access.waiting_key` true. Keys never count, and roles never read.

**Writing keys and grants**, each by a person signed in, with a **fresh step-up** (a sign-in or a
step-up within ten minutes, section 11), checked before anything slow and again in the transaction
that writes:

| What | Who | Route |
|---|---|---|
| a mailbox's first key, with the linker's grant (section 12.11) | the person who links it; an instance key's link carries none, nor does one an extension makes for a person it proved | `POST /v1/accounts` with `{public_key, namespace, grant}`; for a link at the provider, its return, `POST /v1/accounts/oauth/callback`, which creates the mailbox |
| `read` with the recipient's grant (section 12.13) | an owner or an admin who reads the mailbox now; the step-up when the recipient is someone else | `PUT /v1/accounts/{id}/access/{user}` with `grant` |
| the key, to a member who holds the flag and has no grant at the current epoch (section 12.13) | **anyone who reads the mailbox now**: it gives nobody `read` who was not given it | `PUT /v1/accounts/{id}/grants/{user}` |
| the first key of a mailbox without one, with a grant for everyone who holds `read` and has an account key, exactly (section 12.14) | a person who reads it now, by the flag, and has an account key | `POST /v1/accounts/{id}/mailbox-key` |
| a personal mailbox's next key, deleting every grant of an older epoch (section 12.12) | its person only; a team mailbox never gets one | `PUT /v1/accounts/{id}/mailbox-key` |

To a member without an account key (a person who signs in elsewhere and has none yet), and on a
mailbox without a key, `read` is the flag alone, with no step-up and no grant, as before; on a
keyed mailbox they wait for the key, which a reader supplies once they enrol. A grant is refused
with anything but the `read` it gives.

**Taking `read` takes the grants** (section 12.13), every epoch's, in the transaction that takes
the flag: a revoke, a `PUT` without `read`, a membership disabled or removed, the person disabled
on the instance (their flags stay, and count for nothing while they are off), their deletion, and
the **reset** of their account key, which keeps their flags: on every mailbox that has a key they
then wait for it, from a reader for a team's, by a new key of their own for a personal one, which
keeps syncing meanwhile under their consent.

### People on the instance

`users.role` stays `owner` or `member`, as the **instance role** of a self-hosted server:

- An instance `owner` may invite people to the server, disable and delete people, and is the only
  role that may change the server's instance-level settings (none is changed over the API yet).
- It gives **no mailbox visibility**. Mailboxes nobody's are the operator workspace's, reached only
  by instance keys and the command line. No person ever gets operator powers through the operator
  workspace.
- The first owner comes only from an owner's invitation: `POST /v1/users/invites` with
  `role: owner`, by an unrestricted instance admin key, where people sign in with a password here
  (`MAIL_PASSWORD_SIGN_IN`). The command line's `user invite --bootstrap --role owner`, which made
  it until the self-hosted server lost its people, is gone. The rule "whoever signs up first becomes
  an owner, whatever the invite says" (`auth.SignUp`) is gone too (see
  [conflict 6](#conflicts-and-resolutions) for the bootstrap default it had).

A person who is not active is either **disabled here** or **suspended** (migration 0018).
`users.status` is `active` or `disabled`, and a disabled person whose `users.suspended_at` is set
is suspended: by an extension of the daemon, following a decision taken elsewhere
(`Service.SuspendPerson`; no route or command of the core suspends anyone). The schema holds a
suspended person disabled (a CHECK), so every rule that asks whether a person is active refuses
both alike: neither signs in, holds a session or a key, counts as a member, reads, waits for a key,
gives a consent or counts in a protection. What tells them apart is what they keep:

- **Disabled here** (`mailserver user disable`, or an owner of the instance signed in): every
  session ends, every key they created stops (`creator_disabled`), the invites they made that are
  still waiting expire, and every grant sealed to them goes (`docs/key-scheme.md` section 12.13);
  a migrated team consent still bound to them stops, with its index deleted. Their flags stay:
  switched back on, they wait for the key on every mailbox that has one.
- **Suspended:** the same ends — sessions, the tickets of their ceremonies, their reset invitations,
  their waiting invites, the consent attempts they started, and their keys, which say
  `creator_suspended` — and nothing they hold goes: memberships, flags and sealed grants stay,
  unusable while they are suspended. They read nothing and wait for nothing; nobody supplies them
  the key, gives them `read` with a grant or seals a first key to them; and they hold up no
  protection, nor does any protection hold up their suspension: no last owner, last reader or
  bound consent refuses it, and while they are suspended they are nobody's other owner or other
  reader. Their personal mailboxes, and a migrated team consent still bound to them, sync nothing
  meanwhile and keep their index; a team mailbox only they would read syncs nothing, and is not
  marked `no_reader`: it waits for them. **Resuming** them (`Service.ResumePerson`) makes them
  active again: they read every mailbox they hold `read` on and, on one that has a key, a grant at
  its current epoch (a first key written meanwhile sealed nothing to them, so they wait for it), and
  their mailboxes catch up. No session and no key comes back.
- **A disable here stands over a suspension.** Disabling a suspended person here runs the whole
  disable (their grants go, a bound consent stops, and the protections are asked again, but for the
  instance's last owner, which they no longer are, with the team mailboxes they would be the only
  reader of once resumed counted as theirs) and clears `suspended_at`, so a resume lifts nothing;
  suspending someone disabled here marks nothing; and switching a suspended person back on here is
  refused (`auth.ErrUserSuspended`): only a resume lifts a suspension. Once disabled here, the
  suspension is no longer recorded: switching the person back on here (`auth.Users.SetDisabled`,
  which no route or command calls) makes them active, and an extension that still holds them
  suspended suspends them again.

### Closed teams

A team may be **closed** (migration 0019, `workspaces.closed_at`): nothing in it is used until it
reopens, and nothing it holds is lost meanwhile.

- **Its mailboxes reach nobody**, its owners, its admins and its keys included: they are not
  listed, and every route about one answers `404`, as for a mailbox the caller holds nothing on.
  They **sync nothing** — the engine is told at once, and the eligibility rule refuses any batch
  still on its way — and **keep** their index, their consent to sync, every grant and sealed grant,
  and what the team's keys hold on them. Closing is a gate on using a mailbox
  (`store.OpenWorkspaceSQL`, beside the reading rule wherever a mailbox is reached and wherever it
  syncs), never part of who reads it: the reader rule, the last-reader protection and `no_reader`
  are what they were.
- **Its keys stay**, live and holding what they held, and reach nothing: a closed team's key still
  authenticates and lists its workspace, and nothing else. None is revoked for the closure.
- **Nothing in it changes**, by anyone, the operator included: nothing is linked, granted, keyed,
  invited or consented, and no member, invite, name, key or grant changes through the team, until
  it reopens (`409`). A key may still stop from outside it — its creator revoking it among their
  own keys, the operator revoking any key, its creator closed on the instance — since stopping one
  takes something away. The schema holds the part that gives something (triggers on `accounts`,
  `mailbox_access`, `mailbox_keys`, `mailbox_grants`, `api_keys`, `key_access` and `invites`);
  what takes something away, and every change to the memberships, stays allowed there, so that
  whatever keeps a team from another source in step with it applies them while it is closed.
- **Its members still list it**, with when it closed (`closed_at` in `GET /v1/workspaces`), and are
  told it is closed (`409`) for its members, invites, keys and who holds what; someone outside it
  is still told it does not exist (`404`). The operator still reads its members and who holds
  what.
- **Closing it ends** the invites into it still waiting (they expire) and the consent attempts on
  its mailboxes (their rows go; one already past its row stores nothing, since nobody manages a
  closed team's mailbox). Neither comes back when it reopens. A mailbox that had connected and waited
  for one says `error`, `the authorization attempt expired`, in the transaction that closes the team,
  not once it reopens: that gives nobody anything, which is all the schema refuses in a closed team,
  and reopened it asks to be authorized again.
- **Reopened, it is as it was**: its mailboxes reach whoever holds them, catch up, and its keys
  reach what they hold.

**Who closes a team.** A local team is closed and reopened by the operator alone, with an
unrestricted instance admin key (`mailserver workspace close|reopen`,
`POST /v1/workspaces/{id}/close|reopen`): no person closes one, its owner included, and the console
has no such action. A team whose source is not local closes and reopens where it is managed; an
extension of the daemon follows it (`Service.CloseTeam`, `Service.ReopenTeam`, and
`workspace.SetClosedTx` for whatever applies the rest of such a change in one transaction), and the
operator is refused it (`409`, managed elsewhere). A personal workspace and the operator's never
close (`400`). The daemon lists the closed teams at start.

Invitations stay single use, bound to one address, valid for 7 days, and their code travels in the
link's fragment. There are two kinds, in the same `invites` table:

| Kind | Created by | Accepted by | Gives |
|---|---|---|---|
| instance invite (`workspace_id` empty) | an instance owner's session, or an unrestricted instance admin key | sign-up | a new person with the invite's instance role, and their personal workspace |
| team invite | a team `owner` (any role) or `admin` (role `member` only), or the operator | a signed-in person with that address (`POST /v1/auth/invites/accept`); or sign-up, for an address without an account, **only when the operator or an instance owner made it** | membership in the team with the invite's role; a new person also gets instance role `member` and their personal workspace |

A team invite for someone already a member of that workspace is refused when created (`409`). An
acceptance that is refused (already a member, wrong address, expired) does not spend the invite.
Accepting never grants access to a mailbox.

Any person may create a team and invite into it, so a team invite signs a new person up only when
its creator may bring people onto the server, **as they stand when it is redeemed**: the operator
(`created_by` `cli`, or an instance key's `key:<prefix>`) or an instance owner still active. Were
any team invite enough, any member could create an account for any address that has none, with a
password of their choosing. Any other team invite offered at sign-up is `403 not_authorized`
("sign in with that address and accept it"), whether or not the address has an account, so the
link does not tell its holder which addresses do; the invite is not spent, and its person accepts it
once they have an account (an invitation to the server first, then the team's).

Redeeming an invite spends, in the same transaction, the other unused invites to the same team for
the same address, and a sign-up also the instance invites still waiting for that address, which can
never sign it up again (and would count as an owner on the way); only an instance owner's or the
operator's team invite signs anyone up, the same people who make instance invites. A member leaving
a team — removed, or their membership disabled — takes the team's invites still waiting for their
address with them. Otherwise a duplicate invite made before they joined would let a removed person
back in, with the role it names, within its 7 days. An invite to another team stays: that team
decided it.

An invite also **expires with its creator's standing** (Wappie's rule): when their role or status
in the team changes, when they are removed from it, and, for every invite they made, instance and
team alike, when they are disabled or deleted on the instance. The record stays, and the hourly
sweep deletes it 30 days on; deleting the person then blanks `created_by`. Migration 0011 expired
the invites whose creator could no longer make them.

### Removed mailboxes

Removing a mailbox (migration 0020) keeps it **30 days**, recoverable, and then deletes it for good:
the hourly sweep does, never early, and at the daemon's start too, so that a database restored from
a backup deletes at once what is overdue (`Service.SweepRemovedMailboxes`).

- **Kept, and used by nothing.** A removed mailbox stays with its credentials, folders, messages,
  drafts, sends, key, grants and consent, and reaches nobody, its owners and the operator included:
  it is not listed, nor are a key's sends from it in that key's log, and every route about it
  answers `404`, but for what its owners do to a removed mailbox below. It is never dialled nor
  refreshed (`Registry.Mailbox` builds a mailbox only through `Repository.Get`, which leaves it out,
  and builds again, never caching, one it was building while the removal let go of it), syncs
  nothing, and has no reader (`store.LiveSQL` in the one rule). Nothing is granted, keyed or given
  on it (the schema's triggers). Its grants take one change: an active owner of its team takes
  flags or access away (`RevokeAccess`, `DELETE /v1/accounts/{id}/access/{user}`, the member in
  any standing), while the last person who would read it once recovered keeps read (`409`,
  `last_reader`: recover it and share it, or delete it for good), and taking read deletes the
  person's grants on it as on a live one; a recovery then brings back only who still holds read.
  The team's admins, its members and the operator are told it does not exist, as for every other
  use. Its address stays taken in its workspace, a Gmail account's under
  every spelling ([Mailboxes](#mailboxes)): linking it again is `409`, which says until when it is
  kept; an owner recovers it, or deletes it for good to link it again.
- **What it keeps still counts** in `GET /v1/me/storage` until it is deleted for good (platform
  decision 0042): listed with `"removed": true`, and in its workspace's sum and the total, to
  whoever lists it on the removed mailboxes' own paths — its person, a team's active owners, the
  operator for an operator mailbox ([Storage](#storage)).
- **It keeps protecting until it is deleted for good.** Whoever would read it once recovered — an
  active member holding `read` and, on a mailbox that has a key, a grant at its current epoch
  (`store.KeptReaderSQL`, the one rule on it as if it were live) — counts in every protection as a
  reader of a live mailbox does ([Protections](#protections)): the last of them keeps `read`, is not
  disabled or removed from the team, does not leave, is not closed without `force` (nor reset
  without it, on a mailbox that has a key), the linker a migrated consent is bound to is not closed
  without `force` while one of them would read it, and a change no protection refuses (a forced
  closure or reset, an external directory) strands it (below), so that a recovery within its 30
  days brings back a mailbox someone can still read. It still reaches nobody meanwhile: protected,
  they read nothing of it. The team's admins, who change its people, see its id in that member's
  `last_reader_of`, and nothing else of it. Deleting it for good ends the protection with it, and
  with its grants.
- **What goes at once**, and never comes back: what keys held on it — an instance key's
  restriction to it (one restricted to it alone is revoked, `restriction_emptied`, since a key
  restricted to nothing would reach every operator mailbox) and what a workspace key held — and the
  consent attempts under way on it, whose redirects then find nothing.
- **A link that never connected** — nothing was ever stored to authenticate with — is deleted for
  good at once instead, with nothing kept and, in a local workspace, nothing journaled; besides its
  owners, the person who linked it abandons it, an admin included. In a workspace from another
  source its deletion is journaled (`purged`) and its earlier entries are kept, their names
  forgotten, as a removed mailbox's are, since an extension reports that workspace's journal
  elsewhere ([Following an external directory](#following-an-external-directory)).
- **Who removes:** a team mailbox's active owners, an admin no longer; a personal mailbox's person;
  for an operator mailbox, an instance key with the `admin` scope.
- **Its readers are told.** Everyone who read it then, but whoever removed it, gets a notice in the
  console (`notices`), which names the mailbox by its address while it is kept and by a masked hint
  of it (`a…@example.com`) once it is deleted for good, says until when its owners may recover it,
  and stays until they dismiss it, or until its entry in the journal goes, at 90 days at most
  (below). A team mailbox's sync turned off tells its readers the same way — by an owner or an
  admin, or by the person a migrated consent was still bound to ([Consents](#consents)) — but
  whoever turned it off, and so does the operator's turn-off of any mailbox's sync, a personal
  one's included (below), and a team mailbox's sync paused by an owner or an admin
  ([Pausing a mailbox's sync](#pausing-a-mailboxs-sync)). A recovery withdraws the notices of the
  removal it undoes, and the end of a pause its pause's. A removal ends the mailbox's pause, and a
  removed mailbox is never paused: its recovery pauses it again. A person's event
  stream says when they are given one (`Stream.NewNotices`), and a key has none.
- **Recovering it**, within its 30 days, is for its workspace's owners — a team's active owners, a
  personal mailbox's person, the operator for an operator mailbox (`RecoverAccount`). It comes back
  with its credentials, index, key, consent, and the readers who still qualify — an active member
  holding `read` and, on a mailbox that has a key, a grant at its current epoch — and without what
  keys held. Its sync is **paused** (`accounts.sync_paused_at`, `sync.paused` on its card, by
  whoever recovered it) until someone who may resumes it, where its consent stands (a personal
  one's, its person's), with whatever index it kept, maybe none; off otherwise; one the operator
  turned off stays held — and its index is read, searched and acted on meanwhile
  ([Pausing a mailbox's sync](#pausing-a-mailboxs-sync)). Its person resumes a personal mailbox,
  an owner or an admin a team's, agreeing again to the current sync text, the operator an operator
  mailbox; it then catches up from the index it kept, or indexes the last 90 days when it kept
  none. The recovery gives no pause notice and no `paused` entry: its `recovered` entry stands for
  it. A team mailbox nobody who could read it is left to read is not recovered
  (`409`): it is deleted for good and linked again, which gives the linker `read`. One that only a
  person suspended by an extension would read, once resumed, waits for them as a live one does
  (`no_reader` false in the list): it is recovered paused, and resumed only once someone reads
  it. Since a removed mailbox keeps protecting its last reader, only a change no protection
  refuses leaves one with nobody. Nothing is recovered in a closed team (`409`), nor once its 30
  days are over (`409`).
- **Deleting it for good** before its 30 days are over is for the same owners, repeating its id
  (`confirm`), and for the operator, any workspace's removed mailbox, to erase one when its person
  asks them to: the operator lists every workspace's removed mailboxes and never recovers a
  person's or a team's. A live mailbox is removed first (`409`). A closed team's removed mailboxes
  are deleted on time all the same, and its owners delete none meanwhile. A deletion for good, by
  them or by the sweep, ends the protection the mailbox kept. Where workspaces come from a
  directory elsewhere, an owner deleting a team's for good is asked about first, as for an act
  that widens access (`purge`, [the freshness of an act](#what-an-extension-reads-and-the-freshness-of-an-act)):
  what it deletes is the team's. The operator's deletion, and the sweep's, are not.
- **Its sync, removed:** a removed team mailbox's owners turn its sync off, which deletes the index
  it kept (asked about first where workspaces come from a directory, `removed_sync_off`), and so
  does the operator, any workspace's ([Consents](#consents)); nobody turns it on. A removed
  personal mailbox's person deletes the index it keeps the same way (`PUT /v1/accounts/{id}/sync`
  with `enabled: false`): their consent, its hold and its removal stay, nothing is journaled and
  nobody told (nobody else reads it), and a recovery brings it back paused with nothing kept,
  which a resume indexes from its last 90 days; one recovered since its person asked, before the
  write or in it, is `409` (`ErrNotRemoved`), its index kept. A page that drew the mailbox removed
  adds `removed_only: true`: the route then reaches only a removed mailbox's kept index, and one
  recovered since, before the write or in it, is `409` (`ErrNotRemoved`) with nothing of the live
  mailbox turned off, where a plain turn-off would end its team's agreement and every reader's
  index. A turn-off is removed or live as its write reads it: a team mailbox removed since the
  caller saw it live is turned off by an active owner of its team alone, its kept index deleted
  and the answer `off`, and is `404` to its admins, nothing turned off; an operator mailbox
  removed since is `404` to the operator's switch, nothing turned off, its kept index the
  operator's to delete as any removed mailbox's. A turn-on, or a team mailbox's resume, of one
  removed since is `404` to everyone, as its write reads it, never the `409` of a mailbox nobody
  reads (a removed one has no reader). Withdrawing a person's own sync consent deletes
  the index of their removed mailboxes too, and so does a team consent migration 0011 bound to
  its linker when it stops with them (closing them is refused without `force` while someone else
  would read the removed mailbox once recovered, as for a live one).
- **Closing a person** deletes at once, for good, the removed mailboxes that go with them — of
  their personal workspace and of the local teams they were alone in — with their journal.
- **Its grant at the provider, revoked.** A Google mailbox deleted for good — by the sweep, by its
  owners or the operator before, or with the person it goes with, deleted here or forgotten by a
  directory — has its grant revoked at Google's revocation endpoint (RFC 7009, the refresh token;
  `account.GoogleRevokeEndpoint`, which the daemon sets, and `mailserver user delete --bootstrap`,
  which deletes a person through the same method; nothing else does). The token is opened
  inside the transaction that deletes it and handed on in memory only; the revocation is sent once
  that commits, best effort, bounded (10 s), through a connection held to
  `MAIL_ACCOUNT_ALLOW_PRIVATE` as a mailbox's are, and logged without the token. A failure never
  stops the deletion, and is not retried: the grant then lapses when its person removes it. A grant
  another mailbox here still holds — the same Google account linked elsewhere, under its address or
  another spelling of a Gmail one, through either OAuth client — is not revoked, which would cut
  that mailbox off: Google keeps one grant per account and Cloud project, and a revocation ends it
  for every client registered in the project, which may hold both of this server's. Two addresses of one Google Workspace account
  (an alias, a user renamed) are not recognised as one: deleting one of their mailboxes for good can
  revoke the grant the other holds, which then asks to be authorized again. That costs an early
  re-authorization, never access, and telling them apart would mean keeping an identifier of the
  Google account, which Mailie does not.
  Microsoft's identity platform revokes no single grant, only every session of the person, and a
  password has nothing to revoke: their stored credential is deleted, and lapses.
- **The journal** (`mailbox_events`, with who read the mailbox then, `mailbox_event_readers`):
  removals, with the end they recorded (`purge_after`), syncs turned off, recoveries, deletions for
  good and strandings (migration 0021), and a team mailbox's sync paused by a person (`paused`) and
  any team pause ended by a resume (`resumed`, migration 0025), each written in the transaction
  that makes it, never with
  the address, and kept 90 days. A mailbox is named by its display name, unless that holds an
  address or the local part of its own (three characters or more, without regard to case:
  "Support" for `support@…` is no name), and by a masked hint. A **stranding** is a team mailbox,
  live or removed and kept (as once it is recovered), left with nobody who reads it, would read it
  once resumed, or would read it but for a hold,
  because the one person who did lost it in a way no protection refuses: a membership or a person
  an external directory removed, or a person disabled, deleted or reset here with force. It says
  why (`cause`: `membership_ended`, `forgotten`, `disabled`, `deleted`, `reset`) and whom it lost
  (`lost_user`), and tells nobody in the console. A sync turned off because a consent bound to a
  person stopped with them says so too (`cause` `bound_stopped`): a pause the server makes on its
  own. A deletion for good forgets the mailbox's name there, and its masked hint once no notice
  needs it; closing a person, and abandoning a link that never connected in a local workspace,
  delete its entries; deleting a person forgets that they acted, that a stranding lost them, and
  that they removed a mailbox still kept — at once, unless an external directory follows them, in
  which case the journal keeps their name until an extension releases them, 90 days at most.

| | Remove | See the removed ones, recover | Delete for good | Resume a recovered one |
|---|---|---|---|---|
| Personal mailbox | its person | its person | its person; the operator | its person |
| Team mailbox | an active owner | its active owners | its active owners; the operator | its owners and admins, to the current sync text |
| Operator mailbox | an instance key, `admin` scope | an unrestricted instance admin key | the same | the same |
| A link that never connected | its owners, or whoever linked it: deleted at once | — | — | — |

One that came back off is turned on by the same people, and one the operator turned off by its
person.

### Consents

| Use | Whose consent | And |
|---|---|---|
| Sync of a personal mailbox (storing the index) | its **person**'s (`users.sync_consent_*`), as `store/eligibility.go` reads it | |
| Sync of a team mailbox | its **workspace**'s, on the mailbox: `sync_enabled_at`, `sync_enabled_by` (who gave it, an id), `sync_consent_version` (the revision of the sync text) | someone reads it: an active member, active on the instance, holding `read` |
| Sync of an operator mailbox | the operator's switch, in the same columns, with no revision | |
| Actions | the **actor**'s, at the current revision | the actor's `act` flag |
| Sending | the **sender**'s, at the current revision | the sender's `send` flag |
| `\Answered` after a reply | the sender's actions consent | the sender's `act` flag |
| A workspace key's actions and sends | **nobody's**: the key terms its creator agreed to, recorded on the key (`terms_version`), say what it may do | the key's own `act` or `send` flag on the mailbox, its scope, and for sending `MAIL_KEYS_MAY_SEND`; with `MAIL_KEYS_ACT_UNDER_CREATOR_CONSENT` every workspace key acts only while its creator allows actions; a person's key carried over by 0012 always does, and never sends |

- An owner or an admin gives a team mailbox's consent on the team's behalf, signed in, to the
  current revision of the sync text (`MAIL_CONSENT_VERSION_SYNC`, the same text that covers
  personal mailboxes): with the link (`sync_consent_version`) or later
  (`PUT /v1/accounts/{id}/sync` `{"enabled": true, "version": "…"}`). It is recorded separately,
  per mailbox, even when the person also agreed for themselves. A consent to an earlier revision
  keeps syncing, as a person's does; agreeing again takes the current one.
- Any owner or admin turns it off (`{"enabled": false}`): the same transaction deletes the
  mailbox's index for every reader — its messages, folders and events — and tells each of them but
  whoever turned it off, with a notice ([Removed mailboxes](#removed-mailboxes)); the service
  compacts and scrubs, and ends a pause. Turning it on records the agreement and leaves a pause,
  which a resume ends.
- A person's withdrawal of their own sync consent deletes the index of **their personal
  mailboxes only**, and ends their pauses; it never reaches a team's (but for a migrated consent
  still bound to them, below). A person also deletes the index one of their removed personal
  mailboxes keeps, alone (`PUT /v1/accounts/{id}/sync` `{"enabled": false}`), their consent kept
  ([Removed mailboxes](#removed-mailboxes)).
- **An agreement given through an extension** — a person's own, or a team's by its owner or
  admin, as a team mailbox's sync turned on or resumed — is recorded as on the screens: its
  revision, its person, and its time, which is when they asked (the request's first moment), or a
  later moment an agreement that stands holds already, which it keeps so that a withdrawal or a
  turn-off asked between the two still meets it. The request's id lives in its record alone, never
  on the agreement
  ([Acts an extension runs for a person](#acts-an-extension-runs-for-a-person)).
- Disabling, removing or closing a person does not stop a team mailbox of a team others are in,
  nor remove it: it is the team's — but for a migrated consent still bound to them, below, and a
  mailbox only they read, which no reader is left for. Disabling a person stops their personal
  mailboxes (the eligibility rule requires the person active); deleting them removes those, and
  every local team whose only member they were, with its mailboxes. The open sync text says both.
- **Suspending a person** stops nothing and deletes nothing: their personal mailboxes, and a
  migrated consent still bound to them (below), sync nothing while they are suspended, since the
  eligibility rule requires the person, and the person a bound consent is bound to, active; each
  keeps its index and its consent, and catches up once they are resumed. A team mailbox only they
  would read waits for them the same way.
- A **closed team**'s mailboxes sync nothing, whatever their consent and readers, and nobody turns
  their sync on or off meanwhile, but the operator, off (below): each keeps its index and its
  consent, and catches up once the team reopens ([Closed teams](#closed-teams)).
- **The operator turns any mailbox's sync off** (`POST /v1/accounts/{id}/sync/stop`,
  `mailserver account sync ID off`, `Service.StopMailboxSync`; an unrestricted instance admin key
  only): of any workspace, live or removed, a closed team's and a withheld team's included, to
  erase a mailbox's index when asked to, or to stop one being abused, whatever its own people do.
  The same transaction deletes its index, as any turn-off does (`store.StopSync`). A mailbox that
  names no person loses its consent: a team's owners or admins give it again, to the current sync
  text, as after any turn-off, and nothing holds it. A personal one keeps its person's consent,
  which covers their other mailboxes, and is held instead (`sync_held_at`), live or removed, the
  only hold made since migration 0025 (one it could not attribute to a recovery stays): a recovery
  pauses, and keeps this hold. It stays held until its person turns it on again
  (`PUT /v1/accounts/{id}/sync` `{"enabled": true}`); the console says it is turned off since then,
  naming nobody, since the server says only that it is held. It ends a pause first. Everyone who
  read it is told with a notice ([Removed mailboxes](#removed-mailboxes)) — of a
  personal mailbox, its person, whenever it could sync or kept an index this deletes, a recovered
  one held with its index included, and once: a second turn-off that deletes nothing says nothing
  again; the journal names the actor `operator` (`store.ActorOperator`), which is nobody's person
  or key, and the daemon's log names the key used. An operator mailbox's, which nobody else reads,
  is journaled for nobody.
- A team mailbox **nobody can read** syncs nothing more; its consent stays, and its owners and
  admins see it marked (`no_reader`). One a suspended member would read once resumed is not marked:
  it waits for them. Read passes only from someone who reads it, so its sync is
  never turned on again (`409`), and the way out is an owner removing it and deleting it for good
  (it is not recovered while nobody would read it), and linking it again (the linker gets `read`);
  turning it off deletes what is still indexed.
- **A migrated consent stays bound to its linker.** Migration 0011 copied each team mailbox's
  linker's own consent (when the linker was active and had agreed) to the mailbox, with its date
  and revision, and marked it (`sync_enabled_via = 'migration'`, `sync_enabled_by` = the linker).
  The text they agreed to promised that turning their sync off deletes the index of every mailbox
  they linked; until an owner or an admin confirms the team's consent at the current revision —
  which replaces the mark — that promise holds: the linker withdrawing their consent, or being
  disabled or deleted on the instance, stops the mailbox and deletes its index in the same
  transaction (`store.StopBoundTx`), and tells its other readers. While someone else reads such a mailbox, disabling or
  deleting its linker on the instance is refused without `force`, naming it (`Blocks.BoundTo`),
  since it deletes that reader's index; with `force`, the answer lists what stopped
  (`team_syncs_stopped`). A team mailbox whose linker was disabled at the migration kept its index
  and stays stopped, bound the same way (its consent off), until an owner or an admin turns it on
  for the team, or off, or removes it; deleting the linker deletes that index, and disabling them
  again changes nothing. The daemon lists these at start; one only the disabled linker read is
  listed as read by nobody instead, and can only be removed or turned off.
- **An index that stays while its mailbox does not sync is read, never acted on** — but for a
  paused one, whose index follows actions (the index rule ignores a pause): kept stopped, or
  read by nobody but a key that holds it. No row of it can change, so an action there would change
  the server and leave the index contradicting it; it is refused with `409` before the server is
  touched, when it is accepted and again on the connection before each command. Sending writes
  nothing to the index and still works, but a reply leaves the message it answers without
  `\Answered`.
- The From name is the **sender's** profile name (`fromName` reads the caller), so an account's
  `send.from_name` is per caller. A key, instance or workspace, sends under the address alone.

### Pausing a mailbox's sync

A mailbox's sync is **paused** (migration 0025; `accounts.sync_paused_at`, `sync_paused_by`) when
someone who may stops it and keeps what it indexed: nothing new is fetched for the index, and what
it holds stays, read, searched and followed by actions, with no time limit, until it is resumed. A
pause is not a consent: turning sync off, which deletes the index, stays a separate act, and ends
a pause.

- **Who.** A personal mailbox's person, signed in; a team mailbox's active owners and admins,
  signed in, by their role (never a member's stored `manage` flag, which is the mailbox's card);
  an operator mailbox's operator, with an unrestricted instance admin key. Nobody else: a key, a
  workspace's or a restricted instance key, and a team member are refused (`403`), whatever the
  mailbox's state, and the operator never pauses a person's or a team's mailbox (`404`: their
  tools reach those only through the deleting turn-off). The same people resume it. The role is
  checked first, read-only, before anything about the mailbox is decided, and again in the write.
- **What it needs.** A live mailbox whose consent stands — its person's for a personal mailbox, its
  own (`sync_enabled_at`, a migrated one included) for a team's or an operator mailbox — and whose
  sync the operator's turn-off does not hold (`409`). The account's state is not asked: a mailbox
  needing authorization may be paused. Pausing a paused mailbox, or resuming one that is not, is a
  no-op (`200`, nothing written).
- **A team mailbox's resume agrees for the team.** `POST …/sync/resume` names `version`, the
  current sync text (`400` for another or none), and records the team's agreement to it, by the
  resumer, now (`sync_enabled_at`, `_by`, `sync_consent_version`; a consent migration 0011 bound to
  its linker is confirmed by it), on every resume. Someone must read it (`409` otherwise): one only
  a suspended member would read waits for them. A personal or an operator mailbox's resume takes no
  version (`400` with one) and records nothing. Turning a team mailbox on records the agreement
  and leaves a pause: the resume is the one act that ends it.
- **What stops, and what keeps working.** The engine's rule (`store.SyncEligible`,
  `SyncEligibleAccounts`, `RequireSyncEligibleTx`: the index rule and not paused) stops the
  worker: no IDLE, no passes, and a batch in flight when the pause commits stores nothing. The
  index rule (`store.IndexFollows`, `RequireIndexFollowsTx`) ignores a pause: an action's result
  is recorded at once (`ApplyActionFlags`, `ApplyActionMove`, `ApplyActionReturn`), a reply's
  `\Answered` too. Opening a message or an attachment, a live folder listing, searching, sending
  and the storage figures work as before. The account's interactive connection is kept logged in
  between calls, as a worker's is (`InteractiveIdle`), so a paused mailbox holds at most that one
  connection; it is logged out once the mailbox stops being paused with no worker to take it, and
  when the daemon stops, a call in flight on it finishing first without holding up the engine's
  other mailboxes. Sync now is refused (`409`, "resume it to catch up").
- **What waits for the resume.** What changed on the mail server meanwhile: new mail, flags and
  deletions made in other apps, folders created there (the folder list comes from the kept index;
  a mailbox whose folders were never listed lists them live, writing nothing). A move whose new
  place the server does not report (no UIDPLUS) leaves its folder at once and shows in its new one
  at the resume. A folder renumbered on the server, or left behind by a resync the pause cut,
  answers `409` "this mailbox's sync is paused, and the mail server changed this folder since;
  resume sync to catch up" (`errPausedBehind`, never `errMessageBusy`'s "try again shortly"), and
  so does an action's folder gone. A send whose outcome is unknown is settled by the first pass
  after the resume, which indexes its copy in Sent; a pause longer than 30 days lets the sweep
  delete the record still unknown, as every record.
- **The resume catches up** from the kept cursors: each folder's mail above its stored high mark,
  whatever its date; flags and deletions reconciled (CONDSTORE or the UID diff); a backfill
  continued from its cursor; a folder new on the server synced from its own window. A paused
  mailbox that kept no index indexes its last 90 days, as a first sync does.
- **What starts and ends a pause.** It starts with a person's pause and with a recovery, which
  pauses a mailbox whose consent stands, naming whoever recovered it, with no notice and no
  `paused` entry (its `recovered` entry stands for it); one whose consent is off comes back off,
  and one the operator turned off stays held ([Removed mailboxes](#removed-mailboxes)). It ends,
  in the transaction that does it, its notices withdrawn, with a resume, a person's withdrawal of
  their sync consent (their personal mailboxes), a team's or an operator mailbox's sync turned
  off, the operator's turn-off (before the hold or the withdrawal it makes), a consent bound by
  migration 0011 stopped with its person, a removal, and a deletion for good
  (`store.EndPauseTx`). It is kept through a suspension, a disable (the person's mailboxes stop
  for `person_off` and keep their pause), a team closed or reopened, teams withheld, the
  account's state, losing every reader, changes of grants and members, an external directory's
  documents, a team's sync turned on again, a person's consent given to a new revision, and the
  edition's gate. The schema holds the rest: only a live mailbox that nothing holds is paused, a
  team's or an operator mailbox only while its consent stands (`accounts_pause_consent`), a
  pause is recorded whole and once (its moment never moves; its actor is only forgotten), and
  only a personal mailbox is held (`accounts_held_personal`). What a pause keeps may be nothing
  (paused, or removed and recovered, before its first pass).
- **The journal and the notices.** A team mailbox's pause by a person is journaled (`paused`, no
  cause) with who read it then, and tells each of them but the actor with a notice (`kind`
  `paused`), withdrawn by the pause's end; every team resume is journaled (`resumed`, no cause),
  telling nobody. Every other end of a team pause is the entry of the act that ends it
  (`sync_paused`, `removed`, `purged`). A personal mailbox's pause and an operator mailbox's are
  not journaled, as their turn-offs are not; the snapshot (`paused`) says whether one stands. A
  pause's notice goes with its entry at 90 days, while the pause has no time limit: the
  mailbox's card says it is paused, and since when.
- **Who paused it** is in the access directory (`paused_at`, `paused_by`), which only owners,
  admins and the operator read, never on the card every member reads; forgotten when that person
  is deleted (`workspace.DeletePersonTx`), the pause kept.
- **Freshness.** Where workspaces come from a directory elsewhere, a team mailbox's pause and
  resume ask the hook (`team_sync`), after the read-only role check (and for a resume the reader
  check) and outside the write, which checks again. A personal or an operator mailbox's ask
  nothing, nor does a recovery.
- **The edition opts in.** `app.Options.SyncPauseOffered`, which `serve` sets, offers a person's
  pause; left unset, every pause is `403` ("not offered on this server"), while a recovery still
  pauses and every resume works, so a pause never outlives the edition that offered it.
- **The command line** pauses and resumes an operator mailbox
  (`mailserver account sync ID pause|resume`), and `account recover` says what it came back as.

## Who may do what

### Using a mailbox

| Operation | A person (session) | A workspace key | An instance key |
|---|---|---|---|
| list it, read its card | any grant; or owner or admin of its workspace, by the role | it holds anything on it | operator mailbox |
| folders, search, read, originals, attachments, events, storage | `read` | `read` | operator mailbox, `read` scope |
| ask for a sync pass | `read`, `write` scope, the mailbox not paused | `read`, `write` scope, the mailbox not paused | operator mailbox, `write` scope, the mailbox not paused |
| switch sync on or off | a team mailbox: its owners and admins, signed in (the team's consent; on leaves a pause, off ends it), and off for a removed one, its owners; a personal one: never (its person's own consent decides), but its person lifts the operator's hold (a pause is ended by a resume) | never | operator mailbox, unrestricted admin key |
| pause or resume its sync | a personal one: its person, signed in; a team mailbox: its owners and admins, signed in, by their role (a resume names the current sync text, and needs someone who reads it), never a member; a pause only where the edition offers it, a resume always | never | operator mailbox, unrestricted admin key |
| act | `act`, actions consent, the mailbox syncing or paused | `act`, `write` scope (under its key terms; its creator's actions consent only as the Consents table says), the mailbox syncing or paused | operator mailbox, `write` scope, the mailbox syncing or paused |
| send, read own send records | `send`, send consent | `send`, `send` scope, `MAIL_KEYS_MAY_SEND` (under its key terms; no person's consent) | operator mailbox, `send` scope |
| re-authorize, or give it its new password | manage (owner or admin, or a member holding `manage`) | never | operator mailbox, `admin` scope |
| rename | manage (owner or admin, or a member holding `manage`), never a removed one | never | operator mailbox, `admin` scope |
| remove (repeating its id) | a team's: its owners (an admin, their own link that never connected); a personal one: its person | never | operator mailbox, `admin` scope |
| see the removed ones, recover one | a team's: its owners; a personal one: its person | never | operator mailbox, unrestricted admin key |
| delete a removed one for good (repeating its id) | a team's: its owners; a personal one: its person | never | any removed mailbox, unrestricted admin key |
| restrict a new instance key to it | | | operator mailbox |

### Administering a workspace

| | Team `owner` | Team `admin` | Team `member` | Operator (unrestricted instance admin key) |
|---|---|---|---|---|
| list my workspaces | yes | yes | yes | sees every workspace |
| rename the team | yes | yes | no | yes |
| list members | yes | yes | no (`403`) | yes |
| see the access directory | every mailbox | every mailbox | no (`403`) | every mailbox |
| see each team mailbox's card | every one, by the role | every one, by the role | those they hold a grant on | operator mailboxes only |
| invite | any role | `member` only | no | any role |
| list and revoke pending invites | yes | yes, `member` invites | no | yes |
| change a role or status | anyone's | members' only, never to `admin` or `owner` | no | anyone's |
| remove a member | anyone, themselves included while another active owner remains | members only, never themselves | no one, not themselves | anyone |
| link a mailbox; give or withdraw the team's consent to sync it | yes | yes | no | no (operator mailboxes only) |
| pause or resume a mailbox's sync (a resume gives the team's consent again) | yes | yes | no | no (operator mailboxes only) |
| remove a mailbox | yes | only their own link that never connected | no | operator mailboxes only |
| see the removed mailboxes, recover one | yes | no | no | sees every workspace's; recovers operator mailboxes only |
| delete a removed mailbox for good | yes | no | no | any |
| re-authorize a mailbox, or give it its new password | yes | yes | with a stored `manage` on it | operator mailboxes only |
| rename a mailbox | yes | yes | with a stored `manage` on it | operator mailboxes only |
| grant `read` | on a mailbox they read themselves, now | likewise, never to an owner (platform decision 0060) | no | no |
| grant `act` | to someone who reads after the change, themselves included | likewise, never to an owner | no | no |
| grant `send` | to any active member, themselves included | likewise, never to an owner | no | no |
| grant `manage` | to members | to members | no | to members |
| revoke | any flag, their own included | any flag, their own included, never an owner's | no, not their own | any flag |
| create a key; list the workspace's keys; revoke any of them | yes, signed in | yes, signed in | no | lists and revokes every key (`/v1/apikeys`, with `MAIL_ADMIN_API=true`) |
| give a key `read` on a mailbox | while they read it themselves, now | likewise | no | no |
| give a key `act` (where it reads) or `send`; take anything out of a key | yes | yes | no | no |
| list a key's sends | yes | yes | no | no |

Any person may create a team, with a session, and becomes its owner; the operator creates one for
a named existing person. A personal workspace's person is its owner, and holds every power above
in it, with `read`, `act` and `send` on each of its mailboxes; personal workspaces have no invites,
other members or renaming. The operator workspace has no members, grants or invites. Every row is
subject to the [protections](#protections). A workspace key never administers anything, keys
included: these routes take a session or the operator's key.

### Who may change a grant

1. **Who.** An active owner or admin of the mailbox's workspace, re-read inside the transaction; or
   the operator, who grants `manage` to members and revokes. A member who holds a grant on it sees
   the mailbox and is `403`; anyone else is `404`. **An owner's access is changed only by another
   owner** (platform decision 0060): an admin gives an owner no flag, takes none away and takes none
   of their access, the same flags again included (`403`, "only an owner changes an owner's
   access"). It is checked read-only before the freshness hook is asked, so a refused act asks
   nothing, and again in the write's transaction with the target's role then, so a target who
   became an owner meanwhile is refused too. Owners change each other's; an admin still changes an
   admin's, their own included, and a member's. Supplying a waiting owner the mailbox's key is no
   flag change, and any reader does it.
2. **What.** `read` that the person did not hold passes only from an owner or an admin who **reads
   the mailbox themselves, now** (the flag, and on a mailbox that has a key their grant at its
   current epoch), checked in the same transaction: this stands in for Wappie's sealed grant,
   which only a holder of the device key can pass on, and it is what makes "owners and admins read
   nothing by their role" true rather than one click away. On a mailbox that has a key it comes
   with the recipient's grant, which the giver's browser seals from its own, after a fresh step-up
   when the recipient is someone else; to a member without an account key it is the flag alone
   ([Mailbox keys](#mailbox-keys-and-sealed-grants)). `act` needs `read` after
   the change (`CHECK act = 0 OR read = 1`), and `send` nothing: any owner or admin gives them, to
   anyone, themselves included, without holding them. `manage` is stored for members only; for an
   owner or an admin it is `400` ("owners and admins manage every team mailbox by their role").
   Losing `manage` ends, in the same transaction, the consent attempts the person started on that
   mailbox (`oauth_pending`); a demotion, leaving the team, a held membership and its closing end
   the links at the provider the person started into it (`oauth_links`). Whatever ends an attempt
   with its starter — these, their disable, suspension or deletion, their team closing — ends it on
   its mailbox in the same write (`store.EndAttemptsTx`): a live one that connected once and waits
   for no other attempt says `error`, `the authorization attempt expired`, journaled as any other
   change of its state (`account.state`). One that never connected stays `pending_auth`, as before
   anybody started one. An attempt of somebody else's still finishing, its row taken, goes on: if it
   works, the mailbox is `active`. A change that adds a flag
   records when (`raised_at`, migration 0029), which a request an extension carries to take flags
   away compares with ([Acts an extension runs for a person](#acts-an-extension-runs-for-a-person));
   one that says what it was drawn from (`from`) is refused, `409`, unless the grant holds exactly
   that when it is written. Storing what a consent produced checks again, in its own transaction,
   that its starter still manages the mailbox, or for an attempt an instance key started that the
   mailbox is the operator's (`workspace.ManagesTx`, installed by the service with
   `account.Registry.CheckFlowsWith`).
3. **To whom.** An active member of the mailbox's workspace. Nobody else, and nobody in a personal
   or the operator workspace.
4. **Revoking** any flag is an owner's, an admin's or the operator's, under the
   [last-reader rule](#protections); an owner or an admin drops their own flags, a member does not;
   an admin never takes an owner's (1). It reaches a member in any standing (suspended, held,
   disabled), and asks the freshness hook nothing, a drop of read included. On a removed team
   mailbox it is its team's active owners' alone, its last kept reader keeping read
   ([Removed mailboxes](#removed-mailboxes)), removed as the write reads it: one removed since
   the caller saw it live is not found to its admins and the operator too.
5. The grant records `granted_by`: `usr_…` for a person signed in (the linker's own grant
   included), `key:<prefix>` for the operator, whose command line goes through the daemon with an
   instance admin key, or `migration` for a grant migration 0008 made; empty once the person who
   granted it is deleted. Nothing writes `cli`, which 0008's column comment still lists.

### Instance administration

| | Instance `owner` session | Instance `member` session | Unrestricted instance admin key |
|---|---|---|---|
| instance invite (`POST /v1/users/invites`) | yes | no | yes |
| disable a person (`POST /v1/users/disable`) | yes, not themselves | no | yes |
| delete a person (`POST /v1/users/delete`) | yes, not themselves | no | yes |
| `database_bytes` in storage | no | no | yes |
| every key, instance and workspace keys (`/v1/apikeys`, with `MAIL_ADMIN_API=true`): list, revoke; issue instance keys | no | no | yes |

## Protections

Each is checked inside the transaction that would break it, re-reading the actor's own authority
there, and refused with `409 conflict`. The member and access listings mark them in advance
(`last_owner`, `last_reader_of`, `readers`, `no_reader`) so a console can explain before anyone
tries, as Wappie's directory does; the mutation enforces them regardless.

| | Refused | The way out |
|---|---|---|
| **Last owner** | demoting, disabling or removing the last active owner of a local team, or that owner leaving | promote another member first |
| **Last reader** | taking `read` from the last person who can read a team mailbox — revoking it, disabling or removing their membership, leaving, closing their account without `force` — or who would read a removed one once recovered, until it is deleted for good | give another member `read` first (an owner or an admin who reads it can; a removed one is recovered first), or delete the mailbox for good (removing it is not enough) |
| **Personal** | any change to a personal workspace's membership; an invite into one; a grant change on one of its mailboxes | |
| **Operator** | a membership, grant or invite in the operator workspace | |

The **last-reader rule** is Mailie's form of Wappie's `requireRemainingReader`: a team mailbox with
at least one reader is never left with none. A reader is an active member, active on the instance,
holding `read`, and on a mailbox that has a key a grant at its current epoch; keys, disabled
members, people disabled or suspended on the instance, a member waiting for the key and a role on
its own never count ("ownership is not a recovery path"), and taking a waiting member's flag leaves the readers as they were. The reset of a
person's account key (a reset invitation, which an earlier release's `mailserver user password
--bootstrap` printed and nothing prints now) deletes their grants and keeps their
flags, so it refuses, without `--force`, only where they are the last reader of a team mailbox
**that has a key**; on one without, they keep reading by the flag. After a forced reset, a team
mailbox left with no reader stops syncing. Removing the mailbox is not guarded, nor is a role
change. A removed mailbox has no reader while it is kept, but keeps protecting until it is deleted
for good: who would read it once recovered (`store.KeptReaderSQL`, and the other `Kept` fragments
for whom it waits or is held for) counts in every refusal here, in the strandings and in what the
listings mark (`last_reader_of`) as a reader of a live one does, so that a recovery within its 30
days brings back a mailbox someone can still read; nothing about it is reachable meanwhile, and
nothing is given or taken on it, so the way out is recovering it and giving another member `read`,
or deleting it for good. The database has one writer, so two changes that would each leave one
reader are ordered, and the second is refused. The refusal says: "that is the last person who can
read a mailbox of the workspace, a removed one included until it is deleted for good; give another
member read on it first (an owner recovers a removed one first), or delete the mailbox for good".

On the instance, `user disable` and `user delete` also refuse, unless `force`, a person who is the
last active owner of a local team with other active members; the last reader of a team mailbox of a
team that outlives them, a removed one they alone would read once recovered included until it is
deleted for good — every team but a local one whose only member they are: a team another
member remains in, whatever their status, or a team whose source is not local, which never goes
with anyone here — since nobody could read the mailbox again; or the linker a migrated team consent
is still bound to while someone else reads that mailbox, or would read it once recovered while it is
removed (closing the linker stops the consent and deletes the index the removed mailbox keeps for a
recovery). A team whose source is not local has no
last owner here: its owners are decided where it comes from, so no count of its members here marks
one (`last_owner`) or holds back closing one. The instance's own last-owner rule stays as
it is. With `force`, a team can be left without an owner (the operator assigns one with
`PATCH /v1/workspaces/{id}/members/{user}`, the route the command line's `member role` called
before it went), a team mailbox without a reader, which then syncs nothing and is marked
`no_reader`, and a bound mailbox stopped with its index deleted.
A suspension (see [People on the instance](#people-on-the-instance)) is refused by none of these,
and while suspended a person counts in none of them: not as another owner, another reader, or the
instance's other active owner. Disabling or deleting a suspended person here asks them again, as for
anyone active, but for the instance's last owner: a team mailbox they would be the only reader of
once resumed counts as one they read, since it waits for them and closing them would leave it to
nobody for good.
Deleting a person removes the mailboxes of their personal workspace and every local team whose only
member they were, with its mailboxes, removed ones included, for good and at once, through the account registry's usual clean-up (workers,
cached credentials, consent attempts, compaction); a team mailbox of a team others are in stays,
and so does every mailbox of a team whose source is not local, with the team, even when the person
was its last member here. One rule decides which teams go with a person, for the deletion of the
workspaces and of their mailboxes and for the last-reader test alike
(`workspace.GoesWithPersonSQL`).

**What strands a mailbox.** A change no protection refuses may leave a team mailbox with nobody who
reads it, would read it once resumed, or would read it but for a hold
(`workspace.StrandCandidatesTx`, asked before the change): a person disabled or deleted with `force`,
or reset with `--force` on a mailbox that has a key, or one whose own held membership kept a mailbox
nobody else reads, which no protection asks about; and, under a source that mirrors an external
directory, a membership it ends, the generation confirmed with memberships held, and a person it
closes, forgotten ([Following an external directory](#following-an-external-directory)). Each is
journaled stranded in the same transaction, naming the person it lost and why (`disabled`,
`deleted`, `reset`, `membership_ended`, `forgotten`), by whoever did it, and tells nobody in the
console. Never: a suspension (what the person reads waits for them), a role change, closing a team,
removing a mailbox, or putting a membership on hold. What an external directory decides is refused
by none of the protections above: it applies in a closed team too, to a person who is not active,
and to the last owner and the last reader, whom only its hold, while its generation is not
confirmed, keeps for a while.

### Taking over a link

Gone with the linker. Phase 2 kept a team mailbox syncing under its linker's consent, so the linker
was protected and `POST /v1/accounts/{id}/take-over` moved the link to someone else; a team mailbox
is the team's now, and that route answers `404`.

## Errors

The seven codes do not change.

| Situation | Code |
|---|---|
| a mailbox the caller neither holds a grant on nor manages by their role, another workspace's mailbox, a workspace the caller is not an active member of; a grant's recipient who is not an active member of the mailbox's workspace; a closed team's mailbox, for every person and key | `404 not_found`, never `403` |
| a mailbox the caller sees, without the flag the operation needs (a member waiting for the key reads nothing); a role that may not do this (a member listing members, leaving, granting, creating a key); a key on an administration, key, mailbox-key or correspondents route; a key's send where keys may not send; a giver of `read` or of the key, or a first key's writer, who does not read the mailbox now; a step-up more than ten minutes old; a team mailbox's new key; a team, or a team mailbox the caller would otherwise see, in an edition that withholds teams | `403 not_authorized` |
| a protection; a platform-sourced workspace changed locally, or closed by the operator; a closed team used or changed (its members, invites, keys, grants, name, a mailbox linked into it); a missing actions or send consent; a grant at another epoch than the mailbox key's current one, or a new key at another than the next; a grant that already exists; a grant that names another account public key than its recipient's now (they were reset since the console read them); a first key for a mailbox that has one, or whose grants are not exactly its readers' with an account key; a namespace another mailbox uses; a grant for a person without an account key, or the key for one who holds no `read`; a person without an account key linking a mailbox | `409 conflict` |
| a personal or the operator workspace as the target of a member, grant or invite operation, or closed; an `act` without `read`; `manage` for an owner or an admin; a removal without its id repeated; a consent to another revision than the current one; a key's flag its scope does not allow; `POST /v1/me/apikeys`; a public key, namespace, grant or epoch outside its shape, or a grant at odds with the epoch its request names; a grant without the `public_key` it was sealed to, or a `public_key` without a grant; a person's link without its key, or an instance key's with one; `read` on a mailbox that has a key, to a person with an account key, without their grant; a grant with a change that gives no `read` | `400 bad_request` |

What an extension that follows an external directory calls answers in the same seven codes, each
keeping its cause for `errors.Is`: `409` for a server whose workspaces are local
(`ErrNotFollowing`), a document or a confirmation of another generation (`ErrDirectoryGeneration`),
a cursor or a closing older than what was applied (`ErrDirectoryMoved`), a workspace whose kind
changed (`ErrKindChanged`) or that is this server's own or another person's (`ErrRepointed`), a
person released while here (`ErrPersonStillHere`) and a person forgotten on a document that does not
close them (`ErrNotClosed`); `404` for an identity that signs in nobody (`ErrNoSuchPerson`); `400`
for a document outside its shape; and `500`, "upstream: …", with `Retry-After: 10`, for a new person
signing in without their document (`ErrDirectoryNeeded`). A snapshot larger than its bounds is
`409`, and one of a workspace that is not from the directory's source `404`.

**Freshness.** An act the freshness hook could not confirm with the directory is `500`, "upstream:
this server could not confirm with the directory its workspaces come from that you may do this; try
again shortly", with `Retry-After: 30` and no reason on the wire (the API logs it as any internal
error: accepted noise during an outage); an answer the hook gives as a `*service.Error` reaches the
caller as it is, and one that ended the actor's place is refused by the act's own re-check with the
act's own code (`404` for a workspace or mailbox no longer theirs, `401` for a session it ended).

## API keys

Every API key belongs to one workspace, as Wappie's do (migration 0012):

- **An operator key** (`workspace_id = 'wsp_operator'`, formerly "instance key") is what the
  command line holds. It reaches the operator workspace's mailboxes, over REST and MCP alike
  ([conflict 3](#conflicts-and-resolutions)), with every flag its scope (`read` to `admin`) allows;
  an optional restriction to some of them (`api_key_accounts`) names only operator mailboxes,
  through the route and through `apikey create --bootstrap` alike, and a key whose last restriction
  goes is revoked rather than widened. Nothing about it changed.
- **A workspace key** belongs to a personal workspace or a team, and acts as nobody: its
  `api_keys.user_id` is `NULL` (a trigger refuses anything else) and its creator is
  `created_by` (`usr_…`). Its scope is `read`, `write` or `send`, never `admin`. It reaches exactly
  the mailboxes of its workspace it holds something on:

  ```sql
  key_access(key_prefix, account_id, workspace_id, read, act, send, granted_by, created_at, updated_at)
    PRIMARY KEY (key_prefix, account_id)
    FOREIGN KEY (account_id, workspace_id) REFERENCES accounts(id, workspace_id) ON DELETE CASCADE
    CHECK (act = 0 OR read = 1), CHECK (read + act + send > 0)
  ```

  Triggers hold that a row is in the key's own workspace (never the operator's), never moves, and
  that `act` needs the `write` scope or more and `send` the `send` scope. A key with no row
  reaches nothing, and is not revoked for that: an owner or an admin may give it a mailbox later.
- **A carried-over key** (`workspace_id NULL`) is a person's key 0012 found reaching mailboxes of
  several workspaces. It keeps exactly what it held, gains nothing (the same trigger), expires
  within 365 days, and is revoked when its last mailbox goes. Each workspace it reaches lists it,
  with that workspace's mailboxes and a count of the others (`other_workspaces`); revoking it there
  takes that workspace's mailboxes out of it. The daemon says at start how many are live.

**Who.** Only an active owner or admin of the workspace, signed in, creates a key, lists the
workspace's keys (revoked and expired ones too, live first, newest first in each group) and revokes
any of them, whoever created it; in a personal workspace that is its person. An edition whose key
terms cover a personal workspace's keys alone sets `app.Options.KeysInPersonalWorkspaceOnly`
(`service.Deps`; `serve` never does): creating a key in a team, and raising a flag a key holds on
a team's mailbox, are then `403` (`not_authorized`, as everything else a server does not offer is,
such as a withheld team or a key's send where keys may not send: no change of state lifts it),
and no key reaches a team's mailbox — a team's key a database still holds, or a carried-over one
holding a team's mailbox, sees none listed, is refused one asked for by name (`403`, the same
refusal) and is refused a listing narrowed to the team, over REST and MCP alike — while listing a
team's keys, revoking them and taking flags or mailboxes away from them stay, so that what a
database holds is still seen and stopped. A member creates
none. A key never mints, lists or changes a key, so a leaked one cannot keep access after it is
revoked; the operator lists and revokes every key on `/v1/apikeys`. A person lists the keys they
created, in every workspace, on `GET /v1/me/apikeys`, and revokes any of them.

**What a key holds.** `read` on a mailbox is given only by an owner or an admin who **reads that
mailbox themselves, then**, checked in the transaction that writes `key_access`: a role reads
nothing, and minting a key never lets an owner or an admin read mail they hold no grant on. `act`
(where the key reads, with the `write` scope or more) and `send` (with the `send` scope) any owner
or admin gives. What a key holds **stands on its own**: whoever gave it, and its creator, may lose
their own access, demotion included, and the key keeps its mailboxes until an owner or an admin
takes them out or revokes it; so every owner and admin sees every key of the workspace, and each
mailbox's keys in the access directory. Keys never count as readers ([Protections](#protections))
and never pass `read`.

**Creating one** (`POST /v1/workspaces/{id}/apikeys`): a name (up to 120 characters), the scope,
`ttl_days` (30, 90 — the default — or 365; not bounded by what is left of the session it is created
in), `terms_version`, which must be the current key terms (`MAIL_CONSENT_VERSION_KEYS`, `409`
otherwise), and the mailboxes with their flags. At most 20 live keys per workspace made as keys are
now, counted in the transaction that issues (`409`); the persons' keys migration 0012 moved in are
not counted, since a team may hold more than 20 of them, and they expire on their own. The secret is in the answer and nowhere else; only its Argon2id
hash is stored. `POST /v1/me/apikeys` answers `400` ("API keys are created in a workspace by its
owners and admins").

**What a key does.** The key terms its creator agreed to, recorded on the key, cover what a tool
holding it does with what it holds: no person's consent to actions or sending is asked for a key's.
Before a mail server is touched the service asks again whether the key is live and not expired,
still holds the flag and has the scope, and, for sending, whether keys may send. A person's key
0012 carried over was created under terms that let it act only while its person allowed actions
and never send: it goes on that way. The actions text says so too (`2026-10-open-actions-3`):
turning actions off stops the person's own and those of such a key of theirs, never one created
since, which taking `act` away or revoking it stops ([conflict 24](#conflicts-and-resolutions)).

**Sending by key** takes the one send path: `confirm: true` on every send, the idempotency key
reserved before anything is dialed, an outcome after `DATA` `unknown` (never retried) or `failed`.
Only from a mailbox the key holds `send` on, with the `send` scope; at most `DailyKeySendLimit`
(100) sends a day per key; the message goes out under the address alone, no person's name; the
send record's `created_by` and the `send.finished` notice's `sent_by` name the key
(`key:<prefix>`), and only that key reads them (`GET /v1/sends/{key}`, the event stream). The
workspace's owners and admins list a key's sends
(`GET /v1/workspaces/{id}/apikeys/{prefix}/sends`). A key-less send's idempotency key is a keyed
hash of the message and the key, and the minute: the same key retrying is answered from its record,
another key sending the same message from the same mailbox sends its own
([conflict 10](#conflicts-and-resolutions)). `MAIL_KEYS_MAY_SEND=false` is for an edition whose key
terms do not cover sending: the `send` scope and flag are refused when a key is created or given a
mailbox, and every send by a workspace key is refused; operator keys are not affected. It defaults
to `true` only under the open key terms: a daemon whose `MAIL_CONSENT_VERSION_KEYS` names other
terms refuses to start until it is set ([conflict 25](#conflicts-and-resolutions)).

**Revoked automatically**, in the same transaction, the keys a person created: when they are
removed from the workspace (a carried-over key loses that workspace's mailboxes), when they are
disabled, suspended or deleted on the instance, and, in every workspace, when they recover their
account with their recovery code or complete a reset invitation ([`key-scheme.md`](key-scheme.md)
sections 12.4 and 12.6): whoever held their password, their recovery code or a session of theirs
may have made one, and a key outlives a session. The console's forms and `mailserver user
password` say so before. Changing the password, replacing the recovery code and signing out
everywhere keep them, and so do demoting them and disabling their membership, as Wappie does.
Deleting a person deletes the keys of their personal workspace and of the teams they were alone
in, with those workspaces, and blanks their name on the keys they created in a team that stays,
which stay revoked as the team's record.

**Why a key stopped** (migration 0017). Every write that revokes a key records why, once, in
`api_keys.stop_reason`, and the listings answer it as `stop_reason` on a revoked key (absent on a
live one): `manual` (the operator, an owner or an admin of its workspace, or its creator revoked
it), `creator_left` (its creator left the workspace or was removed from it), `creator_disabled`,
`creator_suspended` (by an extension of the daemon), `creator_deleted`, `account_recovered` (its
creator recovered their account, with their recovery code or a reset invitation, which stops every
key they had created; or an extension stopped the keys created before a recovery made elsewhere),
`restriction_emptied` (the last mailbox it could reach went: an operator key restricted to
mailboxes that are all gone, or a carried-over key that lost its last one) and `migration`
(reserved). A carried-over key revoked
in, or losing with its creator, the last workspace it held mailboxes in says `manual` or
`creator_left`, not `restriction_emptied`. The schema holds it: a key that stops without a reason
is refused, a reason is only on a revoked key, and it never changes. A key revoked before 0017
says none. `mailserver apikey list` prints it after `revoked`. An extension stops a person's keys
created before a moment with `Service.RevokeKeysCreatedBefore`, naming the reason; no route does.

**Held principals.** A workspace key's principal names no mailbox: every use reads what the key
holds now, so the stdio MCP session, a resource subscription, an event stream and a long poll see
a mailbox given or taken at once (the stream says so with `event: access`), and a key revoked or
expired stops at the next re-check, before every answer. `ErrKeyNarrowed` (`409`) is left only for
an operator key whose restriction lost a mailbox.

**MCP.** Tools and resources call the same service methods and see exactly what the key holds;
`AuthenticateTool` keeps refusing a session as a tool's credential, and a key nobody agreed to the
key terms through, which migration 0012 revoked, everywhere.

### Keys an issuer makes

An extension of the daemon may follow an **issuer** of API keys: keys made somewhere else, for
the people of a directory it follows ([Following an external directory](#following-an-external-directory)),
which this server mirrors and enforces as its own workspace keys (migration 0028). The core names
no issuer's format: the extension registers a `service.KeyIssuer` (`app.Options.KeyIssuer`, which
`serve` never sets, refused at start unless `ExternalSignInOnly` is set too, `app.ErrKeyIssuer`: no
password, reset or recovery here may stand beside keys a person's account elsewhere answers for).
It recognises its own credentials (`Claim`), compares one with the hash this server holds for its
selector in constant time (`Verify`) and hears each use (`Used`); its methods never block.

**Recognising one.** Every transport reads the bearer in one place, `service.Bearer`: exactly one
`Authorization` value, `Bearer` in any case, one space, at most 4096 bytes, returned **as
presented, never trimmed**. `Service.Authenticate` and `AuthenticateTool` take it and ask the
issuer first: a credential it claims is checked against the keys it made and never reaches this
server's own keys or sessions; any other is trimmed and goes on as before (a dot: an own key,
Argon2id; none: a session, SHA-256). A credential of a session token's shape (43 base64url
characters, `auth.IsSessionToken`) is never offered to the issuer, so a session that happens to
begin like one of its keys stays a session. An issued credential costs one indexed read and the
issuer's comparison, never Argon2id; a selector that matches nothing asks the address's
unknown-key gate first, then compares against nothing all the same.

**One answer for every refusal.** An unknown or malformed credential, a wrong secret, a key
revoked, past its expiry **by this server's clock**, held here (`issued_key_stops`) or refused by
the edition (`app.Options.IssuedKeysRefused`) is `401` "invalid or expired api key". A header
`Bearer` refuses (a tab for the space, two headers, no scheme) answers that same body when any of
its values carries a credential the issuer claims (`Service.BearerRefused`); one with no such value
keeps the transport's own message. Only once the secret matched does the issuer hear the use,
accepted or refused (revoked, expired, held); a wrong secret counts for no key. The rate limit
charges an issued key's failures to `key:<selector>` (`Service.CredentialSubject`), as an own
key's to its prefix, and gives them back when the key proves.

**What it is once authenticated.** A workspace key's principal (`auth.Principal.Issuer` set,
`KeyPrefix` its selector, the `write` scope, its creator's `usr_…` in `CreatedBy`), so every rule
above holds for it, in REST and MCP alike, written once. And, whatever the edition says:

- it reaches personal workspaces alone (as `KeysInPersonalWorkspaceOnly` does for every key): a
  team's mailbox, one a database holds included, is listed nowhere and refused by name (`403`);
- it reads and acts, `act` only beside `read` (0012's checks); it never holds `send` (the schema
  refuses a `send` flag at the `write` scope) and never sends;
- it acts only while its creator allows actions at the current revision, whatever
  `MAIL_KEYS_ACT_UNDER_CREATOR_CONSENT` says;
- it is never a reader, passes no `read`, reaches no member, key, consent, sync switch, pause,
  removal or recovery route, and is asked no freshness question;
- it never records a use (`last_used_at` stays 0: no time of use is kept); the action log names it
  `key:<selector>`;
- its terms were judged once, when it was stored, so `Authenticate`'s check of an own key's agreed
  terms is not asked of it.

A use refused on a mailbox is told to the issuer from the one place it is decided (`no_flag`,
`creator_consent`, `not_offered`; `service.UseRefusals`), with the mailbox and the use, and only
for a live mailbox of the key's own workspace: an id of anywhere else, or a made-up one, is
answered `not_found` and told to nobody.

**Only its issuer changes it.** The own-key listings and counts read `issuer = ''` (the workspace's
keys, a person's, the operator's `/v1/apikeys`, the access directory, the 20-key limit, a personal
workspace's replacement); revoking one in its workspace, as its creator's or as the operator's,
setting or taking what it holds and listing its sends answer `not_found` for an issued key. A
person's deletion leaves it alone until their personal workspace goes, and it goes with it.

**Own keys withdrawn.** An edition whose keys their issuer makes sets
`app.Options.KeysIssuedElsewhere` (`serve` never does): creating a key of this server's own
(`POST /v1/workspaces/{id}/apikeys`, `POST /v1/me/apikeys`) and raising what one holds answer
`403` "this server's API keys are made by their issuer; none is created or given more here",
before anything else is asked, the freshness hook included; listing, revoking and taking away
stay. An own key outside the operator workspace is refused as invalid, should a restored database
hold one live, and the daemon revokes every live one at start, before anything listens
(`Service.RevokeOwnWorkspaceKeys`, `stop_reason = 'manual'`), logging `workspace keys revoked: this
edition takes keys from their issuer` with `revoked`, `unexpired` and `at`; every later start
revokes none. The operator's keys are kept.

#### Applying the issuer's records

The extension reads its issuer's feed of key records and hands each page to
`Service.ApplyIssuedKeys` (no principal, no transport): the page's records and its cursor in **one
write**, a compare and set on the directory's generation and reset and on the feed's cursor
(`directory_keys`, made at the directory's reset by the first page when missing; conflict,
`ErrDirectoryMoved`, for a page read before a reset or behind the feed; `ErrNotKeyIssuer` for
another issuer). A crash re-applies nothing and loses nothing; a page sent again changes nothing
(a record applies only above the version held). Open streams, long polls and downloads check
their caller again once it committed (below).

**No record fails its page.** Each record applies inside a savepoint of its own. One the schema
refuses (any constraint, `store.IsConstraint`) applies again as a **partial** record; one that is
still refused gets the operator's stop on the key it names (`issued_key_stops`, `operator`),
logged at error (`issued key record not applied`, the key's id and workspace) and counted in
`IssuedKeysApplied.Faults`; the feed moves on. Any other failure (the database, the context) fails
the whole page, which the extension tries again. A record is partial when the extension says so
(it did not decode, or failed its issuer's checks) or when this server finds it not usable whole
(a member out of its bounds, no version or creation, a grant without its mailbox, use, giver or
time, one listed twice, act without read on its mailbox). Of a partial record only what narrows
applies: its revocation, an earlier expiry, and every grant it no longer lists; each grant it
lists that is not held already is refused (`invalid`), and one whose giver or moment no row can
hold (a subject over 255 bytes, no moment) is refused with no row, as one it no longer lists, so
that such a record narrows rather than stopping its key.

**Times as the issuer means them.** A revocation is the record's own (its presence, never a
time's value) at its own moment, now when later or unknown; an expiry is floored to the second,
and a zero one is the earliest: now, so the key ends at once. Neither is ever written 0, which an
own key reads as live and as never expiring (the schema refuses both for an issued key).

**Per record, in this order:**

1. **A selector forgotten** (`issued_key_ends`) is never stored again, whatever its record says.
   While a reset's pass is open, what is left of it is owed when narrower than the record (below);
   otherwise the grants of a record still live by this server's clock are refused,
   `mailbox_unknown` when its workspace is not held here, else `not_offered`, so its issuer drops
   what will never apply.
2. **A key never held that arrives ended** (revoked, or past its expiry by this server's clock)
   leaves only its stub — its selector, `revoked` or `expired`, its end, until its creation and a
   year — and never its record; nothing at all when its selector or creation did not decode, its
   creation is in the future or that year is over. What was owed of it goes (the refusals of a key
   never stored, `prefix = ''`).
3. **Not storable**: a workspace this server does not hold from the directory's source (every
   grant refused `mailbox_unknown`), a team (`not_offered`; `team_withheld` where teams are
   withheld), a creator who is not that personal workspace's person (`not_offered`), or a partial
   record of a key never held (`invalid`): nothing is stored, and the refusals are owed.
4. **The creator's belt**, at every storing and update, before any grant is judged: a key created
   before the moment the directory last revoked its creator's credentials is revoked
   `account_recovered`, before the moment it last disabled them `creator_suspended`, compared at
   microseconds with no margin. The directory's marks only rise, so whichever arrives first, the
   record or the document, the other meets it. A creator **stopped here** (disabled on this
   server, or suspended while the directory's last document says they are active) gives the key
   the `creator` stop in the same write.
5. **Stored or updated**, matched by its id at the issuer, else its selector: its selector, hash,
   workspace, creator and creation never change (a record that says otherwise applies as partial);
   a whole record applies only above the version held, any after a reset; the expiry is the
   earlier of the held one and the record's; the revocation is written once, with the reason the
   extension maps (an unknown one is `manual`), and ends the key, its waiting grants and the
   refusals owed of it gone; its terms are **judged once**, at its first storing: the key terms
   revision this server accepts now (`MAIL_CONSENT_VERSION_KEYS`), or every grant of the key is
   refused `terms_not_current` for its life (none named is not current).
6. **Grants**, for a live key. A grant listed as it was (the same use, giver and moment) keeps its
   state and is **never judged again**, but one still waiting; every row the record no longer
   lists goes (held, waiting and refused alike), but a `removed` tombstone, which stays while its
   mailbox does. A new grant is judged, in this order: the key's terms; a use offered (never
   `send`: `not_offered`); a live mailbox of the key's workspace (`mailbox_unknown`); while a
   reset's pass is open, a grant given before what this server trusted of the previous generation
   becomes a `removed` tombstone (cause `reset`), never judged; then **read** by its giver: one who
   signs in nobody here, or does not read the mailbox here now by the one reader rule, is refused
   (`giver_not_reader`); one the directory has said nothing of since its last reset, or on a key
   not listed since then, **waits**. **Act** follows read on its mailbox: held beside read held,
   waiting beside read waiting, refused or removed with read's cause, refused (`invalid`) with no
   read listed. What the key holds (`key_access`, the giver's `usr_…` as who gave it) follows the
   grants held, a row with no flag left deleted: **read leaving takes act with it, in the same
   statement, by every path**. Every refusal decided is owed at the record's version, never at 0.

**Waiting grants are judged in the giver's document's own write.** Applying a person's document
(`ApplyDirectoryDocument`, step 12) judges every grant they gave that was waiting, on keys listed
since the last reset and live, with the act beside each, and owes each refusal at the key's
version; the same write revokes the keys they created before the directory's marks (the belt).

#### A reset, its pass, and what is owed

A reset of the directory (`ResetDirectory`) starts its keys again **in the same transaction**: the
feed from 0 under the new reset, what it trusted kept as the highest it ever trusted (never
lowered by a second reset before the pass ended), the pass open; every key and grant waiting to be
listed again (version 0); every refusal owed dropped (it names versions the new generation never
issued). Nothing else changes — revocations, expiries, grants held and waiting, tombstones, stops —
so a reset **never widens** a key. During the pass, each record lists its key again and applies as
above, and a key held narrower than listed is owed once, merged (`issued_key_tell`, `held`):
revoked when it is revoked here; the earlier expiry; the grants it lists that this server keeps off
(refused or removed before, or an old grant made a tombstone). What is owed as kept off follows
every later write of the key's grants until the issuer takes it: a grant given again since (held or
waiting now), or no longer listed, leaves it, and the row goes once it says nothing narrower, so
the issuer is never told to remove a grant this server holds. A stub is owed as what it says: a
revoked one as a revocation, an expired one (or one held here) as its end, never a revocation. The
pass's last page revokes every key it did not list (`manual`, ended `unlisted`), owing nothing of
them; a key a record of the pass named, stopped because that record could not be applied, was
listed, and is never revoked for it.

`Service.IssuedKeysReport` reads, in one read, what the extension acknowledges with: the
generation, reset and cursor, when the last page applied, whether the pass is open, the refusals
owed, the grants waiting (of keys listed since the reset), this server's own stops of live keys,
one per key and cause, the first stopped first (`operator`, `creator`, and `withdrawn` for every
live key where the edition refuses them, in place of the operator's hold, which it stands over), and
the keys held narrower, each list at most 1000 with a flag for more. `Service.IssuedKeysTold` forgets
what the issuer accepted. Uses are counted by the extension (`KeyIssuer.Used`) and recorded per day
(`RecordIssuedKeyUses`: the last day accepted, never a time, and refusals added to the day's
count), read back absolute (`IssuedKeyUsage`) and marked reported (`IssuedKeyUsesReported`).
`AccessSnapshot` and `WorkspaceReport` list, on each mailbox, the live issued keys holding a flag on
it (`SnapshotMailbox.Keys`: id, flags, reads by the flag), a key stopped here included, never among
its people.

#### This server's own stops

| Event | This server's own keys | Issued keys |
|---|---|---|
| A document raises the creator's disable | revoked, every one | revoked, only those created before it (microseconds, no margin), `creator_suspended` |
| A document raises the creator's credentials' revocation | revoked before it and `CredentialsMargin` | revoked before it, no margin, `account_recovered` |
| The creator disabled here | revoked `creator_disabled` | **held**: the `creator` stop, never revoked here, lifted by nothing here |
| The creator suspended outside the directory's documents (`SuspendPerson`) | revoked | the `creator` stop, which their resume lifts |
| The creator deleted or forgotten | revoked, kept without their name | gone with their personal workspace, its stub left (`revoked` for a key still live) |
| The operator's hold (`PUT /v1/issued-keys/{selector}/hold`) | — | the `operator` stop, which only the release lifts |
| The edition refuses issued keys (`IssuedKeysRefused`) | — | every one refused, reported `withdrawn` (an operator's hold too, said again once the edition takes keys), stored nowhere |

Each stop is a row of its own (`issued_key_stops`): a key with any is refused at authentication and
before every answer, and each lift deletes only its own, so a key held by the operator whose creator
is then disabled here stays refused after the release. A local reset or recovery cannot exist beside
issued keys (`app.Options.KeyIssuer` needs `ExternalSignInOnly`). **The operator's hold**, by
selector, for a key that leaked: `PUT` and `DELETE /v1/issued-keys/{selector}/hold`
(`Service.HoldIssuedKey`, `ReleaseIssuedKey`; `mailserver apikey hold|release SELECTOR`), an
unrestricted instance admin key only, outside `MAIL_ADMIN_API`; a selector this server holds no
live key under is `not_found`. An extension whose record could not be applied even narrowed stops
the key the same way (`Service.StopIssuedKey`, by its id or selector).

#### What is kept, and for how long

- An issued key's **full record** (its row, hash, workspace, creator, creation and expiry, terms,
  id and version, grants with their givers, stops, last day of use, refusals counted) until **30
  days after it ended** — its own revocation or expiry, never when this server heard of it, or the
  end of the pass that did not list it — and never past its creator's account (it goes with their
  personal workspace). A record that arrives with an end already 30 days past is never stored in
  full: a key held loses its record in that write.
- **What is left of it** (`issued_key_ends`: selector, how it ended, when) until **a year after its
  creation**, never refilled by a record sent again.
- **What is owed** to the issuer until it accepts it, **30 days** at most, and never past the key's
  end (refusals) or its row.
- **Refused uses** per day for **30 days**, a day older than yesterday sooner once a report carried
  it.
- Never its name, a reading key, or a time of use.

A key ends at the **earliest** of what ends it: a revocation heard after its expiry was recorded,
or after this server's own revocation (the belt), lowers its end to the revocation's moment, and a
revocation after an expiry it passed first ends it at the expiry. Refusals owed of it go at its
end and with its row whether they were owed under its selector or, before it was stored here, by
its id at the issuer.

`Service.EndExpiredIssuedKeys` records each key's end at its expiry (marking its workspace for the
extension's report, and waking what holds a request open) and answers the next one, which an
extension can wait for;
`Service.SweepIssuedKeys` deletes, one key per write, a failure logged and the next one tried. The
daemon's hourly housekeeping runs both, at start too.

#### Streams and downloads close within a second

`Service.AccessChanged` is closed at every commit that may have given or taken access from anyone
(a record applied, a hold, a disable, a flag taken, a key ended at its expiry). An event stream
checks its caller at once then, beside every batch and ping; a long poll (`GET /v1/events/wait`)
too, answering `401` when its credential stopped; and a download (a raw message or an attachment,
sent from its spooled copy) asks its `Download.Still` (the credential again, and read on the
mailbox) before its first byte and between two chunks, and is refused, or cut off and never ended
as a whole file, when the caller may no longer read it. Each takes the channel **before** it
checks its caller, never after, so a commit is either seen by the check or closes the channel it
waits on: what changed while the mail server was read, or between two checks, is never missed. A
message's body, and an attachment handed back whole, are checked for read on the mailbox once the
mail server was read, before anything of them is answered. So a key revoked, held, expired or
losing read stops within a second of the write, for sessions and own keys alike.

## Choosing the workspace in a request

There is no "current workspace" on the server for a session, which reaches the person's mailboxes
in every workspace they belong to; a workspace key belongs to its workspace and reaches only what it
holds there. Instead:

- Every mailbox-bearing answer carries `workspace_id` (accounts, storage).
- `GET /v1/accounts`, `GET /v1/messages`, `GET /v1/me/storage`, `GET /v1/events` and
  `GET /v1/events/wait` accept `?workspace=ID`, which narrows them to that workspace's mailboxes. A
  workspace the caller is not an active member of is `404` (for a key, any workspace but its own,
  or for a carried-over key one it holds no mailbox in); with `account` as well, the account must
  be in that workspace.
- The console keeps the current workspace itself (per tab, remembered in local storage for the
  person signed in) and passes `?workspace=` so a view never fetches another workspace's data
  ([`console.md`](console.md), "Workspaces in the console's core").

## Events

The event gate (`internal/service/events.go`) today remembers per account whether the caller may
see it, assuming that never changes. With grants it does:

- The service keeps an **access epoch**, a counter it advances after every commit that can give or
  take `read` from someone: a grant set or revoked, a membership disabled, enabled again or
  removed, a mailbox linked or removed, a person disabled, deleted, suspended or resumed, a team
  closed or reopened, a recovery or a reset (which stop the person's keys), a key created, given or
  taken a mailbox, or revoked. A role never gives `read`, so a role change
  moves nothing a stream carries; an owner's or an admin's stream carries a team mailbox's events
  only while they hold `read` on it. Switching a team mailbox's sync off deletes its events with
  its index; nothing journals the switch itself. Pausing a mailbox's sync deletes nothing and
  publishes nothing; its message events stop until it is resumed. One daemon writes the database (the lock),
  so a counter in memory sees every change; the `--bootstrap` commands run with the daemon stopped.
- Each subscription keeps the set of mailboxes the caller can read and the epoch it read it at.
  Before deciding on an event, if the epoch moved, it reads the set again (one query). Events are
  decided at delivery with current access: a mailbox's events stop the moment its revocation
  commits, and resuming from an old cursor never yields events of a mailbox the caller cannot read
  now. A new grant brings that mailbox's journal from the cursor on, which is history the index
  already shows them.
- **SSE.** Before each batch and at each ping (15 s) the handler asks the stream to check the
  credential, as now, **and** access. When a mailbox leaves the set the stream writes
  `event: access` with `{"account_id": "…", "read": false}`, and `"read": true` when one joins;
  like `lagged`, it has no `id`, since it is not a journal entry. A stream ends with `event: error`
  and `{"code": "not_found", …}` only when its filter can match nothing again: every mailbox named
  by `?account=`, or every mailbox of a restricted instance key, is gone, or the caller is no longer an
  active member of the workspace `?workspace=` named. Do not reconnect with the same filter then. A
  stream of everything the caller may read stays open however little that is — none since the last
  grant was revoked, or none yet — because one opened now would be the same: a mailbox granted or
  linked later appears on it without reconnecting.
- **Notices.** A person's stream also says, at the same moments, when they were given a notice
  since it last looked (`Stream.NewNotices`, which reads their notices again only when the service's
  notice epoch moved): `event: notice`, with no `id` and `{}` for data, after any `access` it
  writes, and even on a stream that ends then, since the notice says why it lost a mailbox. The
  console reads them with `GET /v1/me/notices`. What the person had when the stream opened is never
  announced, and a key has none ([Removed mailboxes](#removed-mailboxes)).
- **`send.finished`** is not the mailbox's but one sender's record (see
  [conflict 10](#conflicts-and-resolutions)): its payload names the sender — `user_id` for a
  person, `sent_by` (`key:<prefix>`) for a key — and it goes only to whoever may read that record
  with `GET /v1/sends/{key}`: the person who sent it, with the `send` flag on the mailbox at
  delivery, `read` or not; a workspace key's send, to that key while it may send from the mailbox;
  an instance key's send, to the instance keys with the `send` scope. A member who reads a shared mailbox never hears
  of another member's sends, and a member who may send without reading hears of their own, on a
  stream without `?account=` (which names mailboxes the caller reads).
- **Long poll.** The same gate: events of a mailbox lost during the wait are left out, and
  `?account=` naming a mailbox the caller does not see is `404`, and one they see without `read`
  is `403`, when the call starts.
- **MCP.** `wait_for_new_mail` uses the same service method. Subscribing to an inbox needs `read`
  on it (`service.MayFollow`): a mailbox the key does not see is `resource not found`, one it sees
  without `read` is refused. After every wait the watcher asks again for each inbox subscribed to,
  so one the key can no longer read stops being notified, also when a lagged wait would mark every
  inbox as changed, and is dropped from the watcher; subscribing again is refused the same way.

The transport stays thin: the stream reports why it ended through a service error the handler
renders, as it renders a credential failure today.

## Storage

`GET /v1/me/storage` answers for the live mailboxes the caller can **read**, and for the removed
ones they list on the removed mailboxes' own paths, until each is deleted for good:

```jsonc
{
  "rule_version": 1,
  "mailboxes": [{"account_id": "acc_…", "workspace_id": "wsp_…", "email": "…", "removed": false,
                 "messages": 2, "bytes": 1037, "provider_bytes": 8642}],
  "workspaces": [{"workspace_id": "wsp_…", "mailboxes": 1, "messages": 2, "bytes": 1037, "provider_bytes": 8642}],
  "total": {"messages": 2, "bytes": 1037, "provider_bytes": 8642},
  "database_bytes": 1048576            // the operator only
}
```

`bytes` is what the database holds for a mailbox under usage rule 1 (`rule_version`): its live
messages' rows, their parts, its folders and its open drafts, each value counted by its bytes, a
message in several folders once in each; `provider_bytes` sums the same copies' sizes as the mail
server reports them ([`console.md`](console.md#storage) has the rule whole). `workspaces` sums the
mailboxes listed per workspace, never one the caller cannot read or list removed, so it is not a
workspace's whole usage. An instance key answers for the operator workspace (the operator for its
removed mailboxes too), a workspace key for the mailboxes it reads, never removed ones; a person
signed in for the mailboxes they read, and the removed ones of their personal workspace and of the
open teams they own. `database_bytes` is the operator's alone.

## REST

New routes. A session is a person signed in; "operator" is an unrestricted instance admin key.

| Route | Who | What |
|---|---|---|
| `GET /v1/workspaces` | read | `[Workspace]`: a person's active memberships; an instance key the operator workspace; the operator every workspace; a closed team with its `closed_at`; a team marked `withheld` in an edition that withholds teams |
| `POST /v1/workspaces` | session; operator | `{name}` (the operator adds `owner_email`) → `Workspace` (201), a team, `local` source only |
| `PATCH /v1/workspaces/{id}` | team owner or admin; operator | `{name}` → `Workspace` |
| `POST /v1/workspaces/{id}/close` | operator, a local team only | `Workspace`, with `closed_at`: nothing in the team is used until it reopens; closing a closed team changes nothing |
| `POST /v1/workspaces/{id}/reopen` | operator, a local team only | `Workspace`, as it was before it closed |
| `GET /v1/workspaces/{id}/members` | owner or admin; operator (a member: `403`) | `[Member]` |
| `PATCH /v1/workspaces/{id}/members/{user_id}` | see the table; operator | `{role?, status?}` → `Member` |
| `DELETE /v1/workspaces/{id}/members/{user_id}` | see the table (an owner themselves while another owner remains); operator | `204` |
| `GET /v1/workspaces/{id}/invites` | owner or admin; operator | `[Invite]`, pending only |
| `POST /v1/workspaces/{id}/invites` | owner or admin; operator | `{email, role}` → `Invite` with its `url` (201) |
| `DELETE /v1/workspaces/{id}/invites/{invite_id}` | owner or admin; operator | `204`; the unused invite is deleted |
| `POST /v1/auth/invites/accept` | session | `{invite}` → `Workspace`: joins with the invite's role |
| `GET /v1/workspaces/{id}/access` | owner or admin; operator (a member: `403`) | `[MailboxAccess]`, every mailbox of the workspace |
| `PUT /v1/accounts/{id}/access/{user_id}` | see [the grant rules](#who-may-change-a-grant), an owner's only by an owner (platform decision 0060); session; operator for `manage` | `{read, act, send, manage, grant?, public_key?}`, all four flags required, not all false → `Grant`; `grant` with `read` given on a mailbox that has a key to a person with an account key, beside the `public_key` it was sealed to, which must be theirs now |
| `DELETE /v1/accounts/{id}/access/{user_id}?flags=` | owner or admin, their own flags included, an owner's only by an owner (0060); operator | `204`; `flags` (comma-separated `read`, `act`, `send`, `manage`) names what goes, every flag without it; taking `read` deletes the person's grants on the mailbox; on a removed team mailbox, its team's active owners alone, its last kept reader keeping read (`409`) |
| `GET /v1/accounts/{id}/mailbox-key` | session holding `read` on it (a person who sees only its card: `403`) | `MailboxKeyState`: the key pair, the caller's own grant, and whom they may seal to or who may seal to them |
| `POST /v1/accounts/{id}/mailbox-key` | session reading it by the flag, with an account key; fresh step-up | `{public_key, namespace, grants: [{user_id, grant, public_key}]}` → `MailboxKeyPair` (201), the first key of a mailbox without one; each grant names the account key it was sealed to, which must be its person's now |
| `PUT /v1/accounts/{id}/mailbox-key` | session, the personal mailbox's person; fresh step-up | `{epoch, public_key, grant}` → `MailboxKeyPair`, the next key; older grants deleted |
| `PUT /v1/accounts/{id}/grants/{user_id}` | session reading it; fresh step-up | `{epoch, grant, public_key}` → `SealedGrant`: the key, to a member who holds `read` without it, sealed to the account key `public_key` names, which must be theirs now |
| `GET /v1/workspaces/{id}/apikeys` | owner or admin, signed in | `[WorkspaceKey]`: every key of the workspace and the carried-over keys holding one of its mailboxes, revoked and expired ones too, live first |
| `POST /v1/workspaces/{id}/apikeys` | owner or admin, signed in | `{name, scope, ttl_days, terms_version, mailboxes: [{account_id, read, act, send}]}` → `{key, …WorkspaceKey}` (201), the secret shown once |
| `DELETE /v1/workspaces/{id}/apikeys/{prefix}` | owner or admin, signed in | `204`; a carried-over key loses the workspace's mailboxes instead |
| `PUT /v1/workspaces/{id}/apikeys/{prefix}/accounts/{account_id}` | owner or admin, signed in; `read` only from one who reads the mailbox | `{read, act, send}`, all three required, not all false → `KeyMailbox` |
| `DELETE /v1/workspaces/{id}/apikeys/{prefix}/accounts/{account_id}` | owner or admin, signed in | `204`: the mailbox is out of the key |
| `GET /v1/workspaces/{id}/apikeys/{prefix}/sends` | owner or admin, signed in | `[SendStatus]`, the key's sends from the workspace's mailboxes, newest first (at most 200) |
| `GET /v1/workspaces/{id}/removed-mailboxes` | a personal workspace's person, a team's active owners, signed in (an admin or a member: `403`); the operator, any workspace's | `[RemovedMailbox]`, the oldest removal first |
| `POST /v1/accounts/{id}/recover` | its owners, as above; the operator, an operator mailbox only (a person's or a team's: `403`) | `Account`, live again, `sync.paused` until someone who may resumes it (off where its consent is off; `sync.held` where the operator's turn-off holds a personal one); `409` past its 30 days, in a closed team, or for a team mailbox nobody who could read it is left to read; `404` for everyone else |
| `POST /v1/accounts/{id}/purge` | its owners, as above; the operator, any workspace's | `{confirm}`, the id repeated, or `400` and nothing deleted → `204` (150 s): deleted for good; a live mailbox `409` |
| `POST /v1/accounts/{id}/sync/stop` | the operator, any workspace's mailbox, live or removed (anyone else: `403`) | no body → `AccountSync` (150 s): its sync turned off and its index deleted, its readers told, its pause ended; a personal mailbox `held` until its person turns it on, a team's consent withdrawn ([Consents](#consents)) |
| `PUT /v1/issued-keys/{selector}/hold` | the operator (anyone else: `403`) | no body → `204`: a key an extension's issuer made held here until released ([Keys an issuer makes](#keys-an-issuer-makes)); a selector this server holds no live key under: `404` |
| `DELETE /v1/issued-keys/{selector}/hold` | the operator (anyone else: `403`) | `204`: the operator's hold lifted, and nothing else |
| `POST /v1/accounts/{id}/sync/pause` | a personal mailbox's person, a team's owners and admins, signed in; the operator for an operator mailbox | no body → `AccountSync` (`paused`, `paused_since`); `409` held or consent off; `403` where the edition does not offer the pause ([Pausing a mailbox's sync](#pausing-a-mailboxs-sync)) |
| `POST /v1/accounts/{id}/sync/resume` | the same people, in every edition | `{"version"}` for a team mailbox (the current sync text, recorded as the team's agreement; `400` otherwise; `409` nobody reads it), no body otherwise → `AccountSync` |
| `GET /v1/me/notices` | session (a key: `403`) | `[PersonNotice]`, the newest first |
| `DELETE /v1/me/notices/{id}` | session | `204`; one the person does not have, `404` |
| `GET /v1/me/apikeys` | session | `[WorkspaceKey]`: the keys the person created, in every workspace |
| `DELETE /v1/me/apikeys/{prefix}` | session | `204`: revokes a key the person created |
| `POST /v1/me/apikeys` | session | `400`: keys are created in a workspace |

Gone: `POST /v1/accounts/{id}/take-over` (`404`; see [Taking over a link](#taking-over-a-link)).

Changed routes:

| Route | Change |
|---|---|
| `POST /v1/accounts` | optional `workspace_id`; who may link where, as [above](#mailboxes); into a team, optional `sync_consent_version` (the current sync text: the team's consent, given with the link); from a person, `public_key`, `namespace` and `grant` (the mailbox's first key, phase 3), with a fresh step-up |
| `PUT /v1/accounts/{id}/access/{user_id}` | optional `grant` and `public_key`: required together with `read` given on a mailbox that has a key to a person with an account key, refused otherwise; `public_key` is the key the grant was sealed to, `conflict` unless it is the person's now (phase 3) |
| `GET /v1/accounts`, `GET /v1/accounts/{id}`, `GET /v1/accounts/{id}/sync` | a team's owners and admins see the card of each of its mailboxes |
| `GET /v1/accounts`, `GET /v1/messages`, `GET /v1/me/storage`, `GET /v1/events`, `GET /v1/events/wait` | optional `?workspace=` |
| `DELETE /v1/accounts/{id}?confirm=<id>` | the id repeated, or `400` and nothing removed; a team's owners (an admin, their own link that never connected), a personal mailbox's person, the operator for its own; kept 30 days, or deleted at once when it never connected; answers `Removal` (`200`, `204` before 0020) |
| `POST /v1/accounts/{id}/oauth/start`, `POST /v1/accounts/oauth/callback` | manage (callback: the flow is still only its starter's); the callback is also a link at the provider's return, with the mailbox's first key, `public_key`, `namespace` and `grant` |
| `POST /v1/accounts/oauth/links`, `GET /v1/accounts/oauth/links/{id}` | new: a link at the provider, who may link where as [above](#mailboxes), read only by its starter |
| `PATCH /v1/accounts/{id}` | new: `{display_name}` → `Account`, renaming a live mailbox, by whoever manages it, under the one name rule ([above](#mailboxes)) |
| `PUT /v1/accounts/{id}/sync` | `{enabled, version}`: a team mailbox's consent, from its owners and admins signed in (on: `version` the current sync text; off: deletes its index for everyone); an operator mailbox's switch, from the operator, with no `version`; on never ends a pause; for a personal mailbox, `{"enabled": true}` from its person, which only lifts the operator's hold, and `400` otherwise; a removed team mailbox's owners turn it off, and a removed personal mailbox's person, `{"enabled": false}`, deleting the index it kept and keeping their consent (`409` for one recovered since, nothing turned off); `{"enabled": false, "removed_only": true}` reaches only a removed mailbox's kept index, `409` for one recovered since, nothing turned off; `409` to turn on a team mailbox nobody can read. Answers `AccountSync`, with `held` and `held_since` while the operator's turn-off holds it, and `paused` and `paused_since` while it is paused |
| `POST /v1/auth/signup` | redeems an instance invite, or a team invite the operator or an instance owner made; the first sign-up is no owner unless its invite says so |
| `POST /v1/users/disable`, `POST /v1/users/delete` | also an instance owner's session; the team protections (last owner, last reader of a team that outlives them, a consent still bound to them that someone else reads); `team_syncs_stopped` lists the team mailboxes a closure stopped |
| `GET /v1/sends/{key}?account=` | only the caller's own sends ([conflict 10](#conflicts-and-resolutions)); a key's are that key's |
| `POST /v1/messages/send` | a workspace key holding `send`, with the `send` scope, where keys may send |
| `GET /v1/workspaces/{id}/access` | each mailbox lists its live keys (`keys`) |
| `GET /v1/apikeys` (operator) | each key names its `workspace_id`; a workspace key's `account_ids` are the mailboxes it holds |

Shapes:

```jsonc
// Workspace
{"id": "wsp_0a1b2c3d4e5f6a7b", "kind": "team", "source": "local", "name": "Support",
 "role": "admin", "status": "active", "created_at": 1790000000}
// the operator's listing has no role or status, and adds "members" and "mailboxes" counts;
// a closed team adds "closed_at", when it closed; in an edition that withholds teams, every team
// adds "withheld": true

// Member ("person_disabled": true only for a person switched off on the instance, disabled here or
// suspended; "person_suspended": true only for a suspended one; last_reader_of
// lists the team mailboxes they alone read, a removed one they alone would read once recovered
// included until it is deleted for good, always present; seal_id and public_key are what a
// grant to them is bound by and sealed to, public_key absent until they enrol)
{"user_id": "usr_…", "email": "bea@example.org", "name": "Bea Lima", "role": "member",
 "status": "active", "last_owner": false, "last_reader_of": ["acc_…"],
 "seal_id": "b8cbc8a8-0c90-48ac-9233-fbdace9d7bf4", "public_key": "…", "joined_at": 1790000000}

// MailboxAccess, whose grants are each a Grant. linked_by is attribution only (absent once that
// person is deleted); readers counts who reads it now, by the one rule; no_reader marks a team
// mailbox nobody can read; epoch is its key's current one (absent without a key); sync is the
// mailbox's own consent (absent for a personal mailbox): migrated marks one the upgrade copied
// from its linker and nobody confirmed yet, current whether version is the revision asked for
// now. A grant's sealed says its person holds the key at the current epoch.
{"account_id": "acc_…", "email": "support@example.org", "provider": "gmail", "state": "active",
 "linked_by": "usr_…", "readers": 2, "no_reader": false, "epoch": 1,
 "sync": {"enabled": true, "enabled_at": 1790000000, "enabled_by": "usr_…",
          "version": "2026-10-open-sync-4", "current": true},
 "grants": [{"account_id": "acc_…", "user_id": "usr_…", "read": true, "act": true, "send": true,
             "manage": false, "granted_by": "migration", "updated_at": 1790000000, "sealed": true}]}
// a Grant's manage is the stored flag, which only a member holds; owners and admins manage by
// their role, which the members list says

// MailboxAccess.keys: the live keys holding something on the mailbox
{"prefix": "0a1b2c3d", "name": "Support bot", "scope": "write", "read": true, "act": true,
 "send": false, "created_by": "usr_…", "granted_by": "usr_…", "updated_at": 1790000000}
// "carried_over": true for a key 0012 carried over

// WorkspaceKey (the secret is never here; created_by absent once that person is deleted; origin
// "person" or "person-all" for a person's key 0012 moved into its workspace; carried_over and
// other_workspaces for one it carried over; sends: the key can send at all, its scope and the
// server allowing; a revoked key adds revoked_at and stop_reason, why it stopped, absent on a key
// revoked before 0017)
{"prefix": "0a1b2c3d", "name": "Claude Code", "scope": "read", "workspace_id": "wsp_…",
 "mailboxes": [{"account_id": "acc_…", "workspace_id": "wsp_…", "read": true, "act": false,
                "send": false, "granted_by": "usr_…", "updated_at": 1790000000}],
 "created_by": "usr_…", "created_at": 1790000000, "expires_at": 1797776000,
 "last_used_at": 1790003600, "live": true, "terms_version": "2026-10-open-api-keys-3",
 "sends": false}

// MailboxKeyPair: a mailbox's key at one epoch, as Account.mailbox_key, a first key and a new key
// answer it
{"epoch": 1, "public_key": "…", "namespace": "9d035f2b-81d0-420e-90e2-bb16e950497b"}

// MailboxKeyState (GET /v1/accounts/{id}/mailbox-key): for a reader, the key pair, their grant and
// who waits; for a member waiting, the key pair and who may supply it (suppliers: user_id, email,
// name); on a mailbox without a key, keyless_readers, whom its first key is sealed to
{"epoch": 1, "public_key": "…", "namespace": "9d035f2b-…", "grant": "TUwBAQEAAQ…",
 "waiting": [{"user_id": "usr_…", "email": "carol@example.org", "name": "", "seal_id": "…",
              "public_key": "…"}],
 "suppliers": [], "keyless_readers": []}

// SealedGrant (PUT /v1/accounts/{id}/grants/{user_id})
{"account_id": "acc_…", "user_id": "usr_…", "epoch": 1, "grant": "TUwBAQEAAQ…",
 "granted_by": "usr_…", "created_at": 1790000000}

// Removal (DELETE /v1/accounts/{id}): purge_after, until when it is kept and recovered, absent
// when purged, a link that never connected deleted at once
{"account_id": "acc_…", "purged": false, "purge_after": 1792592000}

// RemovedMailbox (removed_by "usr_…", "key:<prefix>" or "cli", absent once that person is deleted;
// index_kept, an index a recovery catches up from, false once its sync was turned off; readers,
// who would read it again once recovered: a team mailbox with none is deleted and linked again)
{"id": "acc_…", "workspace_id": "wsp_…", "email": "billing@example.org", "provider": "imap",
 "removed_at": 1790000000, "removed_by": "usr_…", "purge_after": 1792592000,
 "index_kept": true, "readers": 2}

// PersonNotice (kind "removed" or "sync_off"; state where the mailbox stands now, "removed",
// "deleted" or "live"; mailbox its address while it is kept, its masked hint once deleted;
// workspace_name absent for a personal workspace and once the team is gone; recoverable_until only
// while it is removed)
{"id": "mbe_…", "kind": "removed", "workspace_id": "wsp_…", "workspace_name": "Support",
 "account_id": "acc_…", "mailbox": "billing@example.org", "at": 1790000000, "state": "removed",
 "recoverable_until": 1792592000}

// TeamInvite (role is the role in the team; url only in the answer that creates it). An instance
// invite keeps the shape POST /v1/users/invites always answered: {email, role, url, expires_at}.
{"id": "inv_…", "email": "bea@example.org", "workspace_id": "wsp_…", "role": "member",
 "url": "https://…/#invite=…&email=…", "created_by": "usr_…", "created_at": 1790000000,
 "expires_at": 1790604800}
```

`Account` gains (and, since 0011, no longer carries `linked_by`):

```jsonc
{
  "workspace_id": "wsp_…",
  "access": {"read": true, "act": true, "send": true, "manage": true},
  "send": {"available": false, "reason": "not_granted"}
}
```

`access` is what the caller may do: their grant, with `manage` from it or from their role; for an
instance key, what its scope allows on an operator mailbox. Since 0014, `access.read` is reading
now, by the one rule; for a person signed in, `access.waiting_key` marks the flag held on a
mailbox that has a key without a grant, and `mailbox_key` is the mailbox's key pair at its current
epoch (absent without a key, and for every API key).
`send.reason` `not_owner` becomes `not_granted` (no `send` flag). The contract fixtures change only
through `go test ./internal/api -run TestTheContractFixturesMatchTheHandlers -update`, and the
console's types and `web/test/contract.spec.ts` hold them to the new fields.

## Command line

The command line stays a client of the daemon with `MAIL_ADMIN_KEY`, the operator. Addresses take
`--email -` as elsewhere. It invites nobody and sets no password, and it creates and widens nothing
of people and teams (platform decision 0065): the people commands left list, rename, close, reopen
and take away, for a database that holds people, one the open console of earlier releases made
(the README's "Moving from the open console").

```sh
mailserver workspace list
mailserver workspace rename --workspace ID --name NAME
mailserver workspace close  --workspace ID     # a local team: nothing in it is used until it reopens
mailserver workspace reopen --workspace ID
mailserver member list   --workspace ID
mailserver member remove --workspace ID --email EMAIL
mailserver access list   --workspace ID
mailserver access revoke --account ID --email EMAIL [--read] [--act] [--send] [--manage]   # none: every flag
mailserver user disable  --email EMAIL [--force] [--bootstrap]
mailserver user delete   --email EMAIL [--force] [--bootstrap]
mailserver account rename  ID NAME             # an operator mailbox's name; "" clears it
mailserver account password ID                  # an operator mailbox's new password, from a prompt or standard input
mailserver account remove  ID [--yes]           # an operator mailbox: kept 30 days, recoverable
mailserver account removed [--workspace ID]     # the operator workspace's by default; any workspace's
mailserver account recover ID                   # an operator mailbox, its sync paused until `account sync ID resume` (off, if it was off, until `account sync ID on`)
mailserver account purge   ID [--yes]           # a removed mailbox of any workspace, deleted for good
mailserver account sync    ID off [--yes]       # any workspace's mailbox, removed too: sync off, index deleted
mailserver account sync    ID pause|resume      # an operator mailbox: index kept
mailserver apikey hold     SELECTOR             # a key an extension's issuer made, refused here until released
mailserver apikey release  SELECTOR             # that hold lifted, and nothing else
```

- **Gone:** `workspace create`, `member role` and `access grant` (each the usage, exit 2), and
  `user invite` and `user password`, which answer, with no database opened and nothing asked of the
  daemon, `user invite: the command line invites nobody and resets no password: the operator acts
  with instance keys, which apikey create makes` (`user password: …` for the other). The routes
  behind the first three stay, for the operator's key (`POST /v1/workspaces` with `owner_email`,
  `PATCH /v1/workspaces/{id}/members/{user}`, `PUT /v1/accounts/{id}/access/{user}`); the
  invitation routes are refused where nobody signs in with a password
  ([`console.md`](console.md#people-and-credentials)).
- `workspace close` and `reopen` take a local team only; `workspace list` notes a closed one
  (`closed since …`). See [Closed teams](#closed-teams). `workspace rename` renames a team.
- `access list` shows each mailbox's own consent to sync and marks one nobody can read;
  `access revoke` takes flags away from a member's grant, every flag when none is named.
- `account add|list|authorize|folders|remove|sync` and `apikey` keep working, on the operator
  workspace. `account list` no longer lists people's mailboxes; `account remove` repeats the id
  (`?confirm=`). `apikey create` issues operator keys; `apikey list` lists every key with its
  workspace (`several` for a carried-over one) and, for a workspace key, the mailboxes it holds
  (`none` when it holds none); `apikey revoke` revokes any key. A workspace's keys are created by
  its owners and admins signed in, which nobody is on a self-hosted server.
- `account remove` says until when the mailbox is kept, or that one that never connected was
  deleted at once. `account removed` lists a workspace's removed mailboxes (the operator workspace's
  without `--workspace`), with who removed each, until when it is kept, whether its index is kept
  and how many people would read it again; `account recover` recovers an operator mailbox only (a
  person's or a team's is its owners' to recover, signed in), and says what its sync came
  back as: paused until `account sync ID resume`, or off until `account sync ID on`;
  `account purge` deletes a removed mailbox of any workspace for good, after
  asking (`--yes` does not), to erase one when its person asks. `account sync ID off` turns any
  workspace's mailbox's sync off and deletes its index, after asking, removed ones too: a team's
  owners or admins, or a personal mailbox's person, turn it on again ([Consents](#consents)). See
  [Removed mailboxes](#removed-mailboxes).
- `user disable|delete` take `--force` for the protections (the last owner of a team, the last
  reader of a team mailbox) as for the last instance owner; without it the daemon's refusal, which
  the command prints, names the teams and mailboxes it is about. With `--bootstrap` they run the
  very same service method against the database.
  `user delete` also prints how many teams went with the person.

## The workspace source

Where workspaces and memberships come from is an internal interface, in a new package
`internal/workspace` (which also holds the repository for workspaces, members and grants, and
which the transports may not import: it joins `store`, `sync`, `provider` and `account` in
depguard's list):

```go
// Source is where workspaces and their memberships come from.
type Source interface {
	// Name is "local" or "platform".
	Name() string
	// Changeable reports whether workspaces and memberships may be created and changed here,
	// from the console and the command line: nil for the local source; ErrManagedElsewhere
	// for the source that mirrors an external directory, which creates nothing of its own.
	Changeable() error
	// PersonCreatedTx runs inside the transaction that creates a person. The local source
	// creates their personal workspace and its membership there; the other source does
	// nothing, since the directory's document, applied in that transaction, does.
	PersonCreatedTx(ctx context.Context, tx *sql.Tx, userID string, now time.Time) error
}
```

- **Local** implements everything in this document.
- **Platform** (`workspace.Platform()`, stored as `platform`) mirrors an external directory that an
  extension of the daemon follows ([Following an external directory](#following-an-external-directory)):
  `Changeable` refuses (the service answers `409`, "workspaces are managed in the account console"),
  `PersonCreatedTx` creates nothing, and the directory's documents create and change every
  workspace and membership, the person's personal workspace included, through the mirror
  (`internal/workspace/mirror.go`). A person signing in for the first time is created only with
  their document, which names that workspace. A row's own `source` is checked too: a `platform`
  workspace is never changed locally, whatever the configured source.
- **Selection** is `app.Options.WorkspaceSource`, set only by a binary that embeds `internal/app`;
  `nil` is local. There is no environment variable, and `serve` never sets it: nothing hosted is in
  the core.
- Unchanged in both: the operator workspace, linking mailboxes, grants, keys and consents, which
  are Mailie's whatever the source.
- **A team whose source is not local outlives its people.** Its workspace and memberships are sent
  from elsewhere, so nothing here deletes it: deleting a person removes their membership and
  grants, never the team nor its mailboxes, even when they were its last member here; the team
  stays, with its mailboxes, their consent and their index, until its own source removes it. Its
  owners are not decided here either, so no count of its members makes anyone its last owner
  (`last_owner` is never set there, and closing a person never waits on it). What stays protected
  is its mailboxes' last reader: closing the last person who reads one needs `force`, since that
  team outlives them as one with other members does ([Protections](#protections)).
- A row's `kind`, `source` and `person_id` never change (migration 0016's trigger): a team never
  moves between sources, and so never from one side of these rules to the other.
- At start the daemon gives a personal workspace to any person without one, as old as the person
  (`workspace.Repository.RepairPersonal`), under the local source only. Every person gets theirs in
  the transaction that creates them; only a binary from before 0008, run on a migrated database,
  creates one without (see [Going back](#going-back)).

### Editions that withhold teams

Whether team workspaces are offered at all is an edition's choice, not a source's:
`app.Options.TeamsWithheld` (`service.Deps.TeamsWithheld`), set only by a binary that embeds
`internal/app` for an edition that does not offer teams yet. There is no environment variable, and
`serve` never sets it: the self-hosted server offers teams, whatever its source. It holds whatever
the database holds, a restored one included, and whichever source the teams came from.

- **Nothing of a team is used**, by anyone. No team is created, and no mailbox is linked into one.
  Its mailboxes reach nobody, its keys included: no listing shows them (the visibility rule leaves
  every team's mailbox out, for a person and for a key), and one asked for by a person or a key who
  would otherwise see it is refused by name (`403`), as is a `?workspace=` naming the team; someone
  who would not see it is still told it does not exist (`404`). Nobody changes its members, invites
  or name, signs up through an invite into it or accepts one signed in (the invite stays unspent),
  creates, lists, changes or revokes its keys, gives or takes what anyone holds on its mailboxes,
  gives or withdraws its consent to sync, or writes, reads or supplies a mailbox key there (`403`,
  "this server does not offer team workspaces yet").
  A person's own keys (`GET /v1/me/apikeys`) leave a team's keys out, and the team mailboxes a
  carried-over key holds; revoking a team's key there is refused as through the team's routes.
  The operator still reads its members, its invites and who holds what, and changes none of it.
- **Its mailboxes sync nothing**: the store's rule for what may be indexed leaves every team's
  mailbox out in such an edition (`store.Options.TeamsWithheld`), so the engine never starts one,
  refreshes none of its tokens, and refuses any batch for one; each keeps its index, its consent and
  its readers, and catches up in an edition that offers teams.
- **It is listed, marked so**: `withheld: true` on the team in `GET /v1/workspaces`, for its
  members, its keys and the operator, so a client shows a notice instead of what the team holds.
- **Nothing of it is lost**: withholding deletes and changes nothing, and stops no key; an edition
  that offers teams finds every team as it was. Personal workspaces and the operator's are as they
  were.

## Following an external directory

An extension of the daemon, in a binary that embeds it, may follow an external directory: a service
elsewhere that says, person by person, whether they are active and which of its workspaces they
belong to, with which role, and whose workspaces this server mirrors under a source that is not the
local one ([The workspace source](#the-workspace-source)). What its documents do to people,
workspaces and memberships is `internal/service`'s, in one write each. What the schema keeps for it
is here (migrations 0022 and 0023); a server that follows no directory, which is every self-hosted
one, leaves all of it empty.

- **A directory** (`directories`, one row per issuer, never deleted): the generation of its data
  the documents applied belong to, whether it confirmed that generation, how many times it was
  reset here (`reset`: a new generation, or the directory saying it forgot where its feed stood),
  how far its feed was read (`cursor`) and up to when it says it published every change
  (`published_through_us`, microseconds). One row, so a generation and its cursor move together;
  the cursor's write is a compare and set on the generation and the reset
  (`store.SetDirectoryCursorTx`), so an answer read before a reset never moves the feed, and the
  schema lets a generation, a cursor, a confirmation and what was published go back only with a
  reset, which never goes back (`directories_reset`). A reset (`store.ResetDirectoryTx`) starts the
  directory again at a generation, unconfirmed, its cursor and what it published forgotten.
- **What it says of a person** (`directory_people`, per issuer and person): their subject there,
  the generation and version of the document last applied and the reset that version counts
  under, their status, and the moments it disabled them, revoked their sessions and revoked their
  credentials, in microseconds, each kept as the highest ever seen, across resets too (the schema
  lowers none). The row is keyed by the person, not by the subject, and outlives their deletion
  here, marked `gone_at` in the transaction that deletes them, until an extension releases them
  (`store.ReleaseDirectoryPersonTx`) or 90 days pass: until then the journal keeps their name, and
  the same subject signing in again meanwhile is a new person with a row of their own, so a
  subject is unique only among the rows of people still here
  ([conflict 29](#conflicts-and-resolutions)).
- **Versions fall only with a recorded reset.** A person's document version falls only to 0, and
  only while its `reset` rises to the one its directory recorded; a workspace's version of its name
  and closure (`workspaces.source_version`) only to 0, and only while its `source_reset` rises to
  the sum of every directory's resets. A reset writes all of them in its one transaction, and a
  stray zeroing is refused unless a reset was recorded first. A local workspace has neither column
  (a CHECK), and a workspace from another source is written at the current sum.
- **A held membership** (`workspace_members.held_at`): one a directory ended while its generation
  was not confirmed, and whose end would leave a team mailbox (live, or removed and kept, as once
  it is recovered) with nobody who reads it, would read it once resumed, or would read it but for
  another hold. It is disabled, so its person reads
  nothing there and counts as no reader, and keeps its flags and sealed grants until a document
  lists it again or the generation is confirmed, which ends it (key scheme, section 12.13, "Being
  held"). Only a team's membership from another source is held, and never when written (the
  schema). `store.HeldReaderSQL` (`KeptHeldReaderSQL` on a removed mailbox) says whom a hold keeps
  a mailbox for; it decides no access.
- **An extension's own state** (`extension_state`): a few keys and values per extension, a value of
  a mebibyte at most, kept beside the data it describes so that a restore takes both back together
  (`store.ExtensionState`, `ExtensionStateKeys`, `WriteExtensionState`).
- **What changed** (`workspace_changes`, migrations 0023 and 0027): one row per workspace from
  another source, with the seq of the last change to anything an extension reports of it — its
  mailboxes (linked, deleted, their state and its reason, name, removal, attribution, sync consent,
  agreement and its text, hold, pause and who paused, sent copy, host, first connection and what
  their server is), the flags, mailbox keys and sealed grants on them, its members (their role,
  status and hold) and those members' own status, suspension, account key and sync consent, its
  name and closure, and its journal. How much of a mailbox is indexed and when it last synced are
  measured at each report, never marked. The schema's triggers write it in the transaction of the
  change, but for one thing they cannot tell: a password that starts or stops being refused
  (`store.PasswordRefused`), marked by the write that records that pass or the new password, and by
  no other failure; a seq is never reused and a workspace's only rises; a deleted workspace's last
  mark stays, so an extension learns it is gone. An extension reads the marks above the last it saw
  (`store.WorkspaceChanges`). A local workspace is never marked.
- **Which people changed** (`person_changes`, migration 0027): one row per person an external
  identity signs in, with the seq of the last change to their own settings as an extension reports
  them — their consents (moment, revision, withdrawal), their account key, their last sign-out
  everywhere, and their notices: given, dismissed, withdrawn, gone with their journal entry, or
  changed by what they show (the mailbox removed, recovered or deleted for good, its label, hint
  and actor forgotten, the actor leaving or rejoining the notice's workspace, that workspace
  deleted). A first sign-in, which links the identity, marks the new person. Each person has one
  mark however many notices one write touched (the triggers select each holder once); a deleted
  person's mark goes with their identity. A person no identity signs in is never marked, so the
  table stays empty on a server that follows no directory (`store.PersonChanges`).
- **The journal as an outbox.** An extension reads a workspace's journal in order, from a cursor
  (`mailbox_events_workspace`), and reports it elsewhere: the strandings, with the person each
  lost, and a link that never connected deleted in such a workspace
  ([Removed mailboxes](#removed-mailboxes)).

### What a document does

A document is what the directory says of one person now: its issuer and subject (the identity that
signs them in here), the generation of its data it belongs to, a version, a status (`active`,
`disabled` or `closed`), the moments it last disabled them and revoked their sessions and their
credentials (microseconds; none for never), and the workspaces they belong to: their personal
workspace first, as its owner, and the teams, each with their role there and the team's own
version of its name and closure. The service applies it in one write
(`service.ApplyDirectoryDocument`), only under the source that mirrors a directory (`409`
otherwise), and for no transport:

1. **Whose.** The person the identity signs in (`404` for nobody). A document never creates a
   person but at a first sign-in (below).
2. **Which generation.** The directory is followed at the generation of the first document applied
   for it; a document of another generation is refused (`409`): the extension resets the
   directory first.
3. **Only newer.** A version no higher than the last one applied for the person changes nothing.
4. **What it revoked, when it rose** past what was kept, at microseconds: a disable rising, or a
   status `disabled` or `closed` for a person not suspended, suspends them (a person disabled here
   stays as they are: a disable here stands over a directory); a session revocation ends every
   session that started at or before it (a session starts at a whole second, so one started within
   that second ends too, never one started before it spared); a credentials revocation stops every
   key they created before it and the extension's margin, in every workspace
   (`account_recovered`). The same moment again ends nothing.
5. **A closed person** stops there, suspended: their memberships and their deletion wait for an
   answer from the directory that confirms it (`ForgetExternalPerson`, below).
6. **The workspaces are checked before anything of them is written**: one personal workspace,
   first, its person its owner, never closed; every id one a directory may send — 1 to 64 of
   letters, digits, `_`, `.` and `-`, never `wsp_…`, so never one of this server's — once; each
   team's role and name; an id already mirrored keeps its kind (`409`, `ErrKindChanged`), its
   source and, personal, its person (`409`, `ErrRepointed`). A refusal still commits what step 4
   revoked and the person's status, never the version, and is returned after the commit.
7. **The personal workspace** is the directory's: one a person already has under another id — the
   local one signing up made, before the directory was followed — is replaced while it holds no
   mailbox, live or removed, and no live key (its stopped keys and its membership go with it), and
   kept otherwise, the replacement waiting for a later document and the rest applying; the daemon
   names, at start, the people a document would not replace this way
   (`service.PersonalReplacementBlocks`).
8. **Each team** is mirrored with the directory's id, the source's name and its name and closure;
   one already there takes them only from a higher version than the one it took last, so an older
   document never undoes a newer one, and from any after a reset. A team the directory closes is
   closed as the operator closes a local one ([Closed teams](#closed-teams)).
9. **Each membership listed** is written: a new one whatever its person's standing (a suspended
   person is a member, reading nothing until resumed) and in a closed team too; a role changed as
   it is changed here (a demotion to member ends the consent attempts they started on the team's
   mailboxes, any change expires the invites they made there, and a key they created stays, the
   workspace's); a held one made active again, its flags and grants counting again. **Each
   membership the document omits**, of a team from another source, ends, refused by nothing — not
   the last owner, not the last reader, not a closed team: it takes the person's grants there,
   their consent attempts, the team's invites for their address, the invites they made there and
   the keys they created there (`creator_left`), and journals stranded each mailbox it leaves with
   nobody who reads it, would read it once resumed or would read it but for a hold
   (`membership_ended`, by `directory`). While the directory's generation is not confirmed, a
   membership whose end would strand a mailbox is **held** instead: disabled, its flags and sealed
   grants kept, unusable, what a disable ends ended; a document that lists it again releases it,
   and confirming the generation ends it.
10. **A resume** only by an active document that knows of the disable that suspended them: its
    disable no older than the one kept. One that does not (a reset let an older document apply)
    keeps the suspension, and says so. A disable and an enable both missed are a suspension and a
    resume in the same write: what the disable ends ends.
11. **What it said** is recorded: its version, generation and status, and the highest of each
    revocation.
12. **The keys the directory's issuer makes**: the ones the person created before what it revoked
    are revoked, at microseconds with no margin, and the grants they gave that were waiting for
    their document are judged ([Keys an issuer makes](#applying-the-issuers-records)). A closed
    document does both; one whose workspace part is refused, only the first.

Once the write commits, event streams read access again, the sync engine hears of the mailboxes of
every team it changed and of the person's own, and a suspended person's consent attempts stop.

**A first sign-in** (`service.ExternalSignIn.Directory`): for a person who exists the document is
applied first, in a write of its own, so one it suspends is refused as any disabled person is; for a
new person it is applied in the transaction that creates them (`auth.ExternalSignIn.PersonCreatedTx`,
right after their identity is linked), which it rolls back when it suspends them or does not apply:
nobody is created without the personal workspace the directory names, nor disabled. That step goes
with every sign-in that carries a document, the person's existing or not: one deleted or forgotten
after the first write, whose identity a second sign-in pinned again meanwhile, is a new person to the
sign-in's own write, and is created with the document or not at all. Without a
document, a new person under the source that mirrors a directory is not created (`internal`,
"upstream: …", `Retry-After: 10`): the extension asks the directory and tries again. Under the
local source a document is refused (`409`).

### Generations, resets and holds

- **A reset** (`service.ResetDirectory`) starts the directory again at a generation, in one
  transaction: unconfirmed, its cursor and what it published forgotten, every person's version and
  every team's version set back to 0 under the reset it records, what it revoked kept. An extension
  resets when the directory says it forgot where its feed stood, whatever the generation, and on a
  new generation; a directory never followed is created by it. The next document of each person
  then applies whatever its version, and the next state of each team is taken from it. The keys
  the directory's issuer makes start again in the same transaction, never wider than they were
  ([A reset, its pass, and what is owed](#a-reset-its-pass-and-what-is-owed)).
- **The feed's cursor** (`service.SetDirectoryCursor`) is a compare and set on the generation and
  the reset it was read under, never created by it, never going back.
- **Confirming the generation** (`service.ConfirmDirectoryGeneration`), when the directory says it
  is final, ends every held membership, one after another in the transaction, each journaling the
  mailboxes its hold kept that nobody else reads, would read once resumed or would read but for
  another hold: a mailbox two holds kept strands once, when the last of them ends, naming that
  person. Confirming again changes nothing.

### A person the directory closed

A closed document suspends the person (step 5). On an answer that confirms it — the document of
the directory's generation, closed, no older than the one applied — the extension forgets them
(`service.ForgetExternalPerson`): a deletion with force, refused by nothing, the instance's last
owner included, which takes everything `DeleteUser` takes — their personal workspace and its
mailboxes, their sessions, their identities, their memberships — and journals stranded
(`forgotten`, by `directory`), while they still exist, each team mailbox they alone read, would read
once resumed or would read but for a hold. Their directory row stays, gone, and with it their name
in the journal, until the extension has delivered what names them and releases them
(`service.ReleaseDirectoryPerson`, refused while they exist), or 90 days pass
(`service.SweepDirectory`, the daemon's housekeeping). The listings it maps them with:
`DirectoryPeople` (every person an identity of the issuer signs in now, with what was applied, and
every gone row), `DirectorySubjects` and `IdentityUser`.

### What an extension reads, and the freshness of an act

An extension reports a followed workspace to the directory it comes from, and asks it, before some
acts, whether the actor still stands where this server thinks; the core gives it reads that decide
nothing, and two questions it asks: the freshness of an act, and the link gate, which also hears
of each link once it committed. No transport calls any of them, and none takes a principal.

- **The journal as an outbox** (`service.MailboxJournal`): a workspace's entries after a seq, oldest
  first, 1 to 500 at a time, each with who read the mailbox then (`mailbox_event_readers`), its
  actor raw and the person behind it — the person themself for `usr_…`, a key's creator for
  `key:<prefix>` while the key's row is there, nobody for `cli`, `sweep`, `directory` or `operator`
  (the operator's turn-off, [Removed mailboxes](#removed-mailboxes)) — the
  person a stranding lost, its cause, and a removal's end (`purge_after`). The extension keeps its
  own cursor per workspace; the entries stay for their 90 days whatever it reads.
  `MailboxJournalHead` is the newest seq.
- **The followed workspaces** (`FollowedWorkspaces`: every workspace whose source is not the local
  one, with its kind, its person and whether it is closed) and **which changed**
  (`WorkspaceChanges`: the marks the schema writes of what an extension reports of a workspace,
  after a seq, with the head, read at one moment).
- **A workspace's settings** (`service.WorkspaceReport`: its snapshot, below, and its settings, in
  one read-only transaction, measured at one moment): whether it is used now (`closed`, then
  `withheld` for a team where the edition withholds teams, then `usable`), the least role that may
  link a mailbox there (the owner of a personal workspace, an admin of a team, nobody where it is
  not usable), the sync text a team's agreement names now, and, in the snapshot's order, every
  mailbox, live and removed until it is deleted for good: its provider as presented (`icloud` for
  generic IMAP on Apple's servers), how it signs in, its state and, in error or needing a new
  authorization, a reason from a fixed list matched exactly on its state's fixed text
  (`scope_missing`, `mailbox_refused`, `token_rejected`, `unproved`; `grant_ended`, a grant the
  provider ended, a refresh refused as no longer valid or the provider asking for a new sign-in,
  whose fixed text `account.GrantEnded` recognises with the provider's code after it; else
  `other`; a live mailbox whose mail server refused its password twice in a row or more is reported
  `needs_reauth` with `token_rejected`, though its state here stays `active` and its sync goes on
  trying, until a login works or it is given a new password), when it first
  connected (not known for an OAuth mailbox connected before migration 0027), the person who linked
  it, its key's epoch, whether Mailie itself files the copy of what is sent from it (the send
  path's own rule, by what the last login recorded of the server: never for Gmail or Microsoft,
  nor a Gmail server reached as generic IMAP, nor while no login recorded it), whether nobody reads
  it (or would once recovered), whether its sync is on (its person's consent, or its team's
  agreement, and nothing holding it), the team's agreement (who, when, to which text, and whether
  it is still the one migration 0011 bound to its linker), its pause (who, when; a recovery's names
  the recoverer), the operator's hold, how much of it is indexed (`none`, `partial`, `complete`)
  and when it last synced, both as of the read, and a removed one's removal, end and whether any
  of its index is still there (a folder or a message, never its consent); and every member, with
  their role, their status (`disabled` here, `suspended`, `held`, a membership `disabled`
  otherwise, else `active`) and whether they have an account key. Never an address, a folder's
  name or a server's error. Each list has its own bound (1000 mailboxes, 5000 members): over it,
  the list is left out and said to be (`MailboxesOver`, `MembersOver`), and a workspace too large
  for its snapshot (`SnapshotTooLarge`) still has its settings read. `MailboxReasons`,
  `MailboxStates`, `MailboxProviders`, `IndexStates`, `MemberStatuses` and `Availabilities` are
  every value it says, for an extension to map one by one.
- **A person's own settings** (`service.PersonSettings`, in one read, for anybody here): their
  consents to sync, actions and sending (moment, revision, whether it is the revision accepted now,
  and for actions and sending when they last withdrew it), the revisions accepted now
  (`ConsentTexts`), whether they have an account key, when they last signed out of every session
  (`users.signed_out_everywhere_at`, migration 0027: written by that act alone, not by a password
  change, a reset, a recovery or a directory's revocation), and their newest notices, at most a
  thousand at a time and saying when there were more, each named by what the journal kept of its
  mailbox (its label and masked hint, never the address the console's own list shows while the
  mailbox is kept), with where the mailbox stands now (live, removed until when, deleted and when),
  its entry's actor and cause raw, and the person who acted while they are a member of the
  notice's workspace. A notice that does not match where its mailbox stands is left out and logged.
- **Which people changed** (`service.PersonChanges`: the marks migration 0027 writes, after a seq,
  with the head, read at one moment), for people an identity signs in only.
- **A snapshot** of who holds what on a followed workspace (`service.AccessSnapshot`, in one
  read-only transaction, `store.ReadTx`), at most 1000 mailboxes and 5000 people on one (`409`
  otherwise): every mailbox, live and removed until it is deleted for good, with its label and
  masked hint — never its address — and, for a live one, why it does not sync, the first that holds
  of one ordered table beside the sync rule (`store.PauseSQL`, empty exactly when it may sync):
  `team_closed`, `withheld`, `pending_auth`, `needs_reauth`, `error` (or disabled), `held`, then its
  consent — `person_off` or `consent_off` for a personal mailbox, `consent_off` for an operator's,
  `consent_off`, `person_off` (a consent bound to someone not active) or `no_reader` for a team's;
  each person who holds a flag or a sealed grant on it, with their stored flags, whether they read
  it now (computed without the team's closure: the pause carries it), wait for its key, have an
  account key, and hold a grant at its current epoch (`holds_key`: `store.CurrentGrantSQL`, a
  suspended holder included); and, in a team, the people it cannot lose,
  each the only one who reads it (the last reader, as the protections ask it). A removed mailbox is
  reported as it would be once recovered — who would read it, wait for its key and hold its key, and
  its kept last readers as protected, which they are in what this server refuses too — until it is
  deleted for good, when it leaves the snapshot ([conflict 31](#conflicts-and-resolutions)).
  Each mailbox also says whether it is **pending**, never authorized: it holds no credential yet,
  whatever its state (`pending_auth` while it waits for its first consent, `error` once that
  consent failed). Its first credential ends it, and nothing makes it pending again: a credential
  goes only with its mailbox, so a re-authorization's `pending_auth` is not pending, nor is an
  OAuth mailbox whose first connection is not known (`connected_at` 0, [migration
  0027](#migration-0027)). Only a mailbox added by its address for OAuth is ever pending: a link at
  the provider and a password mailbox are stored with their first credential.
- **What each mailbox holds** (`service.WorkspaceBytes`, in one read-only transaction with the
  workspace's own check, so a workspace gone meanwhile is `not_found`, never an empty list): every
  mailbox of a followed workspace, live and removed until it is deleted for good, in the
  snapshot's order, with whether it is removed and its end, its pause as the snapshot says it,
  whether it is pending, and what it holds under usage rule 1, read from the totals [migration
  0030](#migration-0030) keeps, never a scan of its rows: the whole (`Bytes`); of it, the bytes of
  its messages and their parts whose `internal_date` falls on the UTC day of a moment the caller
  names or after it, a date ahead of today included (`DatedSince`); and the bytes of its folders
  and open drafts, which take no date (`Fixed`). It refuses what `AccessSnapshot` refuses —
  `not_found` for a workspace not from the directory's source or that nobody knows, `conflict`
  (`service.ErrNotFollowing`) on a server that follows no directory — and has no bound on the
  mailboxes. `service.FollowedWorkspaceBytes` sums the same totals, in one statement, per followed
  workspace, live and removed mailboxes alike, 0 for one that holds nothing; a local workspace is
  absent.
- **Its own state** (`app.Deps.State(name)`, over `extension_state`): a few keys of at most 256
  bytes and values of a mebibyte at most, per extension name (1 to 64 of `a-z`, `0-9`, `_`, `-`),
  written in one transaction each, kept in the database it describes, so that a restore takes it
  back with that data, never ahead of it. What it keeps of a mailbox it adds for a person is written
  in the transaction that creates the mailbox, under the same bounds (`account.Beside`,
  `store.WriteExtensionPutsTx`; [below](#a-person-an-extension-proved-signed-in-elsewhere)).
- **The freshness of an act** (`service.Freshness`, `app.Options.Freshness`, never set by `serve`):
  before fourteen acts of a person signed in, after the act's own read-only checks and outside every
  write, the service asks the extension, which may read the actor's standing from the directory and
  apply what it reads (a write: never asked inside one). The acts: giving read or flags, with a
  grant or without (`share_key` when a key is sealed to the person, `raise_flags` when a flag of
  theirs rises), supplying the key, a first key, a personal mailbox's new key (`share_key`, naming
  who the key is sealed to but the actor, or the actor alone for their own new key), raising what a
  workspace key holds (`raise_flags`), creating a key (`create_key`), linking a mailbox into a team
  (`link`; a link at the provider asks at its start and again at its return, before its code is
  taken), starting a team mailbox's consent again or giving it its new password (`reauthorize`,
  both), switching a team mailbox's sync on or off (`team_sync`), an action on a team mailbox
  (`act`), a send from one (`send`), and, by an owner of its team before its 30 days are over, a
  removed team mailbox deleted for good (`purge`) or its sync turned off, which deletes the index it
  keeps (`removed_sync_off`): what they delete is the team's, read by others too. A team withheld or
  closed is refused before any of these is asked about, read only, as the write would refuse it, so
  the directory is never asked about an act that cannot happen, and its being out of reach never
  answers in place of that refusal.
  It gates and never authorizes: the write that makes the act asks again who may, in its
  transaction — and starting a consent, an action and a send, which write nothing first, ask again
  at once — so an answer that ended the actor's membership, or disabled them, stops the act, which
  changes nothing. A `*service.Error` it returns is the caller's answer as it is; a context's end is
  passed on; any other error is `internal`, "upstream: …", with `Retry-After: 30`, and no reason on
  the wire. Never asked: reading, removing, recovering, taking access away, deleting a personal
  mailbox for good or turning a removed one's sync off, the hourly sweep, a key's own acts and the
  operator's (its deletion for good and its turn-off of any mailbox included). A person acting
  through an extension (below, both ways) is asked about as one signed in is. The hook's own
  `*service.Error` carries `service.ErrActorInactive` when the actor may no longer act where it
  asked, or `service.ErrFreshUnconfirmed` when it could not confirm the act now; the core's own
  "upstream" answer carries the second, so `service.RefusalOf` names both for an extension.
- **The link gate** (`service.LinkGate`, `app.Options.LinkGate`, never set by `serve`): asked
  before a mailbox is linked into a workspace (`BeforeLink`), and told once a link committed
  (`Linked`). A link is a mailbox added by its address, with a password or for OAuth (`address`),
  a link at the provider (`provider`), and the first authorization of a mailbox added by its
  address for OAuth (`first_authorization`, asked when its consent is started while it never
  connected); a re-authorization of a mailbox that connected once is no link, and neither asks nor
  tells anything. It is asked after the act's own read-only checks — who may link where (who
  manages the mailbox, for a first authorization), the freshness hook for a team, and, for an add
  or a link at the provider by a person, their account key and a fresh step-up, or the proof of a
  sign-in elsewhere in its place — and before anything is dialled or stored, outside every write,
  so it may write, and is never asked about a link its caller may not make. What an add may still
  meet after it is too little time left for its login, a budget of tries at the login that is empty,
  an address the workspace holds already, and the login itself. Its answer is the freshness hook's:
  nil lets the link go on; a `*service.Error` is the caller's answer as it is; a context's end is
  passed on; any other error is `internal`, "upstream: …", with `Retry-After: 30`, and nothing is
  linked. It is told
  after the write that made the link committed, never inside one, under a context the caller's end
  does not cancel, and nothing it does changes the answer: a password mailbox stored (once a login
  with it worked), a link at the provider whose return created its mailbox, a first authorization
  that stored a mailbox's first grant, whichever path finished it: a redirect the console posts or
  a person pastes, or a loopback listener or a device poll the daemon completes by itself, which
  the command line only watches (`account.Registry.OnFirstGrant`). Whether a grant is the first is
  read in the write that stores it, so two attempts finishing together tell it once: the one whose
  write came second re-authorized a mailbox that had connected. A mailbox added by its address for
  OAuth is told at its first authorization, never at its add; a link that failed (declined at the
  provider, a grant or a password the mail server refused) is told nothing. What it is given
  (`service.LinkAttempt`) is the person who links (nobody for a key), the workspace (a person's
  personal one resolved when the request names none; the operator's for an instance key, local and
  followed by nothing, but asked all the same), whether it is a team's, and the way: never the
  mailbox, whose id is all a mailbox never authorized has. A request an extension carries for a
  person (`ActFor`, below) links nothing, so neither is called for one; a person it proved signed in
  elsewhere (`ActSignedIn`) links as one signed in here does, and both are, with the way `address`.

### Acts an extension runs for a person

A person may ask for a change elsewhere, where an extension of the daemon takes the request, and
the extension carries it here with no session. `service.ActFor(ctx, Delegation)` is a request's one
way in: it returns the acts an extension may run for that person (`PersonActs`), each the use case a
person signed in runs, through the same unexported act the session's method calls, under the same
authorization, the same checks in its write and the same freshness hook. No transport reaches it
(`TestTheTransportsNeverNameActForNorKindPerson`).

- **The principal** is a person acting through an extension (`auth.KindPerson`): a person, with no
  session and **no key**. `IsKey`, `IsInstance` and `IsWorkspaceKey` are false for it; `IsPerson`
  and `Actor` name the person, so every column and journal entry names them, and a notice never
  goes to them for their own act. No transport builds one. Every exported `Service` method that
  takes a principal refuses it first (`not_authorized`, `service.ErrNeedsOwnSession`), held by a
  test that calls each of them; inside the acts, every branch whose other side is a key's or a
  session's own — a sealed grant, a link's key, a step-up, a send's owner, a consent's flows —
  refuses it too. Such a person never passes a step-up and never writes a mailbox key or a grant:
  a raise never adds read, which comes with a grant only a session's browser seals.
- **The request** (`Delegation`): the extension's name and the request's id (its idempotency key,
  1 to 64 of `[A-Za-z0-9_.-]`), the person, the workspace an act on a mailbox is for (none for the
  person's own consents), the intent's first moment, and when its record goes (at most 31 days
  ahead). An act on a mailbox reads it, live or removed, before anything is authorized: one of
  another workspace is `not_found`, checked again in the write; a closed team is `team_closed`, and
  a `not_found` its write meets in a team closed meanwhile is said as closed too, so an extension
  tries it again once the team reopens.
- **The person** must exist and not be disabled here. One an extension suspended acts only for
  their own narrowings (withdrawing a consent, signing out everywhere); a disable here, or their
  deletion, stops even those. The write checks
  it again in its transaction (`store.RequirePersonActsTx`), so a person suspended or disabled
  between the request and the write changes nothing — on a personal mailbox's paths too, which
  re-read nothing of the actor before.
- **Exactly once** (`extension_requests`, migration 0029). The write that decides an act — the act's
  own transaction — first reads the request's record: a request that ran is answered its first
  outcome, and nothing runs again (`store.ErrRequestDone`, `ActOutcome.Ran`); `ActFor` reads it
  first too, so a request that ran answers from every act, before any check. A request whose
  effect held already is recorded too, as having changed nothing: an act that found nothing to do
  before its write (a pause of a paused mailbox, a resume of one not paused) makes a short write
  that reads that again and records it while it still holds, and goes on as usual, once, when it no
  longer does. A refusal rolls the record back with the rest: the extension keeps its own note of
  it. Asking a sync now writes nothing and records nothing. What committed is what the act did: an
  act never presents what it changed, and an error after its write committed is answered from the
  record.
- **A narrowing never undoes a newer widening, and never blocks another narrowing.** Inside its
  write, a request that takes something away is refused (`409`, `service.ErrSetSince`) only when
  what it would take was **given** at or after the second it was first asked: a consent's
  `users.*_consent_at`, a team's agreement's `accounts.sync_enabled_at`, a grant's
  `mailbox_access.raised_at`, which only a change that adds a flag moves (never one that only takes
  flags away, nor a key supplied), and, for a removed mailbox's kept index and for its deletion for
  good, its removal's `accounts.removed_at`: nothing is given on a removed mailbox, so a removal
  made since was a recovery and a removal again, and whatever was given while it was live again (a
  team's agreement, a grant's raise, an index) is newer than it. What it would take and nobody
  holds is done, with nothing changed. A widening that comes through an extension is stamped with
  its intent's first moment
  (never later than now), so the order in which people asked decides, not the order in which
  requests ran: a resume asked before a turn-off and run after it never refuses that turn-off. A
  stamp never moves a moment back: a widening that runs late keeps the later moment it finds (a
  grant's `raised_at`, a person's consent, a team's agreement), so a narrowing asked between the
  two still meets the newer widening. A grant's time is its row's: a drop of one flag is refused
  when another was raised on the same row since, the one needless refusal left.
- **A change of a grant drawn from what someone held** (`GrantRequest.From`, `from` over REST, all
  four flags) is refused, `409`, unless the grant holds exactly that when it is written, so a flag
  taken away since the caller looked is never given back. A raise through an extension always
  sends it; a session's change may, and one that does not is as before.
- **Typed refusals.** The `*service.Error` an act refuses with carries, as its cause, one of a
  closed list of sentinels (`refusals.go`) or a repository's own, its code and message unchanged;
  `service.RefusalOf` reads it back as one word (`not_found`, `not_authorized`, `owner_only`,
  `owner_access`, `actor_inactive`, `target_inactive`, `team_closed`, `team_withheld`,
  `not_current_text`, `no_reader`, `last_reader`, `recovery_over`, `not_removed`,
  `already_removed`, `paused`, `sync_off`, `held`, `needs_reauth`, `pending_auth`,
  `engine_not_running`, `grant_needed`, `state_changed`, `set_since`, `manage_by_role`,
  `personal_grant`, `needs_own_session`, `fresh_unconfirmed`, `request_done`; `none` for anything
  else). Removing a mailbox removed already is `already_removed` to whoever may recover it, and
  `not_found` to anyone else.
- **The acts** (`PersonActs`), each held to the use case a session runs by a test that runs both
  on the same fixture and compares the database, the journal, the notices and the freshness asked
  (`TestEachKindThroughAnExtensionDoesWhatItsSessionDoes`):
  - `SyncNow`, `PauseSync`, `ResumeSync` (a team's names the current sync text and records the
    team's agreement), `LiftHold` (the person's own personal mailbox), `Remove`;
  - `Rename(name, held)`: a live mailbox named by whoever manages it, under the one name rule
    (`checkMailboxName`), never a removed one (`not_found`); a name widens nobody's access, so the
    freshness hook is never asked, and a mailbox that holds the name already is done, with nothing
    changed. `held`, what the request was drawn from, is asked in the rename's write of the label
    the mailbox is reported under then (`store.MailboxLabel`), and a label renamed since is
    `state_changed`, nothing written or recorded, as a grant change drawn from what someone held
    is (`GrantRequest.From`); `RenamedLabel(name)` beside it, the label a snapshot would report
    once the mailbox is named so (`store.MailboxLabel`: the name the rule leaves, or empty when it
    would say the address or its local part; never the address), read as the rename authorizes it
    and refused as it refuses (a team closed between its reads `team_closed`), writing nothing,
    the request's record included, so that an extension refuses a name it would report otherwise
    before anything is renamed;
  - `Purge`: a removed mailbox deleted for good, by whoever may, as a session's deletion is; one
    live again is `not_removed`. What it deletes is its removal's: one removed at or after the
    second it was first asked (`accounts.removed_at`, compared in its write) was recovered and
    removed again since, and keeps everything it keeps, an agreement, a raise and an index given
    while it was live again included (`set_since`);
  - `TeamSync` on or off; off, on a mailbox removed since it was asked (before its write or in
    it), deletes the index it keeps for an owner of the team, as a session's turn-off of a removed
    team mailbox does (its agreement's moment still compared), and is `not_found` to an admin;
  - `Recover`; to whoever may recover it, a mailbox live again in the request's workspace
    (recovered since it was asked, before its write or in it) is done, with nothing changed, and
    one the workspace's journal shows deleted for good (before its write or in it too) is
    `recovery_over`, as one past its 30 days is, never `not_removed` nor `not_found`; anything
    else `not_found`;
  - `RemovedIndexOff`: a removed mailbox's kept index deleted, by its person for a personal one,
    by an active owner of its team for a team's (the team's agreement withdrawn, after the
    freshness hook, `FreshRemovedSyncOff`; a personal one asks it nothing); never a live mailbox's:
    one recovered since is done, with nothing changed, and nothing of its consent, index, pause,
    agreement or journal moves. What it deletes is its removal's: one removed at or after the
    second it was first asked (`accounts.removed_at`) was recovered and removed again since, and
    keeps what it keeps, its index and, for a team's, an agreement given since, which is compared
    too, as a team's turn-off compares it (`set_since`);
  - `RaiseFlags` (from, to: act, send or manage added, never read), `DropFlags`, `RemoveAccess`;
    taking away reaches a member in any standing, a former one holding nothing is done, a removed
    team mailbox's flags too for an active owner of its team, and neither asks the freshness
    hook, a drop of read included: the last reader's refusal is this server's own;
  - `AgreeConsent` and `WithdrawConsent` (sync, actions, send);
  - `SignOutEverywhere(before)`: every live session of the person that started by `before`'s
    second ended and counted (`SessionsEnded`), their tickets and the links they started by then
    gone, and `before` recorded as their last sign-out everywhere (`users.signed_out_everywhere_at`),
    never moved back, a moment ahead of now taken as now; sessions started after it and every key
    stay, and one that ends nothing is still recorded;
  - `DismissNotices(ids)`: the person's notices of 1 to 300 journal entries (`mbe_…`), in one
    write (`Dismissed`); one they hold no notice of, dismissed already or gone, is done.

  `RequestOutcome` reads a request's record; `SweepRequests` deletes the records whose time is
  over, which the daemon's hourly housekeeping runs, at start too.
- **An agreement given through an extension** is recorded on the agreement as one given on the
  screens is — its version, its person and its time, the time being when they asked (the
  request's first moment) — and nothing else: no reference to the request is kept on it. The
  request's id and its extension live only in its record, for as long as the extension said
  (`KeepUntil`, at most 31 days), as the record of changes it belongs to.

### A person an extension proved signed in elsewhere

An extension of the daemon may prove, by its own means, that a person of this server signed in
elsewhere at a moment, and that they ask for one act in one workspace: a mailbox added with its
password, or a mailbox's new password. `service.ActSignedIn(ctx, SignedIn)` is the way in: it
returns those two acts (`SignedInActs.Add` and `ReplacePassword`), each through the unexported act a
session's method calls, under the same authorization, the same freshness hook, the same link gate,
the same tries at a mail server's logins and the same checks in its write. No transport reaches it
(the test that keeps `ActFor` from them, `TestTheTransportsNeverNameActForNorKindPerson`, holds it
too), and `mailserver serve` has no extension that calls it.

- **The proof** (`SignedIn`): the person, the workspace the act is for (both always, and never the
  operator's), when they last proved who they are, in whole seconds, and what the extension keeps
  beside a mailbox it adds (below). It stands in the place of a session and of its step-up, for that
  act, and of nothing else.
- **Not a request.** What `ActFor` carries is recorded and answered again for as long as its record
  is kept, never passes a step-up, and may come from somebody suspended. A proof is recent, serves
  one act, is recorded nowhere here, so an extension that must not run an act twice remembers it
  itself, and stands for nobody suspended. Both build the same principal, a person acting through an
  extension (`auth.KindPerson`), so the proof is an argument of the two acts that take one and is
  never read from the principal: every exported method that takes a principal refuses such a person,
  and an act handed no proof, or somebody else's, refuses them too.
- **One act.** What `ActSignedIn` returns runs one act, whatever comes of it, a value it refuses
  included. A second call, of either act and also at the same time, is `not_authorized`
  (`service.ErrNeedsOwnSession`), as for somebody who proved nothing: it reads nothing and asks
  nobody.
- **How recent** (`auth.Users.RequireSignIn`): within the ten minutes of a step-up
  (`auth.StepUpWindow`), for a new password too, which asks a session for none, and dated at most a
  minute ahead of this server's clock. It is asked before the act's slow part with 45 seconds to
  spare (the 40 a login and its write may take, `account.FinishTimeout`, and five more), so that no
  login is spent at somebody's mail server for a write bound to refuse it; asked again after
  whatever may have applied something meanwhile; and asked in the write, with nothing to spare,
  which is the answer that counts.
- **After what ended their sessions.** What ends a session cannot end a proof, so each time it is
  compared with what is kept here of that: the person's last sign-out everywhere
  (`users.signed_out_everywhere_at`), and the latest moment any directory followed here revoked
  their sessions or disabled them (`directory_people`). Whole seconds are compared, the sign-in's
  own rounded down, and one of the same second is refused, since nothing says which came first. A
  disable here and a suspension no directory said refuse the person while they last and, once
  lifted, leave no mark to compare; a recovery, a password change and a reset are not compared
  either. A sign-in from before one of those passes, within its ten minutes.
- **A held membership** ([following an external directory](#following-an-external-directory)) is
  refused for now, never as somebody who left (`workspace.HeldTx`, `service.ErrMembershipHeld`),
  asked with the proof each time.
- **An add** is `icloud` or `imap`, named and never guessed from the address. Everything that needs
  no mail server is asked before one is dialled: the values; the sign-in and the hold; who may link
  there; the sync text (into a team, the current revision gives the team's agreement in the
  transaction that creates the mailbox, and none leaves its sync off; in a personal workspace any is
  refused, an empty one included); for a team, the freshness hook, and then the sign-in, the hold
  and their place again; the person's account key, and the sign-in once more; the link gate; the
  time left for the login; and the tries at it. A text is judged only for somebody who may link
  there, since a word about it would say that the workspace exists, and whether it is a team; a
  session is told of a refused text first. The values are held to bounds of their own, since what a
  session's form leaves to a default is refused here: a password of 1 to 4096 bytes, an address of 3
  to 320 characters and a login name of 1 to 320, both servers (1 to 253 characters), both ports and
  the TLS mode for `imap`, and none of them for `icloud`.
- **The mailbox has no key.** No browser that holds the person's account key is there to make one,
  so the link says that it carries none (`account.AddRequest.Keyless`;
  [`key-scheme.md`](key-scheme.md), sections 12.11 and 12.14). A person's link that says nothing and
  has no key is `account.ErrNoLinkKey`, as before, and one that says it has none and carries one
  `account.ErrKeyBesideKeyless`, both before any mail server is dialled. It is read by the flag
  alone, its linker holding what any linker does, until somebody who reads it writes its first key.
  The person must have an account key all the same (`service.ErrNoAccountKey`), so that there is
  somebody who can.
- **Kept beside it.** `SignedIn.Beside` (`account.Beside`) makes what the extension keeps of the
  mailbox, from its id, its workspace and when it was created (`account.Added`). It runs last in the
  transaction that creates the mailbox, with the database's one writer held, so it only computes: it
  reads nothing and waits for nothing. The mailbox and what it answers commit together or not at
  all; an error of its own, a value past the bounds of an extension's state or a panic adds no
  mailbox.
- **A new password** is taken for a password mailbox of the proof's workspace alone; one of another,
  theirs too, is not found, and a provider's is refused (`account.ErrNotPassword`). A closed or
  withheld team, whose mailboxes are found by nobody, is said to be so to its active members. A
  team's asks the freshness hook (`reauthorize`), then the proof and who may again. The rest is a
  session's ([above](#mailboxes)).
- **Nil is committed, an error wrote nothing.** Once an act's write committed it answers done,
  whatever its context does then and whatever follows a commit: a listener of the mailbox's changes,
  or the link gate, that panics is recovered and logged by the panic's type, never by what it says.
  The other way round, a panic inside a write rolls it back before it goes on (`store.Store.Write`),
  so it leaves nothing and gives the database's one writer back. Waiting to store a password ends
  with the caller's own time, so it is a refusal and never a write nobody waits for
  (`account.Registry.lockGrants`), and a login never spends all of that time: the last ten seconds
  are the write's. An act that comes to its login with less than those ten, and three more for the
  login itself, is not begun (`account.ErrNoTime`), and spends no try.
- **Refusals** are one word each, from a closed list of their own (`service.SignedInRefusals`),
  which `RefusalOf` never reads nor answers: `login_refused` (IMAP turned off for the account too),
  `connect_failed` (not reached, not greeting as an IMAP server, or sent the login and never
  answering), `invalid_value`, `already_added` (live or removed and kept, never told apart),
  `not_current_text`, `no_account_key`, `state_changed`, `rate_limited`, `memberships_unconfirmed`,
  `reauth_required`, `account_inactive`, `not_authorized`, `not_found`, `team_closed`,
  `team_withheld`, `try_again` (too little time left for the login too, with 5 seconds to wait),
  `app_failed`, `gate` (the link gate's own answer, whose meaning is in its cause) and `interrupted`
  (the act's own context ended). `*service.SignedInRefused` prints its word alone, since its cause
  may name an address or a server somebody typed; it says how long to wait where something says so,
  and whether the act had begun, that is, may have asked a mail server something. From then on
  nothing is answered that says "ask again as it is": a membership not confirmed is `state_changed`,
  and a fault of this server's `app_failed`; `reauth_required`, which asks for a new sign-in first,
  stays what it is.
- **Telling them afterwards.** `service.SignedInStands` says whether the person may still be told
  how an act of theirs went: their sign-in, of any age, after all that ended their sessions, and
  they and their membership active and not held; a team closed or withheld meanwhile ends nothing,
  and a read that failed is an error, never an answer. `service.MailboxesHeld` says which mailboxes
  still have a row here, live or removed until deleted for good, for the extension to drop what it
  keeps beside the others, and `service.PeopleHeld` which people still have an account here,
  whatever its state and whichever provider they sign in at, for it to forget the ones who have none.

## Migration 0008

What becomes of a schema-7 database:

| Before | After |
|---|---|
| each person | a personal workspace (`wsp_` + random hex, `created_at` the person's) and their `owner` membership, `active` |
| a mailbox with `owner_user_id` = P | in P's personal workspace, with a grant to P of all four flags, `granted_by = 'migration'` |
| a mailbox nobody owns | in the operator workspace (`wsp_operator`), without grants |
| an instance key | unchanged; reaches the operator workspace's mailboxes, over REST too |
| a person's key, its restriction rows | unchanged by 0008; reaches the mailboxes of its person's it reached (its person holds a full grant on each). A restriction to a mailbox nobody owned, which an owner could choose before, reaches nothing now: [0009](#migration-0009) takes it out |
| invites | gain `id` (`inv_` + random hex, unique), `workspace_id` (`NULL`; `ON DELETE SET NULL`) and `workspace_role` (`''`) |
| `users.role` | unchanged; read as the instance role |
| `meta`, `credentials`, `oauth_pending`, `folders`, `messages`, `parts`, `bodies`, `messages_fts`, `attachment_blobs`, `drafts`, `sends`, `api_keys`, `api_key_accounts`, `events`, `webhooks`, `webhook_deliveries`, `sessions` | untouched, row for row and value for value |

The smallest real shape (one owner, the mailboxes they connected, no keys) ends with one personal
workspace, the same mailboxes in it and a full grant on each; the owner's console shows what it
showed. A server with more people also sees two changes of behaviour, both intended: an owner no
longer sees the CLI's mailboxes in the console, and an instance key no longer reaches a person's
mailbox over REST (one restricted only to people's mailboxes now reaches nothing, and is listed by
`apikey list` for the operator to revoke).

The file, in outline (the real `accounts_new` repeats every column of today's `accounts` with its
type, default and `CHECK`, as `sqlite_schema` holds it after 0007):

```sql
-- migration: rebuild
CREATE TABLE workspaces (
  id         TEXT PRIMARY KEY,
  kind       TEXT NOT NULL CHECK (kind IN ('personal','team','operator')),
  source     TEXT NOT NULL DEFAULT 'local' CHECK (source IN ('local','platform')),
  name       TEXT NOT NULL DEFAULT '',
  person_id  TEXT UNIQUE REFERENCES users(id),
  created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL,
  CHECK ((kind = 'personal') = (person_id IS NOT NULL))
);
CREATE UNIQUE INDEX workspaces_one_operator ON workspaces(kind) WHERE kind = 'operator';
CREATE TABLE workspace_members ( … );                 -- as above
INSERT INTO workspaces(id, kind, created_at, updated_at) VALUES ('wsp_operator', 'operator', unixepoch(), unixepoch());
INSERT INTO workspaces(id, kind, person_id, created_at, updated_at)
  SELECT 'wsp_' || lower(hex(randomblob(8))), 'personal', id, created_at, created_at FROM users;
INSERT INTO workspace_members(workspace_id, user_id, role, status, created_at, updated_at)
  SELECT id, person_id, 'owner', 'active', created_at, created_at FROM workspaces WHERE kind = 'personal';

CREATE TABLE accounts_new (
  id TEXT PRIMARY KEY,
  workspace_id TEXT NOT NULL REFERENCES workspaces(id),
  email TEXT NOT NULL COLLATE NOCASE,                  -- no longer UNIQUE on its own
  …every other column of accounts, unchanged…,
  UNIQUE (workspace_id, email),
  UNIQUE (id, workspace_id)                            -- the parent key of mailbox_access
);
INSERT INTO accounts_new(rowid, id, workspace_id, email, …)
  SELECT a.rowid, a.id,
         coalesce((SELECT w.id FROM workspaces w WHERE w.person_id = a.owner_user_id), 'wsp_operator'),
         a.email, …
    FROM accounts a;                                   -- every column named, never SELECT *
DROP TABLE accounts;
ALTER TABLE accounts_new RENAME TO accounts;
CREATE INDEX accounts_owner ON accounts(owner_user_id);
-- triggers: workspace_id never changes; owner_user_id IS NULL exactly in the operator workspace

CREATE TABLE mailbox_access ( … );                     -- as above
CREATE INDEX mailbox_access_user ON mailbox_access(user_id);
CREATE INDEX mailbox_access_member ON mailbox_access(workspace_id, user_id);
INSERT INTO mailbox_access(account_id, workspace_id, user_id, read, act, send, manage, granted_by, created_at, updated_at)
  SELECT id, workspace_id, owner_user_id, 1, 1, 1, 1, 'migration', created_at, created_at
    FROM accounts WHERE owner_user_id IS NOT NULL;

ALTER TABLE invites ADD COLUMN id TEXT NOT NULL DEFAULT '';
UPDATE invites SET id = 'inv_' || lower(hex(randomblob(8)));
CREATE UNIQUE INDEX invites_id ON invites(id);
ALTER TABLE invites ADD COLUMN workspace_id TEXT REFERENCES workspaces(id) ON DELETE SET NULL;
ALTER TABLE invites ADD COLUMN workspace_role TEXT NOT NULL DEFAULT ''
  CHECK (workspace_role IN ('', 'owner', 'admin', 'member'));
-- a team that goes takes its invites still waiting; a used one stays, without its team
CREATE TRIGGER workspaces_unused_invites BEFORE DELETE ON workspaces
BEGIN DELETE FROM invites WHERE workspace_id = OLD.id AND used_at = 0; END;
```

A team is deleted only with its last member (`user delete`). Its used invites are other people's
records of how they arrived, and stay, detached from it (`workspace_id` `NULL`, `workspace_role`
kept), until those people go; an unused one would read as an instance invite, so it goes first,
in `workspace.DeletePersonTx` and in the trigger alike.

`rowid` is copied so the rows come out of the rebuild exactly as they went in. The children of
`accounts` (`credentials`, `oauth_pending`, `folders`, `messages`, `drafts`, `sends`,
`api_key_accounts`) name it as `REFERENCES accounts(id)`, by name, so they refer to the new table
once it carries the name. No trigger or view mentions `accounts`; the only index is
`accounts_owner`, recreated, and the `UNIQUE` constraints bring their own.

## Migration 0009

A rebuild adds tables and rows and never removes or changes a row that was there (the runner's own
guard), so what a schema-7 database may hold that 0008 cannot carry over as it is goes into an
ordinary migration after it, `0009_workspaces_after.sql`, applied in the same upgrade:

| Before | After |
|---|---|
| a person's key restricted to a mailbox nobody owned (an owner could choose one under schema 7; it is the operator's now, which no person reaches) | that restriction row deleted, as losing `read` takes a mailbox out of a person's keys at run time; a key left with none is revoked by 0005's trigger, never widened to every mailbox. A key with a mailbox of its person's left keeps it |
| an instance key restricted to a person's mailbox | unchanged: it reaches nothing, and `apikey list` shows it for the operator to revoke |
| a server nobody has signed up to, with instance invites waiting and none of them an owner's | the oldest of them becomes an `owner` invite |

The last row is the quick start of earlier releases: `user invite --bootstrap` without `--role`
made a `member` invite, and the first sign-up became an owner whatever it said. That rule is gone
([conflict 6](#conflicts-and-resolutions)); a server upgraded between that invite and its first
sign-up would otherwise be left without an owner. Under schema 7 whoever signed up first would have
been the owner; the migration picks the invite the operator made first, which the old quick start
made for themselves. A server with people and no active owner (the last one deleted with `--force`,
say) is not changed: the daemon says so at start, and the operator invites one, with an address
that has no account yet.

## Migration 0011

`0011_team_mailboxes.sql`, an ordinary migration in one transaction with foreign keys on: three
columns added to `accounts` (`sync_consent_version`, `sync_enabled_via`, `linked_by`), rows
updated, two triggers replaced, three added, nothing dropped but 0008's two linker triggers. What
becomes of a schema-10 database:

| Before | After |
|---|---|
| a personal mailbox | unchanged; `linked_by` = its person. The new rule on `owner_user_id` runs over every row (`UPDATE accounts SET owner_user_id = owner_user_id`): one naming another person than its workspace's fails the migration, which then changes nothing |
| a team mailbox whose linker is active and agreed to sync | its linker's consent becomes the team's, with its date and revision (`sync_enabled_at`, `sync_consent_version`), `sync_enabled_by` = the linker and `sync_enabled_via = 'migration'`: bound to them until an owner or an admin confirms it ([Consents](#consents)); `owner_user_id` `NULL`, `linked_by` = the linker. It keeps syncing |
| a team mailbox whose linker agreed and is **disabled** | no consent copied: stopped, its index kept as it was, bound to them (`sync_enabled_by`, `migration`), so deleting them deletes it; listed by the daemon at start, as one to turn on again (or off, or remove) while someone else reads it, and otherwise as one nobody can read, which can only be removed or turned off |
| a team mailbox whose linker never agreed, or withdrew | no consent; sync stays off, with the empty index the withdrawal left |
| an operator mailbox | unchanged |
| the linker's grant | kept, as an ordinary grant |
| an owner's or an admin's grant | `manage` taken away (the role gives it); a grant of `manage` alone deleted |
| a member's grant | unchanged, `manage` included |
| an invite waiting whose creator could not make it now: deleted (schema 10 blanked `created_by` and left the invite pending); a `usr_` creator no longer active; an instance invite from someone no longer an instance owner; a team invite from someone no longer an active owner of the team, or an admin of it for a role other than member | expired (`expires_at` = the migration's time); the sweep deletes it 30 days on. `cli` and `key:` creators untouched |
| sessions, keys, consents of people, everything else | untouched, value for value |

New triggers: a mailbox names a person exactly when it is in that person's personal workspace
(`accounts_person_on_insert`, `…_on_update`); a stored `manage` is refused for an owner or an admin
(`mailbox_access_manage_insert`, `…_update`); a member made an owner or an admin loses a stored
`manage`, and a grant that held nothing else (`workspace_members_promoted`).

The hosted service's shape — one person, two personal mailboxes, no team — changes no team row:
the two grants keep `read`, `act` and `send`, with `manage` from the role, and the consents stay as
they were. The tests in `internal/store/migrate_eleven_test.go` dump every table before and after,
on that shape and on a self-hosted one with teams, and compare them value by value except the
columns named.

## Migration 0012

`0012_workspace_keys.sql`, an ordinary migration in one transaction with foreign keys on: two
columns added to `api_keys` (`workspace_id`, `origin`), the table `key_access`, three indexes (keys
by workspace and by creator, sends by who sent them), rows updated and moved, 0005's trigger on
`api_key_accounts` dropped and created again as it was around the move, and the triggers of
[API keys](#api-keys) added. What becomes of a schema-11 database:

| Before | After |
|---|---|
| an instance key (`user_id NULL`) | `workspace_id = 'wsp_operator'`; nothing else changes, its restriction rows included (one restricted to a person's mailbox still reaches nothing) |
| a person's key made for chosen mailboxes, live | `origin = 'person'`; a `key_access` row for each chosen mailbox its person reads now (an active grant with `read`, as an active member, active on the instance) with `read`, `act` where the key was `write` and its person held `act`, never `send`, `granted_by = 'migration'`; a chosen mailbox its person no longer reads is left out: nothing it could do yesterday is widened |
| a person's key made for every mailbox of theirs, live | `origin = 'person-all'`; a row for every mailbox its person reads now, the same way. Mailboxes linked later are not added: an owner or an admin who reads one adds it |
| a revoked or expired person's key | mapped the same way, with the mailboxes it was made for, for the record; it reaches nothing |
| its workspace | the one its mailboxes are in; its person's personal workspace when it has none; `NULL` (carried over) when they span several, with `expires_at` brought within 365 days. A team may end up with more than 20 live keys this way (each person could hold 20): they do not count toward its limit |
| a person's key nobody agreed to the key terms through (`terms_version ''`: made for them by an administrator, or before keys had terms), refused everywhere since phase 4 | revoked, holding nothing, in its person's personal workspace whatever it reached: a team never sees a key made for one of its members, and the key goes with that workspace when its person is deleted, as it went with them before ([conflict 26](#conflicts-and-resolutions)) |
| `api_keys.user_id` | `NULL` everywhere; the column stays, since dropping it takes a rebuild, and a trigger refuses anything else. `created_by` keeps who created each key |
| `api_key_accounts` | only the operator keys' rows |
| everything else | untouched, value for value |

A person's key in a team where its person is a plain member becomes that team's key all the same:
listed to its owners and admins, revocable by them; only creating new ones is closed to members.
The hosted service's shape — one person, two personal mailboxes, one key whichever it is — keeps
the key working on what it reached: the person's key goes into their personal workspace with both
mailboxes, an instance key stays the operator's, a revoked one stays revoked. The tests in
`internal/store/migrate_twelve_test.go` dump every table before and after, on that shape (each kind
of key) and on a self-hosted one with teams and keys of every kind, and compare them value by
value except the columns named.

## Migration 0014

`0014_mailbox_keys.sql`, an ordinary migration: the two tables of
[Mailbox keys and sealed grants](#mailbox-keys-and-sealed-grants), their triggers and indexes, and
nothing else. No row of a schema-13 database changes, and **every mailbox stays without a key**,
read by the flag as before, until a person who reads it and has enrolled writes its first key from
the console (section 12.14): right after their next sign-in, while it counts as a step-up, or
from the mailbox behind a step-up, never on reopening an older session. From that first key on, a
member who held the flag without an account key (one who has not enrolled) waits for the key until
a reader supplies it once they enrol. Operator mailboxes stay without a key. The tests in
`internal/store/migrate_fourteen_test.go` hold every table's rows and columns as they were, both
new tables empty, and each refusal of the schema.

## Migration 0016

`0016_fixed_workspaces.sql`, an ordinary migration: one trigger, `workspaces_fixed`, which refuses
any update that changes a workspace's `kind`, `source` or `person_id`, and nothing else. No row of
a schema-15 database changes; nothing ever changed those columns, and a team's name still changes.
What deleting a person takes with them depends on a team's source (see
[The workspace source](#the-workspace-source)), so a source that could change would move a team
from one side of that rule to the other. The tests in `internal/store/migrate_sixteen_test.go`
hold every table's rows as they were and each refusal.

## Migration 0018

`0018_suspended_people.sql`, an ordinary migration: one column, `users.suspended_at`, the moment an
extension suspended the person, 0 otherwise, with a CHECK that a suspended person is disabled
(`suspended_at = 0 OR status = 'disabled'`). No row of a schema-17 database changes: every person
keeps their status, and a person disabled before stays disabled here. `status = 'disabled'` now
means "not active", disabled here or suspended, so every rule that reads `status = 'active'`
refuses a suspended person with nothing changed in it (see
[People on the instance](#people-on-the-instance)). The tests in
`internal/store/migrate_eighteen_test.go` hold every table's rows as they were and the CHECK's
refusals.

## Migration 0019

`0019_closed_teams.sql`, an ordinary migration: one column, `workspaces.closed_at`, 0 while a team
is open, with a CHECK that only a team closes, and the triggers that give nothing in a closed team
(`accounts`, `mailbox_access` and `key_access` inserts and flags going from 0 to 1,
`mailbox_keys`, `mailbox_grants`, `api_keys` and team `invites`). No row of a schema-18 database
changes: every team is open. See [Closed teams](#closed-teams). The tests in
`internal/store/migrate_nineteen_test.go` hold every table's rows and every trigger as they were,
and each refusal and what stays allowed.

## Migration 0020

`0020_removed_mailboxes.sql`, an ordinary migration: four columns on `accounts` (`removed_at`,
`removed_by`, `purge_after`, `sync_held_at`, all 0 or empty while a mailbox is live and not held),
the journal `mailbox_events` with `mailbox_event_readers`, and `notices`. Its triggers link every
mailbox live, keep a removal whole, 30 days at least, and fixed until a recovery, give nothing on a
removed mailbox (`mailbox_access`, `key_access`, `api_key_accounts`, `mailbox_keys` and
`mailbox_grants` inserts, and flags going from 0 to 1), write each journal entry once, and send a
notice only to a recorded reader, never to whoever acted. The credentials are not held: a token
refresh already under way records the refresh token the provider rotated, which a recovery needs.
No row of a schema-19 database changes: every mailbox is live. See
[Removed mailboxes](#removed-mailboxes). The tests in `internal/store/migrate_twenty_test.go` hold
every table's rows and every trigger as they were, and each refusal.

## Migration 0021

`0021_stranded_mailboxes.sql`, the second **rebuild** ([Rebuilding a table safely](#rebuilding-a-table-safely)):
`mailbox_events` gains the kind `stranded` and three columns, `cause`, `lost_user` and
`purge_after`, each held by a CHECK to the kinds that have it (a stranding always has a cause, a
sync turned off may say `bound_stopped`, only a stranding loses someone, only a removal has an end,
and always), and an index by workspace and seq. A CHECK constraint is added only by rebuilding a
table, so every row is copied with its seq, a removal recorded before taking its moment and 30
days as its end, exactly what it wrote then; `notices_to_readers`, whose body names the journal, is
dropped before the rename and written again byte for byte; the journal's AUTOINCREMENT high-water
mark is carried over as it was, and a journal never written keeps none. The trigger that writes an
entry once now keeps its cause and end too, and lets its lost person go only to nothing. Every row
keeps every value but a label the journal no longer keeps: 0020 left out only a name holding an
address, and the copy leaves out one holding the mailbox's local part too (`store.MailboxLabel`'s
rule, three characters or more, whatever the case; SQLite folds the case of ASCII only, so a label
or a local part with any other character is not kept either, nor a label whose mailbox is gone).
No other table changes. Back up before upgrading, as before any rebuild. The tests in
`internal/store/migrate_twentyone_test.go` hold every row, reader, notice and high-water mark, the
labels left out and kept, the schema but for the journal's table, index and trigger, and each
refusal.

## Migration 0022

`0022_directories.sql`, an ordinary migration: the tables `directories`, `directory_people` and
`extension_state`, the columns `workspaces.source_version` and `source_reset` and
`workspace_members.held_at`, all 0 on every row there was, and their triggers
([Following an external directory](#following-an-external-directory)). No row of a schema-21
database changes. The tests in `internal/store/migrate_twentytwo_test.go` hold every row and every
object as they were, and each refusal: a hold anywhere but in a team from another source, what a
directory revoked going down, a version falling without a recorded reset, a local workspace with a
source version, a directory's generation or cursor going back without a reset; and that a gone row
and a live one may share a subject.

## Migration 0023

`0023_workspace_changes.sql`, an ordinary migration: the table `workspace_changes` and the
triggers that mark a workspace from another source in the transaction of every change its snapshot
shows, each deleting the workspace's row and writing it again (never `INSERT OR REPLACE`, whose
clause an outer `INSERT OR IGNORE` would override), and marking on an update only when a value it
watches changes. The migration marks nothing, and no row of a schema-22 database changes. The tests
in `internal/store/migrate_twentythree_test.go` hold that, every change a snapshot shows marking its
workspace and only it, a person's deletion marking every workspace they were in through the
schema's cascade, a local workspace never marked, a mark only rising, and an outer `INSERT OR
IGNORE` still marking.

## Migration 0025

`0025_paused_mailboxes.sql`, a **rebuild** (the journal's second, after 0021; `migrate --dry-run`
says so): `accounts.sync_paused_at` and `sync_paused_by`, and `mailbox_events` rebuilt to admit
the kinds `paused` and `resumed`, with no cause, `notices_to_readers` admitting `paused` (never
`resumed`). The triggers it adds hold a pause: a mailbox is linked unpaused, a pause is recorded
whole and once (its moment never moves; its actor is only cleared, when that person is deleted),
only a live mailbox that nothing holds is paused, a team's or an operator mailbox only while its
consent stands (`accounts_pause_consent`), and only a personal mailbox is held
(`accounts_held_personal`); `accounts_change_update` now watches `sync_paused_at`.

It also turns the **recoveries' holds** into what a recovery does now. A hold is the act that set
its moment, and the two kinds are told apart by what the code allows and, where that is not
enough, by the journal: a hold on a mailbox that names no person (a team's or an operator mailbox)
is a recovery's, since the operator's turn-off of such a mailbox held nothing; so is one over an
index (a folder or a message), since the operator's turn-off deleted the index in the transaction
that held, and nothing writes a held mailbox's index; and a personal hold over no index is a
recovery's when a `recovered` entry of the mailbox bears its moment with no turn-off by the
operator journaled after it. A recovery's hold becomes, on a live mailbox whose consent stands,
its pause at the hold's moment, naming nobody (who recovered it is not on the row), and nothing on
a live one whose consent is off or on a removed one (its next recovery decides). Every other hold
stays — the operator's, or a recovery's whose entry the 90-day sweep took, over no index either
way — and reads "turned off until its person turns it on", naming nobody. A removed personal
mailbox the operator turned off while it was removed, which was not held then, is held at the
moment of that turn-off when the journal shows it after its last removal. What stays imprecise: a
recovery's hold older than the journal's 90 days stays a hold, and a personal mailbox the operator
turned off, then removed and recovered before 0025, is converted as the recovery's, since that
recovery's hold had replaced the operator's moment. `accounts_change_update` is dropped before the
conversion and written again after it, so the conversion marks no followed workspace. Schema 25
refuses every older binary: the way back is the backup taken before. The tests in
`internal/store/migrate_twentyfive_test.go` hold every table's rows, the journal's high-water mark
and its triggers, the conversion case by case, and each new trigger.

## Migration 0027

`0027_person_changes.sql`, an ordinary migration: `users.signed_out_everywhere_at`,
`accounts.connected_at` and `accounts.server_kind`, the table `person_changes` and its triggers
([What an extension reads](#what-an-extension-reads-and-the-freshness-of-an-act)), the trigger that
records a mailbox's first connection with its first credential (`credentials_connected`, which an
upsert that updates fires not), and `accounts_change_update` written again to watch every column of
a mailbox a workspace's settings show. Nobody has signed out everywhere that the schema knows of;
`connected_at` takes `created_at` only for a password mailbox with its password stored, whose row
is written only once a login with it worked, and stays 0, not known, for every other mailbox,
since an OAuth mailbox's row may have waited days for its consent and nothing kept its first
credential's moment; `server_kind` is empty until a login records it (a password mailbox's check
when it is added, every sync login when it changes). The migration marks nothing. No other value
of a schema-26 database changes. The tests in `internal/store/migrate_twentyseven_test.go` hold
every row and every object as they were but those, which mailboxes take a moment, the new
values' bounds, and every column the workspace marks watch now.

## Migration 0028

`0028_issued_keys.sql`, an ordinary migration: `api_keys.issuer` (`''` for this server's own keys;
an issued key always expires, is never the operator's, has no name, origin, restriction or last
use, the `write` scope and a person who created it, and its issuer, hash, creator, creation and
workspace never change; once revoked it is never live again, and its expiry never moves later),
and seven tables with their triggers: `issued_keys` (an issued key's id at its issuer, the version
of its record applied, whether the reset's pass listed it, its creation in microseconds, its key
terms judged once, when and how it ended, its last day of use), `issued_key_stops` (this server's
own stops, `operator` and `creator`, each on its own), `issued_key_grants` (per mailbox and use,
who gave it at the issuer and when, and whether it is held, waiting, refused with its cause or a
removed tombstone; a mailbox removed turns its held and waiting ones into tombstones, which a
recovery never brings back), `issued_key_uses` (refusals per day until reported),
`issued_key_tell` (what is owed to the issuer: a refusal, or a key held narrower than a reset's
pass listed it, one per key), `issued_key_ends` (what stays of an issued key once its row goes,
written by the delete trigger on every path, the cascade from its workspace included, and never
changed; a selector it holds is never stored again) and `directory_keys` (per issuer, its feed's
place under its directory's reset and when a page last applied, going back only with a reset). The workspace marks
(`workspace_changes`) follow `key_access`, an issued key's revocation, expiry and end, and its
stops, for a workspace from another source. No row of a schema-27 database changes. The tests in
`internal/store/migrate_twentyeight_test.go` hold every row and object as they were, each rule
above, and that a workspace deleted takes its issued keys and leaves only their selector, how and
when they ended, the stops read in that cascade.

## Migration 0029

`0029_extension_requests.sql`, an ordinary migration: `extension_requests` (a request an extension
carried for a person, by the extension's name and the request's id, its person — no foreign key,
so the record outlives their deletion by its days, as the record of changes it belongs to does —,
its act, what it did as a JSON object of counts and flags, when, in microseconds, and when the
record goes; an index on that), and `mailbox_access.raised_at` (when a flag was last added to the
row, in unix seconds; 0 for every row before it, read as raised before any request was asked). No
trigger is added or written again: the workspace and person marks already follow every write that
carries a new `raised_at` or a widening's stamp. No row of a schema-28 database changes. The tests
in `internal/store/migrate_twentynine_test.go` hold every row and object as they were, and the
record's shape. The daemon's hourly housekeeping deletes a record once its `keep_until` passed.
An extension's state is listed by prefix as a range of its primary key from this release on
(`ExtensionStateKeys`, no migration), which lists the same keys, in the same order, as the
substring compare before it, reading only those.

## Migration 0030

`0030_usage_totals.sql`, an ordinary migration (`mailserver migrate --dry-run` names it, with no
rebuild): one index, two tables and seventeen triggers, which keep what each mailbox holds under
usage rule 1 ([Storage](#storage); `store.RuleVersion` stays 1) as its rows change, so that it is
read without scanning them.

- `messages_dup_of`, on `messages(dup_of)` where `dup_of` is not `NULL`: what every delete of a
  message runs its `ON DELETE SET NULL` by, finding the copies that name it. Without it each delete
  scanned every message, and deleting a mailbox's index (a turn-off, a deletion for good) took a
  time quadratic in its messages. An index counts nothing under rule 1.
- `usage_days`: per mailbox and UTC day of `internal_date`, by floor division (a date before 1970
  falls on its own day, never on day 0), the bytes of its message rows still in their folder
  (`vanished_at = 0`) and of their parts, each value counted as rule 1 counts it. `usage_fixed`:
  per mailbox, the bytes of its folders rows and open drafts, which take no date. Both are
  `WITHOUT ROWID`.
- The triggers (`usage_*`) add or take away a row's bytes in the transaction of every write to
  `messages`, `parts`, `folders` and `drafts`, each expression written out over exactly the
  columns rule 1 counts, in their order (`usageTables`, which a test holds the text to). A message
  counts from its insert while it is live, and a part while its message exists and is live, so a
  cascade from a message never counts a part twice. A message's delete takes its own bytes and its
  parts' away before the row goes (`BEFORE DELETE`): inside a cascade a part's own delete no longer
  finds its message, and an `AFTER DELETE` on the message finds no parts. Liveness counts on its
  flip, never on every write of `vanished_at` (a refresh writes 0 again on a live row). A value
  that changes counts by the row's difference, and only where a column changed: today the length
  of a message's `flags_json`; its `dup_of` between a number (8 bytes) and `NULL` (none), both ways
  when a group is settled (a new copy pointed at its primary, a copy that becomes the primary
  pointed at nothing) and to `NULL` under `ON DELETE SET NULL`; and the length of a folder's texts,
  its `display_name`, `delim`, `attrs_json`, `role` and `role_source` as a listing writes them and
  its `sync_state`, `sync_error` and `resync_from` as a pass, a resync or a listing moves them. An
  integer column that may not be `NULL` counts 8 whatever it holds, so the folder counters the
  0001 triggers move at every message's insert, delete and change of `seen` fire nothing. A row
  moved to another mailbox or day moves its bytes, with its parts'. A draft counts while it is
  open. None marks a workspace or a person: what a sync writes is measured, never marked
  ([migration 0027](#migration-0027)).
- **No foreign key.** An upsert into a table bound to `accounts`, run by a trigger of a row the
  account's delete cascades to, fails that delete, and every deletion for good with it.
  `usage_accounts_delete`, `AFTER DELETE ON accounts`, which fires after every trigger of the
  cascade, takes the mailbox's rows instead. **No `CHECK`**, and `bytes` may be `NULL`, read as 0:
  a constraint a delta could break would refuse the write that moved it, a sync batch, an action,
  a turn-off or a deletion for good.
- **Never `INSERT OR REPLACE`** into `messages`, `parts`, `folders` or `drafts`: it fires the
  insert's trigger and not the delete's, and the totals drift. **A rebuild** of one of them, or of
  `accounts`, drops its triggers with the old table, silently, and must create its `usage_*`
  triggers again after its copy ([Rebuilding a table safely](#rebuilding-a-table-safely)).

No row of a schema-29 database changes, and both tables start empty: migrations run SQL alone, and
rule 1's terms are built in Go from `usageTables`, spelt once. `store.ReconcileUsageTotals` fills
them from every mailbox's rows at the daemon's first start after the migration, right after the
database opens and before the sync engine, the extensions and the listener, and in `mailserver
migrate` (never with `--dry-run`), which prints how many mailboxes it filled and how long it took;
run again, it says 0. The daemon checks them again daily, every 24th round of its hourly
housekeeping: `CheckUsageTotals` reads, in one read-only transaction on the reader pool, the totals
against the rule's scan of the rows, both ways and day by day (a total of 0 or `NULL` is none; a
total under the wrong day, or of a mailbox that is gone, differs), and `RepairUsageTotals`
recomputes each mailbox that differs inside the one short write that replaces its totals. A total
that drifted never stops a write: the check finds it, and says how many mailboxes and how long,
never a byte, an id, a label or an address; a check that failed is logged at error and stops
nothing. `GET /v1/me/storage` keeps its own scan, the reference the totals are checked against,
and answers as before.

A batch prepares, once in its transaction, each statement it runs for every row (`rowWriter`): a
new row and its parts, a row refreshed by a pass, a flag fetch or an action's echo, a tombstone and
a revival, a delete, a move, a copy pointed at its primary or a primary at nothing, and a listing's
writes folder by folder. SQLite compiles every trigger a statement fires each time it prepares it,
whatever their `WHEN` says, and the full-row expressions made that compilation the larger part of
a batch: prepared per row, a flag change on every one of 7 000 messages, in the one transaction a
`CONDSTORE` pass writes it in, held the single writer about 5 s where it takes under 1 s without
the triggers; prepared once, it takes about as long as without them.

The tests in `internal/store/migrate_thirty_test.go` hold every row and object of a schema-29
database as they were, the index, the two tables and the triggers as all the migration adds, the
triggers' text to `usageTables`, every trigger on its table, and the first reconcile to
`store.Usage`, mailbox by mailbox; [Tests](#tests) lists the rest.

## Going back

Schemas 10 to 14 are refused by an older binary like any newer one: going back past 0012 is the
backup taken before the upgrade, restored with the binary of its time. Going back past 0013 or 0014
is the same, and loses what they hold: past 0014 every mailbox key and grant written since (the
mailboxes are read by the flag again, and the console writes their first keys again after a
sign-in); past 0013 every account key, so everyone who enrolled signs in with a reset invitation.

From the release of 0008 on the runner refuses a database whose `user_version` is past the last migration
the binary embeds (`store.ErrSchemaTooNew`): `Open`, `mailserver migrate` and
`mailserver migrate --dry-run` say which schema the database is at and which the binary knows, and
stop. A binary rolled back alone would read and write a schema it does not know.

Binaries from before 0008 have no such guard. One started on a migrated database opens it, creates
people without a personal workspace and fails to link any mailbox (`accounts.workspace_id` is
required). Never roll the binary back alone past 0008: going back is the backup taken before the
upgrade, restored with the binary of its time. Should it have happened, the next start of a
current binary gives those people their personal workspace (see
[The workspace source](#the-workspace-source)) and says so in the log.

## Rebuilding a table safely

`accounts.email` is `UNIQUE` inline (0001), and SQLite drops a constraint only by rebuilding the
table. Every migration so far was `ALTER`-only for this reason: migrations run inside a transaction
on a connection with `foreign_keys` on, where `DROP TABLE accounts` is an implicit `DELETE` that
cascades into credentials, folders and messages. `PRAGMA foreign_keys` cannot be changed inside a
transaction (it is silently ignored there), so the runner gains a second procedure, SQLite's own
for "other kinds of table schema changes", for a migration whose first line is
`-- migration: rebuild`:

1. Take the writer's one connection for the whole procedure (`Writer().Conn`), so the pragmas and
   the transaction run on the same connection. At `Open` and in `mailserver migrate` nothing else
   is connected: the reader pool opens after migrating, and the lock keeps a daemon away.
2. Outside any transaction, `PRAGMA foreign_keys = OFF`, and read it back: anything but `0` stops
   here. `PRAGMA legacy_alter_table` is read back too and must be `0`.
3. `BEGIN IMMEDIATE`.
4. Count the rows of every table in `sqlite_schema` (FTS5's shadow tables included).
5. Run the migration: create the new table, copy with every column named, drop the old one, rename
   the new one into its place, recreate indexes and triggers (and views, were there any; the runner
   refuses a rebuild while a view names the table). For `messages`, `parts`, `folders`, `drafts`
   and `accounts`, that includes their `usage_*` triggers ([migration 0030](#migration-0030)),
   which a test fails without.
6. `PRAGMA foreign_key_check`: any row fails the migration.
7. Count again: every table that existed before must hold exactly as many rows. A rebuild adds
   tables and rows; it never loses one.
8. `PRAGMA user_version = N`, in the same transaction.
9. `COMMIT`; on any failure before it, `ROLLBACK`, and the database is as it was.
10. Whatever happened, `PRAGMA foreign_keys = ON`, read back, before the connection goes back to
    the pool. A process that dies midway loses nothing: the transaction was never committed, and a
    new connection gets `foreign_keys(1)` from the DSN.

Never the other shape, renaming the old table aside first: with `legacy_alter_table` off (the
default), `ALTER TABLE accounts RENAME TO accounts_old` rewrites every child's foreign key to point
at `accounts_old`, and dropping that afterwards orphans them all.

`mailserver migrate --dry-run` says which pending migration rebuilds a table. A backup before
upgrading to a release with one is the operator's ordinary precaution (`mailserver backup`, or a
copy of the data directory with the daemon stopped).

Guards against a future mistake: a test reads every migration and fails when one without the
rebuild line drops a table that another table references (the 0002 drop of `oauth_pending`, a child
with no children of its own, is the one exception, named in the test).

## Tests

Test names state the guarantee. At least:

- What an extension reports of a workspace's settings and a person's own (migration 0027): the
  migration's in `internal/store/migrate_twentyseven_test.go`
  (`TestMigrationTwentySevenAddsThePersonMarksTheSignOutRecordAndTheFirstConnectionAndChangesNothingElse`,
  `TestAWorkspaceIsMarkedWhenAMailboxsReasonAttributionAgreementPauseSentCopyOrServerKindChanges`);
  the store's marks in `personchanges_test.go` and `settingsmarks_test.go`
  (`TestAPersonIsMarkedWhenANoticeIsGivenDismissedWithdrawnOrSwept`,
  `TestAPersonIsMarkedWhenANoticeGoesWithItsJournalEntryOrItsClosedPersonsMailboxes`,
  `TestAPersonNoIdentitySignsInIsNeverMarked`, `TestADeletedPersonsMarkGoesWithThem`,
  `TestPersonChangesListEachPersonOnceAtTheirLastMark`,
  `TestAMailboxsSyncBookkeepingFoldersAndMessagesMarkNothing`); the sign-out's in
  `internal/auth/sessions_test.go` (`TestSigningOutEverywhereRecordsItsMomentInTheSameWrite`,
  `TestSigningOutOfOneSessionOrChangingThePasswordRecordsNoSignOutEverywhere`); what a login found
  the server to be and when a mailbox first connected, in `internal/account/serverkind_test.go`,
  `internal/sync/serverkind_test.go` and `cmd/mailserver/rewrap_test.go`
  (`TestAPasswordMailboxRecordsWhatItsServerIsWhenItIsAdded`,
  `TestASyncLoginRecordsWhetherTheServerIsGmailsAndWritesOnlyOnAChange`,
  `TestAMailboxKeepsTheMomentItFirstConnectedThroughAReauthorization`,
  `TestARewrapKeepsTheMomentEachMailboxFirstConnected`); the workspace's read in
  `internal/workspace/settings_test.go` and `personmarks_test.go`
  (`TestTheSettingsReadTheSnapshotsMailboxesInItsOrder`, `TestASettingsReadNeverCarriesAnAddress`,
  `TestASettingsReadSaysWhenAListIsOverItsBoundAndReadsTheOtherWhole`,
  `TestARemovedMailboxKeepsItsIndexExactlyWhileFoldersOrMessagesRemain`,
  `TestALocalLeaveAndRejoinMarkTheHoldersOfTheirNoticesOnceAndCommit`); the service's in
  `internal/service/settings_test.go` and `personsettings_test.go`
  (`TestAWorkspaceReportReadsItsSnapshotAndItsSettingsAtOneMoment`,
  `TestAWorkspaceReportTooLargeForItsSnapshotStillReadsItsSettings`,
  `TestEveryStateReasonMapsToOneReasonCodeAndOnlyOnAnErrorOrANeedsReauth`,
  `TestAMailboxFilesItsSentCopyInTheReportExactlyWhereTheSendPathWould`,
  `TestARemovedMailboxSaysItsEndAndWhetherItsIndexIsStillThere`,
  `TestAMembersStatusIsDisabledSuspendedHeldThenActiveInThatOrder`,
  `TestAClosedTeamIsClosedBeforeItIsWithheldAndNobodyLinksInEither`,
  `TestAPersonsNoticesComeFromTheJournalsLabelAndHintNeverFromTheAddress`,
  `TestANoticesActorIsKnownOnlyWhileTheyAreAMemberOfItsWorkspace`,
  `TestOnlyAnOwnerOrAnAdminIsTheActorOfATeamMailboxsNoticeThatNamesOne`,
  `TestAPersonHoldingSeveralNoticesOfOneMailboxOrOneActorIsMarkedOnceAndEveryWriteSucceeds`,
  `TestAFirstSignInThroughAnIdentityMarksTheNewPerson`, and the rest).
- Pausing one mailbox's sync (migration 0025): the migration's in
  `internal/store/migrate_twentyfive_test.go` (`TestMigrationTwentyFiveRebuildsTheJournalAndPausesOnlyWhatARecoveryHeld`,
  `TestMigrationTwentyFiveTurnsARecoverysHoldIntoItsPauseAndKeepsTheOperators`, and one per trigger);
  the store's in `syncpause_test.go` and `syncpause_index_test.go`
  (`TestAPausedMailboxIsNotSyncedButItsIndexStillFollowsActions`,
  `TestASyncBatchInFlightWhenThePauseCommitsStoresNothing`,
  `TestEveryEndOfAConsentEndsThePauseAndWithdrawsItsNotices`,
  `TestATeamResumeRecordsTheTeamsAgreementByTheResumer`); the account's
  (`TestARecoveredMailboxComesBackPausedByWhoeverRecoveredIt`,
  `TestARecoveredMailboxWhoseConsentIsOffComesBackOff`, `TestARecoveryKeepsTheOperatorsHold`,
  `TestAPausedMailboxsConsentAlwaysStands`); the workspace's
  (`TestDeletingAPersonForgetsWhoPausedAMailboxAndKeepsThePause`); the service's
  (`TestATeamsOwnersAndAdminsPauseAndResumeItsMailboxButAMemberCannot`,
  `TestATeamResumeNamesTheCurrentSyncTextAndAgreesForTheTeam`,
  `TestAPausedMailboxIsStillSearchedOpenedActedOnAndSentFrom`,
  `TestAFolderBehindTheServerOnAPausedMailboxSaysResumeSyncToCatchUp`,
  `TestAnEditionThatDoesNotOfferThePauseRefusesItAndNeverARecoveryOrAResume`, the freshness sites
  `PauseMailboxSync` and `ResumeMailboxSync`); the engine's
  (`TestAPausedMailboxHasNoWorkerAndKeepsItsInteractiveConnectionBetweenCalls`,
  `TestAResumedMailboxCatchesUpFromWhatItKept`); the routes'
  (`TestTheSyncPauseRoutesAnswerTheMailboxsSync`, the contract fixtures); the command line's
  (`TestServeOffersPausingOneMailboxsSync`, `TestTheOperatorRecoversAMailboxPausedAndResumesIt`,
  `TestHeldLinesNameNoActor`); MCP's (`TestListAccountsSaysAPausedMailboxIsSearchableButNotUpdated`);
  and the console core's `contract.spec.ts` (the five fixtures under their guards). The open
  console's screens of a pause, and their specs, went with it.

- Visibility: `TestAMemberWithoutAGrantCannotSeeTheMailbox` over REST, the event stream, the long
  poll and storage, and over MCP, which takes keys only,
  `TestAKeyHoldingNothingReachesNothingUntilAReaderGivesItAMailbox`;
  `TestAnOwnerOrAdminManagesEveryTeamMailboxAndReadsNone` (the service, every path) with
  `TestAnOwnerOrAdminSeesATeamMailboxsCardAndReadsNoneOfItOverREST` and
  `TestAnOwnerOrAdminReadsNoTeamMailboxThroughTheirKey` (MCP);
  `TestOwnersAndAdminsSeeEveryTeamMailboxsCardAndReadNone` (the SQL rule);
  `TestOnlyAnOwnerOrAdminWhoReadsPassesRead`; `TestAnAdminTurnsOnSendForAnyoneAndActForAReader`;
  `TestManageIsStoredForMembersOnlyAndOwnersAndAdminsManageByRole`;
  `TestAGrantOnlyGoesToAnActiveMemberOfTheMailboxesWorkspace`;
  `TestAnotherWorkspacesMailboxIsNotFoundNeverForbidden`;
  `TestOnlyOwnersAndAdminsSeeMembersAndTheDirectory`.
- Naming a mailbox, in `internal/service/rename_test.go`: `TestAPersonRenamesTheirOwnPersonalMailbox`,
  `TestATeamsOwnersAndAdminsRenameItsMailboxesByTheirRole`,
  `TestAMemberRenamesATeamMailboxOnlyWithAStoredManage`,
  `TestAMemberWhoSeesAMailboxWithoutManageIsNotAuthorizedToRenameIt`,
  `TestAMailboxTheCallerCannotSeeIsNotFoundToARename`, `TestARemovedMailboxIsNeverRenamed`,
  `TestNothingInAClosedOrWithheldTeamIsRenamed`, `TestAnAPIKeyNeverRenamesAMailbox`,
  `TestTheOperatorRenamesOperatorMailboxesAndNoOther`, `TestARenameTrimsTheNameAndAnEmptyOneClearsIt`,
  `TestANameTooLongOrWithAControlCharacterIsRefusedAndNothingChanges`,
  `TestALinkOrAnAddCarryingANameTheRenameRefusesIsABadRequestAndStoresNothing`,
  `TestAMailboxsNameIsStoredTrimmedWhereverItIsGiven`,
  `TestARenameMarksAFollowedWorkspaceChangedAndAsksTheFreshnessHookNothing`; through an extension
  `TestARenameThroughAnExtensionRunsOnceAndAnswersItsFirstOutcomeAfter`,
  `TestARenameThroughAnExtensionToTheNameAMailboxHoldsIsRecordedAsANoOp`,
  `TestARenameThroughAnExtensionRefusesWhatASessionsRenameRefusesAndRecordsNothing`,
  `TestAMemberHoldingManageRenamesThroughAnExtensionAsInASession` and
  `TestARenameThroughAnExtensionMarksAFollowedWorkspaceChangedAndAsksTheFreshnessHookNothing`, and
  the label it would leave
  `TestTheLabelARenameWouldLeaveIsTheNameButOneThatSaysTheAddressAndWritesNothing` and
  `TestTheLabelARenameWouldLeaveIsRefusedWhereTheRenameIs`; the
  repository's `TestARenameWhoseCheckRefusesChangesNothing`,
  `TestARemovedMailboxIsNotFoundToARename` and
  `TestARenameARequestDecidesIsRecordedInItsWriteAndANameHeldAlreadyAsChangingNothing`; over REST
  `TestRenamingAMailboxIsAPatchOfItsDisplayNameAnsweredAsAGet` and the fixture `account_renamed`; the
  command line's `TestAccountRenameSendsTheNameAndPrintsTheMailbox`.
- A new password, and one refused: `internal/service/password_test.go` (who gives one, what a
  refused or unchecked one leaves, the interactive slot, `TestManageLostDuringTheCheckStoresNothing`,
  `TestANewPasswordKeepsThePauseTheHoldTheConsentTheIndexTheKeyAndTheGrants`,
  `TestAMailboxTakesOnlyAFewRefusedPasswordsAndThenWaits`, `TestNoLogOrErrorCarriesTheNewPassword`,
  `TestOnlyWhoManagesAMailboxReadsItsLogin`), the
  registry's `internal/account/password_test.go`, the rule and its marks in
  `internal/store/passwordrefused_test.go`
  (`TestAPasswordIsRefusedOnlyAfterTwoRefusedLoginsInARow`,
  `TestAFollowedWorkspaceIsMarkedOnceWhenAPasswordStartsBeingRefusedAndOnceWhenItStops`), the
  report's `TestAMailboxWhosePasswordIsRefusedIsReportedNeedsReauthAndStaysActive`, the engine's
  `TestANewPasswordEndsTheLongWaitAtOnce` and
  `TestALoginRefusedAcrossANewPasswordIsNotCountedAgainstIt`; over REST `internal/api/password_test.go` and the fixture
  `account_password_refused`; the command line's `cmd/mailserver/account_password_test.go`.
- An owner's access (platform decision 0060), in `internal/service/owneraccess_test.go`:
  `TestAnAdminCannotGiveAnOwnerAnyFlag`, `TestAnAdminCannotTakeAFlagFromAnOwnerNorAllTheirAccess`,
  `TestAnOwnerStillChangesAnotherOwnersAccess`, `TestAnAdminStillChangesAnAdminsAndAMembersAccess`,
  `TestAnAdminsChangeIsRefusedInItsWriteWhenItsTargetBecameAnOwnerMeanwhile`,
  `TestAnAdminsRefusedChangeOfAnOwnersAccessAsksTheFreshnessHookNothing`,
  `TestTheOperatorStillRevokesAnOwnersFlags`, `TestAnAdminStillHandsAWaitingOwnerTheMailboxKey`;
  over REST `TestAnAdminChangingAnOwnersAccessIsAForbiddenAnswer`.
- Links and team mailboxes: `TestTheSameAddressInTwoWorkspacesIsTwoIndependentMailboxes`;
  `TestAnAddressIsLinkedOnceInAWorkspace`;
  `TestATeamMailboxNamesNoPersonAndItsLinkerHoldsReadActAndSend`;
  `TestAnOwnerLinksAnOAuthTeamMailboxCompletesItAndOnlyTheyCanComplete`;
  `TestRemovingAMailboxNeedsItsIdRepeated`.
- Removed mailboxes: `TestOnlyAnOwnerRemovesATeamMailbox`;
  `TestAnAdminMayAbandonOnlyTheirOwnLinkThatNeverConnected`;
  `TestAMailboxThatNeverConnectedIsDeletedAtOnce`; `TestARemovedMailboxIsGoneForEveryUse`;
  `TestARemovedMailboxIsNeverDialledNorRefreshed`; `TestAGrantFinishingAfterRemovalStoresNothing`;
  `TestRemovingStopsAConsentAttemptAndItsRedirectFindsNothing`;
  `TestRemovingDeletesWhatKeysHeldAndNeverWidensAnInstanceKey`;
  `TestRelinkingARemovedAddressIsAConflict`; `TestReadersAreToldOnceAndTheActorIsNot`;
  `TestTurningOffATeamMailboxsSyncTellsItsOtherReaders`;
  `TestRecoveringIsAnOwnersWithinThirtyDays`;
  `TestARecoveredMailboxStaysOffUntilSomeoneWhoMayTurnsItOn`;
  `TestRecoveryRestoresQualifyingReadersButNoKeyAccess`;
  `TestDeletingForGoodIsForAnOwnerOrTheOperatorAndOnlyOfARemovedMailbox`;
  `TestTheSweepPurgesOnlyPastThirtyDays`, `TestHousekeepingPurgesRemovedMailboxesPastTheirThirtyDays`;
  `TestClosingAPersonPurgesTheirRemovedMailboxesAtOnce`; `TestAPurgedMailboxLeavesNothingOnDisk`;
  `TestARemovedMailboxKeepsProtectingItsLastReaderUntilItsPurge` and
  `TestThePurgeEndsARemovedMailboxsProtection` (the repository and the service, by its owners and
  by the sweep), `TestARemovedMailboxStillReachesNobody`,
  `TestClosingTheLastKeptReaderOfARemovedTeamMailboxNeedsForceAndStrandsIt`,
  `TestClosingTheLinkerOfARemovedBoundTeamMailboxNeedsForce`,
  `TestATeamsAdminSeesOnlyTheIdOfARemovedMailboxThatProtectsSomeone`,
  `TestClosingASuspendedPersonIsAskedAboutARemovedMailboxTheyWouldRead`,
  `TestAResetOfARemovedTeamMailboxsLastKeptReaderNeedsForceUntilItsPurge`,
  `TestEndingTheMembershipOfARemovedMailboxsLastKeptReaderIsHeldOrStrandsIt`;
  `TestADeletedMailboxIsNamedByItsHintOnlyWhileANoticeNeedsIt`.
- Consents: `TestATeamMailboxSyncsUnderItsWorkspacesConsent`;
  `TestATeamMailboxsConsentIsGivenOnlyToTheCurrentSyncTextAndOutlivesItsChange`;
  `TestSwitchingATeamMailboxsSyncOffDeletesItsIndexForEveryone`;
  `TestWithdrawingAPersonsSyncNeverTouchesATeamMailbox`;
  `TestATeamMailboxWithNoReaderStopsSyncing`;
  `TestAMigratedTeamConsentStopsWhenItsLinkerWithdrawsUntilTheTeamConfirmsIt` (withdrawing,
  disabled, deleted: refused without force while someone else reads it);
  `TestConfirmingAMigratedTeamConsentDetachesItFromTheLinker`;
  `TestADisabledLinkersTeamMailboxIsKeptStoppedWithItsIndex`;
  `TestDisablingSomeoneAlreadyDisabledKeepsTheIndexKeptForThem`;
  `TestATeamMailboxNobodyCanReadCannotBeTurnedOnAndStaysBound`;
  `TestMigrationElevenKeepsADisabledLinkersOwnMailboxBoundAndListsItAsReadByNobody`.
- Members and protections: `TestTheLastOwnerCannotLeaveOrBeDemoted`;
  `TestTheLastReaderCannotLoseReadBeDisabledOrRemoved`; `TestConcurrentRemovalsAlwaysKeepAReader`;
  `TestAMemberOrAdminCannotLeave`;
  `TestARoleOrStatusChangeExpiresTheInvitesThePersonCreated`;
  `TestRemovingAMemberRemovesTheirGrantsAndStopsTheirEventStream`;
  `TestDisablingAMemberRemovesTheirGrantsAndEnablingDoesNotRestoreThem`;
  `TestAnAdminCannotChangeAnotherAdmin`.
- Closure: `TestClosingAPersonNeverStopsOrRemovesATeamMailbox`;
  `TestDisablingOrDeletingTheLastReaderOnTheInstanceIsRefusedWithoutForce`, over REST
  (`TestDisablingOrDeletingTheLastReaderOverRESTNeedsForce`) and `--bootstrap`
  (`TestClosingTheLastReaderOfATeamMailboxWithBootstrapNeedsForce`), and its concurrent variant
  `TestConcurrentClosureAndRevocationAlwaysKeepAReader`;
  `TestClosingTheLastReaderOfATeamThatOutlivesThemIsRefusedWithoutForce` (its other members
  disabled), over REST and `--bootstrap`, and its concurrent variant
  `TestConcurrentlyDisablingTheOtherMembersNeverLetsTheLastReaderGoWithoutForce`;
  `TestClosingTheOnlyMemberOfATeamIsNotRefusedForItsMailbox`;
  `TestAForcedClosureLeavesAMailboxNobodyCanReadMarked`;
  `TestDeletingTheOnlyMemberOfATeamStopsItsMailboxesWorkersAndAttempts`;
  `TestDeletingAPersonLeavesNoRowThatNamesThemOrTheirMailboxes` (every form of attribution).
- Keys: `TestAnInstanceKeyReachesOnlyOperatorMailboxes` (REST and MCP);
  `TestOnlyAnOwnerOrAdminSignedInCreatesAWorkspacesKeys` (and over REST
  `TestOnlyAnOwnerOrAdminSignedInManagesAWorkspacesKeys`); `TestAKeyNeverMintsListsOrChangesAKey`;
  `TestAKeyReadsOnlyMailboxesAReaderGaveItAndAnAdminWhoReadsNothingCannotReadThroughOne` (the
  service, every path: search, message, folders, storage, the stream, the long poll, a
  subscription), over REST `TestAnAdminWhoReadsNothingCannotReadThroughAKeyOverREST` and over MCP
  `TestAnOwnerOrAdminReadsNoTeamMailboxThroughTheirKey`;
  `TestAKeyKeepsItsMailboxWhenItsCreatorLosesReadAndEveryOwnerOrAdminSeesAndRevokesIt`;
  `TestAKeyActsOnlyWithActAndTheWriteScopeUnderItsKeyTerms`;
  `TestAPersonsKeyCarriedOverActsOnlyWhileItsCreatorAllowsActionsAndNeverSends`;
  `TestAKeySendsOnlyWithTheSendFlagTheSendScopeAndConfirmAndUnderTheAddressAlone`;
  `TestAKeysSendThatMayHaveBeenDeliveredIsNeverRetried`; `TestNoKeySendsWhereTheServersKeysMayNotSend`
  (and `TestKeysSendByDefaultOnlyUnderTheDefaultKeyTermsAndAnotherEditionSaysWhetherTheyMay` in
  `internal/config`); `TestTwoKeysSendingTheSameMessageWithoutAKeyInOneMinuteEachSendTheirs`;
  `TestAKeySendsAtMostItsDailyLimit`; `TestAKeyNeverReachesAnotherWorkspace`;
  `TestRemovingDisablingOrDeletingTheCreatorRevokesTheirKeysButADemotionDoesNot` (and in
  `internal/workspace` and `internal/auth`);
  `TestAWorkspaceHoldsAtMostTwentyLiveKeys`,
  `TestThePersonsKeysTheUpgradeMovedIntoATeamDoNotCountTowardItsTwentyLiveKeys`;
  `TestAHeldKeySeesWhatItHoldsChangeAtOnce`,
  `TestAHeldSessionSeesAMailboxTakenOutOfItsKeyAtOnce` (MCP) and
  `TestAKeysStreamStopsCarryingAMailboxTakenOutOfIt` (SSE);
  `TestACarriedOverKeyGainsNothingAndIsRevokedWithItsLastMailbox`.
- Why a key stopped, and recoveries: `TestEveryWayAKeyStopsSaysWhy`,
  `TestTheKeyListingsSayWhyAKeyStopped`, `TestOnlyAReasonAKeyStopsForStopsAPersonsKeys` and
  `TestASessionARecoveryEndedCreatesNoKey` (the service); `TestRevokingKeysCreatedBeforeATimeLeavesTheLaterOnes`,
  `TestARecoveryStopsTheKeysThePersonCreated`, `TestAResetStopsTheKeysThePersonCreated` and
  `TestAPasswordChangeKeepsThePersonsKeys` (`internal/auth`); `TestTheKeyListSaysWhyAKeyStopped`
  (`mailserver apikey list`); `TestMigrationSeventeenAddsTheStopReasonAndChangesNothingElse`,
  `TestTheSchemaRefusesAKeyThatStopsWithoutSayingWhy` and `TestWhyAKeyStoppedNeverChanges`
  (`internal/store`, migration 0017).
- Events: `TestAStreamFollowsAccessAsItChanges`;
  `TestAStreamOfEverythingOutlivesTheLossOfEveryMailboxItRead`;
  `TestASendFinishedReachesOnlyItsSender`.
- Subscriptions and storage: `TestSubscribingToAnInboxNeedsReadAccessToIt`;
  `TestASubscriptionToAnInboxTheKeyCanNoLongerReadIsDropped`;
  `TestStorageCountsOnlyTheMailboxesTheCallerMayRead`.
- Consent attempts: `TestAConsentFinishingAfterItsStarterStoppedManagingTheMailboxStoresNoGrant`;
  `TestLosingManageOfAMailboxEndsTheConsentAttemptsStartedOnIt`;
  `TestAnAttemptThatEndsWithWhatItsStarterMayDoIsSaidByTheMailboxThatWaited`;
  `TestATeamHearsAtOnceThatAnAuthorizationEndedWithWhoStartedIt`;
  `TestAnAttemptFinishingWhenANewerOneIsDroppedStillSaysHowItEnded`.
- Use: `TestActingNeedsTheActorsConsentAndTheActFlag`;
  `TestAMailboxKeptStoppedWithItsIndexIsNotChangedByARefusedAction`;
  `TestAnActionCutShortWhenItsMailboxStopsSyncingNeverSaysTheServerIsUnchanged`;
  `TestAWorkspaceKeyNeverChangesAMailboxWhoseIndexCannotFollowIt`;
  `TestSendingNeedsTheSendersConsentAndTheSendFlag`;
  `TestAMessageFromASharedMailboxGoesOutUnderTheSendersName`;
  `TestASendKeyIsNeverReplayedToAnotherPerson`;
  `TestALinkRefusedInsideItsTransactionKeepsTheRefusalsCode`.
- People: `TestTheFirstSignUpIsNoOwnerUnlessInvitedAsOne`;
  `TestATeamInviteMakesANewPersonWithTheirPersonalWorkspace`;
  `TestATeamInviteSignsUpANewPersonOnlyWhenTheOperatorOrAnInstanceOwnerMadeIt`;
  `TestAMemberCannotMintAnAccountThroughATeamInvite`;
  `TestAnotherPersonsUsedTeamInviteOutlivesTheTeamDeletedWithItsLastMember`;
  `TestATeamDeletedByAnyWayTakesTheInvitesStillWaitingToJoinIt`;
  `TestAnExistingPersonJoinsByAcceptingATeamInvite`;
  `TestARefusedAcceptanceDoesNotSpendTheInvite`;
  `TestARemovedMemberCannotRejoinWithALeftoverInvite`;
  `TestLeavingATeamDeletesItsInvitesStillWaitingForThePerson`;
  `TestSigningUpSpendsTheOtherInvitesWaitingForTheAddress`.
- Source: `TestThePlatformSourceRefusesLocalChanges`;
  `TestAPersonWithoutAPersonalWorkspaceGetsOneAtStart`;
  `TestAWorkspacesKindSourceAndPersonNeverChange` and
  `TestMigrationSixteenAddsOneTriggerAndChangesNothingElse` (`internal/store`, migration 0016);
  `TestDeletingAPersonNeverDeletesATeamWhoseSourceIsNotLocal`;
  `TestATeamFromAnotherSourceKeepsItsMailboxesWhenItsLastLocalMemberGoes`;
  `TestNoCountOfLocalMembersMakesALastOwnerOfATeamFromAnotherSource`;
  `TestTheLastReaderOfATeamFromAnotherSourceIsNotClosedWithoutForce`.
- Suspension: `TestSuspendingAPersonEndsTheirSessionsKeysAndInvitesAndKeepsTheirGrants`,
  `TestASuspendedPersonReadsNothingAndWaitsForNothing`, `TestASuspendedPersonsGrantIsNeverServed`,
  `TestNobodySuppliesTheKeyToASuspendedPerson`, `TestASuspendedPersonProtectsNothing`,
  `TestResumingRestoresReadingOnlyWithTheFlagAndAGrantAtTheCurrentEpoch`,
  `TestResumingBringsBackNoKeyAndNoSession`,
  `TestASuspendedPersonsPersonalMailboxesPauseAndCatchUpOnResume`,
  `TestATeamMailboxASuspendedPersonAloneReadsWaitsForThemRatherThanForNobody` and
  `TestATeamMailboxSyncingUnderASuspendedPersonsOwnConsentPausesAndKeepsItsIndex`,
  `TestClosingASuspendedPersonAsksForTheMailboxesTheyWouldReadOnceResumed`,
  `TestDisablingASuspendedPersonStopsTheirBoundConsentAndAsksTheProtectionsAgain` and
  `TestNeitherATeamsNorTheInstancesLastOwnerHoldsUpASuspension` (the service);
  `TestADisableHereStandsOverASuspension`, `TestSuspendingSomeoneDisabledHereChangesNothing` and
  `TestAKeyStoppedBySuspensionSaysSo` (`internal/auth`);
  `TestMigrationEighteenAddsTheSuspensionAndChangesNothingElse` and
  `TestTheSchemaRefusesASuspendedPersonWhoIsActive` (`internal/store`, migration 0018).
- Migration, in `internal/store`: `TestMigrationEightKeepsEveryRowAndGivesEachPersonTheirMailboxes`
  runs every migration on a database with rows in **every** table, in the smallest shape (one
  owner with two mailboxes, no keys) and in a larger self-hosted shape (several people, one
  disabled; owned and unowned mailboxes; instance keys unrestricted, restricted to an unowned and
  to an owned mailbox; person keys, restricted and not; invites used and unused; sessions; consent
  attempts on owned and unowned mailboxes; sends with and without a person; events; webhooks and
  deliveries; drafts), dumps every pre-existing table before and after ordered by `rowid`, and
  compares them value by value (for `accounts`, every column but the new one); then checks the FTS
  index (`integrity-check` and the same `MATCH` answers),
  `PRAGMA integrity_check` and `foreign_key_check`, and that `foreign_keys` is back on: removing a
  mailbox after the rebuild still takes its credentials, folders and messages with it.
  `TestARebuildThatBreaksAForeignKeyChangesNothing` and
  `TestARebuildThatLosesARowChangesNothing` feed the runner a broken rebuild and find the database,
  and `foreign_keys`, as they were. `TestOnlyARebuildMayDropAReferencedTable` is the guard above.
  `TestMigrationNineTakesTheMailboxesTheirPersonCannotReadOutOfPersonKeys` and
  `TestMigrationNineGivesAServerNobodySignedUpToItsFirstOwner` cover 0009, and
  `TestADatabaseANewerBinaryMigratedIsRefused` the guard of [Going back](#going-back). 0011:
  `TestMigrationElevenMakesTheLinkersConsentTheWorkspacesAndLeavesPersonalMailboxesAlone` (both
  shapes, every table compared value by value), `TestMigrationElevenLeavesATeamMailboxOfADisabledLinkerStoppedWithItsIndex`,
  `TestMigrationElevenRefusesAPersonalMailboxThatNamesAnotherPerson`,
  `TestMigrationElevenTakesStoredManageFromOwnersAndAdminsOnly`,
  `TestMigrationElevenExpiresTheInvitesTheirCreatorCouldNotMakeNow` and
  `TestMigrationElevenRefusesWhatItsSchemaForbids`. 0012:
  `TestMigrationTwelveMovesEachPersonKeyIntoTheWorkspaceItReaches` (the self-hosted shape with
  every kind of key, every table compared value by value, an administrator's key for a team member
  left in that member's personal workspace),
  `TestMigrationTwelveKeepsTheSmallestShapesKey` (the hosted shape, with each kind of key),
  `TestMigrationTwelveNeverWidensAKeysActions`,
  `TestMigrationTwelveGivesAnUnrestrictedKeyWhatItReachedAndNoMore`,
  `TestMigrationTwelveCarriesOverAKeySpanningWorkspacesFrozen`,
  `TestMigrationTwelveLeavesOperatorKeysAndTheirRestrictionsAlone` and
  `TestMigrationTwelveRefusesWhatItsSchemaForbids`.
- Mailbox keys (phase 3, step 4): the one rule,
  `TestAKeylessMailboxIsReadByTheFlagAlone`, `TestAMemberWithTheFlagButNoGrantDoesNotReadAKeyedMailbox`,
  `TestTheLastReaderOfAKeyedTeamMailboxCountsOnlyGrantHolders`,
  `TestATeamMailboxWithAKeySyncsOnlyWhileSomeoneHoldsItsGrant`,
  `TestAKeyedMailboxShowsAMemberWaitingForTheKeyItsCardAndNothingToRead` and
  `TestAMemberWaitingForTheKeyIsRefusedTheAccessRoutesNotToldTheMailboxIsMissing`; writing,
  `TestAPersonLinksAMailboxWithItsKeyOnThePasswordAndTheOAuthPaths`,
  `TestALinkWithoutItsKeyOrWithAMalformedOneStoresNothing`,
  `TestAPersonWithoutAnAccountKeyCannotLinkAMailbox`, `TestALinkStoresNothingForAPersonNoLongerActive`,
  `TestReadOnAKeyedMailboxIsGivenWithTheRecipientsGrantAndRefusedWithout`,
  `TestReadIsGivenByTheFlagAloneToAMemberWithoutAnAccountKeyWhoThenWaitsForTheKey`,
  `TestOnlySomeoneWhoReadsAKeyedMailboxGivesReadOnIt`, `TestOnlySomeoneWhoReadsAKeyedMailboxGivesAKeyReadOnIt`,
  `TestAnyReaderSuppliesTheKeyToAMemberWhoWaitsForIt`,
  `TestTheFirstKeyOfAMailboxComesWithAGrantForEveryoneWhoReadsItWithAnAccountKey`,
  `TestOnlyAPersonalMailboxsPersonWritesItANewKeyAndItsOlderGrantsGo` and
  `TestAMailboxKeyIsWrittenOnce`; taking, `TestTakingReadDeletesTheGrantsInTheSameTransaction`,
  `TestDisablingAPersonDeletesTheirGrantsAndKeepsTheirFlags`,
  `TestAResetDeletesEveryGrantOfThePersonAndKeepsTheirFlags` and
  `TestAResetPersonWaitsForTheKeysOfTheirMailboxesUntilANewKeyOrAReaderGivesThemBack` (their personal
  mailbox keeps syncing meanwhile); the event stream, `TestAStreamHearsAFirstKeyTakeReadFromAReaderWithoutAnAccountKey`
  and `TestAStreamHearsTheSuppliedKeyGiveRead`; the step-up,
  `TestEveryKeyWriteNeedsAStepUpWithinTenMinutes`, `TestALinkWhoseStepUpEndedDuringItsLoginStoresNothing`
  and `TestChangingFlagsWithoutAGrantNeedsNoStepUp`; and the boundary,
  `TestNoMailboxPrivateKeyReachesTheDatabase`, `TestAKeySeesNoMailboxKeyAndWaitsForNone`,
  `TestAKeysListAccountsCarriesNoMailboxKey` (MCP), `TestTheMailboxKeyRoutesAreThinOverTheService` and
  `TestNoRouteTakesAMailboxPrivateKey` (REST, no route taking a private key).

- Closed teams: `TestAClosedTeamsMailboxesReachNobodyOwnersIncluded`,
  `TestAClosedTeamsKeysReachNothingAndWorkAgainOnReopening`,
  `TestAClosedTeamSyncsNothingAndKeepsItsIndexAndConsent`,
  `TestNothingIsLinkedKeyedGrantedOrConsentedInAClosedTeam`, `TestTheSchemaGivesNothingInAClosedTeam`,
  `TestOnlyATeamCloses`, `TestClosingATeamEndsItsWaitingInvitesAndConsentAttempts`,
  `TestReopeningATeamRestoresAccessAndSync`, `TestTheCommandLineClosesOnlyALocalTeam` (with what
  `workspace list` says), `TestAClosedTeamIsListedAsClosed`, over REST
  `TestTheOperatorClosesATeamOverRESTAndNobodyReachesItsMailboxUntilItReopens`, at start
  `TestTheDaemonSaysAtStartWhichTeamsAreClosed` and `TestTheDaemonSaysNothingOfClosedTeamsWhereNoneIs`,
  and `TestMigrationNineteenAddsTheClosedTeamsAndChangesNothingElse` (`internal/store`, migration
  0019).

- Withheld teams: `TestAnEditionThatWithholdsTeamsRefusesEveryUseOfATeam`,
  `TestWithholdingTeamsLeavesPersonalWorkspacesAsTheyWere`, `TestAWithheldTeamIsListedWithItsNotice`,
  `TestAnEditionThatWithholdsTeamsSyncsNoTeamMailboxAndKeepsItsIndex`,
  `TestAnEditionThatWithholdsTeamsKeepsTheirKeysOutOfAPersonsOwnKeys` and
  `TestAnEditionThatWithholdsTeamsSignsNobodyUpIntoATeam` (the service);
  `TestABinaryThatEmbedsTheDaemonWithholdsTeamsThroughItsOptions` (the daemon, over REST) and
  `TestAnEditionThatWithholdsTeamsNeverStartsATeamMailboxsSync` (the daemon's engine); and
  `TestServeNeverWithholdsTeams`.
- Keys kept to personal workspaces:
  `TestAnEditionWhoseKeysArePersonalOnlyCreatesNoKeyInATeamAndGivesNoneMoreThere` (the service, the
  option set and unset), `TestABinaryThatEmbedsTheDaemonKeepsKeysToPersonalWorkspacesThroughItsOptions`
  (the daemon, over REST) and `TestServeNeverKeepsKeysToPersonalWorkspaces`.
- The operator's turn-off: `TestTheOperatorTurnsATeamMailboxsSyncOffAndItsOwnersMayTurnItOnAgain`,
  `TestTheOperatorHoldsAPersonsMailboxUntilTheyTurnItOnAgainAndKeepsTheirConsent`,
  `TestTheOperatorTurnsOffARemovedOrAClosedTeamsMailboxAndAWithheldTeamsToo` and
  `TestOnlyTheOperatorTurnsAnyMailboxsSyncOff` (the service);
  `TestTheOperatorTurnsAnyWorkspacesMailboxsSyncOffFromTheCommandLine` (the command line, over REST).

- Following an external directory, the storage (`internal/store`): migrations,
  `TestMigrationTwentyOneRebuildsTheJournalAndChangesNothingElse`,
  `TestMigrationTwentyOneOnAJournalNeverWrittenChangesNothingElse`,
  `TestTheRebuiltJournalNeverReusesASeq`, `TestMigrationTwentyTwoAddsTheDirectoryAndChangesNothingElse`
  and `TestMigrationTwentyThreeAddsTheChangeMarksAndChangesNothingElse`; the journal,
  `TestTheSchemaRecordsAStrandingWholeAndOnlyAsOne`, `TestTheSchemaNeverGivesANoticeOfAStranding`,
  `TestAStrandingIsWrittenOnceButItsLostPersonIsReleased`,
  `TestTheJournalKeepsNoLabelThatHoldsTheAddresssLocalPart` and
  `TestAConsentStoppedWithItsPersonIsJournaledAsBoundStopped`; holds,
  `TestAHeldMemberIsNeitherAReaderNorASuspendedReaderButAHeldOne` and
  `TestTheSchemaHoldsOnlyAMembershipOfATeamFromAnotherSource`; directories,
  `TestTheSchemaNeverLowersWhatADirectoryRevoked`,
  `TestTheSchemaLetsAVersionFallOnlyToZeroWithARecordedReset`,
  `TestTheSchemaGivesALocalWorkspaceNoSourceVersion`,
  `TestTheSchemaMovesADirectorysGenerationAndCursorBackOnlyWithAReset` and
  `TestAGoneRowAndALiveRowMayShareASubject`; `TestAnExtensionsStateTakesAMebibyteAndRefusesMore`;
  the change marks, `TestEveryChangeToWhatASnapshotShowsMarksItsWorkspace`,
  `TestDeletingAPersonMarksEveryWorkspaceTheyWereIn`, `TestALocalWorkspaceIsNeverMarked`,
  `TestAWorkspaceMarkOnlyRises` and `TestAnOuterInsertOrIgnoreStillMarks`. Beside them,
  `TestAStrandingIsJournaledNamingWhomItLostAndTellsNobody` (`internal/workspace`),
  `TestDeletingAPersonMarksTheirDirectoryRowGone` and
  `TestDeletingAnUnfollowedPersonForgetsThemAsTheLostReaderToo` (`internal/auth`), and
  `TestANeverConnectedLinkRemovedInAFollowedWorkspaceIsJournaledPurged` (`internal/account`).
- Following an external directory, its documents: the mirror (`internal/workspace`),
  `TestADocumentCreatesAWorkspaceWithTheDirectorysIDAndTheSourcesName`,
  `TestADirectoryIDNeverLooksLikeALocalOne`, `TestAPersonalWorkspaceFromADocumentReplacesAnEmptyLocalOne`,
  `TestAPersonalWorkspaceHoldingOnlyStoppedKeysIsReplaced`,
  `TestAPersonalWorkspaceHoldingAMailboxOrALiveKeyIsNotReplaced`, `TestADocumentNeverRepointsAWorkspace`,
  `TestAMembershipFromADocumentIsWrittenForASuspendedPersonAndInAClosedTeam`,
  `TestAMembershipEndedFromADocumentTakesGrantsInvitesAndKeysWithoutRefusingTheLastReaderOrOwner`,
  `TestAMembershipEndedFromADocumentStrandsWhatItsPersonAloneReadOrWouldRead`,
  `TestTheLastMemberLeavingATeamFromAnotherSourceLeavesTheTeamAndItsMailboxes`,
  `TestAHeldMembershipReadsNothingAndKeepsItsGrants`, `TestAMembershipListedAgainReleasesItsHold` and
  `TestEndingTheLastOfTwoHeldMembershipsStrandsTheMailboxOnceNamingThatPerson`; people
  (`internal/auth`), `TestRevokingSessionsStartedBeforeAMomentSparesLaterSeconds`,
  `TestANewPersonsCallbackRunsInTheTransactionThatCreatesThem`,
  `TestAForcedDisableJournalsEveryMailboxItStrands`,
  `TestAForcedResetJournalsEveryKeyedMailboxItStrandsWithItsIssuer`, `TestASuspensionStrandsNothing`
  and `TestAResumeInsideAnotherWriteNeverNestsOne`; the documents (`internal/service`),
  `TestADirectoryIsAppliedOnlyUnderTheSourceThatMirrorsIt`,
  `TestARisingDisableSuspendsEvenWhenTheAccountIsActiveAgain`, `TestALocalDisableStandsOverADocument`,
  `TestADocumentThatDoesNotKnowTheDisableNeverResumes`, `TestAnActiveDocumentResumesOnlyASuspension`,
  `TestADocumentThatResumesAndRevokesRunsInOneWrite`,
  `TestADemotionFromADocumentDropsPendingConsentsAndInvitesAndKeepsKeys`,
  `TestTheSameDocumentTwiceWithASubSecondTimeEndsNothingTheSecondTime`,
  `TestRisingSessionRevocationEndsOnlySessionsStartedBefore`,
  `TestRisingCredentialRevocationStopsKeysCreatedBeforeItAndItsMarginOnly`,
  `TestATeamIsRenamedOrClosedOnlyByAHigherWorkspaceVersion`,
  `TestATeamClosedByADocumentStopsEverythingAndKeepsItsData`,
  `TestATeamClosedOrReopenedAcrossAResetTakesItsStateFromTheNextDocument`,
  `TestAnOlderOrEqualDocumentChangesNothing`, `TestADocumentOfAnotherGenerationIsRefused`,
  `TestADocumentThatChangesAWorkspacesKindIsRefusedButItsRevocationsApply` and
  `TestAClosedDocumentEndsSessionsAndKeysAndSuspendsBeforeItsConfirmation`; generations, resets and
  holds, `TestAResetForgetsVersionsAndCursorAndKeepsTheHighestMarks`,
  `TestAResetWithTheSameGenerationLetsALowerVersionApply`, `TestAResetIsOneTransaction`,
  `TestACursorWrittenAgainstAnOlderResetIsRefused`, `TestACursorIsNeverWrittenForADirectoryWithoutARow`,
  `TestAResetCreatesAnAbsentDirectoryAtItsGeneration`,
  `TestAStrandingRemovalIsHeldUntilTheGenerationIsConfirmed`,
  `TestConfirmingTheGenerationEndsEveryHeldMembershipAndStrands` and `TestConfirmingTwiceChangesNothing`;
  sign-in, `TestANewPersonsDocumentIsAppliedInTheTransactionThatCreatesThem`,
  `TestANewPersonIsNotCreatedWithoutADocumentWhereTheSourceCreatesNoPersonalWorkspace`,
  `TestANewPersonWhoseDocumentSaysDisabledIsNotCreated` and
  `TestAReturningPersonsDocumentIsAppliedBeforeTheirSession`; people closed,
  `TestForgettingAClosedPersonDeletesThemAndTheirPersonalWorkspaceWithoutRefusals`,
  `TestForgettingTheLastReaderOfATeamMailboxStrandsItAndKeepsTheTeam`,
  `TestForgettingASuspendedPersonStrandsWhatWaitedForThem`,
  `TestForgettingAPersonWhoseMembershipIsHeldStrandsWhatTheHoldKept`,
  `TestAForgottenPersonsSubjectIsKeptUntilReleasedOrSwept`,
  `TestAPendingDeletionKeepsItsActorAfterThePersonIsForgotten`,
  `TestReleasingAPersonBlanksTheirActorAndLostUser` and `TestAForcedDeleteJournalsEveryMailboxItStrands`;
  `TestTheStartLineListsWhatWouldKeepAPersonalWorkspace`, `TestNoTransportCallsWhatOnlyAnExtensionMay`;
  and `TestThePlatformSourceCreatesNoPersonalWorkspaceAndRefusesEveryChange` (`internal/app`).
- Following an external directory, what it reads and asks: the pause (`internal/store`),
  `TestAPauseIsEmptyExactlyWhenTheMailboxMaySync` and `TestThePauseTableIsOneOrderForEveryCause`;
  the snapshot (`internal/workspace`), `TestASnapshotListsLiveAndRemovedMailboxesWithTheirState`,
  `TestASnapshotsPeopleFollowTheReaderRule`, `TestARemovedMailboxIsReportedAsLiveInASnapshotUntilItsPurge`,
  `TestASuspendedHolderHoldsTheKeyButNeitherReadsNorWaitsNorIsProtected`,
  `TestASnapshotReadsIgnoreTheTeamsClosure`, `TestASnapshotNeverHoldsAnAddress`,
  `TestASnapshotRefusesMoreThanItsLimits` and `TestASnapshotIsOneConsistentRead`; the service,
  `TestAnAccessSnapshotIsOnlyOfAWorkspaceFromTheDirectorysSource`,
  `TestASnapshotReportsARemovedMailboxAsLiveUntilItsPurge`,
  `TestTheJournalIsReadPerWorkspaceFromACursor`, `TestTheJournalNamesAKeysCreatorAsItsActor`,
  `TestTheJournalsReadersAreWhoReadTheMailboxThen` and
  `TestAnExtensionListsTheFollowedWorkspacesAndWhichChanged`; freshness,
  `TestEveryActThatWidensAccessAsksForFreshness` (the fourteen acts),
  `TestFreshnessNamesTheRecipientOfAKeyOrOfRaisedFlags`,
  `TestFreshnessIsNeverAskedToReadRemoveRecoverOrLowerAccess`,
  `TestFreshnessIsNeverAskedToDeleteForGoodOrTurnOffAnythingButARemovedTeamMailboxByItsOwner`,
  `TestFreshnessIsNeverAskedForAKeysOwnActs`, `TestFreshnessIsAskedOutsideEveryWriteTransaction`, one
  `TestAFreshnessThatEndsTheActorsMembershipFailsTheActAt<Site>` per act (`SetAccess`, `SupplyKey`,
  `WriteFirstKey`, `WriteNewKey`, `SetKeyAccess`, `CreateWorkspaceKey`, `AddAccount`, `StartOAuth`,
  `SetMailboxSync`, `SetFlags`, `SendMessage`, `PurgeAccount`, `SyncOffRemoved`) and
  `TestARefusedFreshnessPassesItsOwnErrorAndMapsAnyOtherToUpstream`; the revocation
  (`internal/account`), `TestAGoogleMailboxDeletedForGoodHasItsGrantRevoked`,
  `TestOnlyAGoogleGrantNoOtherMailboxHoldsIsRevoked` and
  `TestAFailedRevocationNeverStopsTheDeletionNorLogsTheToken`, with
  `TestForgettingAPersonRevokesTheGoogleGrantsOfTheMailboxesThatGoWithThem` (`internal/service`);
  the daemon (`internal/app`), `TestAnExtensionsStateSurvivesARestartAndRollsBackWithTheDatabase`,
  `TestAnExtensionsStateIsTheDaemonsAndNamedWithinBounds`,
  `TestADaemonsSnapshotReportsARemovedMailboxAsLiveUntilItsPurge` and
  `TestADaemonFollowingADirectoryNamesThePersonalWorkspacesADocumentWouldNotReplace`; the console
  (vitest), `a failure keeps the server’s Retry-After` and `a workspace that vanished under a live
  session falls back to the personal one`.
- Keys an issuer makes (with `issuertest`, a made-up issuer of the core's tests): the schema
  (`internal/store`), `TestMigration28ChangesNoRowOfASchema27Database`,
  `TestAnIssuedKeyIsNeverAnOperatorKey`, `TestAnIssuedKeyHasNoNameNoOriginAndTheWriteScope`,
  `TestAnIssuedKeysIssuerNeverChanges`, `TestAnIssuedKeysHashCreatorCreationAndWorkspaceNeverChange`,
  `TestARevokedIssuedKeyIsNeverLiveAgain`, `TestAnIssuedKeysExpiryNeverMovesLater`,
  `TestAnIssuedKeyNeverHasANeverExpiringExpiry`,
  `TestAnIssuedKeyThatGoesWithItsWorkspaceLeavesOnlyItsSelectorHowAndEnd`,
  `TestTheSchemaNeverStoresAForgottenSelectorAgain`, `TestTheKeysCursorGoesBackOnlyWithAReset`,
  `TestTheSchemaRecordsAnIssuedGrantWithItsCause`, `TestTheSchemaCountsAnIssuedKeysRefusedUsesByKind`,
  `TestAnIssuedKeysChangeMarksItsWorkspace`, `TestAnIssuersKeyFeedIsMadeOnceForADirectoryAlreadyFollowed`
  and `TestEveryRefusalOfTheSchemaIsAConstraint`; authentication, `TestAnIssuedCredentialNeverReachesTheArgon2idPath`
  (`internal/auth`), `TestEveryRefusalOfAnIssuedKeyIsOneUnauthorized`, `TestAWrongSecretCountsForNoKey`,
  `TestTheIssuerSeesTheBearerUntrimmed`, `TestAnExpiredIssuedKeyIsRefusedByThisServersClock`,
  `TestAnIssuedKeyNeverWritesItsLastUse`, `TestASessionTokenThatBeginsLikeAnIssuedKeyStillAuthenticates`,
  `TestTheRateLimitChargesAnIssuedKeysFailuresToItsSelector`,
  `TestARefusedHeaderCarryingAnIssuedKeyAnswersTheOneUnauthorizedBody` (`internal/api`) and
  `TestTheDaemonTakesAnIssuedKeyAndRefusesARevokedOneAndAnOwnWorkspaceKey` (`internal/app`); what it reaches,
  `TestAnIssuedKeyReachesOnlyWhatItsIssuerGranted`, `TestAnIssuedKeyNeverHoldsSendAndNeverSends`,
  `TestAnIssuedKeyActsOnlyWhileItsCreatorAllowsActions`,
  `TestAnIssuedKeyActsOnlyUnderItsCreatorsConsentWhateverTheSwitch`,
  `TestAnIssuedKeyNeverReachesATeamsMailbox`, `TestAnIssuedKeyIsNeverAReaderOrABackup`,
  `TestAnIssuedKeyNeverPausesResumesOrTurnsOffSync`, `TestAnIssuedKeyReachesNoMemberKeyOrConsentRoute`,
  `TestAnIssuedKeysActionIsLoggedUnderItsSelector`, `TestAUseRefusalIsReportedOnlyForAMailboxOfTheKeysWorkspace`
  and `TestIssuedKeysRefusedRefusesEveryKeyAtAuthenticationAndRecheck`; own keys,
  `TestOwnWorkspaceKeysAreRevokedAtStartWhereKeysAreIssuedElsewhere`,
  `TestAnOwnKeyRestoredWhereKeysAreIssuedElsewhereIsRefused`,
  `TestNoOwnWorkspaceKeyIsCreatedOrWidenedWhereKeysAreIssuedElsewhere`,
  `TestOwnKeyListingsNeverShowIssuedKeys`, `TestOnlyItsIssuerChangesAnIssuedKey` and
  `TestAKeyIssuerNeedsExternalSignInOnly` (`internal/app`); the log (`internal/obs`),
  `TestTheLogNeverHoldsAnIssuedCredential`; applying the issuer's records,
  `TestAnIssuedKeyIsStoredFromItsRecordAndWorksAtOnce`, `TestAPageAndItsCursorMoveInOneWrite`,
  `TestAGrantIsJudgedOnce`, `TestAGiverWhoStopsReadingTakesNoReadAway`,
  `TestReadIsHeldOnlyWhenItsGiverReadsTheMailbox`, `TestActIsRefusedBesideARefusedRead`,
  `TestAnIssuedKeyNeverHoldsSend`, `TestKeyTermsAreJudgedOnceAndForAll`,
  `TestAGrantOnARemovedMailboxIsRefusedAndARecoveryGivesNothingBack`,
  `TestReadLeavingTakesActInTheSameWrite`, `TestAnActWithoutReadRecordTakesBothFlagsAndTheFeedMovesOn`,
  `TestAPartialRecordOnlyNarrows`, `TestAPartialRecordOfAKeyNeverHeldRefusesItsGrants`,
  `TestAPartialRecordWhoseGrantNoRowCanHoldStillNarrows`,
  `TestNoRefusalIsOwedAtVersionZero`, `TestAZeroExpiryEndsAnIssuedKeyAtOnce`,
  `TestARevocationAtAnUnknownTimeStillRevokes`, `TestAForgottenSelectorIsNeverStoredAgain`,
  `TestAForgottenSelectorsGrantsAreRefusedOutsideAPass` and
  `TestARecordTheSchemaRefusesNeverFailsItsPage`; waiting grants,
  `TestAGrantWaitsUntilItsGiversDocumentApplies`, `TestAGrantAfterAResetWaitsUntilItsGiversDocumentApplies`,
  `TestAWaitingGrantIsJudgedInItsGiversDocumentsWrite`, `TestActBesideAWaitingReadWaitsAndIsJudgedWithIt`
  and `TestAWaitingGrantTheRecordNoLongerListsIsNeverJudged`; a reset,
  `TestTheKeysRowIsMadeOnADirectoryThatAlreadyExists` (`internal/store`),
  `TestTheKeysResetIsInTheDirectoryResetsTransaction`, `TestAResetDropsTheRefusalsOwed`,
  `TestAResetNeverWidensAnIssuedKey`, `TestWhatIsHeldNarrowerIsOwedToTheIssuer`,
  `TestASecondResetDuringThePassNeverWidens`, `TestAResetReportsTheRefusedAndRemovedGrantsThePassLists`,
  `TestAnOldGrantNotHeldAtTheResetIsNeverJudgedLaterInTheGeneration`,
  `TestAKeyThePassDidNotListIsRevokedWhenThePassEnds`,
  `TestAKeyStoppedForARecordThePassCouldNotApplyIsNotRevokedAsUnlisted`,
  `TestWhatIsOwedAsKeptOffNeverNamesAGrantGivenAgainSince` and
  `TestAnExpiredStubIsReportedAsItsEndNotAsARevocation`; the belt and the stops,
  `TestTheBeltStopsOnlyIssuedKeysCreatedBeforeTheDirectorysMoment`, `TestTheBeltHoldsWhicheverArrivesFirst`,
  `TestARecoveryStopsOwnKeysWithItsMarginAndIssuedKeysWithout`,
  `TestADisableHereHoldsIssuedKeysAndRevokesOwnOnes`, `TestAKeyStoredForACreatorDisabledHereIsHeld`,
  `TestTheTwoStopsLiftApart`, `TestTheOperatorHoldsAndReleasesAnIssuedKeyBySelector`,
  `TestAHoldOfASelectorNotHeldIsNotFound`, `TestOnlyAnUnrestrictedInstanceAdminKeyHoldsAKey`,
  `TestASuspensionOutsideDocumentsStopsIssuedKeysUntilTheResume`,
  `TestIssuedKeysRefusedRefusesEveryKeyAndReportsItStopped`,
  `TestUnderTheEditionsWithdrawalEachKeyIsStoppedOnceAndTheListSaysWhenThereIsMore`,
  `TestTheHoldRoutesAreTheOperatorsAlone`
  (`internal/api`) and `TestTheHoldCommandsHoldAndReleaseAKeyItsIssuerMadeBySelector`
  (`cmd/mailserver`); what is kept, `TestAnIssuedKeysRecordGoesThirtyDaysAfterItEnds`,
  `TestARecordEndedLongAgoIsNeverStoredInFull`, `TestAnIssuedKeyGoesWithItsCreatorsAccount`,
  `TestAnAccountDeletedWithALiveIssuedKeyLeavesARevokedStub`, `TestTheSweepDeletesKeyByKey`,
  `TestAKeysRefusalsOwedGoWithItsEnd`, `TestARefusalOwedBeforeAKeyWasStoredGoesWithItsEnd`,
  `TestAnIssuedKeyEndsAtTheEarliestOfWhatEndsIt`, `TestABadRecordsRevocationOfAKeyNeverHeldLeavesItsStub`,
  `TestWhatIsLeftOfAnIssuedKeyGoesAYearAfterItsCreation`, `TestWhatIsOwedToTheIssuerGoesAfterThirtyDays`,
  `TestAnIssuedKeysUsesAreKeptAsAbsoluteCountsPerDay` and `TestUseCountsOlderThanYesterdayGoOnceReported`;
  what is reported, `TestTheSnapshotListsTheLiveIssuedKeysOnEachMailbox`,
  `TestAnExpiredIssuedKeyMarksItsWorkspaceAtItsExpiry` and
  `TestAnIssuedKeysChangeMarksItsWorkspaceFromItsRecord`; and what holds a request open
  (`internal/api` unless named), `TestAStreamEndsWithinASecondOfItsKeysRevocation`,
  `TestALongPollEndsWithinASecondOfItsKeysRevocation`,
  `TestALongPollOfAKeyRevokedSinceItAuthenticatedEndsAtOnce`,
  `TestAStreamOrALongPollEndsWithinASecondHoweverCloseItsKeysHoldComes`,
  `TestADownloadStopsWithinASecondOfItsKeysRevocation` (an original and an attachment; a revocation,
  a hold and read taken away), `TestNothingIsSentOfAMessageWhoseAccessGoesWhileTheMailServerIsRead`
  (an original, an attachment and a message's body; the same, and the mailbox removed),
  `TestADownloadStopsAtItsKeysExpiry`, `TestAnIssuedKeyEndedAtItsExpiryChecksOpenRequestsAgain`
  (`internal/service`) and `TestADownloadOfAKeyStillReadingIsSentWhole`.
- What each mailbox holds, kept by day (migration 0030): the migration's in
  `internal/store/migrate_thirty_test.go` (`TestMigration0030ChangesNothingElse`,
  `TestTheFirstReconcileAfterMigration0030FillsEveryMailboxsTotals`,
  `TestTheUsageTriggersAreOnEveryTableTheRuleCounts`,
  `TestTheUsageTriggersCountEveryColumnTheRuleCounts` and
  `TestAMomentsUTCDayIsTheDayItsRowsAreKeptUnder`); the totals' in `usagetotals_test.go`
  (`TestTheKeptTotalsEqualTheUsageRuleAfterEveryWrite`: every write the index makes, through the
  store's own methods, then a fixed-seed run of raw inserts, updates and deletes over the four
  tables, drafts changing state, a real number, a blob and a direct write of `vanished_at` among
  them, each checked against the rule; `TestTheUsageTriggersMarkNoWorkspaceOrPerson`,
  `TestAMailboxsBytesAreDatedByTheUTCDayOfItsInternalDate`,
  `TestADriftedTotalNeverStopsAWriteAndIsRepaired` and `TestTheDupOfIndexServesTheCopiesLookup`);
  `TestAnIndexBatchPreparesEachOfItsWritesOnceWhateverItsSize` (`prepares_test.go`: every batch
  the index writes, several rows at a time, through a writer whose connection counts what it
  prepares, `store.WatchWritePrepares` in `export_test.go`; none prepares a write to the four
  tables twice in one transaction);
  a mailbox's life in `internal/account/usagetotals_test.go`
  (`TestEveryDeletionForGoodSucceedsAndLeavesNoTotals`, the five ways a mailbox is deleted for
  good, and `TestRemovalRecoveryPauseAndHoldsLeaveTheTotalsAsTheyWere`); the daemon's in
  `internal/app/usagetotals_test.go` (`TestAStartFillsTheUsageTotalsAndSaysOnlyHowManyMailboxes`,
  `TestAFailedCheckOfTheUsageTotalsIsLoggedAndStopsNothing` and
  `TestHousekeepingChecksTheUsageTotalsDailyAndNeverAtStart`); the command line's,
  `TestMigrateFillsTheUsageTotalsAndSaysOnlyHowMany` (`cmd/mailserver`); and what an extension
  reads of them, in `internal/service/usage_test.go`
  (`TestTheWorkspaceBytesListLiveAndRemovedMailboxesUntilTheirPurge`,
  `TestTheWorkspaceBytesAnswerOnlyAFollowedWorkspace`, `TestTheWorkspaceBytesCountFutureDatesAsRecent`
  and `TestTheWorkspaceBytesAreTheUsageRulesFigureOfEachMailbox`).
- A mailbox never authorized, and the link gate (`internal/service`):
  `TestAMailboxIsPendingOnlyUntilItsFirstCredential` (`pending_test.go`: one mailbox added by its
  address for OAuth, through its first consent declined and asked again, its first credential, an
  unknown first connection, and a re-authorization started and declined, with the snapshot,
  `AccessSnapshot` and `WorkspaceBytes` saying the same at each step); in `linkgate_test.go`,
  `TestTheLinkGateIsAskedBeforeEveryLinkAndFirstAuthorization`,
  `TestALinkGatesRefusalStopsTheLinkBeforeAnythingIsStored`, `TestANilLinkGateAsksNothing`,
  `TestTheLinkGateIsAskedOutsideEveryWrite` (a gate that writes through the store, whether asked or
  told), `TestTheLinkGateIsToldOfEveryLinkOnceItCommitted` (each way once, after its commit; a
  re-authorization and a failed link never),
  `TestTheLinkGateIsToldOfAFirstAuthorizationTheDaemonCompletesByItself` (a loopback listener and
  a device poll, an add's and a waiting mailbox's, and a re-authorization on a listener told
  nothing) and `TestTheLinkGateIsToldOfAFirstAuthorizationOnceWhenTwoAttemptsFinishTogether`.
- A person an extension proved signed in elsewhere: how the sign-in stands, in
  `internal/auth/signedin_test.go` (`TestASignInOfTheSameSecondAsASignOutEverywhereIsRefused`,
  `TestASignInOfTheSameSecondAsARevocationOrADisableIsRefused`,
  `TestTheHighestMarkOfEveryDirectoryCounts`, `TestASignInFromTheFutureIsRefusedPastAMinute`,
  `TestTheMarginIsAskedBeforeTheWorkAndNotInTheWrite`, `TestASuspendedPersonHasNoSignInThatStands`,
  `TestASignInEndedInTheWriteThatUsesItIsRefusedThere`); the hold (`internal/workspace`),
  `TestAHeldMembershipIsToldFromAnEndedOne`; the mailbox with no key and what is kept beside it, in
  `internal/account/beside_test.go` (`TestALinkWithoutAKeyIsRefusedUnlessItSaysSo`,
  `TestAMailboxAndWhatIsKeptBesideItCommitTogether`,
  `TestWhatIsKeptBesideAMailboxNamesTheWorkspaceItWentInto`) and `internal/store/extstate_test.go`
  (`TestAnExtensionsPutsKeepTheBoundsOfItsState`); what follows a commit, and a write that panics,
  `TestAListenerThatPanicsAfterACommitFailsNoAct` (`internal/account`) and
  `TestAWriteThatPanicsGivesTheWriterBackAtOnce` (`internal/store`); the time an act has, in
  `internal/account` (`TestSavingAPasswordStopsWaitingWhenItsCallerDoes`,
  `TestALateRefusalStillWaitsForAGrantBeingStored`, `TestASlowServerOnAnAddLeavesTimeToStoreIt`);
  what a log says of a login, `TestALoginThatFailsIsLoggedWithNothingTyped` (`internal/account`);
  and the acts, in `internal/service/signedin_test.go`
  (`TestEveryActOfAPersonSignedInElsewhereRefusesWhoMayNoLongerAct`,
  `TestASignInThatEndsDuringTheLoginStoresNothing`, `TestAStopBeforeTheCommitLeavesNothing`,
  `TestAStopAfterTheCommitIsDone`, `TestAFaultAfterTheCommitIsStillAnAdd`,
  `TestNothingWrongEverReachesTheMailServer`,
  `TestTheDirectoryAndTheGateAreAskedOfSomebodySignedInElsewhere`,
  `TestAMailboxAddedByAPersonSignedInElsewhereHasNoKeyAndIsTheirs`,
  `TestAProofIsOnlyThePersonsItWasMadeFor`,
  `TestANewPasswordInAClosedTeamIsTeamClosedAndDialsNothing`, `TestAReadStandsAsTheWriteDoes`,
  `TestMailboxesHeldAreTheLiveAndTheRemovedUntilDeletedForGood`,
  `TestPeopleHeldAreWhoeverStillHasAnAccountWhereverTheySignIn`,
  `TestASessionsAnswersAreTheOnesItHadBefore`, `TestEveryRefusalOfThisListHasOneCause`,
  `TestAWordThatIsSentAgainNeverComesOnceTheActStarted`, `TestNothingTypedReachesALogOrAnError`, and
  the rest).
- Tries at a mail server's logins: the budgets, in `internal/service/logintries_test.go`
  (`TestOnlyARefusedLoginOrOneNeverAnsweredSpendsATry`,
  `TestATryIsSpentFromEveryBucketItNamesOrFromNone`, `TestOneLoginHasOneBucketHoweverItIsSpelt`,
  `TestATryThatNeverSettlesStaysSpent`); the acts, signed in here or elsewhere, in
  `signedin_test.go` (`TestTheSixthWrongAddForOneAddressAsksItsMailServerNothing`,
  `TestAPersonsWrongLoginsCountTogetherOverEveryServerTheyTry`,
  `TestAPasswordRefusedThroughEitherDoorSpendsOneLimit`,
  `TestALoginStoppedBeforeItsAnswerSpendsATryThroughEitherDoor`,
  `TestGuessingThroughAddsNeverKeepsAnOwnerFromGivingANewPassword`); and a login sent and never
  answered (`internal/provider/imap`), `TestALoginSentAndNeverAnsweredIsToldFromOneNeverSent`.

## Conflicts and resolutions

1. **The linker's consent outlived the linker's membership.** Phase 2 kept a team mailbox syncing
   under its linker's consent, protected the linker while the link stood and let an owner or an
   admin take the link over. *Resolution (the owner, 2026-10-06):* the mailbox is the team's, as a
   number is in Wappie: it syncs under the team's consent, nobody is protected for having linked it,
   and the take-over is gone. The last-reader rule keeps someone able to read it.
2. **"Owners and admins grant" against "owners and admins read nothing by their role".** If an
   owner or an admin could grant `read` to anyone, themselves included, "no automatic read" would be
   one click. Wappie's barrier is cryptographic (a sealed grant from a holder of the device key);
   Mailie holds plaintext. *Resolution (the owner, 2026-10-06):* `read` passes only from an owner
   or an admin who reads the mailbox now — not from a member who reads it, as in Wappie only owners
   and admins add grants; `act` and `send` are any owner's or admin's to give, to anyone,
   themselves included (`act` to someone who reads), since neither reads mail and each still needs
   the actor's own consent; owners and admins manage by their role, and `manage` is stored for
   members only.
3. **Instance keys over REST see every mailbox today**, a person's index included (`visibility`
   gives a non-tool instance key `All`). The plan restricts them to the operator workspace. Intended,
   and a change for self-hosted operators: `account list` shows only operator mailboxes, and an
   instance key restricted to a person's mailbox reaches nothing after the migration.
4. **An instance owner loses today's powers over the mailboxes nobody owns** (seeing them, acting,
   sending, from the console). Intended by the plan; the command line keeps them.
5. **Closing accounts.** The code keeps `user disable|delete` for the operator's key on purpose ("a
   request that arrives by email and has to be verified first"); the plan gives instance owners
   disable and delete. *Resolution:* follow the plan, with every protection, never on oneself, and
   keep the operator's routes and commands as they are.
6. **The quick start breaks without the first-sign-up rule.** The README, `CLAUDE.md` and
   `self-hosting.md` run `user invite --bootstrap --email …` without `--role`, which today ends as an
   owner only thanks to the rule the plan removes. *Resolution:* the invite decides, at creation,
   never the sign-up: `--bootstrap` without `--role` makes an `owner` invite while the instance has
   no active owner and no live owner invite, `member` otherwise; the REST default stays `member`.
   The docs say `--role owner` explicitly. An invite an earlier release made, still waiting when the
   server is upgraded with nobody on it, is the owner's it was meant to be:
   [0009](#migration-0009) makes the oldest one an owner invite. And the daemon warns at start when
   people exist and nobody administers the server. (Since platform decision 0065 the command line
   invites nobody, and the warning is said only where people sign in with a password and a page is
   served.)
7. **`access grant` from the command line.** The operator holds no flag on anyone's mailbox and
   reads none, so it cannot grant `read`; letting it grant `act` or `send` would hand the operator
   people's mail by proxy, which the plan's own instance-key rule forbids. *Resolution:* the command
   grants `manage` only, to members, and revokes anything. (Since platform decision 0065 the
   command line grants nothing: `access grant` is gone, `access revoke` stays.)
8. **Withdrawing sync consent reached team mailboxes.** Phase 2's consequence of syncing under the
   linker's consent, warned about in the console. *Resolution (2026-10-06):* reversed: a person's
   withdrawal deletes their personal mailboxes' index only. A team mailbox's index goes when an owner
   or an admin turns the team's sync off, for everyone. The one exception is transitional: a
   consent migration 0011 copied from a linker stays bound to them until the team confirms it,
   because the text they agreed to promised exactly that ([conflict 15](#conflicts-and-resolutions)).
9. **Team invites bring new people onto a self-hosted server**, which today only an instance owner
   can. Any person may create a team and invite into it, so if every team invite could sign a new
   person up, any member could create an account for any address without one, with a password of
   their choosing, and spend the instance invites waiting for that address on the way. *Resolution:*
   a team invite signs a new person up only when the operator or an instance owner (still active
   when it is redeemed) made it, which keeps the plan's reading for those who may bring people onto
   the server anyway. Anyone else's team invite adds an existing account to the team, accepted
   signed in. Refusing to create such an invite for an address without an account would tell any
   team admin which addresses have accounts here, so it is created whatever the address, and the
   sign-up refuses it the same way whether or not the address has an account. A new person arrives
   as an instance `member` with only their personal workspace and that team.
10. **One send key space for several senders.** `sends` is keyed by `(account_id, idempotency_key)`,
    and a derived key is `<compose hash>/<minute>`, so two people sending the same text from one
    shared mailbox within a minute would collapse into one send, and one could read the other's
    record. *Resolution:* no schema change: a reserved key whose record belongs to another person is
    `409` (as a key reused for another message is), never a replay, and `GET /v1/sends/{key}`
    answers only the caller's own sends (the operator's for instance keys). The journal's
    `send.finished`, which names a send's key and outcome, follows the same rule rather than the
    mailbox's: it carries its sender (`user_id`, absent for an instance key and once that person is
    deleted) and reaches only who may read the record (see [Events](#events)). *Then (2026-10-06,
    with workspace keys):* keys are how tools send, many of them from one shared mailbox, and a
    key-less send's derived key made of the message alone refused a second key's identical alert in
    the same minute as a reused key — sending nothing, and telling it that another sender had just
    sent exactly that. A derived key is now a keyed hash of the message and its sender, and the
    minute: the same sender retrying is still answered from its record, and another sends its own.
    An `Idempotency-Key` a caller chose stays per mailbox, as above.
11. **"Seeing a mailbox requires a grant" against administering it.** Owners and admins must see
    which mailboxes exist in their team to grant, revoke, re-authorize and remove. *Resolution
    (2026-10-06):* they see each team mailbox's card by their role — address, state, sync counters,
    nothing it holds — and the access directory (`GET /v1/workspaces/{id}/access`) shows them the
    addresses and grants, never the index, as Wappie's device directory does.
12. **The column name.** Phase 2 kept `owner_user_id` and read it as "linked by". *Resolution
    (2026-10-06):* it means the person whose mailbox it is again — set exactly for a personal
    workspace's mailbox, as the eligibility SQL always read it — and who linked a mailbox is a
    column of its own, `linked_by`, attribution only. `oauth_pending.owner_user_id` is who started a
    consent flow, as before.
13. **`act` without `read`** is a grant that can do nothing (an action names messages the caller
    reads). *Resolution:* `CHECK (act = 0 OR read = 1)`. `send` without `read` stays meaningful (a
    send-only member) and allowed.
14. **The consent texts.** The open console's sync text said, at revision `2026-10-open-sync-2`,
    that a mailbox syncs under the agreement of whoever connected it and that turning sync off
    deletes the index of every mailbox they connected, team ones included, unless another member
    took the link over; the actions text, at `2026-10-open-actions`, that the server changes "your
    mailboxes" only when you or your tool ask. Neither is true of a team's mailbox now.
    *Resolution (the owner, 2026-10-06):* new revisions, `2026-10-open-sync-3` and
    `2026-10-open-actions-2` (`web/src/open/SyncText.vue`, `ActionsText.vue`, `versions.ts`, and
    `config.DefaultSyncConsentVersion` / `DefaultActionsConsentVersion`). The sync text says that a
    personal mailbox syncs under the person's agreement and turning it off deletes only theirs; a
    team mailbox under the team's agreement, given by an owner or an admin to this same text, which
    any of them turns off for everyone; who reads a team mailbox's index (the members given read,
    which only an owner or an admin who has it gives, and the tools they give a key); that owners
    and admins read nothing by their role, and see a team mailbox's address, state and sync
    counters; that closing an account does not remove the mailboxes of a team others are in, while
    a team whose only member closes their account goes with it; that a team mailbox still syncing
    under its linker's own agreement since the upgrade stops with it until the team agrees
    ([conflict 15](#conflicts-and-resolutions)); and that whoever runs the server can read its
    database. The actions text says the server changes a mailbox only when
    someone allowed to act on it asks, under their own agreement. As for any revision, everyone is
    asked again; sync keeps running for whoever agreed before, and actions are refused until they
    agree again. Linking into a team with the team's consent, or turning it on, needs `-3`. The API
    key text kept its revision until step 3, which gave it `2026-10-open-api-keys-2`
    ([conflict 20](#conflicts-and-resolutions)).
15. **A migrated consent and the promise it was given under.** Migration 0011 turns each team
    mailbox's linker's own consent into the team's, which would otherwise be a consent its person
    can no longer withdraw, recorded under a revision whose text promised the opposite.
    *Resolution:* the copy stays bound to the linker (`sync_enabled_via = 'migration'`) until an
    owner or an admin confirms the team's consent at the current revision; until then the linker's
    withdrawal, disable or deletion stops the mailbox and deletes its index in the same
    transaction. Because that deletes the index of whoever else reads it, closing such a linker on
    the instance is refused without `force` while someone else does, as Phase 2 refused closing a
    linker whose mailbox others read. A linker found disabled by the migration gets nothing copied:
    the mailbox stays stopped with its index, as it was, still bound to them (deleting them
    deletes it; disabling them again changes nothing), and the daemon lists it at start for the
    team to turn on, off or remove — or, when only that linker read it, as one nobody can read,
    which is never turned on again. The open sync text says so, as its one exception.
16. **Closing the last reader.** Closing an account must never be blockable for good, and a team
    mailbox read by nobody can never be read again (read passes only from a reader). *Resolution:*
    `user disable|delete` refuse the last reader of a team mailbox, in a team that outlives them
    (any other member remains, whatever their status: the same test as whether the team goes with
    them), unless `force`, as for the last owner; forced, the mailbox keeps its consent, syncs
    nothing more (the eligibility rule needs a reader), cannot be turned on, and is marked
    `no_reader` for the team's owners and admins, who remove it, or remove it and link it again.
17. **Members do not leave by themselves.** Phase 2 let any member leave. Wappie has no leave route,
    and an admin removes members only. *Resolution (the owner, 2026-10-06):* only an owner leaves,
    while another owner remains; a member or an admin asks an owner (or, for a member, an admin) to
    remove them.
18. **Keys of the workspace.** Phase 2 let each person create keys acting as them, reaching live
    what they could. *Resolution (the owner, 2026-10-06):* keys belong to their workspace, as
    Wappie's: only its owners and admins create, list and revoke them, a key never mints a key, and
    each holds its own mailboxes (`key_access`). See [API keys](#api-keys).
19. **What a key holds stands on its own.** The design of 2026-10-06 capped each key live by the
    person who answered for it (losing `read` took the mailbox out of their keys).
    *Resolution (the owner, 2026-10-06, replacing that):* no cap, as in Wappie: a key keeps a
    mailbox when its creator, or whoever gave it, loses `read` or is demoted; every owner and admin
    sees every key of the workspace, and each mailbox's keys in the access directory, and revokes
    them. What keeps "no role reads" true is where `read` comes from: only an owner or an admin who
    reads the mailbox then gives a key `read`, and keys never count as readers nor pass `read`. The
    key stops when its creator leaves the workspace or is disabled or deleted on the instance —
    never on a demotion or a disabled membership, as Wappie revokes only on removal.
20. **Keys may send.** Phase 2's keys never sent (`read` or `write`). *Resolution (the owner,
    2026-10-06):* keys send, as Wappie's do: the `send` scope and the `send` flag on the mailbox,
    `confirm: true` on every send, the one send path (idempotency reserved before dialing, `unknown`
    never retried), a daily limit per key (100), the address alone in the From, records and notices
    naming the key. What a key does is covered by the key terms its creator agreed to, on the key,
    not by anybody's own consent to actions or sending. An edition whose key terms do not cover
    sending turns it off with `MAIL_KEYS_MAY_SEND=false`, which refuses the `send` scope and every
    send by a workspace key. The open key terms say so at `2026-10-open-api-keys-2`; keys created
    under `2026-10-open-api-keys` keep working under it and never send (their scope is at most
    `write`), and, as people's keys from before, act only while their creator allows actions, as
    that text said.
21. **Carried-over keys.** A person's key that reached mailboxes of several workspaces has no one
    workspace to go into. *Resolution:* migration 0012 carries it over with no workspace: exactly
    what it held, nothing more ever (a trigger), within a year, revoked with its last mailbox, and
    listed by each workspace it reaches, whose owners and admins take their mailboxes out of it. A
    later migration drops the case once none is left; the daemon says at start how many are live.
22. **Members create no keys.** A member of a self-hosted team could create keys for the mailboxes
    they read; now an owner or an admin creates one for them, holding what they decide.
    `POST /v1/me/apikeys` answers `400` and says where keys are made. The upgrade notes in
    [`self-hosting.md`](self-hosting.md) say so.
23. **A key's lifetime and the session it was created in.** A key lasts what it was created for
    (30, 90 or 365 days), whatever is left of the session it was created in, as before: a session an
    extension started for less than a password's (`SignInExternal`) bounds the session, not the
    key, and disabling the person is what revokes the keys they created sooner.
24. **The actions text and keys that act under their own terms.** The open actions text
    `2026-10-open-actions-2` counted "a tool with an API key you created that can act" among those
    acting under the person's agreement, and said that turning actions off stops them at once; a
    key created since 0012 acts under the key terms, whatever anyone chooses about actions, and a
    key another owner or admin created acts on a team's mailboxes too. *Resolution:* a new revision,
    `2026-10-open-actions-3` (`ActionsText.vue`, `versions.ts`, `config.DefaultActionsConsentVersion`):
    the server changes a mailbox when you ask, under this agreement, anyone else allowed to act
    there, under their own, or a tool whose key is given Act there, under the key terms; turning
    actions off stops yours and those of a key you created before keys belonged to workspaces,
    never a key created since, which taking Act away or revoking it stops. The key terms
    (`-2`) say the same of the key, the open console's dialog for turning actions off says what
    stops and what does not, and its notices no longer say the mailboxes stop changing. As for any
    revision, everyone is asked again before acting.
25. **The sending switch and an edition's own key terms.** `MAIL_KEYS_MAY_SEND` defaults to `true`
    because the open key terms say a key may send. An edition with its own key terms, which may say
    a key cannot send, inherited that default with nothing to catch it before its next release. *Resolution:* the default stands only under the open key terms; a
    daemon whose `MAIL_CONSENT_VERSION_KEYS` names other terms refuses to start until
    `MAIL_KEYS_MAY_SEND` is set, `true` or `false`. Whether those terms also say that a key acts
    under them rather than under its creator's actions consent is that edition's text to settle.
26. **Keys made for a person by an administrator.** Before keys had terms, an administrator could
    make a key acting as a person; 0012 found such keys (`terms_version ''`) and would have put
    one into the team whose mailboxes it reached, listed there for good, with its name and last use,
    and kept after its person's deletion, with nothing left that said whose it had been.
    *Resolution:* such a key is revoked holding nothing, in its person's personal workspace, and
    goes with that workspace when the person is deleted, as it went with them before.
27. **A team over its key limit from day one.** Each person could hold 20 live keys before 0012, so
    a team whose members' keys 0012 moved in may hold many more than 20. *Resolution:* the limit
    counts the keys made as keys are now (`origin = ''`); the ones moved in expire on their own,
    and the team's owners and admins revoke those they no longer want.
28. **Removing a mailbox deleted it at once, by an owner or an admin.** A removal made by mistake,
    or by an admin the team's owners did not agree with, lost the mailbox's index, key and grants
    for good, and its readers learnt of it by finding it gone. *Resolution (the owner,
    2026-10-13):* a removed mailbox is kept 30 days, used by nothing, recoverable by its
    workspace's owners, and then deleted for good; only owners remove a team's mailbox (an admin
    still abandons a link of their own that never connected, which holds nothing); its readers are
    told. It protected no last reader meanwhile at first, which [conflict 31](#conflicts-and-resolutions)
    changed: it now does until it is deleted for good. A team mailbox nobody who could read it is
    left to read is not recovered. The operator deletes any removed mailbox for good, to erase one when
    its person asks, and recovers none of a person's or a team's. Its address stays taken until it
    is deleted for good. See [Removed mailboxes](#removed-mailboxes); the open sync text says so
    at `2026-10-open-sync-4`.
29. **What a directory says of a person, keyed by the person or by the subject.** The first design
    keyed `directory_people` by the directory's subject. But a person deleted here keeps their row
    until an extension releases them, which waits for what it still has to report of them, and the
    same subject may sign in again meanwhile, as a new person who needs a row of their own beside
    the gone one: keyed by subject, that sign-in would wait for the release or overwrite the row
    and lose the mapping the pending reports need. *Resolution (recorded for the owner,
    2026-10-14):* the row is keyed by issuer and person, and the subject is unique only among the
    rows of people still here (`directory_people_subject … WHERE gone_at = 0`); every lookup by
    subject reads the live row. See
    [Following an external directory](#following-an-external-directory).
30. **What an external directory decides, against the protections.** The protections keep a team
    an owner and a mailbox a reader, refuse changes to a closed team and to people who are not
    active, and a disable here stands over a suspension. A directory that owns workspaces and
    memberships decides who belongs, and a refusal here would leave this server serving someone the
    directory removed. *Resolution:* the directory exceptions. What it says applies in a closed
    team too, to any person, without the last-owner or the last-reader refusal; a mailbox its end of
    a membership or a person leaves with nobody who reads it is journaled stranded; a membership it
    ends while its generation is unconfirmed, and whose end would strand a mailbox, is held
    (disabled, reading nothing, its flags and grants kept) until a document lists it again or the
    generation is confirmed, so a directory restored from an older copy cannot strand a mailbox
    before it says its data is final; a document whose workspaces are refused still applies what it
    revoked; a personal workspace is replaced only while it holds no mailbox and no live key. What a
    disable here decides stays: a directory never resumes a person disabled here, nor one whose
    disable its document does not know of.
31. **Whether a removed mailbox protects its readers.** A removed mailbox has no reader while it is
    kept, and at first protected nobody: its last reader could leave, be removed or be closed
    without force meanwhile, and a recovery within its 30 days would then bring back a mailbox
    nobody could read, whose key nobody holds. A directory that protects people on every product's
    word also asks one rule for all of them. *Resolution (the owner, 2026-10-15):* a removed mailbox
    keeps protecting until it is deleted for good, as it did live. Whoever would read it once
    recovered (`store.KeptReaderSQL` and the other `Kept` fragments) counts in the last-reader
    protection, the refusals of closing a person and of a reset, the strandings and the holds of an
    external directory, and what the listings and the snapshot report; it still reaches nobody and
    syncs nothing, and nothing is given on it. Deleting it for good — the sweep, its owners, the
    operator, a person's closure — ends the protection with it. The snapshot's switch that reported a
    removed mailbox either way (`service.RemovedInSnapshot`, from 2026-10-14) is gone: there is one
    rule. See [Removed mailboxes](#removed-mailboxes) and [Protections](#protections).
32. **A provider's grant outliving its mailbox.** A mailbox deleted for good takes its stored
    token, but the grant behind it stays at the provider until its person removes it there.
    *Resolution:* Google's grant is revoked at its revocation endpoint once the deletion commits,
    best effort, never while another mailbox here holds the same grant (Google keeps one per
    account and Cloud project, so any client's mailbox of that address holds it); Microsoft has no per-grant revocation (only every session of the
    person, which is not this server's to end), and a password has nothing to revoke: both lapse.
33. **Freshness, and who decides.** A directory elsewhere may have ended someone's membership a
    moment before they act here, and an act that shares a key or widens access cannot be taken back.
    *Resolution:* the freshness hook, asked before fourteen acts of a person signed in and outside
    every write, lets the extension read and apply the directory's answer first; it never
    authorizes, and the act's write asks again who may, so an answer that ended the actor's place
    stops it there. An outage is `internal` with a `Retry-After`, which the console keeps
    (`Failure.retryAfter`), and a page whose workspace vanished under its session reads its
    workspaces again once and shows the person's own.

## Not in this phase

- MCP on a self-hosted server, which serves none of its own (platform decision 0065; the tools are
  kept as a library, with no send tool); keys send over REST.
- Deleting a team workspace but with its last member; moving a mailbox between workspaces (link it
  again instead).
- Closing a team from the console, or by its owners: the operator closes a local team, and a
  team from another source closes where it is managed.
- An edition's own screens for teams from a directory (the open edition's Members section is for
  the local source only); what an extension that follows a directory does with the seams above is
  that edition's.
- Selecting a workspace per MCP session; an MCP tool for workspaces.
- Whole-workspace usage for owners.

## What changes where

| Where | What |
|---|---|
| `internal/store/migrations/0008_workspaces.sql`, `0009_workspaces_after.sql`, `internal/store/migrate.go` | the schema above; the rebuild procedure and its guards; the refusal of a newer schema |
| `internal/workspace` (new) | workspaces, members and grants repository; `Source`, local and platform stub; protections inside transactions |
| `internal/account` | `Visibility` becomes the workspace and grant clause, one for listing and fetching; linking with the workspace and the linker's grant in one transaction; duplicates per workspace |
| `internal/auth` | invites with ids and teams; sign-up without the first-owner rule, creating through the source's hook; deletion that removes the personal workspace and checks team protections |
| `internal/service` | `authorizeAccount` takes the flag it needs; `mayAct`, `maySend`, `fromName`, `sendOf` per caller; the event gate's epoch and `access` events; storage; new `workspaces.go`, `members.go`, `access.go`; invites; closure |
| `internal/api`, `internal/mcp` | the routes above, as thin adapters; `?workspace=`; the SSE handler renders the stream's end |
| `internal/app` | `Options.WorkspaceSource` |
| `internal/store/migrations/0012_workspace_keys.sql` | keys of the workspace, `key_access`, the carried-over keys |
| `internal/workspace/keys.go`, `internal/auth/keys.go` | what a key holds; keys issued, listed and revoked per workspace; a principal naming its workspace, `IsInstance` meaning the operator workspace's |
| `internal/service/workspacekeys.go` (replacing `mykeys.go`) | who creates, lists, changes and revokes keys; sending and acting by key (`send.go`, `actions.go`); `MAIL_KEYS_MAY_SEND` |
| `cmd/mailserver` | `workspace`, `member`, `access`; `user invite --workspace`; the bootstrap default; the startup hint |
| `.golangci.yml` | `internal/workspace` joins the packages transports may not import |
| docs | `console.md` (ownership becomes workspaces, routes, storage, events, the current workspace), `architecture.md` and `CLAUDE.md` (the ownership rule), `mcp.md` (instance keys), `self-hosting.md` and the README (the first owner) |
| `web/` | the types and the contract spec; the workspace switcher, every list narrowed with `?workspace=`, the `access` events, each mailbox's grant and access panel, accepting a team invitation signed in, and the open edition's Members section ([`console.md`](console.md), "Workspaces in the console") |
| 0014 (phase 3, step 4) | `internal/store/migrations/0014_mailbox_keys.sql` and `migrate_fourteen_test.go`; `store/readers.go` (the one rule as SQL fragments); `workspace/sealed.go` (keys and grants written and read), `grants.go`, `reader.go`, `members.go` and `people.go` (the rule, grants taken with `read`); `account/store.go` (`Visibility` by the rule; the link's key in its transaction); `auth` (a disable and a reset take the grants; the reset's guard counts mailboxes with a key); `service/mailboxkeys.go` (the use cases and their step-up), `accounts.go`, `workspaces.go`; `api/mailboxkeys.go`; the contract fixtures and the console's types; the console's half (`web/src/crypto/mailbox.ts`, `state/mailboxKeys.ts`, `state/grants.ts`, `state/stepUp.ts`, the link's key, Read with a grant, the sheet's key section; [`console.md`](console.md), "Mailbox keys") |
| 0020 (removed mailboxes) | `internal/store/migrations/0020_removed_mailboxes.sql` and `migrate_twenty_test.go`; `store/readers.go` (`LiveSQL` in the one rule; the `Kept` fragments, which the protections, the strandings and the snapshot count on a removed mailbox until it is deleted for good, `workspace/reader.go`), `eligibility.go` (a removed or held mailbox syncs nothing), `consent.go` (`SetMailboxSync` lifts the hold; a sync turned off, and `StopBoundTx`, tell the readers), `mailboxevents.go` (the journal and the notices); `account/removal.go` (removing, recovering, deleting for good, the sweep), `store.go` (`Visibility` and `Get` leave a removed mailbox out; `GetRemoved`, `ListRemoved`) and `registry.go` (an address kept removed is a conflict); `workspace/grants.go`, `keys.go`, `sealed.go`, `workspace.go` (nothing finds a removed mailbox) and `people.go` (who removed and who acted forgotten with their person); `auth/keys.go` (no new key restricted to a removed mailbox); `service/removed.go`, `notices.go`, `accounts.go` (only owners remove), `consent.go`, `sync.go` (`held`) and `events.go` (`NewNotices`); `app/sweep.go`; `api/removed.go`, `api/events.go` (`event: notice`) and the fixtures; the command line (`account removed`, `recover`, `purge`); the open sync text `-4`; the console's removed mailboxes, notices and hold ([`console.md`](console.md)) |
| 0021 to 0023 (following an external directory, storage) | `internal/store/migrations/0021_stranded_mailboxes.sql` (a rebuild), `0022_directories.sql`, `0023_workspace_changes.sql` and their tests; `store/mailboxevents.go` (strandings, causes, the lost person, a removal's end, `MailboxLabel`), `consent.go` (`bound_stopped`), `readers.go` (`HeldReaderSQL`), `directory.go`, `extstate.go`, `changes.go`; `workspace/strand.go` (`Stranding`, `JournalStrandedTx`), `people.go` (a followed person's name kept in the journal until released); `auth/closure.go` (a deleted person's directory rows marked gone); `account/removal.go` and `store.go` (a link that never connected, deleted in a workspace from another source, journaled) |
| Following an external directory, its documents | `internal/workspace/mirror.go` (`ValidExternalID`, `MirrorWorkspaceTx`, `ReplacePersonalTx`, `MirrorMemberTx`, `EndMembershipTx` and its holds, `HeldMembershipsTx`, `PersonalReplacementBlocks`), `reader.go` (`StrandCandidatesTx`), `members.go` (`Member.Held`), `source.go` (`Platform` made real); `auth` (`ExternalSignIn.PersonCreatedTx`, `IdentityUser`, `ResumeTx`, `RevokeSessionsStartedBeforeTx`, `Keys.RevokeCreatedBeforeTx`; a disable, `DisableBy` naming its actor, and a forced reset journal what they strand); `store/directory.go` (the listings and the sweep); `service/directory.go` (the documents, the directory's calls, a closed person forgotten and released), `external.go` (the document at sign-in), `closure.go` (`removePerson`: a deletion journals what it strands); `app/sweep.go` (`SweepDirectory`) |
| Following an external directory, what it reads | `internal/store` (`ReadTx`, `PauseSQL` beside the sync rule, `KeptWaitingSQL`, `journalreads.go`: the journal per workspace with its readers and a key's creator, its head, the followed workspaces); `workspace/snapshot.go` (`SnapshotTx`); `service/snapshot.go` (`AccessSnapshot`), `journal.go` (`MailboxJournal`, `MailboxJournalHead`, `FollowedWorkspaces`, `WorkspaceChanges`, the extension state), `freshness.go` (`Freshness` and its fourteen call sites in `workspaces.go`, `mailboxkeys.go`, `workspacekeys.go`, `accounts.go`, `consent.go`, `actions.go`, `send.go`, `removed.go`); `app` (`Options.Freshness`, `Deps.State`, the start line of personal workspaces a document would not replace); `account/revoke.go` (a Google grant revoked once its mailbox is deleted for good) and `registry.go`, `removal.go`, `store.go` (the token opened in the deleting transaction); `web/src/state/failure.ts` (`Failure.retryAfter`), `workspaces.ts` (`workspaceVanished`), `accounts.ts` and `storage.ts` |
| Pausing one mailbox's sync | `internal/store/migrations/0025_paused_mailboxes.sql` (a rebuild) and its tests; `store/eligibility.go` (the index rule and the engine's rule, `IndexFollows`, `PausedAccounts`, `ConsentStandsSQL`, `PausePaused` last in `PauseSQL`), `syncpause.go` (`PauseSync`, `ResumeSync`, `EndPauseTx`), `consent.go` (`agreeSyncTx`; every end of a consent ends a pause; `StopSync` holds a removed personal mailbox too), `mailboxevents.go` (`paused`, `resumed`), `actions.go` (the action recordings on the index rule); `account/store.go` (`SyncPausedAt`, `SyncPausedBy`), `removal.go` (a removal ends a pause, a recovery pauses); `workspace/grants.go` (`Pause` in the directory), `people.go` (who paused, forgotten); `service/syncpause.go` (`PauseMailboxSync`, `ResumeMailboxSync`, `SyncResumeRequest`, the gate `Deps.SyncPauseOffered`), `sync.go` (`paused`, `paused_since`; Sync now refused), `actions.go` and `messages.go` (`indexFollows` on the index rule; `busy`, `errPausedBehind`), `removed.go` (a recovery reconciles), `notices.go` (`paused`), `snapshot.go` (`PausePaused`, `SnapshotPauses`), `workspaces.go` (`paused_at`, `paused_by`), `freshness.go`; `sync/manager.go` and `interactive.go` (the paused set, the kept slot); `app` (`Options.SyncPauseOffered`); `api` (`…/sync/pause`, `…/sync/resume`) and the fixtures; `cmd/mailserver` (`serveOptions`, `account sync ID pause|resume`, the recover, list and held lines, `access list`); `mcp/text.go`; the console's (implementer B: `web/src/components/SyncPause.vue`, `TeamSyncAgreement.vue` and the rest, [`console.md`](console.md)) |
| Teams ready behind an edition's gate | `service/workspacekeys.go` (`Deps.KeysInPersonalWorkspaceOnly`, `errTeamKeys`), `service.go` (`visibility`, `authorizeAccount`: no key reaches a team's mailbox), `access.go` (`keyWorkspace`) and `app` (`Options.KeysInPersonalWorkspaceOnly`); `service/freshness.go` (`FreshPurge`, `FreshRemovedSyncOff`), `removed.go` (`PurgeAccount`, `removedTeamOpen`: a team withheld or closed refused before the hook is asked) and `consent.go` (`syncOffRemoved`); `store/consent.go` (`StopSync`), `store/mailboxevents.go` (`ActorOperator`), `service/consent.go` (`StopMailboxSync`), `api` (`POST /v1/accounts/{id}/sync/stop`) and `cmd/mailserver` (`account sync ID off`); `account/registry.go` (`checkGrant`: `ErrGrantUnproved`, `ReasonUnproved`) and `service/accounts.go` (`fromCompletion`); `web/src/edition.ts` (`sync` drawn with `team`, `copy.keysSection`, `personalKeysOnly`), `ui/sync.ts` (`heldText`, which claims no recovery) and `StoragePanel.vue`, `TeamMailboxSync.vue`, `AddAccountDialog.vue`, `AccessPanel.vue`, `open/SyncText.vue`, `ui/reasons.ts` and the catalogs (`concordância da equipe`, `acuerdo del equipo`) |
| 0011 (2026-10-06, step 1) | `internal/store/migrations/0011_team_mailboxes.sql` and `migrate_eleven_test.go`; `store/eligibility.go` (a team mailbox's consent and a reader), `store/consent.go` (`SetMailboxSync`, `StopBoundTx`, a person's withdrawal personal only); `workspace/reader.go` (the last reader, `HasReaderTx`), `grants.go` (effective manage, the directory), `members.go` (invites expire, no linker), `people.go` (blocks: last owner, last reader of a team that outlives them, a bound consent someone else reads; attribution blanked); `account/store.go` (the person of a personal mailbox, `linked_by`, the team's consent at the link, `Visibility` by role) and `registry.go` (`LinkerID`, `RemoveChecked`, a sole member's teams removed with them); `auth/closure.go` (a disable changes nothing for someone already disabled); the service's grant rules, `RemoveAccount` with `confirm`, `SetMailboxSync` (never on for a mailbox nobody reads), closure (`team_syncs_stopped`); the API's routes and fixtures; MCP's `list_accounts` text (read access marked); the command line; the open texts `-3` and `-2` |
| 0030 (what each mailbox holds, kept by day; pending; the link gate) | `internal/store/migrations/0030_usage_totals.sql` (the index `messages_dup_of`, `usage_days`, `usage_fixed`, the `usage_*` triggers) and `migrate_thirty_test.go`; `store/usagetotals.go` (`CheckUsageTotals`, `RepairUsageTotals`, `ReconcileUsageTotals`, `UTCDay`, `WorkspaceBytesTx`, `FollowedWorkspaceBytes`), `usage.go` (the row filters shared with the scans), `messages.go`, `actions.go` and `folders.go` (`rowWriter`: what a batch writes per row prepared once in its transaction); `account/usagetotals_test.go`; `workspace/snapshot.go` (`SnapshotMailbox.Pending`); `service/usage.go` (`WorkspaceBytes`, `FollowedWorkspaceBytes`), `snapshot.go` (`reportedSource`, `Pending` copied), `linkgate.go` (`LinkGate`, `LinkAttempt`, `LinkWay`, `firstGranted`), `accounts.go` and `links.go` (where it is asked and told), `service.go` (`Deps.LinkGate`, the registry's `OnFirstGrant` installed); `account/registry.go` and `store.go` (`OnFirstGrant`, `storeGrant`, `saveGrant`'s first credential); `app` (`Options.LinkGate`, the reconcile at start and daily, `sweep.go`); `cmd/mailserver/admin.go` (`migrate`'s reconcile) |
| A person an extension proved signed in elsewhere (no migration) | `internal/service/signedin.go` (`ActSignedIn`, `SignedInActs`, `SignedInStands`, `SignedInRefusals`), `logintries.go` (the three budgets, a session's acts included), `accounts.go` (`addAccount`, `replacePassword`, `linkKeyFor`, `afterLink`), `directory.go` (`MailboxesHeld`, `PeopleHeld`), `linkgate.go` (`ErrLinkGateUnasked`); `internal/auth/signedin.go` (`RequireSignIn`, `RequireSignInTx`); `internal/workspace/members.go` (`HeldTx`); `internal/account/registry.go`, `store.go` and `links.go` (`Keyless`, `ErrKeyBesideKeyless`, `Beside`, `Added`, `lockGrants`, `TimeToProve` and `ErrNoTime`, a listener's panic recovered) and `icloud.go` (Apple's server however it is written); `internal/store/extstate.go` (`ExtensionPut`, `WriteExtensionPutsTx`) and `store.go` (a write that panics rolls back); `internal/provider` (`ErrLoginUnanswered`), `internal/provider/imap/mailbox.go` (the greeting before a password) and `classify.go` (`refusesPassword`); `web/src/edition.ts` and `ConsoleShell.vue` (`Edition.notices`) |
