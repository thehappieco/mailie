package sync_test

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"

	"github.com/thehappieco/mailie/internal/events"
	"github.com/thehappieco/mailie/internal/provider"
	imapprovider "github.com/thehappieco/mailie/internal/provider/imap"
	"github.com/thehappieco/mailie/internal/provider/providertest"
	"github.com/thehappieco/mailie/internal/store"
	syncengine "github.com/thehappieco/mailie/internal/sync"
)

// fetched is one FETCH of summaries the server was sent.
type fetched struct {
	folder     string
	uids       []imap.UID
	connection int // the sync connection it came over, from 1
	unreadable bool
}

// answers is a server whose description of some messages cannot be read, and
// what it was asked for.
type answers struct {
	t   *testing.T
	h   *harness
	mu  sync.Mutex
	bad map[string][]imap.UID
	// end is what a FETCH that asks for one of them ends as.
	end error
	// passes, when set, is how many of those there are before every answer is
	// well again.
	passes int
	asked  []fetched
}

func badAnswers(t *testing.T, h *harness) *answers {
	a := &answers{t: t, h: h, bad: map[string][]imap.UID{},
		end: fmt.Errorf("%w: in response-data: expected '('", provider.ErrUnreadable)}
	h.box.OnCall(func(_ context.Context, c providertest.Call) error {
		if c.Method != providertest.MethodFetchSummaries || c.Role != provider.RoleSync {
			return nil
		}
		f := fetched{folder: c.Folder, uids: uidsOf(t, c.Set), connection: h.box.Opens(provider.RoleSync)}
		a.mu.Lock()
		defer a.mu.Unlock()
		f.unreadable = slices.ContainsFunc(a.bad[c.Folder], func(uid imap.UID) bool { return slices.Contains(f.uids, uid) })
		a.asked = append(a.asked, f)
		if f.unreadable {
			if a.passes--; a.passes == 0 {
				a.bad = map[string][]imap.UID{}
			}
			return a.end
		}
		return nil
	})
	return a
}

// about makes the answers about uids of a folder ones that cannot be read; none
// makes them all well again.
func (a *answers) about(folder string, uids ...imap.UID) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.bad[folder] = uids
}

// broken are the FETCHes that ended a connection.
func (a *answers) broken() []fetched {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.DeleteFunc(slices.Clone(a.asked), func(f fetched) bool { return !f.unreadable })
}

func sizes(of []fetched) (out []int) {
	for _, f := range of {
		out = append(out, len(f.uids))
	}
	return out
}

// failuresRecorded counts every failure written on an account from now on,
// also one that a good pass clears a moment later.
func (h *harness) failuresRecorded() func() int {
	h.exec(`CREATE TABLE failures_seen(at INTEGER)`)
	h.exec(`CREATE TRIGGER failures_seen AFTER UPDATE OF consecutive_failures ON accounts
		WHEN NEW.consecutive_failures > 0 BEGIN INSERT INTO failures_seen VALUES (unixepoch()); END`)
	return func() int { return h.count(`SELECT count(*) FROM failures_seen`) }
}

// lines counts the lines of the engine's log that say what.
func lines(logs *logText, what string) int { return strings.Count(logs.String(), what) }

func (h *harness) indexed(folder string) int {
	return h.count(`SELECT count(*) FROM messages WHERE folder_id = ? AND vanished_at = 0 AND stale = 0`, h.folderID(folder))
}

func (h *harness) triggered() {
	h.t.Helper()
	if err := h.engine.Trigger(context.Background(), h.account); err != nil {
		h.t.Fatal(err)
	}
}

func TestOneUnreadableMessageIsSkippedAndNeverAskedAgain(t *testing.T) {
	// Sixteen messages, one of them the server describes in a way nobody can
	// read: however they come to be asked for, the other fifteen are indexed.
	const messages, bad = 16, imap.UID(11)
	// Each way delivers them to Receipts and has them asked for.
	deliver := func(h *harness) {
		for i := range messages {
			h.box.Deliver("Receipts", mail(fmt.Sprintf("m%d", i), time.Now().Add(-time.Duration(messages-i)*time.Hour)))
		}
	}
	for _, way := range []struct {
		name string
		caps provider.Caps
		kind provider.Kind
		run  func(h *harness, a *answers)
	}{
		{name: "the first sync", caps: providertest.GmailCaps(), run: func(h *harness, a *answers) {
			deliver(h)
			a.about("Receipts", bad)
			h.start()
			h.waitLive()
			h.waitProgressDone()
		}},
		{name: "new mail", caps: providertest.GmailCaps(), run: func(h *harness, a *answers) {
			a.about("Receipts", bad)
			h.live()
			deliver(h)
			h.triggered()
		}},
		{name: "new mail, polled", caps: providertest.ExchangeCaps(), kind: provider.KindMicrosoft, run: func(h *harness, a *answers) {
			a.about("Receipts", bad)
			h.live()
			deliver(h)
			h.triggered()
		}},
		{name: "a comparison", caps: providertest.GmailCaps(), run: func(h *harness, a *answers) {
			// Indexed, and lost since: only comparing the folder says so.
			deliver(h)
			h.box.Deliver("Receipts", mail("last", time.Now().Add(-time.Hour)))
			h.live()
			h.exec(`DELETE FROM messages WHERE uid <= ?`, messages)
			a.about("Receipts", bad)
			h.box.Expunge("Receipts", messages+1)
			h.triggered()
		}},
		{name: "flags of what the index lacks", caps: providertest.GmailCaps(), run: func(h *harness, a *answers) {
			// Said once, and nothing of the folder's counters moves: only the
			// comparison that follows has the rest of them asked for.
			deliver(h)
			h.box.Deliver("Receipts", mail("last", time.Now().Add(-time.Hour)))
			h.live()
			h.exec(`DELETE FROM messages WHERE uid <= ?`, messages)
			a.about("Receipts", bad)
			for uid := range imap.UID(messages) {
				h.box.SetFlags("Receipts", uid+1, imap.FlagSeen)
			}
			h.box.KillSessions(provider.RoleSync)
			h.waitFor("the index to miss one alone", 10*time.Second, func() bool { return h.indexed("Receipts") == messages })
			h.exec(`DELETE FROM messages WHERE uid = ?`, messages+1)
			h.box.Expunge("Receipts", messages+1)
		}},
		{name: "a resync", caps: providertest.ExchangeCaps(), kind: provider.KindMicrosoft, run: func(h *harness, a *answers) {
			deliver(h)
			h.live()
			a.about("Receipts", bad)
			h.box.ChangeUIDValidity("Receipts")
			h.triggered()
			h.waitFor("the resync to end", 10*time.Second, func() bool {
				return h.count(`SELECT count(*) FROM folders WHERE name = 'Receipts' AND sync_state = 'live'
					AND uidvalidity <> 0`) == 1 && h.count(`SELECT count(*) FROM messages WHERE stale = 1`) == 0
			})
		}},
	} {
		t.Run(way.name, func(t *testing.T) {
			h := newHarness(t, setup{caps: way.caps, kind: way.kind,
				opts: syncengine.Options{BatchSize: messages, ConfirmDiffDelay: 50 * time.Millisecond,
					// The accounts that sync are looked at all along, and this
					// one is among them: nothing of it is forgotten.
					EligibilityInterval: 20 * time.Millisecond}})
			h.box.CreateFolder("Receipts")
			a := badAnswers(t, h)
			way.run(h, a)
			h.waitFor("the readable messages, and them alone", 10*time.Second, func() bool {
				broken := a.broken()
				return h.indexed("Receipts") >= messages-1 && len(broken) > 0 &&
					h.count(`SELECT count(*) FROM messages WHERE uid = ?`, bad) == 0
			})
			broken := a.broken()
			if want := []int{16, 8, 4, 2, 1, 1}; !slices.Equal(sizes(broken), want) {
				t.Errorf("asked for %v messages with it, want %v", sizes(broken), want)
			}

			// And it is over: more mail, more passes, another connection and
			// a comparison ask for it no more, and find the rest.
			h.box.Deliver("Receipts", mail("later", time.Now()))
			h.triggered()
			h.waitFor("the next message, and the end of its pass", 10*time.Second, func() bool {
				// The pass that found it says how many the folder has; one cut
				// off before that would take the message expunged below for the
				// one that came.
				state, _ := h.box.Folder("Receipts")
				return h.indexed("Receipts") == messages &&
					h.count(`SELECT server_count FROM folders WHERE name = 'Receipts'`) == len(state.UIDs)
			})
			opened := h.box.Opens(provider.RoleSync)
			h.box.KillSessions(provider.RoleSync)
			h.waitFor("another connection", 10*time.Second, func() bool { return h.box.Opens(provider.RoleSync) > opened })
			h.box.Expunge("Receipts", 1)
			h.triggered()
			h.waitFor("the two comparisons that delete a row", 10*time.Second, func() bool {
				return h.count(`SELECT count(*) FROM messages WHERE folder_id = ? AND uid = 1`, h.folderID("Receipts")) == 0
			})
			if n := h.indexed("Receipts"); n != messages-1 {
				t.Errorf("%d messages indexed in the end, want %d", n, messages-1)
			}
			if again := a.broken(); len(again) != len(broken) {
				t.Errorf("it was asked for again: %v", again[len(broken):])
			}
		})
	}
}

func TestAComparisonThatEndedOverAnUnreadableMessageDeletesNoRowSooner(t *testing.T) {
	// It found a row gone and other messages missing, and the connection ended
	// over one of those. The next connection is there a moment later, and the
	// row still has the time a message that moved to another UID needs to
	// claim it.
	h := newHarness(t, setup{caps: providertest.GmailCaps()}) // an hour between the two
	h.box.CreateFolder("Receipts")
	for i := range 10 {
		h.box.Deliver("Receipts", mail(fmt.Sprintf("m%d", i), time.Now().Add(-time.Duration(10-i)*time.Hour)))
	}
	a := badAnswers(t, h)
	h.live()
	h.exec(`DELETE FROM messages WHERE uid BETWEEN 3 AND 5`)
	a.about("Receipts", 4)
	h.box.Expunge("Receipts", 1)
	h.triggered()
	h.waitFor("the comparison to end the connection", 10*time.Second, func() bool { return len(a.broken()) == 1 })
	h.box.Deliver("Receipts", mail("later", time.Now()))
	h.waitFor("the next connection's pass", 10*time.Second, func() bool {
		return h.count(`SELECT count(*) FROM messages WHERE uid = 11`) == 1
	})
	h.box.Deliver("Receipts", mail("latest", time.Now()))
	h.triggered()
	h.waitFor("another", 10*time.Second, func() bool { return h.count(`SELECT count(*) FROM messages WHERE uid = 12`) == 1 })
	if n := h.count(`SELECT count(*) FROM messages WHERE uid = 1 AND vanished_at <> 0`); n != 1 {
		t.Error("the row was deleted by a comparison a moment after the one that missed it")
	}
	if n := len(a.broken()); n != 1 {
		t.Errorf("%d comparisons ended a connection, want the one", n)
	}
}

func TestAComparisonOwedAfterAnUnreadableMessageOutlivesTheNextConnection(t *testing.T) {
	// A comparison found four messages missing, and the connection ended over
	// one of them. The next one is dropped before it is time to compare again,
	// as any connection may be: the other three still come in then, and not at
	// the comparison of an hour later.
	h := newHarness(t, setup{caps: providertest.GmailCaps(), opts: syncengine.Options{ConfirmDiffDelay: time.Second}})
	h.box.CreateFolder("Receipts")
	for i := range 10 {
		h.box.Deliver("Receipts", mail(fmt.Sprintf("m%d", i), time.Now().Add(-time.Duration(10-i)*time.Hour)))
	}
	a := badAnswers(t, h)
	h.live()
	h.exec(`DELETE FROM messages WHERE uid BETWEEN 3 AND 6`)
	a.about("Receipts", 4)
	h.box.Expunge("Receipts", 10)
	h.triggered()
	h.waitFor("the comparison to end the connection", 10*time.Second, func() bool { return len(a.broken()) >= 1 })
	for i := range 2 {
		// A pass of the next connection's, and then its end.
		h.box.Deliver("Receipts", mail(fmt.Sprintf("later%d", i), time.Now()))
		h.triggered()
		h.waitFor("the next connection's pass", 10*time.Second, func() bool {
			return h.count(`SELECT count(*) FROM messages WHERE uid = ?`, 11+i) == 1
		})
		opened := h.box.Opens(provider.RoleSync)
		h.box.KillSessions(provider.RoleSync)
		h.waitFor("another connection", 10*time.Second, func() bool { return h.box.Opens(provider.RoleSync) > opened })
	}
	h.waitFor("the readable ones among the missing", 15*time.Second, func() bool {
		return h.count(`SELECT count(*) FROM messages WHERE uid BETWEEN 3 AND 6`) == 3
	})
}

func TestTheHalvingGoesOnOverNewConnections(t *testing.T) {
	// Half as many each time, never twice over one connection, and the mail
	// around the one that cannot be read still in whole batches.
	h := newHarness(t, setup{caps: providertest.GmailCaps(), opts: syncengine.Options{BatchSize: 50}})
	for i := range 200 {
		h.box.Deliver("INBOX", mail(fmt.Sprintf("m%d", i), time.Now().Add(-time.Duration(200-i)*time.Minute)))
	}
	a := badAnswers(t, h)
	a.about("INBOX", 77)
	h.start()
	h.waitLive()
	if n := h.messages(); n != 199 {
		t.Errorf("%d messages indexed, want 199", n)
	}
	broken := a.broken()
	if want := []int{50, 25, 12, 6, 3, 1, 1}; !slices.Equal(sizes(broken), want) {
		t.Errorf("asked for %v messages with it, want %v", sizes(broken), want)
	}
	for i := 1; i < len(broken); i++ {
		if broken[i].connection <= broken[i-1].connection {
			t.Errorf("asked twice over connection %d", broken[i].connection)
		}
	}
	// Newest first: 200 to 51 in batches of 50, the third of which holds it;
	// and the last batch is of what is left.
	for _, f := range a.asked {
		beside := slices.ContainsFunc(f.uids, func(uid imap.UID) bool { return uid > 50 && uid <= 100 })
		if !beside && len(f.uids) != 50 && !slices.Contains(f.uids, 1) {
			t.Errorf("%d were asked for in a batch of %d", f.uids, len(f.uids))
		}
	}
}

func TestTheHalvingRaisesNoBackoff(t *testing.T) {
	logs := &logText{}
	h := newHarness(t, setup{caps: providertest.GmailCaps(),
		opts: syncengine.Options{BatchSize: 32}, log: slog.New(slog.NewTextHandler(logs, nil))})
	recorded := h.failuresRecorded()
	for i := range 32 {
		h.box.Deliver("INBOX", mail(fmt.Sprintf("m%d", i), time.Now().Add(-time.Duration(32-i)*time.Hour)))
	}
	a := badAnswers(t, h)
	a.about("INBOX", 1) // the last the first sync asks for
	h.start()
	h.waitLive()
	if n := h.messages(); n != 31 {
		t.Errorf("%d messages indexed, want 31", n)
	}
	if n := len(a.broken()); n != 7 {
		t.Errorf("%d connections ended, want 7", n)
	}
	if n := recorded(); n != 0 {
		t.Errorf("%d failures were recorded on the mailbox", n)
	}
	if n := lines(logs, "account sync failed"); n != 0 {
		t.Errorf("%d failures were logged as the mailbox's", n)
	}
	// What fails after it is the first failure, not the eighth.
	h.box.KillSessionsWith(fmt.Errorf("%w: read timeout", provider.ErrConnClosed), provider.RoleSync)
	h.waitFor("a failure of its own", 10*time.Second, func() bool { return lines(logs, "account sync failed") == 1 })
	if !strings.Contains(logs.String(), "attempt=1 ") {
		t.Errorf("the failure after it does not count as the first:\n%s", logs)
	}
	// The operator is told which message, by its place alone.
	if said := logs.String(); !strings.Contains(said, "uid=1\n") || strings.Contains(said, "Subject") {
		t.Errorf("the log does not say which message was left out, or says what it holds:\n%s", said)
	}
}

func TestAServerThatIsReadBadlyThroughoutIsGivenItsRest(t *testing.T) {
	// Three messages an hour are told apart for nothing. The connections the
	// fourth and the fifth end are failures like any other, waited for and
	// said, and the mail around them still comes in.
	logs := &logText{}
	h := newHarness(t, setup{caps: providertest.GmailCaps(),
		opts: syncengine.Options{BatchSize: 4}, log: slog.New(slog.NewTextHandler(logs, nil))})
	recorded := h.failuresRecorded()
	for i := range 40 {
		h.box.Deliver("INBOX", mail(fmt.Sprintf("m%d", i), time.Now().Add(-time.Duration(40-i)*time.Hour)))
	}
	a := badAnswers(t, h)
	a.about("INBOX", 2, 10, 18, 26, 34)
	h.start()
	h.waitFor("the mail around them", 20*time.Second, func() bool {
		st, err := h.engine.Status(context.Background(), h.account)
		return err == nil && st.State == "live" && h.messages() == 35
	})
	// The newest first: 34, 26 and 18 are free.
	counted := 0
	for _, f := range a.broken() {
		if slices.Contains(f.uids, 10) || slices.Contains(f.uids, 2) {
			counted++
		}
	}
	if counted < 6 || len(a.broken()) != counted+12 {
		t.Errorf("%d connections ended, %d of them over the last two", len(a.broken()), counted)
	}
	if n := recorded(); n != counted {
		t.Errorf("%d failures recorded, want the %d of the fourth and the fifth", n, counted)
	}
	if n := lines(logs, "account sync failed"); n != counted {
		t.Errorf("%d failures logged, want %d", n, counted)
	}
}

func TestAPassingFaultLeavesNoMessageOut(t *testing.T) {
	// The server's answers go bad for a while, about every message, and come
	// right: nothing that can be read is given up.
	h := newHarness(t, setup{caps: providertest.GmailCaps(), opts: syncengine.Options{BatchSize: 16}})
	for i := range 32 {
		h.box.Deliver("INBOX", mail(fmt.Sprintf("m%d", i), time.Now().Add(-time.Duration(32-i)*time.Hour)))
	}
	a := badAnswers(t, h)
	every := make([]imap.UID, 32)
	for i := range every {
		every[i] = imap.UID(i + 1) //nolint:gosec // G115: a small count
	}
	a.about("INBOX", every...)
	a.passes = 5 // sixteen, eight, four, two and one alone
	h.start()
	h.waitLive()
	if got := sizes(a.broken()); !slices.Equal(got, []int{16, 8, 4, 2, 1}) {
		t.Errorf("asked for %v while the answers were bad", got)
	}
	if n := h.messages(); n != 32 {
		t.Errorf("%d messages indexed, want all 32", n)
	}
}

func TestAnAnswerThatWasCutAsksForTheSameAgain(t *testing.T) {
	// A connection that ends in the middle of an answer says nothing of the
	// messages in it. The same are asked for again, however often, and none is
	// ever left out: today's sync, with its waits.
	for name, end := range map[string]error{
		"the server hung up": fmt.Errorf("%w: unexpected EOF", provider.ErrServerEnded),
		"it timed out":       fmt.Errorf("%w: read timeout", provider.ErrConnClosed),
		"it was throttled":   fmt.Errorf("%w: slow down", provider.ErrRateLimited),
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, setup{caps: providertest.GmailCaps(), opts: syncengine.Options{BatchSize: 16}})
			recorded := h.failuresRecorded()
			for i := range 16 {
				h.box.Deliver("INBOX", mail(fmt.Sprintf("m%d", i), time.Now().Add(-time.Duration(16-i)*time.Hour)))
			}
			a := badAnswers(t, h)
			a.end = end
			a.about("INBOX", 5)
			h.start()
			h.waitFor("a few of them", 10*time.Second, func() bool { return len(a.broken()) >= 6 })
			a.about("INBOX")
			h.waitLive()
			if n := h.messages(); n != 16 {
				t.Errorf("%d messages indexed, want all 16", n)
			}
			for _, f := range a.broken() {
				if len(f.uids) != 16 {
					t.Errorf("asked for %d messages after a cut, want the same 16", len(f.uids))
				}
			}
			if n, cut := recorded(), len(a.broken()); n != cut {
				t.Errorf("%d failures recorded of %d", n, cut)
			}
		})
	}
}

func TestMailAroundAnUnreadableMessageOfARealServerComesIn(t *testing.T) {
	// The whole of it, over the connection the daemon uses: a server whose
	// description of one message has a bracket too few, for good.
	const messages, bad = 12, imap.UID(8)
	srv := providertest.NewIMAPServer(t, providertest.IMAPOptions{User: "person@mail.example", Password: repeated})
	add := func(n int) {
		srv.Append(t, "INBOX", fmt.Sprintf("From: Ana <ana@mail.example>\r\nTo: person@mail.example\r\nSubject: Number %d\r\n"+
			"Message-ID: <m%d@mail.example>\r\nContent-Type: text/plain\r\n\r\nHello.\r\n", n, n), nil, time.Now().Add(-time.Hour))
	}
	for i := range messages {
		add(i + 1)
	}
	var mu sync.Mutex
	var ended int
	relay := providertest.NewRelay(t, srv.Addr, "UID FETCH", func(command string, answer []byte) ([]byte, providertest.End) {
		at := strings.Index(string(answer), fmt.Sprintf(`"Number %d"`, bad))
		if at < 0 || !strings.Contains(command, "BODYSTRUCTURE") {
			return answer, providertest.GoesOn
		}
		mu.Lock()
		ended++
		mu.Unlock()
		start := strings.LastIndex(string(answer[:at]), "ENVELOPE (")
		return slices.Concat(answer[:start], []byte("ENVELOPE "), answer[start+len("ENVELOPE ("):]), providertest.GoesOn
	})
	mb, err := imapprovider.New(provider.Config{
		Kind: provider.KindIMAP, IMAPAddr: relay.Addr, SpoolDir: t.TempDir(), AllowInsecureAuth: true,
		Credentials: provider.Credentials{User: "person@mail.example", Password: repeated},
	})
	if err != nil {
		t.Fatal(err)
	}
	logs := &logText{}
	h := newHarness(t, setup{kind: provider.KindIMAP, mailbox: mb, log: slog.New(slog.NewTextHandler(logs, nil))})
	recorded := h.failuresRecorded()
	h.exec(`UPDATE accounts SET auth_kind = 'password' WHERE id = ?`, h.account)
	h.start()
	h.waitFor("the mail around it", 20*time.Second, func() bool {
		st, err := h.engine.Status(context.Background(), h.account)
		return err == nil && st.State == "live" && h.messages() == messages-1
	})
	mu.Lock()
	got := ended
	mu.Unlock()
	// 12, 6, 3, 1 and 1 again, whichever side of the halves it is on.
	if got < 5 || got > 6 {
		t.Errorf("%d answers could not be read, want 5 or 6\n%s", got, logs)
	}
	if n := recorded(); n != 0 {
		t.Errorf("%d failures were recorded on the mailbox:\n%s", n, logs)
	}

	// New mail after it is new mail.
	sub := h.subscribe()
	add(messages + 1)
	h.triggered()
	if ev := payload[store.MessageNew](t, next(t, sub, events.TypeMessageNew, 5*time.Second)); ev.Subject != fmt.Sprintf("Number %d", messages+1) {
		t.Errorf("message.new = %s", describe(ev))
	}
	mu.Lock()
	defer mu.Unlock()
	if ended != got {
		t.Errorf("the message was asked for again, %d times", ended-got)
	}
}
