package account_test

import (
	"errors"
	"net"
	"testing"
	"time"

	"github.com/thehappieco/mailie/internal/account"
	"github.com/thehappieco/mailie/internal/provider"
)

// foreign is what a mailbox authorized at its provider may not say: either of
// its servers somewhere else.
var foreign = map[string]string{
	"its IMAP server":       `UPDATE accounts SET imap_host = ?1, imap_port = ?2 WHERE id = ?3`,
	"its submission server": `UPDATE accounts SET smtp_host = ?1, smtp_port = ?2 WHERE id = ?3`,
	"both":                  `UPDATE accounts SET imap_host = ?1, imap_port = ?2, smtp_host = ?1, smtp_port = ?2 WHERE id = ?3`,
}

func TestAGrantIsNeverSentToAServerThatIsNotItsProviders(t *testing.T) {
	// Rows written before the rule are held to it as well: it is asked where
	// each connection is made, and before the grant is even refreshed.
	for _, kind := range []provider.Kind{provider.KindGmail, provider.KindMicrosoft} {
		for what, write := range foreign {
			t.Run(string(kind)+", "+what, func(t *testing.T) {
				f := newWebFixtureAt(t, kind, account.OAuthClient{ClientSecret: googleSecret})
				// Its access token ended, so any use of it would refresh it.
				a := f.connect("ana", -time.Hour)
				host, port, err := net.SplitHostPort(f.imap.Addr)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := f.db.Writer().ExecContext(t.Context(), write, host, port, a.ID); err != nil {
					t.Fatal(err)
				}

				if err := f.open(a); !errors.Is(err, account.ErrNotProvidersServer) {
					t.Errorf("a login: %v, want ErrNotProvidersServer", err)
				}
				if asked := f.idp.refreshed(); len(asked) != 0 {
					t.Errorf("the grant was refreshed %d times for a server that is not its provider's", len(asked))
				}
				if heard := f.imap.AuthAttempts(); len(heard) != 0 {
					t.Errorf("%d logins at the server the row named", len(heard))
				}
				// Nobody is sent to the provider for a grant that could go nowhere.
				if _, err := f.registry.StartAuth(t.Context(), a.ID, account.FlowWeb, ""); !errors.Is(err, account.ErrNotProvidersServer) {
					t.Errorf("authorizing it again: %v, want ErrNotProvidersServer", err)
				}
				var attempts int
				if err := f.db.Reader().QueryRowContext(t.Context(), `SELECT count(*) FROM oauth_pending`).Scan(&attempts); err != nil || attempts != 0 {
					t.Errorf("%d attempts were opened (%v)", attempts, err)
				}
			})
		}
	}
}

func TestAMailboxAuthorizedAtItsProviderCannotBeAddedWithAnothersServers(t *testing.T) {
	for _, kind := range []provider.Kind{provider.KindGmail, provider.KindMicrosoft} {
		f := newWebFixtureAt(t, kind, account.OAuthClient{ClientSecret: googleSecret})
		for what, req := range map[string]account.AddRequest{
			"its IMAP server":       {IMAPHost: "127.0.0.1"},
			"its submission server": {SMTPHost: "mail.example"},
			"a name like its own":   {IMAPHost: ownIMAP[kind] + ".mail.example"},
		} {
			req.Email, req.Provider, req.Flow = "ana@example.com", kind, account.FlowWeb
			if _, _, err := f.registry.Add(t.Context(), req); !errors.Is(err, account.ErrNotProvidersServer) {
				t.Errorf("%s, %s: %v, want ErrNotProvidersServer", kind, what, err)
			}
		}
		// Naming the very servers it would be given changes nothing.
		if a, _, err := f.registry.Add(t.Context(), account.AddRequest{Email: "ana@example.com", Provider: kind, Flow: account.FlowWeb,
			IMAPHost: ownIMAP[kind], SMTPHost: ownSMTP[kind]}); err != nil || a.IMAPHost != ownIMAP[kind] {
			t.Errorf("%s, named by its own servers: %+v, %v", kind, a, err)
		}
		if all, err := f.repo.List(t.Context()); err != nil || len(all) != 1 {
			t.Errorf("%s: %d mailboxes are stored (%v), want the one", kind, len(all), err)
		}
	}
}
