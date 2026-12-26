package keyscheme_test

// Version 2 of the key scheme (docs/key-scheme.md sections 7.1 and 10.1): an
// address book's key at rest in the browser, and the feed challenge.
//
// The first is written out here in Go for the vectors alone
// (testdata/v2/address-book-key-go.json, which web/src/crypto/mailie.ts
// opens): the browser makes and opens these bytes, the server never holds an
// account key, so nothing that ships in Go derives a key from one. The feed
// challenge is the kit's (profiles/mailie), and so are its vectors.

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/thehappieco/kit/profiles/mailie"
	"github.com/thehappieco/kit/profiles/platform"
	"github.com/thehappieco/kit/seal"
	"github.com/thehappieco/kit/vectors"

	"github.com/thehappieco/mailie/internal/keyscheme"
)

// ---------------------------------------------------------------------------
// The reference (docs/key-scheme.md section 7.1)
// ---------------------------------------------------------------------------

const (
	// bookKeyLabel opens the HKDF info and the additional data.
	bookKeyLabel = "mailie/browser-address-book"
	// bookKeySalt is the HKDF salt of K_ab.
	bookKeySalt = "mailie/browser-address-book/v1"
	// bookKeyVersion is the 1 in the info and the additional data.
	bookKeyVersion = 1
	// bookKeyHeader is the first byte of the kept bytes.
	bookKeyHeader = 0x04
	// bookKeyLen is their length: the header, a 12-byte nonce, the book's
	// 32-byte key and a 16-byte tag.
	bookKeyLen = 61
)

// errVault is kept bytes that do not open, TypeScript's MailieError vault:
// Go opens nothing a browser keeps, so the profile has no sentinel for it.
var errVault = errors.New("keyscheme_test: an address book's key at rest does not open")

var uuidV7 = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-7[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

// bookStorageInfo is K_ab's HKDF info:
// JSON AAD ["mailie/browser-address-book",1,seal_id,base64url(account public key)].
func bookStorageInfo(sealID string, accountPublicKey []byte) ([]byte, error) {
	if !keyscheme.ValidSealID(sealID) || len(accountPublicKey) != keyscheme.KeyLen {
		return nil, fmt.Errorf("%w: the seal id or the account public key", keyscheme.ErrBinding)
	}
	return platform.JCSArray(bookKeyLabel, bookKeyVersion, sealID, platform.EncodeB64(accountPublicKey))
}

// bookKeyAAD is the additional data:
// JSON AAD ["mailie/browser-address-book",1,seal_id,sub,book_id].
func bookKeyAAD(sealID, sub, bookID string) ([]byte, error) {
	if !keyscheme.ValidSealID(sealID) || !platform.ValidSub(sub) || !uuidV7.MatchString(bookID) {
		return nil, fmt.Errorf("%w: the seal id, the sub or the book id", keyscheme.ErrBinding)
	}
	return platform.JCSArray(bookKeyLabel, bookKeyVersion, sealID, sub, bookID)
}

// bookStorageKey is K_ab, from the account key's 32 bytes as they are.
func bookStorageKey(accountKey []byte, sealID string, accountPublicKey []byte) ([]byte, error) {
	if len(accountKey) != keyscheme.KeyLen {
		return nil, fmt.Errorf("%w: the account key", keyscheme.ErrBinding)
	}
	info, err := bookStorageInfo(sealID, accountPublicKey)
	if err != nil {
		return nil, err
	}
	return hkdfKey(accountKey, []byte(bookKeySalt), info)
}

func bookKeyGCM(storageKey []byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(storageKey)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

// sealBookKeyUnder is the envelope alone, whatever the key and the additional
// data: what the refusals are forged with.
func sealBookKeyUnder(storageKey, nonce, aad, bookKey []byte) ([]byte, error) {
	gcm, err := bookKeyGCM(storageKey)
	if err != nil {
		return nil, err
	}
	return gcm.Seal(append([]byte{bookKeyHeader}, nonce...), nonce, bookKey, aad), nil
}

func sealBookKey(accountKey, accountPublicKey []byte, sealID, sub, bookID string, nonce, bookKey []byte) ([]byte, error) {
	if len(bookKey) != keyscheme.KeyLen {
		return nil, fmt.Errorf("%w: the book's key", keyscheme.ErrBinding)
	}
	aad, err := bookKeyAAD(sealID, sub, bookID)
	if err != nil {
		return nil, err
	}
	k, err := bookStorageKey(accountKey, sealID, accountPublicKey)
	if err != nil {
		return nil, err
	}
	return sealBookKeyUnder(k, nonce, aad, bookKey)
}

func openBookKey(accountKey, accountPublicKey []byte, sealID, sub, bookID string, kept []byte) ([]byte, error) {
	aad, err := bookKeyAAD(sealID, sub, bookID)
	if err != nil {
		return nil, err
	}
	k, err := bookStorageKey(accountKey, sealID, accountPublicKey)
	if err != nil {
		return nil, err
	}
	if len(kept) != bookKeyLen || kept[0] != bookKeyHeader {
		return nil, errVault
	}
	gcm, err := bookKeyGCM(k)
	if err != nil {
		return nil, err
	}
	key, err := gcm.Open(nil, kept[1:13], kept[13:], aad)
	if err != nil {
		return nil, errVault
	}
	return key, nil
}

// ---------------------------------------------------------------------------
// The vectors
// ---------------------------------------------------------------------------

// The address books of the vectors, the ids of the kit's feed challenges.
const (
	bookID      = "019b0c3d-4e5f-7061-92a3-b4c5d6e7f801"
	otherBookID = "019b0c3d-4e5f-7061-92a3-b4c5d6e7f802"
	otherSub    = "019a8b2c-3d4e-7f60-8a71-b2c3d4e5f609"
)

func bookKeyProfile() map[string]any {
	return map[string]any{
		"label": bookKeyLabel, "salt": bookKeySalt, "version": bookKeyVersion,
		"header_b64": std([]byte{bookKeyHeader}), "len": bookKeyLen,
	}
}

func buildAddressBookKey(t *testing.T) *vectorFile {
	b := &builder{t: t}
	alicePub, bobPub := public(t, aliceKey), public(t, bobKey)
	bookKey, otherBookKey := digest("address book/key"), digest("other address book/key")
	b.ok("mailie/address-book-key/profile", "mailie.book_key_profile", map[string]any{}, bookKeyProfile())

	// K_ab's info: whose account key it is derived from.
	infoIn := func(sealID string, pub []byte) map[string]any {
		return map[string]any{"seal_id": sealID, "account_public_key_b64": std(pub)}
	}
	for _, r := range []struct {
		name, seal string
		pub        []byte
	}{{"alice", aliceSeal, alicePub}, {"bob", bobSeal, bobPub}} {
		b.ok("mailie/address-book-key/info/"+r.name, "mailie.book_key_info", infoIn(r.seal, r.pub),
			map[string]any{"info_b64": std(must[[]byte](t)(bookStorageInfo(r.seal, r.pub)))})
	}
	b.refuse("mailie/address-book-key/info/refuses/seal-id-in-upper-case", "mailie.book_key_info", infoIn(upperID, alicePub), "binding")
	b.refuse("mailie/address-book-key/info/refuses/seal-id-a-uuidv7", "mailie.book_key_info", infoIn(v7ID, alicePub), "binding")
	b.refuse("mailie/address-book-key/info/refuses/public-key-of-31-bytes", "mailie.book_key_info", infoIn(aliceSeal, alicePub[:31]), "binding")

	// The additional data: whose book it is.
	aadIn := func(sealID, sub, book string) map[string]any {
		return map[string]any{"seal_id": sealID, "sub": sub, "book_id": book}
	}
	for _, r := range []struct{ name, seal, sub, book string }{
		{"alice", aliceSeal, sub, bookID},
		{"alice/another-book", aliceSeal, sub, otherBookID},
		{"alice/a-uuidv4-sub", aliceSeal, subV4, bookID},
		{"bob", bobSeal, otherSub, otherBookID},
	} {
		b.ok("mailie/address-book-key/aad/"+r.name, "mailie.book_key_aad", aadIn(r.seal, r.sub, r.book),
			map[string]any{"aad_b64": std(must[[]byte](t)(bookKeyAAD(r.seal, r.sub, r.book)))})
	}
	bindings := []struct{ name, seal, sub, book string }{
		{"seal-id-in-upper-case", upperID, sub, bookID},
		{"seal-id-a-uuidv7", v7ID, sub, bookID},
		{"seal-id-the-nil-uuid", nilID, sub, bookID},
		{"sub-in-upper-case", aliceSeal, strings.ToUpper(sub), bookID},
		{"sub-without-hyphens", aliceSeal, strings.ReplaceAll(sub, "-", ""), bookID},
		{"sub-an-address", aliceSeal, "ana@example.com", bookID},
		{"sub-empty", aliceSeal, "", bookID},
		{"book-id-in-upper-case", aliceSeal, sub, strings.ToUpper(bookID)},
		{"book-id-a-uuidv4", aliceSeal, sub, namespace},
		{"book-id-of-another-variant", aliceSeal, sub, bookID[:19] + "c" + bookID[20:]},
		{"book-id-empty", aliceSeal, sub, ""},
	}
	for _, r := range bindings {
		b.refuse("mailie/address-book-key/aad/refuses/"+r.name, "mailie.book_key_aad", aadIn(r.seal, r.sub, r.book), "binding")
	}

	// Kept, each under a named nonce.
	in := func(key, pub []byte, sealID, sub, book string) map[string]any {
		return with(aadIn(sealID, sub, book), "account_key_b64", std(key), "account_public_key_b64", std(pub))
	}
	kept := func(id string, key []byte, sealID, sub, book string, bookKey []byte) []byte {
		pub, nonce := public(t, key), digest("address book key/nonce/" + id)[:12]
		k := must[[]byte](t)(sealBookKey(key, pub, sealID, sub, book, nonce, bookKey))
		b.ok("mailie/address-book-key/seal/"+id, "mailie.book_key_seal",
			with(in(key, pub, sealID, sub, book), "nonce_b64", std(nonce), "book_key_b64", std(bookKey)),
			map[string]any{"k_ab_b64": std(must[[]byte](t)(bookStorageKey(key, sealID, pub))), "kept_b64": std(k)})
		b.ok("mailie/address-book-key/open/"+id, "mailie.book_key_open",
			with(in(key, pub, sealID, sub, book), "kept_b64", std(k)), map[string]any{"book_key_b64": std(bookKey)})
		return k
	}
	k1 := kept("alice", aliceKey, aliceSeal, sub, bookID, bookKey)
	kOther := kept("alice/another-book", aliceKey, aliceSeal, sub, otherBookID, otherBookKey)
	kBob := kept("bob", bobKey, bobSeal, otherSub, bookID, bookKey)
	zeroFirst := aliceKey
	for i := 0; zeroFirst[0] != 0; i++ {
		zeroFirst = digest(fmt.Sprintf("zero-first account key/%d", i))
	}
	kept("account-key-with-a-zero-first-byte", zeroFirst, bobSeal, sub, bookID, bookKey)

	sealIn := with(in(aliceKey, alicePub, aliceSeal, sub, bookID), "book_key_b64", std(bookKey))
	b.refuse("mailie/address-book-key/seal/refuses/account-key-of-31-bytes", "mailie.book_key_seal", with(sealIn, "account_key_b64", std(aliceKey[:31])), "binding")
	b.refuse("mailie/address-book-key/seal/refuses/account-public-key-of-31-bytes", "mailie.book_key_seal", with(sealIn, "account_public_key_b64", std(alicePub[:31])), "binding")
	b.refuse("mailie/address-book-key/seal/refuses/book-key-of-31-bytes", "mailie.book_key_seal", with(sealIn, "book_key_b64", std(bookKey[:31])), "binding")
	b.refuse("mailie/address-book-key/seal/refuses/book-key-of-33-bytes", "mailie.book_key_seal", with(sealIn, "book_key_b64", std(append(bytes.Clone(bookKey), 0))), "binding")
	for _, r := range bindings {
		b.refuse("mailie/address-book-key/seal/refuses/"+r.name, "mailie.book_key_seal", with(sealIn, "seal_id", r.seal, "sub", r.sub, "book_id", r.book), "binding")
	}

	// What must not open. The last ones are made by somebody who holds the
	// account key and gets one step of the construction wrong.
	o := with(in(aliceKey, alicePub, aliceSeal, sub, bookID), "kept_b64", std(k1))
	clamped := bytes.Clone(aliceKey)
	clamped[0] &= 248
	clamped[31] = clamped[31]&127 | 64
	if bytes.Equal(clamped, aliceKey) || !bytes.Equal(public(t, clamped), alicePub) {
		t.Fatal("alice's key says nothing of clamping")
	}
	forge := func(key, salt, aad []byte) []byte {
		nonce := digest("address book key/nonce/forged")[:12]
		k := must[[]byte](t)(hkdfKey(key, salt, must[[]byte](t)(bookStorageInfo(aliceSeal, alicePub))))
		return must[[]byte](t)(sealBookKeyUnder(k, nonce, aad, bookKey))
	}
	aad := must[[]byte](t)(bookKeyAAD(aliceSeal, sub, bookID))
	for _, r := range []struct {
		name string
		in   map[string]any
	}{
		{"another-persons-key", with(o, "account_key_b64", std(bobKey))},
		{"another-persons-key-and-public-key", with(o, "account_key_b64", std(bobKey), "account_public_key_b64", std(bobPub))},
		{"bobs-bytes-as-alices", with(o, "kept_b64", std(kBob))},
		{"another-seal-id", with(o, "seal_id", bobSeal)},
		{"another-account-public-key", with(o, "account_public_key_b64", std(bobPub))},
		{"another-sub", with(o, "sub", otherSub)},
		{"another-book", with(o, "book_id", otherBookID)},
		{"another-books-bytes", with(o, "kept_b64", std(kOther))},
		{"header-0x02-an-account-wraps", with(o, "kept_b64", std(set(k1, 0, 0x02)))},
		{"header-0x03-the-platform-wraps", with(o, "kept_b64", std(set(k1, 0, 0x03)))},
		{"header-0x05", with(o, "kept_b64", std(set(k1, 0, 0x05)))},
		{"flipped-nonce", with(o, "kept_b64", std(flip(k1, 1)))},
		{"flipped-ciphertext", with(o, "kept_b64", std(flip(k1, 13)))},
		{"flipped-tag", with(o, "kept_b64", std(flip(k1, 60)))},
		{"truncated-to-60-bytes", with(o, "kept_b64", std(k1[:60]))},
		{"truncated-to-the-header", with(o, "kept_b64", std(k1[:1]))},
		{"extended-to-62-bytes", with(o, "kept_b64", std(append(bytes.Clone(k1), 0)))},
		{"empty", with(o, "kept_b64", "")},
		{"under-the-clamped-account-key", with(o, "kept_b64", std(forge(clamped, []byte(bookKeySalt), aad)))},
		{"under-an-empty-salt", with(o, "kept_b64", std(forge(aliceKey, nil, aad)))},
		{"over-the-info-as-additional-data", with(o, "kept_b64", std(forge(aliceKey, []byte(bookKeySalt), must[[]byte](t)(bookStorageInfo(aliceSeal, alicePub)))))},
		{"over-no-additional-data", with(o, "kept_b64", std(forge(aliceKey, []byte(bookKeySalt), nil)))},
	} {
		b.refuse("mailie/address-book-key/open/refuses/"+r.name, "mailie.book_key_open", r.in, "vault")
	}
	b.refuse("mailie/address-book-key/open/refuses/account-key-of-31-bytes", "mailie.book_key_open", with(o, "account_key_b64", std(aliceKey[:31])), "binding")
	for _, r := range bindings {
		b.refuse("mailie/address-book-key/open/refuses/"+r.name, "mailie.book_key_open", with(o, "seal_id", r.seal, "sub", r.sub, "book_id", r.book), "binding")
	}

	f := b.file("book_key", "An address book's private key at rest in the browser (docs/key-scheme.md section 7.1, version 2): the key it is kept under, "+
		"derived from the account key, its HKDF info and additional data, and the 61 kept bytes, each under the nonce its case names. "+
		"Bytes that do not open are vault, TypeScript's MailieError; an input outside its spelling is binding.",
		"none: every nonce is in its case", nil)
	f.GeneratedBy.Toolchain = anyToolchain
	return f
}

// addressBookKey runs a case of testdata/v2 through the reference above.
func addressBookKey(a args, op string) (map[string]any, error) {
	switch op {
	case "mailie.book_key_profile":
		return bookKeyProfile(), nil
	case "mailie.book_key_info":
		info, err := bookStorageInfo(a.str("seal_id"), a.b64("account_public_key_b64"))
		return map[string]any{"info_b64": std(info)}, err
	case "mailie.book_key_aad":
		aad, err := bookKeyAAD(a.str("seal_id"), a.str("sub"), a.str("book_id"))
		return map[string]any{"aad_b64": std(aad)}, err
	case "mailie.book_key_seal":
		key, pub, nonce := a.b64("account_key_b64"), a.b64("account_public_key_b64"), make([]byte, 12)
		if a.has("nonce_b64") { // a refusal names none: it seals nothing
			nonce = a.b64("nonce_b64")
		}
		kept, err := sealBookKey(key, pub, a.str("seal_id"), a.str("sub"), a.str("book_id"), nonce, a.b64("book_key_b64"))
		if err != nil {
			return nil, err
		}
		k, err := bookStorageKey(key, a.str("seal_id"), pub)
		return map[string]any{"k_ab_b64": std(k), "kept_b64": std(kept)}, err
	case "mailie.book_key_open":
		key, err := openBookKey(a.b64("account_key_b64"), a.b64("account_public_key_b64"), a.str("seal_id"), a.str("sub"), a.str("book_id"), a.b64("kept_b64"))
		return map[string]any{"book_key_b64": std(key)}, err
	}
	a.t.Fatalf("%s: no handler for %s", a.id, op)
	return nil, nil
}

// Section 7.1 writes the info, the additional data and the kept bytes out.
// Spelled here by hand, apart from the reference's own helpers.
func TestAnAddressBooksKeyAtRestHasTheBytesItsSectionSpells(t *testing.T) {
	pub := public(t, aliceKey)
	info, err := bookStorageInfo(aliceSeal, pub)
	if want := `["mailie/browser-address-book",1,"` + aliceSeal + `","` + base64.RawURLEncoding.EncodeToString(pub) + `"]`; err != nil || string(info) != want {
		t.Fatalf("the info is %s (%v), want %s", info, err, want)
	}
	aad, err := bookKeyAAD(aliceSeal, sub, bookID)
	if want := `["mailie/browser-address-book",1,"` + aliceSeal + `","` + sub + `","` + bookID + `"]`; err != nil || string(aad) != want {
		t.Fatalf("the additional data is %s (%v), want %s", aad, err, want)
	}
	nonce := digest("address book key/nonce/by hand")[:12]
	kept, err := sealBookKey(aliceKey, pub, aliceSeal, sub, bookID, nonce, digest("address book/key"))
	if err != nil || len(kept) != 61 || kept[0] != 0x04 || !bytes.Equal(kept[1:13], nonce) {
		t.Fatalf("%x (%v)", kept, err)
	}
	k, err := hkdfKey(aliceKey, []byte("mailie/browser-address-book/v1"), info)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := bookStorageKey(aliceKey, aliceSeal, pub); err != nil || !bytes.Equal(got, k) {
		t.Fatalf("K_ab is %x (%v), want %x", got, err, k)
	}
}

// ---------------------------------------------------------------------------
// The feed challenge (docs/key-scheme.md section 10.1)
// ---------------------------------------------------------------------------

const (
	feedChallengeVectors = "mailie/golden/feed-challenge-go.json"
	// feedChallengeVectorsSum is the SHA-256 of the file as the kit's
	// v0.14.0 froze it: a published version's vectors never change.
	feedChallengeVectorsSum = "2bd49de338dbeacc6405d5eb98bd2aaff3d843141ccb8d138cb9361eadcf3132"
)

// The kit writes and holds the feed challenge's vectors. They are run here
// whole, a challenge opened as a grant and a grant as a challenge included,
// and every row, info, additional data and opening is computed again from
// this package's own domain and kind, so the bytes section 10.1 spells are
// the ones the kit seals.
func TestTheKitsFeedChallengeVectorsRunUnderThisProfile(t *testing.T) {
	data, err := fs.ReadFile(vectors.FS, feedChallengeVectors)
	if err != nil {
		t.Fatal(err)
	}
	if sum := sha256.Sum256(data); hex.EncodeToString(sum[:]) != feedChallengeVectorsSum {
		t.Fatalf("%s changed: %x", feedChallengeVectors, sum)
	}
	f := decode(t, feedChallengeVectors, data)
	ran := map[string]int{}
	for _, c := range f.Cases {
		run(t, feedChallengeVectors, f, c)
		if c.Error != "" {
			ran[c.Op+" refused"]++
		} else {
			ran[c.Op]++
		}
	}
	for _, op := range []string{
		"seal.kind_name", "mailie.feed_challenge_row", "mailie.feed_challenge_info", "mailie.feed_challenge_aad", "mailie.feed_challenge_seal",
		"mailie.feed_challenge_open", "mailie.feed_challenge_open refused", "mailie.feed_challenge_shape", "mailie.grant_open refused",
	} {
		if ran[op] == 0 {
			t.Errorf("no case of %s ran: %v", op, ran)
		}
	}
	if len(f.Cases) != 130 {
		t.Errorf("%d cases, want 130", len(f.Cases))
	}
}

func feedChallengeBinding(a args) mailie.FeedChallengeBinding {
	return mailie.FeedChallengeBinding{SealID: a.str("seal_id"), ChallengeID: a.str("challenge_id"), Sub: a.str("sub"), BookID: a.str("book_id")}
}

// feedChallengeRow is section 10.1's row, written out:
// UUIDv5(seal_id, challenge_id (16) || sub (16) || book_id (16)).
func feedChallengeRow(b mailie.FeedChallengeBinding) (tenant, row uuid.UUID) {
	tenant = uuid.MustParse(b.SealID)
	challenge, sub, book := uuid.MustParse(b.ChallengeID), uuid.MustParse(b.Sub), uuid.MustParse(b.BookID)
	return tenant, uuid.NewSHA1(tenant, slices.Concat(challenge[:], sub[:], book[:]))
}

// feedChallenge runs a case of the kit's feed challenge vectors, holding what
// the kit answers to what this package's domain and kind give.
func feedChallenge(a args, op string) (map[string]any, error) {
	same := func(what string, kit, ours []byte) {
		if !bytes.Equal(kit, ours) {
			a.t.Errorf("%s: the %s is %x, this profile's is %x", a.id, what, kit, ours)
		}
	}
	switch op {
	case "mailie.feed_challenge_row":
		b := feedChallengeBinding(a)
		row, err := mailie.FeedChallengeRow(b)
		if err != nil {
			return nil, err
		}
		_, ours := feedChallengeRow(b)
		same("row", row[:], ours[:])
		return map[string]any{"row": row.String()}, nil
	case "mailie.feed_challenge_info":
		info, err := mailie.FeedChallengeInfo(a.str("seal_id"))
		if err != nil {
			return nil, err
		}
		same("info", info, []byte(keyscheme.SealLabel+"/feed_challenge/"+a.str("seal_id")+"/1"))
		return map[string]any{"info_b64": std(info), "info": string(info)}, nil
	case "mailie.feed_challenge_aad":
		b := feedChallengeBinding(a)
		aad, err := mailie.FeedChallengeAAD(b)
		if err != nil {
			return nil, err
		}
		tenant, row := feedChallengeRow(b)
		same("additional data", aad, slices.Concat([]byte(keyscheme.SealLabel), []byte{0x10}, tenant[:], row[:],
			[]byte{keyscheme.SealMagic[0], keyscheme.SealMagic[1], 0x01, 0x01, 0x01, 0x00, 0x01, 0x00}))
		return map[string]any{"aad_b64": std(aad)}, nil
	case "mailie.feed_challenge_seal":
		return feedChallengeSeal(a)
	case "mailie.feed_challenge_open":
		b, sealed := feedChallengeBinding(a), a.b64("sealed_b64")
		challenge, err := mailie.OpenFeedChallenge(a.privateKey("key"), b, sealed)
		if err != nil {
			return nil, err
		}
		tenant, row := feedChallengeRow(b)
		ours, err := seal.OpenDirect(a.privateKey("key"), keyscheme.KindFeedChallenge, tenant, row, sealed)
		if err != nil {
			return nil, err
		}
		same("challenge", challenge, ours)
		return map[string]any{"challenge_b64": std(challenge)}, nil
	case "mailie.feed_challenge_shape":
		return accepted, mailie.CheckFeedChallengeShape(a.b64("sealed_b64"))
	}
	a.t.Fatalf("%s: no handler for %s", a.id, op)
	return nil, nil
}

// feedChallengeSeal opens the case's recorded challenge, sealed under an
// ephemeral key only the kit's own tests inject, and one sealed here; a
// refusal is asked of SealFeedChallenge.
func feedChallengeSeal(a args) (map[string]any, error) {
	b, challenge := feedChallengeBinding(a), a.b64("challenge_b64")
	fresh, err := mailie.SealFeedChallenge(a.b64("recipient_public_key_b64"), b, challenge)
	if err != nil {
		return nil, err
	}
	recorded, ok := a.out["sealed_b64"].(string)
	if !ok {
		a.t.Fatalf("%s: no recorded challenge", a.id)
	}
	sealed, err := base64.StdEncoding.DecodeString(recorded)
	if err != nil {
		return nil, err
	}
	for _, e := range [][]byte{sealed, fresh} {
		back, err := mailie.OpenFeedChallenge(a.privateKey("recipient"), b, e)
		if err != nil {
			return nil, err
		}
		if len(e) != 88 || !bytes.Equal(back, challenge) {
			return nil, errors.New("the envelope opens to another challenge")
		}
	}
	return map[string]any{"sealed_b64": recorded}, nil
}
