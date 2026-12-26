package account_test

import (
	"errors"
	"net"
	"strconv"
	"strings"
	"testing"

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
			f.registry.RedirectForTest("imap.example.com:993", srv.Addr)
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
	f.registry.RedirectForTest("imap.example.com:993", srv.Addr)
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
