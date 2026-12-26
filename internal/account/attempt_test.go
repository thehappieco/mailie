package account_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/oauth2"

	"github.com/thehappieco/mailie/internal/account"
	"github.com/thehappieco/mailie/internal/auth"
	"github.com/thehappieco/mailie/internal/provider"
	"github.com/thehappieco/mailie/internal/provider/providertest"
	"github.com/thehappieco/mailie/internal/store"
)

// How a consent attempt ends: every way it can fail is written on the mailbox
// that waited for it, and on no other; and one that worked is never answered
// as one that did not.

// gmailOf is a Gmail mailbox a person links by its address, waiting for its
// first authorization, on the fixture's mail server.
func (f *linkFixture) gmailOf(user auth.User, email string) account.Account {
	f.t.Helper()
	a, err := f.repo.Create(f.t.Context(), account.Account{
		ID: "acc_" + strings.NewReplacer("@", "_", ".", "_").Replace(email), Email: email, Provider: provider.KindGmail, AuthKind: "oauth2",
		IMAPHost: "imap.gmail.com", IMAPPort: 993, SMTPHost: "smtp.gmail.com", SMTPPort: 465, SMTPTLS: "implicit",
		LoginUser: email,
	}, user.ID)
	if err != nil {
		f.t.Fatal(err)
	}
	return a
}

// attempt starts a consent for a mailbox through the web client, as owner.
func (f *linkFixture) attempt(a account.Account, owner string) *account.AuthFlow {
	f.t.Helper()
	flow, err := f.registry.StartAuth(f.t.Context(), a.ID, account.FlowWeb, owner)
	if err != nil {
		f.t.Fatal(err)
	}
	return flow
}

// returns finishes an attempt with a code, as owner.
func (f *linkFixture) returns(ctx context.Context, flow *account.AuthFlow, owner string) (account.Account, error) {
	return f.registry.CompleteFlow(ctx, account.Redirect{Code: "the-code", State: flow.State}, owner)
}

// stands checks a mailbox's state and why it is in it.
func (f *linkFixture) stands(what, id string, state account.State, reason string) {
	f.t.Helper()
	got, err := f.repo.Get(f.t.Context(), id)
	if err != nil {
		f.t.Fatal(err)
	}
	if got.State != state || got.StateReason != reason {
		f.t.Errorf("%s: the mailbox is %s, %q; want %s, %q", what, got.State, got.StateReason, state, reason)
	}
}

func TestAGrantRefusedInItsLastWriteIsRecordedOnTheMailboxThatWaited(t *testing.T) {
	// The attempt's row went when its return was taken, so nothing else would
	// ever say that it is over.
	f := newLinkFixture(t)
	users := auth.NewUsers(f.db)
	f.registry.CheckOwnersWith(users.RequireActiveTx)
	ana := f.person("ana@example.test")

	waiting := f.gmailOf(ana, "ana.first@gmail.com")
	working := f.gmailOf(ana, "ana.works@gmail.com")
	if err := f.repo.SaveGrant(t.Context(), working.ID, &oauth2.Token{AccessToken: "held", RefreshToken: "kept"},
		account.ClientWeb); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		a      account.Account
		state  account.State
		reason string
	}{
		{waiting, account.StateError, account.ReasonFailed},
		{working, account.StateActive, ""},
	} {
		flow := f.attempt(c.a, ana.ID)
		f.idp.set(func(i *linkIDP) {
			i.onExchange = func() {
				if _, err := users.Disable(context.Background(), ana.ID, false); err != nil {
					t.Error(err)
				}
			}
		})
		if _, err := f.returns(t.Context(), flow, ana.ID); !errors.Is(err, account.ErrOwnerInactive) {
			t.Fatalf("a grant whose starter was disabled while it finished: %v, want ErrOwnerInactive", err)
		}
		f.stands(c.a.Email, c.a.ID, c.state, c.reason)
		exec(t, f.db, `UPDATE users SET status = 'active' WHERE id = ?`, ana.ID)
	}
	if token, err := f.repo.Token(t.Context(), working.ID); err != nil || token.RefreshToken != "kept" {
		t.Errorf("the working mailbox's grant is %+v (%v)", token, err)
	}
}

func TestAnAttemptThatFailsLateLeavesAMailboxSomebodyStartedAgainWaiting(t *testing.T) {
	f := newLinkFixture(t)
	refuses := providertest.NewScriptedIMAP(t, "* OK [CAPABILITY IMAP4rev1 AUTH=XOAUTH2 SASL-IR] scripted",
		func(tag, _ string) string { return tag + " NO AUTHENTICATE failed.\r\n" })
	f.registry.RedirectForTest("imap.gmail.com:993", refuses.Addr)
	ana := f.person("ana@example.test")
	a := f.gmailOf(ana, "ana@gmail.com")

	old := f.attempt(a, ana.ID)
	var newer *account.AuthFlow
	f.idp.set(func(i *linkIDP) {
		i.onExchange = func() {
			// While the old attempt's code is exchanged, the person starts
			// another.
			flow, err := f.registry.StartAuth(context.Background(), a.ID, account.FlowWeb, ana.ID)
			if err != nil {
				t.Error(err)
			}
			newer = flow
		}
	})
	if _, err := f.returns(t.Context(), old, ana.ID); err == nil {
		t.Fatal("the refused grant was taken")
	}
	f.stands("the old attempt over, the newer one open", a.ID, account.StatePendingAuth, "")

	// The newer one is the one that says how it ended.
	f.idp.set(func(i *linkIDP) { i.onExchange = nil })
	if _, err := f.returns(t.Context(), newer, ana.ID); err == nil {
		t.Fatal("the refused grant was taken")
	}
	f.stands("the newer attempt refused too", a.ID, account.StateError, account.ReasonMailboxRefused)
}

func TestOnlyTheNewestAttemptSaysHowAMailboxsAuthorizationEnded(t *testing.T) {
	// Two attempts finishing at once, neither with a row any more: the older
	// one fails while the newer one is still at the provider.
	for _, c := range []struct {
		name   string
		refuse bool
		state  account.State
		reason string
	}{
		{"which works", false, account.StateActive, ""},
		{"which the mail server refuses", true, account.StateError, account.ReasonMailboxRefused},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newLinkFixture(t)
			if c.refuse {
				refuses := providertest.NewScriptedIMAP(t, "* OK [CAPABILITY IMAP4rev1 AUTH=XOAUTH2 SASL-IR] scripted",
					func(tag, _ string) string { return tag + " NO AUTHENTICATE failed.\r\n" })
				f.registry.RedirectForTest("imap.gmail.com:993", refuses.Addr)
			}
			users := auth.NewUsers(f.db)
			f.registry.CheckOwnersWith(users.RequireActiveTx)
			ana, bea := f.person("ana@example.test"), f.person("bea@example.test")
			a := f.gmailOf(ana, "ana@gmail.com")

			// The first exchange is the older attempt's: the newer one starts
			// and is taken during it, and waits at the provider for its end.
			var (
				newer    *account.AuthFlow
				started  = make(chan struct{})
				release  = make(chan struct{})
				finished = make(chan error, 1)
			)
			f.idp.set(func(i *linkIDP) {
				i.onExchange = func() {
					f.idp.set(func(i *linkIDP) { i.onExchange = func() { close(started); <-release } })
					newer = f.attempt(a, bea.ID)
					go func() {
						_, err := f.returns(context.Background(), newer, bea.ID)
						finished <- err
					}()
					<-started
					// What makes the older one fail, whatever the mail server says.
					if _, err := users.Disable(context.Background(), ana.ID, false); err != nil {
						t.Error(err)
					}
				}
			})
			if _, err := f.returns(t.Context(), f.attempt(a, ana.ID), ana.ID); err == nil {
				t.Fatal("the older attempt worked")
			}
			f.stands("the older attempt over, the newer one finishing", a.ID, account.StatePendingAuth, "")

			close(release)
			if err := <-finished; (err != nil) != c.refuse {
				t.Fatalf("the newer attempt: %v", err)
			}
			f.stands("the newer attempt over", a.ID, c.state, c.reason)
			for _, ev := range stateEvents(t, f.repo, f.db, a.ID) {
				if ev.State == string(account.StateError) && !c.refuse {
					t.Errorf("the mailbox was said to have failed: %+v", ev)
				}
			}
		})
	}
}

func TestAnAttemptThatCannotStartLeavesTheOneUnderWay(t *testing.T) {
	f := newLinkFixture(t)
	ana := f.person("ana@example.test")
	a := f.gmailOf(ana, "ana@gmail.com")
	first := f.attempt(a, ana.ID)
	if _, err := f.registry.StartAuth(t.Context(), a.ID, account.FlowDevice, ana.ID); !errors.Is(err, account.ErrFlowUnavailable) {
		t.Fatalf("a flow this server does not offer: %v, want ErrFlowUnavailable", err)
	}
	if got, err := f.returns(t.Context(), first, ana.ID); err != nil || got.State != account.StateActive {
		t.Errorf("the attempt under way then ended %s, %v", got.State, err)
	}

	// One that does start takes its place.
	old, newer := f.attempt(a, ana.ID), f.attempt(a, ana.ID)
	if _, err := f.returns(t.Context(), old, ana.ID); !errors.Is(err, account.ErrNotFound) {
		t.Errorf("the attempt replaced: %v, want ErrNotFound", err)
	}
	if _, err := f.returns(t.Context(), newer, ana.ID); err != nil {
		t.Errorf("the attempt that replaced it: %v", err)
	}
}

func TestAnAuthorizationARemovalEndedIsSaidByTheRecoveryAndNotBefore(t *testing.T) {
	f := newLinkFixture(t)
	ana := f.person("ana@example.test")
	remove := func(id string) {
		if _, err := f.registry.Remove(context.Background(), id, "cli", nil); err != nil {
			t.Error(err)
		}
	}
	for _, c := range []struct {
		name string
		end  func(id string, flow *account.AuthFlow)
	}{
		{"still open", func(id string, _ *account.AuthFlow) { remove(id) }},
		{"finishing", func(id string, flow *account.AuthFlow) {
			f.idp.set(func(i *linkIDP) { i.onExchange = func() { remove(id) } })
			if _, err := f.returns(t.Context(), flow, ana.ID); err == nil {
				t.Error("a removed mailbox took a grant")
			}
			f.idp.set(func(i *linkIDP) { i.onExchange = nil })
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			a := f.gmailOf(ana, strings.ReplaceAll(c.name, " ", "")+"@gmail.com")
			if err := f.repo.SaveGrant(t.Context(), a.ID, &oauth2.Token{AccessToken: "held", RefreshToken: "kept"}, account.ClientWeb); err != nil {
				t.Fatal(err)
			}
			if err := f.repo.MarkNeedsReauth(t.Context(), a.ID, "the refresh token is no longer valid"); err != nil {
				t.Fatal(err)
			}
			c.end(a.ID, f.attempt(a, ana.ID))
			if got, err := f.repo.GetRemoved(t.Context(), a.ID); err != nil || got.State != account.StatePendingAuth {
				t.Errorf("the removed mailbox is %s (%v), want it left as it was", got.State, err)
			}
			got, err := f.registry.Recover(t.Context(), a.ID, "cli", nil)
			if err != nil || got.State != account.StateError || got.StateReason != account.ReasonExpired {
				t.Errorf("recovered, it is %s, %q (%v); want error, %q", got.State, got.StateReason, err, account.ReasonExpired)
			}
			want := account.StateChange{AccountID: a.ID, State: "error", Previous: "pending_auth", Reason: account.ReasonExpired}
			if evs := stateEvents(t, f.repo, f.db, a.ID); len(evs) == 0 || evs[len(evs)-1] != want {
				t.Errorf("journaled %+v, want %+v last", evs, want)
			}
		})
	}
}

func TestAnAttemptCutOffByAStopEndsAtTheNextStart(t *testing.T) {
	f := newLinkFixture(t)
	ana := f.person("ana@example.test")
	connect := func(a account.Account) {
		t.Helper()
		if err := f.repo.SaveGrant(t.Context(), a.ID, &oauth2.Token{AccessToken: "held", RefreshToken: "kept"}, account.ClientWeb); err != nil {
			t.Fatal(err)
		}
	}
	// again is a mailbox whose grant died and whose consent was started again.
	again := func(email string) (account.Account, *account.AuthFlow) {
		t.Helper()
		a := f.gmailOf(ana, email)
		connect(a)
		if err := f.repo.MarkNeedsReauth(t.Context(), a.ID, "the refresh token is no longer valid"); err != nil {
			t.Fatal(err)
		}
		return a, f.attempt(a, ana.ID)
	}
	// cut is what a stop in the middle of a finish leaves: its attempt taken,
	// and nothing written of how it ended.
	cut := func(flow *account.AuthFlow) {
		t.Helper()
		if _, err := f.repo.TakeFlow(t.Context(), flow.State); err != nil {
			t.Fatal(err)
		}
	}

	interrupted, flow := again("ana.cut@gmail.com")
	cut(flow)
	waiting, _ := again("ana.waits@gmail.com")
	removed, flow := again("ana.removed@gmail.com")
	cut(flow)
	removeBySQL(t, f.db, removed.ID)
	added := f.gmailOf(ana, "ana.added@gmail.com")
	works := f.gmailOf(ana, "ana.works@gmail.com")
	connect(works)
	died := f.gmailOf(ana, "ana.died@gmail.com")
	connect(died)
	if err := f.repo.MarkNeedsReauth(t.Context(), died.ID, "the refresh token is no longer valid"); err != nil {
		t.Fatal(err)
	}

	var told []string
	f.repo.OnChange(func(id string) { told = append(told, id) })
	for range 2 { // and a second start finds nothing left to end
		if err := f.registry.EndInterruptedAttempts(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	f.stands("cut off while it finished", interrupted.ID, account.StateError, account.ReasonExpired)
	f.stands("with an attempt still open", waiting.ID, account.StatePendingAuth, "")
	f.stands("added by its address, never started", added.ID, account.StatePendingAuth, "")
	f.stands("working", works.ID, account.StateActive, "")
	f.stands("asking to be authorized again", died.ID, account.StateNeedsReauth, "the refresh token is no longer valid")
	if got, err := f.repo.GetRemoved(t.Context(), removed.ID); err != nil || got.State != account.StatePendingAuth {
		t.Errorf("a removed mailbox is %s (%v), want it left as it was", got.State, err)
	}
	if !slices.Equal(told, []string{interrupted.ID}) {
		t.Errorf("told of %v, want %s alone, once", told, interrupted.ID)
	}
	want := account.StateChange{AccountID: interrupted.ID, State: "error", Previous: "pending_auth", Reason: account.ReasonExpired}
	if got := stateEvents(t, f.repo, f.db, interrupted.ID); len(got) == 0 || got[len(got)-1] != want {
		t.Errorf("journaled %+v, want %+v last", got, want)
	}

	// And it can be authorized again, as any other that failed.
	f.idp.set(func(i *linkIDP) { i.onExchange = nil })
	if a, err := f.returns(t.Context(), f.attempt(interrupted, ana.ID), ana.ID); err != nil || a.State != account.StateActive {
		t.Errorf("authorizing it again: %s, %v", a.State, err)
	}
}

// accountsAway hides the table every read of a mailbox needs, as a database
// that cannot be read would, and returns what brings it back.
func accountsAway(t *testing.T, db *store.Store) (back func()) {
	t.Helper()
	rename := func(from, to string) {
		if _, err := db.Writer().ExecContext(context.Background(), `ALTER TABLE `+from+` RENAME TO `+to); err != nil {
			t.Errorf("rename %s: %v", from, err)
		}
	}
	rename("accounts", "accounts_away")
	return func() { rename("accounts_away", "accounts") }
}

func TestAStoredGrantIsAnsweredAsOneThoughItsMailboxCannotBeReadBack(t *testing.T) {
	f := newLinkFixture(t)
	ana := f.person("ana@example.test")
	a := f.gmailOf(ana, "ana@gmail.com")
	flow := f.attempt(a, ana.ID)
	var back func()
	f.repo.OnChange(func(string) {
		if back == nil {
			back = accountsAway(t, f.db)
		}
	})
	got, err := f.returns(t.Context(), flow, ana.ID)
	if err != nil {
		t.Fatalf("a grant that was stored was answered as %v", err)
	}
	if got.ID != a.ID || got.State != account.StateActive || got.StateReason != "" || !got.Connected ||
		got.OAuthClient != account.ClientWeb {
		t.Errorf("answered %+v", got)
	}
	back()
	f.stands("read once it can be", a.ID, account.StateActive, "")
	if stored, err := f.repo.Get(t.Context(), a.ID); err != nil || stored.State != got.State ||
		stored.OAuthClient != got.OAuthClient || stored.Connected != got.Connected {
		t.Errorf("answered %+v, and it is %+v (%v)", got, stored, err)
	}
}

func TestAStoredGrantsAnswerOutlivesTheTimeItsFinishHad(t *testing.T) {
	// Under the finish's own context, cancelled as the grant was stored.
	f := newLinkFixture(t)
	ana := f.person("ana@example.test")
	a := f.gmailOf(ana, "ana@gmail.com")
	flow := f.attempt(a, ana.ID)
	pending, err := f.repo.TakeFlow(t.Context(), flow.State)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	f.repo.OnChange(func(string) { cancel() })
	got, err := account.FinishForTest(ctx, f.registry, pending, account.Redirect{Code: "the-code", State: flow.State})
	if err != nil || got.State != account.StateActive {
		t.Errorf("a grant stored as its time ran out: %+v, %v", got, err)
	}
}
