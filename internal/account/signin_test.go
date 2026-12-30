package account_test

import (
	"context"
	"errors"
	"net"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/oauth2"

	"github.com/thehappieco/mailie/internal/account"
	"github.com/thehappieco/mailie/internal/provider"
	"github.com/thehappieco/mailie/internal/provider/providertest"
)

// What a mail server answers a login with, as the registry logs and judges it.

// repeated is a password that has to be quoted in a LOGIN command, in parts no
// other text here holds.
const repeated = `quartz"violin\marble-saffron`

func TestAServerThatRepeatsTheLoginPutsNoPasswordInTheLog(t *testing.T) {
	for _, status := range []string{"NO", "BAD"} {
		srv := providertest.NewScriptedIMAP(t, "* OK [CAPABILITY IMAP4rev1] scripted", providertest.RepeatsLogin(status))
		host, port, err := net.SplitHostPort(srv.Addr)
		if err != nil {
			t.Fatal(err)
		}
		at, err := strconv.Atoi(port)
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range []struct {
			name string
			give func(b *passwordBox) error
		}{
			{"adding a mailbox", func(b *passwordBox) error {
				_, _, err := b.registry.Add(t.Context(), account.AddRequest{
					Email: "bea@mail.example", Provider: provider.KindIMAP, Password: repeated,
					IMAPHost: host, IMAPPort: at, SMTPHost: host, SMTPPort: at,
				})
				return err
			}},
			{"a new password", func(b *passwordBox) error {
				if _, err := b.db.Writer().ExecContext(t.Context(),
					`UPDATE accounts SET imap_port = ? WHERE id = ?`, at, b.id); err != nil {
					t.Fatal(err)
				}
				return b.registry.ReplacePassword(t.Context(), b.id, repeated, nil)
			}},
		} {
			t.Run(c.name+", refused with "+status, func(t *testing.T) {
				b := newPasswordBox(t)
				before := len(srv.Commands())
				err := c.give(b)
				if err == nil {
					t.Fatal("the password was taken")
				}
				sent := strings.Join(srv.Commands()[before:], "\n")
				if len(providertest.PartsOf(repeated, sent)) != 4 {
					t.Fatalf("the server was not sent the password: %q", sent)
				}
				logs := b.log.String()
				if !strings.Contains(logs, `server="imap: `+status+`"`) {
					t.Errorf("the log does not say how it was refused:\n%s", logs)
				}
				if found := providertest.PartsOf(repeated, logs+err.Error()); len(found) > 0 {
					t.Errorf("%q of the password is in the log or in the error (%v):\n%s", found, err, logs)
				}
			})
		}
	}
}

// accountID is a mailbox's id in a log line.
var accountID = regexp.MustCompile(`acc_[0-9A-Za-z]+`)

func TestALoginThatFailsIsLoggedWithNothingTyped(t *testing.T) {
	// The line says which mailbox, what kind of failure and the server's
	// status; not the error, whose causes are a dial's and a certificate's,
	// which name the server somebody typed.
	const typedLogin = "bea.typed-login"
	greeting := "* OK [CAPABILITY IMAP4rev1] scripted"
	for _, c := range []struct {
		name, class, server string
		addr                func(t *testing.T) string
	}{
		{"refused", "auth_failed", `server="imap: NO"`, func(t *testing.T) string {
			return providertest.NewScriptedIMAP(t, greeting, func(tag, _ string) string {
				return tag + " NO not " + typedLogin + "\r\n"
			}).Addr
		}},
		{"with IMAP turned off", "not_connected", `server="imap: NO [ALERT]"`, func(t *testing.T) string {
			return providertest.NewScriptedIMAP(t, greeting, func(tag, _ string) string {
				return tag + " NO [ALERT] Your account is not enabled for IMAP use. (Failure)\r\n"
			}).Addr
		}},
		{"with nobody there", "connection_closed", `server=""`, func(t *testing.T) string {
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			_ = ln.Close()
			return ln.Addr().String()
		}},
		{"never answered", "connection_closed", `server=""`, func(t *testing.T) string {
			return providertest.NewScriptedIMAP(t, greeting, func(string, string) string { return "* BYE\r\n" }).Addr
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			b := newPasswordBox(t)
			_, port, err := net.SplitHostPort(c.addr(t))
			if err != nil {
				t.Fatal(err)
			}
			at, err := strconv.Atoi(port)
			if err != nil {
				t.Fatal(err)
			}
			if _, _, err := b.registry.Add(t.Context(), account.AddRequest{
				Email: "bea@mail.example", LoginUser: typedLogin, Provider: provider.KindIMAP, Password: repeated,
				IMAPHost: "localhost", IMAPPort: at, SMTPHost: "localhost", SMTPPort: at,
			}); err == nil {
				t.Fatal("the mailbox was added")
			}
			if _, err := b.db.Writer().ExecContext(t.Context(),
				`UPDATE accounts SET imap_host = 'localhost', imap_port = ?, login_user = ? WHERE id = ?`, at, typedLogin, b.id); err != nil {
				t.Fatal(err)
			}
			if err := b.registry.ReplacePassword(t.Context(), b.id, repeated, nil); err == nil {
				t.Fatal("the password was taken")
			}
			lines := strings.Split(strings.TrimSpace(b.log.String()), "\n")
			if len(lines) != 2 {
				t.Fatalf("%d lines, want one for each act:\n%s", len(lines), b.log)
			}
			for _, line := range lines {
				for _, want := range []string{"account=acc_", "provider=imap", "class=" + c.class, c.server} {
					if !strings.Contains(line, want) {
						t.Errorf("the line lacks %q:\n%s", want, line)
					}
				}
				// An id may spell any of them.
				rest := accountID.ReplaceAllString(line, "")
				for _, typed := range []string{" err=", "localhost", port, "bea", "ana@", typedLogin} {
					if strings.Contains(rest, typed) {
						t.Errorf("the line holds %q:\n%s", typed, line)
					}
				}
				if found := providertest.PartsOf(repeated, line); len(found) > 0 {
					t.Errorf("the line holds %q of the password:\n%s", found, line)
				}
			}
		})
	}
}

func TestASlowServerOnAnAddLeavesTimeToStoreIt(t *testing.T) {
	// A server that answers late, or never, spends its own part of the
	// caller's time: what stores the mailbox, or the password, is always
	// left, and a caller still waiting is told of the server and not that
	// its time ran out.
	_, acts := silentServer(t)
	for name, act := range acts {
		ctx, cancel := context.WithTimeout(t.Context(), account.PersistTimeoutForTest+account.LeastLoginForTest+time.Second)
		err := act(ctx)
		deadline, _ := ctx.Deadline()
		left := time.Until(deadline)
		if !errors.Is(err, account.ErrUnreachable) || ctx.Err() != nil {
			t.Errorf("%s: %v (its caller: %v), want ErrUnreachable alone", name, err, ctx.Err())
		}
		// Told apart for whoever counts the tries at a server.
		if !errors.Is(err, provider.ErrLoginUnanswered) {
			t.Errorf("%s: %v does not say that the login was never answered", name, err)
		}
		if left < account.PersistTimeoutForTest/2 {
			t.Errorf("%s: %v are left to store it, want about %v", name, left, account.PersistTimeoutForTest)
		}
		cancel()
	}
}

// silentServer is a mail server that greets and then says nothing, and both
// acts that log in to it with a password somebody typed.
func silentServer(t *testing.T) (*providertest.ScriptedIMAP, map[string]func(context.Context) error) {
	t.Helper()
	b := newPasswordBox(t)
	silent := providertest.NewScriptedIMAP(t, "* OK [CAPABILITY IMAP4rev1] scripted", func(string, string) string { return "" })
	host, port, err := net.SplitHostPort(silent.Addr)
	if err != nil {
		t.Fatal(err)
	}
	at, err := strconv.Atoi(port)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.db.Writer().ExecContext(t.Context(), `UPDATE accounts SET imap_port = ? WHERE id = ?`, at, b.id); err != nil {
		t.Fatal(err)
	}
	return silent, map[string]func(context.Context) error{
		"an add": func(ctx context.Context) error {
			_, _, err := b.registry.Add(ctx, account.AddRequest{
				Email: "bea@mail.example", Provider: provider.KindIMAP, Password: "right",
				IMAPHost: host, IMAPPort: at, SMTPHost: host, SMTPPort: at,
			})
			return err
		},
		"a new password": func(ctx context.Context) error { return b.registry.ReplacePassword(ctx, b.id, "right", nil) },
	}
}

func TestALoginWithNoTimeLeftIsNeverBegunAndSaysNothingOfTheServer(t *testing.T) {
	// The time that stores what a login proves is never the login's, so a
	// caller with little more than it has none for a login: cut short at
	// once, it would be told as a server that did not answer.
	silent, acts := silentServer(t)
	for name, act := range acts {
		for _, left := range []time.Duration{account.PersistTimeoutForTest / 2, account.PersistTimeoutForTest + account.LeastLoginForTest/2} {
			ctx, cancel := context.WithTimeout(t.Context(), left)
			err := act(ctx)
			cancel()
			if !errors.Is(err, account.ErrNoTime) || errors.Is(err, account.ErrUnreachable) || errors.Is(err, provider.ErrLoginUnanswered) {
				t.Errorf("%s with %v left: %v, want ErrNoTime alone", name, left, err)
			}
		}
	}
	if sent := silent.Commands(); len(sent) != 0 {
		t.Errorf("the mail server was sent %q", sent)
	}
}

func TestAGrantForAMailboxWhoseIMAPIsOffIsRefusedAndNotTriedAgain(t *testing.T) {
	// It will be refused for as long as the setting stands: "try again in a
	// moment" would send a person round for ever.
	for _, c := range []struct {
		name, reply string
		want        error
		reason      string
	}{
		{"off for the account", "NO [ALERT] Your account is not enabled for IMAP use. (Failure)",
			account.ErrMailboxRefused, account.ReasonMailboxRefused},
		{"off for the domain", "NO [ALERT] IMAP access is disabled for your domain. (Failure)",
			account.ErrMailboxRefused, account.ReasonMailboxRefused},
		{"off, as Exchange says it", "BAD User is authenticated but not connected.",
			account.ErrMailboxRefused, account.ReasonMailboxRefused},
		{"off for now", "NO IMAP is disabled during maintenance, please try again later",
			account.ErrGrantUnproved, account.ReasonUnproved},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newLinkFixture(t)
			srv := providertest.NewScriptedIMAP(t, "* OK [CAPABILITY IMAP4rev1 AUTH=XOAUTH2 SASL-IR] scripted",
				func(tag, _ string) string { return tag + " " + c.reply + "\r\n" })
			f.registry.RedirectForTest("imap.gmail.com:993", srv.Addr)
			a := seed(t, f.repo, "person@example.com", provider.KindGmail)
			flow, err := f.registry.StartAuth(t.Context(), a.ID, account.FlowWeb, "")
			if err != nil {
				t.Fatal(err)
			}
			_, err = f.registry.CompleteFlow(t.Context(), account.Redirect{Code: "the-code", State: flow.State}, "")
			if !errors.Is(err, c.want) {
				t.Errorf("the grant: %v, want %v", err, c.want)
			}
			got, err := f.repo.Get(t.Context(), a.ID)
			if err != nil || got.State != account.StateError || got.StateReason != c.reason || got.Connected {
				t.Errorf("the mailbox is %s, %q, connected %v (%v); want error, %q", got.State, got.StateReason, got.Connected, err, c.reason)
			}
		})
	}
}

func TestAWorkingMailboxWhoseIMAPIsTurnedOffKeepsItsGrantAndItsState(t *testing.T) {
	f := newLinkFixture(t)
	srv := providertest.NewScriptedIMAP(t, "* OK [CAPABILITY IMAP4rev1 AUTH=XOAUTH2 SASL-IR] scripted",
		func(tag, _ string) string {
			return tag + " NO [ALERT] IMAP access is disabled for your domain. (Failure)\r\n"
		})
	f.registry.RedirectForTest("imap.gmail.com:993", srv.Addr)
	f.registry.RedirectForTest("outlook.office365.com:993", srv.Addr)
	for _, kind := range []provider.Kind{provider.KindGmail, provider.KindMicrosoft} {
		a := seed(t, f.repo, "person@"+string(kind)+".example", kind)
		if err := f.repo.SaveGrant(t.Context(), a.ID, &oauth2.Token{AccessToken: "held", RefreshToken: "kept"}, account.ClientWeb); err != nil {
			t.Fatal(err)
		}
		mb, err := f.registry.Mailbox(t.Context(), a.ID)
		if err != nil {
			t.Fatal(err)
		}
		if err := login(t.Context(), mb); !errors.Is(err, provider.ErrNotConnected) {
			t.Errorf("%s: a login: %v, want ErrNotConnected", kind, err)
		}
		if got, err := f.repo.Get(t.Context(), a.ID); err != nil || got.State != account.StateActive || !got.Connected {
			t.Errorf("%s: the mailbox is %s, connected %v (%v); want it active", kind, got.State, got.Connected, err)
		}
		if token, err := f.repo.Token(t.Context(), a.ID); err != nil || token.RefreshToken != "kept" {
			t.Errorf("%s: its grant is %+v (%v)", kind, token, err)
		}
	}
	if n := f.idp.issuedCount(); n != 0 {
		t.Errorf("the provider was asked for %d fresh tokens over a setting of the mailbox", n)
	}
}
