package service_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/thehappieco/mailie/internal/account"
	"github.com/thehappieco/mailie/internal/auth"
	"github.com/thehappieco/mailie/internal/auth/authtest"
	"github.com/thehappieco/mailie/internal/service"
	"github.com/thehappieco/mailie/internal/workspace"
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
	return f.tableAway(t, "accounts")
}

// tableAway hides a table, as a database that cannot be read would, and
// returns what brings it back.
func (f *fixture) tableAway(t *testing.T, table string) (back func()) {
	t.Helper()
	rename := func(from, to string) {
		if _, err := f.db.Writer().ExecContext(context.Background(), `ALTER TABLE `+from+` RENAME TO `+to); err != nil {
			t.Errorf("rename %s: %v", from, err)
		}
	}
	rename(table, table+"_away")
	return func() { rename(table+"_away", table) }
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
		{"a removed mailbox recovered", service.AccountAccess{Manage: true}, func(t *testing.T) (*fixture, service.Principal, func(context.Context) (service.Account, error)) {
			f := newFixture(t)
			ana := f.person(t, "ana@example.com", auth.RoleMember)
			id := f.mailbox(t, ana, "ana@mail.example")
			f.removed(t, ana, id)
			return f, ana, func(ctx context.Context) (service.Account, error) {
				return f.svc.RecoverAccount(ctx, ana, id)
			}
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

// syncThen is an engine that runs then the first time it is told of a
// mailbox, which the service does once a change to its sync has committed.
type syncThen struct {
	*fakeSync
	then func()
}

func (s *syncThen) Reconcile(id string) {
	s.fakeSync.Reconcile(id)
	if then := s.then; then != nil {
		s.then = nil
		then()
	}
}

// aSyncChange is one of the changes that answer their mailbox's sync.
type aSyncChange struct {
	name string
	// left is the sync answered when the mailbox cannot be read, its
	// moments apart.
	left service.AccountSync
	// prepare readies the fixture and returns who asks, of which mailbox,
	// and the change.
	prepare func(t *testing.T, f *fixture) (service.Principal, string, func(context.Context) (service.AccountSync, error))
}

func syncChanges() []aSyncChange {
	// A team's mailbox, read by Bea, its sync on, and what readies it more.
	team := func(ready func(*testing.T, *fixture, keysTeam),
		change func(context.Context, *fixture, keysTeam) (service.AccountSync, error),
	) func(*testing.T, *fixture) (service.Principal, string, func(context.Context) (service.AccountSync, error)) {
		return func(t *testing.T, f *fixture) (service.Principal, string, func(context.Context) (service.AccountSync, error)) {
			tm := newKeysTeam(t, f)
			tm.grant(t, tm.shared, workspace.Flags{Read: true})
			tm.syncOn(t, f, tm.shared)
			if ready != nil {
				ready(t, f, tm)
			}
			return tm.ana, tm.shared, func(ctx context.Context) (service.AccountSync, error) { return change(ctx, f, tm) }
		}
	}
	turned := func(on bool) func(context.Context, *fixture, keysTeam) (service.AccountSync, error) {
		return func(ctx context.Context, f *fixture, tm keysTeam) (service.AccountSync, error) {
			req := service.MailboxSyncRequest{Enabled: &on}
			if on {
				req.Version = f.consent().Sync
			}
			return f.svc.SetMailboxSync(ctx, tm.ana, tm.shared, req)
		}
	}
	// Ana's own, under her consent.
	own := func(t *testing.T, f *fixture) (service.Principal, string) {
		ana := f.person(t, "ana@example.com", auth.RoleMember)
		id := f.mailbox(t, ana, "ana@mail.example")
		if _, err := f.svc.GrantSyncConsent(t.Context(), ana, f.consent().Sync); err != nil {
			t.Fatal(err)
		}
		return ana, id
	}
	return []aSyncChange{
		{"a team's sync turned off", service.AccountSync{State: "off"}, team(nil, turned(false))},
		{"a team's sync turned on", service.AccountSync{Enabled: true, State: "off"},
			team(func(t *testing.T, f *fixture, tm keysTeam) {
				if _, err := turned(false)(t.Context(), f, tm); err != nil {
					t.Fatal(err)
				}
			}, turned(true))},
		{"a sync paused", service.AccountSync{Enabled: true, State: "off", Paused: true},
			team(nil, func(ctx context.Context, f *fixture, tm keysTeam) (service.AccountSync, error) {
				return f.svc.PauseMailboxSync(ctx, tm.ana, tm.shared)
			})},
		{"a sync resumed", service.AccountSync{Enabled: true, State: "off"},
			team(func(t *testing.T, f *fixture, tm keysTeam) {
				if _, err := f.svc.PauseMailboxSync(t.Context(), tm.ana, tm.shared); err != nil {
					t.Fatal(err)
				}
			}, func(ctx context.Context, f *fixture, tm keysTeam) (service.AccountSync, error) {
				return f.svc.ResumeMailboxSync(ctx, tm.ana, tm.shared, service.SyncResumeRequest{Version: f.consent().Sync})
			})},
		{"a personal sync stopped by the operator", service.AccountSync{State: "off", Held: true},
			func(t *testing.T, f *fixture) (service.Principal, string, func(context.Context) (service.AccountSync, error)) {
				ana, id := own(t, f)
				return ana, id, func(ctx context.Context) (service.AccountSync, error) {
					return f.svc.StopMailboxSync(ctx, admin(), id)
				}
			}},
		// Whether it is on again is her consent's to say, which was not read.
		{"a hold lifted by its person", service.AccountSync{State: "off"},
			func(t *testing.T, f *fixture) (service.Principal, string, func(context.Context) (service.AccountSync, error)) {
				ana, id := own(t, f)
				f.operatorStopped(t, id)
				on := true
				return ana, id, func(ctx context.Context) (service.AccountSync, error) {
					return f.svc.SetMailboxSync(ctx, ana, id, service.MailboxSyncRequest{Enabled: &on})
				}
			}},
	}
}

func TestASyncChangedThatCannotBeReadBackIsAnsweredAsItsWriteLeftIt(t *testing.T) {
	for _, c := range syncChanges() {
		t.Run(c.name, func(t *testing.T) {
			engine := &syncThen{fakeSync: newFakeSync()}
			f := newFixtureWith(t, fixtureOptions{sync: engine})
			who, id, change := c.prepare(t, f)
			var back func()
			engine.then = func() { back = f.accountsAway(t) }
			got, err := change(t.Context())
			if back == nil {
				t.Fatal("nothing changed")
			}
			back()
			if err != nil {
				t.Fatalf("done, and answered as %v", err)
			}
			now, err := f.svc.SyncStatus(t.Context(), who, id)
			if err != nil {
				t.Fatal(err)
			}
			if (got.HeldSince != 0) != got.Held || (got.PausedSince != 0) != got.Paused ||
				max(got.HeldSince-now.HeldSince, got.PausedSince-now.PausedSince) > 60 {
				t.Errorf("answered since %d and %d; it is since %d and %d", got.HeldSince, got.PausedSince, now.HeldSince, now.PausedSince)
			}
			if got.Held != now.Held || got.Paused != now.Paused || got.Enabled && !now.Enabled {
				t.Errorf("answered %+v, and it is %+v", got, now)
			}
			got.HeldSince, got.PausedSince = 0, 0
			if got != c.left {
				t.Errorf("answered %+v, want %+v", got, c.left)
			}
			if !strings.Contains(f.logs.String(), "reading it back failed") {
				t.Errorf("the log says nothing of the read that failed:\n%s", f.logs.String())
			}
		})
	}
}

func TestACallerGoneOnceASyncChangedIsStillToldHowItStands(t *testing.T) {
	for _, c := range syncChanges() {
		t.Run(c.name, func(t *testing.T) {
			engine := &syncThen{fakeSync: newFakeSync()}
			f := newFixtureWith(t, fixtureOptions{sync: engine})
			who, id, change := c.prepare(t, f)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			engine.then = cancel
			got, err := change(ctx)
			if ctx.Err() == nil {
				t.Fatal("nothing changed")
			}
			if err != nil {
				t.Fatalf("done, and answered as %v", err)
			}
			if now, err := f.svc.SyncStatus(t.Context(), who, id); err != nil || got != now {
				t.Errorf("answered %+v, and it is %+v (%v)", got, now, err)
			}
		})
	}
}

func TestATeamClosedOrReopenedIsAnsweredAsDoneThoughItCannotBeReadBack(t *testing.T) {
	engine := &syncThen{fakeSync: newFakeSync()}
	f := newFixtureWith(t, fixtureOptions{sync: engine})
	tm := newKeysTeam(t, f)
	var back func()
	away := func() { back = f.tableAway(t, "workspaces") }

	engine.then = away
	closed, err := f.svc.CloseWorkspace(t.Context(), admin(), tm.id)
	if back == nil {
		t.Fatal("nothing closed")
	}
	back()
	if err != nil {
		t.Fatalf("closed, and answered as %v", err)
	}
	if w, err := tm.ws.Get(t.Context(), tm.id); err != nil || w.ClosedAt.IsZero() || closed.ClosedAt == 0 ||
		closed.ClosedAt-w.ClosedAt.Unix() > 60 || closed.ID != tm.id || closed.Name != w.Name || closed.Kind != "team" {
		t.Errorf("answered %+v, and it is %+v (%v)", closed, w, err)
	}

	back, engine.then = nil, away
	reopened, err := f.svc.ReopenWorkspace(t.Context(), admin(), tm.id)
	if back == nil {
		t.Fatal("nothing reopened")
	}
	back()
	if err != nil || reopened.ClosedAt != 0 || reopened.ID != tm.id {
		t.Errorf("reopened, and answered as %+v, %v", reopened, err)
	}
	if !strings.Contains(f.logs.String(), "reading it back failed") {
		t.Errorf("the log says nothing of the read that failed:\n%s", f.logs.String())
	}
}

func TestAPasswordChangeAnswersItsSessionThoughItsPersonCannotBeReadAfter(t *testing.T) {
	// It ended every session the person had: the one it opens is their only
	// way on, and an error would lose it.
	f := newFixture(t)
	ana := f.person(t, "ana@example.com", auth.RoleMember)
	begun, err := f.svc.BeginPasswordChange(t.Context(), ana, service.PasswordBeginRequest{CurrentAuthKey: authtest.AuthKey})
	if err != nil {
		t.Fatal(err)
	}
	// From the change on, nothing reads their row.
	f.exec(t, `CREATE TRIGGER unreadable AFTER UPDATE OF auth_verifier ON users
		BEGIN UPDATE users SET created_at = 'unreadable' WHERE id = NEW.id; END`)
	encoded := base64.RawURLEncoding.EncodeToString
	session, rotated, err := f.svc.FinishPasswordChange(t.Context(), ana, service.PasswordFinishRequest{
		Ticket: begun.Ticket, CurrentAuthKey: authtest.AuthKey, AuthKey: encoded(bytes.Repeat([]byte{7}, 32)), KDF: begun.KDF,
		PasswordWrap: encoded(authtest.Wrap(t)),
	}, "test")
	if err != nil || !rotated {
		t.Fatalf("changed, and answered as %v (rotated %v)", err, rotated)
	}
	if session.Token == "" || session.User.ID != ana.UserID || session.User.Email != "ana@example.com" {
		t.Errorf("answered %+v", session.User)
	}
	if _, err := f.users.Get(t.Context(), ana.UserID); err == nil {
		t.Fatal("their row was readable all along")
	}
	f.exec(t, `UPDATE users SET created_at = 1 WHERE id = ?`, ana.UserID)
	if p, err := f.svc.Authenticate(t.Context(), session.Token, nil); err != nil || p.UserID != ana.UserID {
		t.Errorf("the session it answered: %+v, %v", p, err)
	}
}
