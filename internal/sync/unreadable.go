package sync

import (
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/emersion/go-imap/v2"

	"github.com/thehappieco/mailie/internal/provider"
	"github.com/thehappieco/mailie/internal/store"
)

// A message whose server describes it in a way this client cannot read
// (provider.ErrUnreadable) ends the connection each time it is asked for, and
// with it whatever was asked for beside it: new mail would never come in
// again, in a folder that holds one. So the messages of a FETCH that ended so
// are asked for again by halves, each time over a new connection, until one
// alone is left; and that one, once it ended a connection twice alone, is left
// out and never asked for again. Everything around it comes in.

const (
	// huntsAnHour is how many of these a mailbox is looked for in an hour at
	// no cost: a message or two of a mailbox are like this, and new mail waits
	// for them. A server this client reads badly throughout is another thing,
	// and must not be knocked at without a rest: the connections that end over
	// more of them count as any other failure does, and wait as long.
	huntsAnHour = 3
	huntsPer    = time.Hour
)

// errNarrowing is a connection that ended over a message that cannot be read,
// while it is being told from the ones beside it: no failure, but the way to
// it, and the next connection asks for less.
var errNarrowing = errors.New("sync: looking for a message that cannot be read")

// unreadable is what the engine knows of such messages, by mailbox. In memory,
// and longer than any one connection or worker: a daemon that starts again
// finds each of them again, in as many connections as the first time, and
// loses none it did read.
type unreadable struct {
	now func() time.Time

	mu        sync.Mutex
	mailboxes map[string]*unreadableIn
}

type unreadableIn struct {
	// freed is when each hunt that costs nothing was given that, in the last
	// hour.
	freed   []time.Time
	folders map[int64]*hunt
}

// hunt is one folder's: what is left to look among, and what was found.
type hunt struct {
	uidvalidity uint32
	// suspects are the messages of the last FETCH that could not be read, the
	// ones that have come in since taken out. At most half of the last one's
	// number are asked for together, and never beside a message that is no
	// suspect, so the rest of the folder goes on in whole batches.
	suspects map[imap.UID]bool
	half     int
	// alone is that the one left has ended a connection by itself once.
	alone bool
	// free is that the connections this hunt ends count as no failure
	// (huntsAnHour).
	free bool
	// compare is that a connection compares the folder soon after it opens,
	// until one has: what a comparison found missing, and could not read, no
	// search for new mail finds again.
	compare bool
	// skipped are the messages left out for good.
	skipped map[imap.UID]bool
}

func newUnreadable(now func() time.Time) *unreadable {
	return &unreadable{now: now, mailboxes: map[string]*unreadableIn{}}
}

// place is a folder as its UIDs mean something in it.
type place struct {
	accountID   string
	folderID    int64
	uidvalidity uint32
}

func (p *pass) placeOf(f store.Folder) place {
	return place{accountID: p.acct.ID, folderID: f.ID, uidvalidity: f.UIDValidity}
}

// inLocked is what is known of a folder, or nil. What was known of it under
// another UIDVALIDITY is about other messages.
func (u *unreadable) inLocked(at place) *hunt {
	mailbox := u.mailboxes[at.accountID]
	if mailbox == nil {
		return nil
	}
	h := mailbox.folders[at.folderID]
	if h == nil || h.uidvalidity != at.uidvalidity {
		return nil
	}
	return h
}

// batch is how many of n messages to ask for next, of which uid is the nth in
// the order they are wanted: size of them, or fewer where some of them are
// being told apart.
func (u *unreadable) batch(at place, size, n int, uid func(int) imap.UID) int {
	u.mu.Lock()
	defer u.mu.Unlock()
	most := min(size, n)
	h := u.inLocked(at)
	if h == nil || len(h.suspects) == 0 || most == 0 {
		return most
	}
	suspected := h.suspects[uid(0)]
	if suspected {
		most = min(most, h.half)
	}
	for i := 1; i < most; i++ {
		if h.suspects[uid(i)] != suspected {
			return i
		}
	}
	return most
}

// readable is uids without the ones that are left out.
func (u *unreadable) readable(at place, uids []imap.UID) []imap.UID {
	u.mu.Lock()
	defer u.mu.Unlock()
	h := u.inLocked(at)
	if h == nil || len(h.skipped) == 0 {
		return uids
	}
	return slices.DeleteFunc(slices.Clone(uids), func(uid imap.UID) bool { return h.skipped[uid] })
}

// read notes that uids came in, whatever was suspected of them.
func (u *unreadable) read(at place, uids []imap.UID) {
	u.mu.Lock()
	defer u.mu.Unlock()
	h := u.inLocked(at)
	if h == nil || len(h.suspects) == 0 {
		return
	}
	for _, uid := range uids {
		delete(h.suspects, uid)
	}
}

// failed notes that asking for uids ended the connection in an answer that
// cannot be read. It says whether that is no failure of the connection's
// (errNarrowing), and the message that is left out from now on, if it is one.
func (u *unreadable) failed(at place, uids []imap.UID) (free bool, skipped imap.UID) {
	u.mu.Lock()
	defer u.mu.Unlock()
	h := u.inLocked(at)
	if h == nil {
		mailbox := u.mailboxes[at.accountID]
		if mailbox == nil {
			mailbox = &unreadableIn{folders: map[int64]*hunt{}}
			u.mailboxes[at.accountID] = mailbox
		}
		h = &hunt{uidvalidity: at.uidvalidity, skipped: map[imap.UID]bool{}}
		mailbox.folders[at.folderID] = h
	}
	if slices.ContainsFunc(uids, func(uid imap.UID) bool { return !h.suspects[uid] }) {
		// Not among the ones looked at: another message, or the first one.
		h.alone, h.free = false, false
	}
	if !h.free {
		h.free = u.freeLocked(at.accountID)
	}
	h.compare = true
	if len(uids) == 1 && h.alone {
		h.skipped[uids[0]] = true
		h.suspects, h.alone = nil, false
		return h.free, uids[0]
	}
	h.suspects = make(map[imap.UID]bool, len(uids))
	for _, uid := range uids {
		h.suspects[uid] = true
	}
	h.half = max(len(uids)/2, 1)
	h.alone = len(uids) == 1
	return h.free, 0
}

// freeLocked reports whether one more hunt of a mailbox may cost nothing, which
// huntsAnHour in an hour may, and counts it if so.
func (u *unreadable) freeLocked(accountID string) bool {
	mailbox, now := u.mailboxes[accountID], u.now()
	mailbox.freed = slices.DeleteFunc(mailbox.freed, func(at time.Time) bool { return now.Sub(at) >= huntsPer })
	if len(mailbox.freed) >= huntsAnHour {
		return false
	}
	mailbox.freed = append(mailbox.freed, now)
	return true
}

// compareSoon reports whether a folder is to be compared soon. It is so for each
// connection until a comparison is done (compared): one that is dropped first
// owes it to the next.
func (u *unreadable) compareSoon(accountID string, folderID int64) bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	mailbox := u.mailboxes[accountID]
	return mailbox != nil && mailbox.folders[folderID] != nil && mailbox.folders[folderID].compare
}

// compared notes that a folder was compared, and what was missing came in.
func (u *unreadable) compared(accountID string, folderID int64) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if mailbox := u.mailboxes[accountID]; mailbox != nil && mailbox.folders[folderID] != nil {
		mailbox.folders[folderID].compare = false
	}
}

// sweep forgets every mailbox but the ones keep names.
func (u *unreadable) sweep(keep func(accountID string) bool) {
	u.mu.Lock()
	defer u.mu.Unlock()
	for id := range u.mailboxes {
		if !keep(id) {
			delete(u.mailboxes, id)
		}
	}
}

// asked is what a FETCH of uids came to, noted: err as it is, or, where it
// ended over a message that cannot be read and that counts as no failure,
// errNarrowing with it.
func (p *pass) asked(at place, uids []imap.UID, err error) error {
	if err == nil {
		p.m.unreadable.read(at, uids)
		return nil
	}
	if !errors.Is(err, provider.ErrUnreadable) {
		return err
	}
	free, skipped := p.m.unreadable.failed(at, uids)
	log := p.m.log.With("account", p.acct.ID, "folder", at.folderID)
	if skipped != 0 {
		log.Warn("a message cannot be read from its server and is left out of the index", "uid", uint32(skipped))
	} else {
		log.Info("the server's answer cannot be read; looking for the message it is about", "messages", len(uids), "counted", !free)
	}
	if free {
		return fmt.Errorf("%w: %w", errNarrowing, err)
	}
	return err
}
