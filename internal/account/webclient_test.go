package account_test

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/oauth2"

	"github.com/thehappieco/mailie/internal/account"
	"github.com/thehappieco/mailie/internal/provider"
	"github.com/thehappieco/mailie/internal/provider/providertest"
	"github.com/thehappieco/mailie/internal/store"
	"github.com/thehappieco/mailie/internal/workspace"
)

// clientIDP is a token endpoint that knows its client by a secret, tells
// grants apart by their refresh token, and counts what reaches it.
type clientIDP struct {
	server *httptest.Server
	accept func(string)

	mu     sync.Mutex
	secret string
	// dead are the refresh tokens whose grant ended.
	dead map[string]bool
	// down answers every request as a provider that is failing.
	down  bool
	asked []url.Values
}

func newClientIDP(t *testing.T, secret string, accept func(string)) *clientIDP {
	t.Helper()
	f := &clientIDP{secret: secret, dead: map[string]bool{}, accept: accept}
	f.server = httptest.NewServer(http.HandlerFunc(f.token))
	t.Cleanup(f.server.Close)
	return f
}

func (f *clientIDP) token(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.asked = append(f.asked, r.Form)
	answer := func(status int, body map[string]any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(body)
	}
	switch refresh := r.Form.Get("refresh_token"); {
	case f.down:
		answer(http.StatusServiceUnavailable, map[string]any{"error": "temporarily_unavailable"})
	case r.Form.Get("client_secret") != f.secret:
		answer(http.StatusUnauthorized, map[string]any{"error": "invalid_client"})
	case f.dead[refresh]:
		answer(http.StatusBadRequest, map[string]any{"error": "invalid_grant"})
	default:
		n := strconv.Itoa(len(f.asked))
		f.accept("fresh-" + n)
		answer(http.StatusOK, map[string]any{
			"access_token": "fresh-" + n, "refresh_token": refresh + "/" + n, "token_type": "Bearer", "expires_in": 3600,
		})
	}
}

func (f *clientIDP) set(change func(*clientIDP)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	change(f)
}

// refreshed is the refresh tokens the endpoint was asked with, in order.
func (f *clientIDP) refreshed() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := []string{}
	for _, form := range f.asked {
		out = append(out, form.Get("refresh_token"))
	}
	return out
}

const googleSecret = "the-right-secret"

// webFixture is a registry whose Google web client asks clientIDP, over
// mailboxes connected through it that log in to one in-process server.
type webFixture struct {
	t        *testing.T
	db       *store.Store
	repo     *account.Repository
	idp      *clientIDP
	imap     *providertest.IMAPServer
	registry *account.Registry
	log      *lockedLog
}

// newWebFixture is the fixture under a client; its endpoint is the fake's.
func newWebFixture(t *testing.T, client account.OAuthClient) *webFixture {
	t.Helper()
	repo, db := newRepo(t)
	f := &webFixture{t: t, db: db, repo: repo,
		imap: providertest.NewIMAPServer(t, providertest.IMAPOptions{AnyUser: true})}
	f.idp = newClientIDP(t, googleSecret, f.imap.AcceptToken)
	f.restart(client)
	return f
}

// restart is the daemon started again under client: another registry over the
// same database.
func (f *webFixture) restart(client account.OAuthClient) {
	f.t.Helper()
	if f.registry != nil {
		_ = f.registry.Close()
	}
	client.ClientID = googleClient
	client.Endpoint = oauth2.Endpoint{AuthURL: f.idp.server.URL + "/authorize", TokenURL: f.idp.server.URL + "/token"}
	f.log = &lockedLog{}
	registry := account.NewRegistry(f.t.Context(), f.repo, account.RegistryOptions{
		GoogleWeb: client, PublicURL: publicURL, SpoolDir: f.t.TempDir(),
		AllowInsecureAuth: true, AllowPrivate: true,
		RedirectIMAP: map[string]string{"imap.example.com:993": f.imap.Addr},
		Log:          slog.New(slog.NewTextHandler(f.log, &slog.HandlerOptions{Level: slog.LevelDebug})),
	})
	registry.ProofWaitsForTest(time.Millisecond, time.Millisecond)
	f.registry = registry
	f.t.Cleanup(func() { _ = registry.Close() })
}

// connect is a Gmail mailbox connected through the web client, whose stored
// access token the mail server takes and lasts for left.
func (f *webFixture) connect(name string, left time.Duration) account.Account {
	f.t.Helper()
	a := seed(f.t, f.repo, name+"@example.com", provider.KindGmail)
	f.imap.AcceptToken("stored-" + name)
	if err := f.repo.SaveGrant(f.t.Context(), a.ID, &oauth2.Token{
		AccessToken: "stored-" + name, RefreshToken: "grant-" + name, TokenType: "Bearer", Expiry: time.Now().Add(left),
	}, account.ClientWeb); err != nil {
		f.t.Fatal(err)
	}
	return a
}

// open logs in to the mailbox once, as every use of it does.
func (f *webFixture) open(a account.Account) error {
	f.t.Helper()
	mb, err := f.registry.Mailbox(f.t.Context(), a.ID)
	if err != nil {
		return err
	}
	session, err := mb.Open(f.t.Context(), provider.RoleInteractive)
	if err != nil {
		return err
	}
	return session.Close()
}

// stored is the tokens the database keeps for a mailbox.
func (f *webFixture) stored(a account.Account) (access, refresh string) {
	f.t.Helper()
	token, err := f.repo.Token(f.t.Context(), a.ID)
	if err != nil {
		f.t.Fatal(err)
	}
	return token.AccessToken, token.RefreshToken
}

// stands checks a mailbox's state and why it is in it.
func (f *webFixture) stands(a account.Account, state account.State, reason string) {
	f.t.Helper()
	got, err := f.repo.Get(f.t.Context(), a.ID)
	if err != nil {
		f.t.Fatal(err)
	}
	if got.State != state || got.StateReason != reason {
		f.t.Errorf("%s is %s, %q; want %s, %q", a.ID, got.State, got.StateReason, state, reason)
	}
}

// client checks where the web client stands.
func (f *webFixture) client(want account.WebClientState) {
	f.t.Helper()
	if got := f.registry.WebClientState(provider.KindGmail); got != want {
		f.t.Errorf("the client is %s, want %s", got, want)
	}
}

func TestTheExportedAddressRuleIsTheLinksOwn(t *testing.T) {
	// Two addresses canonicalise alike exactly when a workspace takes them
	// for one mailbox.
	for _, c := range []struct {
		kind provider.Kind
		a, b string
	}{
		{provider.KindGmail, "ana.doe@gmail.com", "AnaDoe+news@googlemail.com"},
		{provider.KindGmail, "ana.doe@example.com", "ANA.DOE@example.com"},
		{provider.KindGmail, "ana.doe@example.com", "anadoe@example.com"},
		{provider.KindGmail, "ana@gmail.com", "bea@gmail.com"},
		{provider.KindMicrosoft, "ana.doe@outlook.com", "Ana.Doe@Outlook.com"},
		{provider.KindMicrosoft, "ana.doe@outlook.com", "anadoe@outlook.com"},
	} {
		repo, _ := newRepo(t)
		seed(t, repo, c.a, c.kind)
		_, err := repo.Create(t.Context(), account.Account{
			ID: "acc_second", Email: c.b, Provider: c.kind, AuthKind: "oauth2", IMAPHost: "h", IMAPPort: 993,
			SMTPHost: "h", SMTPPort: 587, SMTPTLS: "starttls", LoginUser: c.b,
		}, "")
		if err != nil && !errors.Is(err, account.ErrDuplicate) {
			t.Fatal(err)
		}
		same := account.CanonicalAddress(c.kind, c.a) == account.CanonicalAddress(c.kind, c.b)
		if same != errors.Is(err, account.ErrDuplicate) {
			t.Errorf("%s and %s: one address %t, one mailbox %v", c.a, c.b, same, err)
		}
	}
}

func TestAnIdentityCheckReturnsNoSubjectAndNoTenant(t *testing.T) {
	// The signature is what keeps the identifiers from the caller: a string
	// and an error, and no struct somebody could add a field to.
	out := reflect.TypeOf(account.IdentityAddress)
	if out.NumOut() != 2 || out.Out(0).Kind() != reflect.String || !out.Out(1).Implements(reflect.TypeFor[error]()) {
		t.Fatalf("IdentityAddress returns %v", out)
	}
	for _, c := range []struct {
		kind   provider.Kind
		client account.OAuthClient
		claims map[string]any
	}{
		{provider.KindGmail, google, googleClaims("ana@gmail.com")},
		{provider.KindMicrosoft, microsoft, microsoftClaims("ana@outlook.com", consumers)},
	} {
		name := func(claims map[string]any, now time.Time) (string, error) {
			token := (&oauth2.Token{AccessToken: "a"}).WithExtra(map[string]any{"id_token": idToken(t, claims)})
			return account.IdentityAddress(c.kind, c.client, token, now)
		}
		want, _ := c.claims["email"].(string)
		if got, err := name(c.claims, time.Now()); err != nil || got != want {
			t.Errorf("%s: %q, %v", c.kind, got, err)
		}
		// Held to every check a link's is, a subject included, and every
		// refusal says only which.
		for check, bad := range map[string]map[string]any{
			"audience": with(c.claims, map[string]any{"aud": "another"}),
			"issuer":   with(c.claims, map[string]any{"iss": "https://example.test"}),
			"subject":  with(c.claims, map[string]any{"sub": nil}),
		} {
			got, err := name(bad, time.Now())
			refusedFor(t, string(c.kind), check, got, err)
			for _, never := range []string{googleSubject, microsoftSubject, consumers, want} {
				if err != nil && strings.Contains(err.Error(), never) {
					t.Errorf("%s: the refusal says %q: %v", c.kind, never, err)
				}
			}
		}
		if got, err := name(c.claims, time.Now().Add(48*time.Hour)); !errors.Is(err, account.ErrNoAddress) || got != "" {
			t.Errorf("%s: a token two days old: %q, %v", c.kind, got, err)
		}
	}
	if got, err := account.IdentityAddress(provider.KindGmail, google, &oauth2.Token{AccessToken: "a"}, time.Now()); got != "" ||
		!errors.Is(err, account.ErrNoAddress) {
		t.Errorf("a grant without an ID token: %q, %v", got, err)
	}
}

func TestAnUnusableClientNeverMovesAMailboxToErrorNorNeedsReauth(t *testing.T) {
	f := newWebFixture(t, account.OAuthClient{ClientSecret: googleSecret})
	valid, ended := f.connect("valid", time.Hour), f.connect("ended", -time.Hour)
	refused := f.connect("refused", time.Hour)
	f.restart(account.OAuthClient{Unusable: true})
	f.client(account.WebClientUnopened)

	// The access token held is used until it ends, inside the window an
	// ordinary source would refresh it in too.
	if err := f.open(valid); err != nil {
		t.Errorf("a mailbox whose access token is still good: %v", err)
	}
	soon := f.connect("soon", 2*time.Minute)
	if err := f.open(soon); err != nil {
		t.Errorf("a mailbox whose access token has two minutes left: %v", err)
	}

	// Then every use is refused as a rejected client's is, for now. So is
	// one whose access token the mail server refuses: handing the same one
	// over again would read as a grant that ended.
	f.imap.RejectToken("stored-refused")
	for _, a := range []account.Account{ended, refused} {
		for range 2 {
			err := f.open(a)
			if !errors.Is(err, provider.ErrTemporary) || !errors.Is(err, account.ErrClientRejected) ||
				errors.Is(err, provider.ErrNeedsReauth) {
				t.Errorf("%s: %v; want a temporary refusal of the client", a.ID, err)
			}
		}
	}
	for _, a := range []account.Account{valid, soon, ended, refused} {
		f.stands(a, account.StateActive, "")
	}
	if access, refresh := f.stored(ended); access != "stored-ended" || refresh != "grant-ended" {
		t.Errorf("the token stored changed: %q, %q", access, refresh)
	}
	// Nor does a proof ask anything of a client with no secret.
	if got := f.registry.ProveWebClient(t.Context(), provider.KindGmail); got != account.WebClientUnopened {
		t.Errorf("a proof of a client that has not opened: %s", got)
	}
	if asked := f.idp.refreshed(); len(asked) != 0 {
		t.Errorf("the provider was asked with no secret: %v", asked)
	}
	f.client(account.WebClientUnopened)
}

func TestAnUnusableClientOffersNoNewConsent(t *testing.T) {
	f := newWebFixture(t, account.OAuthClient{ClientSecret: googleSecret})
	working := f.connect("working", time.Hour)
	pending := seed(t, f.repo, "pending@example.com", provider.KindGmail)
	if !f.registry.Availability(provider.KindGmail).Web {
		t.Fatal("a client with its secret offers no consent")
	}
	// Two consents on their way when the daemon starts again without the
	// client's secret.
	before := map[string]string{}
	for _, a := range []account.Account{working, pending} {
		flow, err := f.registry.StartAuth(t.Context(), a.ID, account.FlowWeb, "")
		if err != nil {
			t.Fatal(err)
		}
		before[a.ID] = flow.State
	}
	f.restart(account.OAuthClient{Unusable: true})

	if f.registry.Availability(provider.KindGmail).Web || f.registry.Availability(provider.KindGmail).OAuth() {
		t.Error("a consent is offered that could not end")
	}
	person := (&linkFixture{t: t, db: f.db}).person("ana@example.test")
	if _, _, err := f.registry.StartLink(t.Context(), account.LinkStart{
		Provider: provider.KindGmail, OwnerUserID: person.ID,
	}); !errors.Is(err, account.ErrFlowUnavailable) {
		t.Errorf("a link at the provider: %v", err)
	}
	// The returns of the two are refused with nothing asked; only the
	// mailbox still waiting for its first consent says so.
	for id, state := range before {
		_, err := f.registry.CompleteFlow(t.Context(), account.Redirect{Code: "the-code", State: state}, "")
		if !errors.Is(err, account.ErrClientRejected) {
			t.Errorf("%s: a return: %v", id, err)
		}
	}
	f.stands(working, account.StateActive, "")
	f.stands(pending, account.StateError, account.ReasonClientRejected)
	if asked := f.idp.refreshed(); len(asked) != 0 {
		t.Errorf("the provider was asked with no secret: %v", asked)
	}
	if _, err := f.registry.StartAuth(t.Context(), working.ID, account.FlowWeb, ""); !errors.Is(err, account.ErrFlowUnavailable) {
		t.Errorf("a consent started again: %v", err)
	}
	f.stands(working, account.StateActive, "")
}

func TestAClientSecretThatOpensLaterIsUsedWithoutARestart(t *testing.T) {
	f := newWebFixture(t, account.OAuthClient{Unusable: true})
	valid, ended, later := f.connect("valid", time.Hour), f.connect("ended", -time.Hour), f.connect("later", -time.Hour)
	refused := f.connect("refused", time.Hour)
	f.imap.RejectToken("stored-refused")
	// Each source is built, and used, before the secret opens.
	if err := f.open(valid); err != nil {
		t.Fatal(err)
	}
	for _, a := range []account.Account{ended, refused} {
		if err := f.open(a); !errors.Is(err, account.ErrClientRejected) {
			t.Fatalf("%s before the secret opened: %v", a.ID, err)
		}
	}

	f.registry.OpenWebClient(provider.KindMicrosoft, "another client's")
	f.client(account.WebClientUnopened)
	f.registry.OpenWebClient(provider.KindGmail, googleSecret)
	f.client(account.WebClientUnproved)
	if !f.registry.Availability(provider.KindGmail).Web {
		t.Error("no consent is offered once the secret opened")
	}
	for _, a := range []account.Account{valid, ended, refused, later} {
		if err := f.open(a); err != nil {
			t.Errorf("%s once the secret opened: %v", a.ID, err)
		}
	}
	// Refreshed where the token had ended or been refused, and only there.
	asked := f.idp.refreshed()
	slices.Sort(asked)
	if !slices.Equal(asked, []string{"grant-ended", "grant-later", "grant-refused"}) {
		t.Errorf("refreshed %v", asked)
	}
	f.client(account.WebClientProved)

	// A client that is usable already is never given another secret.
	f.registry.OpenWebClient(provider.KindGmail, "too late")
	f.client(account.WebClientProved)
	if err := f.open(f.connect("next", -time.Hour)); err != nil {
		t.Errorf("a refresh after a second secret was offered: %v", err)
	}
}

func TestASourceBuiltWhileTheSecretOpensNeverKeepsTheUnusableClient(t *testing.T) {
	for range 20 {
		f := newWebFixture(t, account.OAuthClient{Unusable: true})
		ended := f.connect("ended", -time.Hour)
		var both sync.WaitGroup
		both.Go(func() { _ = f.open(ended) })
		both.Go(func() { f.registry.OpenWebClient(provider.KindGmail, googleSecret) })
		both.Wait()
		if err := f.open(ended); err != nil {
			t.Fatalf("once the secret opened: %v", err)
		}
	}
}

func TestAProofRefreshesOneMailboxAndStoresItAsARefresh(t *testing.T) {
	f := newWebFixture(t, account.OAuthClient{ClientSecret: googleSecret})
	first, second := f.connect("first", time.Hour), f.connect("second", time.Hour)
	// The mailbox that syncs is asked before the older one that does not.
	exec(t, f.db, `UPDATE accounts SET sync_enabled_at = 1 WHERE id = ?`, second.ID)
	f.client(account.WebClientUnproved)

	if got := f.registry.ProveWebClient(t.Context(), provider.KindGmail); got != account.WebClientProved {
		t.Fatalf("the proof ended %s", got)
	}
	f.client(account.WebClientProved)
	if asked := f.idp.refreshed(); !slices.Equal(asked, []string{"grant-second"}) {
		t.Fatalf("refreshed %v; want one mailbox, the one that syncs", asked)
	}
	if access, refresh := f.stored(second); access != "fresh-1" || refresh != "grant-second/1" {
		t.Errorf("stored %q, %q; want what the refresh brought, its rotated half too", access, refresh)
	}
	if access, refresh := f.stored(first); access != "stored-first" || refresh != "grant-first" {
		t.Errorf("the other mailbox's token changed: %q, %q", access, refresh)
	}
	// And handed out from then on: the next login uses it, asking nothing.
	if err := f.open(second); err != nil {
		t.Fatal(err)
	}
	attempts := f.imap.AuthAttempts()
	if len(attempts) != 1 || attempts[0] != "fresh-1" || len(f.idp.refreshed()) != 1 {
		t.Errorf("logged in with %v after %d refreshes", attempts, len(f.idp.refreshed()))
	}
	// Once per start: a client already told of is not asked again.
	f.registry.ProveWebClient(t.Context(), provider.KindGmail)
	if len(f.idp.refreshed()) != 1 {
		t.Errorf("a second proof asked again: %v", f.idp.refreshed())
	}
	for _, never := range []string{googleSecret, googleClient, first.ID, second.ID, "example.com", "grant-", "fresh-"} {
		if strings.Contains(f.log.String(), never) {
			t.Errorf("the log says %q:\n%s", never, f.log)
		}
	}
}

func TestAFailedProofLeavesTheMailboxsTokenAndStateAlone(t *testing.T) {
	for name, c := range map[string]struct {
		secret string
		down   bool
		want   account.WebClientState
		asked  int
	}{
		"a refused client":          {secret: "deleted-there", want: account.WebClientRejected, asked: 1},
		"a provider with no answer": {secret: googleSecret, down: true, want: account.WebClientUnproved, asked: 3},
	} {
		t.Run(name, func(t *testing.T) {
			f := newWebFixture(t, account.OAuthClient{ClientSecret: c.secret})
			a := f.connect("one", time.Hour)
			f.idp.set(func(i *clientIDP) { i.down = c.down })

			if got := f.registry.ProveWebClient(t.Context(), provider.KindGmail); got != c.want {
				t.Errorf("the proof ended %s, want %s", got, c.want)
			}
			if asked := f.idp.refreshed(); len(asked) != c.asked {
				t.Errorf("asked %d times, want %d", len(asked), c.asked)
			}
			f.stands(a, account.StateActive, "")
			if access, refresh := f.stored(a); access != "stored-one" || refresh != "grant-one" {
				t.Errorf("stored %q, %q", access, refresh)
			}
			// The access token it had goes on being used, asking nothing.
			if err := f.open(a); err != nil {
				t.Errorf("the mailbox after the proof: %v", err)
			}
			if asked := f.idp.refreshed(); len(asked) != c.asked {
				t.Errorf("a login after the proof refreshed: %v", asked)
			}
			for _, never := range []string{c.secret, googleClient, a.ID, "example.com", "grant-", "stored-"} {
				if strings.Contains(f.log.String(), never) {
					t.Errorf("the log says %q:\n%s", never, f.log)
				}
			}
		})
	}
}

func TestAProofWhoseMailboxsGrantEndedAsksAnotherAndThreeAtMost(t *testing.T) {
	t.Run("the next one answers", func(t *testing.T) {
		f := newWebFixture(t, account.OAuthClient{ClientSecret: googleSecret})
		gone, good := f.connect("a-gone", time.Hour), f.connect("b-good", time.Hour)
		f.idp.set(func(i *clientIDP) { i.dead["grant-a-gone"] = true })
		if got := f.registry.ProveWebClient(t.Context(), provider.KindGmail); got != account.WebClientProved {
			t.Errorf("the proof ended %s", got)
		}
		// Its own grant did end, which any refresh would have found.
		f.stands(gone, account.StateNeedsReauth, account.ReasonRefreshTokenInvalid)
		f.stands(good, account.StateActive, "")
	})
	t.Run("three ended and there are more", func(t *testing.T) {
		f := newWebFixture(t, account.OAuthClient{ClientSecret: googleSecret})
		for _, name := range []string{"a", "b", "c", "d", "e"} {
			f.connect(name, time.Hour)
			f.idp.set(func(i *clientIDP) { i.dead["grant-"+name] = true })
		}
		if got := f.registry.ProveWebClient(t.Context(), provider.KindGmail); got != account.WebClientUnproved {
			t.Errorf("the proof ended %s", got)
		}
		if asked := f.idp.refreshed(); !slices.Equal(asked, []string{"grant-a", "grant-b", "grant-c"}) {
			t.Errorf("asked with %v", asked)
		}
	})
	t.Run("the only one ended", func(t *testing.T) {
		f := newWebFixture(t, account.OAuthClient{ClientSecret: googleSecret})
		f.connect("only", time.Hour)
		f.idp.set(func(i *clientIDP) { i.dead["grant-only"] = true })
		if got := f.registry.ProveWebClient(t.Context(), provider.KindGmail); got != account.WebClientNoMailbox {
			t.Errorf("the proof ended %s", got)
		}
	})
}

func TestAProofAsksOnlyALiveMailboxTheWebClientConnected(t *testing.T) {
	f := newWebFixture(t, account.OAuthClient{ClientSecret: googleSecret})
	installed := seed(t, f.repo, "installed@example.com", provider.KindGmail)
	if err := f.repo.SaveGrant(t.Context(), installed.ID, &oauth2.Token{
		AccessToken: "x", RefreshToken: "grant-installed", Expiry: time.Now().Add(time.Hour),
	}, account.ClientInstalled); err != nil {
		t.Fatal(err)
	}
	seed(t, f.repo, "never-connected@example.com", provider.KindGmail)
	removeBySQL(t, f.db, f.connect("removed", time.Hour).ID)
	off := f.connect("off", time.Hour)
	if err := f.repo.MarkNeedsReauth(t.Context(), off.ID, account.ReasonRefreshTokenInvalid); err != nil {
		t.Fatal(err)
	}
	// Nothing of a closed team is used, its mailboxes' grants included.
	people := &visibilityFixture{t: t, repo: f.repo, db: f.db, ws: workspace.NewRepository(f.db, nil)}
	owner := people.person("owner@example.test").ID
	team, err := people.ws.CreateTeam(t.Context(), "Team", owner, nil)
	if err != nil {
		t.Fatal(err)
	}
	closed := people.link("acc_closed", team.ID, owner, "team@example.com")
	if err := f.repo.SaveGrant(t.Context(), closed.ID, &oauth2.Token{
		AccessToken: "x", RefreshToken: "grant-closed", Expiry: time.Now().Add(time.Hour),
	}, account.ClientWeb); err != nil {
		t.Fatal(err)
	}
	if _, _, err := people.ws.SetClosed(t.Context(), team.ID, true); err != nil {
		t.Fatal(err)
	}
	if got := f.registry.ProveWebClient(t.Context(), provider.KindGmail); got != account.WebClientNoMailbox {
		t.Errorf("the proof ended %s", got)
	}
	if asked := f.idp.refreshed(); len(asked) != 0 {
		t.Errorf("asked with %v", asked)
	}
	// Nor for a client nobody configured.
	if got := f.registry.ProveWebClient(t.Context(), provider.KindMicrosoft); got != account.WebClientUnset {
		t.Errorf("a client that is not configured: %s", got)
	}
}

func TestEveryLaterRefreshKeepsWhereAClientStandsTrue(t *testing.T) {
	f := newWebFixture(t, account.OAuthClient{ClientSecret: googleSecret})
	if got := f.registry.ProveWebClient(t.Context(), provider.KindGmail); got != account.WebClientNoMailbox {
		t.Fatalf("with no mailbox: %s", got)
	}
	if err := f.open(f.connect("first", -time.Hour)); err != nil {
		t.Fatal(err)
	}
	f.client(account.WebClientProved)

	// The secret is deleted at the provider, and later put back.
	f.idp.set(func(i *clientIDP) { i.secret = "another" })
	second := f.connect("second", -time.Hour)
	if err := f.open(second); !errors.Is(err, account.ErrClientRejected) {
		t.Fatalf("a refresh with a secret deleted there: %v", err)
	}
	f.client(account.WebClientRejected)
	f.stands(second, account.StateActive, "")

	// A provider that does not answer says nothing of the client.
	f.idp.set(func(i *clientIDP) { i.down = true })
	if err := f.open(second); !errors.Is(err, provider.ErrTemporary) {
		t.Fatalf("a provider that is down: %v", err)
	}
	f.client(account.WebClientRejected)

	f.idp.set(func(i *clientIDP) { i.down, i.secret = false, googleSecret })
	if err := f.open(second); err != nil {
		t.Fatal(err)
	}
	f.client(account.WebClientProved)
}

func TestAFirstMailboxConnectedTellsWhereItsClientStands(t *testing.T) {
	// A provider nobody has a mailbox at is proved by the first consent.
	for _, kind := range []provider.Kind{provider.KindGmail, provider.KindMicrosoft} {
		f := newLinkFixture(t)
		if got := f.registry.ProveWebClient(t.Context(), kind); got != account.WebClientNoMailbox {
			t.Fatalf("%s with no mailbox: %s", kind, got)
		}
		f.names(kind, "ana@example.test")
		owner := f.person("ana@example.test").ID
		_, flow := f.start(owner, kind, "")
		if _, err := f.complete(flow, owner, account.LinkCompletion{}); err != nil {
			t.Fatal(err)
		}
		if got := f.registry.WebClientState(kind); got != account.WebClientProved {
			t.Errorf("%s once a mailbox was linked: %s", kind, got)
		}
	}
}

func TestAWebClientIsAlwaysInOneOfTheStatesReported(t *testing.T) {
	states := account.WebClientStates()
	if len(states) != 6 {
		t.Fatalf("%d states: %v", len(states), states)
	}
	for name, client := range map[account.WebClientState]account.OAuthClient{
		account.WebClientUnproved: {ClientID: "x", ClientSecret: "y"},
		account.WebClientUnopened: {ClientID: "x", Unusable: true},
		account.WebClientUnset:    {},
	} {
		repo, _ := newRepo(t)
		registry := account.NewRegistry(t.Context(), repo, account.RegistryOptions{GoogleWeb: client})
		if got := registry.WebClientState(provider.KindGmail); got != name || !slices.Contains(states, got) {
			t.Errorf("%+v starts %s, want %s", client, got, name)
		}
	}
	if account.WebClientName(provider.KindGmail) != "google_web" || account.WebClientName(provider.KindMicrosoft) != "microsoft_web" ||
		account.WebClientName(provider.KindIMAP) != "" {
		t.Error("the clients' names changed: a script of the host waits for them")
	}
}
