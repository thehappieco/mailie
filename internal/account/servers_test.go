package account_test

import (
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/oauth2"

	"github.com/thehappieco/mailie/internal/account"
	"github.com/thehappieco/mailie/internal/provider"
	"github.com/thehappieco/mailie/internal/provider/providertest"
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

func TestNothingAProviderIsSentFollowsARedirect(t *testing.T) {
	// A redirect that keeps its method would carry the refresh token, the code
	// and this server's secret on to the address it names.
	for _, status := range []int{http.StatusTemporaryRedirect, http.StatusPermanentRedirect, http.StatusFound} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			var heard atomic.Int32
			elsewhere := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				heard.Add(1)
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"access_token":"a","refresh_token":"r","token_type":"Bearer","expires_in":3600,` +
					`"device_code":"d","user_code":"u","verification_uri":"https://provider.example","interval":1}`))
			}))
			t.Cleanup(elsewhere.Close)
			var asked atomic.Int32
			idp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				asked.Add(1)
				http.Redirect(w, r, elsewhere.URL, status)
			}))
			t.Cleanup(idp.Close)
			client := account.OAuthClient{ClientID: "client", ClientSecret: googleSecret,
				Endpoint: oauth2.Endpoint{AuthURL: idp.URL, TokenURL: idp.URL, DeviceAuthURL: idp.URL}}
			// The mail server stands on this machine; no login reaches it.
			mail := providertest.NewIMAPServer(t, providertest.IMAPOptions{AnyUser: true})
			repo, _ := newRepo(t)
			registry := account.NewRegistry(t.Context(), repo, account.RegistryOptions{
				Google: client, GoogleWeb: client, Microsoft: client, DeviceCode: true, PublicURL: publicURL, SpoolDir: t.TempDir(),
				AllowInsecureAuth: true, AllowPrivate: true, RedirectIMAP: map[string]string{"imap.gmail.com:993": mail.Addr},
			})
			t.Cleanup(func() { _ = registry.Close() })

			// A code, a device's start and a refresh.
			waiting := seed(t, repo, "waiting@example.com", provider.KindGmail)
			flow, err := registry.StartAuth(t.Context(), waiting.ID, account.FlowWeb, "")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := registry.CompleteFlow(t.Context(), account.Redirect{Code: "the-code", State: flow.State}, ""); err == nil {
				t.Error("a code was exchanged through a redirect")
			}
			device := seed(t, repo, "device@example.com", provider.KindMicrosoft)
			if _, err := registry.StartAuth(t.Context(), device.ID, account.FlowDevice, ""); err == nil {
				t.Error("a device's authorization was started through a redirect")
			}
			held := seed(t, repo, "held@example.com", provider.KindGmail)
			if err := repo.SaveGrant(t.Context(), held.ID, &oauth2.Token{AccessToken: "ended", RefreshToken: "kept", TokenType: "Bearer",
				Expiry: time.Now().Add(-time.Hour)}, account.ClientWeb); err != nil {
				t.Fatal(err)
			}
			mb, err := registry.Mailbox(t.Context(), held.ID)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := mb.Open(t.Context(), provider.RoleInteractive); err == nil || !errors.Is(err, provider.ErrTemporary) {
				t.Errorf("a refresh: %v, want a failure that passes", err)
			}
			if got, err := repo.Get(t.Context(), held.ID); err != nil || got.State != account.StateActive {
				t.Errorf("the mailbox is %s (%v), want it as it was", got.State, err)
			}
			if n := asked.Load(); n < 3 {
				t.Errorf("the provider was asked %d times, want each of the three", n)
			}
			if logins := mail.AuthAttempts(); len(logins) != 0 {
				t.Errorf("%d logins with no token", len(logins))
			}
			if n := heard.Load(); n != 0 {
				t.Errorf("%d requests went where the redirect said", n)
			}
		})
	}
}
