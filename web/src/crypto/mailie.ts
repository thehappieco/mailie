// Mailie's profile of the kit's key scheme, for the browser: the labels,
// headers, magic, kinds and additional data with which a person's account key
// is wrapped, a mailbox's private key is granted to a person, and the account
// key, and an address book's, are kept in this browser.
// ../../../docs/key-scheme.md is the specification and
// key-scheme-threat-model.md beside it what it defends against. The Go side
// is internal/keyscheme, which writes the vectors web/test/keyscheme.spec.ts
// opens with this module.
//
// The profile is the kit's own, its profiles/mailie module, which the kit's
// 0.7.0 took from this specification, frozen by its vectors; this module
// re-exports it whole and keeps only what the kit leaves to the console:
// drawing a mailbox's namespace, the address as the server stores it, the one
// way the console reads the raw account key back out of the vault, and an
// address book's key at rest (section 7.1), the scheme's one derivation of
// its own, which stays here until a later kit freezes it. Every refusal of
// the profile's own, and of that derivation, is the kit's MailieError
// (binding, shape or vault), which the console catches by class and code; the
// kit's other errors (AccountError, SealError, PlatformWrapError, the
// platform profile's PlatformError) pass through as they are. The account's
// ceremonies (sign-up, sign-in, recovery, a reset) use it through
// crypto/account.ts; mailbox keys and their grants, through
// crypto/mailbox.ts.

import { encodeUTF8, equal, toBase64URL } from '@thehappieco/kit/bytes'
import { canonicalJSON } from '@thehappieco/kit/jcs'
import { MailieError, isSealID, openBrowserVault, browserVaultAAD, type BrowserKeyEnvelope, type Bytes } from '@thehappieco/kit/profiles/mailie'

export * from '@thehappieco/kit/profiles/mailie'

const KEY_LEN = 32

/** newNamespace draws a mailbox's namespace: a random UUIDv4. */
export function newNamespace(): string {
  return crypto.randomUUID()
}

// The white space Go's strings.TrimSpace removes (unicode.IsSpace), by code
// point. Not ECMAScript's trim, which also removes U+FEFF and keeps U+0085.
const GO_WHITE_SPACE: ReadonlySet<number> = new Set([
  0x09, 0x0a, 0x0b, 0x0c, 0x0d, 0x20, 0x85, 0xa0, 0x1680,
  0x2000, 0x2001, 0x2002, 0x2003, 0x2004, 0x2005, 0x2006, 0x2007, 0x2008, 0x2009, 0x200a,
  0x2028, 0x2029, 0x202f, 0x205f, 0x3000,
])

/**
 * lowerCodePoint is Unicode's simple lowercase mapping of one code point, as
 * Go's unicode.ToLower: ECMAScript's toLowerCase on the code point alone,
 * which applies no context (a capital sigma is always σ, never the final ς
 * toLowerCase gives a whole word), except U+0130, whose full mapping adds a
 * combining dot that the simple one does not.
 */
function lowerCodePoint(cp: number): string {
  if (cp === 0x130) return 'i'
  const one = String.fromCodePoint(cp)
  const lower = one.toLowerCase()
  return Array.from(lower).length === 1 ? lower : one
}

/**
 * normaliseAddress is an address as the server stores it (docs/key-scheme.md
 * section 2; Go keyscheme.NormaliseAddress, held to the same vectors): white
 * space trimmed at both ends as Go's strings.TrimSpace does, and every letter
 * lowered by its simple mapping, as Go's strings.ToLower does, so every
 * spelling the server takes for one account is one address. It validates
 * nothing.
 */
export function normaliseAddress(address: string): string {
  const cps = Array.from(address, c => c.codePointAt(0) ?? 0)
  let start = 0
  let end = cps.length
  while (start < end && GO_WHITE_SPACE.has(cps[start] ?? 0)) start++
  while (end > start && GO_WHITE_SPACE.has(cps[end - 1] ?? 0)) end--
  let out = ''
  for (let i = start; i < end; i++) out += lowerCodePoint(cps[i] ?? 0)
  return out
}

/**
 * openBrowserVaultKey is openBrowserVault for what needs the raw account key
 * (a new recovery code, docs/key-scheme.md section 12.5; an address book's
 * key, section 7.1; state/accountVault.ts names every caller): the same
 * checks, the kit's opening first (the AAD, and the public half against the
 * one recorded), then the raw 32 bytes the envelope holds, which the caller
 * zeroes as soon as it used them. They never leave the page. A record that
 * does not open is MailieError vault, as openBrowserVault's is.
 */
export async function openBrowserVaultKey(envelope: BrowserKeyEnvelope, sealID: string): Promise<Bytes> {
  await openBrowserVault(envelope, sealID)
  try {
    const raw = new Uint8Array(await crypto.subtle.decrypt(
      { name: 'AES-GCM', iv: envelope.nonce, additionalData: browserVaultAAD(sealID, envelope.publicRaw) }, envelope.key, envelope.ciphertext,
    )) as Bytes
    if (raw.length !== KEY_LEN) {
      raw.fill(0)
      throw new Error('not an account key')
    }
    return raw
  } catch {
    throw new MailieError('the vault record does not open for this person', 'vault')
  }
}

// ---------------------------------------------------------------------------
// An address book's key at rest (docs/key-scheme.md section 7.1)
// ---------------------------------------------------------------------------

/** ADDRESS_BOOK_KEY_LABEL opens the HKDF info and the additional data of an address book's key at rest. */
export const ADDRESS_BOOK_KEY_LABEL = 'mailie/browser-address-book'
/** ADDRESS_BOOK_KEY_SALT is the HKDF salt of the key it is kept under. */
export const ADDRESS_BOOK_KEY_SALT = 'mailie/browser-address-book/v1'
/** The 1 in the info and the additional data. */
export const ADDRESS_BOOK_KEY_VERSION = 1
/** The first byte of the kept bytes: not an account wrap's 0x02, a platform wrap's 0x03 nor a grant's 'M'. */
export const ADDRESS_BOOK_KEY_HEADER = 0x04
/** The header, a 12-byte nonce, the book's 32-byte key and a 16-byte tag. */
export const ADDRESS_BOOK_KEY_LEN = 61

const NONCE_LEN = 12

/** AddressBookBinding is the book a kept key is bound to, as the page holds it itself, never as an answer names it. */
export interface AddressBookBinding {
  /** The identity provider's id of the person, a lowercase UUID of any version. */
  readonly sub: string
  /** The address book, a lowercase UUIDv7. */
  readonly bookID: string
}

const LOWER_UUID = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/
const UUID_V7 = /^[0-9a-f]{8}-[0-9a-f]{4}-7[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/

function binding(message: string): never {
  throw new MailieError(message, 'binding')
}

function key32(name: string, key: unknown): void {
  if (!(key instanceof Uint8Array) || key.length !== KEY_LEN) binding(`${name} is not ${KEY_LEN} bytes`)
}

/**
 * addressBookStorageInfo is the HKDF info of the key an address book's key is
 * kept under, a restricted JSON AAD (docs/key-scheme.md section 2):
 * JCS(["mailie/browser-address-book", 1, seal_id, base64url(account public key)]).
 */
export function addressBookStorageInfo(sealID: string, accountPublicKey: Uint8Array): Bytes {
  if (!isSealID(sealID)) binding('the seal id is not a lowercase UUIDv4')
  key32('the account public key', accountPublicKey)
  return encodeUTF8(canonicalJSON([ADDRESS_BOOK_KEY_LABEL, ADDRESS_BOOK_KEY_VERSION, sealID, toBase64URL(new Uint8Array(accountPublicKey) as Bytes)]))
}

/**
 * addressBookKeyAAD is the additional data of an address book's key at rest, a
 * restricted JSON AAD: JCS(["mailie/browser-address-book", 1, seal_id, sub, book_id]).
 */
export function addressBookKeyAAD(sealID: string, book: AddressBookBinding): Bytes {
  if (!isSealID(sealID)) binding('the seal id is not a lowercase UUIDv4')
  if (typeof book !== 'object' || book === null) binding('not an address book')
  // Read once: what is checked is what is bound.
  const { sub, bookID } = book
  if (typeof sub !== 'string' || !LOWER_UUID.test(sub)) binding('the sub is not a lowercase UUID')
  if (typeof bookID !== 'string' || !UUID_V7.test(bookID)) binding('the book id is not a lowercase UUIDv7')
  return encodeUTF8(canonicalJSON([ADDRESS_BOOK_KEY_LABEL, ADDRESS_BOOK_KEY_VERSION, sealID, sub, bookID]))
}

/**
 * addressBookStorageKey derives K_ab, the key an address book's key is kept
 * under, from the raw account key, which it zeroes as soon as WebCrypto holds
 * it and before it derives. Not exported, on purpose: it takes no label and no
 * use, only the two functions below call it, and neither hands K_ab on, so
 * the account key derives nothing here but this. K_ab is non-extractable and
 * only encrypts and decrypts. A failure of the engine's here passes through
 * as it is, never as MailieError vault: it says nothing of the kept bytes.
 */
async function addressBookStorageKey(accountKey: Uint8Array, info: Bytes): Promise<CryptoKey> {
  let ikm: CryptoKey
  try {
    ikm = await crypto.subtle.importKey('raw', accountKey as Bytes, 'HKDF', false, ['deriveKey'])
  } finally {
    accountKey.fill(0)
  }
  return crypto.subtle.deriveKey(
    { name: 'HKDF', hash: 'SHA-256', salt: encodeUTF8(ADDRESS_BOOK_KEY_SALT), info }, ikm,
    { name: 'AES-GCM', length: 256 }, false, ['encrypt', 'decrypt'],
  )
}

/** openUnder is AES-256-GCM's opening of kept under K_ab; whatever does not open is MailieError vault. */
async function openUnder(storageKey: CryptoKey, aad: Bytes, kept: Uint8Array): Promise<Bytes> {
  try {
    return new Uint8Array(await crypto.subtle.decrypt(
      { name: 'AES-GCM', iv: new Uint8Array(kept.subarray(1, 1 + NONCE_LEN)), additionalData: aad, tagLength: 128 },
      storageKey, new Uint8Array(kept.subarray(1 + NONCE_LEN)),
    )) as Bytes
  } catch {
    throw new MailieError('the address book’s key does not open for this person', 'vault')
  }
}

/**
 * sealAddressBookEnvelope keeps an address book's 32-byte private key at rest
 * under the person's account key (docs/key-scheme.md section 7.1): 0x04, a
 * fresh nonce and AES-256-GCM under K_ab, 61 bytes. It zeroes the raw account
 * key it is given, whatever comes of it, and opens what it made and compares
 * before it returns it. An input outside its spelling is MailieError binding,
 * before anything is derived. The book's key is the caller's to zero. The
 * console calls it only through state/accountVault.ts sealAddressBookKey; the
 * vectors, directly.
 */
export async function sealAddressBookEnvelope(accountKey: Uint8Array, accountPublicKey: Uint8Array, sealID: string, book: AddressBookBinding, bookKey: Uint8Array): Promise<Bytes> {
  let own: Bytes | undefined
  let opened: Bytes | undefined
  try {
    key32('the account key', accountKey)
    key32('the address book’s key', bookKey)
    const info = addressBookStorageInfo(sealID, accountPublicKey)
    const aad = addressBookKeyAAD(sealID, book)
    own = new Uint8Array(bookKey) as Bytes
    const storageKey = await addressBookStorageKey(accountKey, info)
    const nonce = crypto.getRandomValues(new Uint8Array(NONCE_LEN)) as Bytes
    const sealed = new Uint8Array(await crypto.subtle.encrypt({ name: 'AES-GCM', iv: nonce, additionalData: aad, tagLength: 128 }, storageKey, own))
    const kept = new Uint8Array(ADDRESS_BOOK_KEY_LEN) as Bytes
    kept[0] = ADDRESS_BOOK_KEY_HEADER
    kept.set(nonce, 1)
    kept.set(sealed, 1 + NONCE_LEN)
    opened = await openUnder(storageKey, aad, kept)
    if (!equal(opened, own)) throw new MailieError('the address book’s key failed its self-test', 'vault')
    return kept
  } finally {
    accountKey.fill(0)
    own?.fill(0)
    opened?.fill(0)
  }
}

/**
 * openAddressBookEnvelope opens what sealAddressBookEnvelope made, for the
 * same person and book, and returns the book's private key, which the caller
 * zeroes. It zeroes the raw account key it is given, whatever comes of it. An
 * input outside its spelling is MailieError binding; bytes of another length
 * or header, another person's, another book's and a changed byte are all
 * MailieError vault, which never says what differed, and on which the caller
 * erases its record. The console calls it only through state/accountVault.ts
 * openAddressBookKey; the vectors, directly.
 */
export async function openAddressBookEnvelope(accountKey: Uint8Array, accountPublicKey: Uint8Array, sealID: string, book: AddressBookBinding, kept: Uint8Array): Promise<Bytes> {
  try {
    key32('the account key', accountKey)
    const info = addressBookStorageInfo(sealID, accountPublicKey)
    const aad = addressBookKeyAAD(sealID, book)
    if (!(kept instanceof Uint8Array) || kept.length !== ADDRESS_BOOK_KEY_LEN || kept[0] !== ADDRESS_BOOK_KEY_HEADER) {
      throw new MailieError('not an address book’s key at rest', 'vault')
    }
    // Copied before anything is awaited: what is checked is what is opened.
    const own = new Uint8Array(kept) as Bytes
    return await openUnder(await addressBookStorageKey(accountKey, info), aad, own)
  } finally {
    accountKey.fill(0)
  }
}
