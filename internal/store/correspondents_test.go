package store_test

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"

	"github.com/thehappieco/mailie/internal/provider"
	"github.com/thehappieco/mailie/internal/store"
)

const sentFolder = "[Gmail]/Sent Mail"

// addressed is a header's address, name "" for one that carries none.
func addressed(name, email string) imap.Address {
	mailbox, host, _ := strings.Cut(email, "@")
	return imap.Address{Name: name, Mailbox: mailbox, Host: host}
}

// sentTo is a message sent some time ago to those people.
func sentTo(uid imap.UID, ago time.Duration, to []imap.Address, cc ...imap.Address) provider.Summary {
	sum := receivedAt(uid, fmt.Sprintf("sent-%d", uid), t0.Add(-ago))
	sum.Envelope.To, sum.Envelope.Cc = to, cc
	return sum
}

// correspondents is the fixture's account's, as the index answers them.
func (f *indexFixture) correspondents() []provider.Address {
	f.t.Helper()
	got, err := f.db.Correspondents(context.Background(), f.account)
	if err != nil {
		f.t.Fatalf("Correspondents(%s): %v", f.account, err)
	}
	if got == nil {
		f.t.Fatalf("Correspondents(%s) answered nil, want a list, empty when there is nobody", f.account)
	}
	return got
}

func (f *indexFixture) wantCorrespondents(what string, want ...provider.Address) {
	f.t.Helper()
	if got := f.correspondents(); !slices.Equal(got, want) {
		f.t.Errorf("%s: %+v, want %+v", what, got, want)
	}
}

func TestCorrespondentsAreThePeopleMostRecentlyWrittenToFirst(t *testing.T) {
	f := newIndex(t)
	sent := f.gmailFolders()[sentFolder]
	f.wantCorrespondents("before anything was sent")

	// Filed out of order: the date decides, never the UID.
	f.live(sent,
		sentTo(1, 2*time.Hour, []imap.Address{addressed("Bruno", "bruno@example.org")}, addressed("Carla", "carla@example.org")),
		sentTo(2, 3*time.Hour, []imap.Address{addressed("Ana Souza", "ana@example.org")}),
		sentTo(3, time.Hour, []imap.Address{addressed("", "dora@example.org"), addressed("Edu", "edu@example.org")},
			addressed("Ana", "ana@example.org")),
	)
	f.wantCorrespondents("the newest message first, To before Cc",
		provider.Address{Email: "dora@example.org"},
		provider.Address{Name: "Edu", Email: "edu@example.org"},
		provider.Address{Name: "Ana", Email: "ana@example.org"},
		provider.Address{Name: "Bruno", Email: "bruno@example.org"},
		provider.Address{Name: "Carla", Email: "carla@example.org"},
	)
}

func TestACorrespondentIsThereOnceWhateverTheCaseUnderTheirNewestName(t *testing.T) {
	f := newIndex(t)
	sent := f.gmailFolders()[sentFolder]
	f.live(sent,
		sentTo(1, 4*time.Hour, []imap.Address{addressed("Ana S.", "ana@example.org")}),
		sentTo(2, 3*time.Hour, []imap.Address{addressed("Ana Souza", "ANA@example.org")}),
		sentTo(3, 2*time.Hour, []imap.Address{addressed("  ", "ana@example.org")}),
		sentTo(4, time.Hour, []imap.Address{addressed("", "Ana@Example.org")}, addressed("", "ana@example.org")),
	)
	f.wantCorrespondents("one person written to four times",
		provider.Address{Name: "Ana Souza", Email: "Ana@Example.org"})
}

func TestCorrespondentsComeFromLiveSentMessagesAlone(t *testing.T) {
	f := newIndex(t)
	folders := f.gmailFolders()
	sent := folders[sentFolder]
	f.live(sent,
		sentTo(1, time.Hour, []imap.Address{addressed("Kept", "kept@example.org")}),
		sentTo(2, time.Minute, []imap.Address{addressed("Gone", "gone@example.org")}),
	)
	// Whom the mail of other folders went to is nobody this mailbox wrote to.
	f.live(folders["INBOX"], sentTo(11, time.Minute, []imap.Address{addressed("Received", "received@example.org")}))
	f.live(folders["Receipts"], sentTo(12, time.Minute, []imap.Address{addressed("Filed", "filed@example.org")}))
	f.exec(`UPDATE messages SET vanished_at = 5 WHERE folder_id = ? AND uid = 2`, sent)

	f.wantCorrespondents("a message gone from Sent, and mail of other folders",
		provider.Address{Name: "Kept", Email: "kept@example.org"})
}

func TestABlindCopyIsNeverACorrespondent(t *testing.T) {
	f := newIndex(t)
	sent := f.gmailFolders()[sentFolder]
	open := sentTo(1, time.Hour, []imap.Address{addressed("Ana", "ana@example.org")})
	open.Envelope.Bcc = []imap.Address{addressed("Hidden", "hidden@example.org")}
	hidden := sentTo(2, time.Minute, nil)
	hidden.Envelope.Bcc = []imap.Address{addressed("Hidden", "hidden@example.org")}
	f.live(sent, open, hidden)
	if n := f.int(`SELECT count(*) FROM messages WHERE bcc_json LIKE '%hidden@example.org%'`); n != 2 {
		t.Fatalf("the index holds %d messages with a blind copy, want 2: this test would prove nothing", n)
	}
	f.wantCorrespondents("with a blind copy on both messages", provider.Address{Name: "Ana", Email: "ana@example.org"})
}

func TestCorrespondentsAreTheirOwnMailboxsAlone(t *testing.T) {
	f := newIndex(t)
	f.exec(`INSERT INTO users(id, email, password_hash, role, password_changed_at, created_at, updated_at, sync_consent_at, sync_consent_version)
		VALUES ('usr_2', 'bob@example.com', '$argon2id$', 'member', 1, 1, 1, 1, 'test')`)
	f.addAccount("acc_2", "usr_2")
	f.addAccount("acc_3", "usr_2")
	f.live(f.gmailFolders()[sentFolder], sentTo(1, time.Hour, []imap.Address{addressed("Ana", "ana@example.org")}))
	f.account = "acc_2"
	f.live(f.gmailFolders()[sentFolder], sentTo(1, time.Minute, []imap.Address{addressed("Bea", "bea@example.org")}))

	f.wantCorrespondents("the second mailbox", provider.Address{Name: "Bea", Email: "bea@example.org"})
	f.account = "acc_1"
	f.wantCorrespondents("the first mailbox", provider.Address{Name: "Ana", Email: "ana@example.org"})
	f.account = "acc_3"
	f.wantCorrespondents("a mailbox with no folder in the index")
}

func TestWhatNamesNobodyToWriteToIsNoCorrespondent(t *testing.T) {
	// A group's name and an address without its host are in the header and
	// reach nobody; a list that does not parse holds nobody either.
	f := newIndex(t)
	sent := f.gmailFolders()[sentFolder]
	f.live(sent, mail(1, "groups"), mail(2, "broken"))
	f.exec(`UPDATE messages SET
		to_json = '[{"name":"The whole team","email":""},{"name":"Half","email":"half"},{"name":"Ana","email":"ana@example.org"}]'
		WHERE uid = 1`)
	f.exec(`UPDATE messages SET to_json = 'not a list' WHERE uid = 2`)
	f.wantCorrespondents("a group, half an address and a broken list",
		provider.Address{Name: "Ana", Email: "ana@example.org"})
}

func TestASentMessageCountsThroughALabelCopyAndAResync(t *testing.T) {
	f := newIndex(t)
	folders := f.gmailFolders()
	inbox, sent := folders["INBOX"], folders[sentFolder]

	// A message to oneself too: the INBOX row stands for it, and the Sent
	// row is the copy.
	both := sentTo(1, time.Hour, []imap.Address{addressed("Ana", "ana@example.org")})
	f.live(inbox, both)
	f.live(sent, both)
	if f.int(`SELECT coalesce(dup_of, 0) FROM messages WHERE folder_id = ?`, sent) != f.msgID(inbox, 1) {
		t.Fatal("the Sent row does not point at the INBOX's: this test would prove nothing")
	}
	want := provider.Address{Name: "Ana", Email: "ana@example.org"}
	f.wantCorrespondents("a Sent row that is a copy", want)

	// The server renumbers Sent: its rows wait for their new UIDs, and whom
	// they went to has not changed.
	f.write(func(ctx context.Context, tx *sql.Tx) error {
		_, err := f.db.BeginResync(ctx, tx, f.account, sent, provider.FolderStatus{UIDValidity: 8, UIDNext: 100},
			store.ResyncFromLive)
		return err
	})
	if n := f.int(`SELECT count(*) FROM messages WHERE folder_id = ? AND stale = 1`, sent); n != 1 {
		t.Fatalf("%d rows of Sent wait for the resync, want 1", n)
	}
	f.wantCorrespondents("while Sent is read again", want)
}

func TestAMessageToHundredsFillsTheListAndNoMore(t *testing.T) {
	f := newIndex(t)
	sent := f.gmailFolders()[sentFolder]
	crowd := make([]imap.Address, 0, store.MaxCorrespondents+100)
	for i := range cap(crowd) {
		crowd = append(crowd, addressed("", fmt.Sprintf("p%d@example.org", i)))
	}
	left := crowd[len(crowd)-1]
	left.Name = "Left out"
	f.live(sent,
		sentTo(3, time.Minute, []imap.Address{addressed("Newest", "newest@example.org")}),
		sentTo(2, time.Hour, crowd),
		// Older than the message that filled the list: it still names who is
		// in it, and adds nobody.
		sentTo(1, 2*time.Hour, []imap.Address{addressed("Later named", "p0@example.org"), left,
			addressed("Too late", "late@example.org")}),
	)
	got := f.correspondents()
	if len(got) != store.MaxCorrespondents {
		t.Fatalf("%d people, want %d", len(got), store.MaxCorrespondents)
	}
	if want := (provider.Address{Name: "Newest", Email: "newest@example.org"}); got[0] != want {
		t.Errorf("the first is %+v, want %+v", got[0], want)
	}
	if want := (provider.Address{Name: "Later named", Email: "p0@example.org"}); got[1] != want {
		t.Errorf("the second is %+v, want %+v", got[1], want)
	}
	last := fmt.Sprintf("p%d@example.org", store.MaxCorrespondents-2)
	if got[len(got)-1].Email != last {
		t.Errorf("the last is %+v, want %s, in the order of the header", got[len(got)-1], last)
	}
	if slices.ContainsFunc(got, func(a provider.Address) bool { return a.Name == "Left out" || a.Name == "Too late" }) {
		t.Error("an older message put someone in a full list")
	}
}

func TestCorrespondentsComeFromTheNewestSentMessagesUpToABound(t *testing.T) {
	f := newIndex(t)
	sent := f.gmailFolders()[sentFolder]
	// The newest messages all go to one person; the last one read and the
	// first one past the bound go to somebody of their own.
	f.exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i <= ?3)
		INSERT INTO messages(account_id, folder_id, uidvalidity, uid, group_key, internal_date, first_seen_at, updated_at, to_json)
		SELECT ?1, ?2, 7, i, 'mid:n' || i || '@mail.example.com', ?4 - i, 1, 1,
			CASE i WHEN ?3 THEN '[{"name":"Last read","email":"last@example.org"}]'
				WHEN ?3 + 1 THEN '[{"name":"Past the bound","email":"past@example.org"}]'
				ELSE '[{"name":"Every day","email":"daily@example.org"}]' END
		FROM n`, f.account, sent, store.MaxSentRead, t0.Unix())
	if n := f.int(`SELECT count(*) FROM messages WHERE folder_id = ?`, sent); n != store.MaxSentRead+1 {
		t.Fatalf("Sent holds %d messages, want one past the bound, %d", n, store.MaxSentRead+1)
	}
	f.wantCorrespondents("one message past the bound",
		provider.Address{Name: "Every day", Email: "daily@example.org"},
		provider.Address{Name: "Last read", Email: "last@example.org"})
}

func TestTheFolderDateIndexServesTheCorrespondents(t *testing.T) {
	// Newest first off the index, so that the bound stops the read: sorting
	// first would read every message a mailbox ever sent.
	f := newIndex(t)
	var plan []string
	for _, r := range tableRows(t, f.db, `EXPLAIN QUERY PLAN `+store.SentRecipientsQuery, f.account, store.MaxSentRead) {
		plan = append(plan, r.text("detail"))
	}
	if !slices.ContainsFunc(plan, func(step string) bool {
		return strings.Contains(step, "INDEX messages_folder_date (folder_id=?)")
	}) || slices.ContainsFunc(plan, func(step string) bool { return strings.Contains(step, "TEMP B-TREE") }) {
		t.Errorf("the sent messages are read by %v, want the index messages_folder_date and no sort", plan)
	}
}
