package service_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/thehappieco/mailie/internal/account"
	"github.com/thehappieco/mailie/internal/auth"
	"github.com/thehappieco/mailie/internal/provider"
	"github.com/thehappieco/mailie/internal/provider/providertest"
	"github.com/thehappieco/mailie/internal/service"
	"github.com/thehappieco/mailie/internal/workspace"
)

// A mailbox's new password (ReplacePassword): who gives it, what it is
// refused for, and that a login proves it before anything changes, which is
// then only the password and what the old one's refusals left.

// newPassword is a request that gives password.
func newPassword(password string) service.ReplacePasswordRequest {
	return service.ReplacePasswordRequest{Password: password}
}

// onMailServer points a mailbox at the fixture's mail server, connected with
// the password it takes, "hunter2".
func (f *fixture) onMailServer(t *testing.T, accountID string) string {
	t.Helper()
	srv := f.mailServer(t)
	host, port := splitHostPort(t, srv.Addr)
	f.exec(t, `UPDATE accounts SET imap_host = ?, imap_port = ?, login_user = ? WHERE id = ?`, host, port, srv.User, accountID)
	if err := f.repo.SavePassword(t.Context(), accountID, "hunter2"); err != nil {
		t.Fatal(err)
	}
	return accountID
}

// passwordOf is the password a mailbox has stored, opened.
func (f *fixture) passwordOf(t *testing.T, accountID string) string {
	t.Helper()
	got, err := f.repo.Password(t.Context(), accountID)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

// refusedTwice records two logins in a row the mail server refused, as the
// engine's passes would.
func (f *fixture) refusedTwice(t *testing.T, accountID string) {
	t.Helper()
	f.exec(t, `UPDATE accounts SET last_error = 'auth_failed', consecutive_failures = 2 WHERE id = ?`, accountID)
}

// logins counts the logins the fixture's mail server takes from now on.
func (f *fixture) logins(t *testing.T) *atomic.Int64 {
	t.Helper()
	n := &atomic.Int64{}
	srv := f.mailServer(t)
	srv.OnLogin(func() { n.Add(1) })
	t.Cleanup(func() { srv.OnLogin(nil) })
	return n
}

func TestWhoeverManagesAMailboxGivesItsNewPassword(t *testing.T) {
	f := newFixture(t)
	tm := newKeysTeam(t, f)
	f.onMailServer(t, tm.shared)
	tm.grant(t, tm.shared, workspace.Flags{Manage: true})
	mine := f.mailbox(t, tm.ana, "ana@mail.example")
	ops := f.mailbox(t, admin(), "ops@mail.example")
	srv := f.mailServer(t)

	for i, who := range []struct {
		name string
		p    service.Principal
		id   string
	}{
		{"a person, their own", tm.ana, mine},
		{"a team's owner", tm.ana, tm.shared},
		{"a team's admin, who reads nothing", tm.carol, tm.shared},
		{"a member who manages it", tm.bea, tm.shared},
		{"the operator, an operator mailbox", admin(), ops},
	} {
		f.refusedTwice(t, who.id)
		if a := accessOf(t, f, who.p, who.id); !a.PasswordRefused || a.State != "active" {
			t.Fatalf("%s: refused twice, it is %s, refused %v", who.name, a.State, a.PasswordRefused)
		}
		next := fmt.Sprintf("new-%d", i)
		srv.SetPassword(next)
		a, err := f.svc.ReplacePassword(t.Context(), who.p, who.id, newPassword(next))
		if err != nil {
			t.Errorf("%s: %v", who.name, err)
			continue
		}
		if a.ID != who.id || a.State != "active" || a.PasswordRefused || a.LastError != "" || !a.Access.Manage {
			t.Errorf("%s: answered %+v", who.name, a)
		}
		if got := f.passwordOf(t, who.id); got != next {
			t.Errorf("%s: the stored password is %q, want the new one", who.name, got)
		}
	}
}

func TestAMemberWithoutManageCannotGiveAPassword(t *testing.T) {
	f := newFixture(t)
	tm := newKeysTeam(t, f)
	f.onMailServer(t, tm.shared)
	tm.grant(t, tm.shared, workspace.Flags{Read: true, Act: true, Send: true})
	logins := f.logins(t)
	_, err := f.svc.ReplacePassword(t.Context(), tm.bea, tm.shared, newPassword("hunter2"))
	wantCode(t, "a member who reads, acts and sends", err, service.CodeNotAuthorized)
	if n := logins.Load(); n != 0 {
		t.Errorf("the mail server was asked %d times for somebody who may not", n)
	}
}

func TestAnotherPersonsMailboxIsNotFoundToANewPassword(t *testing.T) {
	f := newFixture(t)
	tm := newKeysTeam(t, f)
	f.onMailServer(t, tm.shared)
	mine := f.mailbox(t, tm.ana, "ana@mail.example")
	bob := f.person(t, "bob@example.com", auth.RoleMember)
	logins := f.logins(t)
	for _, c := range []struct {
		name string
		p    service.Principal
		id   string
	}{
		{"another person's own", bob, mine},
		{"a team's, to somebody outside it", bob, tm.shared},
		{"a team's, to a member holding nothing on it", tm.bea, tm.shared},
		{"a person's, to a server owner", admin(), mine},
		{"no mailbox at all", tm.ana, "acc_ffffffffffffffff"},
	} {
		_, err := f.svc.ReplacePassword(t.Context(), c.p, c.id, newPassword("hunter2"))
		wantCode(t, c.name, err, service.CodeNotFound)
	}
	// Nor is a removed one anybody's to sign in to, its person's included.
	f.removed(t, tm.ana, mine)
	_, err := f.svc.ReplacePassword(t.Context(), tm.ana, mine, newPassword("hunter2"))
	wantCode(t, "a removed mailbox, to its person", err, service.CodeNotFound)
	if n := logins.Load(); n != 0 {
		t.Errorf("the mail server was asked %d times", n)
	}
}

func TestAnAPIKeyOfAWorkspaceNeverGivesAPassword(t *testing.T) {
	f := newFixture(t)
	tm := newKeysTeam(t, f)
	f.onMailServer(t, tm.shared)
	mine := f.mailbox(t, tm.ana, "ana@mail.example")
	logins := f.logins(t)
	for name, c := range map[string]struct {
		p  service.Principal
		id string
	}{
		"a personal workspace's key":              {keyOf(t, f, tm.ana, auth.ScopeSend), mine},
		"a team's key":                            {keyOf(t, f, tm.ana, auth.ScopeSend, tm.id), tm.shared},
		"an instance key without the admin scope": {reader(), mine},
	} {
		_, err := f.svc.ReplacePassword(t.Context(), c.p, c.id, newPassword("hunter2"))
		wantCode(t, name, err, service.CodeNotAuthorized)
	}
	if n := logins.Load(); n != 0 {
		t.Errorf("the mail server was asked %d times for a key", n)
	}
}

func TestAnOAuthMailboxRefusesAPassword(t *testing.T) {
	f := newFixture(t)
	added, err := f.svc.AddAccount(t.Context(), admin(), service.AddAccountRequest{Email: "ops@gmail.com", Flow: "pasted"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.svc.ReplacePassword(t.Context(), admin(), added.Account.ID, newPassword("hunter2"))
	wantCode(t, "a password for a Gmail mailbox", err, service.CodeBadRequest)
	if !errors.Is(err, account.ErrNotPassword) || !strings.Contains(service.MessageOf(err), "signs in with its provider") {
		t.Errorf("a password for a Gmail mailbox: %v", err)
	}
	if n := f.credentialsOf(t, added.Account.ID); n != 0 {
		t.Errorf("%d credentials stored for it", n)
	}
}

func TestAnEmptyOrOversizedPasswordIsRefusedBeforeAnyLogin(t *testing.T) {
	f := newFixture(t)
	id := f.mailbox(t, admin(), "ops@mail.example")
	for name, c := range map[string]struct{ password, says string }{
		"an empty password":                 {"", "give the mailbox's new password"},
		"one past the bound":                {strings.Repeat("a", 4097), "longer than 4096 bytes"},
		"one past it only counted in bytes": {strings.Repeat("é", 2049), "longer than 4096 bytes"},
	} {
		_, err := f.svc.ReplacePassword(t.Context(), admin(), id, newPassword(c.password))
		wantCode(t, name, err, service.CodeBadRequest)
		if !strings.Contains(service.MessageOf(err), c.says) {
			t.Errorf("%s: %q, want it to say %q", name, service.MessageOf(err), c.says)
		}
		if c.password != "" && strings.Contains(err.Error(), c.password[:64]) {
			t.Errorf("%s: the refusal quotes it", name)
		}
	}
	// A login the server refuses is logged; none was made.
	f.warned(t, nil, "did not accept")
	if got := f.passwordOf(t, id); got != "hunter2" {
		t.Errorf("the stored password is %q", got)
	}
}

func TestARefusedPasswordAndAnUnreachableServerAreAnsweredApart(t *testing.T) {
	f := newFixture(t)
	id := f.mailbox(t, admin(), "ops@mail.example")
	f.refusedTwice(t, id)
	still := func(when string) {
		t.Helper()
		if got := f.passwordOf(t, id); got != "hunter2" {
			t.Errorf("%s: the stored password is %q", when, got)
		}
		if a := accessOf(t, f, admin(), id); a.State != "active" || !a.PasswordRefused || a.LastError != "auth_failed" {
			t.Errorf("%s: the mailbox is %+v, want it as it was", when, a)
		}
	}

	_, err := f.svc.ReplacePassword(t.Context(), admin(), id, newPassword("not the password"))
	wantCode(t, "a password the server refuses", err, service.CodeBadRequest)
	if service.MessageOf(err) != "the mail server refused that password; nothing was changed" || service.RetryAfterOf(err) != 0 ||
		!errors.Is(err, account.ErrLoginRefused) {
		t.Errorf("a password the server refuses: %v (retry %s)", err, service.RetryAfterOf(err))
	}
	still("refused")

	host, port := closedPort(t)
	f.exec(t, `UPDATE accounts SET imap_host = ?, imap_port = ? WHERE id = ?`, host, port, id)
	_, err = f.svc.ReplacePassword(t.Context(), admin(), id, newPassword("hunter3"))
	wantCode(t, "a server that is not there", err, service.CodeInternal)
	if m := service.MessageOf(err); !strings.HasPrefix(m, "upstream: ") || !strings.Contains(m, "nothing was changed") ||
		strings.Contains(m, "refused") || service.RetryAfterOf(err) != 30*time.Second || !errors.Is(err, account.ErrUnreachable) {
		t.Errorf("a server that is not there: %v (retry %s)", err, service.RetryAfterOf(err))
	}
	still("not checked")
	f.warned(t, []string{
		"the mail server did not accept a mailbox's new password", "class=auth_failed", "class=connection_closed",
	}, "not the password", "hunter3")
}

func TestAMailboxTakesOnlyAFewRefusedPasswordsAndThenWaits(t *testing.T) {
	// Each refused login is a guess at the mailbox's password, and one more
	// its server counts against it: after five, the next one waits, and the
	// server is asked nothing.
	clock := providertest.NewClock(time.Now())
	f := newFixtureWith(t, fixtureOptions{now: clock.Now})
	id, other := f.mailbox(t, admin(), "ops@mail.example"), f.mailbox(t, admin(), "desk@mail.example")
	gives := func(id, password string) error {
		t.Helper()
		_, err := f.svc.ReplacePassword(t.Context(), admin(), id, newPassword(password))
		return err
	}
	// Neither a password that works nor one nobody could check counts.
	host, port := splitHostPort(t, f.mailServer(t).Addr)
	nowhere, closed := closedPort(t)
	for range 6 {
		if err := gives(id, "hunter2"); err != nil {
			t.Fatal(err)
		}
	}
	f.exec(t, `UPDATE accounts SET imap_host = ?, imap_port = ? WHERE id = ?`, nowhere, closed, id)
	for range 6 {
		wantCode(t, "a server that is not there", gives(id, "hunter2"), service.CodeInternal)
	}
	f.exec(t, `UPDATE accounts SET imap_host = ?, imap_port = ? WHERE id = ?`, host, port, id)
	for i := range 5 {
		wantCode(t, fmt.Sprintf("refused password %d", i+1), gives(id, "not the password"), service.CodeBadRequest)
	}

	logins := f.logins(t)
	err := gives(id, "hunter2")
	wantCode(t, "the sixth, right as it is", err, service.CodeRateLimited)
	if service.RetryAfterOf(err) <= 0 || !strings.Contains(service.MessageOf(err), "nothing was changed") {
		t.Errorf("the sixth: %v (retry %s)", err, service.RetryAfterOf(err))
	}
	if n := logins.Load(); n != 0 {
		t.Errorf("the mail server was asked %d times past the bound", n)
	}
	if err := gives(other, "hunter2"); err != nil {
		t.Errorf("another mailbox's new password: %v", err)
	}
	clock.Advance(service.RetryAfterOf(err))
	if err := gives(id, "hunter2"); err != nil {
		t.Errorf("once the wait was over: %v", err)
	}
}

// imapOff starts a mail server that answers every login by saying that IMAP
// is turned off, and returns where it listens.
func (f *fixture) imapOff(t *testing.T) (host string, port int) {
	t.Helper()
	srv := providertest.NewScriptedIMAP(t, "* OK [CAPABILITY IMAP4rev1] scripted", func(tag, _ string) string {
		return tag + " NO [ALERT] IMAP access is disabled for your domain. (Failure)\r\n"
	})
	return splitHostPort(t, srv.Addr)
}

func TestAPasswordGivenWhileIMAPIsTurnedOffIsAnsweredByWhatToTurnOnAndNeverCounts(t *testing.T) {
	f := newFixture(t)
	id := f.mailbox(t, admin(), "ops@mail.example")
	f.refusedTwice(t, id)
	host, port := splitHostPort(t, f.mailServer(t).Addr)
	offHost, offPort := f.imapOff(t)
	// The code is a refusal's, since a conflict says "already connected" on
	// one of the two routes; the cause tells it apart, for whoever answers it
	// with a word of its own.
	says := func(what string, err error, ends string) {
		t.Helper()
		wantCode(t, what, err, service.CodeBadRequest)
		if m := service.MessageOf(err); !strings.Contains(m, "IMAP is turned off for this") ||
			!strings.Contains(m, "turn it on") || !strings.HasSuffix(m, ends) || strings.Contains(m, "refused") {
			t.Errorf("%s: it says %q", what, m)
		}
		var se *service.Error
		if !errors.As(err, &se) || !errors.Is(se, account.ErrIMAPOff) || !errors.Is(se, provider.ErrNotConnected) ||
			errors.Is(se, account.ErrLoginRefused) || service.RetryAfterOf(err) != 0 {
			t.Errorf("%s: %v (retry %s), want the cause kept", what, err, service.RetryAfterOf(err))
		}
	}

	req := f.passwordAccount(t, "desk@mail.example")
	req.IMAPHost, req.IMAPPort = offHost, offPort
	_, err := f.svc.AddAccount(t.Context(), admin(), req)
	says("a first password", err, "then connect it again")
	if n := f.count(t, `SELECT count(*) FROM accounts WHERE email = 'desk@mail.example'`); n != 0 {
		t.Errorf("%d mailboxes stored for a password nobody proved", n)
	}

	f.exec(t, `UPDATE accounts SET imap_host = ?, imap_port = ? WHERE id = ?`, offHost, offPort, id)
	// More than the five refusals a mailbox takes: a person who tries again
	// after each change of the setting is no one guessing.
	for i := range 7 {
		_, err := f.svc.ReplacePassword(t.Context(), admin(), id, newPassword("hunter3"))
		says(fmt.Sprintf("a new password, time %d", i+1), err, "nothing was changed")
	}
	if got := f.passwordOf(t, id); got != "hunter2" {
		t.Errorf("the stored password is %q", got)
	}
	if a := accessOf(t, f, admin(), id); a.State != "active" || !a.PasswordRefused || a.LastError != "auth_failed" {
		t.Errorf("the mailbox is %+v, want it as it was", a)
	}

	// IMAP turned on, the same password goes in at once.
	f.exec(t, `UPDATE accounts SET imap_host = ?, imap_port = ? WHERE id = ?`, host, port, id)
	f.mailServer(t).SetPassword("hunter3")
	if _, err := f.svc.ReplacePassword(t.Context(), admin(), id, newPassword("hunter3")); err != nil {
		t.Errorf("once IMAP was on: %v", err)
	}
	if got := f.passwordOf(t, id); got != "hunter3" {
		t.Errorf("once IMAP was on, the stored password is %q", got)
	}
	f.warned(t, []string{"class=not_connected"}, "hunter3")
}

func TestATeamsNewPasswordAsksFreshnessOutsideTheWriteAndAuthorizesAgain(t *testing.T) {
	// freshSites holds the question itself, its place outside every write and
	// the refusal of an actor it ended; this holds what is not asked, and
	// that nobody dials for somebody the answer took the mailbox from.
	w := newFreshWorld(t)
	box := w.onMailServer(t, w.box(t, "support@team.example.com"))
	mine := w.onMailServer(t, w.teamBox(t, personalOf("ana@example.com"), w.ana.UserID, "ana@mail.example"))
	w.hook.take()
	if _, err := w.svc.ReplacePassword(t.Context(), w.ana, mine, newPassword("hunter2")); err != nil {
		t.Fatalf("her own mailbox: %v", err)
	}
	if asked := w.hook.take(); len(asked) != 0 {
		t.Errorf("a person's own mailbox asked %+v", asked)
	}
	logins := w.logins(t)
	w.hook.answerWith(w.endAna(t))
	_, err := w.svc.ReplacePassword(t.Context(), w.ana, box, newPassword("hunter2"))
	wantCode(t, "once the answer ended her membership", err, service.CodeNotFound)
	if n := logins.Load(); n != 0 {
		t.Errorf("the mail server was asked %d times for somebody the answer had ended", n)
	}
}

func TestManageLostDuringTheCheckStoresNothing(t *testing.T) {
	f := newFixture(t)
	tm := newKeysTeam(t, f)
	f.onMailServer(t, tm.shared)
	f.refusedTwice(t, tm.shared)
	tm.grant(t, tm.shared, workspace.Flags{Read: true, Manage: true})
	f.mailServer(t).SetPassword("new")
	ran := f.duringLogin(t, func() error {
		_, err := tm.ws.Revoke(t.Context(), tm.shared, tm.bea.UserID, workspace.Flags{Manage: true}, nil)
		return err
	})
	_, err := f.svc.ReplacePassword(t.Context(), tm.bea, tm.shared, newPassword("new"))
	ran()
	wantCode(t, "a member who stopped managing it meanwhile", err, service.CodeNotAuthorized)
	if got := f.passwordOf(t, tm.shared); got != "hunter2" {
		t.Errorf("the stored password is %q", got)
	}
	if a := accessOf(t, f, tm.ana, tm.shared); !a.PasswordRefused {
		t.Error("a password that was not stored ended the refusal")
	}
}

func TestTheCheckRunsInTheMailboxsInteractiveSlot(t *testing.T) {
	// The daemon hands the registry the engine's interactive slot: checking
	// a new password beside a running worker is never a fourth connection.
	f := newFixture(t)
	id := f.mailbox(t, admin(), "ops@mail.example")
	logins := f.logins(t)
	var (
		mu      sync.Mutex
		slotted []string
		inside  []int64
	)
	f.registry.CheckGrantsIn(func(ctx context.Context, accountID string, check func(context.Context) error) error {
		before := logins.Load()
		err := check(ctx)
		mu.Lock()
		defer mu.Unlock()
		slotted, inside = append(slotted, accountID), append(inside, logins.Load()-before)
		return err
	})
	if _, err := f.svc.ReplacePassword(t.Context(), admin(), id, newPassword("hunter2")); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(slotted, []string{id}) || !slices.Equal(inside, []int64{1}) || logins.Load() != 1 {
		t.Errorf("the slot ran for %v, with %v logins inside it, of %d", slotted, inside, logins.Load())
	}
}

// rowsOf dumps what a table holds of a mailbox, each column by its name,
// but the ones left out.
func rowsOf(t *testing.T, f *fixture, table, column, accountID string, but ...string) []string {
	t.Helper()
	rows, err := f.db.Reader().QueryContext(t.Context(), `SELECT * FROM `+table+` WHERE `+column+` = ? ORDER BY 1, 2, 3`, accountID)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	columns, err := rows.Columns()
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for rows.Next() {
		values := make([]any, len(columns))
		ptrs := make([]any, len(columns))
		for i := range values {
			ptrs[i] = &values[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			t.Fatal(err)
		}
		for i, v := range values {
			if !slices.Contains(but, columns[i]) {
				out = append(out, fmt.Sprintf("%s.%s=%v", table, columns[i], v))
			}
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestANewPasswordKeepsThePauseTheHoldTheConsentTheIndexTheKeyAndTheGrants(t *testing.T) {
	f := newFixture(t)
	tm := newKeysTeam(t, f)
	// A team's mailbox with its key, its agreement and its index, paused;
	// Ana's own, held by the operator.
	keyed, _ := tm.keyedTeamMailbox(t, f, "desk@mail.example")
	tm.grant(t, keyed, workspace.Flags{Read: true})
	tm.syncOn(t, f, keyed)
	f.seedIndex(t, keyed, "Zanzibar")
	f.pause(t, tm.ana, keyed)
	own := f.ownSynced(t, tm.ana, "ana@mail.example")
	f.operatorStopped(t, own)
	if n := f.count(t, `SELECT count(*) FROM accounts WHERE (id = ? AND sync_paused_at <> 0) OR (id = ? AND sync_held_at <> 0)`,
		keyed, own); n != 2 {
		t.Fatalf("%d of the two mailboxes are as the test needs them", n)
	}
	kept := func(id string) []string {
		all := rowsOf(t, f, "accounts", "id", id, "last_error", "consecutive_failures", "next_retry_at", "updated_at")
		for _, table := range []string{"mailbox_access", "mailbox_keys", "mailbox_grants", "key_access", "folders", "messages"} {
			all = append(all, rowsOf(t, f, table, "account_id", id)...)
		}
		return all
	}

	f.mailServer(t).SetPassword("new")
	for _, id := range []string{keyed, own} {
		f.refusedTwice(t, id)
		before := kept(id)
		if _, err := f.svc.ReplacePassword(t.Context(), tm.ana, id, newPassword("new")); err != nil {
			t.Fatal(err)
		}
		after := kept(id)
		if len(before) != len(after) {
			t.Fatalf("%s: %d values, were %d", id, len(after), len(before))
		}
		for i := range before {
			if before[i] != after[i] {
				t.Errorf("%s: %s, was %s", id, after[i], before[i])
			}
		}
		if a := accessOf(t, f, tm.ana, id); a.PasswordRefused || a.LastError != "" {
			t.Errorf("%s: its refusal stayed: %q", id, a.LastError)
		}
	}
}

func TestANewPasswordAsksNoStepUpAndNoLinkGate(t *testing.T) {
	gate := &linkGateHook{}
	w := newGateWorld(t, gate)
	added, err := w.svc.AddAccount(t.Context(), w.ana, w.icloudRequest())
	if err != nil {
		t.Fatal(err)
	}
	gate.take()
	w.stale(t, w.ana)
	w.icloud.SetPassword("ponm-lkji-hgfe-dcba")
	if _, err := w.svc.ReplacePassword(t.Context(), w.ana, added.Account.ID, newPassword("ponm-lkji-hgfe-dcba")); err != nil {
		t.Fatalf("with a step-up eleven minutes old: %v", err)
	}
	if asked, told := gate.take(); len(asked) != 0 || len(told) != 0 {
		t.Errorf("the link gate was asked %+v and told %+v", asked, told)
	}
}

func TestALateRefusalOfTheOldPasswordReportsNothing(t *testing.T) {
	// A pass that logged in with the old password before it was replaced
	// records its refusal after: one, which says nothing of the new one.
	f := newFixture(t)
	ana := f.person(t, "ana@example.com", auth.RoleMember)
	id := f.ownSynced(t, ana, "ana@mail.example")
	fails := func() {
		t.Helper()
		if _, err := f.db.RecordSyncFailure(t.Context(), id, "auth_failed", time.Now().Add(time.Minute)); err != nil {
			t.Fatal(err)
		}
	}
	fails()
	fails()
	if !accessOf(t, f, ana, id).PasswordRefused {
		t.Fatal("two refused passes left the password unrefused; the test would prove nothing")
	}
	f.mailServer(t).SetPassword("new")
	if _, err := f.svc.ReplacePassword(t.Context(), ana, id, newPassword("new")); err != nil {
		t.Fatal(err)
	}
	fails()
	if a := accessOf(t, f, ana, id); a.PasswordRefused || a.LastError != "auth_failed" {
		t.Errorf("after one late refusal: refused %v, last error %q", a.PasswordRefused, a.LastError)
	}
	// Refused again, the new one is.
	fails()
	if !accessOf(t, f, ana, id).PasswordRefused {
		t.Error("a new password refused twice in a row is not said to be")
	}
}

func TestNoLogOrErrorCarriesTheNewPassword(t *testing.T) {
	f := newFixtureWith(t, fixtureOptions{logLevel: "debug"})
	id := f.mailbox(t, admin(), "ops@mail.example")
	const wrong, unchecked, right = "wrong-5b7e2d", "unchecked-91aa0c", "right-c04a91"
	quotes := func(what string, err error, password string) {
		t.Helper()
		if err == nil {
			t.Fatalf("%s was taken", what)
		}
		if chainQuotes(err, password) || strings.Contains(service.MessageOf(err), password) {
			t.Errorf("%s: the refusal quotes the password: %v", what, err)
		}
	}
	_, err := f.svc.ReplacePassword(t.Context(), admin(), id, newPassword(wrong))
	quotes("a wrong password", err, wrong)

	srv := f.mailServer(t)
	host, port := splitHostPort(t, srv.Addr)
	nowhere, closed := closedPort(t)
	f.exec(t, `UPDATE accounts SET imap_host = ?, imap_port = ? WHERE id = ?`, nowhere, closed, id)
	_, err = f.svc.ReplacePassword(t.Context(), admin(), id, newPassword(unchecked))
	quotes("a password nobody could check", err, unchecked)
	f.exec(t, `UPDATE accounts SET imap_host = ?, imap_port = ? WHERE id = ?`, host, port, id)

	srv.SetPassword(right)
	if _, err := f.svc.ReplacePassword(t.Context(), admin(), id, newPassword(right)); err != nil {
		t.Fatal(err)
	}
	f.warned(t, []string{"mailbox password replaced", id}, wrong, unchecked, right)
	// Nor does the database hold one in clear.
	if found := f.onDisk(t, wrong, unchecked, right); len(found) != 0 {
		t.Errorf("a password is in the clear on disk: %v", found)
	}
}

func TestOnlyWhoManagesAMailboxReadsItsLogin(t *testing.T) {
	f := newFixture(t)
	tm := newKeysTeam(t, f)
	f.onMailServer(t, tm.shared)
	f.refusedTwice(t, tm.shared)
	tm.grant(t, tm.shared, workspace.Flags{Read: true})
	host, _ := splitHostPort(t, f.mailServer(t).Addr)
	want := service.AccountLogin{User: f.mailServer(t).User, Server: host}
	listed := func(p service.Principal, workspaceID, id string) service.Account {
		t.Helper()
		accounts, err := f.svc.ListAccounts(t.Context(), p, workspaceID)
		if err != nil {
			t.Fatal(err)
		}
		i := slices.IndexFunc(accounts, func(a service.Account) bool { return a.ID == id })
		if i < 0 {
			t.Fatalf("%s is not listed", id)
		}
		return accounts[i]
	}
	reads := func(who string, p service.Principal, workspaceID, id string, manages bool) {
		t.Helper()
		for how, a := range map[string]service.Account{"got": accessOf(t, f, p, id), "listed": listed(p, workspaceID, id)} {
			switch {
			case manages && (a.Login == nil || *a.Login != want):
				t.Errorf("%s, %s: the login is %+v, want %+v", who, how, a.Login, want)
			case !manages && a.Login != nil:
				t.Errorf("%s, %s: the login is %+v, want none", who, how, *a.Login)
			}
			// That the password is refused is said to everyone who sees it.
			if id == tm.shared && !a.PasswordRefused {
				t.Errorf("%s, %s: the refused password is not said", who, how)
			}
		}
	}
	reads("the owner", tm.ana, tm.id, tm.shared, true)
	reads("an admin who reads nothing", tm.carol, tm.id, tm.shared, true)
	reads("a member who reads", tm.bea, tm.id, tm.shared, false)
	tm.grant(t, tm.shared, workspace.Flags{Read: true, Manage: true})
	reads("a member who manages", tm.bea, tm.id, tm.shared, true)

	ops := f.mailbox(t, admin(), "ops@mail.example")
	reads("the operator", admin(), "", ops, true)
	reads("an instance key that only reads", reader(), "", ops, false)

	// A mailbox of a provider has none to say.
	added, err := f.svc.AddAccount(t.Context(), admin(), service.AddAccountRequest{Email: "ops@gmail.com", Flow: "pasted"})
	if err != nil {
		t.Fatal(err)
	}
	reads("the operator, a Gmail mailbox", admin(), "", added.Account.ID, false)
}
