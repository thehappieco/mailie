# Architecture

Mailie is one Go binary (`cmd/mailserver`) over one SQLite database, run from its command line and
used through REST with keys, plus the core of a web console (`web/`) that an edition with a web page
compiles, and MCP tools (`internal/mcp`) that a later binary may serve: a self-hosted server serves
neither, and has no people (platform decision 0065). This page is the map for contributors: where things
live, and the rules that are easy to break and expensive when broken. Most of them exist because the alternative loses mail,
sends it twice or leaks a credential.

## Layout

| Path | What it holds |
|---|---|
| `cmd/mailserver` | The binary: `serve`, `account`, `apikey`, `user disable\|delete`, `workspace list\|rename\|close\|reopen`, `member list\|remove`, `access list\|revoke`, `migrate`, `rewrap-credentials`, `backup`. The command line is a REST client of the daemon. Only `apikey create --bootstrap`, `user disable\|delete --bootstrap`, `migrate` and `rewrap-credentials` open the database directly, and they refuse to run while the daemon holds its lock; `migrate` then fills and checks the usage totals of migration 0030 and prints how many mailboxes it filled or repaired, never a figure. `backup` is the one exception to the lock: it reads the database beside a running daemon through a `mode=ro` connection that writes nothing. `backup` and `backup restore` load their own configuration (`config.LoadBackup`/`LoadRestore`) before `config.Load`, so a restore runs where none of the daemon's variables exist. The server has no people by default, and the command line invites nobody and sets no password: `user invite` and `user password` answer so, with nothing opened or asked (`workspace create`, `member role` and `access grant` are gone); the people commands left list and take away, for a database an earlier release's console made. It serves no MCP: `mcp` answers so (`errNoMCP`) before `.env` and `config.Load`, and `serve` takes no flag. A mailbox's password is read only from standard input or a prompt (`account add --password -`; `account password ID`, its new one); `account authorize` of a mailbox that works opens its consent and waits for nothing ([`mcp.md`](mcp.md), [`self-hosting.md`](self-hosting.md#no-people-and-no-mcp-of-its-own)). |
| `internal/app` | The daemon's assembly, which `serve` calls (`app.Run`): the lock, the sealer (`app.NewSealer`, which every command that opens a sealed value builds too: the keyring, or under `MAIL_CREDENTIAL_KMS_KEY_ARN` a `secrets.Composite` of the KMS sealer and the keyring's keys, which only open, or, with `MAIL_CREDENTIAL_SEALER=keyring` beside it, the way back, of the keyring and the KMS sealer, which only opens; the one place the kit's `awskms` client is made, with instance-role credentials through IMDSv2 only and `DescribeKey` before the database is opened), the store, the send-hash root and the salt key (only where `MAIL_PASSWORD_SIGN_IN` lets people sign in with a password here, never under `Options.ExternalSignInOnly`; anywhere else none is made, and one a database holds is left unopened), the web clients' sealed secrets where the configuration names one (`webclients.go`: opened before the registry, never a reason to stop the start; [below](#data)), the registry and the sync engine, the service (told whether people sign in, `Deps.PasswordSignIn`), REST, `/mcp` mounted as the API's JSON 404 (no MCP is served: `internal/mcp` is mounted nowhere), an edition's page when `MAIL_WEB_DIR` names one, metrics, the listeners, the startup hints (among them, at every start, a warning with the counts of the mailboxes outside the operator workspace, which no instance key reaches: `warnWorkspaceMailboxes`, never where people sign in, under `Options.ExternalSignInOnly` or `MAIL_PASSWORD_SIGN_IN`, never stopping the start, never an address or an id; one warning naming the retired `MAIL_MCP_*` variables the environment still sets to ask for MCP; and the invitation hints only where people sign in with a password and a page is served), the retention sweeps (unused invites, keys pinned for an identity no sign-in linked, expired tickets and reset invitations, send records, removed mailboxes past their 30 days and the mailbox journal past its 90, at start too) and a shutdown that gives the listeners fifteen seconds and waits for the rest. Another binary that must run the same server calls it too, and decides through `Options` only what is its own. `Options.Extensions` mounts routes before the console's catch-all and refuses at start any that is malformed, claims the root, names a host (which the mux would try before every core route), or duplicates, conflicts with or would take a request from a core route, judged with every core route switched on. An extension may sign people in through an identity provider (`Service.SignInExternal`, `Service.PinIdentityKey`, `Service.EnrolExternal` for a person's first account key under the product key the provider delivers, and the provider's step-up, `Service.MarkExternalStepUp` and `Service.ExternalStepUp`), suspend and resume a person on a decision taken elsewhere (`Service.SuspendPerson`, `Service.ResumePerson`), close and reopen a team from another source (`Service.CloseTeam`, `Service.ReopenTeam`) and stop the keys a person created before a moment (`Service.RevokeKeysCreatedBefore`). Its `Deps` also run the work it does in the background for as long as the daemon runs (`Deps.Go`: asked while the extension runs at start, started once every route is mounted, on a context that ends when the daemon stops, whatever stops it, and awaited without a bound, as the sync engine is, before the engine, the registry and the database close; asked once the start has begun, it is dropped and logged at error, never run), open the extension's own secrets with the daemon's sealer (`Deps.OpenSecret`, only an envelope sealed for `secrets.ExtensionSecret(ref)`: any other binding's does not open), seal and open the keys and credentials it keeps in its own state (`Deps.SealKey`, `Deps.OpenKey`, only for `secrets.ExtensionKey(ref)`), open the credential of an OAuth client of its own that the service manager handed the daemon as a file (`Deps.OpenOAuthClient`, for `secrets.OAuthClient(ref)`; `ErrOAuthClientRef` for a ref of the core's own clients, `ErrNoEnvelope` where there is no such file, and `ClientSecretLost` telling an error that asking again does not change), register its metrics on the registry `/metrics` serves, beside the core's (`Deps.Metrics`), keep its own small state in the database it describes (`Deps.State`, `extension_state`), which a restore takes back with that data, and hand back what a route of its takes below a prefix and does not answer to what the core mounts at `/` (`Deps.Console`: the console, with `Options.Pages`, or, when the daemon serves none, `webui.Fallback`, the API's JSON 404 under `/v1`, `/mcp` and `/.well-known` and a plain 404 for any other path no route takes; never nil in `Deps` that `Run` made). `Options.Freshness`, which only such a binary sets, is asked before a person's act that widens access or touches a team's shared data (`service.Freshness`); `Options.LinkGate`, which only such a binary sets, is asked before a mailbox is linked into a workspace and told once a link committed (`service.LinkGate`); under a source that mirrors a directory the daemon names at start the local personal workspaces a document would not replace. `Options.ExternalSignInOnly`, which only such a binary sets, has the service refuse every password and invitation route and take its extension's sessions whatever `MAIL_PASSWORD_SIGN_IN` says ([`console.md`](console.md#signing-in-through-an-extension)); `Options.NameFollowsIdentity`, which only such a binary sets, names a person linked to an identity as the provider does at every sign-in, and nowhere else, and refuses their own renaming (the same section); `Options.Pages`, which only such a binary sets, adds headers of its own to the console's page documents it chooses, never one that protects the page, and small files beside them ([`console.md`](console.md#how-it-is-served)); `Options.TeamsWithheld`, an edition's choice and never a workspace source, has the service refuse every use of a team and the store sync none of their mailboxes, deleting nothing ([`workspaces.md`](workspaces.md#editions-that-withhold-teams)); `Options.KeysInPersonalWorkspaceOnly`, an edition's choice too, keeps API keys to personal workspaces: the service refuses creating a key in a team and raising what a key holds on a team's mailbox, lets no key reach a team's mailbox (one a database still holds included), and lists, revokes and takes away as ever ([`workspaces.md`](workspaces.md#api-keys)); `Options.SyncPauseOffered`, which `serve` sets (the operator pauses and resumes an operator mailbox from the command line), offers a person's pause of one mailbox's sync: another binary leaves it unset until its sync text says what a pause does, and the core then refuses every person's pause, never a recovery's pause nor a resume ([`workspaces.md`](workspaces.md#pausing-a-mailboxs-sync)). The hourly housekeeping also deletes the records of the requests an extension carried for a person once their time is over (`service.SweepRequests`). Right after the store opens, before the sync engine, the extensions and the listener, the start checks the usage totals migration 0030 keeps against every mailbox's rows and repairs what differs (the first start after that migration fills them), and the housekeeping checks them again daily, every 24th round; each says how many mailboxes and how long, never a figure, and a failure stops nothing. An extension runs a person's request through `Deps.Service`'s `ActFor` alone ([`workspaces.md`](workspaces.md#acts-an-extension-runs-for-a-person)). |
| `internal/config` | Environment only (`MAIL_*`, optionally seeded from `.env`). `Load()` returns every error at once; `String()` redacts secrets and names what seals the credentials (`credential_sealer=keyring`, `aws-kms`, or `keyring,opens:aws-kms` on the way back), never a KMS key's ARN. A web OAuth client's secret is given in clear (`_SECRET`) or, only where a key service seals the credentials, as the name of a file in `$CREDENTIALS_DIRECTORY` that holds it sealed (`_SECRET_SEALED`), exactly one of the two beside its `_ID`; `Load` checks the name's shape and never opens the file, which the commands that load the same environment are not handed, and `String()` says `unset`, `set` or `sealed`. `PasswordSignIn` (`MAIL_PASSWORD_SIGN_IN`, default false) is whether people sign in with a password here: off, the server has no people. `RetiredMCP` names, never by value, the variables of the MCP server earlier releases had (`MAIL_MCP_HTTP`, `MAIL_MCP_KEY`, `MAIL_MCP_ELICIT_SEND`) that an environment still sets to ask for MCP; nothing reads or refuses them. |
| `internal/obs` | `log/slog` with redaction of addresses and credentials, in every value of a line, an error included, and of what a web address carries before its `@` and after its `?`; Prometheus metrics, among them `mailserver_oauth_client_state{client, state}` (`WatchOAuthClients`): where each web OAuth client stands with its provider, exactly one state of each 1 at every scrape. |
| `internal/lockfile` | The data directory's lock: two daemons on one database would corrupt the index. |
| `internal/store` | SQLite through `modernc.org/sqlite` (no cgo): a writer pool with `_txlock=immediate` and `MaxOpenConns(1)`, a reader pool with `query_only`, embedded `.sql` migrations tracked by `PRAGMA user_version` (a table is rebuilt only through the runner's rebuild procedure, below), FTS5. The mailbox journal (`mailboxevents.go`, migrations 0020, 0021 and 0025): removals with their end, syncs turned off (one that stopped with the person a consent was bound to says `bound_stopped`), pauses and resumes of a team mailbox's sync (migration 0025), recoveries, deletions for good and strandings (a team mailbox the one person who read it lost in a way no protection refuses, with why and whom), each written in the transaction that makes it with who read the mailbox then, never with its address nor a name holding its local part, kept 90 days, and read per workspace in order by an extension that reports it elsewhere; and the notices it gives those readers, never whoever acted and never of a stranding or a resume, until they dismiss them, a recovery or the pause's end withdraws them, or their entry goes with the journal's 90 days. For an extension following an external directory (migrations 0022 and 0023, empty on a self-hosted server): the directories it follows and what each said of a person (`directory.go`, the person's row kept, gone, after their deletion until it releases them), held memberships (`HeldReaderSQL`), an extension's own state (`extstate.go`; what it keeps of a mailbox it links goes into the write that creates the mailbox, `WriteExtensionPutsTx`), and the marks of the workspaces from another source whose snapshot changed, written by the schema's triggers (`changes.go`; a password that starts or stops being refused, which no trigger can tell, by the write that records it: `PasswordRefused` in `syncstate.go`, two refused logins in a row or more, read from the engine's bookkeeping and never stored, the mailbox's state staying `active`); what an extension reads of them (`journalreads.go`), why a mailbox does not sync (`PauseSQL`, one ordered table beside the engine's rule, empty exactly when it may, a pause last; the index rule, which ignores a pause, is what an action's recording asks, `IndexFollows`), and one read transaction on the query-only pool (`ReadTx`). The record of each request an extension carries for a person (`requests.go`, `extension_requests`, migration 0029), written by the write that decides it, and when an access row last gained a flag (`mailbox_access.raised_at`); an extension's state listed by prefix as a range of its primary key. What a mailbox holds (`usage.go`, `Usage`): usage rule 1 (`RuleVersion`), a logical, deterministic figure, the bytes of every value of its messages still in their folder, their parts, its folders and its open drafts (8 for a number, 0 for `NULL`), never the full-text index, the caches, sends or the journals, beside the mail server's own sizes (`ProviderBytes`); the columns it counts are listed in code and held to the schema by test, so a migration that touches those tables decides what counts and whether the version moves. That figure is also kept per mailbox as its rows change (`usagetotals.go`, migration 0030, [`workspaces.md`](workspaces.md#migration-0030)): `usage_days`, by UTC day of `internal_date` (floor division), and `usage_fixed`, a mailbox's folders and open drafts, moved by `usage_*` triggers in the transaction of every write to the four counted tables, each row's bytes written out over exactly the rule's columns, with no foreign key (a mailbox's delete takes its rows, after every trigger of its cascade), no `CHECK` (a delta never refuses a write) and never an `INSERT OR REPLACE` into those tables, whose rebuild must create the triggers again; the migration leaves them empty, and `ReconcileUsageTotals` fills them from the rows and later checks them (`CheckUsageTotals`, one read of the totals against the rule's scan, day by day) and repairs a mailbox that drifted (`RepairUsageTotals`, the scan inside the write that replaces its totals). It also indexes `messages.dup_of`, which every delete of a message runs its `ON DELETE SET NULL` by. What a followed workspace holds is read from those totals, never scanned (`WorkspaceBytesTx`, in the caller's read transaction: each mailbox, live and removed, with its pause, whether it is pending and its bytes, of them those dated on or after a day; `FollowedWorkspaceBytes`, one sum per followed workspace). How many mailboxes lie outside the operator workspace (`workspacemailboxes.go`, `CountWorkspaceMailboxes`: personal and team, live and removed). A write that panics is rolled back before the panic goes on, so it leaves nothing and gives the one writer back. A search counts what it would gather of the text index before it gathers any of it (`matching.go`), and one reads it at a time. |
| `internal/secrets` | The `Sealer` interface: seal and open with a context and a `Binding` (the purpose, one of `credential/oauth-token`, `credential/password`, `send/hash-root`, `auth/kdf-salt-key`, `extension/secret`, `extension/key` and `credential/oauth-client`, the only ones a key service's policy has to allow; `extension/secret` only for a binary that embeds the daemon with an extension that keeps a secret outside the database (`secrets.ExtensionSecret`, opened through `app.Deps.OpenSecret`; no row holds it, so `rewrap-credentials` never reaches it: it is sealed again and re-installed); `extension/key` only for one whose extension keeps a key or a credential sealed in its own state in the database (`secrets.ExtensionKey`, through `app.Deps.SealKey` and `OpenKey`: restored with the database, and never reached by `rewrap-credentials`, so it opens only under the key that sealed it, a keyring key by its id (a rotation or a move to KMS that drops it loses it) or a key service's key with the `MAIL_ENV` that sealed it); `credential/oauth-client` only for one that seals its OAuth clients' own credentials, under a key service (`secrets.OAuthClient`, its ref the client, never a mailbox, `google/web` and `microsoft/web` for the daemon's own web clients, which it opens at start; no row holds one, so `rewrap-credentials` never reaches it, and nothing in this repository seals one); the ref, a credential's account id, a meta row, an extension's name for its secret or key, or a client's name; both held by every sealer to the encryption context's rule), say without opening an envelope whether it is known and whether it is current; a `Composite` seals with its active sealer and opens what any of its sealers knows. An envelope that does not open is reported only as `ErrDecrypt`, `ErrUnknownKey` or `ErrMalformed` (`DoesNotOpen`); any other error says the sealer could not try. The `Keyring`, the self-hosted default, is a versioned AES-256-GCM envelope (`v1‖keyid‖nonce‖ct‖tag`) whose additional data binds the ref and the purpose's label (for a credential, its field, as every stored credential was sealed); rotation by key id, and id 0 is reserved for an envelope no keyring key sealed (a `THCSEAL` one, under a key service's data key). `kmssealer` is the other sealer: a `THCSEAL` v1 envelope (the kit's `thcseal`) per secret, with a data key of its own that a `kms.Wrapper` makes and unwraps under the encryption context `{service: mailie, env: MAIL_ENV, purpose, ref}` (`kmssealer.EncryptionContext`); it knows every `THCSEAL` envelope, holds one current when its provider byte is the wrapper's (the KMS key that wrapped it is inside KMS's undocumented ciphertext, and the env and binding only in the additional data, so neither is decidable from the header), and reports another provider's envelope as `ErrUnknownKey`, one that does not unwrap or authenticate as `ErrDecrypt` and `ErrSealedElsewhere` (most likely another KMS key or another `MAIL_ENV`: settings to put back, which no key given beside it and no rewrap can stand in for), and any other KMS error as it is. It links no AWS SDK. `secretstest` has a second sealer and a fake `kms.Wrapper` for tests. |
| `internal/keyscheme` | Mailie's profile of the kit's key scheme, phase 3: the account profile (labels, the platform's password preparation and KDF bounds, base64url, the platform's recovery code), the 61-byte password and recovery wraps of an account key bound to the person's seal id, kind and public key, the server's salt for an address, the wrap under the product key (the kit's Mailie profile, bound to the seal id), the browser vault's additional data, the seal domain (`ML`, `mlv1`) and kinds, and grants of a mailbox's key at `GrantRow(namespace, namespace, seal id, epoch)` that open only to the mailbox's public key. Parameters and checks only, no primitive of its own; the server's checks are `CheckAccountWrapShape`, `CheckGrantShape`, `CheckPublicKey` and the spellings of seal ids and namespaces. The profile is the kit's `profiles/mailie` (v0.14.0), named here by aliases and forwarders; the server's salt, the address as it is stored and drawing seal ids stay in `server.go`. Its golden vectors in `testdata/`, written by Go, opened by `web/src/crypto/mailie.ts` (which re-exports the kit's TypeScript profile) and, version 1's, frozen by the kit as its `vectors/mailie/key-scheme-v1`. Version 2, for an edition whose service keeps an address book, adds the kind of a challenge an address book's feed answers (`KindFeedChallenge`, which nothing in the core seals) and the scheme's one derivation of its own, an address book's key at rest under the account key, in the console alone (its Go is the vectors' reference, `addressbook_test.go`; `testdata/v2/`). See [`key-scheme.md`](key-scheme.md) and [`key-scheme-threat-model.md`](key-scheme-threat-model.md). |
| `internal/auth` | API keys `prefix.secret` hashed with Argon2id (PHC strings), scopes `read < write < send < admin`, restriction to accounts, expiry, revocation; a stopped key says why (`stop_reason`, migration 0017: revoked by hand, its creator gone, disabled, suspended or deleted, their account recovered or reset, its last mailbox removed). Also the console's people, where a server has any (a self-hosted one has none unless `MAIL_PASSWORD_SIGN_IN` says so): users (instance roles `owner`/`member`; active, disabled here, or suspended by an extension, `suspended_at`, migration 0018, which ends every way in and keeps their grants, unusable, for a resume; a disable here stands over a suspension) and a password the server never receives (`accountkeys.go`, the key scheme's ceremonies of [`key-scheme.md`](key-scheme.md) section 12: the challenge, sign-in with an auth key, sign-up, the two-step password change, recovery, the step-up, the reset invitation (`CreateReset`, which nothing calls since the command line stopped printing one), which also enrols a person from before the key scheme who never did: the upgrade that checked an old password hash once existed in one release only; the auth verifier, the account public key written once, the wraps and the target salt), sessions (a 43-character opaque token stored as SHA-256, 14 days at most, never extended, with a step-up time), the ceremonies' single-use tickets, and single-use invitations, to the instance or to a team; and the identities an identity provider names a person by (issuer and subject, linked only to the new person a first sign-in with a verified address creates: an address somebody here has already is a conflict, never a link), with the public keys pinned for each, never replaced and deleted only with their person, and compared, read only, at a step-up through the provider. A person who signs in only that way has no password, and no auth key signs them in; their account key is wrapped under the product key the provider delivers to their page (`platformwraps.go`, migration 0015: the platform wrap, stored insert only and never opened, and the first sign-in's single-use enrolment ticket, since no session exists for such a person before their account key does). For an extension's one write, Tx forms that open no write of their own (`SuspendTx`, `ResumeTx`, `RevokeSessionsStartedBeforeTx`, `Keys.RevokeCreatedBeforeTx`) and a step run in the transaction that creates a new person (`ExternalSignIn.PersonCreatedTx`); a forced disable, deletion or reset journals the team mailboxes it strands. A person acting through an extension (`KindPerson`) is a person with no session and no key, built only by `service.ActFor` and `service.ActSignedIn`; whether a sign-in an extension proved elsewhere still stands (`signedin.go`, `RequireSignIn`) is decided by its age and by what ended that person's sessions here, in whole seconds; and a person's sign-out everywhere asked at a moment ends the live sessions started by then and records it (`SignOutEverywhereFor`). `authtest` mints cheap users and keys for tests. |
| `internal/workspace` | Workspaces (a person's personal one, teams, the one operator workspace), their members and the per-mailbox grants (`read`, `act`, `send`, and `manage`, which owners and admins hold by their role and members only as a stored flag), with the protections that hold inside each write: a local team keeps an active owner, and a team mailbox someone reads keeps a reader, a removed one kept for a recovery included until it is deleted for good (`store.KeptReaderSQL`: who would read it once recovered). A workspace's kind, source and person never change (migration 0016). Only a local team goes with its only member (`GoesWithPersonSQL`, the one rule for deleting it, its mailboxes and the last-reader test); a team whose source is not local outlives its people here, its last one included, and has no last owner here. A team may be closed (`closed_at`, migration 0019): a gate on use beside the reading rule (`store.OpenWorkspaceSQL`), so its mailboxes reach nobody and sync nothing, and nothing in it changes until it reopens, with everything kept. Mailbox keys and the grants sealed with them (`sealed.go`, [`key-scheme.md`](key-scheme.md) sections 8, 9 and 12.11 to 12.15): public halves, namespaces and 88-byte grants a browser made, checked for their shape, written once, and taken with `read`; who reads is one rule, `store.ReaderSQL` (the flag, and on a mailbox that has a key a grant at its current epoch, on a mailbox that is not removed: `store.LiveSQL`). The `Source` (local, or one that mirrors an external directory) says where workspaces come from; under the second, `mirror.go` writes what the directory's documents say — teams by the directory's ids, the person's personal workspace, memberships listed and ended without the refusals of a local change, held while the directory's generation is unconfirmed and an end would strand a mailbox — and `StrandCandidatesTx` says, before a change no protection refuses, which team mailboxes, live or removed and kept, it leaves with nobody who reads them; `snapshot.go` reads who holds what on a workspace's mailboxes, by the one rule, for an extension to report, and whether each was ever authorized (`Pending`: no credential yet). A removed team mailbox's grants take one change, flags taken away, its last kept reader keeping read; a change that adds a flag records when (`raised_at`), and one may say what it was drawn from (`GrantChange.From`). Who may change what is the service's. See [`workspaces.md`](workspaces.md). |
| `internal/ratelimit` | Token buckets per address (IPv6 per /64) and per key prefix. A failed authentication is reserved on the prefix and given back if the credential proves good; it is never charged to the whole address, which would lock out good credentials behind the same NAT. |
| `internal/backup` | The snapshot (`VACUUM INTO` from a `mode=ro` connection), `integrity_check`, the `.mlbk` format (AES-256-GCM STREAM chunks under a KMS data key, the header as additional data) and restore. KMS and S3 sit behind small interfaces; `aws.go` is the only file that talks to the AWS SDK, and `backuptest` has the fakes. See [`backup.md`](backup.md). |
| `internal/events` | The journal (`events`), written in the same transaction as the change it records, and the live fan-out bus. |
| `internal/xoauth2` | The XOAUTH2 SASL mechanism, client and server; go-sasl does not have it. |
| `internal/netguard` | Refuses loopback, private, link-local and CGNAT addresses in `net.Dialer.Control`, on the address already resolved: what stops a host typed into the console from becoming SSRF. |
| `internal/provider` | The `Mailbox`/`Session`/`Sender` interfaces and a `Profile` per provider. `providertest.FakeMailbox`, a stateful fake, is the seam of the sync tests. `internal/provider/imap` is the only implementation and the only package that imports `imapclient` and `go-mail`; an IMAP login sends a password only once the server greeted, a tagged `NO` to it refuses the password unless its words say something else is wrong (`refusesPassword`), and a login sent and never answered is `ErrLoginUnanswered`, told from one never sent. |
| `internal/mime` | A lenient parser over go-message; parts ↔ IMAP sections. |
| `internal/account` | Accounts, their credentials and OAuth flows, the registry of token sources. A password mailbox's new password replaces the old one only once a login with it worked (`ReplacePassword`), on a new grant's path: the interactive slot, one at a time per mailbox, the mailbox built with the old one forgotten before the waiting worker is woken. No password's login is begun with too little of its caller's time left to finish it and store what it proved (`TimeToProve`, `ErrNoTime`). A person's link carries the mailbox's first key, or says that it has none on purpose (`Keyless`); what an extension keeps beside the mailbox is made in the transaction that creates it (`Beside`). A link at the provider (`links.go`, `identity.go`) creates a Gmail or Microsoft mailbox from the address the provider's ID token names, only at its return; the token must carry a usable subject (`sub`: present, at most 255 bytes, visible ASCII), which is returned with Microsoft's tenant beside the address for the trial codes, and stored, logged or put in an error nowhere. Removing a mailbox keeps it 30 days (migration 0020), used by nothing, then deletes it for good, and ends its pause; a recovery pauses its sync, where its consent stands, until someone who may resumes it (migration 0025); a link that never connected is deleted at once ([`workspaces.md`](workspaces.md#removed-mailboxes)). A Google mailbox deleted for good has its grant revoked at Google once the deletion commits (`revoke.go`), best effort, the token opened in the deleting transaction and never logged. Where a web client stands with its provider (`webclient.go`): one whose sealed secret has not opened is `Unusable`, offers no consent and asks the provider nothing, its mailboxes going on with the access tokens they hold and then refused as temporary, never moved to an error; `OpenWebClient` gives it the secret later, to the token sources already built too; and `ProveWebClient` has one mailbox's token refreshed once per start ([below](#data)). |
| `internal/sync` | One worker per account with three sessions of fixed role (`idle`, `sync`, `interactive`); a paused mailbox has no worker and keeps its interactive connection between calls. A server that ends its connections is tried less and less, one that serves for minutes first is not, and a restart goes on with the wait it was in. |
| `internal/service` | The use cases and **all** authorization, account ownership included. A concrete struct, not an interface. Whether anybody signs in is decided here (`Deps.PasswordSignIn`, `Deps.ExternalSignInOnly`): on a server with no people, every route that signs in with a password, signs up, recovers or resets a password or creates an invitation is `not_authorized` (`errNoPeople`), and a session is refused at authentication and every re-check as an unknown one (`unauthorized`), never looked up. What an extension that follows an external directory calls (`directory.go`: a person's document applied in one write, at a first sign-in in the transaction that creates them; the directory's generation, resets, confirmation and cursor; a closed person forgotten and released; `journal.go` and `snapshot.go`, what it reports: the journal as its outbox, the followed workspaces and their change marks, its own state, a snapshot of who holds what) takes no principal, and no transport calls it (a test parses the transports to hold it). `freshness.go` is the hook asked before fourteen acts of a person (`Deps.Freshness`). `linkgate.go` is the link gate (`Deps.LinkGate`): asked, outside every write and before anything is dialled or stored, before a mailbox is added by its address, linked at the provider or authorized for the first time, its answer read as the freshness hook's (a re-authorization asks nothing), and told once such a link committed, never naming the mailbox. `usage.go` is what each mailbox of a followed workspace holds under usage rule 1, read from the store's kept totals in one read with the workspace's own check (`WorkspaceBytes`, `FollowedWorkspaceBytes`), for an extension, with no principal. `links.go` starts a link at the provider and checks its return before its code is taken. `issuedkeys.go`, `issuedapply.go` and `issuedreport.go` are the keys an extension's issuer makes: recognised and checked first, mirrored page by page with their cursor in one write (a savepoint per record, so none fails its page), judged once, reset with the directory and never widened, stopped here by the operator or the creator's state, kept no longer than [`workspaces.md`](workspaces.md) says, and reported. `AccessChanged` is what an open stream, a long poll or a download checks its caller again at. `delegated.go` is how an extension runs a person's request with no session (`ActFor`, `PersonActs`): each act the use case a session runs, with the request recorded once in its write, narrowings never undoing a newer widening; every exported method refuses such a person first (`ErrNeedsOwnSession`), and `refusals.go` names each refusal for an extension (`RefusalOf`). Beside the session's acts it runs a removed mailbox's kept index off (its person's or its team owners'), a sign-out everywhere before a moment and a batch of notices dismissed; and a recovery or a turn-off of a mailbox whose removal changed since is answered by what it is now. `signedin.go` is how an extension adds a password mailbox, with no key, or gives one its new password, for a person it proved signed in elsewhere (`ActSignedIn`): the proof stands in the place of a session's step-up, asked again in the write, and serves one act; nil is committed and an error wrote nothing, and each refusal is one word of a list of its own ([`workspaces.md`](workspaces.md#a-person-an-extension-proved-signed-in-elsewhere)). `logintries.go` bounds the logins mail servers refuse, per mailbox, per person and per login, for a session's acts too. |
| `internal/api` | REST under `/v1`, Server-Sent Events, the long poll; each, and a download between its chunks, checks its caller again once a commit may have taken their access (`Service.AccessChanged`), so a key revoked or stopped ends within a second. |
| `internal/mcp` | MCP tools, resources and transports (stateful Streamable HTTP, stdio), kept with their tests as a library nothing in this repository mounts (a self-hosted server serves no MCP of its own, platform decision 0065), for a later binary that serves MCP over the same service. One `sdk.Server` per session, built for the key that opened it, with the same tool definitions for the whole process (the SDK's `SchemaCache` keys each schema by pointer, forever), and an event store of its own bounded in bytes and age. See [`mcp.md`](mcp.md). |
| `internal/webui` | Serves an edition's built page from `MAIL_WEB_DIR` through `os.Root`, mounted last (a self-hosted server sets none: `GET /` answers 404); unknown `/v1/`, `/mcp` and `/.well-known/` paths answer a JSON 404, with any method, whether a page is served or not (`webui.Fallback` is the catch-all where none is). What a binary that embeds the daemon adds to the page documents and beside them (`Pages`) never weakens the page's own headers. A transport, for the import rules below. |
| `it/` | The integration tier's services: Dovecot 2.4.5 and Mailpit. |
| `web/` | The console's core: Vue 3 and TypeScript, without a router, Pinia or a UI library, which an edition compiles from source in a project of its own; nothing here builds or serves a page. A Node project of its own, checked by `make web-check` (typecheck and Vitest, under the specs' own edition, `web/test/edition.ts`): `go.mod` ignores it and `make check` never touches it. See [`console.md`](console.md#editions). |
| `deploy/` | The self-hosting packaging, described in [`self-hosting.md`](self-hosting.md): a `Dockerfile` (Go builds a static binary onto distroless `static-debian13:nonroot`, the daemon alone, API only, with no console; base images pinned by digest; the build context is the root, where `.dockerignore` is an allowlist), a `compose.yaml` (read-only, no capabilities, the port on the host's loopback, the database on a named volume) and example systemd units: `mailie.service`, hardened, and `mailie-backup.service` with its timer. |
| `scripts/export-public.py` | `make public-source`: the public source as an allowlist of the checkout, without history: exactly what Git tracks there, refusing a file Git ignores or does not track yet, symlinks, environment files, local secrets and databases, and forbidden strings. CI builds and tests the export on its own. |

### The console's editions

`web/src` is the core an edition of the console compiles from source. It ships no edition: the open
edition (`web/src/open`), which a self-hosted server served, was deleted, and a self-hosted server
has no web console. The hosted service's app is an edition, in a private repository: it compiles
`web/src` and adds reading and writing mail. The core's specs run under an edition of their own
(`web/test/edition.ts`). The core never imports from outside `web/src`, and names nothing of the
hosted service; `web/test/editions.spec.ts` enforces both.

A development checkout of the hosted service nests its private repository at `commercial/`. This
repository ignores that directory (`.gitignore`, `go.mod`'s `ignore`, the `Makefile`'s `fmt` and
`lint-layout`), and the exporter never exports it. Nothing here may depend on it.

## Rules

### Build

- **No cgo.** `CGO_ENABLED=0` in the Makefile and in CI for every build. The race detector is the
  one exception: on Linux it needs cgo, so the race runs alone turn it on there (`make test-race`,
  `make cover`, CI's `go test -race`), and nothing they build ships. `modernc.org/sqlite` and
  `modernc.org/libc` are upgraded together or not at all.
- **Configuration is environment only.** No YAML, no TOML. Logs go through `slog` with fields, never
  `fmt.Println`.
- **Errors** are sentinels (`errors.New("pkg: …")`) checked with `errors.Is`/`errors.As`. The API
  answers `{code, message}` with seven fixed codes and never says which credential check failed.

### Authorization lives in the service

- **No duplicated logic between REST and MCP.** Handlers and tools are thin adapters over
  `internal/service`, where every authorization decision is made. `depguard` (`.golangci.yml`)
  stops a transport (`internal/api`, `internal/mcp`, `internal/webui`) from importing `store`,
  `sync`, `provider`, `account` or `workspace`. If a rule appears on both sides, it is in the wrong place.
  It holds for `internal/mcp` though nothing mounts it: a binary that serves it later serves the
  service's rules, never its own.
- **Access is decided in `internal/service`.** Every mailbox belongs to its workspace. A person
  sees one as an active member of that workspace who holds a grant on it (`read`, `act`, `send`,
  `manage`) or, as its owner or admin, manages it by their role, and each use needs its flag;
  an instance key reaches only the operator workspace's mailboxes. Another workspace's mailbox, or
  one the caller neither holds anything on nor manages, is `not_found`, never `forbidden`, and
  listing filters in SQL with the same rule as fetching one. No role — a team's owner or admin, or
  the instance's `owner` — reads, acts on or sends from a mailbox by being one: an owner or an
  admin sees its card and decides who holds what, `read` passes only from one of them who reads
  it, and `act` and `send` from any of them. On a mailbox that has a key, reading takes the flag
  and a grant at its current epoch, by one SQL rule (`store.ReaderSQL`) that access, listing, the
  last reader and sync eligibility all build on; a member who holds the flag without it waits for
  the key and reads nothing. Writing a mailbox key, and a grant for someone else, takes a step-up
  within ten minutes on that session (a sign-in counts), checked in the transaction that writes;
  a person an extension proved signed in elsewhere has no session and writes neither, so a mailbox
  linked for them starts with no key. The server stores public keys and grants and never a mailbox's
  private key. See [`workspaces.md`](workspaces.md).
- **Freshness gates; it never authorizes.** Where workspaces come from a directory elsewhere, the
  service asks an extension (`service.Freshness`) before a person's act that shares a key, raises
  flags, creates a key, links into a team (a link at the provider at its start and again at its
  return), starts a team mailbox's consent again, switches its sync,
  acts on it or sends from it, or, as an owner, deletes a removed one for good or turns its kept
  index off: after the act's own read-only checks and outside every write, since
  the answer may apply a document. The act's write then asks again who may, in its transaction (an
  act that writes nothing first asks again at once), so an answer that ended the actor's place
  stops it, and nothing changes. An outage is `internal`, "upstream: …", with a `Retry-After`.
- **A console session is a bearer token, never a cookie**, where people sign in at all (a server
  with no people refuses every session as an unknown token). It travels only in `Authorization`,
  which `service.Bearer` alone reads, as presented; a credential an extension's key issuer claims
  (`service.KeyIssuer`, [`workspaces.md`](workspaces.md), "Keys an issuer makes") is checked first,
  against the keys it made and never by Argon2id; otherwise
  sessions and API keys are told apart by their shape (a key has a dot). Person routes
  (`/v1/auth/*`) refuse API keys. A session lasts what it was started for, 14 days or less for one
  an extension starts (`SignInExternal`, `EnrolExternal`), and nothing extends it; the schema
  refuses an update that moves an expiry later and an insert that would replace a session. A
  personal key created in such a session lasts what the person chose for it. A person who signs in
  through an extension is given a session only once they have an account key.
- **An external identity never takes over a person.** Accounts are never linked by matching
  addresses: an identity seen for the first time only creates a new person, and an address somebody
  here has already, however they sign in, is `conflict`, with nothing created or linked.
- **An OAuth flow belongs to whoever started it.** Its owner is checked in the same statement that
  takes the row, `oauth_pending`'s `DELETE` or `oauth_links`' `UPDATE` (`taken_at`), **before** the
  code is exchanged; another owner's is `not_found` and the row stays. The web flow's redirect is
  `MAIL_PUBLIC_URL + /oauth/return`, never derived from `Host`, and a console that is not on
  loopback is never offered the loopback flow. Refreshing uses the client that issued the token
  (`accounts.oauth_client`); `invalid_client` is a configuration error, not a dead grant.
- **A link at the provider learns its address there.** A person links a Gmail or Microsoft mailbox
  through the web flow without typing its address: the authorization asks for `openid email`
  beside the mailbox's scopes, with the provider's account chooser and no hint, and the address is
  the one the token endpoint's ID token names, checked for this client, issuer and tenant (no
  signature, as OIDC allows for a token taken there). Nothing of the mailbox exists before the
  return: a link (`oauth_links`, migration 0026) holds only its state, its PKCE verifier and what
  was asked for, never a key or an address, for about 20 minutes. Its return carries the
  mailbox's key, is checked before its code is taken, and creates the mailbox, its key and its
  linker's grant in one transaction once one login as that address worked. Re-authorizing keeps the
  mailbox's scopes and `login_hint`; the ID token, the account's identifier at the provider and its
  tenant are never kept. The link requires the token's subject (`sub`, which OpenID Connect
  requires): one missing, empty, longer than 255 bytes or holding anything but visible ASCII is
  refused as the other checks are, naming only its check; the `sub`, and Microsoft's tenant
  lowercased, are returned beside the address for the trial codes, and stored, logged or put in an
  error nowhere (`linkIdentity` prints, logs and encodes as `[link identity]`).
- **Private account hosts are refused when dialing**, through `netguard.Control` on the IMAP and SMTP
  dialers, unless `MAIL_ACCOUNT_ALLOW_PRIVATE`. A password account logs in once before it is saved.
  Tests that connect to the in-process IMAP server on `127.0.0.1` turn `AllowPrivate` on, as the
  integration tier does; the ones that prove the refusal leave it off.
- **The console never shows the server's `message`**: it translates the `code`. The `state_reason`
  of a failed consent is a fixed English text (`account.Reason*`), never the provider's.

### IMAP

- **Never `ENABLE QRESYNC`, never ask for `X-GM-*` items.** go-imap v2 drops the connection on any
  response it does not know. The sync track (`condstore` or `uidpoll`) is chosen from `Caps()` at
  run time, never assumed from the provider.
- **Always UID.** IMAP commands take an `imap.UIDSet`: the dynamic type of the `NumSet` decides
  between UIDs and sequence numbers, and getting it wrong changes the wrong message.
- **Unilateral data handlers only write to a channel.** They run on the client's read goroutine;
  issuing a command there deadlocks the connection.
- **What a server says is read within bounds, by us first.** Every connection goes through a reader
  of our own in front of go-imap (`wire.go`, `wire_answers.go`, `wire_fetch.go`,
  `internal/provider/imap`), which follows the grammar and hands the library only what is within
  bounds, each a constant beside its reason, past what the largest honest mailbox or message has.
  What a stranger wrote in a message is cut or left out, and the connection stays: a structure nobody
  can read as much as one past a bound, and one folder whose name is none, never the folders beside
  it. Anything else past a bound ends the connection. What counts of a server's time is the time it
  was waited for: thirty seconds of silence in the middle of an answer, or five minutes for one in
  all. All the connections together have one bound as well (`held.go`): past it one ends, the one
  that holds the most of the workspace whose mailboxes hold the most together, so whoever links many
  mailboxes at a server that says too much pays for them, and nobody else does. A set of numbers from a server is counted before it is ever expanded,
  a `FETCH` is walked and never collected, and an `EXPUNGE` that names no message is never sent. A
  new version of go-imap runs `FuzzTheWireReadsAsTheLibraryDoes` before anything else.
- **A listing is compared outside the write.** What a server says of a whole folder, its flags or
  its UIDs, is compared with the index on the reader pool as it comes, held by nobody, and what
  differs is written a few hundred rows at a time: there is one writer for everybody. The rows of a
  folder that was renumbered, or that is gone, are marked and deleted the same way, and a stop in
  the middle is gone on from. Until its last row is marked, a renumbered folder keeps the
  UIDVALIDITY it had, under which the server refuses a UID that is another message by now. What a
  server signals is looked at again no sooner than the last look took.
- **A panic ends one connection, never the daemon.** Every goroutine that handles one mailbox
  recovers through `obs.Panicked`, which says the panic's type and stack and never its text.
- **What a stopped mailbox has open ends** within ten seconds, a download under way included, unless
  it was only paused or started again.
- **Three connections per account.** One `idle` session (inbox only), one `sync`, one `interactive`,
  which serves every read and action. Gmail allows 15 for all of a user's apps together.
- **No reader bound to a connection crosses the provider boundary.** Parts and attachments are
  written to a temporary file while the session is held, and only then handed over.
- **Reading never changes the mailbox.** `BODY.PEEK` in a folder opened with `EXAMINE`; read tools
  never mutate (`get_message` does not mark a message read).
- **One tool, one class of annotation.** `trash_message` is separate from `move_message` because
  annotations are per tool.
- **No permanent deletion.** The only `\Deleted` + `UID EXPUNGE` in the daemon is the move fallback
  without `MOVE`, limited to the moved UIDs and requiring `UIDPLUS`.

### Sending

- **Sending needs confirmation.** `confirm: true` is required on every send, before anything is
  reserved or dialed. Never relax this in a test or behind a flag.
- **Idempotency is reserved in the database before the SMTP server is dialed.** A connection that
  drops or goes silent after the body started becomes `unknown`, which is never retried
  automatically (Exchange delivers both copies). A 4xx/5xx answer at the end of `DATA` is a refusal
  (RFC 5321): `failed` (`provider.ErrAfterData`), and never retried either.
- **Who may send is asked again** by `Outgoing.BeforeDial`, under the account's lock, before every
  connection. An SMTP AUTH refusal never changes the account's state: whether the grant died is
  IMAP's to say.
- **A submission is bounded and ends with its caller** until the body begins: the greeting, the whole
  conversation and the time each may take. `SendResult` carries nothing the server said.
- **The Sent copy.** Never `APPEND` for Gmail and Microsoft, which file it themselves; only for
  generic IMAP with `save_sent_copy=1`.
- **RFC ids without brackets in the database.** The `<>` are added in one place, the go-mail
  builder. `msg_id` is the local foreign key and `message_id` is the header: never mix them.

### Data

- **Rebuilding a table.** SQLite drops a constraint only by rebuilding the table, and an ordinary
  migration runs with foreign keys on, where `DROP TABLE` cascades into every child: dropping
  `accounts` would delete every credential, folder and message. A migration that rebuilds a table
  says so on its first line (`-- migration: rebuild`) and runs through the runner's rebuild
  procedure (`store/migrate.go`): foreign keys off outside the transaction and read back, the rows
  of every table counted, the new table created and filled with every column named, the old one
  dropped and the new one renamed into its place (never the old one renamed aside first),
  `foreign_key_check` and the counts again before the commit, foreign keys back on whatever
  happened. A test fails any other migration that drops a table something refers to.
- **A schema newer than the binary** is refused (`store.ErrSchemaTooNew`): a binary never runs on a
  database a newer one migrated. Going back is the backup taken before the upgrade, with the binary
  of its time.
- **Events.** The journal row and the state change are written in the same transaction, and
  published only after the commit. Replay always comes from the `events` table; there is no history
  in memory. The mailbox journal (`mailbox_events`) is written the same way, and an extension that
  reports a workspace from another source elsewhere reads it as an outbox, per workspace from a
  cursor; which of those workspaces changed what it reports of them, and which people an identity
  signs in changed their own settings, the schema's triggers mark in the transaction of the change
  (`workspace_changes`, `person_changes`), so nothing is missed between two reads and nothing is
  kept in memory.
- **Secrets** are never stored in plain text, logged (the `obs` package redacts) or put in URLs.
  What the server must open again is sealed by a `secrets.Sealer`, for its binding, under the
  context of the call that needs it: the credentials, and the send-hash root (the key of a send
  record's hashes), which is random, made at the first start, kept in `meta` sealed and never
  derived from a key. The sealer is the keyring of `MAIL_CREDENTIAL_KEY_HEX`, or, with
  `MAIL_CREDENTIAL_KMS_KEY_ARN`, AWS KMS: a `THCSEAL` envelope per secret under a data key KMS
  wraps for the context `{service: mailie, env, purpose, ref}`, reached with the EC2 instance
  role's credentials through IMDSv2 only (unlike the backup, which takes the SDK's default chain),
  the keyring's keys then only opening what they sealed before. A root the configured keys do not
  open stops the daemon at start, naming what sealed it (`meta.send_hash_root_sealed_with`, kept
  beside the root for messages only); `rewrap-credentials` opens the root and re-seals the
  credentials and the root with the active sealer, which is how a server moves from the keyring to
  KMS, and back with `MAIL_CREDENTIAL_SEALER=keyring`. Only an envelope that does not open
  (`secrets.DoesNotOpen`) counts as a lost key: a sealer that could not try (a key service not
  reached, throttling, or that refused the call) stops the start too, but nothing then replaces the
  root or tells the operator to, and a root under another KMS key or `MAIL_ENV`
  (`secrets.ErrSealedElsewhere`) is replaced only with `--kms-key-lost`. TLS is mandatory for IMAP and SMTP;
  `AllowInsecureAuth`, which allows a plain connection, is set only by tests.
- **A web OAuth client's sealed secret.** `MAIL_GOOGLE_WEB_CLIENT_SECRET_SEALED` and
  `MAIL_MICROSOFT_WEB_CLIENT_SECRET_SEALED` name a file in `$CREDENTIALS_DIRECTORY` (systemd's
  `ImportCredential=`) sealed for `secrets.OAuthClient("google/web")` or `("microsoft/web")`, in
  place of the secret in clear; only under a key service. Once the send-hash root opened, nothing
  about such a file stops the start: a regular file of 4 KiB at most that opens is the client's
  secret before the registry is built; a key service that refuses it, or does not answer in 10 s,
  leaves the client unusable and the file tried again, 5 s doubling to 5 minutes, until it opens;
  one that is missing, or that does not open (`secrets.DoesNotOpen`), leaves the client unusable
  until it is sealed again and the daemon restarted. Both are one line at error, at start and
  hourly, with the variable, the file's name and a reason from a closed list, never the key
  service's own words, which name its key and this server's role. An unusable client harms no
  mailbox: the access tokens held are used until they end, and nothing is asked of the provider nor
  written on a mailbox.
- **A web client is proved by a real refresh.** A new secret would otherwise show only when the
  first access token ended. Once per start, in the background, the daemon has one live, active
  mailbox of each web client refresh its token now (another, three at most, when its own grant
  ended; another, however many there are, when Google answers `unauthorized_client`, which speaks of
  a grant given to an earlier client and never of this one's secret, at Microsoft a refusal of the
  client; again after 10 s and 30 s without an answer), stored exactly as an ordinary refresh is; any
  other failure leaves the mailbox's token and state alone. `mailserver_oauth_client_state` says where
  each client (`google_web`, `microsoft_web`) stands: `unset`, `unopened`, `unproved`, `proved`,
  `rejected` or `no_mailbox`, kept true by every later refresh and code exchange. Logs name the
  client and the state alone.
- **Consent.** Nothing of a mailbox's messages is stored before its consent to sync: a personal
  mailbox's person's, a team mailbox's workspace's (given by an owner or an admin on the team's
  behalf, recorded on the mailbox with who gave it, when and to which text). Withdrawing deletes
  the index in the same transaction: a person's withdrawal deletes their personal mailboxes'
  index, and a team's only where the team's consent is still the one migration 0011 copied from
  theirs (bound to them until an owner or an admin confirms it); switching a team mailbox off
  deletes it for everyone who reads it, telling each of them with a notice. A team mailbox nobody
  can read syncs nothing and is never switched on again. A removed mailbox keeps its index and
  syncs nothing for its 30 days, and is then deleted for good with it; withdrawing a consent, or
  turning a removed team mailbox off, deletes that index at once; a recovered one comes back paused where its consent stands, its index usable, and syncs nothing
  until someone who may resumes it (off where its consent is off; held where the operator's
  turn-off holds a personal one).
  Actions and sending each have their own consent, the actor's own, checked again right before
  the server is touched.
- **Backups: the host only encrypts and uploads.** It generates data keys with the encryption
  context exactly `{service: mailie, env: MAIL_ENV, purpose: db-backup, ref: <object key>}`
  (`backup.EncryptionContext`) and creates new objects under `db/` (`If-None-Match: *`, SSE-S3,
  never SSE-KMS); decrypting, reading, listing and deleting belong to another principal. Plaintext
  only in the run's 0700 directory. Never `query_only` on the snapshot connection (it refuses
  `VACUUM INTO`); `mode=ro` is the guarantee. AWS credentials come only from the SDK's default
  chain, never from `MAIL_*`. A restore trusts only the key it is given (`--kms-key-arn`), never the
  ARN in the header, which nothing authenticates.

## Tests

- `make check` is gofmt, vet, `lint-layout` and `go test -race ./...`, all offline: `imapmemserver`
  in process, a fake `go-smtp` server, `httptest` for OAuth, SQLite in `t.TempDir()`, MCP transports
  in memory.
- `make it` starts `it/compose.yml` (Dovecot, Mailpit) and runs `go test -tags integration`. It is
  the only place CONDSTORE, SPECIAL-USE and a real XOAUTH2 handshake run; CI requires it.
- `make web-check` is the console core's typecheck and unit tests, with no build; CI runs it in a
  Node 24 job.
- The contract fixtures in `internal/api/testdata/contract/` are written by the real handlers
  (`go test ./internal/api -run TestTheContractFixturesMatchTheHandlers -update`) and read by
  `web/test/contract.spec.ts`. Never edit them by hand or create them from the web side.
- Test names are sentences that state a guarantee (`TestAReadKeyCannotSend`), not `TestFuncName`.
