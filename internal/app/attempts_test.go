package app

import (
	"strings"
	"testing"

	"github.com/thehappieco/mailie/internal/account"
	"github.com/thehappieco/mailie/internal/store"
)

func TestAStartEndsTheAuthorizationsTheLastStopCutOffBeforeItListens(t *testing.T) {
	cfg := localConfig(t)
	cfg.WebDir = ""
	db, err := store.Open(t.Context(), cfg.DatabasePath(), store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`INSERT INTO accounts(id, workspace_id, email, provider, auth_kind, imap_host, imap_port, smtp_host, smtp_port,
			smtp_tls, login_user, save_sent_copy, state, state_changed_at, created_at, updated_at)
			VALUES ('acc_operator0000001', 'wsp_operator', 'cut@example.com', 'gmail', 'oauth2', 'imap.example.com',
			993, 'smtp.example.com', 587, 'starttls', 'cut', 0, 'pending_auth', 100, 100, 100),
			('acc_operator0000002', 'wsp_operator', 'added@example.com', 'gmail', 'oauth2', 'imap.example.com',
			993, 'smtp.example.com', 587, 'starttls', 'added', 0, 'pending_auth', 100, 100, 100)`,
		// The first connected once; the second was only ever added.
		`INSERT INTO credentials(account_id, field, keyid, ciphertext, updated_at)
			VALUES ('acc_operator0000001', 'oauth_token', 1, x'0101', 100)`,
	} {
		if _, err := db.Writer().ExecContext(t.Context(), q); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	const interrupted = "an authorization was interrupted"
	said, logs := startLines(t, cfg, Options{}, interrupted)
	if len(said) != 1 || !strings.Contains(said[0], "acc_operator0000001") ||
		strings.Index(logs, interrupted) > strings.Index(logs, "msg=listening") {
		t.Errorf("the start said %q, want the one mailbox it ended before it listened:\n%s", said, logs)
	}
	db, err = store.Open(t.Context(), cfg.DatabasePath(), store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	for id, want := range map[string]string{
		"acc_operator0000001": "error: " + account.ReasonExpired,
		"acc_operator0000002": "pending_auth: ",
	} {
		var got string
		if err := db.Reader().QueryRowContext(t.Context(),
			`SELECT state || ': ' || state_reason FROM accounts WHERE id = ?`, id).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Errorf("%s is %q after the start, want %q", id, got, want)
		}
	}
}
