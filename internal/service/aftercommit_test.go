package service_test

import (
	"context"
	"database/sql"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/thehappieco/mailie/internal/account"
	"github.com/thehappieco/mailie/internal/auth"
	"github.com/thehappieco/mailie/internal/service"
)

// What is done is answered as done: a mailbox read back after its write
// committed never turns the write into an error, whether the caller stopped
// waiting or the read itself fails.

// onceCommitted runs fn the first time a mailbox's change has committed,
// before whoever made it reads anything back.
func (f *fixture) onceCommitted(fn func()) {
	done := false
	f.repo.OnChange(func(string) {
		if !done {
			done = true
			fn()
		}
	})
}

// accountsAway hides the table every read of a mailbox needs, as a database
// that cannot be read would, and returns what brings it back.
func (f *fixture) accountsAway(t *testing.T) (back func()) {
	t.Helper()
	rename := func(from, to string) {
		if _, err := f.db.Writer().ExecContext(context.Background(), `ALTER TABLE `+from+` RENAME TO `+to); err != nil {
			t.Errorf("rename %s: %v", from, err)
		}
	}
	rename("accounts", "accounts_away")
	return func() { rename("accounts_away", "accounts") }
}

// aCommit is one of the writes that read their mailbox back: who asks it, of
// which mailbox once it is done, and how.
type aCommit struct {
	name string
	// access is what the caller is shown of their access when it cannot be
	// read: what the write asked them for, or gave them.
	access service.AccountAccess
	// prepare readies the fixture and returns who asks, and the act.
	prepare func(t *testing.T) (*fixture, service.Principal, func(context.Context) (service.Account, error))
}

func commitsReadBack() []aCommit {
	return []aCommit{
		{"a new password", service.AccountAccess{Manage: true}, func(t *testing.T) (*fixture, service.Principal, func(context.Context) (service.Account, error)) {
			f := newFixture(t)
			ana := f.person(t, "ana@example.com", auth.RoleMember)
			id := f.mailbox(t, ana, "ana@mail.example")
			f.exec(t, `UPDATE accounts SET next_retry_at = 4102444800 WHERE id = ?`, id)
			f.refusedTwice(t, id)
			f.mailServer(t).SetPassword("another")
			return f, ana, func(ctx context.Context) (service.Account, error) {
				return f.svc.ReplacePassword(ctx, ana, id, newPassword("another"))
			}
		}},
		{"a link at the provider", service.AccountAccess{Read: true, Act: true, Send: true, Manage: true}, func(t *testing.T) (*fixture, service.Principal, func(context.Context) (service.Account, error)) {
			w := newLinkWorld(t)
			started := w.start(t, w.ana, service.LinkRequest{})
			w.googleNames("ana.lima@gmail.com")
			return w.fixture, w.ana, func(ctx context.Context) (service.Account, error) {
				return w.svc.CompleteOAuth(ctx, w.ana, withKey(stateOf(t, started.Auth)))
			}
		}},
		{"a mailbox authorized again", service.AccountAccess{Manage: true}, func(t *testing.T) (*fixture, service.Principal, func(context.Context) (service.Account, error)) {
			f, _ := consentFixture(t, "http://localhost:5174")
			ana := f.person(t, "ana@example.com", auth.RoleMember)
			added, err := f.svc.AddAccount(t.Context(), ana, keyed(ana, service.AddAccountRequest{Email: "ana@gmail.com"}))
			if err != nil {
				t.Fatal(err)
			}
			finish := func(ctx context.Context, flow *service.AuthFlow) (service.Account, error) {
				return f.svc.CompleteOAuth(ctx, ana, returnTo(
					"http://localhost:5174/oauth/return?code="+webCode+"&state="+url.QueryEscape(stateOf(t, flow))))
			}
			if _, err := finish(t.Context(), added.Auth); err != nil {
				t.Fatal(err)
			}
			if err := f.repo.MarkNeedsReauth(t.Context(), added.Account.ID, account.ReasonTokenRejected); err != nil {
				t.Fatal(err)
			}
			flow, err := f.svc.StartOAuth(t.Context(), ana, added.Account.ID, "")
			if err != nil {
				t.Fatal(err)
			}
			return f, ana, func(ctx context.Context) (service.Account, error) { return finish(ctx, flow) }
		}},
	}
}

func TestACallerGoneOnceItCommittedIsStillToldWhatWasDone(t *testing.T) {
	for _, c := range commitsReadBack() {
		t.Run(c.name, func(t *testing.T) {
			f, who, act := c.prepare(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			f.onceCommitted(cancel)
			got, err := act(ctx)
			if ctx.Err() == nil {
				t.Fatal("nothing committed")
			}
			if err != nil {
				t.Fatalf("done, and answered as %v", err)
			}
			// Whole, as anybody asking now reads it: not a mailbox with its
			// access or its sync left out because the read was cut short.
			want, err := f.svc.GetAccount(t.Context(), who, got.ID)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("answered\n%+v\nand it is\n%+v", got, want)
			}
		})
	}
}

func TestAMailboxThatCannotBeReadBackIsAnsweredAsItsWriteLeftIt(t *testing.T) {
	for _, c := range commitsReadBack() {
		t.Run(c.name, func(t *testing.T) {
			f, who, act := c.prepare(t)
			var back func()
			f.onceCommitted(func() { back = f.accountsAway(t) })
			got, err := act(t.Context())
			if back == nil {
				t.Fatal("nothing committed")
			}
			back()
			if err != nil {
				t.Fatalf("done, and answered as %v", err)
			}
			want, err := f.svc.GetAccount(t.Context(), who, got.ID)
			if err != nil {
				t.Fatal(err)
			}
			if got.State != "active" || got.StateReason != "" || got.PasswordRefused || got.LastError != "" ||
				got.State != want.State || got.Email != want.Email || got.Provider != want.Provider {
				t.Errorf("answered\n%+v\nand it is\n%+v", got, want)
			}
			if got.Access != c.access {
				t.Errorf("answered an access of %+v, want %+v", got.Access, c.access)
			}
			if has := want.Access; got.Access.Read && !has.Read || got.Access.Act && !has.Act ||
				got.Access.Send && !has.Send || got.Access.Manage && !has.Manage {
				t.Errorf("answered an access of %+v, more than the %+v they have", got.Access, has)
			}
			if !reflect.DeepEqual(got.Login, want.Login) || got.Send.Available != c.access.Send {
				t.Errorf("answered signing in as %+v and sending %+v; it is %+v and %+v", got.Login, got.Send, want.Login, want.Send)
			}
			if !strings.Contains(f.logs.String(), "reading") {
				t.Errorf("the log says nothing of the read that failed:\n%s", f.logs.String())
			}
		})
	}
}

func TestASlowReadBackTakesNoTimeFromWhatIsShownOfTheMailbox(t *testing.T) {
	// The mailbox could not be read in the time it had; its access, its login
	// and its sync have their own.
	for _, c := range commitsReadBack()[:2] {
		t.Run(c.name, func(t *testing.T) {
			f, who, act := c.prepare(t)
			service.SetReadBackForTest(f.svc, 2*time.Second)
			f.onceCommitted(func() {
				release := f.holdReaders(t)
				go func() {
					defer release()
					for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
						if strings.Contains(f.logs.String(), "reading it back failed") {
							return
						}
					}
				}()
			})
			got, err := act(t.Context())
			if err != nil {
				t.Fatalf("done, and answered as %v", err)
			}
			if !strings.Contains(f.logs.String(), "reading it back failed") {
				t.Fatal("the mailbox was read back")
			}
			want, err := f.svc.GetAccount(t.Context(), who, got.ID)
			if err != nil {
				t.Fatal(err)
			}
			if got.Access != want.Access || !reflect.DeepEqual(got.Login, want.Login) ||
				!reflect.DeepEqual(got.Send, want.Send) || !reflect.DeepEqual(got.Sync, want.Sync) ||
				!reflect.DeepEqual(got.MailboxKey, want.MailboxKey) {
				t.Errorf("answered\n%+v\nand it is\n%+v", got, want)
			}
		})
	}
}

// holdReaders holds every connection the database is read through, so that
// each read waits until the function it returns is called.
func (f *fixture) holdReaders(t *testing.T) (release func()) {
	t.Helper()
	var held []*sql.Conn
	for range f.db.Reader().Stats().MaxOpenConnections {
		conn, err := f.db.Reader().Conn(context.Background())
		if err != nil {
			t.Error(err)
			break
		}
		held = append(held, conn)
	}
	return func() {
		for _, conn := range held {
			_ = conn.Close()
		}
	}
}

func TestAMailboxGoneBeforeItIsReadBackIsNotFound(t *testing.T) {
	// The answer that is a refusal stays one: the mailbox is no longer the
	// caller's to see.
	for _, c := range commitsReadBack()[:2] {
		t.Run(c.name, func(t *testing.T) {
			f, _, act := c.prepare(t)
			f.onceCommitted(func() {
				if _, err := f.db.Writer().ExecContext(context.Background(),
					`UPDATE accounts SET removed_at = 1, purge_after = 4102444800`); err != nil {
					t.Error(err)
				}
			})
			got, err := act(t.Context())
			wantCode(t, c.name, err, service.CodeNotFound)
			if got.ID != "" {
				t.Errorf("answered %+v", got)
			}
		})
	}
}
