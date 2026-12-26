package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/oauth2"

	"github.com/thehappieco/mailie/internal/account"
	"github.com/thehappieco/mailie/internal/config"
	"github.com/thehappieco/mailie/internal/obs"
	"github.com/thehappieco/mailie/internal/provider"
	"github.com/thehappieco/mailie/internal/secrets"
	"github.com/thehappieco/mailie/internal/secrets/secretstest"
	"github.com/thehappieco/mailie/internal/store"
)

const (
	envelopeName = "google-web.envelope"
	clientSecret = "GOCSPX-the-clients-secret"
	clientID     = "web.example"
)

// fakeKeyService is the daemon's sealer over a stand-in for the key service,
// which can be told to answer the client secrets' purpose, and it alone, some
// other way, and counts how often that purpose was asked for.
type fakeKeyService struct {
	secrets.Sealer

	mu sync.Mutex
	// answer replaces Open for an OAuth client's binding; nil opens it.
	answer func(context.Context) error
	asked  int
}

func (s *fakeKeyService) Open(ctx context.Context, b secrets.Binding, envelope []byte) ([]byte, error) {
	if b.Purpose == secrets.PurposeOAuthClient {
		s.mu.Lock()
		s.asked++
		answer := s.answer
		s.mu.Unlock()
		if answer != nil {
			if err := answer(ctx); err != nil {
				return nil, err
			}
		}
	}
	return s.Sealer.Open(ctx, b, envelope)
}

func (s *fakeKeyService) answers(with func(context.Context) error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.answer = with
}

func (s *fakeKeyService) tries() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.asked
}

// accessDenied is a refusal as the SDK gives one: a code, and a message that
// names the key and this server's role.
type accessDenied struct{}

func (accessDenied) ErrorCode() string { return "AccessDeniedException" }
func (accessDenied) Error() string {
	return "User: arn:aws:sts::111122223333:assumed-role/the-role is not authorized to perform: kms:Decrypt on " + testKMSKeyARN
}

func refusesAccess(context.Context) error { return accessDenied{} }

func neverAnswers(ctx context.Context) error {
	<-ctx.Done()
	return ctx.Err()
}

// sealedFixture is a daemon whose Google web client's secret is sealed under
// a key service, with two mailboxes connected through it: one whose access
// token is good for an hour, and one whose ended.
type sealedFixture struct {
	t      *testing.T
	cfg    config.Config
	sealer *fakeKeyService
	with   parts
	// registered is what the account registry was built with.
	registered chan account.RegistryOptions

	mu    sync.Mutex
	asked []url.Values
}

const (
	goodMailbox  = "acc_00000000000000a1"
	endedMailbox = "acc_00000000000000a2"
)

func newSealedFixture(t *testing.T) *sealedFixture {
	t.Helper()
	cfg := underKMS(localConfig(t))
	cfg.Credentials.Keys = nil
	cfg.PublicURL = "https://console.mailie.example"
	cfg.CredentialsDir = t.TempDir()
	cfg.GoogleWeb = config.OAuthClient{ClientID: clientID, SecretSealed: envelopeName}
	real, err := NewSealerWith(cfg, secretstest.NewWrapper("kms"))
	if err != nil {
		t.Fatal(err)
	}
	f := &sealedFixture{t: t, cfg: cfg, sealer: &fakeKeyService{Sealer: real},
		registered: make(chan account.RegistryOptions, 1)}

	// The provider's token endpoint: it takes the client by its secret.
	idp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		f.mu.Lock()
		f.asked = append(f.asked, r.Form)
		f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if r.Form.Get("client_secret") != clientSecret {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"invalid_client"}`))
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": "fresh", "refresh_token": "rotated", "token_type": "Bearer", "expires_in": 3600,
		})
	}))
	t.Cleanup(idp.Close)
	f.with = parts{
		sealer: func(context.Context, config.Config) (secrets.Sealer, error) { return f.sealer, nil },
		waits: clientWaits{
			open: 50 * time.Millisecond, first: 10 * time.Millisecond, longest: 20 * time.Millisecond, say: time.Hour,
		},
		registry: func(opts *account.RegistryOptions) {
			opts.GoogleWeb.Endpoint = oauth2.Endpoint{AuthURL: idp.URL + "/authorize", TokenURL: idp.URL + "/token"}
			f.registered <- *opts
		},
	}

	db, repo := f.open()
	defer func() { _ = db.Close() }()
	for id, left := range map[string]time.Duration{goodMailbox: time.Hour, endedMailbox: -time.Hour} {
		if _, err := repo.Create(t.Context(), account.Account{
			ID: id, Email: id + "@example.com", Provider: provider.KindGmail, AuthKind: "oauth2",
			IMAPHost: "imap.example.com", IMAPPort: 993, SMTPHost: "smtp.example.com", SMTPPort: 465, SMTPTLS: "implicit",
			LoginUser: id + "@example.com",
		}, ""); err != nil {
			t.Fatal(err)
		}
		if err := repo.SaveGrant(t.Context(), id, &oauth2.Token{
			AccessToken: "stored", RefreshToken: "refresh-" + id, TokenType: "Bearer", Expiry: time.Now().Add(left),
		}, account.ClientWeb); err != nil {
			t.Fatal(err)
		}
	}
	return f
}

// open opens the daemon's database beside it, or before it.
func (f *sealedFixture) open() (*store.Store, *account.Repository) {
	f.t.Helper()
	db, err := store.Open(f.t.Context(), f.cfg.DatabasePath(), store.Options{})
	if err != nil {
		f.t.Fatal(err)
	}
	return db, account.NewRepository(db, f.sealer)
}

// seal is plaintext sealed for ref by the daemon's sealer.
func (f *sealedFixture) seal(ref, plaintext string) []byte {
	f.t.Helper()
	envelope, err := f.sealer.Seal(f.t.Context(), secrets.OAuthClient(ref), []byte(plaintext))
	if err != nil {
		f.t.Fatal(err)
	}
	return envelope
}

// put writes the file the service manager would hand the daemon.
func (f *sealedFixture) put(envelope []byte) {
	f.t.Helper()
	if err := os.WriteFile(filepath.Join(f.cfg.CredentialsDir, envelopeName), envelope, 0o400); err != nil {
		f.t.Fatal(err)
	}
}

func (f *sealedFixture) start() *daemon {
	f.t.Helper()
	return startDaemonWith(f.t, f.cfg, Options{Version: "test"}, f.with)
}

// refreshed is the refresh tokens the provider was asked with.
func (f *sealedFixture) refreshed() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, form := range f.asked {
		out = append(out, form.Get("refresh_token"))
	}
	return out
}

// untouched checks both mailboxes are as they were before the daemon ran.
func (f *sealedFixture) untouched() {
	f.t.Helper()
	db, repo := f.open()
	defer func() { _ = db.Close() }()
	for _, id := range []string{goodMailbox, endedMailbox} {
		a, err := repo.Get(f.t.Context(), id)
		if err != nil {
			f.t.Fatal(err)
		}
		token, err := repo.Token(f.t.Context(), id)
		if err != nil {
			f.t.Fatal(err)
		}
		if a.State != account.StateActive || a.StateReason != "" || token.AccessToken != "stored" || token.RefreshToken != "refresh-"+id {
			f.t.Errorf("%s is %s, %q, with the token %q", id, a.State, a.StateReason, token.RefreshToken)
		}
	}
	if asked := f.refreshed(); len(asked) != 0 {
		f.t.Errorf("the provider was asked with no secret: %v", asked)
	}
}

// gauge is the state /metrics serves for a client; it checks that exactly one
// is 1 and every other 0.
func (d *daemon) gauge(t *testing.T, client string) string {
	t.Helper()
	body := fetch(t, http.MethodGet, d.base+"/metrics").body
	var now []string
	for _, state := range account.WebClientStates() {
		series := `mailserver_oauth_client_state{client="` + client + `",state="` + string(state) + `"} `
		line := logLine(body, series)
		switch strings.TrimPrefix(line, series) {
		case "1":
			now = append(now, string(state))
		case "0":
		default:
			t.Errorf("/metrics serves %q for %s", line, series)
		}
	}
	if len(now) != 1 {
		t.Fatalf("%s is in %v at once", client, now)
	}
	return now[0]
}

// awaitGauge waits for a client to reach a state.
func (d *daemon) awaitGauge(t *testing.T, client, want string) {
	t.Helper()
	deadline := time.Now().Add(daemonStart)
	for d.gauge(t, client) != want {
		if time.Now().After(deadline) {
			t.Fatalf("%s is %s after %s, want %s:\n%s", client, d.gauge(t, client), daemonStart, want, d.logs)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// saysNothing checks a log holds none of what no log may, and that no line
// about a client names the key service's key or this server's role there.
func saysNothing(t *testing.T, logs string) {
	t.Helper()
	for _, never := range []string{clientSecret, clientID, goodMailbox, endedMailbox, "refresh-", "rotated", "assumed-role"} {
		if strings.Contains(logs, never) {
			t.Errorf("the log says %q:\n%s", never, logs)
		}
	}
	for line := range strings.SplitSeq(logs, "\n") {
		if strings.Contains(line, "OAuth client") && strings.Contains(line, "arn:") {
			t.Errorf("a client's line names the key service's: %s", line)
		}
	}
}

func TestASealedClientSecretIsOpenedBeforeTheRegistryIsBuilt(t *testing.T) {
	f := newSealedFixture(t)
	f.put(f.seal(GoogleWebClientRef, clientSecret))
	d := f.start()

	built := <-f.registered
	if built.GoogleWeb.ClientSecret != clientSecret || built.GoogleWeb.Unusable || built.GoogleWeb.ClientID != clientID {
		t.Errorf("the registry was built with a client that is unusable: %t, with a secret %t",
			built.GoogleWeb.Unusable, built.GoogleWeb.ClientSecret != "")
	}
	// The provider then takes it, once, in the background.
	d.awaitGauge(t, "google_web", "proved")
	if got := d.gauge(t, "microsoft_web"); got != "unset" {
		t.Errorf("a client nobody configured is %s", got)
	}
	if asked := f.refreshed(); !slices.Equal(asked, []string{"refresh-" + goodMailbox}) {
		t.Errorf("refreshed %v; want the first mailbox, once", asked)
	}
	d.stop()
	if err := d.wait(); err != nil {
		t.Fatal(err)
	}
	db, repo := f.open()
	defer func() { _ = db.Close() }()
	if token, err := repo.Token(t.Context(), goodMailbox); err != nil || token.RefreshToken != "rotated" {
		t.Errorf("the refreshed token was not stored: %v", err)
	}
	if logs := d.logs.String(); !strings.Contains(logs, "google_web=sealed") {
		t.Errorf("the start does not say the client is sealed:\n%s", logs)
	} else {
		saysNothing(t, logs)
	}
}

func TestAClientSecretThatDoesNotOpenLeavesTheDaemonUpAndEveryMailboxAsItWas(t *testing.T) {
	for name, put := range map[string]func(*sealedFixture){
		"no file": func(*sealedFixture) {},
		"the other client's envelope": func(f *sealedFixture) {
			f.put(f.seal(MicrosoftWebClientRef, clientSecret))
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newSealedFixture(t)
			put(f)
			d := f.start()
			if built := <-f.registered; !built.GoogleWeb.Unusable || built.GoogleWeb.ClientSecret != "" {
				t.Errorf("the registry was built with a client that is unusable: %t", built.GoogleWeb.Unusable)
			}
			if got := d.gauge(t, "google_web"); got != "unopened" {
				t.Errorf("the client is %s", got)
			}
			line := logLine(d.logs.String(), "variable=MAIL_GOOGLE_WEB_CLIENT_SECRET_SEALED")
			if !strings.Contains(line, "level=ERROR") || !strings.Contains(line, "file="+envelopeName) {
				t.Errorf("the start says %q:\n%s", line, d.logs)
			}
			// Well past the waits of a later try, which none follows.
			tries := f.sealer.tries()
			time.Sleep(200 * time.Millisecond)
			if again := f.sealer.tries(); again != tries {
				t.Errorf("an envelope that does not open was tried %d more times", again-tries)
			}
			if a := fetch(t, http.MethodGet, d.base+"/v1/healthz"); a.status != http.StatusOK {
				t.Errorf("the health probe answered %d", a.status)
			}
			d.stop()
			if err := d.wait(); err != nil {
				t.Fatal(err)
			}
			f.untouched()
			saysNothing(t, d.logs.String())
		})
	}
}

func TestAKeyServiceThatRefusesOneClientsEnvelopeLeavesTheDaemonUp(t *testing.T) {
	for name, c := range map[string]struct {
		answer func(context.Context) error
		says   string
	}{
		"it refuses access":  {refusesAccess, "reason=key_service service_code=AccessDeniedException"},
		"it does not answer": {neverAnswers, "reason=key_service"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newSealedFixture(t)
			f.put(f.seal(GoogleWebClientRef, clientSecret))
			f.sealer.answers(c.answer)
			d := f.start()
			if built := <-f.registered; !built.GoogleWeb.Unusable {
				t.Error("the registry was built with a secret the key service refused to open")
			}
			line := logLine(d.logs.String(), "variable=MAIL_GOOGLE_WEB_CLIENT_SECRET_SEALED")
			if !strings.Contains(line, "level=ERROR") || !strings.Contains(line, c.says) {
				t.Errorf("the start says %q", line)
			}
			// It goes on trying, and the mailboxes stand meanwhile.
			deadline := time.Now().Add(daemonStart)
			for tries := f.sealer.tries(); f.sealer.tries() < tries+3; time.Sleep(time.Millisecond) {
				if time.Now().After(deadline) {
					t.Fatal("the envelope is not tried again")
				}
			}
			if got := d.gauge(t, "google_web"); got != "unopened" {
				t.Errorf("the client is %s", got)
			}
			f.untouched()

			// Once the key service answers, the client works with no restart,
			// and is proved then.
			f.sealer.answers(nil)
			d.awaitGauge(t, "google_web", "proved")
			d.stop()
			if err := d.wait(); err != nil {
				t.Fatal(err)
			}
			saysNothing(t, d.logs.String())
		})
	}
}

func TestASendHashRootThatDoesNotOpenStillStopsTheStart(t *testing.T) {
	f := newSealedFixture(t)
	f.put(f.seal(GoogleWebClientRef, clientSecret))
	db, _ := f.open()
	// The root as another key's daemon left it.
	if _, _, err := openSendHashRoot(t.Context(), db, secretstest.New("another")); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	logs := &lockedBuffer{}
	err := run(t.Context(), f.cfg, obs.NewLoggerTo(logs, "info", "text"), Options{}, f.with)
	if !errors.Is(err, store.ErrSendHashRoot) {
		t.Fatalf("the daemon ended with %v; want the root's refusal", err)
	}
	if f.sealer.tries() != 0 || len(f.registered) != 0 {
		t.Errorf("a client's envelope was tried %d times past a root that does not open", f.sealer.tries())
	}
}

func TestOnlyTheClientsOwnSealedFileIsASecret(t *testing.T) {
	// Each of these is a client held unusable, never a start that stops, and
	// never the wrong secret.
	f := newSealedFixture(t)
	other, err := NewSealerWith(f.cfg, secretstest.NewWrapper("another key"))
	if err != nil {
		t.Fatal(err)
	}
	elsewhere, err := other.Seal(t.Context(), secrets.OAuthClient(GoogleWebClientRef), []byte(clientSecret))
	if err != nil {
		t.Fatal(err)
	}
	extensions, err := f.sealer.Seal(t.Context(), secrets.ExtensionSecret("fixture"), []byte(clientSecret))
	if err != nil {
		t.Fatal(err)
	}
	good := f.seal(GoogleWebClientRef, clientSecret)
	outside := filepath.Join(t.TempDir(), "outside")
	if err := os.WriteFile(outside, good, 0o600); err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct {
		make   func(path string) error
		reason string
	}{
		"its own":                     {func(p string) error { return os.WriteFile(p, good, 0o400) }, ""},
		"no file":                     {func(string) error { return nil }, "no_envelope"},
		"a directory":                 {func(p string) error { return os.Mkdir(p, 0o700) }, "no_envelope"},
		"a link out of the directory": {func(p string) error { return os.Symlink(outside, p) }, "no_envelope"},
		"a link inside it": {func(p string) error {
			beside := filepath.Join(filepath.Dir(p), "beside")
			return errors.Join(os.WriteFile(beside, good, 0o400), os.Symlink("beside", p))
		}, "no_envelope"},
		"a pipe":       {func(p string) error { return syscall.Mkfifo(p, 0o600) }, "no_envelope"},
		"an empty one": {func(p string) error { return os.WriteFile(p, nil, 0o400) }, "does_not_open"},
		"too large": {func(p string) error {
			return os.WriteFile(p, append(bytes.Clone(good), make([]byte, maxClientEnvelope)...), 0o400)
		}, "no_envelope"},
		"the secret in clear":     {func(p string) error { return os.WriteFile(p, []byte(clientSecret), 0o400) }, "does_not_open"},
		"sealed for a neighbour":  {func(p string) error { return os.WriteFile(p, extensions, 0o400) }, "sealed_elsewhere"},
		"sealed under a lost key": {func(p string) error { return os.WriteFile(p, elsewhere, 0o400) }, "sealed_elsewhere"},
		"sealed empty": {func(p string) error {
			return os.WriteFile(p, f.seal(GoogleWebClientRef, ""), 0o400)
		}, "no_envelope"},
	} {
		cfg := f.cfg
		cfg.CredentialsDir = t.TempDir()
		if err := c.make(filepath.Join(cfg.CredentialsDir, envelopeName)); err != nil {
			t.Fatal(err)
		}
		logs := &lockedBuffer{}
		clients := openWebClients(t.Context(), f.sealer, cfg, f.with.waits, obs.NewLoggerTo(logs, "info", "text"))
		got := clients[0].registered()
		if c.reason == "" {
			if got.Unusable || got.ClientSecret != clientSecret || logs.String() != "" {
				t.Errorf("%s: unusable %t, said %q", name, got.Unusable, logs)
			}
			continue
		}
		if !got.Unusable || got.ClientSecret != "" || !ClientSecretLost(clients[0].unopened) {
			t.Errorf("%s: unusable %t, %v", name, got.Unusable, clients[0].unopened)
		}
		if !strings.Contains(logs.String(), "reason="+c.reason) {
			t.Errorf("%s: said %q; want the reason %s", name, logs, c.reason)
		}
		if strings.Contains(logs.String(), clientSecret) || strings.Contains(logs.String(), "Microsoft") {
			t.Errorf("%s: said %q", name, logs)
		}
	}

	// A service manager that handed the daemon nothing.
	cfg := f.cfg
	cfg.CredentialsDir = ""
	if c := openWebClients(t.Context(), f.sealer, cfg, f.with.waits, obs.NewLoggerTo(&lockedBuffer{}, "info", "text"))[0]; !errors.Is(c.unopened, ErrNoEnvelope) {
		t.Errorf("no credentials directory: %v", c.unopened)
	}
	// A client with its secret in clear, and one not configured, open nothing.
	tries := f.sealer.tries()
	cfg.GoogleWeb = config.OAuthClient{ClientID: clientID, ClientSecret: clientSecret}
	clients := openWebClients(t.Context(), f.sealer, cfg, f.with.waits, obs.NewLoggerTo(&lockedBuffer{}, "info", "text"))
	if got := clients[0].registered(); got.Unusable || got.ClientSecret != clientSecret {
		t.Errorf("a secret in clear: %t", got.Unusable)
	}
	if got := clients[1].registered(); got.Unusable || got.ClientID != "" {
		t.Errorf("a client not configured: %+v", got)
	}
	if f.sealer.tries() != tries {
		t.Error("a client with nothing sealed asked the key service")
	}
}

func TestAnUnopenedClientIsTriedAtDoublingWaitsAndSaidHourly(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, envelopeName), []byte("sealed"), 0o400); err != nil {
		t.Fatal(err)
	}
	logs := &lockedBuffer{}
	log := obs.NewLoggerTo(logs, "info", "text")
	said := func() int { return strings.Count(logs.String(), "level=ERROR") }

	synctest.Test(t, func(t *testing.T) {
		started := time.Now()
		sealer := &recordingSealer{}
		c := &webClient{kind: provider.KindGmail, ref: GoogleWebClientRef, variable: "MAIL_GOOGLE_WEB_CLIENT_SECRET_SEALED",
			config: config.OAuthClient{ClientID: clientID, SecretSealed: envelopeName}, unopened: accessDenied{}}
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan bool)
		go func() { done <- c.awaitOpen(ctx, sealer, dir, defaultClientWaits, log) }()

		time.Sleep(3*time.Hour + time.Minute)
		synctest.Wait()
		var waits []time.Duration
		last := started
		for _, at := range sealer.at() {
			waits = append(waits, at.Sub(last))
			last = at
		}
		want := []time.Duration{5, 10, 20, 40, 80, 160, 300, 300}
		for i := range want {
			want[i] *= time.Second
		}
		if len(waits) < len(want) || !slices.Equal(waits[:len(want)], want) || slices.Max(waits) != 5*time.Minute {
			t.Errorf("tried after %v", waits)
		}
		if said() != 3 {
			t.Errorf("said %d times in three hours:\n%s", said(), logs)
		}

		// An answer that the envelope does not open ends the tries, is said
		// at once, and then hourly.
		sealer.answerWith(secrets.ErrDecrypt)
		time.Sleep(10 * time.Minute)
		synctest.Wait()
		tries := len(sealer.at())
		time.Sleep(3 * time.Hour)
		synctest.Wait()
		if again := len(sealer.at()); again != tries {
			t.Errorf("tried %d more times once it does not open", again-tries)
		}
		if said() != 3+1+3 {
			t.Errorf("said %d times after another three hours:\n%s", said(), logs)
		}
		cancel()
		if <-done {
			t.Error("a client that never opened was taken for open")
		}
	})
	if got := defaultClientWaits.say; got != time.Hour {
		t.Errorf("said every %s", got)
	}
}

// recordingSealer refuses every envelope, and records when.
type recordingSealer struct {
	secrets.Sealer
	mu    sync.Mutex
	times []time.Time
	err   error
}

func (s *recordingSealer) Open(context.Context, secrets.Binding, []byte) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.times = append(s.times, time.Now())
	if s.err != nil {
		return nil, s.err
	}
	return nil, accessDenied{}
}

func (s *recordingSealer) at() []time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.times)
}

func (s *recordingSealer) answerWith(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.err = err
}

func TestAKeyServicesCodeIsSaidOnlyWhenItIsOneWord(t *testing.T) {
	for code, want := range map[string]string{
		"AccessDeniedException": "AccessDeniedException", "": "", "arn:aws:kms": "", "two words": "", strings.Repeat("a", 65): "",
	} {
		if got := serviceCode(coded(code)); got != want {
			t.Errorf("%q is said as %q", code, got)
		}
	}
	if got := serviceCode(errors.New("no code")); got != "" {
		t.Errorf("an error with no code is said as %q", got)
	}
}

type coded string

func (c coded) ErrorCode() string { return string(c) }
func (c coded) Error() string     { return "refused" }

// extended runs a daemon with one extension and returns what it answered.
func extended[T any](t *testing.T, cfg config.Config, with parts, ask func(context.Context, Deps) T) T {
	t.Helper()
	answer := make(chan T, 1)
	d := startDaemonWith(t, cfg, Options{Extensions: []Extension{func(ctx context.Context, _ *Router, d Deps) error {
		answer <- ask(ctx, d)
		return nil
	}}}, with)
	defer d.stop()
	return <-answer
}

// opening is what an extension got from opening something.
type opening struct {
	plaintext string
	err       error
}

func TestAnExtensionSealsAndOpensOnlyItsOwnKeys(t *testing.T) {
	cfg := localConfig(t)
	daemons, err := NewSealer(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	others := map[string][]byte{}
	for name, b := range map[string]secrets.Binding{
		"an extension's secret": secrets.ExtensionSecret("fixture/one"),
		"a mailbox's grant":     secrets.Credential("fixture/one", "oauth_token"),
		"a client's secret":     secrets.OAuthClient("fixture/one"),
	} {
		if others[name], err = daemons.Seal(t.Context(), b, []byte("not a key")); err != nil {
			t.Fatal(err)
		}
	}
	got := extended(t, cfg, parts{sealer: NewSealer, waits: defaultClientWaits}, func(ctx context.Context, d Deps) map[string]opening {
		out := map[string]opening{}
		try := func(name, ref string, envelope []byte) {
			p, err := d.OpenKey(ctx, ref, envelope)
			out[name] = opening{string(p), err}
		}
		sealed, err := d.SealKey(ctx, "fixture/one", []byte("a key it keeps"))
		out["sealing"] = opening{string(sealed), err}
		try("its own", "fixture/one", sealed)
		try("under another name", "fixture/two", sealed)
		for name, envelope := range others {
			try(name, "fixture/one", envelope)
		}
		_, err = d.SealKey(ctx, "Not A Ref", []byte("x"))
		out["sealing for a name no key service takes"] = opening{"", err}
		try("opening for a name no key service takes", "Not A Ref", sealed)
		// A key is no secret, nor a secret a key.
		p, err := d.OpenSecret(ctx, "fixture/one", sealed)
		out["a key as a secret"] = opening{string(p), err}
		return out
	})
	if r := got["sealing"]; r.err != nil || strings.Contains(r.plaintext, "a key it keeps") {
		t.Fatalf("sealing: %v", r.err)
	}
	// Sealed as the daemon seals now, for that purpose and name.
	if p, err := daemons.Open(t.Context(), secrets.ExtensionKey("fixture/one"), []byte(got["sealing"].plaintext)); err != nil ||
		string(p) != "a key it keeps" {
		t.Errorf("the daemon's sealer opens it as %q, %v", p, err)
	}
	if r := got["its own"]; r.err != nil || r.plaintext != "a key it keeps" {
		t.Errorf("its own: %q, %v", r.plaintext, r.err)
	}
	for _, name := range append(slices.Collect(maps.Keys(others)), "under another name", "a key as a secret") {
		if r := got[name]; r.plaintext != "" || !secrets.DoesNotOpen(r.err) {
			t.Errorf("%s: %q, %v; want an envelope that does not open", name, r.plaintext, r.err)
		}
	}
	for _, name := range []string{"sealing for a name no key service takes", "opening for a name no key service takes"} {
		if r := got[name]; !errors.Is(r.err, secrets.ErrBinding) {
			t.Errorf("%s: %v", name, r.err)
		}
	}
}

func TestAnExtensionNeverOpensTheCoresOwnClientSecrets(t *testing.T) {
	f := newSealedFixture(t)
	f.put(f.seal(GoogleWebClientRef, clientSecret))
	for name, envelope := range map[string][]byte{
		"own.envelope":       f.seal("fixture/web", "the extension's client's secret"),
		"microsoft.envelope": f.seal(MicrosoftWebClientRef, "the core's"),
	} {
		if err := os.WriteFile(filepath.Join(f.cfg.CredentialsDir, name), envelope, 0o400); err != nil {
			t.Fatal(err)
		}
	}
	got := extended(t, f.cfg, f.with, func(ctx context.Context, d Deps) map[string]opening {
		out := map[string]opening{}
		for name, ask := range map[string][2]string{
			"its own":                       {"fixture/web", "own.envelope"},
			"the core's Google client":      {GoogleWebClientRef, envelopeName},
			"the core's Microsoft client":   {MicrosoftWebClientRef, "microsoft.envelope"},
			"a core's name on its own file": {GoogleWebClientRef, "own.envelope"},
			"its own name on a core's file": {"fixture/web", envelopeName},
			"no file":                       {"fixture/web", "none.envelope"},
			"a path":                        {"fixture/web", "../" + envelopeName},
			"a name no key service takes":   {"Not A Ref", "own.envelope"},
		} {
			p, err := d.OpenOAuthClient(ctx, ask[0], ask[1])
			out[name] = opening{string(p), err}
		}
		return out
	})
	if r := got["its own"]; r.err != nil || r.plaintext != "the extension's client's secret" {
		t.Errorf("its own: %v", r.err)
	}
	for name, want := range map[string]error{
		"the core's Google client": ErrOAuthClientRef, "the core's Microsoft client": ErrOAuthClientRef,
		"a core's name on its own file": ErrOAuthClientRef, "its own name on a core's file": secrets.ErrDecrypt,
		"no file": ErrNoEnvelope, "a path": ErrNoEnvelope, "a name no key service takes": secrets.ErrBinding,
	} {
		if r := got[name]; r.plaintext != "" || !errors.Is(r.err, want) {
			t.Errorf("%s: %q, %v; want %v", name, r.plaintext, r.err, want)
		}
	}
	// What asking again does not change is told from what it may.
	for name, lost := range map[string]bool{
		"no file": true, "its own name on a core's file": true, "the core's Google client": false,
	} {
		if ClientSecretLost(got[name].err) != lost {
			t.Errorf("%s: %v reads as lost %t", name, got[name].err, !lost)
		}
	}
	if ClientSecretLost(accessDenied{}) || ClientSecretLost(context.DeadlineExceeded) {
		t.Error("a key service that did not answer reads as an envelope that is lost")
	}
}

func TestDepsTheDaemonDidNotMakeSealAndOpenNothing(t *testing.T) {
	d := Deps{Config: config.Config{CredentialsDir: t.TempDir()}}
	for name, err := range map[string]error{
		"SealKey": func() error { _, err := d.SealKey(t.Context(), "fixture/one", []byte("x")); return err }(),
		"OpenKey": func() error { _, err := d.OpenKey(t.Context(), "fixture/one", []byte("x")); return err }(),
		"OpenOAuthClient": func() error {
			_, err := d.OpenOAuthClient(t.Context(), "fixture/web", "own.envelope")
			return err
		}(),
	} {
		if !errors.Is(err, ErrNoSealer) {
			t.Errorf("%s: %v; want ErrNoSealer", name, err)
		}
	}
}
