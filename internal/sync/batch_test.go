package sync_test

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/thehappieco/mailie/internal/events"
	"github.com/thehappieco/mailie/internal/provider"
	"github.com/thehappieco/mailie/internal/provider/providertest"
	syncengine "github.com/thehappieco/mailie/internal/sync"
)

// mostParts is what one write transaction takes of them (heldParts).
const mostParts = 5000

// heavyMail is a message with as many parts as one keeps.
func heavyMail(key string, at time.Time) providertest.FakeMessage {
	m := mail(key, at)
	for i := range provider.MaxParts {
		m.Parts = append(m.Parts, provider.PartInfo{Path: []int{i + 1}, MIMEType: "text/plain", IsBody: i == 0})
	}
	return m
}

// writes watches how many parts each write of messages inserts: a folder's
// counters are written once by each.
func (h *harness) writes() func() []int {
	h.exec(`CREATE TABLE writes_seen(n INTEGER PRIMARY KEY, parts INTEGER)`)
	h.exec(`CREATE TRIGGER writes_seen AFTER UPDATE OF max_seen_uid ON folders
		BEGIN INSERT INTO writes_seen(parts) SELECT count(*) FROM parts; END`)
	return func() (out []int) {
		h.t.Helper()
		before := 0
		for n := range h.count(`SELECT count(*) FROM writes_seen`) {
			now := h.count(`SELECT parts FROM writes_seen WHERE n = ?`, n+1)
			if now > before {
				out = append(out, now-before)
			}
			before = now
		}
		return out
	}
}

func TestABatchOfHeavyMessagesIsWrittenInMoreThanOneTransaction(t *testing.T) {
	// Seven messages, as many parts in each as one keeps, asked for together:
	// all of them are indexed, with everything of theirs, and the writer is let
	// go of along the way.
	const messages = 7
	deliver := func(h *harness, at time.Time) {
		for i := range messages {
			h.box.Deliver("Receipts", heavyMail(fmt.Sprintf("m%d", i), at))
		}
	}
	for _, way := range []struct {
		name string
		run  func(h *harness)
		// said is how many of them are announced as new.
		said int
	}{
		{name: "the first sync", run: func(h *harness) {
			deliver(h, time.Now())
			h.start()
		}},
		{name: "new mail", said: messages, run: func(h *harness) {
			h.live()
			deliver(h, time.Now())
			h.triggered()
		}},
		{name: "a folder numbered again", run: func(h *harness) {
			h.live()
			h.box.Deliver("Receipts", mail("first", time.Now().Add(-100*time.Hour)))
			h.triggered()
			h.waitFor("the first message", 10*time.Second, func() bool { return h.indexed("Receipts") == 1 })
			// All of it at once, for a pass still under way, and dated from
			// before the last one: what came since is new, and announced.
			var changing sync.Mutex
			changing.Lock()
			h.box.OnCall(func(context.Context, providertest.Call) error {
				changing.Lock()
				defer changing.Unlock()
				return nil
			})
			h.box.Expunge("Receipts", 1)
			deliver(h, time.Now().Add(-time.Hour))
			h.box.ChangeUIDValidity("Receipts")
			changing.Unlock()
			h.triggered()
		}},
	} {
		t.Run(way.name, func(t *testing.T) {
			h := newHarness(t, setup{caps: providertest.GmailCaps()})
			h.box.CreateFolder("Receipts")
			writes := h.writes()
			way.run(h)
			h.waitFor("every message", time.Minute, func() bool {
				return h.count(`SELECT count(*) FROM messages m WHERE m.vanished_at = 0 AND m.stale = 0
					AND (SELECT count(*) FROM parts WHERE msg_id = m.id) = ?`, provider.MaxParts) == messages
			})
			if got := writes(); len(got) > messages || slices.Max(got) > mostParts {
				t.Errorf("each write inserted %v parts, want %d at the most", got, mostParts)
			}
			h.waitFor("the announcements", 10*time.Second, func() bool { return len(h.journaled(events.TypeMessageNew)) >= way.said })
			if n := len(h.journaled(events.TypeMessageNew)); n != way.said {
				t.Errorf("%d messages were announced, want %d", n, way.said)
			}
		})
	}
}

func TestAFirstSyncCutShortBetweenTwoWritesHasNoGapAndGoesOn(t *testing.T) {
	// Messages that fill more than two batches, one of which cannot be read, and
	// a connection lost every other time the server is asked at first: whatever
	// was written by then is every message from the cursor up, and nothing below
	// it.
	const messages, bad = 12, 4
	h := newHarness(t, setup{caps: providertest.GmailCaps()})
	h.box.CreateFolder("Receipts")
	for i := range messages {
		h.box.Deliver("Receipts", heavyMail(fmt.Sprintf("m%d", i), time.Now().Add(-time.Duration(messages-i)*time.Hour)))
	}
	whole := func() {
		held := h.count(`SELECT count(*) FROM messages`)
		cursor := h.count(`SELECT coalesce(max(backfill_cursor), 0) FROM folders WHERE name = 'Receipts'`)
		want := messages - cursor + 1
		if cursor <= bad {
			want--
		}
		if above := h.count(`SELECT count(*) FROM messages WHERE uid >= ?`, cursor); held > 0 && (above != held || held != want) {
			t.Errorf("%d messages are indexed, %d of them from the cursor (%d) up", held, above, cursor)
		}
	}
	asked := 0
	h.box.OnCall(func(_ context.Context, c providertest.Call) error {
		if c.Method != providertest.MethodFetchSummaries || c.Role != provider.RoleSync || c.Folder != "Receipts" {
			return nil
		}
		whole() //nolint:contextcheck // the harness reads the index on its own
		if asked++; asked%2 == 0 && asked <= 6 {
			return fmt.Errorf("%w: connection reset by peer", provider.ErrConnClosed)
		}
		if slices.Contains(uidsOf(t, c.Set), bad) {
			return fmt.Errorf("%w: in response-data: expected '('", provider.ErrUnreadable)
		}
		return nil
	})
	h.start()
	h.waitFor("every message that can be read", time.Minute, func() bool { return h.count(`SELECT count(*) FROM messages`) == messages-1 })
	h.waitFor("the end of the folder", time.Minute, func() bool {
		return h.count(`SELECT count(*) FROM folders WHERE name = 'Receipts' AND sync_state = 'live'`) == 1
	})
	if n := h.count(`SELECT count(*) FROM parts`); n != (messages-1)*provider.MaxParts {
		t.Errorf("%d parts are indexed, want %d", n, (messages-1)*provider.MaxParts)
	}
}

func TestAnOrdinaryFolderIsReadInWholeBatches(t *testing.T) {
	const messages = 450
	h := newHarness(t, setup{caps: providertest.GmailCaps(), opts: syncengine.Options{BatchSize: 200}})
	h.box.CreateFolder("Receipts")
	for i := range messages {
		h.box.Deliver("Receipts", mail(fmt.Sprintf("m%d", i), time.Now().Add(-time.Duration(messages-i)*time.Minute)))
	}
	a := badAnswers(t, h)
	h.start()
	h.waitLive()
	h.waitFor("the whole folder", 20*time.Second, func() bool { return h.indexed("Receipts") == messages })
	a.mu.Lock()
	defer a.mu.Unlock()
	if want := []int{200, 200, 50}; !slices.Equal(sizes(a.asked), want) {
		t.Errorf("the server was asked for %v messages, want %v", sizes(a.asked), want)
	}
}

func TestAFolderOfHeavyMessagesIsNotDescribedOverAndOver(t *testing.T) {
	// How many go together is found out once, and not again by every slice of the
	// first sync, each by having all there is described to keep five.
	const messages = 60
	h := newHarness(t, setup{caps: providertest.GmailCaps(), opts: syncengine.Options{BatchSize: 200, BackfillSlice: 1}})
	h.box.CreateFolder("Receipts")
	for i := range messages {
		h.box.Deliver("Receipts", heavyMail(fmt.Sprintf("m%d", i), time.Now().Add(-time.Duration(messages-i)*time.Hour)))
	}
	a := badAnswers(t, h)
	h.start()
	h.waitFor("every message", time.Minute, func() bool { return h.count(`SELECT count(*) FROM messages`) == messages })
	a.mu.Lock()
	defer a.mu.Unlock()
	described := 0
	for _, n := range sizes(a.asked) {
		described += n
	}
	if described > 3*messages {
		t.Errorf("%d messages were described for %d: %v", described, messages, sizes(a.asked))
	}
}
