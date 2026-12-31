package sync_test

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"

	"github.com/thehappieco/mailie/internal/provider"
	"github.com/thehappieco/mailie/internal/provider/providertest"
	syncengine "github.com/thehappieco/mailie/internal/sync"
)

// mostRows is what one write transaction of a listing changes (writtenAtOnce).
const mostRows = 250

// folderOf delivers n messages to Receipts, and has them indexed.
func folderOf(h *harness, n int) (uids []imap.UID) {
	h.t.Helper()
	h.box.CreateFolder("Receipts")
	for i := range n {
		uids = append(uids, h.box.Deliver("Receipts", mail(fmt.Sprintf("m%d", i), time.Now().Add(-time.Hour))))
	}
	h.live()
	h.settled()
	h.waitFor("every message", 10*time.Second, func() bool { return h.indexed("Receipts") == n })
	return uids
}

// refusing has the database refuse a write to one message of Receipts, which
// takes back the transaction it is part of and nothing else.
func (h *harness) refusing(column string, uid imap.UID) {
	h.t.Helper()
	h.exec(fmt.Sprintf(`CREATE TRIGGER refused BEFORE UPDATE OF %s ON messages WHEN NEW.uid = %d AND NEW.folder_id = %d
		BEGIN SELECT RAISE(ABORT, 'refused'); END`, column, uint32(uid), h.folderID("Receipts")))
}

// failed reports whether the last pass of Receipts did.
func (h *harness) failed() bool {
	return h.count(`SELECT count(*) FROM folders WHERE name = 'Receipts' AND sync_state = 'error'`) == 1
}

func TestALongListingIsWrittenAFewRowsAtATime(t *testing.T) {
	// There is one writer, and a server says of every message of a folder that
	// it changed, or that it is gone, whenever it likes. The write of the last
	// message is refused here, which takes back what was written with it: no
	// more than a transaction holds.
	const messages = 2*mostRows + 20
	for _, tc := range []struct {
		name string
		caps provider.Caps
		kind provider.Kind
		// change has every message change on the server, and column is where
		// the index says so.
		change  func(h *harness, uids []imap.UID)
		column  string
		written string
	}{
		{
			name: "flags the server says changed", caps: providertest.GmailCaps(), kind: provider.KindGmail,
			change: func(h *harness, uids []imap.UID) {
				for _, uid := range uids {
					h.box.SetFlags("Receipts", uid, imap.FlagSeen)
				}
			},
			column: "flags_json", written: "seen = 1",
		},
		{
			name: "flags read a window at a time", caps: providertest.ExchangeCaps(), kind: provider.KindMicrosoft,
			change: func(h *harness, uids []imap.UID) {
				for _, uid := range uids {
					h.box.SetFlags("Receipts", uid, imap.FlagSeen)
				}
			},
			column: "flags_json", written: "seen = 1",
		},
		{
			name: "messages that are gone", caps: providertest.GmailCaps(), kind: provider.KindGmail,
			change: func(h *harness, uids []imap.UID) { h.box.Expunge("Receipts", uids...) },
			column: "vanished_at", written: "vanished_at <> 0",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, setup{caps: tc.caps, kind: tc.kind, opts: syncengine.Options{OtherDiffInterval: 200 * time.Millisecond}})
			uids := folderOf(h, messages)
			h.refusing(tc.column, uids[messages-1])
			tc.change(h, uids)
			h.triggered()
			h.waitFor("the refused write", 10*time.Second, h.failed)
			written := h.count(`SELECT count(*) FROM messages WHERE folder_id = ? AND `+tc.written, h.folderID("Receipts"))
			if written < messages-mostRows || written == messages {
				t.Errorf("%d messages of %d were written before the one that was refused, want at least %d", written, messages, messages-mostRows)
			}
		})
	}
}

// longListing is a mailbox whose server goes on listing flags for longer than
// what it holds: after every update it says, told hears how many it said.
type longListing struct {
	provider.Mailbox
	times int
	told  func(said int)
}

type longListingSession struct {
	provider.Session
	box *longListing
}

func (m *longListing) Open(ctx context.Context, role provider.Role) (provider.Session, error) {
	s, err := m.Mailbox.Open(ctx, role)
	if err != nil {
		return nil, err
	}
	return &longListingSession{Session: s, box: m}, nil
}

func (s *longListingSession) EachFlags(ctx context.Context, set imap.UIDSet, since uint64, fn func(provider.FlagUpdate) error) error {
	said := 0
	for range s.box.times {
		err := s.Session.EachFlags(ctx, set, since, func(u provider.FlagUpdate) error {
			err := fn(u)
			said++
			s.box.told(said)
			return err
		})
		if err != nil {
			return err
		}
	}
	return nil
}

func TestAListingIsWrittenWhileItIsRead(t *testing.T) {
	// A server that lists for as long as it likes has none of it held: what it
	// said a thousand messages ago is in the index already.
	const messages = 600
	box := &longListing{times: 3}
	h := newHarness(t, setup{caps: providertest.GmailCaps(), mailbox: box})
	box.Mailbox = h.box
	var listed, behind atomic.Int64
	box.told = func(said int) {
		if said != 2*messages+1 {
			return
		}
		listed.Add(1)
		behind.Store(int64(messages - h.count(`SELECT count(*) FROM messages WHERE seen = 1`)))
	}
	uids := folderOf(h, messages)
	listed.Store(0)
	for _, uid := range uids {
		h.box.SetFlags("Receipts", uid, imap.FlagSeen)
	}
	h.triggered()
	h.waitFor("the listing", 10*time.Second, func() bool { return listed.Load() > 0 })
	if n := behind.Load(); n != 0 {
		t.Errorf("%d messages of the first thousand were not written while the rest of the listing came", n)
	}
	h.waitFor("the end of it", 10*time.Second, func() bool {
		return h.count(`SELECT count(*) FROM messages WHERE seen = 1`) == messages
	})
}

func TestAComparisonCutShortDoesNotCountTwice(t *testing.T) {
	// What a comparison found gone is hidden, and deleted by one that finds it
	// gone again some time later. One that fails halfway is made again soon, and
	// that is no second time yet.
	const messages = mostRows + 20
	h := newHarness(t, setup{caps: providertest.GmailCaps(), opts: syncengine.Options{
		OtherDiffInterval: 200 * time.Millisecond, FolderRetry: 50 * time.Millisecond, OtherInterval: 20 * time.Millisecond,
	}})
	uids := folderOf(h, messages)
	h.refusing("vanished_at", uids[messages-1])
	h.box.Expunge("Receipts", uids...)
	h.waitFor("the refused write", 10*time.Second, h.failed)
	time.Sleep(500 * time.Millisecond) // time for a comparison that did not wait
	if held := h.count(`SELECT count(*) FROM messages WHERE folder_id = ?`, h.folderID("Receipts")); held != messages {
		t.Errorf("%d messages of %d are still held a moment after a comparison that failed", held, messages)
	}
}
