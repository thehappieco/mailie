package account_test

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"net"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/thehappieco/mailie/internal/account"
	"github.com/thehappieco/mailie/internal/provider"
	"github.com/thehappieco/mailie/internal/provider/providertest"
	"github.com/thehappieco/mailie/internal/store"
)

// A mailbox's new password: proved by a login before it takes the place of the
// one the mailbox has, and used by everything that connects after it.

// passwordBox is a registry with one mailbox connected with the password
// "old", over an in-process server that takes it.
type passwordBox struct {
	t        *testing.T
	repo     *account.Repository
	db       *store.Store
	registry *account.Registry
	srv      *providertest.IMAPServer
	log      *bytes.Buffer
	id       string
}

func newPasswordBox(t *testing.T) *passwordBox {
	t.Helper()
	b := &passwordBox{t: t, log: &bytes.Buffer{}}
	b.repo, b.db = newRepo(t)
	b.registry = account.NewRegistry(t.Context(), b.repo, account.RegistryOptions{
		SpoolDir: t.TempDir(), AllowInsecureAuth: true, AllowPrivate: true,
		Log: slog.New(slog.NewTextHandler(b.log, nil)),
	})
	t.Cleanup(func() { _ = b.registry.Close() })
	b.srv = providertest.NewIMAPServer(t, providertest.IMAPOptions{User: "ana@mail.example", Password: "old"})
	host, port, err := net.SplitHostPort(b.srv.Addr)
	if err != nil {
		t.Fatal(err)
	}
	at, err := strconv.Atoi(port)
	if err != nil {
		t.Fatal(err)
	}
	created, _, err := b.registry.Add(t.Context(), account.AddRequest{
		Email: "ana@mail.example", Provider: provider.KindIMAP, Password: "old",
		IMAPHost: host, IMAPPort: at, SMTPHost: host, SMTPPort: at,
	})
	if err != nil {
		t.Fatalf("Add: %v", err)
	}
	b.id = created.ID
	return b
}

// stored is the password the mailbox has, opened, whatever became of the
// mailbox.
func (b *passwordBox) stored() string {
	b.t.Helper()
	got, err := b.repo.Password(b.t.Context(), b.id)
	if err != nil {
		b.t.Fatal(err)
	}
	return got
}

// row is one value of the mailbox's row.
func (b *passwordBox) row(column string) string {
	b.t.Helper()
	var got string
	if err := b.db.Reader().QueryRowContext(b.t.Context(),
		`SELECT CAST(`+column+` AS TEXT) FROM accounts WHERE id = ?`, b.id).Scan(&got); err != nil {
		b.t.Fatal(err)
	}
	return got
}

// opens logs in through the mailbox the registry hands out now.
func (b *passwordBox) opens(ctx context.Context) error {
	mb, err := b.registry.Mailbox(ctx, b.id)
	if err != nil {
		return err
	}
	return login(ctx, mb)
}

func login(ctx context.Context, mb provider.Mailbox) error {
	sess, err := mb.Open(ctx, provider.RoleSync)
	if err != nil {
		return err
	}
	return sess.Close()
}

func TestANewPasswordReplacesTheOldOneOnlyAfterALoginWithItWorked(t *testing.T) {
	b := newPasswordBox(t)
	b.srv.SetPassword("new")
	var during string
	b.srv.OnLogin(func() {
		// Read as the server accepts the login: nothing is stored yet.
		during, _ = b.repo.Password(t.Context(), b.id)
	})
	if err := b.registry.ReplacePassword(t.Context(), b.id, "new", nil); err != nil {
		t.Fatalf("ReplacePassword: %v", err)
	}
	if during != "old" {
		t.Errorf("while the server answered, the stored password was %q", during)
	}
	if got := b.stored(); got != "new" {
		t.Errorf("the stored password is %q", got)
	}
}

func TestARefusedPasswordStoresNothing(t *testing.T) {
	b := newPasswordBox(t)
	asked := false
	err := b.registry.ReplacePassword(t.Context(), b.id, "wrong-7c1f", func(context.Context, *sql.Tx) error {
		asked = true
		return nil
	})
	if !errors.Is(err, account.ErrLoginRefused) || errors.Is(err, account.ErrUnreachable) {
		t.Fatalf("a refused password: %v, want ErrLoginRefused", err)
	}
	if got := b.stored(); got != "old" || asked {
		t.Errorf("a refused password left %q stored (the write began: %v)", got, asked)
	}
	if err := b.opens(t.Context()); err != nil {
		t.Errorf("the password it had no longer works: %v", err)
	}
	for _, want := range []string{"the mail server did not accept a mailbox's new password", "class=auth_failed", b.id} {
		if !strings.Contains(b.log.String(), want) {
			t.Errorf("the log lacks %q:\n%s", want, b.log)
		}
	}
	if strings.Contains(b.log.String(), "wrong-7c1f") || strings.Contains(err.Error(), "wrong-7c1f") {
		t.Errorf("the password is in the log or in the error (%v):\n%s", err, b.log)
	}
}

func TestAPasswordGivenWhileIMAPIsTurnedOffIsNoRefusedPassword(t *testing.T) {
	// The server says nothing of the password, which is given again as it is
	// once IMAP is on: read as refused, a person would go and change it.
	b := newPasswordBox(t)
	off := providertest.NewScriptedIMAP(t, "* OK [CAPABILITY IMAP4rev1] scripted", func(tag, _ string) string {
		return tag + " NO [ALERT] Your account is not enabled for IMAP use. (Failure)\r\n"
	})
	host, port, err := net.SplitHostPort(off.Addr)
	if err != nil {
		t.Fatal(err)
	}
	at, err := strconv.Atoi(port)
	if err != nil {
		t.Fatal(err)
	}
	says := func(what string, err error) {
		t.Helper()
		if !errors.Is(err, account.ErrIMAPOff) || !errors.Is(err, provider.ErrNotConnected) ||
			errors.Is(err, account.ErrLoginRefused) || errors.Is(err, account.ErrUnreachable) {
			t.Errorf("%s: %v, want ErrIMAPOff alone, with its cause", what, err)
		}
	}

	_, _, err = b.registry.Add(t.Context(), account.AddRequest{
		Email: "bea@mail.example", Provider: provider.KindIMAP, Password: "right",
		IMAPHost: host, IMAPPort: at, SMTPHost: host, SMTPPort: at,
	})
	says("a first password", err)
	if _, err := b.db.Writer().ExecContext(t.Context(),
		`UPDATE accounts SET imap_host = ?, imap_port = ? WHERE id = ?`, host, at, b.id); err != nil {
		t.Fatal(err)
	}
	says("a new password", b.registry.ReplacePassword(t.Context(), b.id, "right", nil))
	if got := b.stored(); got != "old" {
		t.Errorf("a password nobody proved was stored: %q", got)
	}
	if n := countOf(t, b.db, `SELECT count(*) FROM accounts`); n != 1 {
		t.Errorf("%d mailboxes, want the one there was", n)
	}
}

func TestAPasswordThatCouldNotBeCheckedStoresNothing(t *testing.T) {
	t.Run("a server that is not there", func(t *testing.T) {
		b := newPasswordBox(t)
		closed, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		at := closed.Addr().(*net.TCPAddr).Port
		_ = closed.Close()
		if _, err := b.db.Writer().ExecContext(t.Context(),
			`UPDATE accounts SET imap_port = ? WHERE id = ?`, at, b.id); err != nil {
			t.Fatal(err)
		}
		err = b.registry.ReplacePassword(t.Context(), b.id, "new", nil)
		if !errors.Is(err, account.ErrUnreachable) || errors.Is(err, account.ErrLoginRefused) {
			t.Fatalf("a server that is not there: %v, want ErrUnreachable", err)
		}
		if got := b.stored(); got != "old" {
			t.Errorf("a password nobody checked was stored: %q", got)
		}
	})
	t.Run("no turn for its login in time", func(t *testing.T) {
		b := newPasswordBox(t)
		b.registry.CheckGrantsIn(func(context.Context, string, func(context.Context) error) error {
			return context.DeadlineExceeded
		})
		err := b.registry.ReplacePassword(t.Context(), b.id, "new", nil)
		if !errors.Is(err, account.ErrUnreachable) {
			t.Fatalf("a login that never had its turn: %v, want ErrUnreachable", err)
		}
		if got := b.stored(); got != "old" {
			t.Errorf("a password nobody checked was stored: %q", got)
		}
	})
}

func TestAnOAuthMailboxTakesNoPassword(t *testing.T) {
	b := newPasswordBox(t)
	gmail := seed(t, b.repo, "ana@gmail.example", provider.KindGmail)
	b.registry.CheckGrantsIn(func(ctx context.Context, id string, check func(context.Context) error) error {
		t.Errorf("a login for %s was asked for", id)
		return check(ctx)
	})
	if err := b.registry.ReplacePassword(t.Context(), gmail.ID, "new", nil); !errors.Is(err, account.ErrNotPassword) {
		t.Fatalf("a password for a mailbox of a provider: %v, want ErrNotPassword", err)
	}
	var stored int
	if err := b.db.Reader().QueryRowContext(t.Context(),
		`SELECT count(*) FROM credentials WHERE account_id = ?`, gmail.ID).Scan(&stored); err != nil || stored != 0 {
		t.Errorf("%d credentials stored for it (%v)", stored, err)
	}
	if err := b.registry.ReplacePassword(t.Context(), "acc_none", "new", nil); !errors.Is(err, account.ErrNotFound) {
		t.Errorf("a password for no mailbox: %v, want ErrNotFound", err)
	}
}

func TestTheNewPasswordIsUsedByTheNextConnection(t *testing.T) {
	b := newPasswordBox(t)
	old, err := b.registry.Mailbox(t.Context(), b.id)
	if err != nil {
		t.Fatal(err)
	}
	b.srv.SetPassword("new")
	if err := login(t.Context(), old); !errors.Is(err, provider.ErrAuthFailed) {
		t.Fatalf("the old password after it changed: %v, want ErrAuthFailed", err)
	}
	if err := b.registry.ReplacePassword(t.Context(), b.id, "new", nil); err != nil {
		t.Fatalf("ReplacePassword: %v", err)
	}
	now, err := b.registry.Mailbox(t.Context(), b.id)
	if err != nil {
		t.Fatal(err)
	}
	if now == old {
		t.Error("the mailbox built with the old password is still handed out")
	}
	if err := login(t.Context(), now); err != nil {
		t.Errorf("the next connection: %v", err)
	}
}

func TestAMailboxRemovedDuringTheCheckStoresNothing(t *testing.T) {
	b := newPasswordBox(t)
	b.srv.SetPassword("new")
	removed := make(chan error, 1)
	b.srv.OnLogin(func() {
		_, err := b.registry.Remove(t.Context(), b.id, "cli", nil)
		removed <- err
	})
	err := b.registry.ReplacePassword(t.Context(), b.id, "new", nil)
	if err := <-removed; err != nil {
		t.Fatal(err)
	}
	if !errors.Is(err, account.ErrNotFound) {
		t.Fatalf("a password for a mailbox removed meanwhile: %v, want ErrNotFound", err)
	}
	if got := b.stored(); got != "old" {
		t.Errorf("a removed mailbox was given the password %q", got)
	}
}

func TestTheWorkerIsWokenOnlyOnceTheOldMailboxIsForgotten(t *testing.T) {
	// A worker waiting on a refused password is told of the change and tries
	// at once: what it is handed then must sign in with the new one, or it
	// goes back to its long wait.
	b := newPasswordBox(t)
	if _, err := b.registry.Mailbox(t.Context(), b.id); err != nil {
		t.Fatal(err)
	}
	b.srv.SetPassword("new")
	var woken []error
	b.registry.OnChange(func(id string) {
		if id == b.id {
			woken = append(woken, b.opens(t.Context()))
		}
	})
	if err := b.registry.ReplacePassword(t.Context(), b.id, "new", nil); err != nil {
		t.Fatalf("ReplacePassword: %v", err)
	}
	if len(woken) != 1 || woken[0] != nil {
		t.Errorf("the worker was woken with %v, want once, signing in with the new password", woken)
	}
	// A refused one tells nobody: nothing changed.
	if err := b.registry.ReplacePassword(t.Context(), b.id, "wrong", nil); !errors.Is(err, account.ErrLoginRefused) {
		t.Fatal(err)
	}
	if len(woken) != 1 {
		t.Errorf("a refused password woke the worker: %v", woken)
	}
}

func TestOfTwoPasswordsProvedAtOnceTheLastStoredStands(t *testing.T) {
	b := newPasswordBox(t)
	b.srv.SetPassword("first")
	var logins atomic.Int32
	inside := make(chan error, 1)
	b.srv.OnLogin(func() {
		if logins.Add(1) != 1 {
			return
		}
		// The first is proved, and the second is proved and stored before
		// it is.
		b.srv.SetPassword("second")
		inside <- b.registry.ReplacePassword(t.Context(), b.id, "second", nil)
	})
	if err := b.registry.ReplacePassword(t.Context(), b.id, "first", nil); err != nil {
		t.Fatalf("the first: %v", err)
	}
	if err := <-inside; err != nil {
		t.Fatalf("the second: %v", err)
	}
	if got := b.stored(); got != "first" {
		t.Fatalf("the stored password is %q, want the one stored last", got)
	}
	// What the registry hands out signs in with what is stored, never with
	// the one stored before it.
	b.srv.SetPassword("first")
	if err := b.opens(t.Context()); err != nil {
		t.Errorf("the mailbox does not sign in with the stored password: %v", err)
	}
}

func TestANewPasswordMovesNeitherTheStateNorTheFirstConnection(t *testing.T) {
	b := newPasswordBox(t)
	// As three refused passes left it; nothing here may sync the mailbox, so
	// no pass of its own records them.
	if _, err := b.db.Writer().ExecContext(t.Context(),
		`UPDATE accounts SET last_error = 'auth_failed', consecutive_failures = 3, next_retry_at = 9 WHERE id = ?`, b.id); err != nil {
		t.Fatal(err)
	}
	columns := []string{"state", "state_reason", "state_changed_at", "connected_at", "server_kind", "sync_enabled_at",
		"sync_paused_at", "sync_held_at", "login_user", "imap_host"}
	before := map[string]string{}
	for _, c := range columns {
		before[c] = b.row(c)
	}
	events := func() int {
		var n int
		if err := b.db.Reader().QueryRowContext(t.Context(), `SELECT count(*) FROM events`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	said := events()

	b.repo.WithClock(func() time.Time { return time.Now().Add(48 * time.Hour) })
	b.srv.SetPassword("new")
	if err := b.registry.ReplacePassword(t.Context(), b.id, "new", nil); err != nil {
		t.Fatalf("ReplacePassword: %v", err)
	}
	for _, c := range columns {
		if got := b.row(c); got != before[c] {
			t.Errorf("%s moved from %q to %q", c, before[c], got)
		}
	}
	if state, n := b.row("state"), events(); state != "active" || n != said {
		t.Errorf("the mailbox is %s, with %d events (were %d)", state, n, said)
	}
	if e, n, at := b.row("last_error"), b.row("consecutive_failures"), b.row("next_retry_at"); e != "" || n != "0" || at != "0" {
		t.Errorf("the old password's failures stayed: %q, %s in a row, next at %s", e, n, at)
	}
}
