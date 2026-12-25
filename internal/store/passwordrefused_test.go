package store_test

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/thehappieco/mailie/internal/store"
)

// newFollowedPasswordIndex is newFollowedIndex with a mailbox that signs in
// with a password.
func newFollowedPasswordIndex(t *testing.T) *indexFixture {
	t.Helper()
	f := newFollowedIndex(t)
	f.exec(`UPDATE accounts SET auth_kind = 'password' WHERE id = ?`, f.account)
	return f
}

// failed records a failed pass of the mailbox's and returns the count.
func (f *indexFixture) failed(class string) int {
	f.t.Helper()
	n, err := f.db.RecordSyncFailure(context.Background(), f.account, class, t0.Add(time.Minute))
	if err != nil {
		f.t.Fatal(err)
	}
	return n
}

// worked records a pass of the mailbox's that worked.
func (f *indexFixture) worked() {
	f.t.Helper()
	if err := f.db.RecordSyncOK(context.Background(), f.account, t0); err != nil {
		f.t.Fatal(err)
	}
}

// refused is what the one rule says of the mailbox's row.
func (f *indexFixture) refused() bool {
	f.t.Helper()
	return store.PasswordRefused(f.str(`SELECT auth_kind FROM accounts WHERE id = ?`, f.account),
		f.str(`SELECT last_error FROM accounts WHERE id = ?`, f.account),
		int(f.int(`SELECT consecutive_failures FROM accounts WHERE id = ?`, f.account)))
}

func TestAPasswordIsRefusedOnlyAfterTwoRefusedLoginsInARow(t *testing.T) {
	f := newFollowedPasswordIndex(t)
	if n := f.failed("auth_failed"); n != 1 || f.refused() {
		t.Fatalf("after one refused login: %d in a row, refused %v", n, f.refused())
	}
	f.worked()
	if n := f.failed("auth_failed"); n != 1 || f.refused() {
		t.Fatalf("after a login that worked and one refused: %d in a row, refused %v", n, f.refused())
	}
	if n := f.failed("auth_failed"); n != 2 || !f.refused() {
		t.Fatalf("after two refused logins in a row: %d in a row, refused %v", n, f.refused())
	}
	if state := f.str(`SELECT state FROM accounts WHERE id = ?`, f.account); state != "active" {
		t.Errorf("a refused password left the mailbox %q, want it active and trying", state)
	}
	f.worked()
	if f.refused() {
		t.Error("a login that worked left the password refused")
	}
}

func TestARefusalAfterAnotherFailureStartsTheCountAgain(t *testing.T) {
	// Five timeouts and one refusal are one refusal, not six.
	f := newFollowedPasswordIndex(t)
	for want := 1; want <= 5; want++ {
		if n := f.failed("connection_closed"); n != want {
			t.Fatalf("timeout %d recorded as %d", want, n)
		}
	}
	if n := f.failed("auth_failed"); n != 1 || f.refused() {
		t.Fatalf("one refusal after five timeouts: %d in a row, refused %v", n, f.refused())
	}
	if n := f.failed("connection_closed"); n != 2 || f.refused() {
		t.Fatalf("a timeout after one refusal: %d in a row, refused %v", n, f.refused())
	}
	if n := f.failed("auth_failed"); n != 1 || f.refused() {
		t.Errorf("two refusals with a timeout between them: %d in a row, refused %v", n, f.refused())
	}
}

func TestAnotherFailureNeverEndsARefusal(t *testing.T) {
	f := newFollowedPasswordIndex(t)
	f.failed("auth_failed")
	f.failed("auth_failed")
	ws, _ := f.marks()
	for want := 3; want <= 5; want++ {
		if n := f.failed("connection_closed"); n != want || !f.refused() {
			t.Fatalf("a timeout of a refused password: %d in a row (want %d), refused %v", n, want, f.refused())
		}
	}
	if class := f.str(`SELECT last_error FROM accounts WHERE id = ?`, f.account); class != "auth_failed" {
		t.Errorf("a refused password's record says %q", class)
	}
	if retry := f.int(`SELECT next_retry_at FROM accounts WHERE id = ?`, f.account); retry != t0.Add(time.Minute).Unix() {
		t.Errorf("the next try is at %d, want the last failure's", retry)
	}
	if now, _ := f.marks(); now != ws {
		t.Errorf("a password still refused marked its workspace %d (was %d)", now, ws)
	}
}

func TestAnOAuthMailboxIsNeverRefusedByItsPassword(t *testing.T) {
	f := newFollowedIndex(t)
	ws, _ := f.marks()
	f.failed("connection_closed")
	for want := 2; want <= 4; want++ {
		// Counted as ever, whatever failed before.
		if n := f.failed("auth_failed"); n != want || f.refused() {
			t.Fatalf("a refused grant: %d in a row (want %d), refused %v", n, want, f.refused())
		}
	}
	f.worked()
	if now, _ := f.marks(); now != ws {
		t.Errorf("an OAuth mailbox's failures marked its workspace %d (was %d)", now, ws)
	}
}

func TestAFollowedWorkspaceIsMarkedOnceWhenAPasswordStartsBeingRefusedAndOnceWhenItStops(t *testing.T) {
	f := newFollowedPasswordIndex(t)
	before, person := f.marks()
	f.failed("auth_failed")
	if now, _ := f.marks(); now != before {
		t.Fatalf("one refused login marked the workspace %d (was %d)", now, before)
	}
	f.failed("auth_failed")
	started, _ := f.marks()
	if started <= before {
		t.Fatalf("the refusal's mark is %d, want it past %d", started, before)
	}
	f.failed("auth_failed")
	if now, _ := f.marks(); now != started {
		t.Fatalf("a third refused login marked the workspace %d (was %d)", now, started)
	}
	f.worked()
	ended, _ := f.marks()
	if ended <= started {
		t.Fatalf("the refusal's end marked the workspace %d, want it past %d", ended, started)
	}
	f.worked()
	if now, p := f.marks(); now != ended || p != person {
		t.Errorf("a pass that ended nothing marked the workspace %d (was %d) and the person %d (was %d)",
			now, ended, p, person)
	}
	if n := f.int(`SELECT count(*) FROM workspace_changes WHERE workspace_id = 'ext_personal'`); n != 1 {
		t.Errorf("the workspace has %d marks, want one", n)
	}
}

func TestALocalWorkspaceIsNeverMarkedByARefusal(t *testing.T) {
	f := newIndex(t)
	f.exec(`UPDATE accounts SET auth_kind = 'password' WHERE id = ?`, f.account)
	f.failed("auth_failed")
	f.failed("auth_failed")
	if !f.refused() {
		t.Fatal("two refused logins left the password unrefused; the test would prove nothing")
	}
	f.worked()
	if n := f.int(`SELECT count(*) FROM workspace_changes`); n != 0 {
		t.Errorf("a local workspace has %d marks", n)
	}
}

func TestEndingARefusalClearsAPausedMailboxsRecord(t *testing.T) {
	// A new password ends the refusal whatever the mailbox's sync does: a
	// paused one has no pass to end it, nor has one whose person is not
	// active.
	for name, stop := range map[string]string{
		"paused":            `UPDATE accounts SET sync_paused_at = 5, sync_paused_by = 'usr_1' WHERE id = 'acc_1'`,
		"without a consent": `UPDATE users SET sync_consent_at = 0, sync_consent_version = '' WHERE id = 'usr_1'`,
	} {
		t.Run(name, func(t *testing.T) {
			f := newFollowedPasswordIndex(t)
			f.worked()
			f.failed("auth_failed")
			f.failed("auth_failed")
			f.exec(stop)
			before, _ := f.marks()
			end := func() {
				t.Helper()
				f.write(func(ctx context.Context, tx *sql.Tx) error { return store.EndRefusalTx(ctx, tx, f.account) })
			}
			end()
			if n := f.int(`SELECT count(*) FROM accounts WHERE id = ? AND last_error = '' AND consecutive_failures = 0
				AND next_retry_at = 0 AND last_ok_at = ?`, f.account, t0.Unix()); n != 1 {
				t.Error("the record of the refused passes stayed, or when the mailbox last synced went with it")
			}
			after, _ := f.marks()
			if after <= before {
				t.Errorf("ending the refusal marked the workspace %d, want it past %d", after, before)
			}
			end()
			if now, _ := f.marks(); now != after {
				t.Errorf("ending no refusal marked the workspace %d (was %d)", now, after)
			}
		})
	}
	f := newFollowedPasswordIndex(t)
	err := f.db.Write(t.Context(), func(tx *sql.Tx) error { return store.EndRefusalTx(t.Context(), tx, "acc_none") })
	if !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("ending the refusal of no mailbox: %v", err)
	}
}
