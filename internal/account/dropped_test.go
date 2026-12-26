package account_test

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"golang.org/x/oauth2"

	"github.com/thehappieco/mailie/internal/account"
	"github.com/thehappieco/mailie/internal/auth"
	"github.com/thehappieco/mailie/internal/obs"
	"github.com/thehappieco/mailie/internal/provider"
	"github.com/thehappieco/mailie/internal/provider/providertest"
	"github.com/thehappieco/mailie/internal/store"
)

// Consent attempts that end with whoever started them, and what the daemon
// runs for an attempt when another starts at the same moment.

// connect gives a mailbox a grant that works.
func (f *linkFixture) connect(a account.Account) {
	f.t.Helper()
	if err := f.repo.SaveGrant(f.t.Context(), a.ID, &oauth2.Token{AccessToken: "held", RefreshToken: "kept"},
		account.ClientWeb); err != nil {
		f.t.Fatal(err)
	}
}

// died is a Gmail mailbox of user's that connected once, whose grant is no
// longer valid.
func (f *linkFixture) died(user auth.User, email string) account.Account {
	f.t.Helper()
	a := f.gmailOf(user, email)
	f.connect(a)
	if err := f.repo.MarkNeedsReauth(f.t.Context(), a.ID, "the refresh token is no longer valid"); err != nil {
		f.t.Fatal(err)
	}
	return a
}

// withInstalledClient gives the fixture a registry that also has Google's
// installed client, whose attempts the daemon completes by itself.
func (f *linkFixture) withInstalledClient() {
	f.t.Helper()
	google := account.OAuthClient{ClientID: googleClient, ClientSecret: "google-secret", Endpoint: f.idp.endpoint()}
	f.registry = account.NewRegistry(f.t.Context(), f.repo, account.RegistryOptions{
		Google: google, GoogleWeb: google,
		PublicURL:         publicURL,
		SpoolDir:          f.t.TempDir(),
		AllowInsecureAuth: true,
		AllowPrivate:      true,
		RedirectIMAP:      map[string]string{"imap.gmail.com:993": f.imap.Addr},
	})
	f.t.Cleanup(func() { _ = f.registry.Close() })
}

// listens is whether an attempt's listener answers.
func (f *linkFixture) listens(flow *account.AuthFlow) bool {
	f.t.Helper()
	redirect, err := url.Parse(flow.RedirectURI)
	if err != nil {
		f.t.Fatal(err)
	}
	conn, err := (&net.Dialer{}).DialContext(f.t.Context(), "tcp", redirect.Host)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

// lands is a browser on this machine coming back to an attempt's listener with
// a code.
func (f *linkFixture) lands(flow *account.AuthFlow) (status int, page string) {
	f.t.Helper()
	req, err := http.NewRequestWithContext(f.t.Context(), http.MethodGet,
		flow.RedirectURI+"?"+url.Values{"code": {"the-code"}, "state": {flow.State}}.Encode(), nil)
	if err != nil {
		f.t.Fatal(err)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		f.t.Errorf("the redirect of an attempt under way was not answered: %v", err)
		return 0, ""
	}
	defer func() { _ = res.Body.Close() }()
	body, err := io.ReadAll(res.Body)
	if err != nil {
		f.t.Fatal(err)
	}
	return res.StatusCode, string(body)
}

func TestAnAttemptFinishingWhenANewerOneIsDroppedStillSaysHowItEnded(t *testing.T) {
	// Ana's attempt is at the provider, its row taken; Bea starts another on
	// the same mailbox, and Bea's goes with Bea. Nobody is left but Ana's to
	// say how the authorization ended.
	for _, drop := range []struct {
		name string
		by   func(f *linkFixture, bea auth.User) error
	}{
		{"with the person's every attempt", func(f *linkFixture, bea auth.User) error {
			return f.registry.StopFlowsBy(context.Background(), bea.ID)
		}},
		// As the workspace's changes do, in a write the registry hears
		// nothing of.
		{"with what the person may do", func(f *linkFixture, bea auth.User) error {
			return f.db.Write(context.Background(), func(tx *sql.Tx) error {
				_, err := store.EndAttemptsTx(context.Background(), tx, store.AttemptsOf{StartedBy: bea.ID}, *f.clock)
				return err
			})
		}},
	} {
		for _, c := range []struct {
			name              string
			connected, refuse bool
			// meanwhile is what the mailbox says once Bea's was dropped, and
			// after once Ana's ended.
			meanwhile, after account.State
			why, reason      string
		}{
			{"a mailbox never connected, which works", false, false, account.StatePendingAuth, account.StateActive, "", ""},
			{"a mailbox never connected, refused", false, true, account.StatePendingAuth, account.StateError, "",
				account.ReasonMailboxRefused},
			{"a mailbox connected before, which works", true, false, account.StateError, account.StateActive,
				account.ReasonExpired, ""},
			{"a mailbox connected before, refused", true, true, account.StateError, account.StateError,
				account.ReasonExpired, account.ReasonExpired},
		} {
			t.Run(drop.name+"/"+c.name, func(t *testing.T) {
				f := newLinkFixture(t)
				if c.refuse {
					refuses := providertest.NewScriptedIMAP(t, "* OK [CAPABILITY IMAP4rev1 AUTH=XOAUTH2 SASL-IR] scripted",
						func(tag, _ string) string { return tag + " NO AUTHENTICATE failed.\r\n" })
					f.registry.RedirectForTest("imap.gmail.com:993", refuses.Addr)
				}
				ana, bea := f.person("ana@example.test"), f.person("bea@example.test")
				a := f.gmailOf(ana, "ana@gmail.com")
				if c.connected {
					a = f.died(ana, "ana.died@gmail.com")
				}
				flow := f.attempt(a, ana.ID)
				f.idp.set(func(i *linkIDP) {
					i.onExchange = func() {
						f.attempt(a, bea.ID)
						if err := drop.by(f, bea); err != nil {
							t.Error(err)
						}
						f.stands("the newer attempt dropped, the older one finishing", a.ID, c.meanwhile, c.why)
					}
				})
				if _, err := f.returns(t.Context(), flow, ana.ID); (err != nil) != c.refuse {
					t.Fatalf("the older attempt: %v", err)
				}
				f.stands("the older attempt over", a.ID, c.after, c.reason)
			})
		}
	}
}

func TestAnAttemptAndWhatItsMailboxSaysOfItAreOneWrite(t *testing.T) {
	// Apart, an attempt dropped between the two would leave its mailbox
	// waiting for nothing. Here the second cannot be written, and the first
	// is not either: the attempt under way is still the mailbox's.
	f := newLinkFixture(t)
	ana := f.person("ana@example.test")
	a := f.died(ana, "ana@gmail.com")
	first := f.attempt(a, ana.ID)
	exec(t, f.db, `UPDATE accounts SET state = 'error', state_reason = 'said by a test' WHERE id = ?`, a.ID)
	exec(t, f.db, `CREATE TRIGGER no_waiting BEFORE UPDATE OF state ON accounts WHEN NEW.state = 'pending_auth'
		BEGIN SELECT RAISE(ABORT, 'said by a test'); END`)
	if _, err := f.registry.StartAuth(t.Context(), a.ID, account.FlowWeb, ana.ID); err == nil {
		t.Fatal("an attempt started whose mailbox could not say it waits for it")
	}
	exec(t, f.db, `DROP TRIGGER no_waiting`)
	if n := f.count(`SELECT count(*) FROM oauth_pending WHERE account_id = ? AND state = ?`, a.ID, first.State); n != 1 {
		t.Error("the attempt under way was replaced by one that never started")
	}
	if n := f.count(`SELECT count(*) FROM oauth_pending WHERE account_id = ?`, a.ID); n != 1 {
		t.Errorf("%d attempts are open, want the one under way", n)
	}
	if _, err := f.returns(t.Context(), first, ana.ID); err != nil {
		t.Errorf("the attempt under way then: %v", err)
	}
	f.stands("authorized", a.ID, account.StateActive, "")
}

func TestOfTwoAttemptsStartedAtOnceOnlyTheNewerOnesListenerIsLeft(t *testing.T) {
	// The newer attempt starts right after the older one was saved and before
	// anything runs for it: whichever of the two then goes on first, the
	// newer one's listener is what answers, and it finishes.
	for _, older := range []account.FlowKind{account.FlowLoopback, account.FlowPasted, account.FlowWeb} {
		t.Run("after "+string(older), func(t *testing.T) {
			f := newLinkFixture(t)
			f.withInstalledClient()
			ana := f.person("ana@example.test")
			a := f.died(ana, "ana@gmail.com")
			start := func(kind account.FlowKind) *account.AuthFlow {
				flow, err := f.registry.StartAuth(context.Background(), a.ID, kind, ana.ID)
				if err != nil {
					t.Error(err)
				}
				return flow
			}
			var newer *account.AuthFlow
			f.repo.OnChange(func(string) {
				if newer == nil {
					newer = &account.AuthFlow{} // once, whatever it tells
					newer = start(account.FlowLoopback)
				}
			})
			old := start(older)
			if newer == nil || t.Failed() {
				t.Fatal("no newer attempt started")
			}
			if older != account.FlowWeb && f.listens(old) {
				t.Error("the older attempt's listener is still open")
			}
			if status, page := f.lands(newer); status != http.StatusOK {
				t.Errorf("the newer attempt's redirect: %d, %s", status, page)
			}
			f.stands("the newer attempt over", a.ID, account.StateActive, "")
		})
	}
}

func TestAReturnedAttemptClosesItsOwnListenerAndNeverANewerOnes(t *testing.T) {
	f := newLinkFixture(t)
	f.withInstalledClient()
	ana := f.person("ana@example.test")
	a := f.died(ana, "ana@gmail.com")
	pasted := func() *account.AuthFlow {
		flow, err := f.registry.StartAuth(t.Context(), a.ID, account.FlowPasted, ana.ID)
		if err != nil {
			t.Fatal(err)
		}
		return flow
	}

	own := pasted()
	if !f.listens(own) {
		t.Fatal("a pasted attempt listens for a browser on this machine too")
	}
	if _, err := f.returns(t.Context(), own, ana.ID); err != nil {
		t.Fatal(err)
	}
	if f.listens(own) {
		t.Error("a pasted attempt's listener outlived its return")
	}

	// The older one's row was taken and the newer one started before the
	// older one's return went on: its row put back is that moment again.
	old := pasted()
	newer := pasted()
	if err := f.db.Write(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `INSERT INTO oauth_pending(state, account_id, owner_user_id, flow,
			pkce_verifier, redirect_uri, expires_at) VALUES (?, ?, ?, 'pasted', ?, ?, 9999999999)`,
			old.State, a.ID, ana.ID, old.Verifier, old.RedirectURI)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.returns(t.Context(), old, ana.ID); err != nil {
		t.Fatal(err)
	}
	if !f.listens(newer) {
		t.Error("the older attempt's return closed the newer one's listener")
	}
	if status, page := f.lands(newer); status != http.StatusOK {
		t.Errorf("the newer attempt's redirect: %d, %s", status, page)
	}
}

func TestAListenerClosedAsSoonAsItWasOpenedIsClosed(t *testing.T) {
	// Before its server began to serve it, which is another goroutine's.
	for range 50 {
		addr, err := account.ListenAndCloseForTest(provider.KindGmail)
		if err != nil {
			t.Fatal(err)
		}
		if conn, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", addr); err == nil {
			_ = conn.Close()
			t.Fatal("a closed attempt's listener still answers")
		}
	}
}

func TestWhatAnAttemptsListenerComplainsOfIsRedacted(t *testing.T) {
	var logs bytes.Buffer
	if err := account.PanicAtLoopbackForTest(t.Context(), obs.NewLoggerTo(&logs, "info", "json"),
		"no attempt of ana.lima@example.com"); err != nil {
		t.Fatal(err)
	}
	if got := logs.String(); !strings.Contains(got, "http: panic serving") || !strings.Contains(got, `"level":"WARN"`) ||
		strings.Contains(got, "ana.lima") {
		t.Errorf("logged %q", got)
	}
}

func TestNothingListensForAnAttemptThatEndedBeforeItWasListenedFor(t *testing.T) {
	for _, c := range []struct {
		name string
		end  func(f *linkFixture, a account.Account, ana auth.User) error
	}{
		{"with whoever started it", func(f *linkFixture, _ account.Account, ana auth.User) error {
			return f.registry.StopFlowsBy(context.Background(), ana.ID)
		}},
		{"with its mailbox", func(f *linkFixture, a account.Account, _ auth.User) error {
			_, err := f.registry.Remove(context.Background(), a.ID, "cli", nil)
			return err
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newLinkFixture(t)
			f.withInstalledClient()
			ana := f.person("ana@example.test")
			a := f.died(ana, "ana@gmail.com")
			ended := false
			f.repo.OnChange(func(string) {
				if !ended {
					ended = true
					if err := c.end(f, a, ana); err != nil {
						t.Error(err)
					}
				}
			})
			flow, err := f.registry.StartAuth(t.Context(), a.ID, account.FlowLoopback, ana.ID)
			if err != nil {
				t.Fatal(err)
			}
			if f.listens(flow) {
				t.Error("an attempt that is over is listened for")
			}
			if _, err := f.returns(t.Context(), flow, ana.ID); !errors.Is(err, account.ErrNotFound) {
				t.Errorf("its redirect: %v, want ErrNotFound", err)
			}
		})
	}
}
