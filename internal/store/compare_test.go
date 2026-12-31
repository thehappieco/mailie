package store_test

import (
	"context"
	"database/sql"
	"slices"
	"testing"

	"github.com/emersion/go-imap/v2"

	"github.com/thehappieco/mailie/internal/provider"
	"github.com/thehappieco/mailie/internal/store"
)

func TestAFolderIsComparedWithNobodyWaitingForIt(t *testing.T) {
	// A server lists as many messages as it likes, and there is one writer for
	// everybody: finding what of a listing has to be written takes none of its
	// time. A write is under way here for as long as the comparisons take.
	f := newIndex(t)
	inbox := f.gmailFolders()["INBOX"]
	f.live(inbox, mail(1, "a"), mail(2, "b"), mail(3, "c"), mail(4, "d"))
	f.diff(inbox, 1, 1, 2, 3) // 4 is tombstoned

	f.write(func(ctx context.Context, _ *sql.Tx) error {
		found, err := f.db.CompareUIDs(ctx, store.UIDDiff{
			FolderID: inbox, UIDValidity: 7, Floor: 1, ServerUIDs: []imap.UID{1, 3, 4, 9, ^imap.UID(0)},
		})
		if err != nil {
			return err
		}
		if !slices.Equal(found.Absent, []imap.UID{2}) || !slices.Equal(found.Back, []imap.UID{4}) ||
			!slices.Equal(found.Missing, []imap.UID{9, ^imap.UID(0)}) {
			t.Errorf("compared: %+v", found)
		}
		differ, unknown, err := f.db.CompareFlags(ctx, store.FlagBatch{
			AccountID: f.account, FolderID: inbox, UIDValidity: 7,
			Updates: []provider.FlagUpdate{{UID: 1}, {UID: 2, Flags: []imap.Flag{imap.FlagSeen}}, {UID: 9}},
		})
		if err != nil {
			return err
		}
		if len(differ) != 1 || differ[0].UID != 2 || !slices.Equal(unknown, []imap.UID{9}) {
			t.Errorf("flags compared: %+v to write, %v unknown", differ, unknown)
		}
		return nil
	})
}

func TestWhatAFlagAnswerSaysAnewIsAllThatIsWritten(t *testing.T) {
	f := newIndex(t)
	inbox := f.gmailFolders()["INBOX"]
	up := func(uid imap.UID, modseq uint64, flags ...imap.Flag) provider.FlagUpdate {
		return provider.FlagUpdate{UID: uid, ModSeq: modseq, Flags: flags}
	}
	f.live(inbox, mail(1, "a"), mail(2, "b", imap.FlagSeen), mail(3, "c"), mail(4, "d"), mail(5, "e"), mail(6, "f"), mail(7, "g"))
	f.flags(inbox, 0, up(5, 50, imap.FlagSeen), up(6, 60))
	f.diff(inbox, 1, 1, 2, 3, 5, 6, 7) // 4 is tombstoned
	answer := []provider.FlagUpdate{
		up(1, 0),                                    // as it is
		up(2, 0, imap.FlagSeen),                     // as it is
		up(3, 0, imap.FlagFlagged),                  // changed
		up(4, 0),                                    // back
		up(5, 40),                                   // older than what the row holds
		up(6, 61),                                   // the same flags under a newer sequence
		up(7, 0, imap.FlagSeen), up(8, 0), up(0, 0), // 8 is no row, and 0 no message
		up(7, 0, imap.FlagAnswered), up(8, 0), // said twice
	}
	differ, unknown, err := f.db.CompareFlags(t.Context(), store.FlagBatch{
		AccountID: f.account, FolderID: inbox, UIDValidity: 7, Updates: answer,
	})
	if err != nil {
		t.Fatal(err)
	}
	var uids []imap.UID
	for _, u := range differ {
		uids = append(uids, u.UID)
	}
	if !slices.Equal(uids, []imap.UID{3, 4, 6, 7}) || !slices.Contains(unknown, 8) || slices.ContainsFunc(unknown, func(u imap.UID) bool { return u != 8 }) {
		t.Fatalf("%v to write and %v unknown, want 3, 4, 6 and 7, and 8", uids, unknown)
	}
	res := f.flags(inbox, 0, differ...)
	if res.Changed != 2 || len(res.Unknown) != 0 {
		t.Fatalf("written: %+v", res)
	}
	for uid, want := range map[imap.UID]string{3: `["\\flagged"]`, 5: `["\\seen"]`, 7: `["\\answered"]`} {
		if got := f.str(`SELECT flags_json FROM messages WHERE folder_id = ? AND uid = ?`, inbox, uint32(uid)); got != want {
			t.Errorf("message %d has the flags %s, want %s", uid, got, want)
		}
	}
	if n := f.int(`SELECT count(*) FROM messages WHERE vanished_at <> 0`); n != 0 {
		t.Errorf("%d rows are still hidden", n)
	}
	if n := f.int(`SELECT modseq FROM messages WHERE uid = 6`); n != 61 {
		t.Errorf("message 6 is at %d, want 61", n)
	}

	// Compared again, there is nothing left to write.
	differ, _, err = f.db.CompareFlags(t.Context(), store.FlagBatch{
		AccountID: f.account, FolderID: inbox, UIDValidity: 7, Updates: answer[:6],
	})
	if err != nil || len(differ) != 0 {
		t.Fatalf("compared again: %+v to write, %v", differ, err)
	}
}

func TestAComparisonWrittenInPiecesComesToTheSame(t *testing.T) {
	// One transaction for each row, as few rows as there can be: the first
	// absence hides a row, the next one deletes it, and none does both.
	f := newIndex(t)
	inbox := f.gmailFolders()["INBOX"]
	f.live(inbox, mail(1, "a"), mail(2, "b"), mail(3, "c"), mail(4, "d"))
	f.diff(inbox, 1, 1, 2, 3) // 4 is tombstoned
	scanned := func() int64 {
		return f.int(`SELECT coalesce(last_full_uid_scan_at, 0) FROM folders WHERE id = ?`, inbox)
	}
	before := scanned()
	f.now = f.now.Add(60e9)
	var total store.DiffResult
	pieces := []store.UIDChange{{Absent: []imap.UID{2}}, {Absent: []imap.UID{3}}, {Absent: []imap.UID{4}}, {Compared: true}}
	for i, piece := range pieces {
		if scanned() != before {
			t.Fatalf("the comparison is recorded with %d pieces left to write", len(pieces)-i)
		}
		piece.AccountID, piece.FolderID, piece.UIDValidity, piece.Now = f.account, inbox, 7, f.now
		f.write(func(ctx context.Context, tx *sql.Tx) error {
			res, err := f.db.ApplyUIDDiff(ctx, tx, piece)
			total.Tombstoned += res.Tombstoned
			total.Deleted += res.Deleted
			return err
		})
	}
	if left := f.int(`SELECT count(*) FROM messages WHERE folder_id = ?`, inbox); total.Tombstoned != 2 || total.Deleted != 1 || left != 3 {
		t.Fatalf("written: %+v", total)
	}
	if scanned() == before {
		t.Fatal("the comparison was not recorded")
	}
}
