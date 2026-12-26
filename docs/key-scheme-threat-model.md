# Mailie's key scheme: threat model

- Covers: [`key-scheme.md`](key-scheme.md), version 2 (phase 3, and since version 2 an address
  book's key at rest, spec §7.1, and the feed challenge, spec §10.1), cited as "spec §n", and the kit
  underneath it, whose own security considerations (kit SPEC §13) apply and are not repeated.
- Status: written with the specification, before any server or console code that runs it, for the
  external review. It says what each party can and cannot do, and what remains possible; where a
  defence holds only against part of an actor, it says which part.
- Where it applies: "self-hosted" names a server whose people sign in with a password, which the
  core does only where `MAIL_PASSWORD_SIGN_IN` is on. A self-hosted server has no people by default
  (platform decision 0065): nobody signs in, its operator mailboxes have no key (spec §12.15), and
  only section 4.10 (an API key) applies to it.

## 1. In one paragraph

Phase 3 does **not** protect mail from the server: the index stays in clear, the server fetches
bodies and attachments live, and it holds every mailbox's credentials. What phase 3 does is take
the self-hosted password away from the server (it receives a derived auth key, never the
password), give every person an account key and every mailbox a key pair, and bind who may read a
mailbox to a sealed grant, so that phase 4 can seal content to the mailbox keys. Against a party
that copies the database or a backup, the keys hold: what it gets opens only with a person's
password (at the cost of Argon2id per guess), recovery code (150 bits) or id. secret. Against a
party that can write the database, they hold for what was sealed before it wrote, not after: it
can substitute a person's public key (section 5.3). Against a server that is itself malicious, the
scheme protects little in phase 3, and the most important reason is not cryptographic: the server
serves the console's code.

## 2. Assets

| Asset | Where it lives | Protected from |
|---|---|---|
| A self-hosted password | typed in the browser | the server, the database, backups, the network beyond TLS |
| `K_wrap`, the Argon2id master key | the browser, during a derivation | everyone but the page |
| The recovery code | written down by the person | everyone; the server sees only its proof |
| The account private key | the browser (in memory, and in the vault); wrapped in the database | the server, the database, backups |
| A mailbox private key | the browser (in memory); sealed in grants in the database | a copy of the database or a backup, people without a grant; not a party that writes the database (section 5.3) nor the server (section 5.2) |
| An address book's private key, `sk_b` | the browser (in memory, and at rest under a key derived from the account key, spec §7.1); sealed at the platform | the server, the database, backups; not a server that serves a modified console (section 5.2) |
| The contacts of an address book | sealed to the book's key at the platform; in clear in the page, and in the server while it fetches them (section 4.1) | a copy of the database or a backup; **not the server while it fetches them** |
| `sk_p` and id.'s root | id.'s page and Mailie's page, in memory | the Mailie server; the id. server |
| Who may read a mailbox | the "read" flag and a grant row | people without the right to give "read" |
| The public keys (a person's, a mailbox's) | the database, written once | the server's own bugs; not substitution by the server or a database writer (sections 5.3, 5.4) |
| **The mail itself** | the server's index, the provider, the server in transit | **not the server, in phase 3** (section 5.1) |
| Mailbox credentials | the database, under the server's sealer | outside this scheme (`docs/architecture.md`, `internal/secrets`) |

## 3. Assumptions

- **The console the browser runs is the code the server meant to serve, and is honest.** Every key
  of the scheme exists in clear only in that page. This is the assumption of every web application
  that encrypts in the browser, and the residual of section 5.2.
- TLS between the browser and the server, and between the server and id.
- The kit, the Go standard library, `@noble/hashes` and the browser's WebCrypto are correct; the
  kit's own considerations (kit §13: zeroisation is best effort, low-order points, engine quirks)
  hold.
- The server's clock, for the step-up's 10 minutes and the tickets' lifetimes; on the hosted
  service, id.'s `auth_time` for when a person last authenticated (spec §11).
- An extension that vouches for a person for one call, and for when they authenticated (spec §11),
  is part of the server's process and is trusted as the server is.
- On the hosted service, id. behaves as the platform's protocol says (kit §11).

## 4. Actors

### 4.1 A malicious or compromised server

The Mailie daemon and its database, run maliciously or taken over: a self-hosted operator, or
whoever controls the hosted service's machine.

**Can:**

- read every message: it fetches them, indexes them in clear and holds the credentials (phase 3);
- serve a console that captures the password, the recovery code, the account key, `sk_p` and the
  mailbox keys as they are typed or opened (section 5.2);
- record, at a person's **first** enrolment, a public key other than the one the browser sent, show
  different people different public keys for one person, and, by writing its own database,
  replace a person's public key at any time (section 5.3);
- seal anyone a grant of a key of its choosing, and write the matching mailbox public key at a new
  epoch, since it controls its own schema (section 5.4);
- give two addresses one salt; withhold, corrupt or replay wraps and grants; change a seal id or a
  namespace. Each of these makes something fail to open: a denial of service;
- receive contacts in clear while it fetches them from the provider, before it seals them to a
  person's address book, and put false ones into the book, once the person's browser answered its
  feed challenge (spec §10.1).

**Cannot,** as long as the console it serves is honest:

- learn an enrolled person's password: it receives `auth_key`, an HKDF branch of a 64 MiB
  Argon2id of the password, never the password or `K_wrap` (spec §5.4);
- make the console send a password: no request carries one, whatever a challenge answers, since
  the upgrade that sent one once left (section 5.5);
- open a password or recovery wrap, a platform wrap or a grant, or make the browser derive with
  cheap parameters or a short salt: the browser refuses parameters outside the compiled bounds
  before deriving (spec §5.2; `account-go.json#account/derive/refuses/*`);
- plant an account key through the platform wrap: it is symmetric under `sk_p`, which the server
  never holds, and its opener checks the opened key against the public key (spec §6.1);
- make a person's own browser accept a wrap of a key other than the one bound: the wrap's AAD
  binds the public key, and the opener checks the opened key's public half (spec §5.5;
  `account-go.json#mailie/account-unwrap/refuses/opens-to-another-accounts-key`);
- make a grant open to a key other than the mailbox's **at the public key it serves for that
  epoch** (spec §9.2; `grant-go.json#mailie/grant-open/refuses/a-key-the-sealer-chose`);
- present one person's grant as another's, one mailbox's as another's, one epoch's as another's,
  or one product's envelope as Mailie's (spec §9.1, §10, §6.1);
- open anything of a person's address book, the snapshots it sealed itself included: they are sealed
  to the book's public key, and the book's private key is never sent to it (spec §7.1). A server that
  serves a modified console gets that key, as every key (section 5.2);
- give a person's browser a book key of its choosing: only the holder of the account key can make
  the bytes the browser keeps (spec §7.1), and they open for one person, sub and book
  (`v2/address-book-key-go.json#mailie/address-book-key/open/refuses/*`).

### 4.2 id., the platform's identity provider (hosted service)

**Can:** sign anyone in to the hosted service, since it is the identity provider, and so obtain a
session and everything a session reaches (section 4.5), which in phase 3 includes the mail through
the server; as the page that unlocks the root, capture a person's id. password and root, and so
derive `sk_p`; even while it serves the reviewed page code, as a live server process that answers
as it likes, receive `sk_p`: the id. page seals `sk_p` to the `akd_pub` it reads from id.'s own
descriptor, which nothing authenticates to that page and which it checks only for shape, so a
server that swaps it gets `sk_p` back, for any product and any epoch, in one flow (the platform's
review, residual R2); with `sk_p` **and** a copy of Mailie's database, open the person's platform
wrap, their account key, their grants and their mailbox keys. id. stores the grant of a person's
address book, the book's key sealed under the product key, beside the key delivery: an id. that
swaps the delivery key, or serves a changed page, gets the book too, as it would the account key.

**Cannot:** open anything of Mailie's with `sk_p` alone (the wraps are in Mailie's database); read
`sk_p` from what id. keeps at rest: the delivery blob is sealed to the `akd_pub` the page was given
(kit §11.12), which stops a writer of id.'s database, not a live id. server process (R2, above);
replace a person's pinned product key for an epoch Mailie has pinned (kit §11.15: the pin is
insert only, and a different key is refused); make a platform wrap open to an account key other
than `users.public_key`.

A first sign-in, and a new product-key epoch, trust id.'s key registry (kit §11.15).

Where the hosted service follows the platform's suspensions, an extension suspends and resumes
people on the platform's word (spec §12.13), and a resume gives a suspended person back their
reading with no act of any workspace's owner (section 5.13). A resume never lifts a disable made
on Mailie's server, which deletes the person's grants and stands over the suspension.

### 4.3 A member of a workspace

**Can:** read the mailboxes they read by spec §12.13 (the flag, and a grant once the mailbox has a
key); keep a copy of a mailbox key their browser opened; supply that key, after a step-up, to a
member who already holds the flag on that mailbox (spec §12.13).

**Cannot:** read a mailbox they hold no "read" on (the service's authorization, unchanged); give
themselves or others "read" (the service accepts a grant to someone without the flag only from an
owner or an admin who reads the mailbox now, spec §9.3; supplying the key to someone who already
holds the flag gives nobody "read"); open another person's grant (sealed to another key,
`grant-go.json#mailie/grant-open/refuses/another-persons-key`) or present it as theirs
(`grant-go.json#mailie/grant-open/refuses/bobs-grant-as-alices`).

A member whose "read" is taken keeps whatever their browser already opened, the mailbox key
included (section 5.7).

### 4.4 An owner or an admin of a workspace

**Can:** everything a member can; give "read" on a mailbox they read, to any active member, after
a step-up; take it. An owner removes a mailbox, recovers a removed one within its 30 days, and
deletes it for good; an admin removes only a link of their own that never connected.

**Cannot:** read a mailbox by their role (unchanged); give "read" on a mailbox they do not read: the
service refuses, and they could not seal the key anyway, since they hold none; take a team mailbox
by giving it a key of their own: a team mailbox is never re-keyed, and only a person who reads a
mailbox that has no key may write its first key, with a step-up (spec §12.12, §12.14). A team
mailbox nobody can open is deleted for good and linked again, which takes the provider's consent.
Removing a mailbox gives nobody anything: a removed mailbox keeps its key, its sealed grants and
the flags of its readers for its 30 days, unserved — no session or key reaches it, nobody reads it,
nobody is given anything on it, the schema included — and a recovery brings back exactly the
readers who still qualify (the flag and a grant at the key's current epoch), never what keys held.
An owner who recovers a mailbox gains no reading of it by doing so. Its readers are told of the
removal, so a mailbox taken from them by an owner does not go unnoticed.

### 4.5 A stolen session

A session token copied out of a signed-in browser, a log or a proxy. It is a bearer for up to 14
days (less on the hosted service).

**Can:** everything the person can do through the server without proving who they are: in phase 3
that includes reading their mailboxes through the server, and acting and sending as their flags
allow; ask for their grants, which open nothing without their account key. The platform wrap is
answered only to a sign-in through id., with an access token of its own, never to a session (spec
§12.8), and opens nothing without `sk_p` either. It can ask for a feed challenge (spec §10.1), turn
off the contacts of a mailbox, and read an address book's sealed bytes. Where the person owns or administers a workspace,
create an API key in it, which outlives the session: revoking it stops it, and so do the person's
recovery and a reset (spec §12.4 and §12.6), which stop every key the person created; a password
change and signing out everywhere end sessions only. On a mailbox that has no key, give an
accomplice "read" with the flag alone, at any time, when the person owns or administers the team and
reads the mailbox (spec §12.13). Such mailboxes are not only old ones: an extension may link one
with no key (spec §12.11). It lasts until the first key, which the console writes at the next full
sign-in of someone who reads it (section 5.14).

**Can, if it was copied within 10 minutes of the session's sign-in or last step-up** (spec §11):
also what the step-up guards, until those 10 minutes end: give an accomplice "read" with 88 bytes
of the right shape, and write a mailbox key, the first key of a mailbox that has none included (a
key it chose, which a team mailbox keeps for good, spec §12.12 and §12.14). On the hosted service
the 10 minutes are counted from id.'s `auth_time`, so a silent sign-in opens none (section 5.12).

**Cannot:** answer a feed challenge, which only the person's account key opens, so it starts no feed
into their address book, nor open the sealed bytes it reads, which take the book's key; obtain the
password wrap (it is answered only to an auth key verified in the same
request, spec §5.7) or the recovery wrap; change the password or replace the recovery code, even
within those 10 minutes (each needs the current auth key in its own request, spec §12.3 and
§12.5: a recovery code a session could set would be a password it could set, through a recovery,
spec §12.4); finish, with an auth key of its own, a ticket that was copied with it (a sign-in's
re-derivation, which rides in the same answer as the session, or a password change's first step):
each finishes only with the auth key it was issued to, sent again, which that answer never holds
(spec §12.2, step 5, and §12.3); after those 10 minutes, do any of what the step-up guards (spec §11). A step-up proves
the session's own person: the self-hosted one checks an auth key against that person's verifier
only, and the hosted one refuses an id. sign-in whose issuer and `sub` are not the identity linked
to that person, so signing in as oneself does not step up someone else's session. Without the
step-up, a stolen owner's session could give an accomplice "read" with 88 bytes of the right shape,
because in phase 3 the server checks that a grant exists, not that it opens. Nor can it choose the
account key of a hosted person who has none: no session exists for such a person before their
first sign-in writes the key, with a single-use ticket that sign-in's answer carries (spec
§12.10); whoever copied that answer within its ten minutes could write a key of their own, which
then locks the person out of their wrap, the residual of section 5.12.

### 4.6 A stolen device

A browser profile, unlocked, or a copy of its files.

**Can,** while the person is signed in: everything a stolen session can, and use the account key
the vault holds. Non-extractable means that no script reads the vault's AES key out of the
browser; it does not mean the key is absent from the profile's files, and whether a copy of those
files carries a usable key depends on the browser and the operating system. The scheme assumes it
does: **a copied profile of a signed-in person holds their account key**, and with it their address
book's key, where the browser keeps one (spec §7.1). Stopping the app's use of the book erases the
record in the browser but does not change the book's key, so a copy taken before opens what a copy
of the sealed book holds.

**After the session ends,** it depends on the edition (spec §7):

- **Self-hosted:** the console restores the vault with its session at each page load, without
  asking for the password, and wipes it at sign-out and whenever one of its pages finds no valid
  session, an expired or revoked one included, since every sign-in opens the password wrap anyway.
  Only a running page wipes it. **A browser closed while signed in keeps the record until the
  console next runs in that profile**, whatever happens to the session meanwhile: a session that
  expires (14 days at most), or that the person ends from another device ("sign out everywhere",
  a password change, a recovery, a reset), wipes nothing in a browser that is not running the
  console, and a copy of that profile taken before it runs again holds the account key, as a
  signed-in one does. A thief who copies files and never opens the console is that case. Signing
  out on the device before leaving it wipes the record then; for a device that may already have
  been copied, the remedy is the reset (below). Once a page of the console has run in the profile
  and found no session, the profile holds nothing that opens without the password, but for what a
  wiped record leaves on disk (below).
- **Hosted:** the vault outlives a session that merely expires, so that the next sign-in needs no
  product key, and a session the server refuses before its expiry (revoked from another device, a
  password change, a recovery, a reset) wipes it in a page that receives the refusal before that
  expiry; a browser closed, asleep or offline until then sees none, and keeps the record once the
  session's expiry has passed (24 hours through id.), as the self-hosted one keeps it until the
  console runs. id.'s own session in the same browser may sign the person in again silently:
  signing out of Mailie sends the person to id.'s sign-out, which asks whether to end id.'s
  session and never ends it by itself. Whoever uses a browser left with a live id. session can do
  everything a signed-in device can, but not what the step-up guards: id.'s `auth_time` is as old
  as the person's last real authentication (section 5.12). Once the person has signed out of
  Mailie (which wipes the vault) and of id., nothing signs in silently.

**Deleted is not erased.** Wiping the vault deletes its IndexedDB record, and the browser no longer
opens it; but the record (the AES key's bytes and the 48-byte ciphertext) may stay in the
profile's files until the browser compacts its storage (Chromium's IndexedDB is LevelDB, where a
delete writes a tombstone), and on an unencrypted disk after that. A forensic copy of the profile
taken after sign-out may still yield the account key.

**What full-disk encryption covers.** A device taken while it is off, or a disk taken out of it,
yields none of the profile's files without the disk's key: neither a record a closed browser kept
(above) nor what a wiped one left behind. It covers nothing once the disk is unlocked: a device
taken unlocked or asleep, or the files copied by whoever runs as the person on it (their
operating-system account, malware, a backup of the profile), get the record as the browser does.
Against those, signing out before leaving the device, and the reset, are the person's remedies.

Changing the password does not change the account key. The remedy for an account key that may have
been copied is the reset of spec §12.6, which replaces it and deletes the grants sealed to it,
followed by new keys for the person's personal mailboxes; it is refused without force while the
person is the last reader of a team mailbox, which another reader should be given first.

### 4.7 A backup thief

A copy of the database or of a backup: the self-hosted operator's, or the hosted service's
encrypted backups together with the key that decrypts them.

**Gets:** the **index in clear** (phase 3); the credentials, under the server's sealer, whose key
it does not get from the database; every seal id, public key, salt, KDF parameter set, verifier,
wrap and grant.

**Can:** guess a person's password offline. Each guess costs one Argon2id at the account's
parameters (64 MiB, three passes by default) and a decryption of the password wrap, or a further
19 MiB Argon2id against the verifier; the verifier is no cheaper an oracle than the wrap
(spec §5.7). A weak password falls. A person from before phase 3 who never enrolled keeps their
old server-side hash (Argon2id, 64 MiB), which nothing checks since the upgrade left (spec §12.7)
but which offers the same cost, until a reset clears it; a backup taken before a person enrolled
keeps it until the backup expires.

**Cannot:** use a recovery wrap without the code (150 bits), a platform wrap without `sk_p`, or a
grant without the account key; replay a verifier as an auth key (it is a hash of it). A link at the
provider still waiting for its return (spec §12.11) holds only its flow's state and PKCE verifier,
for about 20 minutes, and no key material: its key goes with the return.

### 4.8 A network attacker

TLS stands between them and everything. An auth key captured in transit signs its holder in as the
person, as a password did, and yields the password wrap, which still needs the password to open:
the attack becomes the backup thief's offline guessing, for one account.

### 4.9 Another product of the platform

Wappie runs the same kit with its own profile. A Wappie envelope fails at its magic, a Wappie
platform wrap at its labels and its product key, and no label is shared
(`grant-go.json#mailie/grant-open/refuses/a-wappie-device-grant-of-the-same-binding`,
`platform-wrap-go.json#mailie/platform-wrap/open/refuses/the-same-persons-wappie-wrap`,
`TestNoLabelOrHeaderIsAnotherProfiles`). Another product's feed challenge fails at its magic too
(`feed-challenge-go.json#mailie/feed-challenge-open/refuses/wappies-magic`).

### 4.10 An API key or an MCP client

Unchanged in phase 3: a key reads through the server what its workspace's owners gave it
(`key_access`), and holds no account key. Phase 4 decides service identities.

## 5. Residuals

### 5.1 The server reads the mail

In phase 3 the server fetches, indexes and serves every message in clear; nothing in this scheme
changes that, and no text should say otherwise. Phase 4 seals the index to the mailbox keys; even
then the server fetches new mail from the provider, and sees it as it arrives, because it holds the
credentials.

### 5.2 The server serves the console

Every secret of the scheme exists in clear only in a page the server served. A server that serves
a modified console receives the password as it is typed, the recovery code, the account key, `sk_p`
and every mailbox key. The zero-knowledge property therefore holds against a copy of the database
or a backup, and against a server that stays honest about its code; it does not hold against the
server's operator acting maliciously. Against a party that can write the database but not the
served code it holds only in part: such a party gets no password and no key already sealed, but it
can substitute a person's public key and receive every mailbox key sealed to that person afterwards
(section 5.3). On a self-hosted server the operator controls the code and the data alike. On the
hosted service the code is the hosted service's. The page's strict content security policy narrows
what other script can do; it does not narrow what the server can serve.

### 5.3 Key substitution

`users.public_key` is written once, at the person's own enrolment, and the person's browser checks
its own key at every sign-in (the wrap's AAD binds it). But a giver's browser seals to the public
key the server shows it for the recipient, and nothing in phase 3 lets it check that key against
the recipient's own view.

- **The server** can record a key of its own at a first enrolment, or show givers a key the
  recipient never saw, and receive the mailbox keys sealed to it.
- **Whoever can write the database** can do the same at any time. "Written once" is the schema's
  rule (spec §3.1, §4): triggers in the same SQLite file, which stop the server's own code from
  changing a key by mistake and nothing more. A party with the database file, or with arbitrary
  SQL through the server, drops the trigger as easily as it writes the row: it replaces Bob's
  public key with its own, the next owner who gives Bob "read" seals the mailbox key to it (spec
  §12.13), and it reads that grant back from the database and opens it. Bob's browser would notice
  at his next sign-in, when his wrap no longer opens under the substituted key; but a writer that
  holds the mailbox key can put Bob's key back and write him a proper grant first, since the
  grant's written-once rule is the schema's too.

In phase 3 this exposes no mail that the database does not already hold in clear; in phase 4 it
would expose everything sealed to that mailbox key. A browser-side pin (each browser recording the
keys it sealed to and its own person's, and refusing a changed one until a fingerprint is compared
out of band), or a log of keys, would narrow it; neither is in phase 3, and phase 4 decides (spec
§15, §17). Wappie has the same residual.

### 5.4 Grants are not authenticated

HPKE's base mode authenticates no sender (kit §11.12 says the same of key delivery): anyone who
knows a person's public key can seal them a grant, rightly bound, of a key of their choosing. The
opener's check that the key's public half is the mailbox's public key at that epoch (spec §9.2) is
the mitigation: the mailbox key is written once per epoch by the linker's browser, so a forger must
also write that row. A member, an API key, a database writer that leaves that row alone, and a bug
cannot; the server and any database writer can, by writing a new epoch with a key of their own
(section 5.3). So can a person's own session for a mailbox that has no key yet, whose first key a
reader writes (spec §12.14): the step-up is what keeps a stolen session from doing it outside its
10 minutes (section 5.12). In phase 3 nothing is sealed to a mailbox key, so such a key reveals
nothing. In phase 4 it would matter for what browsers seal to the mailbox (drafts, a search
index); phase 4 must decide whether browsers remember a mailbox's keys across epochs (spec §17).

### 5.5 The upgrade sent the password once (removed)

In the release that brought phase 3, a person who signed up before it sent their password in clear
to the server one last time (spec §12.7). That left three residuals, for that release: a browser
that had not seen the account enrol (a new device, cleared storage, a page reloaded in a browser
that refuses storage) could not tell an account that needed the upgrade from a server that
pretended it did, and would send the password, the browser's memory of enrolled addresses
defending only the others; the `upgrade` answer told anyone that an address had an active account
not yet upgraded, an enumeration oracle under the sign-in rate limits; and the enrolment ticket
the upgrade answered was bound to no secret (section 5.12).

All three ended when the upgrade left, in the next release (spec §17). No route takes a password in
clear; a challenge answers a person who never enrolled their address's target, as it answers an
address without an account, and a sign-in of theirs fails as any other does, after the same work;
and the console sends no password in any request, whatever a challenge answers, so it keeps no
memory of enrolled addresses either, and drops the one an older console kept. What remains of
those people is section 4.7's old hash, until a reset clears it, and the reset itself (spec
§12.6), their way back: the operator issues it out of band, as for a person who lost everything
(section 5.8). A server that serves its own console can still capture any password typed into it
(section 5.2); that was always so, and is not the upgrade's.

### 5.6 Offline guessing from a copy

Section 4.7: a copy of the database lets its holder guess each password at the cost of a 64 MiB,
three-pass Argon2id per guess. A later release can raise the default, which every account takes at
its next sign-in (spec §5.3); the bounds keep any server from lowering it. A copy taken before then
keeps the old cost.

### 5.7 Revocation does not take back what was opened

Taking "read" deletes the person's grants (spec §12.13), but a browser that opened a grant has seen
the mailbox key, and a copy of it opens anything sealed to that epoch. Phase 3 seals nothing to it.
Only a personal mailbox is re-keyed (spec §12.12); a team mailbox keeps its key, and phase 4 decides
whether taking "read" re-keys it and seals again for the others (Wappie has not built that either).

The same holds of an address book: stopping the app's use of it takes back no contact already seen
or exported, nor the book's key where it was copied (section 4.6).

### 5.8 A person who loses everything

A self-hosted person who loses both their password and their recovery code, and a hosted person
who loses both id.'s password and its recovery code, lose their account key. The operator's reset
(spec §12.6), where one is issued, gives a new key and deletes the old grants; nothing in the core
issues one now (spec Appendix C, 2026-11-25), so such a person is closed and comes back as a new
one, as a hosted person always did. Where a reset is completed, the person's personal mailboxes
are re-keyed, and a reader supplies them the key of a team's again. The reset is refused without force
while the person is the last reader of a team mailbox, since deleting their grant would leave it
with no reader, and a team mailbox is never re-keyed; with force (the key is truly lost, and the
grant opens nothing anyway), such a mailbox can only be removed, deleted for good and linked
again. In phase 4 a re-keyed mailbox is synced again from the provider; nothing sealed under the
old key is recovered.

### 5.9 Salts

The server derives every salt from the address as it stores it, under its own secret, and keeps
each account's stored salt and parameters at its target, what an unknown address would be answered
(spec §5.3), so a challenge answers the same for an address before and after its account exists.
Two windows break this, each until the person's next sign-in re-derives (spec §12.2, step 5):

- **After an address change**, the new address still answers the old address's salt, which anyone
  gets by asking for the old one. Whoever knows or guesses the old address can tell that the new
  one has an account and that it was the old one's, and an account later made at the old address
  shares the salt until then.
- **After a raise of the default parameters**, an enrolled account still answers the old ones,
  which tells it apart from an unknown address.

An account whose person never signs in again stays in its window. The browser cannot tell two
addresses given one salt (kit §13).

### 5.10 Metadata

The server knows who holds a grant on which mailbox, when grants were given and by whom, every
public key and seal id: it decides access, so it knows anyway. The scheme hides contents, in phase
4, not the shape of who reads what.

A server whose workspaces come from an external directory tells that directory part of the shape,
through an extension (`docs/workspaces.md`, "Following an external directory"). For each mailbox of
a workspace it mirrors, the snapshot carries its id; its display name (`store.MailboxLabel`, left
out when it holds an address or the address's local part); its address masked, the first character
and the whole domain (`s…@example.org`); why it does not sync, when it does not; whether it is
removed, and when it may be deleted for good; the people who hold a flag or a grant on it, by their
ids, with which flags each holds and whether each reads it, waits for its key, has an account key
and holds a grant at its current epoch — booleans, never a grant, a key, a seal id or an address;
and, in a team, the people it cannot lose, each the only one who reads it. The journal of what was
done to those mailboxes carries the same name and masked address, who did it (a person's id, a key's
prefix and its creator, or the server's own), why, the person a stranding lost, and who read the
mailbox then. A removed mailbox is reported as it would be once recovered (its kept last readers
protected, as they are in what the server refuses), until it is deleted for good. The directory
decides who belongs; it learns nothing it could open.

### 5.11 Best effort in the page

Zeroising keys in JavaScript and Go is best effort (kit §13): strings cannot be cleared, and
runtimes copy buffers. A page compromised by script runs with every key it holds (section 5.2). A
deleted browser record is not erased from disk until the browser compacts its storage (section
4.6).

### 5.12 The step-up window

A sign-in counts as a step-up for 10 minutes (spec §11), so that the console can key mailboxes
right after it. A session token copied within those 10 minutes (from a logging proxy that saw the
sign-in's answer, or a device taken right after a sign-in) can do what the step-up guards: give an
accomplice "read" with grant-shaped bytes, and write a mailbox key of its choosing, the first key of
a keyless mailbox included. It cannot set the person's secrets: changing the password and replacing
the recovery code each take the current auth key in their own request, since either would hand the
holder the account for good, past the session's end; and the re-derivation ticket that rides in
the sign-in's answer, like a password change's, finishes only with the auth key it was issued to,
sent again (spec §12.2, step 5). On a self-hosted server the window opens
at a sign-in or a step-up that verified the person's secret; on the hosted service it opens only
when id. says the person authenticated (`auth_time`), so a silent sign-in from id.'s session opens
none. Not counting a sign-in as a step-up would close the window at the cost of a second password
prompt after every sign-in that keys mailboxes.

The same log may hold the tickets other answers carry, and they are bound the same way. A
recovery's, in `recover/open`'s answer beside the recovery wrap, finishes only with the recovery
proof that opened it, sent again (spec §12.4): whoever saw only that answer cannot set a password
and a recovery code of their own, sign in as the person and lock them out. The upgrade's enrolment
ticket, in `upgrade/login`'s answer in the release that brought phase 3, was bound to no secret
(spec §12.7): whoever saw that answer could, within its 10 minutes and before the person's browser
used it, enrol the account under a password and an account key of their own and hold it for good.
Binding it to the password would have sent the password a second time, and a log in front of the
server that held that answer most likely held its request too, with the password in clear. A
residual of that one release, which ended with the upgrade (section 5.5): nothing issues such a
ticket now, and one left in a database finishes nothing.

The hosted service's first sign-in (spec §12.10) answers a ticket bound to no secret either, since
the person has none yet: whoever saw that answer, within its 10 minutes and before the person's
page used it, could write an account key and a wrap-shaped blob of their own, which the server
cannot tell from a real wrap (spec §6.3), and so lock the person out of every later sign-in that
asks for the key, until the operator closes the account. It gives them nothing to read: the
person's mailboxes are linked after it, keyed to the key they hold, or with no key and read through
a session alone. The ticket is used once and deleted with the person's enrolment, and no session
exists for the person before it, so a session token copied from a browser cannot do the same.

### 5.13 A suspended person's grants persist

A suspension (spec §12.13) keeps the grants sealed to the person, where a disable deletes them. The
server held them anyway (section 5.10), and phase 3 seals nothing under a mailbox key (section 5.7),
so keeping them gives the server nothing it did not already have; while suspended, the person
holds no session, no sign-in of theirs succeeds and nothing serves their grant. What keeping them
changes is the resume: it gives the person back their reading, with no act of any owner or admin
of the workspace, so whoever controls the extension that suspends and resumes decides who reads
again. A disable made on this server is the local override: it deletes the grants and clears the
suspension, and a resume never lifts it. As after any taking of "read", a browser that opened a
grant before the suspension may keep the mailbox key (section 5.7).

A membership an external directory holds (spec §12.13, "Being held") is the same residual: its
grants persist, unusable, while the directory's generation is unconfirmed, and a later document
listing the membership again gives the person back their reading with no act of the workspace's
owners here, so whoever controls the directory decides who reads again. Ending a held membership,
like a removal by the directory or a forced disable, deletion or reset here, may leave a team
mailbox with a key nobody holds a grant to: nobody can read it again, the journal records it as
stranded, and it is removed and linked again (spec §12.12).

### 5.14 A mailbox linked with no key

An extension of the daemon may link a mailbox for a person it proved, with no page of the console
open and so with no key (spec §12.11). Until its first key the flag alone decides who reads it:

- A party that writes the database needs no sealed bytes to give "read" there, only the flag; and a
  stolen session of an owner or an admin who reads it gives "read" at any time, with no step-up
  (section 4.5).
- The first of its readers to sign in and write a key chooses it (spec §12.14), a plain member of
  the team included, and a team's mailbox keeps that key for good (spec §12.12).

In phase 3 none of this changes who can read the mail, since the server reads it (section 5.1). The
window closes at the next full sign-in to the console of someone who reads the mailbox, usually the
person who linked it, who has an account key or the link was refused.

## 6. Where each defence is tested

| Defence | Vectors | Tests |
|---|---|---|
| Bounds before derivation | `account-go.json#account/derive/refuses/*` | `TestTheProfileDerivesOnlyWithinThePlatformsBounds` |
| One password, one key, in Go and the browser | `account-go.json#account/derive/nfc`, `account-go.json#account/derive/nfd-with-no-break-spaces` | `web/test/keyscheme.spec.ts` |
| A wrap opens for its person, kind and key only | `account-go.json#mailie/account-unwrap/refuses/*` | `TestAnAccountWrapOpensOnlyForItsPersonKindAndKey` |
| A recovery code read byte by byte | `account-go.json#account/normalise/refuses/*` | |
| Products apart | `platform-wrap-go.json#mailie/platform-wrap/open/refuses/*`, `grant-go.json#mailie/grant-open/refuses/a-wappie-device-grant-of-the-same-binding` | `TestThePlatformWrapRunsTheKitsMailieVectors`, `TestNoLabelOrHeaderIsAnotherProfiles` |
| The platform wrap binds the seal id, never the sub | `platform-wrap-go.json#mailie/platform-wrap-binding/refuses/seal-id-the-sub`, `platform-wrap-go.json#mailie/platform-wrap/open/refuses/the-sub-as-the-user-id` | `TestThePlatformWrapsUserIDIsTheSealIDNeverTheSub` |
| A grant opens for its person, mailbox, epoch and kind only | `grant-go.json#mailie/grant-open/refuses/*` | `TestAGrantOpensOnlyToTheMailboxsKeyForItsPersonMailboxAndEpoch` |
| A grant the sealer chose does not open | `grant-go.json#mailie/grant-open/refuses/a-key-the-sealer-chose` | same |
| No grant to a low-order key; the server stores none | `grant-go.json#mailie/grant-seal/refuses/low-order-recipient/*`, `grant-go.json#mailie/public-key-check/refuses/*` | `TestAGrantIsNeverSealedToALowOrderKey` |
| The server's shape checks | `account-go.json#mailie/account-wrap-shape/*`, `grant-go.json#mailie/grant-shape/*` | |
| The vault binds the person and the key, and one code refuses a record that does not open | `browser-vault-go.json#mailie/browser-vault/aad/*` | `TestTheBrowserVaultBindsTheSealIDNotTheAddress`, `web/test/keyscheme.spec.ts` |
| An address book's key at rest opens for its person, sub, book and account key only, and is never another envelope of theirs | `v2/address-book-key-go.json#mailie/address-book-key/open/refuses/*` | `web/test/keyscheme.spec.ts`, `TestNoLabelOrHeaderIsAnotherProfiles` |
| The account key derives an address book's storage key alone, which no function returns, and is zeroed before it does | | `web/test/account.spec.ts` |
| A feed challenge opens for its person, challenge, sub and book only, never as a grant, nor a grant as one | the kit's `feed-challenge-go.json#mailie/feed-challenge-open/refuses/*`, `feed-challenge-go.json#mailie/feed-challenge/refuses/*` | `TestTheKitsFeedChallengeVectorsRunUnderThisProfile`, `web/test/keyscheme.spec.ts` |
| One spelling of an address, in Go and the browser | `account-go.json#mailie/normalise-address/*` | `TestTheSaltIsOfTheAddressAsTheServerStoresIt`, `web/test/keyscheme.spec.ts` |
| Salts tell nothing outside the windows of section 5.9 | `account-go.json#mailie/decoy-salt/*` | `TestTheSaltIsOfTheAddressAsTheServerStoresIt` |
| No mailbox is linked for a person without a key unless the caller says so | | `TestALinkWithoutAKeyIsRefusedUnlessItSaysSo` |

The guarantees that need the server or the console's ceremonies are tested with the code that
enforces them. The server's half of sections 11 and 12.1 to 12.7 is tested in
`internal/auth/accountkeys_test.go` (the step-up and its window, a step-up as another person or
another id. identity, a silent sign-in, the current auth key a new recovery code needs, a ticket
that finishes only with the auth key that earned it, a recovery's only with the recovery proof that
opened it, a ticket that is not one refused before any hash, a recovery opened while its code is
replaced, the one-way enrolment flag, written-once columns, the targets of salts and parameters,
the reset and its last-reader guard, a person who never enrolled answered as an address without an
account and enrolled only by a reset, and an enrolment ticket left from the upgrade finishing
nothing), `internal/auth/users_test.go` (an invitation's address matched byte for byte, never
folded; every way a sign-in fails, a person who never enrolled included, looking the same),
`internal/api/accountkeys_test.go` (no route answers a wrap to a session alone, nor lets one set a
recovery code right after its sign-in, the challenge, the ceremonies over REST and their limits,
the upgrade's routes not found) and `internal/store/migrate_thirteen_test.go`. The console's
half is tested in `web/test/account.spec.ts`, with the real derivation and wraps: no password in any
request, whatever a challenge answers, an `upgrade` member included; the step-up judged by the
server's clock, not the browser's; a wrap that does not open after an accepted auth key, and
parameters outside the bounds, refused as security errors; every enrolment bound to the seal id the
server answered; the re-derivation, the reset's target, the two-step password change, recovery
finished with the proof that opened it, the password before a new recovery code; a person who
never enrolled refused as a wrong password is, and enrolled by a reset link; and the vault, opened
only for the person named, wiped at sign-out and when no session is valid, kept for the page when
the browser refuses its write, and rid of the enrolled addresses an older console kept, with their
store. The sign-in form says the password is never sent while it works, which holds since no
ceremony sends one (`web/test/signIn.page.spec.ts`). The server's half of sections 8, 9
and 12.11 to 12.15 is tested in `internal/service/mailboxkeys_test.go` (the step-up guarding every
key and grant written, the first key of a keyless mailbox included, and nothing else; who may give
"read" with a grant and who may supply the key; the first key's grants, exactly its readers'; a
grant sealed to a person as read before their reset refused, writing nothing; a personal
mailbox's new key; a reset person waiting for their keys; no mailbox private key anywhere in the
database or its files), `internal/workspace/sealed_test.go` (the one reader rule, the last reader
by it, the deletion of grants with "read", keys and grants written once, a grant whose stated
account key is not its recipient's now refused),
`internal/auth/grants_test.go` (a disable and a reset take every grant and keep the flags),
`internal/api/mailboxkeys_test.go` (the routes, no route taking a private key) and
`internal/mcp/mailboxkey_test.go` (a key sees none of it); the console's half in
`web/test/mailboxKeys.spec.ts` and `web/test/accounts.spec.ts` (every grant it seals opens for its
recipient to the mailbox's key and for nobody else, sealed to the recipient as the server serves
them just before, never as a page listed them before their
reset, one that opens to a key the sealer chose is refused, a recipient key of low order is
refused, a mailbox private key is zeroed once sealed, every write waits for a fresh step-up, giving
"read" with a grant and handing the key over ask for it only in a browser that holds the person's
account key (a first or a new key seals only to public keys, and asks for it anywhere), and first
keys follow a sign-in, never a restored session). The hosted half of sections 6.3, 11, 12.8 and
12.10 is tested in `internal/auth/platformwraps_test.go` (no session for a person without an
account key; a first sign-in's ticket used once, for its product key id, its active and linked
person and ten minutes only; the public key written once and the wrap insert only; the shapes; the
wrap answered only at the pinned id, `no_wrap` otherwise; a reset deletes the person's wraps, and
deleting them their wraps and tickets), `internal/auth/accountkeys_test.go` (a step-up compares the
product key with the pin and never pins), `internal/service/external_test.go` (the same through
the service, with the causes an extension tells apart, and the step-up's alert logged),
`internal/store/migrate_fifteen_test.go` (the schema's own refusals) and
`web/test/editionStepUp.spec.ts` (an edition's step-up in place of the password dialog, and a
session adopted keyed only for the person whose key the browser holds). A suspension (spec
§12.13, section 5.13) is tested in `internal/service/suspension_test.go` (sessions, keys and invites
ended and grants kept; a suspended person reading nothing, waiting for nothing, served no grant or
wrap, supplied no key and sealed none by a first key, protecting nothing for anyone else; closing
them refused without force where they alone would read a team mailbox once resumed, and a disable
of a suspended person running whole; a resume restoring reading only with the flag and a grant at
the current epoch, and no session or key; their mailboxes paused, never emptied),
`internal/auth/suspension_test.go` (a disable here standing over a
suspension, a suspension marking nothing on someone disabled here, a key saying it stopped with
the suspension) and `internal/store/migrate_eighteen_test.go` (the schema refusing a suspended
person who is active). That a recovery and a reset stop every key the person created, and a
password change, a new recovery code and signing out everywhere keep them, is tested in
`internal/auth/keystops_test.go`; that a session one of them ended creates no key after it, and
each ceremony through the service, in `internal/service/keystops_test.go`; that the console says
so before either is confirmed, in `web/test/signIn.page.spec.ts` and `web/test/render.spec.ts`. The specification's sections 11 and 12 are what those tests hold the server
and the console to.
