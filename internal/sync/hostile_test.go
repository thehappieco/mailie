package sync_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/thehappieco/mailie/internal/account"
	"github.com/thehappieco/mailie/internal/provider"
	imapprovider "github.com/thehappieco/mailie/internal/provider/imap"
	"github.com/thehappieco/mailie/internal/provider/providertest"
	syncengine "github.com/thehappieco/mailie/internal/sync"
)

// realMailbox is the mailbox of the daemon's own connections to a server at
// addr.
func realMailbox(t *testing.T, addr string) provider.Mailbox {
	t.Helper()
	mb, err := imapprovider.New(provider.Config{
		Kind: provider.KindIMAP, IMAPAddr: addr, SpoolDir: t.TempDir(), AllowInsecureAuth: true,
		Credentials: provider.Credentials{User: "person@mail.example", Password: repeated},
	})
	if err != nil {
		t.Fatal(err)
	}
	return mb
}

// silentOnce answers for an empty mailbox, and never says another word on a
// connection that gets a command beginning with one of quiet.
func silentOnce(quiet ...string) func(tag, command string) string {
	return func(tag, command string) string {
		for _, q := range quiet {
			if strings.HasPrefix(command, q) {
				return ""
			}
		}
		said := ""
		switch verb, _, _ := strings.Cut(command, " "); verb {
		case "CAPABILITY":
			said = "* CAPABILITY IMAP4rev1 IDLE\r\n"
		case "LIST":
			said = "* LIST () \"/\" INBOX\r\n"
		case "SELECT", "EXAMINE":
			said = "* 0 EXISTS\r\n* OK [UIDVALIDITY 1] valid\r\n* OK [UIDNEXT 1] next\r\n"
		case "UID":
			said = "* SEARCH\r\n"
		}
		return said + tag + " OK done\r\n"
	}
}

func TestTurningSyncOffEndsTheConnectionsOfAServerThatStoppedAnswering(t *testing.T) {
	for name, quiet := range map[string]string{
		"it never began to idle":  "IDLE",
		"it never answers a call": "NOOP",
		"it never opens a folder": "EXAMINE",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			srv := providertest.NewScriptedIMAP(t, "* OK [CAPABILITY IMAP4rev1 IDLE] hello", silentOnce(quiet, "LOGOUT", "DONE"))
			h := newHarness(t, setup{kind: provider.KindIMAP, mailbox: realMailbox(t, srv.Addr),
				opts: syncengine.Options{IdleStopTimeout: 100 * time.Millisecond}})
			h.exec(`UPDATE accounts SET auth_kind = 'password' WHERE id = ?`, h.account)
			h.start()
			called := make(chan error, 1)
			if quiet == "NOOP" {
				h.waitLive()
				go func() {
					called <- h.engine.Interactive(context.Background(), h.account, func(ctx context.Context, s provider.Session) error {
						return s.Noop(ctx)
					})
				}()
			}
			asked := func() int {
				return len(slices.DeleteFunc(srv.Commands(), func(c string) bool { return !strings.HasPrefix(c, quiet) }))
			}
			h.waitFor("the server to fall silent", 5*time.Second, func() bool { return asked() > 0 })

			if _, err := h.db.WithdrawSyncConsent(context.Background(), h.user); err != nil {
				t.Fatal(err)
			}
			h.engine.Reconcile(h.account)
			srv.WaitClosed(t)
			if quiet == "NOOP" {
				if err := <-called; !errors.Is(err, provider.ErrConnClosed) {
					t.Errorf("the call = %v, want a connection that closed", err)
				}
			}
			// Turned on again, it is dialled again.
			before := asked()
			if _, _, err := h.db.GrantSyncConsent(context.Background(), h.user, "test"); err != nil {
				t.Fatal(err)
			}
			h.engine.Reconcile(h.account)
			if quiet != "NOOP" {
				h.waitFor("a new worker", 5*time.Second, func() bool { return asked() > before })
			}
			started := time.Now()
			h.stop()
			if took := time.Since(started); took > 6*time.Second {
				t.Errorf("the engine took %s to stop", took)
			}
		})
	}
}

func TestAPauseEndsNoCallInFlight(t *testing.T) {
	// A pause keeps the index and its reading: a download that runs when it is
	// asked for goes on, however long it takes.
	h := newHarness(t, setup{caps: providertest.GmailCaps(), opts: syncengine.Options{IdleStopTimeout: 30 * time.Millisecond}})
	h.start()
	h.waitLive()
	entered, release, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	go func() {
		done <- h.engine.Interactive(context.Background(), h.account, func(ctx context.Context, s provider.Session) error {
			close(entered)
			<-release
			return s.Noop(ctx)
		})
	}()
	<-entered
	h.pause()
	h.waitFor("the worker to stop", 5*time.Second, func() bool {
		return h.box.OpenSessions(provider.RoleSync, provider.RoleIdle) == 0
	})
	time.Sleep(100 * time.Millisecond)
	close(release)
	if err := <-done; err != nil {
		t.Errorf("the call = %v", err)
	}
}

func TestAFolderRenumberedAtEveryOpeningIsLeftLongerEachTime(t *testing.T) {
	const retry = 40 * time.Millisecond
	for name, mails := range map[string]int{"an empty folder": 0, "a folder with mail": 3} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, setup{caps: providertest.GmailCaps(), opts: syncengine.Options{FolderRetry: retry}})
			h.box.CreateFolder("Receipts")
			for i := range mails {
				h.box.Deliver("INBOX", mail(fmt.Sprintf("m%d", i), time.Now().Add(-time.Hour)))
			}
			h.live()
			var mu sync.Mutex
			var opened []time.Time
			h.box.OnCall(func(_ context.Context, c providertest.Call) error {
				if c.Method != providertest.MethodSelect || c.Role != provider.RoleSync || c.Folder != "INBOX" {
					return nil
				}
				mu.Lock()
				opened = append(opened, time.Now())
				mu.Unlock()
				h.box.ChangeUIDValidity("INBOX")
				return nil
			})
			// Signals all the time, and a connection that drops: neither
			// makes the wait shorter.
			for i := range 60 {
				h.triggered()
				time.Sleep(10 * time.Millisecond)
				if i == 30 {
					h.box.KillSessions(provider.RoleSync)
				}
			}
			h.box.Deliver("Receipts", mail("another", time.Now()))
			h.triggered()
			h.waitFor("the mail of another folder", 3*time.Second, func() bool { return h.indexed("Receipts") == 1 })
			h.waitFor("the folder to be opened after a wait", 3*time.Second, func() bool {
				h.triggered()
				mu.Lock()
				defer mu.Unlock()
				return len(opened) >= 4
			})

			mu.Lock()
			defer mu.Unlock()
			// At once, at once again to start over, and then after 40, 80, 160
			// and 320 ms.
			for i, least := 2, retry; i < len(opened); i, least = i+1, 2*least {
				if gap := opened[i].Sub(opened[i-1]); gap < least {
					t.Errorf("opened again after %s, want %s at least", gap, least)
				}
			}
		})
	}
}

func TestAServerThatListsWhatItLacksIsNotAskedForItsFoldersForEver(t *testing.T) {
	h := newHarness(t, setup{caps: providertest.GmailCaps()})
	var mu sync.Mutex
	var made int
	h.box.OnCall(func(_ context.Context, c providertest.Call) error {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case c.Method == providertest.MethodListFolders:
			made++
			h.box.CreateFolder(fmt.Sprintf("n%d", made))
		case c.Method == providertest.MethodSelect && c.Folder == fmt.Sprintf("n%d", made):
			h.box.DeleteFolder(c.Folder)
		}
		return nil
	})
	h.start()
	h.waitFor("the folders", 5*time.Second, func() bool { mu.Lock(); defer mu.Unlock(); return made > 0 })
	time.Sleep(400 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	if made > 3 {
		t.Errorf("the folders were asked for %d times", made)
	}
}

func TestAMessageThatNeverEndsIsFoundAgainAfterARestartAsFastAsBefore(t *testing.T) {
	// One message its server never stops describing, among 200. Each time it
	// is asked for costs the most one answer may say.
	const messages, bad = 200, 77
	srv := providertest.NewIMAPServer(t, providertest.IMAPOptions{User: "person@mail.example", Password: repeated})
	for i := range messages {
		srv.Append(t, "INBOX", fmt.Sprintf("From: Ana <ana@mail.example>\r\nSubject: Number %d.\r\nMessage-ID: <m%d@mail.example>\r\n"+
			"Content-Type: text/plain\r\n\r\nHello.\r\n", i+1, i+1), nil, time.Now().Add(-time.Hour))
	}
	endless := bytes.Repeat([]byte("FLAGS (a) "), 100_000)
	var mu sync.Mutex
	var ended int
	relay := providertest.NewRelay(t, srv.Addr, "UID FETCH", func(command string, answer []byte) ([]byte, providertest.End) {
		at := bytes.Index(answer, []byte(fmt.Sprintf(`"Number %d."`, bad)))
		if at < 0 || !strings.Contains(command, "BODYSTRUCTURE") {
			return answer, providertest.GoesOn
		}
		mu.Lock()
		ended++
		mu.Unlock()
		start := bytes.LastIndex(answer[:at], []byte("ENVELOPE ("))
		return slices.Concat(answer[:start], endless), providertest.GoesOn
	})
	mb := realMailbox(t, relay.Addr)
	h := newHarness(t, setup{kind: provider.KindIMAP, mailbox: mb})
	h.exec(`UPDATE accounts SET auth_kind = 'password' WHERE id = ?`, h.account)
	found := func() (connections int, took time.Duration) {
		t.Helper()
		started := time.Now()
		h.start()
		h.waitFor("the mail around it", 30*time.Second, func() bool {
			st, err := h.engine.Status(context.Background(), h.account)
			return err == nil && st.State == "live" && h.messages() == messages-1
		})
		took = time.Since(started)
		// Until it stops asking.
		for last := -1; ; time.Sleep(300 * time.Millisecond) {
			mu.Lock()
			connections = ended
			mu.Unlock()
			if connections == last {
				break
			}
			last = connections
		}
		h.stop()
		mu.Lock()
		defer mu.Unlock()
		ended = 0
		return connections, took
	}
	first, took := found()
	t.Logf("the first time: %d connections, %s", first, took)
	// The daemon starts again, knowing nothing of it.
	h.stopped = false
	h.engine = syncengine.New(syncengine.Deps{
		Store: h.db, Accounts: account.NewRepository(h.db, nil), Bus: h.bus,
		Mailboxes: func(context.Context, string) (provider.Mailbox, error) { return mb, nil },
	}, fast(syncengine.Options{}))
	again, took := found()
	t.Logf("after a restart: %d connections, %s", again, took)
	// 200, 100, 50, 25, 12, 6, 3, 1 and 1 again.
	if first < 1 || first > 9 || again > 9 {
		t.Errorf("%d connections ended over it, and %d after a restart; want 9 at most", first, again)
	}
}

func TestAHundredMessagesPastAnyBoundHoldBackNoOtherMail(t *testing.T) {
	// Anybody may send them, and an honest server says of each what its sender
	// wrote: parts within parts deeper than anybody follows.
	const strange, plain = 100, 30
	srv := providertest.NewIMAPServer(t, providertest.IMAPOptions{User: "person@mail.example", Password: repeated})
	for i := range strange + plain {
		subject := "Strange"
		if i%4 == 0 && i/4 < plain {
			subject = "Plain"
		}
		srv.Append(t, "INBOX", fmt.Sprintf("From: Ana <ana@mail.example>\r\nSubject: %s\r\nMessage-ID: <m%d@mail.example>\r\n"+
			"Content-Type: text/plain\r\n\r\nHello.\r\n", subject, i), nil, time.Now().Add(-time.Hour))
	}
	const part = `("text" "plain" NIL NIL NIL "7bit" 1 1)`
	deep := []byte(strings.Repeat("(", 500) + part + strings.Repeat(` "mixed")`, 500))
	var told int
	var mu sync.Mutex
	relay := providertest.NewRelay(t, srv.Addr, "UID FETCH", func(_ string, answer []byte) ([]byte, providertest.End) {
		var out []byte
		for line := range bytes.Lines(answer) {
			before, after, found := bytes.Cut(line, []byte("BODYSTRUCTURE "))
			if !found || !bytes.Contains(line, []byte(`"Strange"`)) {
				out = append(out, line...)
				continue
			}
			depth, end := 0, 0
			for ; end == 0 || depth > 0; end++ {
				switch after[end] {
				case '(':
					depth++
				case ')':
					depth--
				}
			}
			out = slices.Concat(out, before, []byte("BODYSTRUCTURE "), deep, after[end:])
			mu.Lock()
			told++
			mu.Unlock()
		}
		return out, providertest.GoesOn
	})
	h := newHarness(t, setup{kind: provider.KindIMAP, mailbox: realMailbox(t, relay.Addr)})
	recorded := h.failuresRecorded()
	h.exec(`UPDATE accounts SET auth_kind = 'password' WHERE id = ?`, h.account)
	h.start()
	h.waitLive()
	if n := h.messages(); n != strange+plain {
		t.Errorf("%d messages came in, want all %d", n, strange+plain)
	}
	mu.Lock()
	defer mu.Unlock()
	if told != strange {
		t.Errorf("the server described them %d times, want %d", told, strange)
	}
	if opened := relay.Opened(); opened > 2 || recorded() != 0 {
		t.Errorf("%d connections were opened, and %d failures recorded", opened, recorded())
	}
}
