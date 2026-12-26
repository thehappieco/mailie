package sync_test

import (
	"bytes"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/thehappieco/mailie/internal/provider"
	imapprovider "github.com/thehappieco/mailie/internal/provider/imap"
	"github.com/thehappieco/mailie/internal/provider/providertest"
	"github.com/thehappieco/mailie/internal/store"
)

// What the engine makes of a mail server that refuses its logins: what it
// logs, and what it keeps of it on the mailbox.

// repeated is a password that has to be quoted in a LOGIN command, in parts no
// other text here holds.
const repeated = `quartz"violin\marble-saffron`

// logText is a log the engine writes while a test reads it.
type logText struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *logText) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *logText) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

// onScriptedServer is the engine over a mailbox that signs in with a password
// to a server that answers as answer says, run until it failed at least twice
// in a row.
func onScriptedServer(t *testing.T, answer func(tag, command string) string) (*harness, *providertest.ScriptedIMAP, *logText) {
	t.Helper()
	srv := providertest.NewScriptedIMAP(t, "* OK [CAPABILITY IMAP4rev1] scripted", answer)
	mb, err := imapprovider.New(provider.Config{
		Kind: provider.KindIMAP, IMAPAddr: srv.Addr, SpoolDir: t.TempDir(), AllowInsecureAuth: true,
		Credentials: provider.Credentials{User: "person@mail.example", Password: repeated},
	})
	if err != nil {
		t.Fatal(err)
	}
	logs := &logText{}
	h := newHarness(t, setup{kind: provider.KindIMAP, mailbox: mb,
		log: slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))})
	h.exec(`UPDATE accounts SET auth_kind = 'password' WHERE id = ?`, h.account)
	h.start()
	h.waitFor("two failures", 10*time.Second, func() bool {
		return h.count(`SELECT consecutive_failures FROM accounts WHERE id = ?`, h.account) >= 2
	})
	h.stop()
	return h, srv, logs
}

func TestAServerThatRepeatsTheLoginPutsNoPasswordInTheSyncLog(t *testing.T) {
	for _, status := range []string{"NO", "BAD"} {
		t.Run(status, func(t *testing.T) {
			h, srv, logs := onScriptedServer(t, providertest.RepeatsLogin(status))
			if sent := strings.Join(srv.Commands(), "\n"); len(providertest.PartsOf(repeated, sent)) != 4 {
				t.Fatalf("the server was not sent the password: %q", sent)
			}
			said := logs.String()
			if !strings.Contains(said, `server="imap: `+status+`"`) {
				t.Errorf("the log does not say how the login was refused:\n%s", said)
			}
			if found := providertest.PartsOf(repeated, said); len(found) > 0 {
				t.Errorf("%q of the password is in the log:\n%s", found, said)
			}
			var kept string
			if err := h.db.Reader().QueryRowContext(t.Context(),
				`SELECT last_error || ' ' || state_reason FROM accounts WHERE id = ?`, h.account).Scan(&kept); err != nil {
				t.Fatal(err)
			}
			if found := providertest.PartsOf(repeated, kept); len(found) > 0 {
				t.Errorf("%q of the password is kept on the mailbox: %q", found, kept)
			}
		})
	}
}

func TestAServerThatRepeatsTheLoginLaterPutsNoPasswordInTheSyncLog(t *testing.T) {
	var login atomic.Value
	_, _, logs := onScriptedServer(t, func(tag, command string) string {
		switch {
		case strings.HasPrefix(command, "LOGIN"):
			login.Store(command)
			return tag + " OK [CAPABILITY IMAP4rev1] in\r\n"
		case strings.HasPrefix(command, "CAPABILITY"):
			return "* CAPABILITY IMAP4rev1\r\n" + tag + " OK done\r\n"
		}
		return tag + " BAD out of step after " + login.Load().(string) + "\r\n"
	})
	said := logs.String()
	if !strings.Contains(said, `server="imap: BAD"`) {
		t.Errorf("the log does not say what the server answered:\n%s", said)
	}
	if found := providertest.PartsOf(repeated, said); len(found) > 0 {
		t.Errorf("%q of the password is in the log:\n%s", found, said)
	}
}

// signedIn is how h's mailbox stands: its state, why, and its last failures.
func signedIn(t *testing.T, h *harness) (state, reason, last string, failures int) {
	t.Helper()
	if err := h.db.Reader().QueryRowContext(t.Context(),
		`SELECT state, state_reason, last_error, consecutive_failures FROM accounts WHERE id = ?`,
		h.account).Scan(&state, &reason, &last, &failures); err != nil {
		t.Fatal(err)
	}
	return state, reason, last, failures
}

func TestAPasswordRefusedByAServerThatAlsoNamesIMAPIsCountedAsRefused(t *testing.T) {
	h, _, _ := onScriptedServer(t, func(tag, _ string) string {
		return tag + " NO [AUTHENTICATIONFAILED] LOGIN invalid credentials or IMAP is disabled, please verify your email settings\r\n"
	})
	if state, _, last, failures := signedIn(t, h); state != "active" || !store.PasswordRefused("password", last, failures) {
		t.Errorf("the mailbox is %s after %d failures, the last %q; want its password refused", state, failures, last)
	}
}

func TestAMailboxWhoseIMAPIsOffStaysActiveAndItsPasswordIsNotCountedAsRefused(t *testing.T) {
	h, _, _ := onScriptedServer(t, func(tag, _ string) string {
		return tag + " NO [AUTHENTICATIONFAILED] IMAP is disabled for this account\r\n"
	})
	state, reason, last, failures := signedIn(t, h)
	if state != "active" || reason != "" || last != "not_connected" {
		t.Errorf("the mailbox is %s, %q, for %q; want active, for not_connected", state, reason, last)
	}
	if store.PasswordRefused("password", last, failures) {
		t.Errorf("its password reads as refused after %d logins", failures)
	}
}
