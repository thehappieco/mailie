package service_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/thehappieco/mailie/internal/account"
	"github.com/thehappieco/mailie/internal/auth"
	"github.com/thehappieco/mailie/internal/auth/authtest"
	"github.com/thehappieco/mailie/internal/provider"
	"github.com/thehappieco/mailie/internal/provider/providertest"
	"github.com/thehappieco/mailie/internal/service"
	"github.com/thehappieco/mailie/internal/store"
	"github.com/thehappieco/mailie/internal/workspace"
)

// Acts of a person an extension proved signed in elsewhere (signedin.go): an
// account added with its password, and a new password. Who may no longer act,
// before the login and during it; that nil is a commit and an error is nothing
// written; that nothing wrong reaches a mail server; the closed list of words;
// and that a session's answers are the ones it had.

// elsewhereWorld is a daemon whose workspaces come from a directory, with a
// freshness hook and a link gate. Ana owns the directory's team, whose
// mailbox box she alone reads, so that a document that ends her membership
// holds it, and has a mailbox of her own, mine. Both are on the fixture's mail
// server, behind a door that counts who comes to it.
type elsewhereWorld struct {
	*fixture
	hook      *freshHook
	gate      *linkGateHook
	ana       service.Principal
	box, mine string
	host      string
	port      int
	// dials counts the connections made to the mail server, a refused login's
	// too.
	dials *atomic.Int64
}

func newElsewhere(t *testing.T, tune ...func(*fixtureOptions)) *elsewhereWorld {
	t.Helper()
	w := &elsewhereWorld{hook: &freshHook{}, gate: &linkGateHook{}}
	o := fixtureOptions{source: workspace.Platform(), freshness: w.hook, linkGate: w.gate,
		registry: account.RegistryOptions{Google: account.OAuthClient{ClientID: "google-client"}}}
	for _, fn := range tune {
		fn(&o)
	}
	w.fixture = newFixtureWith(t, o)
	w.host, w.port, w.dials = door(t, w.mailServer(t).Addr)
	w.ana = w.followed(t, "ana@example.com")
	w.apply(t, document("ana@example.com", 1, inTeam(workspace.RoleOwner, 1)))
	w.box = w.behindTheDoor(t, w.teamBox(t, dirTeamID, w.ana.UserID, "support@mail.example"))
	w.mine = w.behindTheDoor(t, w.teamBox(t, personalOf("ana@example.com"), w.ana.UserID, "ana@mail.example"))
	return w
}

// door is an address that hands every connection to addr, and counts them.
func door(t *testing.T, addr string) (host string, port int, dials *atomic.Int64) {
	t.Helper()
	//nolint:noctx // a listener makes no outbound connection
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	dials = &atomic.Int64{}
	go func() {
		for {
			from, err := ln.Accept()
			if err != nil {
				return
			}
			dials.Add(1)
			go func() {
				defer func() { _ = from.Close() }()
				to, err := (&net.Dialer{}).DialContext(context.Background(), "tcp", addr)
				if err != nil {
					return
				}
				defer func() { _ = to.Close() }()
				go func() { _, _ = io.Copy(to, from); _ = to.Close() }()
				_, _ = io.Copy(from, to)
			}()
		}
	}()
	host, port = splitHostPort(t, ln.Addr().String())
	return host, port, dials
}

func (w *elsewhereWorld) behindTheDoor(t *testing.T, id string) string {
	t.Helper()
	w.onMailServer(t, id)
	w.exec(t, `UPDATE accounts SET imap_host = ?, imap_port = ? WHERE id = ?`, w.host, w.port, id)
	return id
}

// elsewhere is p, proved signed in this second, for an act in a workspace.
func elsewhere(p service.Principal, workspaceID string) service.SignedIn {
	return service.SignedIn{UserID: p.UserID, WorkspaceID: workspaceID, At: time.Now().Truncate(time.Second)}
}

// proved is what an extension may run for in's person, who may.
func (f *fixture) proved(t *testing.T, in service.SignedIn) *service.SignedInActs {
	t.Helper()
	acts, err := f.svc.ActSignedIn(t.Context(), in)
	if err != nil {
		t.Fatalf("ActSignedIn: %v (%v)", err, errors.Unwrap(err))
	}
	return acts
}

func (w *elsewhereWorld) team(t *testing.T) *service.SignedInActs {
	t.Helper()
	return w.proved(t, elsewhere(w.ana, dirTeamID))
}

func (w *elsewhereWorld) personal(t *testing.T) *service.SignedInActs {
	t.Helper()
	return w.proved(t, elsewhere(w.ana, personalOf("ana@example.com")))
}

// typed is a form for a mailbox on the world's mail server, right in all.
func (w *elsewhereWorld) typed(email string) service.SignedInAdd {
	user := w.imap.User
	return service.SignedInAdd{Provider: "imap", Email: email, Password: "hunter2", LoginUser: &user,
		Servers: &service.MailServers{IMAPHost: w.host, IMAPPort: w.port, SMTPHost: w.host, SMTPPort: 465, SMTPTLS: "implicit"}}
}

// stored is how many mailboxes the database holds under an address.
func (f *fixture) stored(t *testing.T, email string) int {
	t.Helper()
	return f.count(t, `SELECT count(*) FROM accounts WHERE email = ?`, email)
}

// wantWord fails the test unless err is a refusal in a word, and nothing of it
// but that word is printed.
func wantWord(t *testing.T, what string, err error, word service.SignedInRefusal) *service.SignedInRefused {
	t.Helper()
	refused, ok := errors.AsType[*service.SignedInRefused](err)
	if !ok {
		t.Fatalf("%s = %v, want the refusal %q", what, err, word)
	}
	if refused.Word != word {
		t.Errorf("%s: refused %q (%v), want %q", what, refused.Word, refused.Err, word)
	}
	if got := fmt.Sprintf("%v|%+v|%s", err, err, err); strings.Count(got, "service: refused: "+string(refused.Word)) != 3 ||
		len(got) != 3*len("service: refused: "+string(refused.Word))+2 {
		t.Errorf("%s: prints %q", what, got)
	}
	return refused
}

// signedInCalls runs each act, right in every value, by its method's name.
var signedInCalls = map[string]func(ctx context.Context, w *elsewhereWorld, acts *service.SignedInActs) error{
	"Add": func(ctx context.Context, w *elsewhereWorld, acts *service.SignedInActs) error {
		_, err := acts.Add(ctx, w.typed("new@mail.example"))
		return err
	},
	"ReplacePassword": func(ctx context.Context, w *elsewhereWorld, acts *service.SignedInActs) error {
		_, err := acts.ReplacePassword(ctx, w.box, "hunter2")
		return err
	},
}

// unwritten fails the test if an act of signedInCalls wrote anything. sealed
// is what wasSealed answered before it.
func (w *elsewhereWorld) unwritten(t *testing.T, what, sealed string) {
	t.Helper()
	if n := w.stored(t, "new@mail.example"); n != 0 {
		t.Errorf("%s: %d mailboxes stored", what, n)
	}
	if got := w.wasSealed(t); got != sealed {
		t.Errorf("%s: the mailbox's password was written", what)
	}
}

// wasSealed is every credential of the team's mailboxes, as its rows hold them:
// a password stored again, the same one included, changes it. Her own
// mailbox's goes with her when she is deleted.
func (w *elsewhereWorld) wasSealed(t *testing.T) string {
	t.Helper()
	var all string
	if err := w.db.Reader().QueryRowContext(t.Context(), `SELECT coalesce(group_concat(account_id || hex(ciphertext)), '')
		FROM (SELECT * FROM credentials WHERE account_id <> ? ORDER BY account_id)`, w.mine).Scan(&all); err != nil {
		t.Fatal(err)
	}
	return all
}

// standingEnds are the ways a person stops being somebody an act is run for.
var standingEnds = []struct {
	name string
	do   func(ctx context.Context, w *elsewhereWorld) error
	// word is what an act asked after it is refused with, and during one that
	// is refused with, whose login had begun.
	word, during service.SignedInRefusal
	// stands says how an earlier act went may still be told.
	stands bool
}{
	{"disabled", func(ctx context.Context, w *elsewhereWorld) error {
		_, err := w.svc.DisableUser(ctx, admin(), service.CloseUserRequest{Email: "ana@example.com", Force: true})
		return err
	}, service.SignedInAccountInactive, service.SignedInAccountInactive, false},
	{"suspended", func(ctx context.Context, w *elsewhereWorld) error {
		_, err := w.svc.SuspendPerson(ctx, w.ana.UserID)
		return err
	}, service.SignedInAccountInactive, service.SignedInAccountInactive, false},
	{"deleted", func(ctx context.Context, w *elsewhereWorld) error {
		_, err := w.svc.DeleteUser(ctx, admin(), service.CloseUserRequest{Email: "ana@example.com", Force: true})
		return err
	}, service.SignedInAccountInactive, service.SignedInAccountInactive, false},
	{"signed out everywhere", func(ctx context.Context, w *elsewhereWorld) error {
		acts, err := w.svc.ActFor(ctx, delegated(w.ana, "r1", "", time.Now()))
		if err != nil {
			return err
		}
		_, err = acts.SignOutEverywhere(ctx, time.Now())
		return err
	}, service.SignedInReauthRequired, service.SignedInReauthRequired, false},
	{"her sessions revoked by the directory", func(ctx context.Context, w *elsewhereWorld) error {
		doc := document("ana@example.com", 2, inTeam(workspace.RoleOwner, 1))
		doc.SessionsRevokedAt = time.Now()
		_, err := w.svc.ApplyDirectoryDocument(ctx, doc, service.ApplyOptions{})
		return err
	}, service.SignedInReauthRequired, service.SignedInReauthRequired, false},
	{"her membership held", func(ctx context.Context, w *elsewhereWorld) error {
		got, err := w.svc.ApplyDirectoryDocument(ctx, document("ana@example.com", 2), service.ApplyOptions{})
		if err == nil && len(got.Held) != 1 {
			return fmt.Errorf("the document held nothing: %+v", got)
		}
		return err
	}, service.SignedInMembershipsUnconfirmed, service.SignedInStateChanged, false},
	{"her membership ended", func(ctx context.Context, w *elsewhereWorld) error {
		if _, err := w.svc.ConfirmDirectoryGeneration(ctx, dirIssuer, dirGen); err != nil {
			return err
		}
		_, err := w.svc.ApplyDirectoryDocument(ctx, document("ana@example.com", 2), service.ApplyOptions{})
		return err
	}, service.SignedInNotFound, service.SignedInNotFound, false},
	{"a member now, who manages nothing", func(ctx context.Context, w *elsewhereWorld) error {
		_, err := w.svc.ApplyDirectoryDocument(ctx, document("ana@example.com", 2, inTeam(workspace.RoleMember, 1)),
			service.ApplyOptions{})
		return err
	}, service.SignedInNotAuthorized, service.SignedInNotAuthorized, true},
	{"the team closed", func(ctx context.Context, w *elsewhereWorld) error {
		_, err := w.svc.CloseTeam(ctx, dirTeamID)
		return err
	}, service.SignedInTeamClosed, service.SignedInTeamClosed, true},
}

func TestEveryActOfAPersonSignedInElsewhereRefusesWhoMayNoLongerAct(t *testing.T) {
	acts := reflect.TypeFor[*service.SignedInActs]()
	if acts.NumMethod() != len(signedInCalls) {
		t.Errorf("%d acts, and %d the test runs", acts.NumMethod(), len(signedInCalls))
	}
	for i := range acts.NumMethod() {
		name := acts.Method(i).Name
		call, ok := signedInCalls[name]
		if !ok {
			t.Errorf("the act %s is not one the test knows", name)
			continue
		}
		t.Run(name, func(t *testing.T) {
			w := newElsewhere(t)
			// The act itself, so that what follows is refused for its reason.
			if err := call(t.Context(), w, w.team(t)); err != nil {
				t.Fatalf("right in everything: %v (%v)", err, errors.Unwrap(err))
			}
		})
		for _, end := range standingEnds {
			t.Run(name+", "+end.name, func(t *testing.T) {
				w := newElsewhere(t)
				in := elsewhere(w.ana, dirTeamID)
				acts, sealed := w.proved(t, in), w.wasSealed(t)
				if err := end.do(t.Context(), w); err != nil {
					t.Fatal(err)
				}
				refused := wantWord(t, "asked before, run after", call(t.Context(), w, acts), end.word)
				if refused.Started {
					t.Error("it says that it had begun")
				}
				if end.word == service.SignedInAccountInactive {
					_, err := w.svc.ActSignedIn(t.Context(), in)
					wantWord(t, "asked after", err, end.word)
				}
				w.unwritten(t, end.name, sealed)
				if n := w.dials.Load(); n != 0 {
					t.Errorf("the mail server was dialled %d times", n)
				}
			})
		}
		t.Run(name+", for another workspace", func(t *testing.T) {
			w := newElsewhere(t)
			sealed := w.wasSealed(t)
			// Bea's, for the mailbox added; her own, for the team's mailbox.
			bea := w.followed(t, "bea@example.com")
			w.apply(t, document("bea@example.com", 1))
			in := elsewhere(w.ana, personalOf("bea@example.com"))
			if name == "ReplacePassword" {
				in.WorkspaceID = personalOf("ana@example.com")
			}
			wantWord(t, "her own act, elsewhere", call(t.Context(), w, w.proved(t, in)), service.SignedInNotFound)
			wantWord(t, "somebody outside the team", call(t.Context(), w, w.proved(t, elsewhere(bea, dirTeamID))),
				service.SignedInNotFound)
			// Nor is it said to be there to somebody who reads it, and may not
			// change it: it is not the workspace they were asked in.
			if name == "ReplacePassword" {
				w.apply(t, document("bea@example.com", 2, inTeam(workspace.RoleMember, 1)))
				w.giveRead(t, w.box, bea.UserID)
				wantWord(t, "a reader, in the team", call(t.Context(), w, w.proved(t, elsewhere(bea, dirTeamID))),
					service.SignedInNotAuthorized)
				wantWord(t, "a reader, in their own workspace",
					call(t.Context(), w, w.proved(t, elsewhere(bea, personalOf("bea@example.com")))), service.SignedInNotFound)
			}
			w.unwritten(t, name, sealed)
			if n := w.dials.Load(); n != 0 {
				t.Errorf("the mail server was dialled %d times", n)
			}
		})
	}
}

func TestASignInThatEndsDuringTheLoginStoresNothing(t *testing.T) {
	for name, call := range signedInCalls {
		for _, end := range standingEnds {
			t.Run(name+", "+end.name, func(t *testing.T) {
				w := newElsewhere(t)
				acts, sealed := w.team(t), w.wasSealed(t)
				ran := w.duringLogin(t, func() error { return end.do(context.WithoutCancel(t.Context()), w) })
				err := call(t.Context(), w, acts)
				ran()
				refused := wantWord(t, "ended while the server answered", err, end.during)
				if !refused.Started || refused.Retry != 0 {
					t.Errorf("started %v, retry %s, want one that had begun, to nobody sent again", refused.Started, refused.Retry)
				}
				w.unwritten(t, end.name, sealed)
			})
		}
	}
}

func TestAReadStandsAsTheWriteDoes(t *testing.T) {
	stands := func(t *testing.T, w *elsewhereWorld, in service.SignedIn) bool {
		t.Helper()
		ok, err := w.svc.SignedInStands(t.Context(), in)
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}
	for _, end := range standingEnds {
		t.Run(end.name, func(t *testing.T) {
			w := newElsewhere(t)
			in := elsewhere(w.ana, dirTeamID)
			if !stands(t, w, in) {
				t.Fatal("it does not stand before anything ended")
			}
			if err := end.do(t.Context(), w); err != nil {
				t.Fatal(err)
			}
			if got := stands(t, w, in); got != end.stands {
				t.Errorf("it stands %v, want %v", got, end.stands)
			}
		})
	}

	w := newElsewhere(t)
	in := elsewhere(w.ana, dirTeamID)
	old, ahead, nobody, nowhere, operators, never := in, in, in, in, in, in
	old.At = in.At.Add(-9 * time.Hour)
	ahead.At = in.At.Add(2 * time.Minute)
	nobody.UserID, nowhere.WorkspaceID, operators.WorkspaceID, never.At = "", "", workspace.OperatorID, time.Time{}
	for name, c := range map[string]struct {
		in   service.SignedIn
		want bool
	}{
		// An act needs a recent sign-in; hearing how one went needs only that
		// nothing ended it.
		"nine hours old": {old, true}, "two minutes ahead": {ahead, false}, "nobody's": {nobody, false},
		"in no workspace": {nowhere, false}, "in the operator's": {operators, false}, "at no moment": {never, false},
	} {
		if got := stands(t, w, c.in); got != c.want {
			t.Errorf("one %s stands %v, want %v", name, got, c.want)
		}
	}
	// What cannot be read is an error, never an answer.
	for _, table := range []string{"users", "workspace_members"} {
		back := w.tableAway(t, table)
		if ok, err := w.svc.SignedInStands(t.Context(), in); err == nil || ok {
			t.Errorf("with %s unread, it stands %v, %v", table, ok, err)
		}
		back()
	}
	w.withholdTeams(t)
	if !stands(t, w, in) {
		t.Error("teams withheld meanwhile ended it")
	}
}

func TestAStopBeforeTheCommitLeavesNothing(t *testing.T) {
	for name, call := range signedInCalls {
		stopped := func(t *testing.T, w *elsewhereWorld, err error, sealed string) {
			t.Helper()
			if refused := wantWord(t, "stopped", err, service.SignedInInterrupted); !refused.Started {
				t.Error("it does not say that it had begun")
			}
			w.unwritten(t, "stopped", sealed)
			if n := w.count(t, `SELECT count(*) FROM extension_state`); n != 0 {
				t.Errorf("%d of the extension's rows were left", n)
			}
			// The writer is nobody's: the same act goes through at once.
			if err := call(t.Context(), w, w.team(t)); err != nil {
				t.Errorf("the same act again: %v (%v)", err, errors.Unwrap(err))
			}
		}
		t.Run(name+", during the login", func(t *testing.T) {
			w := newElsewhere(t)
			ctx, stop := context.WithCancel(t.Context())
			defer stop()
			acts, sealed := w.team(t), w.wasSealed(t)
			ran := w.duringLogin(t, func() error { stop(); return nil })
			err := call(ctx, w, acts)
			ran()
			stopped(t, w, err, sealed)
		})
		t.Run(name+", while it waits for the writer", func(t *testing.T) {
			w := newElsewhere(t)
			ctx, stop := context.WithCancel(t.Context())
			defer stop()
			acts, sealed := w.team(t), w.wasSealed(t)
			err := w.raceTheWrite(t, func() error { return call(ctx, w, acts) }, func(*sql.Tx) { stop() })
			stopped(t, w, err, sealed)
		})
		t.Run(name+", inside the write's check", func(t *testing.T) {
			w := newElsewhere(t)
			ctx, stop := context.WithCancel(t.Context())
			defer stop()
			// The people's clock is read by the check of the sign-in, which
			// after the login is the write's.
			var armed atomic.Bool
			w.users = auth.NewUsersWithClock(w.db, func() time.Time {
				if armed.Swap(false) {
					stop()
				}
				return time.Now()
			}).WithSaltKey(authtest.SaltKey).WithWorkspaceSource(workspace.Platform())
			w.svc, w.registry = w.build(t, w.opts.registry)
			acts, sealed := w.team(t), w.wasSealed(t)
			ran := w.duringLogin(t, func() error { armed.Store(true); return nil })
			err := call(ctx, w, acts)
			ran()
			if armed.Load() {
				t.Fatal("the write never asked how the sign-in stands")
			}
			stopped(t, w, err, sealed)
		})
	}
	t.Run("with the last thing the write does", func(t *testing.T) {
		w := newElsewhere(t)
		ctx, stop := context.WithCancel(t.Context())
		defer stop()
		in := elsewhere(w.ana, dirTeamID)
		in.Beside = func(account.Added) ([]store.ExtensionPut, error) { stop(); return nil, nil }
		_, err := w.proved(t, in).Add(ctx, w.typed("new@mail.example"))
		wantWord(t, "stopped", err, service.SignedInInterrupted)
		if n := w.stored(t, "new@mail.example"); n != 0 {
			t.Errorf("%d mailboxes stored", n)
		}
	})
}

func TestAStopAfterTheCommitIsDone(t *testing.T) {
	for name, call := range signedInCalls {
		w := newElsewhere(t)
		ctx, stop := context.WithCancel(t.Context())
		acts, sealed := w.team(t), w.wasSealed(t)
		committed := false
		w.onceCommitted(func() { committed = true; stop() })
		if err := call(ctx, w, acts); err != nil {
			t.Errorf("%s, stopped once it was written: %v (%v)", name, err, errors.Unwrap(err))
		}
		if !committed || ctx.Err() == nil || w.wasSealed(t) == sealed {
			t.Errorf("%s: committed %v, stopped %v", name, committed, ctx.Err())
		}
	}
}

func TestASignInProvedElsewhereServesOneAct(t *testing.T) {
	// Whatever came of it, a refusal included, and however soon the second is
	// asked: a proof is no session.
	for first, call := range signedInCalls {
		for second, again := range signedInCalls {
			t.Run(first+", then "+second, func(t *testing.T) {
				w := newElsewhere(t)
				acts := w.team(t)
				if err := call(t.Context(), w, acts); err != nil {
					t.Fatalf("the first: %v (%v)", err, errors.Unwrap(err))
				}
				dials, sealed, stored := w.dials.Load(), w.wasSealed(t), w.stored(t, "new@mail.example")
				refused := wantWord(t, "the second", again(t.Context(), w, acts), service.SignedInNotAuthorized)
				if refused.Started || !errors.Is(refused.Err, service.ErrNeedsOwnSession) {
					t.Errorf("the second: started %v, %v", refused.Started, refused.Err)
				}
				if w.dials.Load() != dials || w.wasSealed(t) != sealed || w.stored(t, "new@mail.example") != stored {
					t.Error("the second did something")
				}
			})
		}
	}
	w := newElsewhere(t)
	acts, sealed := w.team(t), w.wasSealed(t)
	_, err := acts.Add(t.Context(), service.SignedInAdd{})
	wantWord(t, "a form with nothing in it", err, service.SignedInInvalidValue)
	_, err = acts.Add(t.Context(), w.typed("new@mail.example"))
	wantWord(t, "the same proof, with a right one", err, service.SignedInNotAuthorized)
	w.unwritten(t, "after a refused act", sealed)
}

func TestTwoAddsSideBySideMakeOneMailbox(t *testing.T) {
	w := newElsewhere(t)
	// Neither login is answered before both were sent, so neither add saw the
	// other's mailbox before it dialled.
	var both sync.WaitGroup
	both.Add(2)
	w.imap.OnLogin(func() { both.Done(); both.Wait() })
	errs := make(chan error, 2)
	for range 2 {
		acts := w.team(t)
		go func() {
			_, err := acts.Add(t.Context(), w.typed("new@mail.example"))
			errs <- err
		}()
	}
	first, second := <-errs, <-errs
	if first == nil {
		first, second = second, first
	}
	if second != nil {
		t.Fatalf("both failed: %v and %v", first, second)
	}
	if refused := wantWord(t, "the second to be written", first, service.SignedInAlreadyAdded); !refused.Started {
		t.Error("it does not say that it had begun")
	}
	if n := w.stored(t, "new@mail.example"); n != 1 {
		t.Errorf("%d mailboxes stored", n)
	}
}

func TestTheSamePasswordTwiceIsStoredTwice(t *testing.T) {
	// Asked again by somebody who never heard how the first went, it is done
	// again, never refused as one the mailbox has.
	w := newElsewhere(t)
	w.imap.SetPassword("hunter3")
	before := w.wasSealed(t)
	for i := range 2 {
		done, err := w.team(t).ReplacePassword(t.Context(), w.box, "hunter3")
		if err != nil || done != (service.SignedInDone{AccountID: w.box, WorkspaceID: dirTeamID}) {
			t.Fatalf("time %d: %+v, %v", i+1, done, err)
		}
		after := w.wasSealed(t)
		if after == before {
			t.Errorf("time %d: nothing was stored", i+1)
		}
		before = after
	}
	if got := w.passwordOf(t, w.box); got != "hunter3" {
		t.Errorf("the stored password is %q", got)
	}
}

func TestAPasswordStoredIsDoneThoughTheMailboxGoesRightAfter(t *testing.T) {
	w := newElsewhere(t)
	acts := w.personal(t)
	w.onceCommitted(func() { w.removeBySQL(t, w.mine, w.ana.UserID) })
	done, err := acts.ReplacePassword(t.Context(), w.mine, "hunter2")
	if err != nil || done.AccountID != w.mine {
		t.Errorf("a password stored, its mailbox removed right after: %+v, %v", done, err)
	}
	if n := w.count(t, `SELECT count(*) FROM accounts WHERE id = ? AND removed_at <> 0`, w.mine); n != 1 {
		t.Error("the mailbox was not removed: the test proved nothing")
	}
}

func TestAPasswordRefusedThroughEitherDoorSpendsOneLimit(t *testing.T) {
	clock := providertest.NewClock(time.Now())
	w := newElsewhere(t, func(o *fixtureOptions) { o.now = clock.Now })
	for i := range service.RefusedPasswordsForTest {
		if i%2 == 0 {
			_, err := w.svc.ReplacePassword(t.Context(), w.ana, w.box, newPassword("wrong"))
			wantCode(t, "signed in here", err, service.CodeBadRequest)
			continue
		}
		_, err := w.team(t).ReplacePassword(t.Context(), w.box, "wrong")
		if refused := wantWord(t, "signed in elsewhere", err, service.SignedInLoginRefused); !refused.Started {
			t.Error("a login refused says that nothing had begun")
		}
	}
	dials := w.dials.Load()
	_, err := w.svc.ReplacePassword(t.Context(), w.ana, w.box, newPassword("hunter2"))
	wantCode(t, "a sixth, signed in here", err, service.CodeRateLimited)
	_, err = w.team(t).ReplacePassword(t.Context(), w.box, "hunter2")
	refused := wantWord(t, "a sixth, signed in elsewhere", err, service.SignedInRateLimited)
	if refused.Started || refused.Retry <= 0 || refused.Retry > time.Minute {
		t.Errorf("a sixth: started %v, retry %s", refused.Started, refused.Retry)
	}
	if n := w.dials.Load() - dials; n != 0 {
		t.Errorf("the mail server was dialled %d times past the bound", n)
	}
	// Another mailbox's is another limit; and this one's ends.
	if _, err := w.personal(t).ReplacePassword(t.Context(), w.mine, "hunter2"); err != nil {
		t.Errorf("another mailbox's: %v", err)
	}
	clock.Advance(refused.Retry)
	if _, err := w.team(t).ReplacePassword(t.Context(), w.box, "hunter2"); err != nil {
		t.Errorf("once the wait was over: %v (%v)", err, errors.Unwrap(err))
	}
}

func TestALoginStoppedBeforeItsAnswerSpendsATryThroughEitherDoor(t *testing.T) {
	// Whoever leaves between the login and its answer would otherwise guess
	// for free.
	clock := providertest.NewClock(time.Now())
	w := newElsewhere(t, func(o *fixtureOptions) { o.now = clock.Now })
	var stop atomic.Pointer[context.CancelFunc]
	silent := providertest.NewScriptedIMAP(t, "* OK [CAPABILITY IMAP4rev1] scripted", func(tag, command string) string {
		if strings.HasPrefix(command, "LOGIN") {
			(*stop.Load())()
			return ""
		}
		return tag + " OK done\r\n"
	})
	host, port := splitHostPort(t, silent.Addr)
	w.exec(t, `UPDATE accounts SET imap_host = ?, imap_port = ? WHERE id = ?`, host, port, w.box)
	form := w.typed("new@mail.example")
	form.Servers.IMAPHost, form.Servers.IMAPPort = host, port
	session := w.passwordAccount(t, "new@mail.example")
	session.IMAPHost, session.IMAPPort, session.WorkspaceID = host, port, dirTeamID
	stopped := func(do func(ctx context.Context) error) error {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		stop.Store(&cancel)
		return do(ctx)
	}
	logins := func() (n int) {
		for _, c := range silent.Commands() {
			if strings.HasPrefix(c, "LOGIN") {
				n++
			}
		}
		return n
	}

	for i := range service.RefusedPasswordsForTest {
		acts := w.team(t)
		err := stopped(func(ctx context.Context) error {
			if i%2 == 0 {
				_, err := acts.ReplacePassword(ctx, w.box, "guess")
				wantWord(t, "a new password, stopped", err, service.SignedInInterrupted)
				return err
			}
			_, err := w.svc.ReplacePassword(ctx, w.ana, w.box, newPassword("guess"))
			return err
		})
		if err == nil {
			t.Fatal("a login never answered stored a password")
		}
	}
	sent := logins()
	_, err := w.team(t).ReplacePassword(t.Context(), w.box, "guess")
	wantWord(t, "a sixth new password", err, service.SignedInRateLimited)

	for i := range service.RefusedPasswordsForTest {
		acts := w.team(t)
		err := stopped(func(ctx context.Context) error {
			if i%2 == 0 {
				_, err := acts.Add(ctx, form)
				return err
			}
			_, err := w.svc.AddAccount(ctx, w.ana, keyed(w.ana, session))
			return err
		})
		if err == nil {
			t.Fatal("a login never answered added a mailbox")
		}
	}
	if n := logins() - sent; sent != service.RefusedPasswordsForTest || n != service.RefusedPasswordsForTest {
		t.Fatalf("%d and %d logins sent: the test does not stop what it means to", sent, n)
	}
	// The person's own bucket is empty too by now; the login's is what waits
	// longer.
	_, err = w.team(t).Add(t.Context(), form)
	wantWord(t, "a sixth add", err, service.SignedInRateLimited)
	_, err = w.svc.AddAccount(t.Context(), w.ana, keyed(w.ana, session))
	wantCode(t, "a sixth add, signed in here", err, service.CodeRateLimited)
	if n := logins(); n != 2*service.RefusedPasswordsForTest {
		t.Errorf("%d logins sent past the bound", n)
	}
}

func TestTheSixthWrongAddForOneAddressAsksItsMailServerNothing(t *testing.T) {
	clock := providertest.NewClock(time.Now())
	w := newElsewhere(t, func(o *fixtureOptions) { o.now = clock.Now })
	wrong := w.typed("new@mail.example")
	wrong.Password = "wrong"
	for i := range service.RefusedPasswordsForTest {
		_, err := w.team(t).Add(t.Context(), wrong)
		if refused := wantWord(t, fmt.Sprintf("wrong add %d", i+1), err, service.SignedInLoginRefused); !refused.Started || refused.Retry != 0 {
			t.Errorf("wrong add %d: started %v, retry %s", i+1, refused.Started, refused.Retry)
		}
	}
	dials := w.dials.Load()
	// Right as it is now, however the address is spelt and whoever else asks:
	// the bucket is the login's.
	bea := w.followed(t, "bea@example.com")
	w.apply(t, document("bea@example.com", 1))
	spelt := w.typed("new@mail.example")
	loud := strings.ToUpper(*spelt.LoginUser)
	spelt.LoginUser = &loud
	for what, do := range map[string]func() error{
		"the same person":        func() error { _, err := w.team(t).Add(t.Context(), w.typed("new@mail.example")); return err },
		"the login in capitals":  func() error { _, err := w.team(t).Add(t.Context(), spelt); return err },
		"another mailbox's name": func() error { _, err := w.team(t).Add(t.Context(), w.typed("other@mail.example")); return err },
		"somebody else, in their own workspace": func() error {
			_, err := w.proved(t, elsewhere(bea, personalOf("bea@example.com"))).Add(t.Context(), w.typed("new@mail.example"))
			return err
		},
	} {
		refused := wantWord(t, what, do(), service.SignedInRateLimited)
		if refused.Started || refused.Retry <= 0 || refused.Retry > time.Minute {
			t.Errorf("%s: started %v, retry %s", what, refused.Started, refused.Retry)
		}
	}
	if n := w.dials.Load() - dials; n != 0 {
		t.Errorf("the mail server was dialled %d times past the bound", n)
	}
	other := w.typed("new@mail.example")
	other.LoginUser = nil
	_, err := w.team(t).Add(t.Context(), other)
	wantWord(t, "another login at the server, refused by it", err, service.SignedInLoginRefused)
	clock.Advance(time.Minute)
	if _, err := w.team(t).Add(t.Context(), w.typed("new@mail.example")); err != nil {
		t.Errorf("a minute later: %v (%v)", err, errors.Unwrap(err))
	}
}

func TestAPersonsWrongLoginsCountTogetherOverEveryServerTheyTry(t *testing.T) {
	clock := providertest.NewClock(time.Now())
	w := newElsewhere(t, func(o *fixtureOptions) { o.now = clock.Now })
	// Two mailboxes' new passwords, and adds at two servers, each as somebody
	// else: no bucket but the person's holds more than two of them.
	for i := range service.RefusedLoginsForTest {
		var err error
		switch i {
		case 0:
			_, err = w.team(t).ReplacePassword(t.Context(), w.box, "wrong")
		case 1:
			_, err = w.personal(t).ReplacePassword(t.Context(), w.mine, "wrong")
		default:
			form := w.typed(fmt.Sprintf("box%d@mail.example", i))
			form.LoginUser = nil
			if i%2 == 0 {
				form.Servers.IMAPHost = "localhost"
			}
			_, err = w.team(t).Add(t.Context(), form)
		}
		wantWord(t, fmt.Sprintf("wrong login %d", i+1), err, service.SignedInLoginRefused)
	}
	dials := w.dials.Load()
	_, err := w.team(t).Add(t.Context(), w.typed("right@mail.example"))
	wantWord(t, "an eleventh, at a login nobody tried", err, service.SignedInRateLimited)
	_, err = w.team(t).ReplacePassword(t.Context(), w.box, "hunter2")
	wantWord(t, "an eleventh, of a mailbox that refused one", err, service.SignedInRateLimited)
	_, err = w.svc.ReplacePassword(t.Context(), w.ana, w.mine, newPassword("hunter2"))
	wantCode(t, "an eleventh, signed in here", err, service.CodeRateLimited)
	if n := w.dials.Load() - dials; n != 0 {
		t.Errorf("a mail server was dialled %d times past the bound", n)
	}
	bea := w.followed(t, "bea@example.com")
	w.apply(t, document("bea@example.com", 1))
	if _, err := w.proved(t, elsewhere(bea, personalOf("bea@example.com"))).Add(t.Context(), w.typed("right@mail.example")); err != nil {
		t.Errorf("somebody else: %v (%v)", err, errors.Unwrap(err))
	}
}

func TestGuessingThroughAddsNeverKeepsAnOwnerFromGivingANewPassword(t *testing.T) {
	w := newElsewhere(t)
	bea := w.followed(t, "bea@example.com")
	w.apply(t, document("bea@example.com", 1))
	guesser := elsewhere(bea, personalOf("bea@example.com"))
	guess := w.typed("ana@mail.example")
	guess.Password = "guess"
	for range service.RefusedPasswordsForTest {
		_, err := w.proved(t, guesser).Add(t.Context(), guess)
		wantWord(t, "a guess", err, service.SignedInLoginRefused)
	}
	_, err := w.proved(t, guesser).Add(t.Context(), guess)
	wantWord(t, "a sixth guess", err, service.SignedInRateLimited)
	// Ana's mailbox signs in as the login Bea guessed at, at that server.
	if _, err := w.personal(t).ReplacePassword(t.Context(), w.mine, "hunter2"); err != nil {
		t.Errorf("its owner's new password, signed in elsewhere: %v (%v)", err, errors.Unwrap(err))
	}
	if _, err := w.svc.ReplacePassword(t.Context(), w.ana, w.mine, newPassword("hunter2")); err != nil {
		t.Errorf("its owner's new password, signed in here: %v", err)
	}
}

func TestANewPasswordInAClosedTeamIsTeamClosedAndDialsNothing(t *testing.T) {
	// A closed team's mailboxes are not found, to its owners too: what says so
	// is the team, asked before the mailbox and again when it is not found.
	t.Run("closed before", func(t *testing.T) {
		w := newElsewhere(t)
		w.closeTeam(t, dirTeamID)
		_, err := w.team(t).ReplacePassword(t.Context(), w.box, "hunter2")
		wantWord(t, "a new password", err, service.SignedInTeamClosed)
		if n := w.dials.Load(); n != 0 {
			t.Errorf("the mail server was dialled %d times", n)
		}
		// Its own workspace alone is spoken of: the same mailbox, asked for in
		// another one, is not found.
		_, err = w.personal(t).ReplacePassword(t.Context(), w.box, "hunter2")
		wantWord(t, "the mailbox, in her own workspace", err, service.SignedInNotFound)
	})
	t.Run("closed while the directory is asked", func(t *testing.T) {
		w := newElsewhere(t)
		w.hook.answerWith(func(ctx context.Context, _ service.FreshAct) error {
			_, err := w.svc.CloseTeam(ctx, dirTeamID)
			return err
		})
		_, err := w.team(t).ReplacePassword(t.Context(), w.box, "hunter2")
		wantWord(t, "a new password", err, service.SignedInTeamClosed)
		if n := w.dials.Load(); n != 0 {
			t.Errorf("the mail server was dialled %d times", n)
		}
	})
	t.Run("where teams are withheld", func(t *testing.T) {
		w := newElsewhere(t)
		w.withholdTeams(t)
		_, err := w.team(t).ReplacePassword(t.Context(), w.box, "hunter2")
		wantWord(t, "a new password", err, service.SignedInTeamWithheld)
		_, err = w.team(t).Add(t.Context(), w.typed("new@mail.example"))
		wantWord(t, "an add", err, service.SignedInTeamWithheld)
		if n := w.dials.Load(); n != 0 {
			t.Errorf("the mail server was dialled %d times", n)
		}
	})
}

func TestAFaultAfterTheCommitIsStillAnAdd(t *testing.T) {
	w := newElsewhere(t)
	w.gate.whenTold(func(context.Context, service.LinkAttempt) { panic("quoting support@mail.example") })
	done, err := w.team(t).Add(t.Context(), w.typed("new@mail.example"))
	if err != nil || done.WorkspaceID != dirTeamID || done.AccountID == "" {
		t.Errorf("signed in elsewhere: %+v, %v", done, err)
	}
	req := w.passwordAccount(t, "desk@mail.example")
	req.WorkspaceID = dirTeamID
	if _, err := w.svc.AddAccount(t.Context(), w.ana, keyed(w.ana, req)); err != nil {
		t.Errorf("signed in here: %v", err)
	}
	for _, email := range []string{"new@mail.example", "desk@mail.example"} {
		if n := w.stored(t, email); n != 1 {
			t.Errorf("%s is stored %d times", email, n)
		}
	}
	if _, told := w.gate.take(); len(told) != 2 {
		t.Errorf("the gate was told %d times: the test proved nothing", len(told))
	}
	w.warned(t, []string{"what follows a link failed", "panic=string"}, "quoting", "support@")
}

func TestNothingWrongEverReachesTheMailServer(t *testing.T) {
	w := newElsewhere(t)
	oauth, err := w.svc.AddAccount(t.Context(), w.ana, keyed(w.ana, service.AddAccountRequest{Email: "ana@gmail.com",
		Provider: "gmail", Flow: "loopback", WorkspaceID: dirTeamID}))
	if err != nil {
		// No client serves a session here: a row of the kind is enough.
		oauth.Account.ID = "acc_00000000000000fe"
		if _, err := w.repo.Create(t.Context(), account.Account{ID: oauth.Account.ID, WorkspaceID: dirTeamID,
			Email: "ana@gmail.com", Provider: provider.KindGmail, AuthKind: "oauth2", IMAPHost: "imap.gmail.com", IMAPPort: 993,
			SMTPHost: "smtp.gmail.com", SMTPPort: 465, SMTPTLS: "implicit", LoginUser: "ana@gmail.com"}, w.ana.UserID); err != nil {
			t.Fatal(err)
		}
	}
	gone := w.behindTheDoor(t, w.teamBox(t, dirTeamID, w.ana.UserID, "gone@mail.example"))
	w.removed(t, w.ana, gone)
	bea := w.followed(t, "bea@example.com")
	w.apply(t, document("bea@example.com", 1, inTeam(workspace.RoleMember, 1)))
	keyless := w.keyless(t, "cy@example.com")
	w.exec(t, `INSERT INTO user_identities(issuer, subject, user_id, created_at) VALUES (?, ?, ?, 100)`,
		dirIssuer, subjectOf("cy@example.com"), keyless.UserID)
	w.apply(t, document("cy@example.com", 1, inTeam(workspace.RoleAdmin, 1)))
	w.hook.take()
	w.gate.take()

	form := func(change func(*service.SignedInAdd)) service.SignedInAdd {
		f := w.typed("new@mail.example")
		change(&f)
		return f
	}
	text := func(s string) service.SignedInAdd {
		return form(func(f *service.SignedInAdd) { f.SyncConsentVersion = &s })
	}
	login := func(s string) service.SignedInAdd {
		return form(func(f *service.SignedInAdd) { f.LoginUser = &s })
	}
	server := func(change func(*service.MailServers)) service.SignedInAdd {
		return form(func(f *service.SignedInAdd) { change(f.Servers) })
	}
	in := elsewhere(w.ana, dirTeamID)
	at := func(d time.Duration) service.SignedIn {
		moved := in
		moved.At = in.At.Add(d)
		return moved
	}
	current := w.consent().Sync
	for _, c := range []struct {
		name string
		in   service.SignedIn
		form service.SignedInAdd
		word service.SignedInRefusal
	}{
		{"an old text", in, text("2020-01-first"), service.SignedInNotCurrentText},
		{"an empty text", in, text(""), service.SignedInNotCurrentText},
		{"the text with a space after it", in, text(current + " "), service.SignedInNotCurrentText},
		{"no address", in, form(func(f *service.SignedInAdd) { f.Email = "" }), service.SignedInInvalidValue},
		{"no address at all", in, form(func(f *service.SignedInAdd) { f.Email = "nobody" }), service.SignedInInvalidValue},
		{"an address with a name", in, form(func(f *service.SignedInAdd) { f.Email = "New <new@mail.example>" }), service.SignedInInvalidValue},
		{"an address too long", in, form(func(f *service.SignedInAdd) { f.Email = strings.Repeat("a", 320) + "@mail.example" }), service.SignedInInvalidValue},
		{"no password", in, form(func(f *service.SignedInAdd) { f.Password = "" }), service.SignedInInvalidValue},
		{"a password too long", in, form(func(f *service.SignedInAdd) { f.Password = strings.Repeat("é", 2049) }), service.SignedInInvalidValue},
		{"no provider", in, form(func(f *service.SignedInAdd) { f.Provider = "" }), service.SignedInInvalidValue},
		{"Gmail, with a password", in, form(func(f *service.SignedInAdd) { f.Provider = "gmail" }), service.SignedInInvalidValue},
		{"a Gmail address on another server", in, form(func(f *service.SignedInAdd) { f.Email = "new@gmail.com" }), service.SignedInInvalidValue},
		{"Gmail's own server", in, server(func(m *service.MailServers) { m.IMAPHost = "imap.gmail.com" }), service.SignedInInvalidValue},
		{"no servers", in, form(func(f *service.SignedInAdd) { f.Servers = nil }), service.SignedInInvalidValue},
		{"iCloud with servers", in, form(func(f *service.SignedInAdd) { f.Provider = "icloud" }), service.SignedInInvalidValue},
		{"iCloud as somebody without a domain", in, form(func(f *service.SignedInAdd) {
			name := "new"
			f.Provider, f.Servers, f.LoginUser = "icloud", nil, &name
		}), service.SignedInInvalidValue},
		{"no IMAP server", in, server(func(m *service.MailServers) { m.IMAPHost = "" }), service.SignedInInvalidValue},
		{"a blank SMTP server", in, server(func(m *service.MailServers) { m.SMTPHost = "  " }), service.SignedInInvalidValue},
		{"a server's name too long", in, server(func(m *service.MailServers) { m.IMAPHost = strings.Repeat("a", 254) }), service.SignedInInvalidValue},
		{"port 0", in, server(func(m *service.MailServers) { m.IMAPPort = 0 }), service.SignedInInvalidValue},
		{"port 65536", in, server(func(m *service.MailServers) { m.SMTPPort = 65536 }), service.SignedInInvalidValue},
		{"no TLS", in, server(func(m *service.MailServers) { m.SMTPTLS = "" }), service.SignedInInvalidValue},
		{"an empty login", in, login(""), service.SignedInInvalidValue},
		{"a blank login", in, login(" \t"), service.SignedInInvalidValue},
		{"a name with a line break", in, form(func(f *service.SignedInAdd) { f.DisplayName = "a\nb" }), service.SignedInInvalidValue},
		{"a name too long", in, form(func(f *service.SignedInAdd) { f.DisplayName = strings.Repeat("a", 201) }), service.SignedInInvalidValue},
		{"a sign-in eleven minutes old", at(-11 * time.Minute), w.typed("new@mail.example"), service.SignedInReauthRequired},
		{"one that would be too old once the login is over", at(-9*time.Minute - 30*time.Second), w.typed("new@mail.example"), service.SignedInReauthRequired},
		{"one two minutes ahead", at(2 * time.Minute), w.typed("new@mail.example"), service.SignedInReauthRequired},
		{"somebody with no account key", elsewhere(keyless, dirTeamID), w.typed("new@mail.example"), service.SignedInNoAccountKey},
		{"a member", elsewhere(bea, dirTeamID), w.typed("new@mail.example"), service.SignedInNotAuthorized},
		{"an address the team has", in, form(func(f *service.SignedInAdd) { f.Email = "Support@mail.example" }), service.SignedInAlreadyAdded},
		{"an address the team removed", in, form(func(f *service.SignedInAdd) { f.Email = "gone@mail.example" }), service.SignedInAlreadyAdded},
	} {
		_, err := w.proved(t, c.in).Add(t.Context(), c.form)
		// A duplicate is found where the registry begins, right before it
		// would dial.
		if refused := wantWord(t, c.name, err, c.word); refused.Started != (c.word == service.SignedInAlreadyAdded) {
			t.Errorf("%s: started %v", c.name, refused.Started)
		}
		if n := w.dials.Swap(0); n != 0 {
			t.Errorf("%s: the mail server was dialled %d times", c.name, n)
		}
	}

	for _, c := range []struct {
		name, id, password string
		in                 service.SignedIn
		word               service.SignedInRefusal
	}{
		{"an empty password", w.box, "", in, service.SignedInInvalidValue},
		{"a password too long", w.box, strings.Repeat("a", 4097), in, service.SignedInInvalidValue},
		{"a mailbox that signs in with its provider", oauth.Account.ID, "hunter2", in, service.SignedInStateChanged},
		{"no mailbox", "acc_ffffffffffffffff", "hunter2", in, service.SignedInNotFound},
		{"a removed mailbox", gone, "hunter2", in, service.SignedInNotFound},
		{"a member holding nothing", w.box, "hunter2", elsewhere(bea, dirTeamID), service.SignedInNotFound},
		{"a sign-in eleven minutes old", w.box, "hunter2", at(-11 * time.Minute), service.SignedInReauthRequired},
	} {
		_, err := w.proved(t, c.in).ReplacePassword(t.Context(), c.id, c.password)
		if refused := wantWord(t, "a new password: "+c.name, err, c.word); refused.Started {
			t.Errorf("a new password: %s: it had begun", c.name)
		}
		if n := w.dials.Swap(0); n != 0 {
			t.Errorf("a new password: %s: the mail server was dialled %d times", c.name, n)
		}
	}
	if n := w.stored(t, "new@mail.example"); n != 0 {
		t.Errorf("%d mailboxes stored", n)
	}
	// The same form, wrong in nothing.
	if _, err := w.proved(t, in).Add(t.Context(), w.typed("new@mail.example")); err != nil {
		t.Errorf("right in everything: %v (%v)", err, errors.Unwrap(err))
	}
}

func TestAServerOnThisMachineIsAValueRefusedBeforeItIsDialled(t *testing.T) {
	w := newElsewhere(t, func(o *fixtureOptions) { o.strictHosts = true })
	_, err := w.team(t).Add(t.Context(), w.typed("new@mail.example"))
	wantWord(t, "a mail server on loopback", err, service.SignedInInvalidValue)
	if !errors.Is(err, account.ErrPrivateHost) {
		t.Errorf("its cause: %v", errors.Unwrap(err))
	}
	if n := w.dials.Load(); n != 0 {
		t.Errorf("it was dialled %d times", n)
	}
}

func TestTheDirectoryAndTheGateAreAskedOfSomebodySignedInElsewhere(t *testing.T) {
	w := newElsewhere(t)
	if _, err := w.team(t).Add(t.Context(), w.typed("new@mail.example")); err != nil {
		t.Fatal(errors.Unwrap(err))
	}
	want := service.LinkAttempt{ActorID: w.ana.UserID, WorkspaceID: dirTeamID, Team: true, Way: service.LinkByAddress}
	if asked, told := w.gate.take(); !slices.Equal(asked, []service.LinkAttempt{want}) || !slices.Equal(told, asked) {
		t.Errorf("the gate was asked %+v and told %+v", asked, told)
	}
	if _, err := w.team(t).ReplacePassword(t.Context(), w.box, "hunter2"); err != nil {
		t.Fatal(errors.Unwrap(err))
	}
	if asked := w.hook.take(); len(asked) != 2 || asked[0].Kind != service.FreshLink || asked[1].Kind != service.FreshReauthorize ||
		asked[0].ActorID != w.ana.UserID || asked[1].ActorID != w.ana.UserID || asked[1].AccountID != w.box {
		t.Errorf("the hook was asked %+v", asked)
	}
	// Her own mailboxes ask the directory nothing, and the gate of an add.
	if _, err := w.personal(t).Add(t.Context(), w.typed("new@mail.example")); err != nil {
		t.Fatal(errors.Unwrap(err))
	}
	if _, err := w.personal(t).ReplacePassword(t.Context(), w.mine, "hunter2"); err != nil {
		t.Fatal(errors.Unwrap(err))
	}
	if asked := w.hook.take(); len(asked) != 0 {
		t.Errorf("her own mailboxes asked %+v", asked)
	}
	if asked, _ := w.gate.take(); len(asked) != 1 || asked[0].Team || asked[0].WorkspaceID != personalOf("ana@example.com") {
		t.Errorf("her own add asked the gate %+v", asked)
	}

	dials := w.dials.Load()
	down := errors.New("the directory is down")
	full := &service.Error{Code: service.CodeConflict, Message: "no place left", Retry: time.Minute, Err: errors.New("no place")}
	for _, c := range []struct {
		name       string
		hook, gate error
		word       service.SignedInRefusal
		retry      time.Duration
		cause      error
	}{
		{"the directory not reached", down, nil, service.SignedInMembershipsUnconfirmed, 30 * time.Second, down},
		{"the gate not reached", nil, down, service.SignedInMembershipsUnconfirmed, 30 * time.Second, down},
		// What it means is whoever set it to say.
		{"the gate's own refusal", nil, full, service.SignedInGate, time.Minute, full.Err},
		{"a gate that speaks of somebody inactive", nil, service.E(service.CodeUnauthorized, "no", service.ErrActorInactive),
			service.SignedInGate, 0, service.ErrActorInactive},
		{"the directory saying she is gone", service.E(service.CodeUnauthorized, "no", service.ErrActorInactive), nil,
			service.SignedInAccountInactive, 0, service.ErrActorInactive},
	} {
		w.hook.answerWith(func(context.Context, service.FreshAct) error { return c.hook })
		w.gate.answerWith(func(context.Context, service.LinkAttempt) error { return c.gate })
		_, err := w.team(t).Add(t.Context(), w.typed("other@mail.example"))
		refused := wantWord(t, c.name, err, c.word)
		if refused.Started || refused.Retry != c.retry || !errors.Is(err, c.cause) {
			t.Errorf("%s: started %v, retry %s, cause %v", c.name, refused.Started, refused.Retry, refused.Err)
		}
	}
	w.hook.answerWith(nil)
	// An answer that ended her place, before any mail server is asked.
	w.gate.answerWith(nil)
	for name, call := range signedInCalls {
		for _, end := range standingEnds {
			w := newElsewhere(t)
			sealed := w.wasSealed(t)
			w.hook.answerWith(func(ctx context.Context, _ service.FreshAct) error { return end.do(ctx, w) })
			refused := wantWord(t, name+", its directory saying: "+end.name, call(t.Context(), w, w.team(t)), end.word)
			if n := w.dials.Load(); n != 0 || refused.Started {
				t.Errorf("%s, %s: the mail server was dialled %d times, started %v", name, end.name, n, refused.Started)
			}
			w.unwritten(t, end.name, sealed)
		}
	}
	if n := w.dials.Load() - dials; n != 0 {
		t.Errorf("the mail server was dialled %d times", n)
	}
}

func TestAnAddWithNoTextInATeamIsLinkedWithItsSyncOff(t *testing.T) {
	w := newElsewhere(t)
	current := w.consent().Sync
	for name, c := range map[string]struct {
		email string
		text  *string
		by    string
	}{
		"no text":          {"off@mail.example", nil, ""},
		"the current text": {"on@mail.example", &current, w.ana.UserID},
	} {
		form := w.typed(c.email)
		form.SyncConsentVersion = c.text
		done, err := w.team(t).Add(t.Context(), form)
		if err != nil {
			t.Fatalf("%s: %v (%v)", name, err, errors.Unwrap(err))
		}
		a := w.stateOfAccount(t, done.AccountID)
		if (a.SyncConsent.At != 0) != (c.text != nil) || a.SyncConsent.By != c.by || a.State != account.StateActive {
			t.Errorf("%s: state %s, its team's consent %+v", name, a.State, a.SyncConsent)
		}
		if got := w.eligible(t, done.AccountID); got != (c.text != nil) {
			t.Errorf("%s: it may sync %v", name, got)
		}
	}
}

func TestATextSaysNothingOfAWorkspaceToWhoeverMayNotLinkThere(t *testing.T) {
	// A word about the text is told only to somebody whose place allows the
	// link: to anybody else it would say that the workspace exists, and
	// whether it is a team, or hide why they are refused.
	w := newElsewhere(t)
	bea := w.followed(t, "bea@example.com")
	w.apply(t, document("bea@example.com", 1))
	cy := w.followed(t, "cy@example.com")
	w.apply(t, document("cy@example.com", 1, inTeam(workspace.RoleMember, 1)))
	hers := personalOf("ana@example.com")
	current := w.consent().Sync
	asked := func(what string, in service.SignedIn, word service.SignedInRefusal, why error) {
		t.Helper()
		for _, text := range []*string{nil, new(""), new("2020-01-first"), &current} {
			form, name := w.typed("new@mail.example"), what+", with no text"
			if form.SyncConsentVersion = text; text != nil {
				name = fmt.Sprintf("%s, with the text %q", what, *text)
			}
			_, err := w.proved(t, in).Add(t.Context(), form)
			refused := wantWord(t, name, err, word)
			if why != nil && said(refused.Err) != said(why) {
				t.Errorf("%s: it says %q, want %q", name, said(refused.Err), said(why))
			}
		}
	}
	_, err := w.proved(t, elsewhere(bea, "nowhere")).Add(t.Context(), w.typed("new@mail.example"))
	nowhere := wantWord(t, "a workspace that is not there", err, service.SignedInNotFound).Err
	asked("a workspace that is not there", elsewhere(bea, "nowhere"), service.SignedInNotFound, nowhere)
	asked("somebody outside the team", elsewhere(bea, dirTeamID), service.SignedInNotFound, nowhere)
	asked("another person's own workspace", elsewhere(bea, hers), service.SignedInNotFound, nowhere)
	asked("a member of the team", elsewhere(cy, dirTeamID), service.SignedInNotAuthorized, nil)
	w.closeTeam(t, dirTeamID)
	asked("a closed team's owner", elsewhere(w.ana, dirTeamID), service.SignedInTeamClosed, nil)
	asked("somebody outside the closed team", elsewhere(bea, dirTeamID), service.SignedInNotFound, nowhere)
	if n := w.dials.Load(); n != 0 {
		t.Errorf("the mail server was dialled %d times", n)
	}
}

func TestATextSentInAPersonalWorkspaceIsRefusedEvenEmpty(t *testing.T) {
	w := newElsewhere(t)
	for _, text := range []string{"", " ", w.consent().Sync, "2020-01-first"} {
		form := w.typed("new@mail.example")
		form.SyncConsentVersion = &text
		_, err := w.personal(t).Add(t.Context(), form)
		wantWord(t, fmt.Sprintf("the text %q", text), err, service.SignedInInvalidValue)
	}
	if n := w.dials.Load(); n != 0 || w.stored(t, "new@mail.example") != 0 {
		t.Errorf("the mail server was dialled %d times", n)
	}
	if _, err := w.personal(t).Add(t.Context(), w.typed("new@mail.example")); err != nil {
		t.Errorf("no text: %v (%v)", err, errors.Unwrap(err))
	}
}

func TestAMailboxAddedByAPersonSignedInElsewhereHasNoKeyAndIsTheirs(t *testing.T) {
	w := newElsewhere(t)
	in := elsewhere(w.ana, dirTeamID)
	var beside account.Added
	in.Beside = func(a account.Added) ([]store.ExtensionPut, error) {
		beside = a
		return []store.ExtensionPut{{Extension: "ext", Key: "added/" + a.AccountID, Value: []byte("{}")}}, nil
	}
	form := w.typed("new@mail.example")
	form.DisplayName = " Desk "
	done, err := w.proved(t, in).Add(t.Context(), form)
	if err != nil {
		t.Fatalf("%v (%v)", err, errors.Unwrap(err))
	}
	if done.WorkspaceID != dirTeamID || beside.AccountID != done.AccountID || beside.WorkspaceID != dirTeamID || beside.At.IsZero() {
		t.Errorf("done %+v, beside it %+v", done, beside)
	}
	if n := w.count(t, `SELECT count(*) FROM extension_state WHERE extension = 'ext' AND key = ?`, "added/"+done.AccountID); n != 1 {
		t.Errorf("%d rows of the extension's kept beside it", n)
	}
	if n := w.count(t, `SELECT (SELECT count(*) FROM mailbox_keys WHERE account_id = ?1) +
		(SELECT count(*) FROM mailbox_grants WHERE account_id = ?1)`, done.AccountID); n != 0 {
		t.Errorf("%d keys and grants for a mailbox no browser made one for", n)
	}
	shown := accessOf(t, w.fixture, w.ana, done.AccountID)
	if !shown.Access.Read || !shown.Access.Act || !shown.Access.Send || !shown.Access.Manage || shown.MailboxKey != nil ||
		shown.DisplayName != "Desk" || !w.readsNow(t, done.AccountID, w.ana.UserID) {
		t.Errorf("its linker is shown %+v", shown)
	}
	if a := w.stateOfAccount(t, done.AccountID); a.LinkedBy != w.ana.UserID || w.passwordOf(t, done.AccountID) != "hunter2" {
		t.Errorf("linked by %q", a.LinkedBy)
	}

	// What an extension cannot keep beside it is no mailbox.
	in.Beside = func(account.Added) ([]store.ExtensionPut, error) { return nil, errors.New("no room") }
	_, err = w.proved(t, in).Add(t.Context(), w.typed("other@mail.example"))
	if refused := wantWord(t, "with nowhere to keep what goes beside it", err, service.SignedInAppFailed); !refused.Started {
		t.Error("it does not say that it had begun")
	}
	if n := w.stored(t, "other@mail.example"); n != 0 {
		t.Errorf("%d mailboxes stored", n)
	}
}

func TestAProofIsOnlyThePersonsItWasMadeFor(t *testing.T) {
	// The acts read it as an argument: a person acting through an extension
	// without one, or anybody beside somebody else's, is refused.
	w := newElsewhere(t)
	bea := w.followed(t, "bea@example.com")
	w.apply(t, document("bea@example.com", 1, inTeam(workspace.RoleAdmin, 1)))
	person := func(p service.Principal) service.Principal {
		return service.Principal{Kind: auth.KindPerson, UserID: p.UserID, Scope: auth.ScopeAdmin}
	}
	in := elsewhere(w.ana, dirTeamID)
	for name, p := range map[string]service.Principal{
		"somebody else acting through an extension": person(bea), "a session beside it, hers": w.ana,
		"a session, somebody else's": bea, "the operator": admin(), "a person who is nobody": person(service.Principal{}),
	} {
		for act, err := range service.SomebodyElsesProofForTest(t.Context(), w.svc, p, in, w.box) {
			if !errors.Is(err, service.ErrNeedsOwnSession) {
				t.Errorf("%s, by %s: %v, want ErrNeedsOwnSession", act, name, err)
			}
		}
	}
	if n := w.dials.Load(); n != 0 {
		t.Errorf("the mail server was dialled %d times", n)
	}
}

func TestSomebodySignedInElsewhereIsSomebodyHereInAWorkspaceOfPeople(t *testing.T) {
	w := newElsewhere(t)
	in := elsewhere(w.ana, dirTeamID)
	nobody, unknown, nowhere, operators, never := in, in, in, in, in
	nobody.UserID, unknown.UserID, nowhere.WorkspaceID, operators.WorkspaceID, never.At =
		"", "usr_ffffffffffffffff", "", workspace.OperatorID, time.Time{}
	for name, c := range map[string]struct {
		in   service.SignedIn
		word service.SignedInRefusal
	}{
		"nobody": {nobody, service.SignedInAccountInactive}, "somebody unknown": {unknown, service.SignedInAccountInactive},
		"no workspace": {nowhere, service.SignedInNotFound}, "the operator's": {operators, service.SignedInNotFound},
		"no moment": {never, service.SignedInReauthRequired},
	} {
		acts, err := w.svc.ActSignedIn(t.Context(), c.in)
		if refused := wantWord(t, name, err, c.word); refused.Started || acts != nil {
			t.Errorf("%s: started %v, acts %v", name, refused.Started, acts)
		}
	}
	back := w.tableAway(t, "users")
	_, err := w.svc.ActSignedIn(t.Context(), in)
	wantWord(t, "a database that cannot be read", err, service.SignedInTryAgain)
	back()
	ctx, stop := context.WithCancel(t.Context())
	stop()
	_, err = w.svc.ActSignedIn(ctx, in)
	wantWord(t, "nobody waiting", err, service.SignedInInterrupted)
}

func TestMailboxesHeldAreTheLiveAndTheRemovedUntilDeletedForGood(t *testing.T) {
	w := newElsewhere(t)
	w.removed(t, w.ana, w.mine)
	ask := []string{w.box, w.mine, "acc_ffffffffffffffff", "", `"],["`}
	held, err := w.svc.MailboxesHeld(t.Context(), ask)
	if err != nil || len(held) != 2 || !held[w.box] || !held[w.mine] {
		t.Errorf("held: %v, %v", held, err)
	}
	if err := w.svc.PurgeAccount(t.Context(), w.ana, w.mine, service.PurgeAccountRequest{Confirm: w.mine}); err != nil {
		t.Fatal(err)
	}
	if held, err := w.svc.MailboxesHeld(t.Context(), ask); err != nil || len(held) != 1 || !held[w.box] {
		t.Errorf("once one was deleted for good: %v, %v", held, err)
	}
	if held, err := w.svc.MailboxesHeld(t.Context(), nil); err != nil || len(held) != 0 {
		t.Errorf("of none: %v, %v", held, err)
	}
	defer w.accountsAway(t)()
	if held, err := w.svc.MailboxesHeld(t.Context(), ask); err == nil {
		t.Errorf("with nothing to read: %v, and no error", held)
	}
}

func TestPeopleHeldAreWhoeverStillHasAnAccountWhereverTheySignIn(t *testing.T) {
	w := newElsewhere(t)
	// One the directory knows, one who signs in nowhere but here, and one
	// suspended: an account in any state is one.
	bea, cy := w.followed(t, "bea@example.com"), w.person(t, "cy@example.com", auth.RoleMember)
	w.apply(t, document("bea@example.com", 1))
	if _, err := w.svc.SuspendPerson(t.Context(), cy.UserID); err != nil {
		t.Fatal(err)
	}
	ask := []string{w.ana.UserID, bea.UserID, cy.UserID, "usr_ffffffffffffffff", "", `"],["`}
	held, err := w.svc.PeopleHeld(t.Context(), ask)
	if err != nil || len(held) != 3 || !held[w.ana.UserID] || !held[bea.UserID] || !held[cy.UserID] {
		t.Errorf("held: %v, %v", held, err)
	}
	if _, err := w.svc.DeleteUser(t.Context(), admin(), service.CloseUserRequest{Email: "bea@example.com", Force: true}); err != nil {
		t.Fatal(err)
	}
	// Her account is gone, though the directory still knows of her.
	if subjects, err := w.svc.DirectorySubjects(t.Context(), dirIssuer, []string{bea.UserID}); err != nil || len(subjects) != 1 {
		t.Fatalf("the directory answers %v, %v for somebody deleted; this test needs it to keep them", subjects, err)
	}
	if held, err := w.svc.PeopleHeld(t.Context(), ask); err != nil || len(held) != 2 || held[bea.UserID] {
		t.Errorf("once one's account was deleted: %v, %v", held, err)
	}
	if held, err := w.svc.PeopleHeld(t.Context(), nil); err != nil || len(held) != 0 {
		t.Errorf("of none: %v, %v", held, err)
	}
	defer w.tableAway(t, "users")()
	if held, err := w.svc.PeopleHeld(t.Context(), ask); err == nil {
		t.Errorf("with nothing to read: %v, and no error", held)
	}
}

// said is what a session or a key is answered with: the code, the message and
// how long to wait.
func said(err error) string {
	var se *service.Error
	if !errors.As(err, &se) {
		return fmt.Sprintf("no answer: %v", err)
	}
	return fmt.Sprintf("%s, %s: %s", se.Code, se.Retry, se.Message)
}

func TestASessionsAnswersAreTheOnesItHadBefore(t *testing.T) {
	// An add and a new password run through the same act as one of a person
	// signed in elsewhere. What a session is asked, in which order, and every
	// word it is answered with are written out here, as they were before that
	// act was shared; the one new answer is an add's rate_limited, at the end, and
	// both say since then that the person's own logins count, at any server.
	hook, gate := &freshHook{}, &linkGateHook{}
	f := newFixtureWith(t, fixtureOptions{source: workspace.Platform(), freshness: hook, linkGate: gate,
		now: providertest.NewClock(time.Now()).Now})
	joined := func(email string, role workspace.Role) service.Principal {
		t.Helper()
		p := f.followed(t, email)
		f.apply(t, document(email, 1, inTeam(role, 1)))
		return p
	}
	stale := func(p service.Principal) service.Principal {
		t.Helper()
		f.stale(t, p)
		return p
	}
	// Each has everything wrong that is asked after what they are refused
	// for: nobody but Ana proved who she is lately, and Cy has no account key.
	ana := joined("ana@example.com", workspace.RoleOwner)
	late := stale(joined("late@example.com", workspace.RoleAdmin))
	bea := stale(joined("bea@example.com", workspace.RoleMember))
	cy := f.keyless(t, "cy@example.com")
	f.exec(t, `INSERT INTO user_identities(issuer, subject, user_id, created_at) VALUES (?, ?, ?, 100)`,
		dirIssuer, subjectOf("cy@example.com"), cy.UserID)
	f.apply(t, document("cy@example.com", 1, inTeam(workspace.RoleAdmin, 1)))
	stale(cy)
	out := stale(f.followed(t, "out@example.com"))
	f.apply(t, document("out@example.com", 1))

	box := f.onMailServer(t, f.teamBox(t, dirTeamID, ana.UserID, "support@mail.example"))
	off := f.onMailServer(t, f.teamBox(t, dirTeamID, ana.UserID, "off@mail.example"))
	away := f.onMailServer(t, f.teamBox(t, dirTeamID, ana.UserID, "away@mail.example"))
	gone := f.onMailServer(t, f.teamBox(t, dirTeamID, ana.UserID, "gone@mail.example"))
	kept := f.removed(t, ana, gone)
	offHost, offPort := f.imapOff(t)
	f.exec(t, `UPDATE accounts SET imap_host = ?, imap_port = ? WHERE id = ?`, offHost, offPort, off)
	awayHost, awayPort := closedPort(t)
	f.exec(t, `UPDATE accounts SET imap_host = ?, imap_port = ? WHERE id = ?`, awayHost, awayPort, away)
	google := "acc_00000000000000fe"
	if _, err := f.repo.Create(t.Context(), account.Account{ID: google, WorkspaceID: dirTeamID, Email: "ana@gmail.com",
		Provider: provider.KindGmail, AuthKind: "oauth2", IMAPHost: "imap.gmail.com", IMAPPort: 993, SMTPHost: "smtp.gmail.com",
		SMTPPort: 465, SMTPTLS: "implicit", LoginUser: "ana@gmail.com"}, ana.UserID); err != nil {
		t.Fatal(err)
	}
	f.giveRead(t, box, bea.UserID)

	down := func(context.Context, service.FreshAct) error { return errors.New("the directory is down") }
	full := func(context.Context, service.LinkAttempt) error { return errors.New("the gate is down") }
	form := func(change func(*service.AddAccountRequest)) service.AddAccountRequest {
		req := f.passwordAccount(t, "new@mail.example")
		req.WorkspaceID, req.Password = dirTeamID, "wrong"
		if change != nil {
			change(&req)
		}
		return req
	}
	add := func(p service.Principal, change func(*service.AddAccountRequest)) func() error {
		return func() error { _, err := f.svc.AddAccount(t.Context(), p, keyed(p, form(change))); return err }
	}
	give := func(p service.Principal, id, password string) func() error {
		return func() error { _, err := f.svc.ReplacePassword(t.Context(), p, id, newPassword(password)); return err }
	}
	const (
		noWorkspace = "not_found, 0s: no such workspace"
		noAccount   = "not_found, 0s: no such account"
		noManage    = "not_authorized, 0s: you do not manage this mailbox; its workspace's owners and admins do"
		tooOld      = "not_authorized, 0s: this needs a sign-in or a step-up within the last ten minutes: step up first"
		unconfirmed = "internal, 30s: upstream: this server could not confirm with the directory its workspaces come from that " +
			"you may do this; try again shortly"
	)
	for _, c := range []struct {
		name string
		hook func(context.Context, service.FreshAct) error
		gate func(context.Context, service.LinkAttempt) error
		do   func() error
		want string
	}{
		{"an add with no address", down, full, add(out, func(r *service.AddAccountRequest) { r.Email = "" }),
			"bad_request, 0s: an email address is required"},
		{"an add with no key", down, full, func() error {
			_, err := f.svc.AddAccount(t.Context(), out, form(nil))
			return err
		}, "bad_request, 0s: a person links a mailbox with its key: public_key, namespace and grant, made by the browser"},
		{"an add into nobody's workspace", down, full, add(out, func(r *service.AddAccountRequest) {
			r.WorkspaceID, r.SyncConsentVersion = "nowhere", "old"
		}), noWorkspace},
		{"an add under an old text", down, full, add(out, func(r *service.AddAccountRequest) { r.SyncConsentVersion = "old" }),
			"bad_request, 0s: consent must name the current text version, " + f.consent().Sync + "; reload and review it"},
		{"a text for a personal mailbox", down, full, add(out, func(r *service.AddAccountRequest) {
			r.WorkspaceID, r.SyncConsentVersion = "", f.consent().Sync
		}), "bad_request, 0s: sync_consent_version is a team's consent to sync a mailbox linked into it; a personal mailbox " +
			"syncs under its person's own consent, and an operator mailbox is switched on by the operator"},
		{"an add from outside the team", down, full, add(out, nil), noWorkspace},
		{"a member's add", down, full, add(bea, nil),
			"not_authorized, 0s: only an owner or an admin of the team links mailboxes into it; ask one of them"},
		{"an add the directory was not asked about", down, full, add(cy, nil), unconfirmed},
		{"an add with no account key", nil, full, add(cy, nil),
			"conflict, 0s: your account has no account key yet, and a mailbox you link is keyed to it"},
		{"an add with an old step-up", nil, full, add(late, nil), tooOld},
		{"an add the gate was not asked about", nil, full, add(ana, nil),
			"internal, 30s: upstream: this server could not confirm that a mailbox may be linked here; nothing was " +
				"linked; try again shortly"},
		{"an address the team has", nil, nil, add(ana, func(r *service.AddAccountRequest) { r.Email = "support@mail.example" }),
			"conflict, 0s: that address is already connected"},
		{"an address the team removed", nil, nil, add(ana, func(r *service.AddAccountRequest) { r.Email = "gone@mail.example" }),
			"conflict, 0s: that address was removed from this workspace and is kept until " +
				time.Unix(kept.PurgeAfter, 0).UTC().Format(time.DateOnly) + "; an owner can recover it, or delete it for good to link it again"},
		{"a server not reached", nil, nil, add(ana, func(r *service.AddAccountRequest) { r.IMAPHost, r.IMAPPort = awayHost, awayPort }),
			"bad_request, 0s: the mail server could not be reached; check the host names and ports"},
		{"a server with IMAP off", nil, nil, add(ana, func(r *service.AddAccountRequest) { r.IMAPHost, r.IMAPPort = offHost, offPort }),
			"bad_request, 0s: the mail server says IMAP is turned off for this address; turn it on in the mailbox's own " +
				"settings, then connect it again"},
		{"a wrong password", nil, nil, add(ana, nil),
			"bad_request, 0s: the mail server refused that address and password"},

		{"a new password from outside the team", down, nil, give(out, box, ""), noAccount},
		{"a new password for a removed mailbox", down, nil, give(ana, gone, ""), noAccount},
		{"a new password from a reader", down, nil, give(bea, box, ""), noManage},
		{"a new password for a provider's mailbox", down, nil, give(ana, google, ""),
			"bad_request, 0s: this account signs in with its provider, not a password"},
		{"no new password", down, nil, give(ana, box, ""), "bad_request, 0s: give the mailbox's new password"},
		{"a new password too long", down, nil, give(ana, box, strings.Repeat("a", 4097)),
			"bad_request, 0s: that password is longer than 4096 bytes"},
		{"a new password the directory was not asked about", down, nil, give(ana, box, "wrong"), unconfirmed},
		// Nothing of a step-up, nor of an account key: Late's is old, and Cy has neither.
		{"a new password that no server was reached for", nil, nil, give(late, away, "wrong"),
			"internal, 30s: upstream: the mail server could not be reached to check that password, so nothing was changed; " +
				"try again shortly"},
		{"a new password with IMAP off", nil, nil, give(cy, off, "wrong"),
			"bad_request, 0s: the mail server says IMAP is turned off for this mailbox; turn it on in the mailbox's own " +
				"settings, then give the password again; nothing was changed"},
		{"a wrong new password", nil, nil, give(late, box, "wrong"),
			"bad_request, 0s: the mail server refused that password; nothing was changed"},
	} {
		hook.answerWith(c.hook)
		gate.answerWith(c.gate)
		if got := said(c.do()); got != c.want {
			t.Errorf("%s:\n%q,\nwant\n%q", c.name, got, c.want)
		}
	}
	hook.answerWith(nil)
	gate.answerWith(nil)

	// Of a mailbox whose server refuses, one was given; four more, and then
	// the answer there always was.
	for range 4 {
		if err := give(ana, box, "wrong")(); service.CodeOf(err) != service.CodeBadRequest {
			t.Fatalf("a wrong new password: %v", err)
		}
	}
	if got, want := said(give(ana, box, "hunter2")()), "rate_limited, 13s: too many logins were refused by mail servers "+
		"lately, or never answered; nothing was changed, wait before giving another password"; got != want {
		t.Errorf("a sixth new password: %q, want %q", got, want)
	}

	// Found in the write, once the login was over.
	taken := f.duringLogin(t, func() error {
		_, err := f.svc.ApplyDirectoryDocument(context.WithoutCancel(t.Context()), document("late@example.com", 2, inTeam(workspace.RoleMember, 1)),
			service.ApplyOptions{})
		return err
	})
	third := f.onMailServer(t, f.teamBox(t, dirTeamID, ana.UserID, "third@mail.example"))
	if got, want := said(give(late, third, "hunter2")()), noManage; got != want {
		t.Errorf("manage taken during the login: %q, want %q", got, want)
	}
	taken()
	old := f.duringLogin(t, func() error {
		_, err := f.db.Writer().ExecContext(context.WithoutCancel(t.Context()),
			`UPDATE sessions SET authenticated_at = authenticated_at - 660 WHERE id = ?`, ana.SessionID)
		return err
	})
	if got, want := said(add(ana, func(r *service.AddAccountRequest) { r.Password = "hunter2" })()), tooOld; got != want {
		t.Errorf("a step-up too old once the login was over: %q, want %q", got, want)
	}
	old()

	// What was right is right, and says it as it did.
	f.exec(t, `UPDATE sessions SET authenticated_at = authenticated_at + 660 WHERE id = ?`, ana.SessionID)
	added, err := f.svc.AddAccount(t.Context(), ana, keyed(ana, form(func(r *service.AddAccountRequest) { r.Password = "hunter2" })))
	if err != nil || added.Auth != nil || added.Account.Email != "new@mail.example" || added.Account.WorkspaceID != dirTeamID ||
		added.Account.State != "active" || added.Account.MailboxKey == nil {
		t.Errorf("a right add: %+v, %v", added, err)
	}
	replaced, err := f.svc.ReplacePassword(t.Context(), cy, third, newPassword("hunter2"))
	if err != nil || replaced.ID != third || replaced.State != "active" || replaced.Login == nil {
		t.Errorf("a right new password: %+v, %v", replaced, err)
	}

	// The one answer an add never had: the login it tries was refused five
	// times, once above, and its server is asked nothing more for a while.
	wrong := add(ana, func(r *service.AddAccountRequest) { r.Email = "sixth@mail.example" })
	for range 4 {
		if err := wrong(); service.CodeOf(err) != service.CodeBadRequest {
			t.Fatalf("a wrong add: %v", err)
		}
	}
	if got, want := said(wrong()), "rate_limited, 13s: too many logins were refused by mail servers lately, or never "+
		"answered; nothing was added, wait before trying again"; got != want {
		t.Errorf("a sixth add: %q, want %q", got, want)
	}
}

func TestEveryRefusalOfThisListHasOneCause(t *testing.T) {
	ctx, ended := t.Context(), func() context.Context {
		ctx, stop := context.WithCancel(t.Context())
		stop()
		return ctx
	}()
	word := func(ctx context.Context, err error, started bool) service.SignedInRefusal {
		return service.SignedInRefusalForTest(ctx, err, started).Word
	}
	listed := map[service.SignedInRefusal]bool{}
	for _, r := range service.SignedInRefusals() {
		if listed[r] {
			t.Errorf("%q is listed twice", r)
		}
		listed[r] = true
	}

	// The causes, bare and carried by an *Error whatever its code says: a
	// cause is read before a code, and never as another word than its own.
	want := map[error]service.SignedInRefusal{
		service.ErrFreshUnconfirmed: service.SignedInMembershipsUnconfirmed,
		service.ErrLinkGateUnasked:  service.SignedInMembershipsUnconfirmed,
		service.ErrMembershipHeld:   service.SignedInMembershipsUnconfirmed,
		service.ErrInvalidValue:     service.SignedInInvalidValue,
		account.ErrPrivateHost:      service.SignedInInvalidValue,
		account.ErrLoginRefused:     service.SignedInLoginRefused,
		account.ErrIMAPOff:          service.SignedInLoginRefused,
		account.ErrUnreachable:      service.SignedInConnectFailed,
		account.ErrDuplicate:        service.SignedInAlreadyAdded,
		account.ErrRemovedDuplicate: service.SignedInAlreadyAdded,
		service.ErrNotCurrentText:   service.SignedInNotCurrentText,
		service.ErrNoAccountKey:     service.SignedInNoAccountKey,
		account.ErrNotPassword:      service.SignedInStateChanged,
		account.ErrNotOAuth:         service.SignedInStateChanged,
		auth.ErrSignInOld:           service.SignedInReauthRequired,
		service.ErrActorInactive:    service.SignedInAccountInactive,
		account.ErrOwnerInactive:    service.SignedInAccountInactive,
		account.ErrUnknownOwner:     service.SignedInAccountInactive,
		auth.ErrUserDisabled:        service.SignedInAccountInactive,
		auth.ErrUserNotFound:        service.SignedInAccountInactive,
		service.ErrTeamClosed:       service.SignedInTeamClosed,
		workspace.ErrClosed:         service.SignedInTeamClosed,
		service.ErrTeamWithheld:     service.SignedInTeamWithheld,
	}
	causes, words := service.SignedInCausesForTest()
	if len(causes) != len(want) {
		t.Errorf("%d causes are read, and the test knows %d", len(causes), len(want))
	}
	reached := map[service.SignedInRefusal]bool{}
	for i, cause := range causes {
		w, ok := want[cause]
		if !ok || w != words[i] || !listed[w] {
			t.Errorf("%v gives %q, want %q, of the list", cause, words[i], w)
		}
		reached[w] = true
		for _, err := range []error{
			cause, fmt.Errorf("wrapped: %w", cause), service.E(service.CodeInternal, "a message", cause),
			service.E(service.CodeRateLimited, "a message", fmt.Errorf("wrapped: %w", cause)),
		} {
			if got := word(ctx, err, false); got != w {
				t.Errorf("%v is refused %q, want %q", err, got, w)
			}
		}
		for other, says := range want {
			if says != w && errors.Is(cause, other) {
				t.Errorf("%v is %v too, whose word is another", cause, other)
			}
		}
	}

	// What carries no cause is read by its code, and never says more than the
	// code does.
	for _, c := range []struct {
		err     error
		started bool
		want    service.SignedInRefusal
	}{
		{service.Retryable("too many", time.Second, nil), false, service.SignedInRateLimited},
		{service.E(service.CodeNotAuthorized, "no", nil), false, service.SignedInNotAuthorized},
		{service.E(service.CodeNotAuthorized, "no", nil), true, service.SignedInNotAuthorized},
		{service.E(service.CodeUnauthorized, "no", nil), false, service.SignedInNotAuthorized},
		{service.E(service.CodeNotFound, "no", nil), false, service.SignedInNotFound},
		{service.E(service.CodeNotFound, "no", nil), true, service.SignedInNotFound},
		{service.E(service.CodeInternal, "no", nil), false, service.SignedInTryAgain},
		{service.E(service.CodeConflict, "no", nil), false, service.SignedInTryAgain},
		{service.E(service.CodeBadRequest, "no", nil), false, service.SignedInTryAgain},
		{errors.New("a fault"), false, service.SignedInTryAgain},
		{nil, false, service.SignedInTryAgain},
		{errors.New("a fault"), true, service.SignedInAppFailed},
		{service.E(service.CodeInternal, "no", nil), true, service.SignedInAppFailed},
		{context.DeadlineExceeded, true, service.SignedInAppFailed},
	} {
		if got := word(ctx, c.err, c.started); got != c.want {
			t.Errorf("%v, started %v, is refused %q, want %q", c.err, c.started, got, c.want)
		}
		reached[c.want] = true
	}
	// The act's own context, whatever came of it.
	for _, err := range []error{nil, context.Canceled, account.ErrUnreachable, account.ErrLoginRefused, errors.New("a fault")} {
		if got := word(ended, err, true); got != service.SignedInInterrupted {
			t.Errorf("%v, once nobody waits for it, is refused %q", err, got)
		}
	}
	reached[service.SignedInInterrupted] = true
	// The gate's own refusal is one only of an act asked of a gate
	// (TestTheDirectoryAndTheGateAreAskedOfSomebodySignedInElsewhere).
	reached[service.SignedInGate] = true
	for r := range listed {
		if !reached[r] {
			t.Errorf("nothing gives %q", r)
		}
	}
}

func TestAWordThatIsSentAgainNeverComesOnceTheActStarted(t *testing.T) {
	// Asked again as it is, an act that began could log in once more at
	// somebody's mail server. A sign-in made again is another matter: what is
	// asked then is asked by somebody who proved who they are anew.
	again := []service.SignedInRefusal{service.SignedInMembershipsUnconfirmed, service.SignedInRateLimited, service.SignedInTryAgain}
	causes, _ := service.SignedInCausesForTest()
	for _, code := range []service.Code{service.CodeBadRequest, service.CodeUnauthorized, service.CodeNotAuthorized,
		service.CodeNotFound, service.CodeConflict, service.CodeRateLimited, service.CodeInternal} {
		for _, cause := range append(causes, nil, errors.New("a fault")) {
			err := &service.Error{Code: code, Message: "a message", Retry: 7 * time.Second, Err: cause}
			before := service.SignedInRefusalForTest(t.Context(), err, false)
			if before.Started || (before.Retry != 0) != slices.Contains(again, before.Word) {
				t.Errorf("%v: refused %q before it began, retry %s", err, before.Word, before.Retry)
			}
			after := service.SignedInRefusalForTest(t.Context(), err, true)
			if !after.Started || after.Retry != 0 || slices.Contains(again, after.Word) {
				t.Errorf("%v: refused %q once it began, retry %s", err, after.Word, after.Retry)
			}
			if !slices.Contains(again, before.Word) && after.Word != before.Word {
				t.Errorf("%v: refused %q before it began and %q after", err, before.Word, after.Word)
			}
		}
	}

	// And of the acts themselves: a fault while a password is stored.
	w := newElsewhere(t)
	for name, call := range signedInCalls {
		ran := w.duringLogin(t, func() error {
			_, err := w.db.Writer().ExecContext(context.WithoutCancel(t.Context()), `ALTER TABLE credentials RENAME TO away`)
			return err
		})
		err := call(t.Context(), w, w.team(t))
		ran()
		w.exec(t, `ALTER TABLE away RENAME TO credentials`)
		if refused := wantWord(t, name+", with nowhere to store it", err, service.SignedInAppFailed); !refused.Started || refused.Retry != 0 {
			t.Errorf("%s: started %v, retry %s", name, refused.Started, refused.Retry)
		}
	}
	if n := w.stored(t, "new@mail.example"); n != 0 {
		t.Errorf("%d mailboxes stored", n)
	}
	// The same fault before it began is asked again as it is.
	back := w.tableAway(t, "workspace_members")
	for name, call := range signedInCalls {
		refused := wantWord(t, name+", with nothing to read", call(t.Context(), w, w.team(t)), service.SignedInTryAgain)
		if refused.Started {
			t.Errorf("%s: it had begun", name)
		}
	}
	back()
}

func TestAMailServersAnswersAreToldApartForSomebodySignedInElsewhere(t *testing.T) {
	w := newElsewhere(t)
	offHost, offPort := w.imapOff(t)
	awayHost, awayPort := closedPort(t)
	// What listens there speaks first, and never as an IMAP server that will
	// take a login.
	greets := func(greeting string) (string, int) {
		return splitHostPort(t, providertest.NewScriptedIMAP(t, greeting, func(tag, _ string) string {
			return tag + " NO Login failed\r\n"
		}).Addr)
	}
	popHost, popPort := greets("+OK POP3 ready")
	smtpHost, smtpPort := greets("220 mail.example ESMTP")
	byeHost, byePort := greets("* BYE Too many connections")
	for _, c := range []struct {
		name string
		host string
		port int
		word service.SignedInRefusal
	}{
		{"nobody there", awayHost, awayPort, service.SignedInConnectFailed},
		{"a POP3 server", popHost, popPort, service.SignedInConnectFailed},
		{"an SMTP server", smtpHost, smtpPort, service.SignedInConnectFailed},
		{"a goodbye for a greeting", byeHost, byePort, service.SignedInConnectFailed},
		// It says nothing of the password; what to do is the same, look at
		// the mailbox's own settings and type it again.
		{"IMAP turned off", offHost, offPort, service.SignedInLoginRefused},
	} {
		// None spends a try, however often.
		for range service.RefusedLoginsForTest + 1 {
			form := w.typed("new@mail.example")
			form.Servers.IMAPHost, form.Servers.IMAPPort = c.host, c.port
			_, err := w.team(t).Add(t.Context(), form)
			if refused := wantWord(t, "an add, "+c.name, err, c.word); !refused.Started || refused.Retry != 0 {
				t.Fatalf("an add, %s: started %v, retry %s", c.name, refused.Started, refused.Retry)
			}
		}
		w.exec(t, `UPDATE accounts SET imap_host = ?, imap_port = ? WHERE id = ?`, c.host, c.port, w.box)
		for range service.RefusedLoginsForTest + 1 {
			_, err := w.team(t).ReplacePassword(t.Context(), w.box, "hunter2")
			if refused := wantWord(t, "a new password, "+c.name, err, c.word); !refused.Started || refused.Retry != 0 {
				t.Fatalf("a new password, %s: started %v, retry %s", c.name, refused.Started, refused.Retry)
			}
		}
	}
	if n := w.stored(t, "new@mail.example"); n != 0 {
		t.Errorf("%d mailboxes stored", n)
	}
}

func TestAGuessIsCountedHoweverItsServerAnswersIt(t *testing.T) {
	// Every one of these was sent the password, and says nothing that makes
	// it right: read as a missing folder or a server that asks for time, it
	// would be told as a server not reached, and cost nothing.
	for _, c := range []struct {
		answer string
		word   service.SignedInRefusal
	}{
		{"%s NO Login incorrect, please try again\r\n", service.SignedInLoginRefused},
		{"%s NO Mailbox does not exist\r\n", service.SignedInLoginRefused},
		{"%s NO session expired\r\n", service.SignedInLoginRefused},
		// What is no IMAP answers nothing, and a login nobody answered counts.
		{"!!%.0s\r\n", service.SignedInConnectFailed},
	} {
		t.Run(c.answer, func(t *testing.T) {
			w := newElsewhere(t, func(o *fixtureOptions) { o.now = providertest.NewClock(time.Now()).Now })
			srv := providertest.NewScriptedIMAP(t, "* OK [CAPABILITY IMAP4rev1] scripted", func(tag, _ string) string {
				return fmt.Sprintf(c.answer, tag)
			})
			host, port := splitHostPort(t, srv.Addr)
			w.exec(t, `UPDATE accounts SET imap_host = ?, imap_port = ? WHERE id = ?`, host, port, w.box)
			form := w.typed("new@mail.example")
			form.Servers.IMAPHost, form.Servers.IMAPPort = host, port
			for what, guess := range map[string]func() error{
				"an add":         func() error { _, err := w.team(t).Add(t.Context(), form); return err },
				"a new password": func() error { _, err := w.team(t).ReplacePassword(t.Context(), w.box, "guess"); return err },
			} {
				for range service.RefusedPasswordsForTest {
					wantWord(t, what, guess(), c.word)
				}
				if refused := wantWord(t, "a sixth: "+what, guess(), service.SignedInRateLimited); refused.Started {
					t.Errorf("a sixth: %s: it had begun", what)
				}
			}
			if n := len(srv.Commands()); n != 2*service.RefusedPasswordsForTest {
				t.Errorf("the mail server was sent %d logins", n)
			}
		})
	}
}

func TestAnActWithNoTimeForItsLoginIsAskedAgainAndSpendsNothing(t *testing.T) {
	// What came before the login took the act's time. That is no server that
	// cannot be reached, and nothing was begun: it is asked again as it is.
	w := newElsewhere(t)
	hurried := func(do func(ctx context.Context) error) error {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		return do(ctx)
	}
	sealed := w.wasSealed(t)
	for name, call := range signedInCalls {
		for range service.RefusedLoginsForTest + 1 {
			acts := w.team(t)
			err := hurried(func(ctx context.Context) error { return call(ctx, w, acts) })
			if refused := wantWord(t, name, err, service.SignedInTryAgain); refused.Started || refused.Retry <= 0 ||
				!errors.Is(refused.Err, account.ErrNoTime) {
				t.Fatalf("%s: started %v, retry %s (%v)", name, refused.Started, refused.Retry, refused.Err)
			}
		}
	}
	req := w.passwordAccount(t, "new@mail.example")
	req.WorkspaceID = dirTeamID
	for name, do := range map[string]func(ctx context.Context) error{
		"an add": func(ctx context.Context) error {
			_, err := w.svc.AddAccount(ctx, w.ana, keyed(w.ana, req))
			return err
		},
		"a new password": func(ctx context.Context) error {
			_, err := w.svc.ReplacePassword(ctx, w.ana, w.box, newPassword("hunter2"))
			return err
		},
	} {
		err := hurried(do)
		if service.CodeOf(err) != service.CodeInternal || service.RetryAfterOf(err) <= 0 || !errors.Is(err, account.ErrNoTime) ||
			!strings.Contains(service.MessageOf(err), "too little time") {
			t.Errorf("%s, signed in here: %v (retry %s)", name, err, service.RetryAfterOf(err))
		}
	}
	w.unwritten(t, "with no time left", sealed)
	if n := w.dials.Load(); n != 0 {
		t.Errorf("the mail server was dialled %d times", n)
	}
	for name, call := range signedInCalls {
		if err := call(t.Context(), w, w.team(t)); err != nil {
			t.Errorf("%s, with the time it needs: %v (%v)", name, err, errors.Unwrap(err))
		}
	}
}

func TestNothingTypedReachesALogOrAnError(t *testing.T) {
	const (
		address  = "typed-address-7c1@typed.example"
		password = "typed-password-5b7e2d"
		login    = "typed-login-91aa0c"
		name     = "Typed Name 44e"
	)
	w := newElsewhere(t, func(o *fixtureOptions) { o.logLevel = "debug" })
	// A server that says back everything it is told, as some do.
	loud := providertest.NewScriptedIMAP(t, "* OK [CAPABILITY IMAP4rev1] scripted", func(tag, command string) string {
		if strings.HasPrefix(command, "LOGIN") {
			return tag + " NO [AUTHENTICATIONFAILED] refused: " + command + "\r\n"
		}
		return tag + " OK done\r\n"
	})
	silent := providertest.NewScriptedIMAP(t, "* OK [CAPABILITY IMAP4rev1] scripted", func(string, string) string {
		return "* BYE " + address + " " + password + "\r\n"
	})
	at := func(host string, port int, change func(*service.SignedInAdd)) service.SignedInAdd {
		user := login
		f := service.SignedInAdd{Provider: "imap", Email: address, Password: password, DisplayName: name, LoginUser: &user,
			Servers: &service.MailServers{IMAPHost: host, IMAPPort: port, SMTPHost: "smtp-typed.example", SMTPPort: 465, SMTPTLS: "implicit"}}
		if change != nil {
			change(&f)
		}
		return f
	}
	loudHost, loudPort := splitHostPort(t, loud.Addr)
	silentHost, silentPort := splitHostPort(t, silent.Addr)
	awayHost, awayPort := closedPort(t)
	offHost, offPort := w.imapOff(t)
	typed := []string{address, "typed-address", "typed.example", password, "typed-password", login, name, "smtp-typed", "127.0.0.1"}
	quiet := func(t *testing.T, what string, err error, word service.SignedInRefusal) {
		t.Helper()
		refused := wantWord(t, what, err, word)
		var se *service.Error
		if errors.As(refused.Err, &se) {
			for _, s := range typed {
				if strings.Contains(se.Message, s) {
					t.Errorf("%s: its message quotes %q: %s", what, s, se.Message)
				}
			}
		}
		// Of the cause, the password: whoever reads causes is never handed it.
		if chainQuotes(refused.Err, password) {
			t.Errorf("%s: its cause quotes the password", what)
		}
	}
	in := elsewhere(w.ana, dirTeamID)
	for _, c := range []struct {
		name string
		form service.SignedInAdd
		word service.SignedInRefusal
	}{
		{"refused by a server that repeats it", at(loudHost, loudPort, nil), service.SignedInLoginRefused},
		{"a server that ends the connection", at(silentHost, silentPort, nil), service.SignedInConnectFailed},
		{"nobody there", at(awayHost, awayPort, nil), service.SignedInConnectFailed},
		{"IMAP turned off", at(offHost, offPort, nil), service.SignedInLoginRefused},
		{"a wrong port", at(awayHost, 0, nil), service.SignedInInvalidValue},
		{"a wrong address", at(awayHost, awayPort, func(f *service.SignedInAdd) { f.Email = "<" + address }), service.SignedInInvalidValue},
		{"a wrong provider", at(awayHost, awayPort, func(f *service.SignedInAdd) { f.Provider = address }), service.SignedInInvalidValue},
		{"a wrong TLS mode", at(awayHost, awayPort, func(f *service.SignedInAdd) { f.Servers.SMTPTLS = address }), service.SignedInInvalidValue},
		{"a wrong name", at(awayHost, awayPort, func(f *service.SignedInAdd) { f.DisplayName = name + "\n" + address }), service.SignedInInvalidValue},
		{"a wrong text", at(awayHost, awayPort, func(f *service.SignedInAdd) { f.SyncConsentVersion = new(string) }), service.SignedInNotCurrentText},
	} {
		_, err := w.proved(t, in).Add(t.Context(), c.form)
		quiet(t, "an add: "+c.name, err, c.word)
	}
	w.gate.answerWith(func(context.Context, service.LinkAttempt) error { return errors.New("the gate is down") })
	_, err := w.proved(t, in).Add(t.Context(), at(awayHost, awayPort, nil))
	quiet(t, "an add: the gate not reached", err, service.SignedInMembershipsUnconfirmed)
	w.gate.answerWith(nil)
	ctx, stop := context.WithCancel(t.Context())
	stop()
	_, err = w.proved(t, in).Add(ctx, at(awayHost, awayPort, nil))
	quiet(t, "an add nobody waits for", err, service.SignedInInterrupted)

	// Stored and refused in the write, then stored, then there already; and
	// its new passwords.
	w.imap.SetPassword(password)
	right := func(f *service.SignedInAdd) { f.LoginUser = &w.imap.User }
	ran := w.duringLogin(t, func() error {
		_, err := w.db.Writer().ExecContext(context.WithoutCancel(t.Context()), `ALTER TABLE credentials RENAME TO away`)
		return err
	})
	_, err = w.proved(t, in).Add(t.Context(), at(w.host, w.port, right))
	ran()
	w.exec(t, `ALTER TABLE away RENAME TO credentials`)
	quiet(t, "an add with nowhere to store it", err, service.SignedInAppFailed)
	w.gate.whenTold(func(context.Context, service.LinkAttempt) { panic(address) })
	done, err := w.proved(t, in).Add(t.Context(), at(w.host, w.port, right))
	if err != nil {
		t.Fatalf("a right add: %v (%v)", err, errors.Unwrap(err))
	}
	_, err = w.proved(t, in).Add(t.Context(), at(w.host, w.port, right))
	quiet(t, "an add of an address already there", err, service.SignedInAlreadyAdded)
	if _, err = w.proved(t, in).ReplacePassword(t.Context(), done.AccountID, password); err != nil {
		t.Fatalf("a right new password: %v (%v)", err, errors.Unwrap(err))
	}
	for _, c := range []struct {
		name string
		host string
		port int
		word service.SignedInRefusal
	}{
		{"refused by a server that repeats it", loudHost, loudPort, service.SignedInLoginRefused},
		{"a server that ends the connection", silentHost, silentPort, service.SignedInConnectFailed},
		{"nobody there", awayHost, awayPort, service.SignedInConnectFailed},
		{"IMAP turned off", offHost, offPort, service.SignedInLoginRefused},
	} {
		w.exec(t, `UPDATE accounts SET imap_host = ?, imap_port = ? WHERE id = ?`, c.host, c.port, done.AccountID)
		_, err := w.proved(t, in).ReplacePassword(t.Context(), done.AccountID, password)
		quiet(t, "a new password: "+c.name, err, c.word)
	}

	w.warned(t, []string{"mailbox password replaced", "what follows a link failed"}, typed...)
	if found := w.onDisk(t, password); len(found) != 0 {
		t.Errorf("the password is in the clear on disk: %v", found)
	}
}
