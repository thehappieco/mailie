package store_test

import (
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/thehappieco/mailie/internal/store"
	"github.com/thehappieco/mailie/internal/store/storetest"
)

// attemptsUnderWay is a store whose mailboxes, some connected before and one
// removed, have a consent attempt open: Ana's, Bea's or an instance key's.
func attemptsUnderWay(t *testing.T) *store.Store {
	t.Helper()
	s := storetest.New(t)
	for _, q := range []string{
		`INSERT INTO users(id, email, password_hash, role, password_changed_at, created_at, updated_at)
			VALUES ('usr_ana', 'ana@example.test', '', 'member', 1, 1, 1), ('usr_bea', 'bea@example.test', '', 'member', 1, 1, 1)`,
		`INSERT INTO workspaces(id, kind, source, name, created_at, updated_at) VALUES ('wsp_team', 'team', 'local', 'Team', 1, 1)`,
	} {
		if _, err := s.Writer().ExecContext(t.Context(), q); err != nil {
			t.Fatal(err)
		}
	}
	for i, m := range []struct {
		id, workspace, starter string
		state                  string
		connected, removed     bool
	}{
		{"acc_ana", "wsp_team", "usr_ana", "pending_auth", true, false},
		{"acc_ana_new", "wsp_team", "usr_ana", "pending_auth", false, false},
		{"acc_ana_works", "wsp_team", "usr_ana", "active", true, false},
		{"acc_ana_gone", "wsp_team", "usr_ana", "pending_auth", true, true},
		{"acc_ana_else", "wsp_operator", "usr_ana", "pending_auth", true, false},
		{"acc_bea", "wsp_team", "usr_bea", "pending_auth", true, false},
		{"acc_key", "wsp_operator", "", "pending_auth", true, false},
		// Waiting for nothing already, which is nobody's attempt ending.
		{"acc_cut", "wsp_team", "none", "pending_auth", true, false},
	} {
		exec := func(q string, args ...any) {
			t.Helper()
			if _, err := s.Writer().ExecContext(t.Context(), q, args...); err != nil {
				t.Fatalf("%s: %v", m.id, err)
			}
		}
		exec(`INSERT INTO accounts(id, workspace_id, email, provider, auth_kind, imap_host, imap_port, smtp_host,
			smtp_port, smtp_tls, login_user, save_sent_copy, state, state_changed_at, created_at, updated_at)
			VALUES (?1, ?2, ?1 || '@example.com', 'gmail', 'oauth2', 'imap.gmail.com', 993, 'smtp.gmail.com', 465,
			'implicit', ?1, 0, ?3, 0, 0, 0)`, m.id, m.workspace, m.state)
		if m.connected {
			exec(`INSERT INTO credentials(account_id, field, keyid, ciphertext, updated_at)
				VALUES (?, 'oauth_token', 1, x'01', 1)`, m.id)
		}
		if m.starter != "none" {
			exec(`INSERT INTO oauth_pending(state, account_id, owner_user_id, flow, redirect_uri, expires_at)
				VALUES (?, ?, nullif(?, ''), 'web', 'https://c.example/oauth/return', 9999999999)`,
				fmt.Sprint("st-", i), m.id, m.starter)
		}
		if m.removed {
			exec(`UPDATE accounts SET removed_at = 100, purge_after = 100 + 30*86400, removed_by = 'cli' WHERE id = ?`, m.id)
		}
	}
	return s
}

func TestOnlyTheConsentAttemptsNamedEndAndOnlyALiveConnectedMailboxNobodyAuthorizesSaysIt(t *testing.T) {
	for _, c := range []struct {
		name           string
		names          store.AttemptsOf
		dropped, ended []string
	}{
		{"a person's", store.AttemptsOf{StartedBy: "usr_ana"},
			[]string{"acc_ana", "acc_ana_else", "acc_ana_gone", "acc_ana_new", "acc_ana_works"}, []string{"acc_ana", "acc_ana_else"}},
		{"a person's in a workspace", store.AttemptsOf{StartedBy: "usr_ana", Workspace: "wsp_team"},
			[]string{"acc_ana", "acc_ana_gone", "acc_ana_new", "acc_ana_works"}, []string{"acc_ana"}},
		{"a person's on a mailbox", store.AttemptsOf{StartedBy: "usr_ana", Mailbox: "acc_ana_else"},
			[]string{"acc_ana_else"}, []string{"acc_ana_else"}},
		{"a workspace's", store.AttemptsOf{Workspace: "wsp_team"},
			[]string{"acc_ana", "acc_ana_gone", "acc_ana_new", "acc_ana_works", "acc_bea"}, []string{"acc_ana", "acc_bea"}},
		{"somebody else's on a mailbox", store.AttemptsOf{StartedBy: "usr_bea", Mailbox: "acc_ana"}, nil, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := attemptsUnderWay(t)
			var out store.EndedAttempts
			if err := s.Write(t.Context(), func(tx *sql.Tx) error {
				var err error
				out, err = store.EndAttemptsTx(t.Context(), tx, c.names, time.Unix(700, 0))
				return err
			}); err != nil {
				t.Fatal(err)
			}
			var dropped []string
			for _, a := range out.Dropped {
				dropped = append(dropped, a.AccountID)
			}
			slices.Sort(dropped)
			slices.Sort(out.Mailboxes)
			if !slices.Equal(dropped, c.dropped) || !slices.Equal(out.Mailboxes, c.ended) {
				t.Errorf("dropped %v and ended %v, want %v and %v", dropped, out.Mailboxes, c.dropped, c.ended)
			}
			if len(out.Events) != len(c.ended) {
				t.Errorf("%d events journaled, want one for each of %v", len(out.Events), c.ended)
			}
			var said int
			if err := s.Reader().QueryRowContext(t.Context(), `SELECT count(*) FROM accounts
				WHERE state = 'error' AND state_reason = ? AND state_changed_at = 700`, store.ReasonAttemptExpired).Scan(&said); err != nil {
				t.Fatal(err)
			}
			if said != len(c.ended) {
				t.Errorf("%d mailboxes say their authorization ended, want %v", said, c.ended)
			}
		})
	}

	s := attemptsUnderWay(t)
	err := s.Write(t.Context(), func(tx *sql.Tx) error {
		_, err := store.EndAttemptsTx(t.Context(), tx, store.AttemptsOf{}, time.Unix(700, 0))
		return err
	})
	if !errors.Is(err, store.ErrNoAttemptsNamed) {
		t.Errorf("ending nobody's attempts: %v, want ErrNoAttemptsNamed", err)
	}
}
