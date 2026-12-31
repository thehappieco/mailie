package sync

import (
	"math/rand/v2"
	"slices"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"

	"github.com/thehappieco/mailie/internal/provider"
	"github.com/thehappieco/mailie/internal/store/storetest"
)

// The hunt for a message that cannot be read, without a server: what is asked
// for next, and what is left out.

// asksFor asks for uids in order as a pass does, over one connection after
// another, of a server whose answer about any of bad cannot be read, until
// nothing is left to ask. It answers every set asked for, in order, and how
// many of them ended a connection.
func (u *unreadable) asksFor(t *testing.T, at place, size int, uids []imap.UID, bad map[imap.UID]bool) (asked [][]imap.UID, read []imap.UID, ended int) {
	t.Helper()
	left := slices.Clone(uids)
	for connection := 0; ; connection++ {
		if connection > 20*(len(bad)+1) {
			t.Fatalf("still looking after %d connections", connection)
		}
		left = u.readable(at, left)
		again := false
		for rest := left; len(rest) > 0; {
			n := u.batch(at, size, len(rest), func(i int) imap.UID { return rest[i] })
			if n < 1 || n > size {
				t.Fatalf("%d of %d messages asked for", n, len(rest))
			}
			batch := rest[:n]
			rest = rest[n:]
			asked = append(asked, batch)
			if slices.ContainsFunc(batch, func(uid imap.UID) bool { return bad[uid] }) {
				u.failed(at, batch)
				ended++
				again = true
				break
			}
			u.read(at, batch)
			read = append(read, batch...)
			left = slices.DeleteFunc(slices.Clone(left), func(uid imap.UID) bool { return slices.Contains(batch, uid) })
		}
		if !again {
			return asked, read, ended
		}
	}
}

func upTo(n int) []imap.UID {
	uids := make([]imap.UID, n)
	for i := range uids {
		uids[i] = imap.UID(i + 1) //nolint:gosec // G115: a small count
	}
	return uids
}

func TestEveryReadableMessageIsReadAndOnlyTheOthersAreLeftOut(t *testing.T) {
	at := place{accountID: "acc", folderID: 1, uidvalidity: 7}
	r := rand.New(rand.NewPCG(1, 2)) //nolint:gosec // G404: a test's own choices, the same every time
	for round := range 200 {
		uids, bad := upTo(1+r.IntN(500)), map[imap.UID]bool{}
		for range r.IntN(4) {
			bad[uids[r.IntN(len(uids))]] = true
		}
		if round%2 == 1 {
			slices.Reverse(uids) // the first sync asks for the newest first
		}
		u := newUnreadable(time.Now)
		asked, read, ended := u.asksFor(t, at, 200, uids, bad)
		slices.Sort(read)
		want := slices.DeleteFunc(slices.Clone(uids), func(uid imap.UID) bool { return bad[uid] })
		slices.Sort(want)
		if !slices.Equal(read, want) {
			t.Fatalf("round %d: read %d messages, want %d", round, len(read), len(want))
		}
		// 200, 100, 50, 25, 12, 6, 3, 1 and the one again.
		if ended > 9*len(bad) {
			t.Errorf("round %d: %d connections ended for %d messages", round, ended, len(bad))
		}
		for uid := range bad {
			alone := 0
			for _, batch := range asked {
				if len(batch) == 1 && batch[0] == uid {
					alone++
				}
			}
			if alone != 2 {
				t.Errorf("round %d: %d was asked for alone %d times, want twice", round, uid, alone)
			}
		}
		// And not once more.
		asked, _, ended = u.asksFor(t, at, 200, uids, bad)
		if ended != 0 {
			t.Errorf("round %d: a message that is left out was asked for again: %d of %d", round, ended, len(asked))
		}
	}
}

func TestOnlyTheMessagesBesideOneThatCannotBeReadAreAskedForInParts(t *testing.T) {
	at := place{accountID: "acc", folderID: 1, uidvalidity: 7}
	u := newUnreadable(time.Now)
	asked, _, _ := u.asksFor(t, at, 200, upTo(1000), map[imap.UID]bool{450: true})
	var sizes []int
	for _, batch := range asked {
		if !slices.Contains(batch, 450) && len(batch) != 200 && (batch[0] < 401 || batch[len(batch)-1] > 600) && batch[len(batch)-1] != 1000 {
			t.Errorf("%d to %d were asked for in parts", batch[0], batch[len(batch)-1])
		}
		sizes = append(sizes, len(batch))
	}
	if len(sizes) > 5+9+9 {
		t.Errorf("%d FETCHes for 1000 messages: %v", len(sizes), sizes)
	}
}

func TestAMailboxLooksForThreeUnreadableMessagesAnHourForFree(t *testing.T) {
	now := time.Date(2026, 12, 30, 9, 0, 0, 0, time.UTC)
	u := newUnreadable(func() time.Time { return now })
	at := func(account string, folder int64) place {
		return place{accountID: account, folderID: folder, uidvalidity: 7}
	}
	// hunt loses one message, in the two connections it takes when it comes
	// alone, and says whether each was free.
	hunt := func(at place, uid imap.UID) (free [2]bool) {
		t.Helper()
		var skipped imap.UID
		free[0], skipped = u.failed(at, []imap.UID{uid})
		if skipped != 0 {
			t.Fatalf("%d was left out the first time", uid)
		}
		if free[1], skipped = u.failed(at, []imap.UID{uid}); skipped != uid {
			t.Fatalf("%d is left out, want %d", skipped, uid)
		}
		return free
	}
	free, counted := [2]bool{true, true}, [2]bool{}
	for uid := imap.UID(1); uid <= 3; uid++ {
		// In whichever folder: the server is one.
		if got := hunt(at("acc", int64(uid)), uid); got != free {
			t.Errorf("the message %d of the hour: free %v", uid, got)
		}
		now = now.Add(10 * time.Minute)
	}
	if got := hunt(at("acc", 1), 4); got != counted {
		t.Errorf("the fourth of the hour: free %v", got)
	}
	if got := hunt(at("another", 1), 4); got != free {
		t.Errorf("another mailbox's first: free %v", got)
	}
	// An hour after the first one there is room for one more, and no more.
	now = now.Add(30 * time.Minute)
	if got := hunt(at("acc", 1), 5); got != free {
		t.Errorf("an hour after the first: free %v", got)
	}
	if got := hunt(at("acc", 1), 6); got != counted {
		t.Errorf("and the next: free %v", got)
	}
	// One that is being looked for when there is room again costs nothing
	// from then on.
	if free, _ := u.failed(at("acc", 1), []imap.UID{7, 8}); free {
		t.Error("the hour has room for one more than it had")
	}
	now = now.Add(10 * time.Minute)
	if free, _ := u.failed(at("acc", 1), []imap.UID{7}); !free {
		t.Error("a hunt goes on costing once the hour has room for it")
	}
}

func TestAMessageThatCameInOnceIsNotLeftOut(t *testing.T) {
	at := place{accountID: "acc", folderID: 1, uidvalidity: 7}
	u := newUnreadable(time.Now)
	for range 5 {
		// Badly answered alone, and well the next time: never twice in a row.
		if _, skipped := u.failed(at, []imap.UID{9}); skipped != 0 {
			t.Fatalf("%d is left out", skipped)
		}
		u.read(at, []imap.UID{9})
	}
	if got := u.readable(at, []imap.UID{8, 9}); len(got) != 2 {
		t.Errorf("only %v are asked for", got)
	}
}

func TestWhatIsLeftOutIsOfOneUIDVALIDITYAndOfOneMailbox(t *testing.T) {
	at := place{accountID: "acc", folderID: 1, uidvalidity: 7}
	u := newUnreadable(time.Now)
	u.failed(at, []imap.UID{9})
	u.failed(at, []imap.UID{9})
	left := func(at place) int { return 1 - len(u.readable(at, []imap.UID{9})) }
	if left(at) != 1 {
		t.Fatal("nothing is left out")
	}
	for _, other := range []place{{"acc", 1, 8}, {"acc", 2, 7}, {"another", 1, 7}} {
		if left(other) != 0 {
			t.Errorf("another message is left out in %+v", other)
		}
	}
	u.sweep(func(id string) bool { return id == "acc" })
	if left(at) != 1 {
		t.Error("a mailbox that syncs was forgotten")
	}
}

func TestWhatIsLeftOutGoesWithTheMailboxThatStopsSyncing(t *testing.T) {
	// Of one that is removed, or whose sync was turned off: its ids are not
	// kept in a list that only grows.
	m := New(Deps{Store: storetest.New(t)}, Options{})
	m.unreadable.failed(place{accountID: "gone", folderID: 1, uidvalidity: 7}, []imap.UID{9})
	m.reconcileAll(t.Context())
	if len(m.unreadable.mailboxes) != 0 {
		t.Error("a mailbox that syncs no more was kept")
	}
}

func TestAMailboxFullOfMessagesThatCannotBeReadIsAskedForNowAndThen(t *testing.T) {
	// A thousand of them, and nothing else: with the waits the worker takes
	// for each connection, what is asked of its server in a day.
	now := time.Date(2026, 12, 30, 9, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	w := &worker{m: &Manager{opts: Options{Now: clock}.withDefaults()}}
	u, at := newUnreadable(clock), place{accountID: "acc", folderID: 1, uidvalidity: 7}
	left := upTo(1000)
	hours := make([]int, 24)
	for start := now; now.Sub(start) < 24*time.Hour; {
		hours[int(now.Sub(start).Hours())]++
		n := u.batch(at, w.m.opts.BatchSize, len(left), func(i int) imap.UID { return left[i] })
		w.began = now
		if free, _ := u.failed(at, left[:n]); free {
			now = now.Add(w.m.opts.BackoffBase)
		} else {
			w.forgive()
			now = now.Add(w.retryDelay(provider.ErrUnreadable))
		}
		left = u.readable(at, left)
	}
	t.Logf("connections an hour: %v, and %d of 1000 messages left out", hours, 1000-len(left))
	if most := slices.Max(hours); most > 60 {
		t.Errorf("%d connections in an hour: %v", most, hours)
	}
}

func TestAServerThatEndsEveryConnectionIsTriedLessAndLess(t *testing.T) {
	// The longest wait is longer than what ends a count of failures: it is no
	// connection that held. One that served for minutes before it ended is.
	now := time.Date(2026, 12, 30, 9, 0, 0, 0, time.UTC)
	w := &worker{m: &Manager{opts: Options{Now: func() time.Time { return now }}.withDefaults()}}
	connection := func(lasted time.Duration) (wait time.Duration) {
		w.began = now
		now = now.Add(lasted)
		w.forgive()
		wait = w.retryDelay(provider.ErrConnClosed)
		now = now.Add(wait)
		return wait
	}
	soon := 2 * w.m.opts.BackoffBase
	var waits []time.Duration
	for range 40 {
		waits = append(waits, connection(time.Minute))
	}
	for i, wait := range waits[stubbornFailures:] {
		if wait != w.m.opts.LongBackoff {
			t.Fatalf("after %d failures it waits %s: %v", stubbornFailures+i, wait, waits)
		}
	}
	if wait := connection(w.m.opts.BackoffReset + time.Second); wait > soon {
		t.Errorf("after a connection that held it waits %s", wait)
	}

	// Hours of refusals, and then a server that ends each connection after some
	// minutes: within a few of them it is met again at once.
	for _, lasts := range []time.Duration{paysBack, 5 * time.Minute} {
		for range 40 {
			connection(0)
		}
		waits = nil
		for range 40 {
			waits = append(waits, connection(lasts))
		}
		if slices.Max(waits[25:]) > soon {
			t.Errorf("a server that serves for %s is met again after %v", lasts, waits)
		}
	}
}
